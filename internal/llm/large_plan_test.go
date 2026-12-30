package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
)

func makeLargeTestScan(clusteredCount, uniqueCount int) *scanner.ScanResult {
	t2024 := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	t2026 := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
	entries := make([]scanner.FileEntry, 0, clusteredCount+uniqueCount)
	for i := 0; i < clusteredCount/2; i++ {
		name := fmt.Sprintf("IMG_%04d.HEIC", i+1)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".heic", SizeBytes: 1024, ModTime: t2024})
	}
	for i := clusteredCount / 2; i < clusteredCount; i++ {
		name := fmt.Sprintf("Screenshot 2026-03-15 at 12.%02d.%02d.png", (i/60)%60, i%60)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".png", SizeBytes: 2048, ModTime: t2026})
	}
	for i := 0; i < uniqueCount; i++ {
		// Distinct alphabetic words so they never cluster locally.
		name := fmt.Sprintf("doc_%c%c%c_report.pdf", 'a'+(i/676)%26, 'a'+(i/26)%26, 'a'+i%26)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".pdf", SizeBytes: 512, ModTime: t2026})
	}
	return &scanner.ScanResult{Root: "/tmp/large-test", Entries: entries}
}

func wrapChatJSON(content string) *http.Response {
	payload, _ := json.Marshal(map[string]any{
		"model": "gpt-6-luna",
		"choices": []map[string]any{
			{
				"finish_reason": "stop",
				"message":       map[string]any{"content": content},
			},
		},
	})
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(payload))),
	}
}

func TestLargeFolderHybridPipeline3StrategiesAndProgress(t *testing.T) {
	oldDelay := retryBaseDelay
	retryBaseDelay = time.Millisecond
	defer func() { retryBaseDelay = oldDelay }()

	// 200 clustered files (100 IMG 2024 + 100 Screenshot 2026) + 230 unique files (3 batches: 100, 100, 30)
	scan := makeLargeTestScan(200, 230)

	var stage1Calls, stage2Calls atomic.Int32
	var sawTransientRetry atomic.Int32

	client := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var reqBody chatCompletionRequest
			_ = json.Unmarshal(raw, &reqBody)
			userContent := reqBody.Messages[1].Content

			// Stage 1 detection: contains "clusters"
			if strings.Contains(userContent, `"clusters"`) {
				stage1Calls.Add(1)
				taxJSON := `{
					"options": [
						{
							"title": "By Topic",
							"summary": "Grouped by domain",
							"folders": [
								{"name": "Photos", "desc": "Camera photos"},
								{"name": "Screenshots", "desc": "Screen captures"},
								{"name": "Documents", "desc": "Reports and PDFs"}
							],
							"cluster_assignments": [
								{"cluster_id": "C1", "folder_idx": 0},
								{"cluster_id": "C2", "folder_idx": 1}
							]
						},
						{
							"title": "Numbered",
							"summary": "Ordered workflow",
							"folders": [
								{"name": "01_Media", "desc": "Photos and screenshots"},
								{"name": "02_Docs", "desc": "Reports and PDFs"}
							],
							"cluster_assignments": [
								{"cluster_id": "C1", "folder_idx": 0},
								{"cluster_id": "C2", "folder_idx": 0}
							]
						},
						{
							"title": "By Timeline",
							"summary": "Grouped by year",
							"folders": [
								{"name": "2024", "desc": "Files from 2024"},
								{"name": "2026", "desc": "Files from 2026"}
							],
							"cluster_assignments": [
								{"cluster_id": "C1", "folder_idx": 0},
								{"cluster_id": "C2", "folder_idx": 1}
							]
						}
					]
				}`
				return wrapChatJSON(taxJSON), nil
			}

			// Stage 2: simulate one transient 429 on first call, then return compact ID assignments
			if sawTransientRetry.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"rate limit"}}`)),
				}, nil
			}
			stage2Calls.Add(1)

			var bp struct {
				Files []struct {
					ID int `json:"id"`
				} `json:"files"`
			}
			_ = json.Unmarshal([]byte(userContent), &bp)

	// Intentionally omit 1 file on batch with 30 files to verify safe root fallback + warning.
			// Note: Option 3 (By Timeline: 2024/2026) is resolved deterministically in Go, so Stage 2
			// receives only the 2 semantic options!
			assigns := make([]stage2Assignment, 0, len(bp.Files))
			for _, f := range bp.Files {
				if len(bp.Files) == 30 && f.ID == 29 {
					continue
				}
				assigns = append(assigns, stage2Assignment{ID: f.ID, F: []int{2, 1}})
			}
			outBytes, _ := json.Marshal(stage2Response{Assignments: assigns})
			return wrapChatJSON(string(outBytes)), nil
		}),
	}

	var mu sync.Mutex
	var progressEvents []PlanProgress
	resp, err := client.Plan(context.Background(), PlanRequest{
		Scan: scan,
		OnProgress: func(p PlanProgress) {
			mu.Lock()
			progressEvents = append(progressEvents, p)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("large Plan failed: %v", err)
	}

	if stage1Calls.Load() != 1 {
		t.Fatalf("expected 1 Stage 1 call, got %d", stage1Calls.Load())
	}
	if stage2Calls.Load() != 3 {
		t.Fatalf("expected 3 Stage 2 batch calls (230 unique / 100), got %d", stage2Calls.Load())
	}
	if len(resp.Options) != 3 {
		t.Fatalf("expected 3 strategies preserved on large folder, got %d", len(resp.Options))
	}

	for o, opt := range resp.Options {
		if len(opt.Operations) != len(scan.Entries) {
			t.Fatalf("option %d: expected %d ops, got %d", o, len(scan.Entries), len(opt.Operations))
		}
		if o < 2 {
			if len(opt.Warnings) == 0 || !strings.Contains(opt.Warnings[0], "1 file(s) were left at root") {
				t.Fatalf("option %d: expected missing-ID root warning, got %+v", o, opt.Warnings)
			}
		} else if len(opt.Warnings) != 0 {
			// Option 3 (pure-year By Timeline) is 100% deterministically resolved in Go with 0 omissions!
			t.Fatalf("option %d (pure-year timeline): expected 0 warnings, got %+v", o, opt.Warnings)
		}
	}

	// Verify Option 3 (By Timeline) placed 2024 IMG in 2024/ and 2026 Screenshot in 2026/
	if resp.Options[2].Operations[0].To != "2024/IMG_0001.HEIC" {
		t.Errorf("expected 2024/IMG_0001.HEIC, got %q", resp.Options[2].Operations[0].To)
	}
	if !strings.HasPrefix(resp.Options[2].Operations[100].To, "2026/Screenshot") {
		t.Errorf("expected 2026/Screenshot..., got %q", resp.Options[2].Operations[100].To)
	}

	// Verify progress callbacks fired with clean user-facing text (no internal Stage/cluster/batch jargon)
	if len(progressEvents) < 4 {
		t.Fatalf("expected >= 4 progress events, got %d", len(progressEvents))
	}
	for _, ev := range progressEvents {
		low := strings.ToLower(ev.Message)
		if strings.Contains(low, "stage ") || strings.Contains(low, "cluster") || strings.Contains(low, "batch") {
			t.Errorf("progress message should stay user-friendly without internal jargon: %q", ev.Message)
		}
	}

	// Verify complexity-based upper ceiling scales by effective diversity (not raw count)
	if maxFoldersForComplexity(2) != 6 {
		t.Errorf("homogeneous 2-cluster folder should keep small ceiling 6, got %d", maxFoldersForComplexity(2))
	}
	if maxFoldersForComplexity(280) != 22 {
		t.Errorf("diverse 280-topic folder should allow up to 22 folders, got %d", maxFoldersForComplexity(280))
	}

	// Verify EstimateTokens scales reasonably (not 20x exploded)
	est := client.EstimateTokens(PlanRequest{Scan: scan})
	if est < 1000 || est > 30000 {
		t.Errorf("unexpected large-folder token estimate: %d", est)
	}

	// Verify BuildPlans preserves Option warnings
	plans := planner.BuildPlans(scan, "", []planner.PlanInput{
		{Title: resp.Options[0].Title, Summary: resp.Options[0].Summary, Operations: resp.Options[0].Operations, Warnings: resp.Options[0].Warnings},
	}, planner.DefaultOptions())
	if len(plans[0].Warnings) == 0 {
		t.Errorf("expected planner.BuildPlans to preserve PlanInput.Warnings")
	}
}

func TestLargeFolderPureClusterSkipsStage2(t *testing.T) {
	scan := makeLargeTestScan(200, 0)
	var calls atomic.Int32

	client := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			taxJSON := `{
				"options": [{
					"title": "By Topic",
					"summary": "All clustered",
					"folders": [{"name": "Photos", "desc": "Photos"}, {"name": "Screenshots", "desc": "Screenshots"}],
					"cluster_assignments": [{"cluster_id": "C1", "folder_idx": 0}, {"cluster_id": "C2", "folder_idx": 1}]
				}]
			}`
			return wrapChatJSON(taxJSON), nil
		}),
	}

	resp, err := client.Plan(context.Background(), PlanRequest{Scan: scan})
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected Stage 2 skipped (1 total LLM call), got %d", calls.Load())
	}
	if len(resp.Options[0].Operations) != 200 {
		t.Fatalf("expected 200 ops, got %d", len(resp.Options[0].Operations))
	}
}

func TestLargeFolderFailFastAbortsOnBatchFailure(t *testing.T) {
	oldDelay := retryBaseDelay
	retryBaseDelay = time.Millisecond
	defer func() { retryBaseDelay = oldDelay }()

	scan := makeLargeTestScan(50, 220)
	client := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var reqBody chatCompletionRequest
			_ = json.Unmarshal(raw, &reqBody)
			if strings.Contains(reqBody.Messages[1].Content, `"clusters"`) {
				return wrapChatJSON(`{"options":[{"title":"By Topic","summary":"s","folders":[{"name":"Docs","desc":"d"}],"cluster_assignments":[{"cluster_id":"C1","folder_idx":0},{"cluster_id":"C2","folder_idx":0}]}]}`), nil
			}
			// Always fail Stage 2 with 500
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"server down"}}`)),
			}, nil
		}),
	}

	if _, err := client.Plan(context.Background(), PlanRequest{Scan: scan}); err == nil {
		t.Fatal("expected Plan to fail fast when a Stage 2 batch exhausts retries")
	}
}

func TestLargeFolderRefinementIncludesCurrentFolderContext(t *testing.T) {
	// 100 clustered + 50 unique (>40 inline threshold) -> exercises sticky cur_folder in BOTH Stage 1 & Stage 2!
	scan := makeLargeTestScan(100, 50)
	curOps := make([]planner.Operation, 0, len(scan.Entries))
	for i, e := range scan.Entries {
		curOps = append(curOps, planner.Operation{
			ID:       fmt.Sprintf("op-%d", i),
			From:     e.RelPath,
			To:       "Misc/" + e.RelPath,
			Selected: true,
			Status:   planner.StatusValid,
		})
	}
	curPlan := &planner.Plan{Root: scan.Root, Operations: curOps}

	var sawCurFolderInStage1, sawCurFolderInStage2 bool
	client := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var reqBody chatCompletionRequest
			_ = json.Unmarshal(raw, &reqBody)
			userContent := reqBody.Messages[1].Content
			if strings.Contains(userContent, `"clusters"`) {
				if strings.Contains(userContent, `"cur_folder":"Misc"`) {
					sawCurFolderInStage1 = true
				}
				return wrapChatJSON(`{"options":[{"title":"Refined","summary":"s","folders":[{"name":"Archive","desc":"Archived","examples":["IMG_0001.HEIC"]}],"cluster_assignments":[{"cluster_id":"C1","folder_idx":0},{"cluster_id":"C2","folder_idx":0}],"ext_assignments":[]}]}`), nil
			}
			if strings.Contains(userContent, `"cur":"Misc"`) {
				sawCurFolderInStage2 = true
			}
			assigns := make([]stage2Assignment, 50)
			for i := 0; i < 50; i++ {
				assigns[i] = stage2Assignment{ID: i, F: []int{0}}
			}
			out, _ := json.Marshal(stage2Response{Assignments: assigns})
			return wrapChatJSON(string(out)), nil
		}),
	}

	resp, err := client.Plan(context.Background(), PlanRequest{
		Scan:        scan,
		CurrentPlan: curPlan,
		Prompt:      "move everything from Misc to Archive",
	})
	if err != nil {
		t.Fatalf("large refinement failed: %v", err)
	}
	if !sawCurFolderInStage1 || !sawCurFolderInStage2 {
		t.Fatalf("expected sticky current folder context in both stages, s1=%v s2=%v", sawCurFolderInStage1, sawCurFolderInStage2)
	}
	if len(resp.Options) != 1 || resp.Options[0].Operations[0].To != "Archive/IMG_0001.HEIC" {
		t.Fatalf("unexpected refined plan: %+v", resp.Options[0].Operations[0])
	}
}

func TestLargeFolderFewShotExamplesAndExtFastTrack(t *testing.T) {
	t2026 := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	entries := make([]scanner.FileEntry, 0, 140)
	// 80 clustered IMG files
	for i := 1; i <= 80; i++ {
		name := fmt.Sprintf("IMG_%04d.heic", i)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".heic", SizeBytes: 4096, ModTime: t2026})
	}
	// 15 unique .dmg installers -> eligible for unambiguous ext fast-track (must NOT hit Stage 2!)
	dmgNames := []string{
		"Chrome.dmg", "Slack.dmg", "Docker.dmg", "Zoom.dmg", "Figma.dmg",
		"Linear.dmg", "Notion.dmg", "Arc.dmg", "Raycast.dmg", "OrbStack.dmg",
		"Warp.dmg", "Cursor.dmg", "Blender.dmg", "IINA.dmg", "Zed.dmg",
	}
	for _, n := range dmgNames {
		entries = append(entries, scanner.FileEntry{RelPath: n, Name: n, Ext: ".dmg", SizeBytes: 120 << 20, ModTime: t2026})
	}
	// 45 unique .pdf files (> 40 inline threshold total unique = 60) -> ambiguous ext, MUST go to Stage 2!
	for i := 0; i < 45; i++ {
		n := fmt.Sprintf("doc_%c%c_report.pdf", 'a'+(i/26)%26, 'a'+i%26)
		if i == 0 {
			n = "alpha_contract.pdf"
		} else if i == 1 {
			n = "beta_invoice.pdf"
		}
		entries = append(entries, scanner.FileEntry{RelPath: n, Name: n, Ext: ".pdf", SizeBytes: 24 << 10, ModTime: t2026})
	}

	scan := &scanner.ScanResult{Root: "/tmp/fasttrack", Entries: entries}
	var stage2FileCount int
	var sawFewShotExample, sawSizeHint bool

	client := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(r.Body)
			var reqBody chatCompletionRequest
			_ = json.Unmarshal(raw, &reqBody)
			uc := reqBody.Messages[1].Content

			if strings.Contains(uc, `"clusters"`) {
				return wrapChatJSON(`{
					"options": [{
						"title": "By Topic",
						"summary": "Grouped cleanly",
						"folders": [
							{"name": "Photos", "desc": "Camera photos", "examples": ["IMG_0001.heic"]},
							{"name": "Installers", "desc": "App disk images", "examples": ["Chrome.dmg"]},
							{"name": "Documents", "desc": "PDF docs", "examples": ["alpha_contract.pdf", "beta_invoice.pdf"]}
						],
						"cluster_assignments": [{"cluster_id": "C1", "folder_idx": 0}],
						"ext_assignments": [{"ext": ".dmg", "folder_idx": 1}]
					}]
				}`), nil
			}

			if strings.Contains(uc, "e.g. alpha_contract.pdf, beta_invoice.pdf") {
				sawFewShotExample = true
			}
			if strings.Contains(uc, `"s":"24KB"`) {
				sawSizeHint = true
			}
			var bp struct {
				Files []struct {
					ID int `json:"id"`
				} `json:"files"`
			}
			_ = json.Unmarshal([]byte(uc), &bp)
			stage2FileCount = len(bp.Files)
			assigns := make([]stage2Assignment, len(bp.Files))
			for i, f := range bp.Files {
				assigns[i] = stage2Assignment{ID: f.ID, F: []int{2}}
			}
			out, _ := json.Marshal(stage2Response{Assignments: assigns})
			return wrapChatJSON(string(out)), nil
		}),
	}

	resp, err := client.Plan(context.Background(), PlanRequest{Scan: scan})
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if stage2FileCount != 45 {
		t.Fatalf("expected only 45 ambiguous PDFs in Stage 2 (15 .dmg fast-tracked), got %d", stage2FileCount)
	}
	if !sawFewShotExample || !sawSizeHint {
		t.Fatalf("expected Stage 2 few-shot examples (%v) and size hints (%v)", sawFewShotExample, sawSizeHint)
	}
	// Verify Chrome.dmg went straight to Installers/Chrome.dmg
	if resp.Options[0].Operations[80].To != "Installers/Chrome.dmg" {
		t.Fatalf("expected Installers/Chrome.dmg, got %q", resp.Options[0].Operations[80].To)
	}
}

func TestExtractFileYearRejectsFutureProductCodes(t *testing.T) {
	mod2024 := time.Date(2024, 8, 26, 0, 0, 0, 0, time.UTC)
	if got := ExtractFileYear("2030 매치벨벳 (그레이)_JKB_0484.jpg", mod2024); got != 2024 {
		t.Fatalf("expected product code 2030 ignored in favor of modTime 2024, got %d", got)
	}
	if got := ExtractFileYear("2025_한국사_세특.xlsx", mod2024); got != 2025 {
		t.Fatalf("expected valid year 2025 extracted from filename, got %d", got)
	}
}

func TestSelfAuditSplitsOvercrowdedCatchAllFolderAndDisambiguatesRenames(t *testing.T) {
	t2026 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	entries := make([]scanner.FileEntry, 0, 15)
	ops := make([]planner.RawOperation, 0, 15)
	for i := 0; i < 15; i++ {
		name := fmt.Sprintf("misc_item_%02d.pdf", i)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".pdf", SizeBytes: 1024, ModTime: t2026})
		ops = append(ops, planner.RawOperation{From: name, To: "개인/생활·기타/" + name, Reason: "initial"})
	}
	scan := &scanner.ScanResult{Root: "/tmp/audit", Entries: entries}

	var auditCalled atomic.Int32
	client := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			auditCalled.Add(1)
			return wrapChatJSON(`{
				"new_folders": [{"name": "법률·규정", "desc": "Legal regulations"}],
				"reassignments": [{"id": 0, "folder": "법률·규정"}, {"id": 1, "folder": "법률·규정"}]
			}`), nil
		}),
	}

	tax := &stage1Response{
		Options: []stage1Option{{Title: "Nested Tree", Folders: []stage1Folder{{Name: "개인/생활·기타", Desc: "Misc"}}}},
	}
	optOps := [][]planner.RawOperation{ops}
	err := client.runSelfAuditPass(context.Background(), PlanRequest{Scan: scan}, tax, []map[int]int{nil}, map[int]bool{}, optOps, func(PlanProgress) {})
	if err != nil {
		t.Fatalf("runSelfAuditPass failed: %v", err)
	}
	if auditCalled.Load() != 1 {
		t.Fatalf("expected 1 micro-audit call for catch-all folder with 15 files, got %d", auditCalled.Load())
	}
	if optOps[0][0].To != "법률·규정/misc_item_00.pdf" || optOps[0][1].To != "법률·규정/misc_item_01.pdf" {
		t.Fatalf("expected reassigned files moved to 법률·규정, got %+v %+v", optOps[0][0], optOps[0][1])
	}

	// Verify duplicate smart-renamed destinations auto-disambiguate cleanly.
	dupOps := []planner.RawOperation{
		{From: "1.pdf", To: "영수증/결제내역.pdf"},
		{From: "2.pdf", To: "영수증/결제내역.pdf"},
	}
	disambiguateDuplicateDests(dupOps)
	if dupOps[0].To != "영수증/결제내역.pdf" || dupOps[1].To != "영수증/결제내역_2.pdf" {
		t.Fatalf("expected disambiguated smart-rename dests, got %+v", dupOps)
	}
}
