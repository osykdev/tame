package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse(status int, body any) *http.Response {
	var raw []byte
	switch v := body.(type) {
	case string:
		raw = []byte(v)
	default:
		raw, _ = json.Marshal(v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}
}

func sampleScan() *scanner.ScanResult {
	return &scanner.ScanResult{
		Root: "/tmp/demo",
		Entries: []scanner.FileEntry{
			{RelPath: "receipt.pdf", Name: "receipt.pdf", Ext: ".pdf", SizeBytes: 1200, ModTime: time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)},
			{RelPath: "spec.md", Name: "spec.md", Ext: ".md", SizeBytes: 800, ModTime: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)},
		},
		ExistingDirs: []string{"docs"},
	}
}

func TestOpenAICompatUnifiedInlineFastPathAndEstimate(t *testing.T) {
	var authHeader string
	var calls atomic.Int32
	client := NewOpenAICompatClient("https://mock.local/v1", "gpt-6-luna", "sk-test-key")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			authHeader = r.Header.Get("Authorization")
			if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
				t.Errorf("unexpected path %s", r.URL.Path)
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "gpt-6-luna",
				"choices": []map[string]any{
					{
						"finish_reason": "stop",
						"message": map[string]any{
							"content": `{
								"options": [
									{
										"title": "By Topic",
										"summary": "Grouped by topic",
										"folders": [
											{"name": "finance", "desc": "Financial receipts", "examples": ["receipt.pdf"]},
											{"name": "docs", "desc": "Project docs", "examples": ["spec.md"]}
										],
										"cluster_assignments": [],
										"ext_assignments": [],
										"file_assignments": [{"id": 0, "folder_idx": 0}, {"id": 1, "folder_idx": 1}]
									},
									{
										"title": "Numbered",
										"summary": "Ordered workflow folders",
										"folders": [
											{"name": "01_finance", "desc": "Finance", "examples": ["receipt.pdf"]},
											{"name": "02_docs", "desc": "Docs", "examples": ["spec.md"]}
										],
										"cluster_assignments": [],
										"ext_assignments": [],
										"file_assignments": [{"id": 0, "folder_idx": 0}, {"id": 1, "folder_idx": 1}]
									},
									{
										"title": "By Timeline",
										"summary": "Grouped by year",
										"folders": [
											{"name": "2025", "desc": "Files from 2025", "examples": ["receipt.pdf"]},
											{"name": "2026", "desc": "Files from 2026", "examples": ["spec.md"]}
										],
										"cluster_assignments": [],
										"ext_assignments": [],
										"file_assignments": []
									}
								]
							}`,
						},
					},
				},
			}), nil
		}),
	}

	req := PlanRequest{Scan: sampleScan(), Prompt: "group cleanly"}
	est := client.EstimateTokens(req)
	if est <= 150 {
		t.Fatalf("expected realistic token estimate > 150, got %d", est)
	}

	resp, err := client.Plan(context.Background(), req)
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 single LLM round-trip for <= 40 unique files, got %d", calls.Load())
	}
	if authHeader != "Bearer sk-test-key" {
		t.Errorf("unexpected auth header %q", authHeader)
	}
	if len(resp.Options) != 3 || resp.Options[0].Title != "By Topic" || resp.Options[1].Title != "Numbered" {
		t.Fatalf("expected 3 options with English titles, got %+v", resp.Options)
	}
	if len(resp.Operations) != 2 || resp.Operations[0].To != "finance/receipt.pdf" || resp.Operations[1].To != "docs/spec.md" {
		t.Fatalf("unexpected operations: %+v", resp.Operations)
	}
	// Option 3 (By Timeline) is deterministically resolved in Go even when file_assignments is empty!
	if resp.Options[2].Operations[0].To != "2025/receipt.pdf" || resp.Options[2].Operations[1].To != "2026/spec.md" {
		t.Fatalf("expected deterministic Go timeline on small folder, got %+v", resp.Options[2].Operations)
	}
}

func TestOpenAICompatFallbackFromJSONSchemaToMarkdownFence(t *testing.T) {
	var attempts int32
	client := NewOpenAICompatClient("http://localhost:11434/v1", "qwen3.5:9b", "")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&attempts, 1)
			if n == 1 {
				return jsonResponse(http.StatusBadRequest, `{"error":{"message":"json_schema not supported"}}`), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "qwen3.5:9b",
				"choices": []map[string]any{
					{
						"finish_reason": "stop",
						"message": map[string]any{
							"content": "```json\n{\"options\":[{\"title\":\"By Topic\",\"summary\":\"ok\",\"folders\":[{\"name\":\"receipts\",\"desc\":\"pdf\",\"examples\":[\"receipt.pdf\"]}],\"cluster_assignments\":[],\"ext_assignments\":[],\"file_assignments\":[{\"id\":0,\"folder_idx\":0},{\"id\":1,\"folder_idx\":0}]}]}\n```",
						},
					},
				},
			}), nil
		}),
	}

	resp, err := client.Plan(context.Background(), PlanRequest{Scan: sampleScan()})
	if err != nil {
		t.Fatalf("Plan fallback failed: %v", err)
	}
	if atomic.LoadInt32(&attempts) != 2 {
		t.Errorf("expected 2 attempts (fallback), got %d", attempts)
	}
	if len(resp.Operations) != 2 || resp.Operations[0].To != "receipts/receipt.pdf" {
		t.Fatalf("unexpected fallback ops: %+v", resp.Operations)
	}
}

func TestRefinementPromptIncludesCurrentFoldersAndCurContext(t *testing.T) {
	var seenUserContent string
	client := NewOpenAICompatClient("https://mock.local/v1", "gpt-6-luna", "sk-1")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			var reqBody chatCompletionRequest
			_ = json.Unmarshal(b, &reqBody)
			seenUserContent = reqBody.Messages[1].Content
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "gpt-6-luna",
				"choices": []map[string]any{
					{
						"finish_reason": "stop",
						"message": map[string]any{
							"content": `{"options":[{"title":"Refined","summary":"refined","folders":[{"name":"finance","desc":"merged","examples":["receipt.pdf"]}],"cluster_assignments":[],"ext_assignments":[],"file_assignments":[{"id":0,"folder_idx":0},{"id":1,"folder_idx":0}]}]}`,
						},
					},
				},
			}), nil
		}),
	}

	currPlan := &planner.Plan{
		Operations: []planner.Operation{
			{From: "receipt.pdf", To: "taxes/receipt.pdf", Selected: true, UserEdited: true},
			{From: "spec.md", To: "docs/spec.md", Selected: true},
		},
	}
	_, err := client.Plan(context.Background(), PlanRequest{
		Scan:        sampleScan(),
		Prompt:      "merge into finance",
		CurrentPlan: currPlan,
	})
	if err != nil {
		t.Fatalf("Plan refinement failed: %v", err)
	}
	if !strings.Contains(seenUserContent, `"current_folders"`) ||
		!strings.Contains(seenUserContent, `"refinement_instruction"`) ||
		!strings.Contains(seenUserContent, `"cur_folder":"taxes"`) {
		t.Fatalf("expected refinement fields in unified request payload, got: %s", seenUserContent)
	}
}

func TestUnifiedMessagesNormalizeMacOSNFDAndPreserveRawDiskPath(t *testing.T) {
	nfdFile := norm.NFD.String("수강확인서.pdf")
	nfdDir := norm.NFD.String("결혼식자료")

	scan := &scanner.ScanResult{
		Root: "/tmp/docs",
		Entries: []scanner.FileEntry{
			{RelPath: nfdFile, Name: nfdFile, Ext: ".pdf", SizeBytes: 100, ModTime: time.Now().UTC()},
		},
		ExistingDirs: []string{nfdDir},
	}

	var seenUserContent string
	client := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			var reqBody chatCompletionRequest
			_ = json.Unmarshal(b, &reqBody)
			seenUserContent = reqBody.Messages[1].Content
			return wrapChatJSON(`{"options":[{"title":"By Topic","summary":"ok","folders":[{"name":"교육","desc":"Education","examples":["수강확인서.pdf"]}],"cluster_assignments":[],"ext_assignments":[],"file_assignments":[{"id":0,"folder_idx":0}]}]}`), nil
		}),
	}

	resp, err := client.Plan(context.Background(), PlanRequest{Scan: scan})
	if err != nil {
		t.Fatalf("Plan NFD failed: %v", err)
	}
	if !strings.Contains(seenUserContent, norm.NFC.String("수강확인서.pdf")) {
		t.Errorf("expected NFC filename in prompt, got: %s", seenUserContent)
	}
	if !strings.Contains(seenUserContent, norm.NFC.String("결혼식자료")) {
		t.Errorf("expected NFC existing_dirs in prompt, got: %s", seenUserContent)
	}
	if strings.Contains(seenUserContent, nfdFile) {
		t.Errorf("prompt must not contain raw macOS NFD filename")
	}
	// Integer-ID assembly preserves the exact raw on-disk filename (zero NFD/NFC corruption!)
	if resp.Options[0].Operations[0].From != nfdFile || resp.Options[0].Operations[0].To != "교육/"+nfdFile {
		t.Fatalf("expected raw disk filename preserved in op, got %+v", resp.Options[0].Operations[0])
	}
}

func TestOpenAICompatOmitsAndFallsBackOnUnsupportedTemperature(t *testing.T) {
	okPayload := `{"options":[{"title":"By Topic","summary":"ok","folders":[{"name":"docs","desc":"Docs","examples":["receipt.pdf"]}],"cluster_assignments":[],"ext_assignments":[],"file_assignments":[{"id":0,"folder_idx":0},{"id":1,"folder_idx":0}]}]}`

	// 1. gpt-6-luna must omit temperature on the very first request
	var firstBody string
	c1 := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	c1.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			firstBody = string(b)
			return wrapChatJSON(okPayload), nil
		}),
	}
	if _, err := c1.Plan(context.Background(), PlanRequest{Scan: sampleScan()}); err != nil {
		t.Fatalf("gpt-6-luna Plan failed: %v", err)
	}
	if strings.Contains(firstBody, `"temperature"`) {
		t.Errorf("expected temperature omitted for gpt-6-luna, got: %s", firstBody)
	}

	// 2. Future unknown model rejecting temperature retries cleanly without temperature while keeping json_schema
	var attempts int32
	c2 := NewOpenAICompatClient("https://api.openai.com/v1", "future-reasoner-x", "sk-test")
	c2.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&attempts, 1)
			b, _ := io.ReadAll(r.Body)
			if n == 1 {
				return jsonResponse(http.StatusBadRequest, `{"error":{"message":"Unsupported value: 'temperature' does not support 0.2 with this model."}}`), nil
			}
			if strings.Contains(string(b), `"temperature"`) {
				t.Errorf("retry should omit temperature, got: %s", string(b))
			}
			if !strings.Contains(string(b), `"json_schema"`) {
				t.Errorf("retry should preserve json_schema, got: %s", string(b))
			}
			return wrapChatJSON(okPayload), nil
		}),
	}
	if _, err := c2.Plan(context.Background(), PlanRequest{Scan: sampleScan()}); err != nil {
		t.Fatalf("fallback retry without temperature failed: %v", err)
	}
	if atomic.LoadInt32(&attempts) != 2 {
		t.Errorf("expected 2 attempts, got %d", attempts)
	}
}

func TestUnifiedSchemaAppliesAcrossAllFolderSizes(t *testing.T) {
	entries := make([]scanner.FileEntry, 90)
	for i := range entries {
		name := fmt.Sprintf("IMG_%04d.pdf", i+1)
		entries[i] = scanner.FileEntry{RelPath: name, Name: name, Ext: ".pdf", SizeBytes: 10, ModTime: time.Now().UTC()}
	}
	bigScan := &scanner.ScanResult{Root: "/tmp/big", Entries: entries}

	var seenSchema string
	client := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			seenSchema = string(b)
			return wrapChatJSON(`{"options":[{"title":"By Topic","summary":"unified","folders":[{"name":"Scans","desc":"Scanned PDFs","examples":["IMG_0001.pdf"]}],"cluster_assignments":[{"cluster_id":"C1","folder_idx":0}],"ext_assignments":[]}]}`), nil
		}),
	}

	if _, err := client.Plan(context.Background(), PlanRequest{Scan: bigScan}); err != nil {
		t.Fatalf("large folder Plan failed: %v", err)
	}
	if !strings.Contains(seenSchema, `"tame_unified_plan"`) {
		t.Fatalf("expected unified schema tame_unified_plan, got: %s", seenSchema)
	}
}
