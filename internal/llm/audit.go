package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

const (
	auditCatchAllMinFiles    = 12
	auditOvercrowdedMinFiles = 38
	auditMaxFilesPerOption   = 60
)

type auditFolderTarget struct {
	Folder       string
	EntryIndices []int
	IsCatchAll   bool
}

type auditNewFolder struct {
	Name string `json:"name"`
	Desc string `json:"desc"`
}

type auditReassignment struct {
	ID     int    `json:"id"`
	Folder string `json:"folder"`
	Name   string `json:"name,omitempty"`
}

type auditResponse struct {
	NewFolders    []auditNewFolder    `json:"new_folders"`
	Reassignments []auditReassignment `json:"reassignments"`
}

// runSelfAuditPass inspects each non-timeline strategy after initial classification and
// runs a fast, fail-safe targeted split/outlier audit ONLY on overcrowded or generic
// catch-all folders (e.g. "개인/생활·기타 (51)"), dramatically cutting misc dumps.
func (c *OpenAICompatClient) runSelfAuditPass(
	ctx context.Context,
	req PlanRequest,
	tax *stage1Response,
	yearOptMaps []map[int]int,
	clusteredEntrySet map[int]bool,
	optOps [][]planner.RawOperation,
	emitProgress func(PlanProgress),
) error {
	if req.CurrentPlan != nil || req.Scan == nil || len(optOps) == 0 {
		return nil
	}

	type optionAuditJob struct {
		optIdx  int
		targets []auditFolderTarget
		indices []int
	}

	var jobs []optionAuditJob
	for o := 0; o < len(optOps); o++ {
		if o < len(yearOptMaps) && yearOptMaps[o] != nil {
			continue // Skip deterministic pure-year Timeline options.
		}
		targets := findFoldersToAudit(req.Scan, optOps[o], clusteredEntrySet, !req.IgnoreExistingDirs)
		if len(targets) == 0 {
			continue
		}
		var indices []int
		for _, t := range targets {
			for _, idx := range t.EntryIndices {
				if len(indices) >= auditMaxFilesPerOption {
					break
				}
				indices = append(indices, idx)
			}
		}
		if len(indices) > 0 {
			jobs = append(jobs, optionAuditJob{optIdx: o, targets: targets, indices: indices})
		}
	}
	if len(jobs) == 0 {
		return nil
	}

	emitProgress(PlanProgress{
		Stage:   "audit",
		Message: "Refining overcrowded folders…",
	})

	concurrency := CloudMaxConcurrency
	if isLocalEndpoint(c.BaseURL) {
		concurrency = LocalMaxConcurrency
	}
	if concurrency > len(jobs) {
		concurrency = len(jobs)
	}

	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup

	for _, job := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wg.Add(1)
		go func(j optionAuditJob) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			if ctx.Err() != nil {
				return
			}
			c.auditSingleOption(ctx, req, tax.Options[j.optIdx], j.targets, j.indices, optOps[j.optIdx])
		}(job)
	}
	wg.Wait()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (c *OpenAICompatClient) auditSingleOption(
	ctx context.Context,
	req PlanRequest,
	opt stage1Option,
	targets []auditFolderTarget,
	indices []int,
	ops []planner.RawOperation,
) {
	msgs := buildSelfAuditMessages(req, opt, targets, indices, ops)
	schema := selfAuditJSONSchema(req.SmartRename || req.AllowRename)

	var parsed auditResponse
	_, err := c.callJSONWithFallback(ctx, msgs, schema, func(content string) error {
		var tmp auditResponse
		if err := decodeJSONFlexible(content, &tmp); err != nil {
			return err
		}
		parsed = tmp
		return nil
	})
	if err != nil {
		// Fail-safe: keep the already-valid Stage 1+2 plan if micro-audit fails.
		return
	}

	// Build description lookup for both existing and newly proposed folders.
	folderDesc := make(map[string]string, len(opt.Folders)+len(parsed.NewFolders))
	for _, f := range opt.Folders {
		folderDesc[f.Name] = f.Desc
	}
	for _, nf := range parsed.NewFolders {
		if clean, ok := sanitizeFolderName(nf.Name); ok {
			folderDesc[clean] = strings.TrimSpace(nf.Desc)
		}
	}

	for _, ra := range parsed.Reassignments {
		if ra.ID < 0 || ra.ID >= len(indices) {
			continue
		}
		entryIdx := indices[ra.ID]
		entry := req.Scan.Entries[entryIdx]

		cleanFolder, ok := sanitizeFolderName(ra.Folder)
		if !ok {
			continue
		}

		baseName := path.Base(ops[entryIdx].To)
		if baseName == "" || baseName == "." {
			baseName = path.Base(entry.RelPath)
		}
		if (req.AllowRename || isSmartRenameAllowedForFile(req, entry)) && strings.TrimSpace(ra.Name) != "" {
			if cleaned := sanitizeRenamedBase(ra.Name, entry.RelPath); cleaned != "" {
				baseName = cleaned
			}
		}

		desc := folderDesc[cleanFolder]
		if desc == "" {
			desc = "Refined into " + cleanFolder
		}
		ops[entryIdx] = planner.RawOperation{
			From:   entry.RelPath,
			To:     path.Join(cleanFolder, baseName),
			Reason: desc,
		}
	}
}

func findFoldersToAudit(scan *scanner.ScanResult, ops []planner.RawOperation, clusteredEntrySet map[int]bool, respectExisting bool) []auditFolderTarget {
	type folderBucket struct {
		dir       string
		indices   []int
		extFams   map[string]bool
		isCatch   bool
	}
	buckets := make(map[string]*folderBucket)

	existingDepth2 := make(map[string]bool)
	if respectExisting && scan != nil {
		for _, p := range scan.ReusableDirProfiles() {
			if p.Depth >= 2 {
				existingDepth2[norm.NFC.String(p.RelPath)] = true
			}
		}
	}

	for i, op := range ops {
		if clusteredEntrySet[i] {
			continue // Never break up homogeneous pattern clusters (e.g. 400 camera photos).
		}
		dir := norm.NFC.String(planner.DestDir(op.To))
		if dir == "." || dir == "" || existingDepth2[dir] {
			continue
		}
		b, ok := buckets[dir]
		if !ok {
			b = &folderBucket{
				dir:     dir,
				extFams: make(map[string]bool),
				isCatch: isCatchAllFolderName(dir),
			}
			buckets[dir] = b
		}
		b.indices = append(b.indices, i)
		b.extFams[extFamily(scan.Entries[i].Ext)] = true
	}

	var flagged []auditFolderTarget
	for _, b := range buckets {
		if b.isCatch && len(b.indices) >= auditCatchAllMinFiles {
			flagged = append(flagged, auditFolderTarget{Folder: b.dir, EntryIndices: b.indices, IsCatchAll: true})
		} else if len(b.indices) >= auditOvercrowdedMinFiles && len(b.extFams) >= 2 {
			flagged = append(flagged, auditFolderTarget{Folder: b.dir, EntryIndices: b.indices, IsCatchAll: false})
		}
	}

	// Prioritize catch-all buckets first, then largest count.
	sort.Slice(flagged, func(i, j int) bool {
		if flagged[i].IsCatchAll != flagged[j].IsCatchAll {
			return flagged[i].IsCatchAll
		}
		if len(flagged[i].EntryIndices) != len(flagged[j].EntryIndices) {
			return len(flagged[i].EntryIndices) > len(flagged[j].EntryIndices)
		}
		return flagged[i].Folder < flagged[j].Folder
	})

	if len(flagged) > 1 {
		flagged = flagged[:1]
	}
	return flagged
}

func isCatchAllFolderName(dir string) bool {
	leaf := strings.ToLower(strings.TrimSpace(norm.NFC.String(path.Base(dir))))
	if leaf == "" || leaf == "." {
		return false
	}
	catchWords := []string{
		"기타", "미분류", "확인필요", "생활·기타", "개인 보관", "개인보관",
		"misc", "other", "others", "unsorted", "unknown", "general", "uncategorized", "temp", "etc",
	}
	for _, w := range catchWords {
		if strings.Contains(leaf, w) {
			return true
		}
	}
	return false
}

func buildSelfAuditMessages(
	req PlanRequest,
	opt stage1Option,
	targets []auditFolderTarget,
	indices []int,
	ops []planner.RawOperation,
) []chatMessage {
	type auditFile struct {
		ID  int    `json:"id"`
		P   string `json:"p"`
		Cur string `json:"cur"`
		S   string `json:"s"`
		Y   int    `json:"y"`
		H   string `json:"h,omitempty"`
		RN  bool   `json:"rn,omitempty"`
	}
	type auditPayload struct {
		FolderLanguage  string      `json:"folder_language"`
		StrategyTitle   string      `json:"strategy_title"`
		ExistingFolders []string    `json:"existing_folders"`
		FlaggedFolders  []string    `json:"flagged_folders"`
		Files           []auditFile `json:"files"`
	}

	existing := make([]string, 0, len(opt.Folders))
	for _, f := range opt.Folders {
		existing = append(existing, f.Name)
	}
	flagged := make([]string, 0, len(targets))
	for _, t := range targets {
		flagged = append(flagged, fmt.Sprintf("%s (%d files)", t.Folder, len(t.EntryIndices)))
	}

	files := make([]auditFile, 0, len(indices))
	for localID, entryIdx := range indices {
		e := req.Scan.Entries[entryIdx]
		nfc := norm.NFC.String(e.RelPath)
		files = append(files, auditFile{
			ID:  localID,
			P:   nfc,
			Cur: norm.NFC.String(planner.DestDir(ops[entryIdx].To)),
			S:   compactSizeHint(e.SizeBytes),
			Y:   ExtractFileYear(nfc, e.ModTime),
			H:   req.DeepHints[e.RelPath],
			RN:  isSmartRenameAllowedForFile(req, e),
		})
	}

	payload := auditPayload{
		FolderLanguage:  DetectFolderLanguage(req.Scan),
		StrategyTitle:   opt.Title,
		ExistingFolders: existing,
		FlaggedFolders:  flagged,
		Files:           files,
	}

	sys := `You are tame (Self-Audit & Overcrowded Folder Refinement Pass).
The folders in "flagged_folders" accumulated too many mixed or catch-all files.
Inspect every file in "files" (using its filename "p", size "s", year "y", and content hint "h" when present) and:
1. Split distinct subtopics out of catch-all/overcrowded folders into 2-4 crisp, MUTUALLY EXCLUSIVE folders in "new_folders" (matching the language in "folder_language" and the naming style of "existing_folders" — e.g. keep numbered prefixes if existing_folders are numbered, or clean 2-level "Parent/Subtopic" if existing_folders are nested).
2. NO OVERLAPPING OR MICRO-SPLIT SIBLINGS: NEVER create multiple sibling folders that repeat the same core topic keyword or overlap conceptually (e.g. NEVER split into "생활/금융·계좌", "생활/금융·대출", and "생활/금융·주거" — keep orthogonal buckets like "생활/금융·세무" and "생활/주거·부동산" instead). Avoid tiny 2-3 file fragments when a cleaner shared folder fits.
3. Rescue any obvious outliers (e.g. a quote/receipt PNG stuck in a photos folder, a legal regulation PDF stuck in Misc, a business plan stuck in Personal) into either an existing folder or a new folder.
4. When splitting a catch-all folder ("기타", "미분류", "Misc", etc.), move ALL files into proper topic folders so no 2-3 stragglers remain behind in a half-empty catch-all folder. Otherwise only include files in "reassignments" that should move to a better folder (or get renamed if "rn": true).
5. NEVER use "..", absolute paths, ".git", ".DS_Store", or macOS bundle names.
6. Return ONLY JSON: {"new_folders":[{"name":"...","desc":"short English desc"}],"reassignments":[{"id":0,"folder":"..."}]}`

	userBytes, _ := json.Marshal(payload)
	return []chatMessage{
		{Role: "system", Content: sys},
		{Role: "user", Content: string(userBytes)},
	}
}

func selfAuditJSONSchema(includeName bool) map[string]any {
	reassignProps := map[string]any{
		"id":     map[string]any{"type": "integer"},
		"folder": map[string]any{"type": "string"},
	}
	reassignReq := []string{"id", "folder"}
	if includeName {
		reassignProps["name"] = map[string]any{"type": "string"}
		reassignReq = append(reassignReq, "name")
	}
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "tame_audit_split",
			"strict": true,
			"schema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"new_folders", "reassignments"},
				"properties": map[string]any{
					"new_folders": map[string]any{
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
					"reassignments": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             reassignReq,
							"properties":           reassignProps,
						},
					},
				},
			},
		},
	}
}
