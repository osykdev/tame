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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

const (
	// LargeBatchSize is the number of unique files classified per parallel Stage 2 request.
	LargeBatchSize = 100

	// LargeRenameBatchSize is used when --rename is active on a large folder.
	LargeRenameBatchSize = 50

	// CloudMaxConcurrency bounds concurrent Stage 2 LLM calls against cloud endpoints.
	CloudMaxConcurrency = 4

	// LocalMaxConcurrency serializes Stage 2 requests against local inference servers (e.g. Ollama).
	LocalMaxConcurrency = 1
)

// retryBaseDelay is overridden in tests for instant retry verification.
var retryBaseDelay = time.Second

// LargePlanStats summarizes how a directory will be processed by the hybrid large-folder engine.
type LargePlanStats struct {
	IsLarge        bool
	TotalFiles     int
	ClusterCount   int
	ClusteredFiles int
	UniqueFiles    int
	BatchCount     int
}

// LargeFolderPlanInfo computes deterministic clustering and batching statistics for Preflight UI.
func LargeFolderPlanInfo(scan *scanner.ScanResult, allowRename bool) LargePlanStats {
	if scan == nil || len(scan.Entries) <= LargeFolderSinglePlanThreshold {
		total := 0
		if scan != nil {
			total = len(scan.Entries)
		}
		return LargePlanStats{IsLarge: false, TotalFiles: total}
	}
	sum := BuildClusterSummary(scan)
	batchSize := LargeBatchSize
	if allowRename {
		batchSize = LargeRenameBatchSize
	}
	batches := 0
	if len(sum.UniqueIndices) > 0 {
		batches = (len(sum.UniqueIndices) + batchSize - 1) / batchSize
	}
	return LargePlanStats{
		IsLarge:        true,
		TotalFiles:     sum.TotalFiles,
		ClusterCount:   len(sum.Clusters),
		ClusteredFiles: sum.ClusteredFiles,
		UniqueFiles:    len(sum.UniqueIndices),
		BatchCount:     batches,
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

func estimateLargePlanTokens(req PlanRequest) int {
	sum := BuildClusterSummary(req.Scan)
	singleOption := req.CurrentPlan != nil || req.AllowRename

	stage1Msgs := buildLargeTaxonomyMessages(req, sum, singleOption, currentDirMap(req.CurrentPlan))
	stage1Raw, _ := json.Marshal(stage1Msgs)
	stage1In := int(math.Ceil(float64(len(stage1Raw)) / 4.0))
	stage1Out := 950
	if singleOption {
		stage1Out = 450
	}

	batchSize := LargeBatchSize
	perFileOut := 10
	if req.AllowRename {
		batchSize = LargeRenameBatchSize
		perFileOut = 26
	}
	uniqueCount := len(sum.UniqueIndices)
	if uniqueCount == 0 {
		return stage1In + stage1Out
	}
	batches := (uniqueCount + batchSize - 1) / batchSize
	// Per batch: ~220 tokens system+taxonomy header + ~18 tokens per file input + compact output.
	stage2Tokens := batches*240 + uniqueCount*(18+perFileOut)
	return stage1In + stage1Out + stage2Tokens
}

// --- Stage 1 wire types ---

type stage1Folder struct {
	Name string `json:"name"`
	Desc string `json:"desc"`
}

type stage1ClusterAssignment struct {
	ClusterID string `json:"cluster_id"`
	FolderIdx int    `json:"folder_idx"`
}

type stage1Option struct {
	Title              string                    `json:"title"`
	Summary            string                    `json:"summary"`
	Folders            []stage1Folder            `json:"folders"`
	ClusterAssignments []stage1ClusterAssignment `json:"cluster_assignments"`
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

// planLarge runs the Hybrid 3-Stage Pipeline (Step 0 clustering -> Stage 1 taxonomy -> Stage 2 parallel ID batches).
func (c *OpenAICompatClient) planLarge(ctx context.Context, req PlanRequest) (*PlanResponse, error) {
	sum := BuildClusterSummary(req.Scan)
	singleOption := req.CurrentPlan != nil || req.AllowRename
	curMap := currentDirMap(req.CurrentPlan)

	emitProgress := func(p PlanProgress) {
		if req.OnProgress != nil {
			req.OnProgress(p)
		}
	}

	stratLabel := "3 folder strategies"
	if singleOption {
		stratLabel = "folder strategy"
	}
	emitProgress(PlanProgress{
		Stage:            "taxonomy",
		Message:          fmt.Sprintf("Stage 1/2 · Designing %s (%d files, %d pattern clusters)…", stratLabel, sum.TotalFiles, len(sum.Clusters)),
		TotalUniqueFiles: len(sum.UniqueIndices),
	})

	// Stage 1: Design taxonomy + assign pattern clusters (retry once if >20% clusters omitted).
	var (
		tax            *stage1Response
		usedModel      string
		clusterAssigns []map[string]int
		uniqueIndices  []int
	)

	for attempt := 0; attempt < 2; attempt++ {
		msgs := buildLargeTaxonomyMessages(req, sum, singleOption, curMap)
		rawTax, modelName, err := c.callStage1(ctx, msgs, singleOption)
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

		// Any remaining omitted clusters are unwrapped into Stage 2 uniqueIndices so nothing is dropped.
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
			sort.Ints(uniqueIndices)
		}
		break
	}

	numOpts := len(tax.Options)
	if numOpts == 0 {
		return nil, errors.New("stage 1 returned no organizational strategies")
	}

	// Prepare final operations slices per option (1:1 indexed by scan.Entries).
	optOps := make([][]planner.RawOperation, numOpts)
	optAssigned := make([][]bool, numOpts)
	optOmitted := make([]int, numOpts)
	for o := 0; o < numOpts; o++ {
		optOps[o] = make([]planner.RawOperation, len(req.Scan.Entries))
		optAssigned[o] = make([]bool, len(req.Scan.Entries))
	}

	// Populate clustered files deterministically from Stage 1 assignments.
	for _, cl := range sum.Clusters {
		// Skip clusters that were unwrapped into uniqueIndices.
		assignedInAll := true
		for o := 0; o < numOpts; o++ {
			if _, ok := clusterAssigns[o][cl.ID]; !ok {
				assignedInAll = false
				break
			}
		}
		if !assignedInAll {
			continue
		}
		for o := 0; o < numOpts; o++ {
			fIdx := clusterAssigns[o][cl.ID]
			for _, entryIdx := range cl.EntryIndices {
				entry := req.Scan.Entries[entryIdx]
				optOps[o][entryIdx] = buildOpFromFolderIdx(entry, tax.Options[o], fIdx, "", "Pattern "+cl.Pattern)
				optAssigned[o][entryIdx] = true
			}
		}
	}

	// Stage 2: Classify remaining unique files in parallel chunks (skip if all files were clustered).
	if len(uniqueIndices) > 0 {
		batchSize := LargeBatchSize
		if req.AllowRename {
			batchSize = LargeRenameBatchSize
		}
		chunks := chunkInts(uniqueIndices, batchSize)
		totalBatches := len(chunks)

		concurrency := CloudMaxConcurrency
		if isLocalEndpoint(c.BaseURL) {
			concurrency = LocalMaxConcurrency
		}
		if concurrency > totalBatches {
			concurrency = totalBatches
		}

		emitProgress(PlanProgress{
			Stage:            "classify",
			Message:          fmt.Sprintf("Stage 2/2 · Classifying unique files · batch 0/%d (0/%d)…", totalBatches, len(uniqueIndices)),
			CompletedBatches: 0,
			TotalBatches:     totalBatches,
			ClassifiedFiles:  0,
			TotalUniqueFiles: len(uniqueIndices),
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
					items, err := c.runStage2BatchWithRetry(batchCtx, req, tax, chunk, curMap)
					if err != nil {
						firstErrMu.Lock()
						if firstErr == nil {
							firstErr = fmt.Errorf("stage 2 batch %d/%d failed: %w", chunkIdx+1, totalBatches, err)
							cancelBatches()
						}
						firstErrMu.Unlock()
						return
					}
					results[chunkIdx] = batchResult{chunkIdx: chunkIdx, items: items}
					doneB := int(completedBatches.Add(1))
					doneF := int(classifiedFiles.Add(int32(len(chunk))))
					emitProgress(PlanProgress{
						Stage:            "classify",
						Message:          fmt.Sprintf("Stage 2/2 · Classifying unique files · batch %d/%d (%d/%d)…", doneB, totalBatches, doneF, len(uniqueIndices)),
						CompletedBatches: doneB,
						TotalBatches:     totalBatches,
						ClassifiedFiles:  doneF,
						TotalUniqueFiles: len(uniqueIndices),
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
				for o := 0; o < numOpts; o++ {
					if !ok || o >= len(assign.F) || assign.F[o] < -1 || assign.F[o] >= len(tax.Options[o].Folders) {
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
						customName = strings.TrimSpace(assign.Name)
					}
					optOps[o][entryIdx] = buildOpFromFolderIdx(entry, tax.Options[o], assign.F[o], customName, "")
					optAssigned[o][entryIdx] = true
				}
			}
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

func buildLargeTaxonomyMessages(req PlanRequest, sum *ClusterSummary, singleOption bool, curMap map[string]string) []chatMessage {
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
		Year      int    `json:"year"`
		CurFolder string `json:"cur_folder,omitempty"`
	}
	type stage1Payload struct {
		FolderLanguage        string           `json:"folder_language"`
		TotalFiles            int              `json:"total_files"`
		ExistingDirs          []string         `json:"existing_dirs"`
		ExtCounts             map[string]int   `json:"ext_counts"`
		YearCounts            map[int]int      `json:"year_counts"`
		Clusters              []clusterPayload `json:"clusters"`
		SampleUniqueFiles     []samplePayload  `json:"sample_unique_files"`
		CurrentFolders        map[string]int   `json:"current_folders,omitempty"`
		Instruction           string           `json:"instruction,omitempty"`
		RefinementInstruction string           `json:"refinement_instruction,omitempty"`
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

	sampleIdxs := StratifiedSampleIndices(req.Scan, sum.UniqueIndices, MaxStage1SampleFiles)
	samples := make([]samplePayload, 0, len(sampleIdxs))
	for _, idx := range sampleIdxs {
		e := req.Scan.Entries[idx]
		nfc := norm.NFC.String(e.RelPath)
		samples = append(samples, samplePayload{
			Name:      nfc,
			Ext:       e.Ext,
			Year:      ExtractFileYear(nfc, e.ModTime),
			CurFolder: curMap[e.RelPath],
		})
	}

	existingDirs := make([]string, 0, len(req.Scan.ExistingDirs))
	for _, d := range req.Scan.ExistingDirs {
		existingDirs = append(existingDirs, norm.NFC.String(d))
	}

	payload := stage1Payload{
		FolderLanguage:    DetectFolderLanguage(req.Scan),
		TotalFiles:        sum.TotalFiles,
		ExistingDirs:      existingDirs,
		ExtCounts:         topExtCounts(sum.ExtCounts, 15),
		YearCounts:        sum.YearCounts,
		Clusters:          clusters,
		SampleUniqueFiles: samples,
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

	var sys string
	if req.CurrentPlan != nil {
		sys = `You are tame, a safe local directory organizer (Stage 1: Refinement Taxonomy Design).
Given current folder counts, pattern clusters (with their cur_folder), sample unique files, and "refinement_instruction", produce EXACTLY 1 refined folder taxonomy and assign EVERY cluster in "clusters" to a folder index.

Strict rules:
1. "title" (1-3 words), "summary", and each folder's "desc" MUST be concise English.
2. ALL folder "name" values MUST be written in "folder_language".
3. Preserve existing folders untouched by "refinement_instruction" whenever appropriate.
4. Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle names (.app, .pkg, etc.).
5. Assign EVERY cluster_id from "clusters" in "cluster_assignments" using 0-based "folder_idx" (or -1 to keep at root).
6. Return ONLY JSON: {"options":[{"title":"Refined","summary":"...","folders":[{"name":"...","desc":"..."}],"cluster_assignments":[{"cluster_id":"C1","folder_idx":0}]}]}`
	} else if singleOption {
		sys = `You are tame, a safe local directory organizer (Stage 1: Taxonomy Design).
Given folder statistics, pattern clusters, and representative unique files, design EXACTLY 1 clean, cohesive folder taxonomy (4-8 folders) and assign EVERY cluster in "clusters" to a folder index.

Strict rules:
1. "title" (1-3 words), "summary", and each folder's "desc" MUST be concise English.
2. ALL folder "name" values MUST be written in "folder_language".
3. Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle names (.app, .pkg, etc.).
4. Assign EVERY cluster_id from "clusters" in "cluster_assignments" using 0-based "folder_idx" (or -1 to keep at root).
5. Return ONLY JSON: {"options":[{"title":"By Topic","summary":"...","folders":[{"name":"...","desc":"..."}],"cluster_assignments":[{"cluster_id":"C1","folder_idx":0}]}]}`
	} else {
		sys = `You are tame, a safe local directory organizer (Stage 1: Multi-Strategy Taxonomy Design for a large folder).
Given folder statistics, repetitive pattern clusters, and representative unique filenames, design EXACTLY 3 genuinely distinct, non-overlapping organizational strategies and assign EVERY cluster in "clusters" to a folder index for each strategy.

Strict rules:
1. MANDATORY LANGUAGE RULE:
   - Every option's "title" (1-3 words, e.g. "By Topic", "Numbered", "By Timeline"), "summary", and every folder's "desc" MUST be concise English.
   - ALL folder "name" values MUST be written in the exact language specified by "folder_language" (e.g. Korean folder names when "folder_language" is "Korean").
2. THREE STRUCTURALLY DIFFERENT STRATEGIES:
   - Option 1 ("By Topic"): 4-8 descriptive semantic domain folders (e.g. separate screenshots, photos, receipts/finance, education/work docs, installers, dev/configs).
   - Option 2 ("Numbered"): 4-7 zero-padded numbered workflow folders ("01_...", "02_...", ...) ordered by priority/category.
   - Option 3 ("By Timeline"): Chronological year folders based on "year_counts" (e.g. "2024년", "2025년", "2026년" when Korean; "2024", "2025", "2026" when English). If all files share a single year, use a third distinct axis (e.g. "By File Format").
3. CLUSTER ASSIGNMENTS:
   - In EVERY option, assign EVERY cluster_id present in "clusters" to a 0-based "folder_idx" (or -1 to keep at root).
   - Make each folder's "desc" clear and concrete so Stage 2 batch classifiers assign remaining unique files consistently.
4. SAFETY:
   - Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle names (.app, .pkg, etc.).
   - Only reuse an existing directory from "existing_dirs" when genuinely matching.
5. Return ONLY JSON: {"options":[{"title":"By Topic","summary":"...","folders":[{"name":"...","desc":"..."}],"cluster_assignments":[{"cluster_id":"C1","folder_idx":0}]}]}`
	}

	userBytes, _ := json.Marshal(payload)
	return []chatMessage{
		{Role: "system", Content: sys},
		{Role: "user", Content: string(userBytes)},
	}
}

func stage1JSONSchema() map[string]any {
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "tame_large_taxonomy",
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
							"required":             []string{"title", "summary", "folders", "cluster_assignments"},
							"properties": map[string]any{
								"title":   map[string]any{"type": "string"},
								"summary": map[string]any{"type": "string"},
								"folders": map[string]any{
									"type": "array",
									"items": map[string]any{
										"type":                 "object",
										"additionalProperties": false,
										"required":             []string{"name", "desc"},
										"properties": map[string]any{
											"name": map[string]any{"type": "string"},
											"desc": map[string]any{"type": "string"},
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
							},
						},
					},
				},
			},
		},
	}
}

func (c *OpenAICompatClient) callStage1(ctx context.Context, msgs []chatMessage, singleOption bool) (*stage1Response, string, error) {
	var parsed stage1Response
	model, err := c.callJSONWithFallback(ctx, msgs, stage1JSONSchema(), func(content string) error {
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

		// Sanitize folders while preserving index remap for cluster_assignments.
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
			cleanFolders = append(cleanFolders, stage1Folder{
				Name: cleanName,
				Desc: strings.TrimSpace(f.Desc),
			})
		}
		opt.Folders = cleanFolders

		for j := range opt.ClusterAssignments {
			oldIdx := opt.ClusterAssignments[j].FolderIdx
			if oldIdx < 0 {
				opt.ClusterAssignments[j].FolderIdx = -1
				continue
			}
			if mapped, ok := oldToNew[oldIdx]; ok {
				opt.ClusterAssignments[j].FolderIdx = mapped
			} else {
				opt.ClusterAssignments[j].FolderIdx = -1
			}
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

// --- Stage 2 batch runner ---

func (c *OpenAICompatClient) runStage2BatchWithRetry(
	ctx context.Context,
	req PlanRequest,
	tax *stage1Response,
	chunk []int,
	curMap map[string]string,
) ([]stage2Assignment, error) {
	msgs := buildStage2BatchMessages(req, tax, chunk, curMap)
	schema := stage2JSONSchema(req.AllowRename)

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

		validCount := countValidAssignments(parsed.Assignments, len(chunk), len(tax.Options))
		lastItems = parsed.Assignments
		// Require at least 80% valid ID coverage; retry once if below threshold.
		if validCount*5 >= len(chunk)*4 {
			return parsed.Assignments, nil
		}
	}

	validCount := countValidAssignments(lastItems, len(chunk), len(tax.Options))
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

func buildStage2BatchMessages(req PlanRequest, tax *stage1Response, chunk []int, curMap map[string]string) []chatMessage {
	type optSpec struct {
		Idx     int      `json:"idx"`
		Title   string   `json:"title"`
		Folders []string `json:"folders"`
	}
	type fileSpec struct {
		ID  int    `json:"id"`
		P   string `json:"p"`
		Y   int    `json:"y"`
		Cur string `json:"cur,omitempty"`
	}
	type batchPayload struct {
		Options     []optSpec  `json:"options"`
		Files       []fileSpec `json:"files"`
		AllowRename bool       `json:"allow_rename,omitempty"`
		Instruction string     `json:"instruction,omitempty"`
	}

	opts := make([]optSpec, 0, len(tax.Options))
	for i, o := range tax.Options {
		fList := make([]string, 0, len(o.Folders))
		for fi, f := range o.Folders {
			if f.Desc != "" {
				fList = append(fList, fmt.Sprintf("%d: %s (%s)", fi, f.Name, f.Desc))
			} else {
				fList = append(fList, fmt.Sprintf("%d: %s", fi, f.Name))
			}
		}
		opts = append(opts, optSpec{Idx: i, Title: o.Title, Folders: fList})
	}

	files := make([]fileSpec, 0, len(chunk))
	for localID, entryIdx := range chunk {
		e := req.Scan.Entries[entryIdx]
		nfc := norm.NFC.String(e.RelPath)
		files = append(files, fileSpec{
			ID:  localID,
			P:   nfc,
			Y:   ExtractFileYear(nfc, e.ModTime),
			Cur: curMap[e.RelPath],
		})
	}

	payload := batchPayload{
		Options:     opts,
		Files:       files,
		AllowRename: req.AllowRename,
		Instruction: req.Prompt,
	}

	var sys string
	if req.AllowRename {
		sys = `You are tame (Stage 2: Batch Classifier with Rename).
Classify EVERY file in "files" into the fixed folder list of option 0 using its integer "id" and 0-based folder index (or -1 to keep at root).
You may also provide a cleaner filename (preserving the original extension) in "name", or omit/keep original if already clear.
If "cur" is provided, preserve the file's current folder unless "instruction" implies moving it.
Return ONLY JSON: {"assignments":[{"id":0,"f":[1],"name":"clean_name.pdf"}]}`
	} else {
		sys = fmt.Sprintf(`You are tame (Stage 2: Fast Integer-ID Batch Classifier).
Classify EVERY SINGLE file in "files" across ALL %d locked strategies in "options".

Strict rules:
1. Return an assignment entry for EVERY integer "id" from 0 to %d (never skip or duplicate IDs).
2. For each file, "f" MUST be an array of EXACTLY %d integers — one 0-based folder index per option (or -1 to keep at root).
3. Use ONLY valid folder indices defined in each option's "folders" list.
4. For timeline/year options, prefer the year in the filename/field "y".
5. If "cur" is present (refinement mode), keep the file in its current folder unless "instruction" requests changing it.
6. Return ONLY compact JSON: {"assignments":[{"id":0,"f":[0,1,2]}]}`, len(tax.Options), len(chunk)-1, len(tax.Options))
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
