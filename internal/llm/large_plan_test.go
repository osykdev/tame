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
			assigns := make([]stage2Assignment, 0, len(bp.Files))
			for _, f := range bp.Files {
				if len(bp.Files) == 30 && f.ID == 29 {
					continue
				}
				assigns = append(assigns, stage2Assignment{ID: f.ID, F: []int{2, 1, 1}})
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
		if len(opt.Warnings) == 0 || !strings.Contains(opt.Warnings[0], "1 file(s) were left at root") {
			t.Fatalf("option %d: expected missing-ID root warning, got %+v", o, opt.Warnings)
		}
	}

	// Verify Option 3 (By Timeline) placed 2024 IMG in 2024/ and 2026 Screenshot in 2026/
	if resp.Options[2].Operations[0].To != "2024/IMG_0001.HEIC" {
		t.Errorf("expected 2024/IMG_0001.HEIC, got %q", resp.Options[2].Operations[0].To)
	}
	if !strings.HasPrefix(resp.Options[2].Operations[100].To, "2026/Screenshot") {
		t.Errorf("expected 2026/Screenshot..., got %q", resp.Options[2].Operations[100].To)
	}

	// Verify progress callbacks fired for taxonomy + all 3 batches
	if len(progressEvents) < 4 {
		t.Fatalf("expected >= 4 progress events, got %d", len(progressEvents))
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
	scan := makeLargeTestScan(100, 10)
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
				return wrapChatJSON(`{"options":[{"title":"Refined","summary":"s","folders":[{"name":"Archive","desc":"Archived"}],"cluster_assignments":[{"cluster_id":"C1","folder_idx":0},{"cluster_id":"C2","folder_idx":0}]}]}`), nil
			}
			if strings.Contains(userContent, `"cur":"Misc"`) {
				sawCurFolderInStage2 = true
			}
			assigns := make([]stage2Assignment, 10)
			for i := 0; i < 10; i++ {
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
