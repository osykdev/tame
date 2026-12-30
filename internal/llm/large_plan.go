package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osykdev/tame/internal/peek"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

const (
	// LargeBatchSize is the number of unique files classified per parallel Stage 2 request.
	LargeBatchSize = 100

	// LargeRenameBatchSize is used when --rename is active.
	LargeRenameBatchSize = 50

	// CloudMaxConcurrency bounds concurrent Stage 2 LLM calls against cloud endpoints.
	CloudMaxConcurrency = 6

	// LocalMaxConcurrency serializes Stage 2 requests against local inference servers (e.g. Ollama).
	LocalMaxConcurrency = 1
)

// retryBaseDelay is overridden in tests for instant retry verification.
var retryBaseDelay = time.Second

var rePureYearFolder = regexp.MustCompile(`^(?:199\d|20\d{2})(?:년|年)?$`)

// LargePlanStats summarizes how a directory will be processed by the unified planning engine.
type LargePlanStats struct {
	IsLarge        bool // True when clustering, extension fast-track, or multi-batch Stage 2 applies.
	TotalFiles     int
	ClusterCount   int
	ClusteredFiles int
	FastTrackExts  int
	FastTrackFiles int
	UniqueFiles    int
	BatchCount     int
	InlineStage1   bool
}

// LargeFolderPlanInfo computes deterministic clustering, extension fast-track, and batching
// statistics for Preflight UI and CLI output.
func LargeFolderPlanInfo(scan *scanner.ScanResult, allowRename bool) LargePlanStats {
	if scan == nil || len(scan.Entries) == 0 {
		return LargePlanStats{}
	}
	sum := BuildClusterSummary(scan)
	inline := !allowRename && len(sum.UniqueIndices) <= InlineClassifyThreshold

	fastExtCount, fastFiles := 0, 0
	if !allowRename && !inline {
		exts, covered := UnambiguousExtCandidates(scan, sum.UniqueIndices, 2)
		fastExtCount = len(exts)
		fastFiles = covered
	}

	remainingUnique := max(0, len(sum.UniqueIndices)-fastFiles)
	batches := 0
	if !inline && remainingUnique > 0 {
		batchSize := LargeBatchSize
		if allowRename {
			batchSize = LargeRenameBatchSize
		}
		batches = (remainingUnique + batchSize - 1) / batchSize
	}

	isLarge := len(sum.Clusters) > 0 || fastFiles > 0 || batches > 0
	return LargePlanStats{
		IsLarge:        isLarge,
		TotalFiles:     sum.TotalFiles,
		ClusterCount:   len(sum.Clusters),
		ClusteredFiles: sum.ClusteredFiles,
		FastTrackExts:  fastExtCount,
		FastTrackFiles: fastFiles,
		UniqueFiles:    remainingUnique,
		BatchCount:     batches,
		InlineStage1:   inline,
	}
}

func isLocalEndpoint(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".local")
}

func estimateUnifiedPlanTokens(req PlanRequest) int {
	sum := BuildClusterSummary(req.Scan)
	singleOption := req.CurrentPlan != nil || req.AllowRename
	inlineFiles := !req.AllowRename && len(sum.UniqueIndices) <= InlineClassifyThreshold

	var fastExts []string
	fastFiles := 0
	if !req.AllowRename && !inlineFiles {
		fastExts, fastFiles = UnambiguousExtCandidates(req.Scan, sum.UniqueIndices, 2)
	}

	var inlineIdxs []int
	if inlineFiles {
		inlineIdxs = SortUniqueIndicesForCohesion(req.Scan, sum.UniqueIndices)
	}

	stage1Msgs := buildUnifiedStage1Messages(req, sum, fastExts, inlineIdxs, singleOption, currentDirMap(req.CurrentPlan))
	stage1Raw, _ := json.Marshal(stage1Msgs)
	stage1In := int(math.Ceil(float64(len(stage1Raw)) / 4.0))

	stage1Out := 950
	if singleOption {
		stage1Out = 450
	}
	if inlineFiles {
		perFile := 8
		if !singleOption {
			perFile = 20
		}
		return stage1In + stage1Out + len(inlineIdxs)*perFile
	}

	batchSize := LargeBatchSize
	perFileOut := 9
	if req.AllowRename {
		batchSize = LargeRenameBatchSize
		perFileOut = 26
	}
	uniqueCount := max(0, len(sum.UniqueIndices)-fastFiles)
	if uniqueCount == 0 {
		return stage1In + stage1Out
	}
	batches := (uniqueCount + batchSize - 1) / batchSize
	hintExtra := 0
	for _, h := range req.DeepHints {
		hintExtra += len(h) / 4
	}
	stage2Tokens := batches*280 + uniqueCount*(20+perFileOut) + hintExtra
	return stage1In + stage1Out + stage2Tokens
}

// --- Stage 1 wire types ---

type stage1Folder struct {
	Name     string   `json:"name"`
	Desc     string   `json:"desc"`
	Examples []string `json:"examples,omitempty"`
}

type stage1ClusterAssignment struct {
	ClusterID string `json:"cluster_id"`
	FolderIdx int    `json:"folder_idx"`
}

type stage1ExtAssignment struct {
	Ext       string `json:"ext"`
	FolderIdx int    `json:"folder_idx"`
}

type stage1FileAssignment struct {
	ID        int    `json:"id"`
	FolderIdx int    `json:"folder_idx"`
	Name      string `json:"name,omitempty"`
}

type stage1Option struct {
	Title              string                    `json:"title"`
	Summary            string                    `json:"summary"`
	Folders            []stage1Folder            `json:"folders"`
	ClusterAssignments []stage1ClusterAssignment `json:"cluster_assignments"`
	ExtAssignments     []stage1ExtAssignment     `json:"ext_assignments,omitempty"`
	FileAssignments    []stage1FileAssignment    `json:"file_assignments,omitempty"`
}

type stage1Response struct {
	Options []stage1Option `json:"options"`
}

// --- Stage 2 wire types ---

type stage2Assignment struct {
	ID   int    `json:"id"`
	F    []int  `json:"f"`
	Name string `json:"name,omitempty"`
}

type stage2Response struct {
	Assignments []stage2Assignment `json:"assignments"`
}

// planUnified runs tame's single canonical algorithm for any folder size (1 to 5,000+ files):
//   Step 0: conservative local pattern clustering + unambiguous extension detection
//   Stage 1: taxonomy design (with few-shot examples), cluster/fast-track assignment,
//            and inline integer-ID file assignment when unique files <= 40 (1 LLM round-trip!)
//   Stage 2: deterministic Go pure-year timeline resolution + parallel integer-ID batch
//            classification for any remaining unique files
func (c *OpenAICompatClient) planUnified(ctx context.Context, req PlanRequest) (*PlanResponse, error) {
	sum := BuildClusterSummary(req.Scan)
	singleOption := req.CurrentPlan != nil || req.AllowRename
	curMap := currentDirMap(req.CurrentPlan)

	inlineMode := !req.AllowRename && len(sum.UniqueIndices) <= InlineClassifyThreshold
	var inlineIndices []int
	var fastExts []string
	if inlineMode {
		inlineIndices = SortUniqueIndicesForCohesion(req.Scan, sum.UniqueIndices)
	} else if !req.AllowRename {
		fastExts, _ = UnambiguousExtCandidates(req.Scan, sum.UniqueIndices, 2)
	}

	emitProgress := func(p PlanProgress) {
		if req.OnProgress != nil {
			req.OnProgress(p)
		}
	}

	emitProgress(PlanProgress{
		Stage:            "taxonomy",
		Message:          fmt.Sprintf("Analyzing %d files…", sum.TotalFiles),
		TotalUniqueFiles: len(sum.UniqueIndices),
	})

	// Stage 1: Design taxonomy + assign clusters + (inline unique files OR fast-track extensions).
	var (
		tax               *stage1Response
		usedModel         string
		clusterAssigns    []map[string]int
		extAssigns        []map[string]int
		inlineAssigns     []map[int]stage1FileAssignment
		uniqueIndices     []int
		clusteredEntrySet = make(map[int]bool)
	)

	for attempt := 0; attempt < 2; attempt++ {
		msgs := buildUnifiedStage1Messages(req, sum, fastExts, inlineIndices, singleOption, curMap)
		rawTax, modelName, err := c.callStage1(ctx, msgs, singleOption, inlineMode, req.SmartRename)
		if err != nil {
			return nil, fmt.Errorf("stage 1 taxonomy design failed: %w", err)
		}
		usedModel = modelName
		sanitizeStage1Response(rawTax, singleOption)

		assigns, omittedClusters := resolveStage1ClusterAssignments(rawTax, sum.Clusters)
		// Retry Stage 1 once if > 20% of clusters were omitted by the model.
		if len(sum.Clusters) > 0 && len(omittedClusters)*5 > len(sum.Clusters) && attempt == 0 {
			continue
		}

		tax = rawTax
		clusterAssigns = assigns
		extAssigns = resolveStage1ExtAssignments(rawTax, fastExts)

		if inlineMode {
			var omittedInline []int
			inlineAssigns, omittedInline = resolveStage1InlineAssignments(rawTax, len(inlineIndices))
			// Any omitted inline files or omitted clusters fall through cleanly to Stage 2!
			uniqueSet := make(map[int]bool)
			for _, localID := range omittedInline {
				entryIdx := inlineIndices[localID]
				if !uniqueSet[entryIdx] {
					uniqueSet[entryIdx] = true
					uniqueIndices = append(uniqueIndices, entryIdx)
				}
			}
			if len(omittedClusters) > 0 {
				omittedSet := make(map[string]bool, len(omittedClusters))
				for _, cid := range omittedClusters {
					omittedSet[cid] = true
				}
				for _, cl := range sum.Clusters {
					if omittedSet[cl.ID] {
						for _, entryIdx := range cl.EntryIndices {
							if !uniqueSet[entryIdx] {
								uniqueSet[entryIdx] = true
								uniqueIndices = append(uniqueIndices, entryIdx)
							}
						}
					}
				}
			}
		} else {
			uniqueSet := make(map[int]bool, len(sum.UniqueIndices))
			uniqueIndices = append([]int(nil), sum.UniqueIndices...)
			for _, idx := range uniqueIndices {
				uniqueSet[idx] = true
			}
			if len(omittedClusters) > 0 {
				omittedSet := make(map[string]bool, len(omittedClusters))
				for _, cid := range omittedClusters {
					omittedSet[cid] = true
				}
				for _, cl := range sum.Clusters {
					if omittedSet[cl.ID] {
						for _, entryIdx := range cl.EntryIndices {
							if !uniqueSet[entryIdx] {
								uniqueSet[entryIdx] = true
								uniqueIndices = append(uniqueIndices, entryIdx)
							}
						}
					}
				}
			}
		}
		break
	}

	numOpts := len(tax.Options)
	if numOpts == 0 {
		return nil, errors.New("stage 1 returned no organizational strategies")
	}

	// Detect pure-year Timeline options (e.g. 2024년 / 2025년 / 2026년) for 100% deterministic Go assignment.
	yearOptMaps := make([]map[int]int, numOpts)
	var llmOptIndices []int
	for o := 0; o < numOpts; o++ {
		if !req.AllowRename {
			if ym, ok := detectPureYearOption(tax.Options[o]); ok {
				yearOptMaps[o] = ym
				continue
			}
		}
		llmOptIndices = append(llmOptIndices, o)
	}

	// Prepare final operations slices per option (1:1 indexed by scan.Entries).
	optOps := make([][]planner.RawOperation, numOpts)
	optAssigned := make([][]bool, numOpts)
	optOmitted := make([]int, numOpts)
	for o := 0; o < numOpts; o++ {
		optOps[o] = make([]planner.RawOperation, len(req.Scan.Entries))
		optAssigned[o] = make([]bool, len(req.Scan.Entries))
	}

	// 1. Deterministically assign every file for any pure-year Timeline option directly in Go!
	for o := 0; o < numOpts; o++ {
		if yearOptMaps[o] == nil {
			continue
		}
		for entryIdx, entry := range req.Scan.Entries {
			y := ExtractFileYear(norm.NFC.String(entry.RelPath), entry.ModTime)
			fIdx := resolveYearFolderIdx(yearOptMaps[o], y)
			optOps[o][entryIdx] = buildOpFromFolderIdx(entry, tax.Options[o], fIdx, "", fmt.Sprintf("Year %d", y))
			optAssigned[o][entryIdx] = true
		}
	}

	// 2. Populate clustered files deterministically from Stage 1 assignments for non-timeline options.
	for _, cl := range sum.Clusters {
		assignedInAll := true
		for _, o := range llmOptIndices {
			if _, ok := clusterAssigns[o][cl.ID]; !ok {
				assignedInAll = false
				break
			}
		}
		if !assignedInAll {
			continue
		}
		for _, o := range llmOptIndices {
			fIdx := clusterAssigns[o][cl.ID]
			for _, entryIdx := range cl.EntryIndices {
				entry := req.Scan.Entries[entryIdx]
				optOps[o][entryIdx] = buildOpFromFolderIdx(entry, tax.Options[o], fIdx, "", "Pattern "+cl.Pattern)
				optAssigned[o][entryIdx] = true
				clusteredEntrySet[entryIdx] = true
			}
		}
	}

	// 3. Populate inline Stage-1 unique file assignments (when inlineMode == true).
	if inlineMode && len(inlineIndices) > 0 && len(llmOptIndices) > 0 {
		for localID, entryIdx := range inlineIndices {
			assignedInAll := true
			for _, o := range llmOptIndices {
				if _, ok := inlineAssigns[o][localID]; !ok {
					assignedInAll = false
					break
				}
			}
			if !assignedInAll {
				continue
			}
			entry := req.Scan.Entries[entryIdx]
			for _, o := range llmOptIndices {
				fa := inlineAssigns[o][localID]
				customName := ""
				if isSmartRenameAllowedForFile(req, entry) {
					customName = sanitizeRenamedBase(fa.Name, entry.RelPath)
				}
				optOps[o][entryIdx] = buildOpFromFolderIdx(entry, tax.Options[o], fa.FolderIdx, customName, "")
				optAssigned[o][entryIdx] = true
			}
		}
	}

	// 4. Apply Stage 1 unambiguous extension fast-track assignments and collect remaining Stage 2 indices.
	stage2Indices := make([]int, 0, len(uniqueIndices))
	for _, entryIdx := range uniqueIndices {
		if len(llmOptIndices) == 0 {
			continue
		}
		// Skip if already assigned inline in Step 3.
		allDone := true
		for _, o := range llmOptIndices {
			if !optAssigned[o][entryIdx] {
				allDone = false
				break
			}
		}
		if allDone {
			continue
		}

		entry := req.Scan.Entries[entryIdx]
		ext := strings.ToLower(entry.Ext)
		if !req.AllowRename && IsUnambiguousExt(ext) {
			allFast := true
			for _, o := range llmOptIndices {
				if _, ok := extAssigns[o][ext]; !ok {
					allFast = false
					break
				}
			}
			if allFast {
				for _, o := range llmOptIndices {
					fIdx := extAssigns[o][ext]
					optOps[o][entryIdx] = buildOpFromFolderIdx(entry, tax.Options[o], fIdx, "", "File type "+ext)
					optAssigned[o][entryIdx] = true
					clusteredEntrySet[entryIdx] = true
				}
				continue
			}
		}
		stage2Indices = append(stage2Indices, entryIdx)
	}

	// 5. Stage 2: Cohesion-sort remaining unique files and classify in parallel chunks.
	if len(stage2Indices) > 0 && len(llmOptIndices) > 0 {
		stage2Indices = SortUniqueIndicesForCohesion(req.Scan, stage2Indices)
		batchSize := LargeBatchSize
		if req.AllowRename {
			batchSize = LargeRenameBatchSize
		}
		chunks := chunkInts(stage2Indices, batchSize)
		totalBatches := len(chunks)

		concurrency := CloudMaxConcurrency
		if isLocalEndpoint(c.BaseURL) {
			concurrency = LocalMaxConcurrency
		}
		if concurrency > totalBatches {
			concurrency = totalBatches
		}

		preAssigned := max(0, sum.TotalFiles-len(stage2Indices))
		initPct := 0
		if sum.TotalFiles > 0 {
			initPct = preAssigned * 100 / sum.TotalFiles
		}
		emitProgress(PlanProgress{
			Stage:            "classify",
			Message:          formatOrganizingProgress(preAssigned, sum.TotalFiles, initPct),
			CompletedBatches: 0,
			TotalBatches:     totalBatches,
			ClassifiedFiles:  0,
			TotalUniqueFiles: len(stage2Indices),
		})

		type batchResult struct {
			chunkIdx int
			items    []stage2Assignment
			err      error
		}

		batchCtx, cancelBatches := context.WithCancel(ctx)
		defer cancelBatches()

		jobs := make(chan int, totalBatches)
		results := make([]batchResult, totalBatches)
		var completedBatches atomic.Int32
		var classifiedFiles atomic.Int32
		var firstErrMu sync.Mutex
		var firstErr error

		var wg sync.WaitGroup
		for w := 0; w < concurrency; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for chunkIdx := range jobs {
					if batchCtx.Err() != nil {
						return
					}
					chunk := chunks[chunkIdx]
					items, err := c.runStage2BatchWithRetry(batchCtx, req, tax, llmOptIndices, chunk, curMap)
					if err != nil {
						firstErrMu.Lock()
						if firstErr == nil {
							firstErr = fmt.Errorf("classification batch %d/%d failed: %w", chunkIdx+1, totalBatches, err)
							cancelBatches()
						}
						firstErrMu.Unlock()
						return
					}
					results[chunkIdx] = batchResult{chunkIdx: chunkIdx, items: items}
					doneB := int(completedBatches.Add(1))
					doneF := int(classifiedFiles.Add(int32(len(chunk))))
					totalDone := min(sum.TotalFiles, preAssigned+doneF)
					pct := 100
					if sum.TotalFiles > 0 {
						pct = totalDone * 100 / sum.TotalFiles
					}
					emitProgress(PlanProgress{
						Stage:            "classify",
						Message:          formatOrganizingProgress(totalDone, sum.TotalFiles, pct),
						CompletedBatches: doneB,
						TotalBatches:     totalBatches,
						ClassifiedFiles:  doneF,
						TotalUniqueFiles: len(stage2Indices),
					})
				}
			}()
		}

		for i := 0; i < totalBatches; i++ {
			jobs <- i
		}
		close(jobs)
		wg.Wait()

		if firstErr != nil {
			return nil, firstErr
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// Merge batch assignments deterministically into optOps.
		for chunkIdx, chunk := range chunks {
			byLocalID := make(map[int]stage2Assignment, len(results[chunkIdx].items))
			for _, it := range results[chunkIdx].items {
				if it.ID >= 0 && it.ID < len(chunk) {
					byLocalID[it.ID] = it
				}
			}
			for localID, entryIdx := range chunk {
				entry := req.Scan.Entries[entryIdx]
				assign, ok := byLocalID[localID]
				for pos, o := range llmOptIndices {
					if !ok || pos >= len(assign.F) || assign.F[pos] < -1 || assign.F[pos] >= len(tax.Options[o].Folders) {
						optOmitted[o]++
						optOps[o][entryIdx] = planner.RawOperation{
							From:   entry.RelPath,
							To:     entry.RelPath,
							Reason: "Left at root (omitted in batch classification)",
						}
						optAssigned[o][entryIdx] = true
						continue
					}
					customName := ""
					if req.AllowRename {
						customName = sanitizeRenamedBase(assign.Name, entry.RelPath)
					} else if isSmartRenameAllowedForFile(req, entry) {
						customName = sanitizeRenamedBase(assign.Name, entry.RelPath)
					}
					optOps[o][entryIdx] = buildOpFromFolderIdx(entry, tax.Options[o], assign.F[pos], customName, "")
					optAssigned[o][entryIdx] = true
				}
			}
		}
	}

	// 6. Self-Audit Micro-Split: break up overcrowded catch-all folders & rescue outliers (fail-safe).
	if err := c.runSelfAuditPass(ctx, req, tax, yearOptMaps, clusteredEntrySet, optOps, emitProgress); err != nil {
		return nil, err
	}

	// 7. Sibling Co-Location Guarantee: keep document version/format pairs (e.g. report.pdf + report.png) together.
	for o := 0; o < numOpts; o++ {
		if o < len(yearOptMaps) && yearOptMaps[o] != nil {
			continue
		}
		EnforceSiblingCoLocation(req.Scan, optOps[o])
	}

	// Propagate smart-renamed cryptic basenames from the primary semantic strategy into
	// deterministic pure-year Timeline options so SmartRename stays consistent across all tabs.
	if req.SmartRename && len(llmOptIndices) > 0 {
		srcOpt := llmOptIndices[0]
		for o := 0; o < numOpts; o++ {
			if yearOptMaps[o] == nil {
				continue
			}
			for entryIdx, entry := range req.Scan.Entries {
				if !peek.IsOpaqueFilename(entry.RelPath) {
					continue
				}
				srcBase := path.Base(optOps[srcOpt][entryIdx].To)
				origBase := path.Base(entry.RelPath)
				if srcBase != "" && srcBase != "." && srcBase != origBase {
					dir := planner.DestDir(optOps[o][entryIdx].To)
					if dir == "." {
						optOps[o][entryIdx].To = srcBase
					} else {
						optOps[o][entryIdx].To = path.Join(dir, srcBase)
					}
				}
			}
		}
	}

	// Disambiguate any duplicate smart-renamed destinations within the same option
	// so SmartRename never introduces self-inflicted filename collisions.
	if req.SmartRename || req.AllowRename {
		for o := 0; o < numOpts; o++ {
			disambiguateDuplicateDests(optOps[o])
		}
	}

	// Safety sweep: guarantee 100% of scanned files are present in every option.
	planOptions := make([]PlanOption, 0, numOpts)
	for o := 0; o < numOpts; o++ {
		for entryIdx, entry := range req.Scan.Entries {
			if !optAssigned[o][entryIdx] {
				optOmitted[o]++
				optOps[o][entryIdx] = planner.RawOperation{
					From:   entry.RelPath,
					To:     entry.RelPath,
					Reason: "Left at root",
				}
			}
		}
		folderNames := make([]string, 0, len(tax.Options[o].Folders))
		for _, f := range tax.Options[o].Folders {
			folderNames = append(folderNames, f.Name)
		}
		var warnings []string
		if optOmitted[o] > 0 {
			warnings = append(warnings, fmt.Sprintf("%d file(s) were left at root because batch classification omitted them", optOmitted[o]))
		}
		planOptions = append(planOptions, PlanOption{
			Title:      tax.Options[o].Title,
			Summary:    tax.Options[o].Summary,
			Folders:    folderNames,
			Operations: optOps[o],
			Warnings:   warnings,
		})
	}

	resp := &PlanResponse{
		Options:    planOptions,
		Summary:    planOptions[0].Summary,
		Operations: planOptions[0].Operations,
		Model:      usedModel,
	}
	return resp, nil
}

// detectPureYearOption returns a year->folderIdx map if every folder in opt is a distinct 4-digit year folder.
func detectPureYearOption(opt stage1Option) (map[int]int, bool) {
	if len(opt.Folders) < 2 {
		return nil, false
	}
	ym := make(map[int]int, len(opt.Folders))
	for idx, f := range opt.Folders {
		name := strings.TrimSpace(norm.NFC.String(f.Name))
		if !rePureYearFolder.MatchString(name) {
			return nil, false
		}
		y, err := strconv.Atoi(name[:4])
		if err != nil {
			return nil, false
		}
		if _, dup := ym[y]; dup {
			return nil, false
		}
		ym[y] = idx
	}
	return ym, true
}

func resolveYearFolderIdx(yearMap map[int]int, year int) int {
	if idx, ok := yearMap[year]; ok {
		return idx
	}
	return -1
}

func isSmartRenameAllowedForFile(req PlanRequest, entry scanner.FileEntry) bool {
	if !req.SmartRename || !peek.IsOpaqueFilename(entry.RelPath) {
		return false
	}
	return peek.HasSemanticHint(req.DeepHints[entry.RelPath])
}

func disambiguateDuplicateDests(ops []planner.RawOperation) {
	seen := make(map[string]int, len(ops))
	for i := range ops {
		key := strings.ToLower(norm.NFC.String(ops[i].To))
		if seen[key] == 0 {
			seen[key] = 1
			continue
		}
		// Only auto-disambiguate if the file was actually renamed (basename changed).
		origBase := path.Base(ops[i].From)
		curBase := path.Base(ops[i].To)
		if strings.EqualFold(norm.NFC.String(origBase), norm.NFC.String(curBase)) {
			seen[key]++
			continue
		}
		dir := path.Dir(ops[i].To)
		ext := path.Ext(curBase)
		stem := strings.TrimSuffix(curBase, ext)
		for n := seen[key] + 1; ; n++ {
			candBase := fmt.Sprintf("%s_%d%s", stem, n, ext)
			candTo := candBase
			if dir != "." && dir != "" {
				candTo = path.Join(dir, candBase)
			}
			candKey := strings.ToLower(norm.NFC.String(candTo))
			if seen[candKey] == 0 {
				ops[i].To = candTo
				seen[candKey] = 1
				seen[key] = n
				break
			}
		}
	}
}

func sanitizeRenamedBase(candidate string, origRelPath string) string {
	s := strings.TrimSpace(candidate)
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, `/\`) {
		return ""
	}
	replacer := strings.NewReplacer(":", "_", "*", "_", "?", "", "\"", "", "<", "", ">", "", "|", "_")
	s = strings.TrimSpace(replacer.Replace(s))
	if s == "" || s == "." || s == ".." || scanner.IsProtectedName(s) || scanner.IsMacOSBundle(s) {
		return ""
	}
	origExt := path.Ext(origRelPath)
	if origExt != "" && !strings.EqualFold(path.Ext(s), origExt) {
		s = strings.TrimSuffix(s, path.Ext(s)) + origExt
	}
	return s
}

func buildOpFromFolderIdx(entry scanner.FileEntry, opt stage1Option, folderIdx int, customBaseName string, reasonPrefix string) planner.RawOperation {
	baseName := path.Base(entry.RelPath)
	if customBaseName != "" && !strings.Contains(customBaseName, "/") && !strings.Contains(customBaseName, "\\") && customBaseName != "." && customBaseName != ".." {
		baseName = customBaseName
	}

	if folderIdx < 0 || folderIdx >= len(opt.Folders) {
		reason := "Kept at root"
		if reasonPrefix != "" {
			reason = reasonPrefix + " · kept at root"
		}
		return planner.RawOperation{
			From:   entry.RelPath,
			To:     baseName,
			Reason: reason,
		}
	}

	f := opt.Folders[folderIdx]
	reason := strings.TrimSpace(f.Desc)
	if reason == "" {
		reason = "Grouped into " + f.Name
	}
	if reasonPrefix != "" {
		reason = reasonPrefix + " · " + reason
	}
	return planner.RawOperation{
		From:   entry.RelPath,
		To:     path.Join(f.Name, baseName),
		Reason: reason,
	}
}

func currentDirMap(plan *planner.Plan) map[string]string {
	if plan == nil {
		return nil
	}
	m := make(map[string]string, len(plan.Operations))
	for _, op := range plan.Operations {
		m[op.From] = norm.NFC.String(planner.DestDir(op.To))
	}
	return m
}

func dominantClusterCurDir(scan *scanner.ScanResult, cl PatternCluster, curMap map[string]string) string {
	if len(curMap) == 0 {
		return ""
	}
	counts := make(map[string]int)
	bestDir := ""
	bestCnt := 0
	for _, idx := range cl.EntryIndices {
		d := curMap[scan.Entries[idx].RelPath]
		if d == "" {
			continue
		}
		counts[d]++
		if counts[d] > bestCnt || (counts[d] == bestCnt && d < bestDir) {
			bestCnt = counts[d]
			bestDir = d
		}
	}
	return bestDir
}

func compactSizeHint(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fGB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0fMB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0fKB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}

func buildUnifiedStage1Messages(
	req PlanRequest,
	sum *ClusterSummary,
	fastExts []string,
	inlineIndices []int,
	singleOption bool,
	curMap map[string]string,
) []chatMessage {
	type clusterPayload struct {
		ID        string   `json:"id"`
		Pattern   string   `json:"pattern"`
		Ext       string   `json:"ext"`
		Year      int      `json:"year"`
		Count     int      `json:"count"`
		Samples   []string `json:"samples"`
		CurFolder string   `json:"cur_folder,omitempty"`
	}
	type samplePayload struct {
		Name      string `json:"name"`
		Ext       string `json:"ext"`
		Size      string `json:"size"`
		Year      int    `json:"year"`
		Hint      string `json:"h,omitempty"`
		CurFolder string `json:"cur_folder,omitempty"`
	}
	type inlineFilePayload struct {
		ID        int    `json:"id"`
		Name      string `json:"name"`
		Ext       string `json:"ext"`
		Size      string `json:"size"`
		Year      int    `json:"year"`
		Hint      string `json:"h,omitempty"`
		Rename    bool   `json:"rn,omitempty"`
		CurFolder string `json:"cur_folder,omitempty"`
	}
	type existingDirPayload struct {
		Path            string   `json:"path"`
		Files           int      `json:"files"`
		Samples         []string `json:"samples,omitempty"`
		Exts            []string `json:"exts,omitempty"`
		Generic         bool     `json:"generic,omitempty"`
		Outlier         bool     `json:"outlier,omitempty"`
		ChildConvention string   `json:"child_convention,omitempty"`
	}
	type stage1Payload struct {
		FolderLanguage        string                    `json:"folder_language"`
		TotalFiles            int                       `json:"total_files"`
		ExistingDirs          []string                  `json:"existing_dirs,omitempty"`
		ExistingDirProfiles   []existingDirPayload      `json:"existing_dir_profiles,omitempty"`
		ExistingConvention    *scanner.NamingConvention `json:"existing_convention,omitempty"`
		UserStyleMemory       []string                  `json:"user_style_memory,omitempty"`
		ExtCounts             map[string]int            `json:"ext_counts"`
		YearCounts            map[int]int               `json:"year_counts"`
		Clusters              []clusterPayload          `json:"clusters"`
		FastTrackExts         []string                  `json:"fast_track_exts,omitempty"`
		InlineFiles           []inlineFilePayload       `json:"inline_files,omitempty"`
		SampleUniqueFiles     []samplePayload           `json:"sample_unique_files,omitempty"`
		CurrentFolders        map[string]int            `json:"current_folders,omitempty"`
		Instruction           string                    `json:"instruction,omitempty"`
		RefinementInstruction string                    `json:"refinement_instruction,omitempty"`
	}

	clusters := make([]clusterPayload, 0, len(sum.Clusters))
	for _, cl := range sum.Clusters {
		clusters = append(clusters, clusterPayload{
			ID:        cl.ID,
			Pattern:   cl.Pattern,
			Ext:       cl.Ext,
			Year:      cl.Year,
			Count:     cl.Count,
			Samples:   cl.Samples,
			CurFolder: dominantClusterCurDir(req.Scan, cl, curMap),
		})
	}

	var existingDirs []string
	var existingProfiles []existingDirPayload
	var existingConv *scanner.NamingConvention
	meaningfulExistingCount := 0
	if !req.IgnoreExistingDirs {
		reusable := req.Scan.ReusableDirProfiles()
		if len(reusable) > 0 {
			existingProfiles = make([]existingDirPayload, 0, len(reusable))
			for _, p := range reusable {
				if !p.IsGeneric {
					meaningfulExistingCount++
				}
				samples := p.SampleFiles
				if len(samples) > 3 {
					samples = samples[:3]
				}
				existingProfiles = append(existingProfiles, existingDirPayload{
					Path:            p.RelPath,
					Files:           p.FileCount,
					Samples:         samples,
					Exts:            p.TopExts,
					Generic:         p.IsGeneric,
					Outlier:         p.IsOutlier,
					ChildConvention: p.ChildConvention,
				})
			}
			existingConv = req.Scan.ExistingConvention
		} else if len(req.Scan.ExistingDirs) > 0 {
			existingDirs = make([]string, 0, len(req.Scan.ExistingDirs))
			for _, d := range req.Scan.ExistingDirs {
				nfc := norm.NFC.String(d)
				existingDirs = append(existingDirs, nfc)
				if !scanner.IsGenericDirName(nfc) {
					meaningfulExistingCount++
				}
			}
		}
	}

	payload := stage1Payload{
		FolderLanguage:      DetectFolderLanguage(req.Scan),
		TotalFiles:          sum.TotalFiles,
		ExistingDirs:        existingDirs,
		ExistingDirProfiles: existingProfiles,
		ExistingConvention:  existingConv,
		UserStyleMemory:     req.StyleMemory,
		ExtCounts:           topExtCounts(sum.ExtCounts, 15),
		YearCounts:          sum.YearCounts,
		Clusters:            clusters,
		FastTrackExts:       fastExts,
	}

	inlineMode := len(inlineIndices) > 0
	if inlineMode {
		inFiles := make([]inlineFilePayload, 0, len(inlineIndices))
		for localID, idx := range inlineIndices {
			e := req.Scan.Entries[idx]
			nfc := norm.NFC.String(e.RelPath)
			inFiles = append(inFiles, inlineFilePayload{
				ID:        localID,
				Name:      nfc,
				Ext:       e.Ext,
				Size:      compactSizeHint(e.SizeBytes),
				Year:      ExtractFileYear(nfc, e.ModTime),
				Hint:      req.DeepHints[e.RelPath],
				Rename:    isSmartRenameAllowedForFile(req, e),
				CurFolder: curMap[e.RelPath],
			})
		}
		payload.InlineFiles = inFiles
	} else {
		sampleIdxs := StratifiedSampleIndices(req.Scan, sum.UniqueIndices, MaxStage1SampleFiles)
		samples := make([]samplePayload, 0, len(sampleIdxs))
		for _, idx := range sampleIdxs {
			e := req.Scan.Entries[idx]
			nfc := norm.NFC.String(e.RelPath)
			samples = append(samples, samplePayload{
				Name:      nfc,
				Ext:       e.Ext,
				Size:      compactSizeHint(e.SizeBytes),
				Year:      ExtractFileYear(nfc, e.ModTime),
				Hint:      req.DeepHints[e.RelPath],
				CurFolder: curMap[e.RelPath],
			})
		}
		payload.SampleUniqueFiles = samples
	}

	if req.CurrentPlan != nil {
		folderCounts := make(map[string]int)
		for _, op := range req.CurrentPlan.Operations {
			folderCounts[norm.NFC.String(planner.DestDir(op.To))]++
		}
		payload.CurrentFolders = folderCounts
		payload.RefinementInstruction = req.Prompt
	} else {
		payload.Instruction = req.Prompt
	}

	effectiveComplexity := len(sum.UniqueIndices) + len(sum.Clusters)
	maxFolders := maxFoldersForComplexity(effectiveComplexity)

	inlineRule := ""
	if inlineMode {
		inlineRule = fmt.Sprintf(`
- INLINE FILE ASSIGNMENTS: Because "inline_files" contains all %d unique files (id 0..%d), assign EVERY SINGLE id from 0 to %d in "file_assignments" ([{"id":0,"folder_idx":0}, ...]) for EVERY option! Never skip an ID.`, len(inlineIndices), len(inlineIndices)-1, len(inlineIndices)-1)
		if req.SmartRename {
			inlineRule += `
- SMART CRYPTIC RENAME: For any file with "rn": true AND a clear content hint "h" (or obvious meaning), suggest a clean, descriptive filename in "name" (in "folder_language", preserving the exact original file extension, e.g. "2025-11_국세청_안내문.pdf"). For files without "rn": true (or with no readable content hint), leave "name": "".`
		}
	}
	deepPeekRule := ""
	if len(req.DeepHints) > 0 {
		deepPeekRule = `
- DEEP CONTENT HINTS ("h"): When field "h" is present on a file, TRUST "h" (including download-origin domains like "from hometax.go.kr" or "from coupang.com") over generic or numeric filenames ("Safari.pdf", "1.pdf", "120241218.pdf", "archive.zip") to classify the file accurately by its true subject! Also use "image (non-camera/graphic)" vs "camera photo" to separate quotes/banners/screenshots from real photos.`
	}
	styleMemRule := ""
	if len(req.StyleMemory) > 0 {
		styleMemRule = `
- USER STYLE MEMORY ("user_style_memory"): Past user-approved folder mappings from recent runs. Use them as soft naming/grouping inspiration when similar files appear in THIS folder (never force unrelated files into past folders).`
	}

	granularityRule := fmt.Sprintf(`- NATURAL GRANULARITY & MUTUALLY EXCLUSIVE FOLDERS (NO ARTIFICIAL FLOOR, UP TO %d FOLDERS):
   * Do NOT force a minimum folder count — if 400 files are genuinely homogeneous (e.g. camera photos), keep them in 1 folder and NEVER invent artificial splits like "Photos_1", "Photos_2".
   * Conversely, when many genuinely distinct topics exist, use up to %d specific folders (or clean 2-level "Parent/Subtopic" paths such as "교육/시험·평가", "교육/학급·세특", "생활/금융·세무", "생활/주거·부동산") instead of cramming 40-80 mixed documents into a few vague catch-all buckets.
   * MUTUALLY EXCLUSIVE SIBLINGS (NO REPEATED PREFIXES): Under the same parent folder, NEVER create multiple overlapping sibling folders that repeat the same leading topic keyword (e.g. NEVER create "생활/금융·계좌", "생활/금융·대출", "생활/금융·주거" OR "04_FILES/개발·데이터", "04_FILES/개발·보안·인증", "04_FILES/개발·앱·웹 프로젝트" side by side — either consolidate OR strip the redundant shared prefix into crisp orthogonal names like "04_FILES/데이터·백업", "04_FILES/보안·인증", "04_FILES/웹·앱 프로젝트").`, maxFolders, maxFolders) + deepPeekRule + styleMemRule

	existingDirRule := ""
	if !req.IgnoreExistingDirs && (len(existingProfiles) > 0 || len(existingDirs) > 0) {
		convGuidance := `NO UNIFORM ROOT CONVENTION: Existing top-level folders are ad-hoc. Do NOT mimic messy names ("새 폴더", "temp", "etc"). Name new folders cleanly in "folder_language".`
		if existingConv != nil {
			nextNote := ""
			if existingConv.NextPrefix != "" {
				nextNote = fmt.Sprintf(` Start newly created top-level peer folders from %q onward (e.g. %sDEVELOP, %sVIDEO — ONLY for domains genuinely present in these files, matching the backbone's exact prefix, casing, and language).`, existingConv.NextPrefix, existingConv.NextPrefix, existingConv.NextPrefix)
			}
			backboneNote := ""
			if len(existingConv.Backbone) > 0 {
				backboneNote = fmt.Sprintf(` (backbone: [%s])`, strings.Join(existingConv.Backbone, ", "))
			}
			convGuidance = fmt.Sprintf(`ROOT CONVENTION DETECTED (%s%s): Apply this EXACT root naming convention (prefix, casing, and language) ONLY to newly created TOP-LEVEL peer folders.%s For NEW CHILD SUBFOLDERS inside an existing or new trunk (e.g. "01_DOCUMENT/...", "05_DEVELOP/..."), do NOT apply the root numbering unless that parent explicitly has a "child_convention" — otherwise use clean, natural names in "folder_language" (e.g. "01_DOCUMENT/교육·수업", "01_DOCUMENT/금융·세무", NEVER starting randomly at "02_").`, existingConv.Summary, backboneNote, nextNote)
		}
		if meaningfulExistingCount >= 2 && !singleOption && req.CurrentPlan == nil {
			existingDirRule = fmt.Sprintf(`
- EXISTING DIRECTORY INTELLIGENCE (CRITICAL — %d meaningful existing folders found in "existing_dir_profiles"):
   * MAKE OPTION 1 titled "Match Existing" AS HIGH-QUALITY AS A NESTED TREE — BOTH REUSING AND SMARTLY EXTENDING THE EXISTING STRUCTURE:
     1. BROAD EXISTING TRUNKS -> 2-LEVEL SUBTOPICS UPFRONT: Whenever a broad existing top-level category (e.g. "01_DOCUMENT", "02_IMAGE", "04_FILES", "Documents", "Images") will receive many diverse files (>15 mixed files), DO NOT dump them all flat into that single parent folder! Use it as the **Parent Trunk** and create 3-5 clean, MUTUALLY EXCLUSIVE 2-level child folders inside it upfront (e.g. "01_DOCUMENT/교육·수업", "01_DOCUMENT/학생기록", "01_DOCUMENT/금융·세무", "01_DOCUMENT/주거·대출", "02_IMAGE/카메라 사진", "02_IMAGE/AI 생성 이미지", "02_IMAGE/그래픽·자료") alongside any matching existing child folders!
     2. EXTEND TOP-LEVEL PEERS FOR GENUINELY MISSING MAJOR DOMAINS (DO NOT CRAM EVERYTHING INTO EXISTING TRUNKS):
        - Inspect the semantic boundaries of the existing top-level trunks (e.g. "01_DOCUMENT" = general/office/personal documents, "02_IMAGE" = photos/graphics, "03_MUSIC" = audio/music, "04_FILES" = installers/general downloads).
        - Whenever these files contain a **major, distinct peer-level domain** (e.g. >= 5 files or a clear functional category such as software development/code/scripts/configs/datasets, video recordings, 3D/design projects, etc.) that does NOT cleanly fit inside an existing trunk — or would otherwise be awkwardly shoehorned into "01_DOCUMENT/개발·IT" or "04_FILES" — **CREATE 1-3 NEW TOP-LEVEL PEER FOLDERS** at the exact same abstraction level following the detected root convention! (e.g., alongside "01_DOCUMENT".."04_FILES", promote code/dev/data files into a new "05_DEVELOP" — and if it holds >15 diverse files, organize it with clean 2-level subtopics inside it too!).
        - GUARDRAILS FOR NEW TOP-LEVEL FOLDERS:
          * NEVER create a synonym duplicate of an existing trunk (e.g. NEVER create "05_DOCS" when "01_DOCUMENT" exists, or "05_PHOTO" when "02_IMAGE" exists).
          * NEVER promote tiny 1-2 file niches or narrow document subtopics (like "05_영수증") to depth 1 — keep document subtopics as depth-2 subfolders inside "01_DOCUMENT/..." and only promote genuinely distinct peer-level domains.
     3. STRICT SCOPE GUARD FOR NARROW & OUTLIER FOLDERS:
        - Existing depth-2 subfolders with narrow, specific names (e.g. "03_MUSIC/01_결혼식샘플", "01_DOCUMENT/진우♡정은 예식자료", "어머니강의노트/...") MUST ONLY receive files whose name/content **explicitly and specifically** matches that narrow topic! NEVER dump general music into a wedding-sample subfolder, and NEVER dump non-installer data/code into an "INSTALL" subfolder.
        - Top-level folders marked "outlier": true (e.g. a project/app folder like "stitch" or ad-hoc folder sitting alongside numbered "01_...".."04_..." trunks) are narrow special-purpose folders — ONLY route files into them on an exact, unmistakable match; NEVER use an outlier folder as a generic catch-all!
        - NEVER force files into vague placeholder folders ("generic": true, e.g. "새 폴더", "temp", "etc").
     4. %s
     5. ZERO ROOT STRANDING: NEVER leave files unassigned at root (-1) in "Match Existing". Every single file and cluster must fit into an existing trunk/subfolder or a clean new peer folder!
   * MAKE OPTIONS 2 & 3 two distinct fresh alternatives (e.g. Option 2 "Nested Tree" as a pure topic-driven 2-level tree with 4-6 broad parents -> clean child subtopics independent of existing folder names, and Option 3 "Year & Topic" or "By Purpose" / "Numbered"). NEVER label a flat 1-level folder list as "Nested Tree" — if an option uses flat 1-level folders, title it "By Topic", "By Purpose", or "Numbered"!`, meaningfulExistingCount, strings.TrimSpace(convGuidance))
		} else {
			existingDirRule = fmt.Sprintf(`
- EXISTING DIRECTORY REUSE: Inspect "existing_dir_profiles" (path, samples, exts). Reuse matching existing depth-1 or depth-2 folders instead of creating synonym duplicates, extend with new peer-level top folders following the detected convention when a major domain does not fit existing trunks, respect strict topic scope on narrow subfolders and "outlier": true folders, and NEVER force files into unrelated or generic placeholder folders ("generic": true).
   * %s`, convGuidance)
		}
	}

	var sys string
	if req.CurrentPlan != nil {
		sys = `You are tame, a safe local directory organizer (Refinement Taxonomy & Integer-ID Assignment).
Given current folder counts, pattern clusters (with cur_folder), unique files, and "refinement_instruction", produce EXACTLY 1 refined folder taxonomy and assign EVERY cluster in "clusters" (and every ext in "fast_track_exts" / every id in "inline_files" if present) to a 0-based "folder_idx" (or -1 for root).

Strict rules:
1. "title" (1-3 words), "summary", and each folder's "desc" MUST be concise English.
2. ALL folder "name" values MUST be written in "folder_language".
3. For each folder, provide 1-2 real filenames from the input in "examples".
4. Preserve existing folders untouched by "refinement_instruction" whenever appropriate.
5. Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle names (.app, .pkg, etc.).` + "\n" + granularityRule + inlineRule + `
6. Return ONLY JSON: {"options":[{"title":"Refined","summary":"...","folders":[{"name":"...","desc":"...","examples":["a.pdf"]}],"cluster_assignments":[],"ext_assignments":[],"file_assignments":[]}]}`
	} else if singleOption {
		sys = `You are tame, a safe local directory organizer (Taxonomy Design).
Given folder statistics, pattern clusters, and representative unique files, design EXACTLY 1 clean, cohesive folder taxonomy and assign EVERY cluster in "clusters" to a 0-based "folder_idx" (or -1 for root).

Strict rules:
1. "title" (1-3 words), "summary", and each folder's "desc" MUST be concise English.
2. ALL folder "name" values MUST be written in "folder_language" (unless inheriting an explicit English existing folder convention).
3. For each folder, provide 1-2 real filenames from the input in "examples".
4. Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle names (.app, .pkg, etc.).` + "\n" + granularityRule + existingDirRule + `
5. Return ONLY JSON: {"options":[{"title":"By Topic","summary":"...","folders":[{"name":"...","desc":"...","examples":["a.pdf"]}],"cluster_assignments":[],"ext_assignments":[],"file_assignments":[]}]}`
	} else {
		sys = `You are tame, a safe local directory organizer (Unified Multi-Strategy Taxonomy & Integer-ID Assignment).
Given folder statistics, repetitive pattern clusters, fast-track extensions (when present), existing directory profiles (when present), and unique files, design EXACTLY 3 genuinely distinct, non-overlapping organizational strategies tailored specifically to THIS folder's files.

Strict rules:
1. MANDATORY LANGUAGE RULE:
   - Every option's "title" (1-3 words in English), "summary", and every folder's "desc" MUST be concise English.
   - ALL folder "name" values MUST be written in the exact language specified by "folder_language" (e.g. natural Korean folder names when "folder_language" is "Korean", NEVER English names like "Education Documents") — EXCEPT when reusing an exact existing directory path or inheriting a detected English "existing_convention" in Option 1 ("Match Existing").
2. DATA-DRIVEN, ADAPTIVE 3 STRATEGIES (DO NOT HARDCODE THE SAME 3 TITLES EVERY TIME):
   - Analyze this folder's actual contents (existing directories, topic diversity, year spread, file formats, personal/work mix) and select the **3 best-fitting, structurally distinct** organizational axes from this palette (or invent a sharper 1-3 word English title that fits the data):
     * **Match Existing** (` + "`Match Existing`" + `): Reuse matching existing depth-1 & depth-2 folders and inherit any consistent existing naming/numbering convention for new folders (required as Option 1 whenever >= 2 meaningful existing folders are provided).
     * **Nested Tree** (` + "`Nested Tree`" + ` / ` + "`By Hierarchy`" + `): Clean 2-level "Parent/Subtopic" folders grouped under 4-6 clear top-level domains (at least 60% of folders MUST use "Parent/Subtopic" 2-level paths — NEVER use this title for a flat 1-level list!).
     * **Fine-Grained Topic** (` + "`By Topic`" + ` / ` + "`By Domain`" + `): Flat, specific subject folders separating clear sub-domains cleanly.
     * **Numbered Workflow** (` + "`Numbered`" + ` / ` + "`By Priority`" + `): Zero-padded "01_...", "02_..." workflow/importance folders (never 1 folder per file).
     * **Year & Topic / Chronological** (` + "`Year & Topic`" + ` or ` + "`By Year`" + `): Nested "2025년/교육", "2025년/금융" when years contain many diverse files, OR pure year folders ("2024년", "2025년", "2026년") when simple chronological grouping fits better.
     * **By Purpose / Actionability** (` + "`By Purpose`" + ` / ` + "`By Role`" + `): Grouped by how files are used (e.g. contracts/records vs active work/templates vs reference guides vs media vs installers).
     * **By Context / Life Area** (` + "`By Context`" + ` / ` + "`Work & Life`" + `): Grouped by life/work sphere (e.g. school/work vs personal/housing/finance vs dev/tools).
     * **By Format & Use** (` + "`By Format`" + `): Grouped by document/media/archive/data/installer roles when formats are highly diverse.
   - Vary BOTH the grouping axis AND structure/style (e.g. existing-aligned vs 2-level nested vs chronological/purpose) across the 3 options. NEVER output synonym duplicates that group the same files with renamed folders.
3. FOLDER GRANULARITY & EXISTING DIRECTORIES:
` + granularityRule + existingDirRule + `
4. FEW-SHOT FOLDER GROUNDING:
   - For each folder, include 1-2 real sample filenames from the input in "examples".
5. ASSIGNMENTS:
   - Assign EVERY cluster_id from "clusters" in "cluster_assignments" and EVERY ext from "fast_track_exts" in "ext_assignments" using 0-based "folder_idx" (or -1 for root).` + inlineRule + `
6. SAFETY:
   - Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle names (.app, .pkg, etc.).
   - Never target protected code/project directories.
7. Return ONLY JSON: {"options":[{"title":"Nested Tree","summary":"...","folders":[{"name":"...","desc":"...","examples":["a.pdf"]}],"cluster_assignments":[],"ext_assignments":[],"file_assignments":[]}]}`
	}

	userBytes, _ := json.Marshal(payload)
	return []chatMessage{
		{Role: "system", Content: sys},
		{Role: "user", Content: string(userBytes)},
	}
}

func stage1JSONSchema(inlineMode bool, allowInlineName bool) map[string]any {
	optProps := map[string]any{
		"title":   map[string]any{"type": "string"},
		"summary": map[string]any{"type": "string"},
		"folders": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"name", "desc", "examples"},
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
					"desc": map[string]any{"type": "string"},
					"examples": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
				},
			},
		},
		"cluster_assignments": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"cluster_id", "folder_idx"},
				"properties": map[string]any{
					"cluster_id": map[string]any{"type": "string"},
					"folder_idx": map[string]any{"type": "integer"},
				},
			},
		},
		"ext_assignments": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"ext", "folder_idx"},
				"properties": map[string]any{
					"ext":        map[string]any{"type": "string"},
					"folder_idx": map[string]any{"type": "integer"},
				},
			},
		},
	}
	required := []string{"title", "summary", "folders", "cluster_assignments", "ext_assignments"}
	if inlineMode {
		faProps := map[string]any{
			"id":         map[string]any{"type": "integer"},
			"folder_idx": map[string]any{"type": "integer"},
		}
		faReq := []string{"id", "folder_idx"}
		if allowInlineName {
			faProps["name"] = map[string]any{"type": "string"}
			faReq = append(faReq, "name")
		}
		optProps["file_assignments"] = map[string]any{
			"type": "array",
			"items": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             faReq,
				"properties":           faProps,
			},
		}
		required = append(required, "file_assignments")
	}

	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "tame_unified_plan",
			"strict": true,
			"schema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"options"},
				"properties": map[string]any{
					"options": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             required,
							"properties":           optProps,
						},
					},
				},
			},
		},
	}
}

func (c *OpenAICompatClient) callStage1(ctx context.Context, msgs []chatMessage, singleOption bool, inlineMode bool, allowInlineName bool) (*stage1Response, string, error) {
	var parsed stage1Response
	model, err := c.callJSONWithFallback(ctx, msgs, stage1JSONSchema(inlineMode, allowInlineName), func(content string) error {
		var tmp stage1Response
		if err := decodeJSONFlexible(content, &tmp); err != nil {
			return err
		}
		if len(tmp.Options) == 0 {
			return errors.New("stage 1 response contained 0 options")
		}
		if singleOption && len(tmp.Options) > 1 {
			tmp.Options = tmp.Options[:1]
		} else if len(tmp.Options) > 3 {
			tmp.Options = tmp.Options[:3]
		}
		parsed = tmp
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return &parsed, model, nil
}

func sanitizeStage1Response(resp *stage1Response, singleOption bool) {
	if singleOption && len(resp.Options) > 1 {
		resp.Options = resp.Options[:1]
	} else if len(resp.Options) > 3 {
		resp.Options = resp.Options[:3]
	}
	for i := range resp.Options {
		opt := &resp.Options[i]
		opt.Title = strings.TrimSpace(opt.Title)
		if opt.Title == "" {
			opt.Title = fmt.Sprintf("Option %d", i+1)
		}
		opt.Summary = strings.TrimSpace(opt.Summary)

		// Sanitize folders while preserving index remap for cluster, extension, and inline file assignments.
		oldToNew := make(map[int]int, len(opt.Folders))
		seen := make(map[string]int, len(opt.Folders))
		cleanFolders := make([]stage1Folder, 0, len(opt.Folders))
		for oldIdx, f := range opt.Folders {
			cleanName, ok := sanitizeFolderName(f.Name)
			if !ok {
				oldToNew[oldIdx] = -1
				continue
			}
			key := strings.ToLower(norm.NFC.String(cleanName))
			if existingIdx, dup := seen[key]; dup {
				oldToNew[oldIdx] = existingIdx
				continue
			}
			newIdx := len(cleanFolders)
			seen[key] = newIdx
			oldToNew[oldIdx] = newIdx
			var cleanEx []string
			for _, ex := range f.Examples {
				if trimmed := strings.TrimSpace(ex); trimmed != "" && len(cleanEx) < 2 {
					cleanEx = append(cleanEx, trimmed)
				}
			}
			cleanFolders = append(cleanFolders, stage1Folder{
				Name:     cleanName,
				Desc:     strings.TrimSpace(f.Desc),
				Examples: cleanEx,
			})
		}
		opt.Folders = cleanFolders

		// Guard against title-structure mismatch: if an option is titled "Nested Tree" / "By Hierarchy"
		// yet contains zero nested ("Parent/Child") folders, relabel honestly as "By Topic".
		titleLow := strings.ToLower(opt.Title)
		if strings.Contains(titleLow, "nested") || strings.Contains(titleLow, "hierarchy") {
			hasNested := false
			for _, f := range opt.Folders {
				if strings.Contains(f.Name, "/") {
					hasNested = true
					break
				}
			}
			if !hasNested {
				opt.Title = "By Topic"
			}
		}

		remapIdx := func(oldIdx int) int {
			if oldIdx < 0 {
				return -1
			}
			if mapped, ok := oldToNew[oldIdx]; ok {
				return mapped
			}
			return -1
		}
		for j := range opt.ClusterAssignments {
			opt.ClusterAssignments[j].FolderIdx = remapIdx(opt.ClusterAssignments[j].FolderIdx)
		}
		for j := range opt.ExtAssignments {
			opt.ExtAssignments[j].FolderIdx = remapIdx(opt.ExtAssignments[j].FolderIdx)
		}
		for j := range opt.FileAssignments {
			opt.FileAssignments[j].FolderIdx = remapIdx(opt.FileAssignments[j].FolderIdx)
		}
	}
}

func sanitizeFolderName(raw string) (string, bool) {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	s = strings.Trim(s, "/")
	if s == "" || s == "." || strings.HasPrefix(s, "/") {
		return "", false
	}
	parts := strings.Split(s, "/")
	cleanParts := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." || p == ".." {
			return "", false
		}
		if scanner.IsProtectedName(p) || scanner.IsMacOSBundle(p) {
			return "", false
		}
		cleanParts = append(cleanParts, p)
	}
	return strings.Join(cleanParts, "/"), true
}

func resolveStage1ClusterAssignments(tax *stage1Response, clusters []PatternCluster) ([]map[string]int, []string) {
	numOpts := len(tax.Options)
	assigns := make([]map[string]int, numOpts)
	for o := 0; o < numOpts; o++ {
		assigns[o] = make(map[string]int, len(clusters))
		for _, ca := range tax.Options[o].ClusterAssignments {
			cid := strings.TrimSpace(ca.ClusterID)
			if cid == "" {
				continue
			}
			if ca.FolderIdx >= -1 && ca.FolderIdx < len(tax.Options[o].Folders) {
				assigns[o][cid] = ca.FolderIdx
			}
		}
	}

	var omitted []string
	for _, cl := range clusters {
		missing := false
		for o := 0; o < numOpts; o++ {
			if _, ok := assigns[o][cl.ID]; !ok {
				missing = true
				break
			}
		}
		if missing {
			omitted = append(omitted, cl.ID)
		}
	}
	return assigns, omitted
}

func resolveStage1InlineAssignments(tax *stage1Response, fileCount int) ([]map[int]stage1FileAssignment, []int) {
	numOpts := len(tax.Options)
	assigns := make([]map[int]stage1FileAssignment, numOpts)
	pureYear := make([]bool, numOpts)
	for o := 0; o < numOpts; o++ {
		_, pureYear[o] = detectPureYearOption(tax.Options[o])
		assigns[o] = make(map[int]stage1FileAssignment, fileCount)
		for _, fa := range tax.Options[o].FileAssignments {
			if fa.ID >= 0 && fa.ID < fileCount && fa.FolderIdx >= -1 && fa.FolderIdx < len(tax.Options[o].Folders) {
				assigns[o][fa.ID] = fa
			}
		}
	}

	var omitted []int
	for id := 0; id < fileCount; id++ {
		missing := false
		for o := 0; o < numOpts; o++ {
			if pureYear[o] {
				continue
			}
			if _, ok := assigns[o][id]; !ok {
				missing = true
				break
			}
		}
		if missing {
			omitted = append(omitted, id)
		}
	}
	return assigns, omitted
}

func resolveStage1ExtAssignments(tax *stage1Response, allowedExts []string) []map[string]int {
	numOpts := len(tax.Options)
	allowed := make(map[string]bool, len(allowedExts))
	for _, e := range allowedExts {
		if IsUnambiguousExt(e) {
			allowed[strings.ToLower(e)] = true
		}
	}
	assigns := make([]map[string]int, numOpts)
	for o := 0; o < numOpts; o++ {
		assigns[o] = make(map[string]int)
		for _, ea := range tax.Options[o].ExtAssignments {
			ext := strings.ToLower(strings.TrimSpace(ea.Ext))
			if !allowed[ext] {
				continue
			}
			if ea.FolderIdx >= -1 && ea.FolderIdx < len(tax.Options[o].Folders) {
				assigns[o][ext] = ea.FolderIdx
			}
		}
	}
	return assigns
}

// --- Stage 2 batch runner ---

func (c *OpenAICompatClient) runStage2BatchWithRetry(
	ctx context.Context,
	req PlanRequest,
	tax *stage1Response,
	llmOptIndices []int,
	chunk []int,
	curMap map[string]string,
) ([]stage2Assignment, error) {
	msgs := buildStage2BatchMessages(req, tax, llmOptIndices, chunk, curMap)
	schema := stage2JSONSchema(req.AllowRename || req.SmartRename)

	var lastItems []stage2Assignment
	for coverageAttempt := 0; coverageAttempt < 2; coverageAttempt++ {
		var parsed stage2Response
		_, err := c.callJSONWithFallback(ctx, msgs, schema, func(content string) error {
			var tmp stage2Response
			if err := decodeJSONFlexible(content, &tmp); err != nil {
				return err
			}
			parsed = tmp
			return nil
		})
		if err != nil {
			return nil, err
		}

		validCount := countValidAssignments(parsed.Assignments, len(chunk), len(llmOptIndices))
		lastItems = parsed.Assignments
		// Require at least 80% valid ID coverage; retry once if below threshold.
		if validCount*5 >= len(chunk)*4 {
			return parsed.Assignments, nil
		}
	}

	validCount := countValidAssignments(lastItems, len(chunk), len(llmOptIndices))
	return nil, fmt.Errorf("batch returned too few valid assignments (%d/%d files)", validCount, len(chunk))
}

func countValidAssignments(items []stage2Assignment, chunkLen int, numOpts int) int {
	seen := make(map[int]bool, len(items))
	for _, it := range items {
		if it.ID >= 0 && it.ID < chunkLen && len(it.F) >= numOpts {
			seen[it.ID] = true
		}
	}
	return len(seen)
}

func buildStage2BatchMessages(req PlanRequest, tax *stage1Response, llmOptIndices []int, chunk []int, curMap map[string]string) []chatMessage {
	type optSpec struct {
		Idx     int      `json:"idx"`
		Title   string   `json:"title"`
		Folders []string `json:"folders"`
	}
	type fileSpec struct {
		ID  int    `json:"id"`
		P   string `json:"p"`
		S   string `json:"s"`
		Y   int    `json:"y"`
		H   string `json:"h,omitempty"`
		RN  bool   `json:"rn,omitempty"`
		Cur string `json:"cur,omitempty"`
	}
	type batchPayload struct {
		Options     []optSpec  `json:"options"`
		Files       []fileSpec `json:"files"`
		AllowRename bool       `json:"allow_rename,omitempty"`
		SmartRename bool       `json:"smart_rename,omitempty"`
		Instruction string     `json:"instruction,omitempty"`
	}

	opts := make([]optSpec, 0, len(llmOptIndices))
	for pos, oIdx := range llmOptIndices {
		o := tax.Options[oIdx]
		fList := make([]string, 0, len(o.Folders))
		for fi, f := range o.Folders {
			detail := f.Desc
			if len(f.Examples) > 0 {
				exStr := "e.g. " + strings.Join(f.Examples, ", ")
				if detail != "" {
					detail += " | " + exStr
				} else {
					detail = exStr
				}
			}
			if detail != "" {
				fList = append(fList, fmt.Sprintf("%d: %s (%s)", fi, f.Name, detail))
			} else {
				fList = append(fList, fmt.Sprintf("%d: %s", fi, f.Name))
			}
		}
		opts = append(opts, optSpec{Idx: pos, Title: o.Title, Folders: fList})
	}

	files := make([]fileSpec, 0, len(chunk))
	for localID, entryIdx := range chunk {
		e := req.Scan.Entries[entryIdx]
		nfc := norm.NFC.String(e.RelPath)
		files = append(files, fileSpec{
			ID:  localID,
			P:   nfc,
			S:   compactSizeHint(e.SizeBytes),
			Y:   ExtractFileYear(nfc, e.ModTime),
			H:   req.DeepHints[e.RelPath],
			RN:  isSmartRenameAllowedForFile(req, e),
			Cur: curMap[e.RelPath],
		})
	}

	payload := batchPayload{
		Options:     opts,
		Files:       files,
		AllowRename: req.AllowRename,
		SmartRename: req.SmartRename,
		Instruction: req.Prompt,
	}

	var sys string
	if req.AllowRename {
		sys = `You are tame (Stage 2: Batch Classifier with Rename).
Classify EVERY file in "files" into the fixed folder list of option 0 using its integer "id" and 0-based folder index (or -1 to keep at root).
Use each folder's description and concrete "e.g." examples plus file size "s", year "y", and content hint "h" (when present) for consistent classification.
You may also provide a cleaner filename (preserving the original extension) in "name", or keep original if already clear.
If "cur" is provided, preserve the file's current folder unless "instruction" implies moving it.
Return ONLY JSON: {"assignments":[{"id":0,"f":[1],"name":"clean_name.pdf"}]}`
	} else {
		smartRenameNote := ""
		if req.SmartRename {
			smartRenameNote = `
6. SMART CRYPTIC RENAME: For files with "rn": true AND a meaningful content hint "h", provide a concise descriptive filename in "name" (preserving exact original extension). For all other files, set "name": "".`
		}
		sys = fmt.Sprintf(`You are tame (Stage 2: Fast Integer-ID Batch Classifier).
Classify EVERY SINGLE file in "files" across ALL %d locked strategies in "options".

Strict rules:
1. Return an assignment entry for EVERY integer "id" from 0 to %d (never skip or duplicate IDs).
2. For each file, "f" MUST be an array of EXACTLY %d integers — one 0-based folder index per option in "options" order. Always pick the closest matching folder index; NEVER use -1 unless no folder remotely fits.
3. Use each folder's description and concrete "e.g." examples (plus filename "p", size "s", year "y", and content hint "h" when present — TRUST "h" over cryptic names like "Safari.pdf" or "1.pdf").
4. Keep related files sharing the same project or topic in the same folder.
5. If "cur" is present (refinement mode), keep the file in its current folder unless "instruction" requests changing it.%s
Return ONLY compact JSON.`, len(llmOptIndices), len(chunk)-1, len(llmOptIndices), smartRenameNote)
	}

	userBytes, _ := json.Marshal(payload)
	return []chatMessage{
		{Role: "system", Content: sys},
		{Role: "user", Content: string(userBytes)},
	}
}

func stage2JSONSchema(allowRename bool) map[string]any {
	itemProps := map[string]any{
		"id": map[string]any{"type": "integer"},
		"f": map[string]any{
			"type":  "array",
			"items": map[string]any{"type": "integer"},
		},
	}
	required := []string{"id", "f"}
	if allowRename {
		itemProps["name"] = map[string]any{"type": "string"}
		required = append(required, "name")
	}
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "tame_batch_assign",
			"strict": true,
			"schema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"assignments"},
				"properties": map[string]any{
					"assignments": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             required,
							"properties":           itemProps,
						},
					},
				},
			},
		},
	}
}

// callJSONWithFallback executes a structured JSON completion with:
//   - automatic temperature stripping for models that only accept default temperature
//   - automatic schema fallback (json_schema -> json_object -> plain JSON)
//   - exponential backoff retries (up to 2) on transient 429 / 5xx HTTP errors
func (c *OpenAICompatClient) callJSONWithFallback(
	ctx context.Context,
	msgs []chatMessage,
	schema map[string]any,
	parseFn func(content string) error,
) (string, error) {
	modes := []map[string]any{
		schema,
		{"type": "json_object"},
		nil,
	}

	temp := defaultTemperatureForModel(c.Model)
	var lastErr error

	for idx := 0; idx < len(modes); idx++ {
		rf := modes[idx]
		var (
			resp       *rawCompletion
			statusCode int
			err        error
		)
		for transientAttempt := 0; transientAttempt < 3; transientAttempt++ {
			body := chatCompletionRequest{
				Model:          c.Model,
				Temperature:    temp,
				Messages:       msgs,
				ResponseFormat: rf,
			}
			resp, statusCode, err = c.doRequest(ctx, body)
			if err == nil {
				break
			}
			if isTransientStatus(statusCode) && transientAttempt < 2 {
				wait := retryBaseDelay * time.Duration(1<<transientAttempt)
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(wait):
					continue
				}
			}
			break
		}

		if err != nil {
			lastErr = err
			if (statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity) &&
				temp != nil && strings.Contains(strings.ToLower(err.Error()), "temperature") {
				temp = nil
				idx--
				continue
			}
			if (statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity) && idx < len(modes)-1 {
				continue
			}
			return "", err
		}

		if strings.EqualFold(resp.FinishReason, "length") {
			return "", errors.New("LLM response truncated by max output token limit (finish_reason=length)")
		}

		if err := parseFn(resp.Content); err != nil {
			lastErr = fmt.Errorf("parse model JSON response: %w", err)
			if idx < len(modes)-1 {
				continue
			}
			return "", lastErr
		}

		modelName := resp.Model
		if modelName == "" {
			modelName = c.Model
		}
		return modelName, nil
	}

	return "", lastErr
}

func isTransientStatus(code int) bool {
	return code == http.StatusTooManyRequests ||
		code == http.StatusInternalServerError ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout
}

func decodeJSONFlexible(content string, dst any) error {
	cleaned := strings.TrimSpace(content)
	if cleaned == "" {
		return errors.New("empty response content")
	}
	if strings.HasPrefix(cleaned, "```") {
		lines := strings.Split(cleaned, "\n")
		if len(lines) >= 2 {
			lines = lines[1:]
			if strings.TrimSpace(lines[len(lines)-1]) == "```" {
				lines = lines[:len(lines)-1]
			}
			cleaned = strings.TrimSpace(strings.Join(lines, "\n"))
		}
	}
	if err := json.Unmarshal([]byte(cleaned), dst); err == nil {
		return nil
	}
	start := strings.IndexByte(cleaned, '{')
	end := strings.LastIndexByte(cleaned, '}')
	if start >= 0 && end > start {
		if err := json.Unmarshal([]byte(cleaned[start:end+1]), dst); err == nil {
			return nil
		}
	}
	return errors.New("could not extract valid JSON object from response")
}

func topExtCounts(counts map[string]int, limit int) map[string]int {
	if len(counts) <= limit {
		return counts
	}
	type kv struct {
		k string
		v int
	}
	list := make([]kv, 0, len(counts))
	for k, v := range counts {
		list = append(list, kv{k: k, v: v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].v != list[j].v {
			return list[i].v > list[j].v
		}
		return list[i].k < list[j].k
	})
	out := make(map[string]int, limit)
	for i := 0; i < limit; i++ {
		out[list[i].k] = list[i].v
	}
	return out
}

func chunkInts(items []int, size int) [][]int {
	if size <= 0 || len(items) == 0 {
		return nil
	}
	chunks := make([][]int, 0, (len(items)+size-1)/size)
	for start := 0; start < len(items); start += size {
		end := start + size
		if end > len(items) {
			end = len(items)
		}
		chunks = append(chunks, items[start:end])
	}
	return chunks
}

// maxFoldersForComplexity computes a soft upper folder ceiling based on effective topic
// diversity (unique files + pattern clusters), never imposing an artificial minimum floor.
func maxFoldersForComplexity(effectiveComplexity int) int {
	switch {
	case effectiveComplexity <= 15:
		return 6
	case effectiveComplexity <= 40:
		return 10
	case effectiveComplexity <= 120:
		return 16
	case effectiveComplexity <= 300:
		return 22
	default:
		return 28
	}
}

func formatOrganizingProgress(done, total, pct int) string {
	if total <= 0 {
		return "Organizing files…"
	}
	if done <= 0 {
		return fmt.Sprintf("Organizing %d files…", total)
	}
	return fmt.Sprintf("Organizing files · %d%% (%d/%d)", pct, done, total)
}
