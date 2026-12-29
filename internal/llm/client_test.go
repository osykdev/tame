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
			{RelPath: "receipt.pdf", Name: "receipt.pdf", Ext: ".pdf", SizeBytes: 1200, ModTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
			{RelPath: "spec.md", Name: "spec.md", Ext: ".md", SizeBytes: 800, ModTime: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)},
		},
		ExistingDirs: []string{"docs"},
	}
}

func TestOpenAICompatStructuredSuccessAndEstimate(t *testing.T) {
	var authHeader string
	client := NewOpenAICompatClient("https://mock.local/v1", "gpt-4o-mini", "sk-test-key")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			authHeader = r.Header.Get("Authorization")
			if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
				t.Errorf("unexpected path %s", r.URL.Path)
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "gpt-4o-mini",
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"content": `{"options":[{"title":"By Topic","summary":"Grouped by topic","operations":[{"from":"receipt.pdf","to":"finance/receipt.pdf","reason":"financial receipt"},{"from":"spec.md","to":"docs/spec.md","reason":"reuse existing docs folder"}]},{"title":"Numbered","summary":"Ordered numbered folders","operations":[{"from":"receipt.pdf","to":"01_finance/receipt.pdf","reason":"numbered finance"},{"from":"spec.md","to":"02_docs/spec.md","reason":"numbered docs"}]},{"title":"By Year","summary":"Grouped by year","operations":[{"from":"receipt.pdf","to":"2026/receipt.pdf","reason":"2026 file"},{"from":"spec.md","to":"2026/spec.md","reason":"2026 file"}]}]}`,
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
	if authHeader != "Bearer sk-test-key" {
		t.Errorf("unexpected auth header %q", authHeader)
	}
	if len(resp.Options) != 3 || resp.Options[0].Title != "By Topic" || resp.Options[1].Title != "Numbered" {
		t.Fatalf("expected 3 options with English titles, got %+v", resp.Options)
	}
	if len(resp.Operations) != 2 || resp.Operations[0].To != "finance/receipt.pdf" {
		t.Fatalf("unexpected operations: %+v", resp.Operations)
	}
}

func TestOpenAICompatFallbackFromJSONSchemaToMarkdownFence(t *testing.T) {
	var attempts int32
	client := NewOpenAICompatClient("http://localhost:11434/v1", "qwen2.5:7b", "")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&attempts, 1)
			if n == 1 {
				return jsonResponse(http.StatusBadRequest, `{"error":{"message":"json_schema not supported"}}`), nil
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "qwen2.5:7b",
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"content": "```json\n{\"summary\":\"ok\",\"operations\":[{\"from\":\"receipt.pdf\",\"to\":\"receipts/receipt.pdf\",\"reason\":\"pdf\"}]}\n```",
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
	if len(resp.Operations) != 1 || resp.Operations[0].To != "receipts/receipt.pdf" {
		t.Fatalf("unexpected fallback ops: %+v", resp.Operations)
	}
}

func TestRefinementPromptIncludesCurrentPlan(t *testing.T) {
	var seenBody string
	client := NewOpenAICompatClient("https://mock.local/v1", "gpt-4o-mini", "sk-1")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			seenBody = string(b)
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "gpt-4o-mini",
				"choices": []map[string]any{
					{"message": map[string]any{"content": `{"summary":"refined","operations":[{"from":"receipt.pdf","to":"finance/receipt.pdf","reason":"merged"}]}`}},
				},
			}), nil
		}),
	}

	currPlan := &planner.Plan{
		Operations: []planner.Operation{
			{From: "receipt.pdf", To: "taxes/receipt.pdf", Selected: true, UserEdited: true},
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
	if !strings.Contains(seenBody, "current_plan") || !strings.Contains(seenBody, "refinement_instruction") || !strings.Contains(seenBody, "user_edited") {
		t.Fatalf("expected refinement fields in request body, got: %s", seenBody)
	}
}

func TestBuildMessagesNormalizesMacOSNFDToNFC(t *testing.T) {
	nfdFile := norm.NFD.String("수강확인서.pdf")
	nfdDir := norm.NFD.String("결혼식자료")

	scan := &scanner.ScanResult{
		Root: "/tmp/docs",
		Entries: []scanner.FileEntry{
			{RelPath: nfdFile, Name: nfdFile, Ext: ".pdf", SizeBytes: 100, ModTime: time.Now().UTC()},
		},
		ExistingDirs: []string{nfdDir},
	}

	msgs := buildMessages(PlanRequest{Scan: scan})
	userContent := msgs[1].Content
	if !strings.Contains(userContent, norm.NFC.String("수강확인서.pdf")) {
		t.Errorf("expected NFC filename in prompt, got: %s", userContent)
	}
	if !strings.Contains(userContent, norm.NFC.String("결혼식자료")) {
		t.Errorf("expected NFC existing_dirs in prompt, got: %s", userContent)
	}
	if strings.Contains(userContent, nfdFile) {
		t.Errorf("prompt must not contain raw macOS NFD filename")
	}
}

func TestOpenAICompatOmitsAndFallsBackOnUnsupportedTemperature(t *testing.T) {
	// 1. gpt-6-luna must omit temperature on the very first request
	var firstBody string
	c1 := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-6-luna", "sk-test")
	c1.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			firstBody = string(b)
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "gpt-6-luna",
				"choices": []map[string]any{
					{"message": map[string]any{"content": `{"options":[{"title":"By Topic","summary":"ok","folders":["docs"],"operations":[{"from":"receipt.pdf","to":"docs/receipt.pdf","reason":"r"}]}]}`}},
				},
			}), nil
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
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "future-reasoner-x",
				"choices": []map[string]any{
					{"message": map[string]any{"content": `{"options":[{"title":"By Topic","summary":"ok","folders":["docs"],"operations":[{"from":"receipt.pdf","to":"docs/receipt.pdf","reason":"r"}]}]}`}},
				},
			}), nil
		}),
	}
	if _, err := c2.Plan(context.Background(), PlanRequest{Scan: sampleScan()}); err != nil {
		t.Fatalf("fallback retry without temperature failed: %v", err)
	}
	if atomic.LoadInt32(&attempts) != 2 {
		t.Errorf("expected 2 attempts, got %d", attempts)
	}
}

func TestTruncatedFinishReasonFallsBackToSinglePlan(t *testing.T) {
	var attempts int32
	client := NewOpenAICompatClient("https://api.openai.com/v1", "gpt-4o-mini", "sk-test")
	client.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&attempts, 1)
			b, _ := io.ReadAll(r.Body)
			if n == 1 {
				// First attempt asks for 3 strategies (multi_plan) and simulates finish_reason="length"
				if !strings.Contains(string(b), `"tame_multi_plan"`) {
					t.Errorf("expected first attempt to use multi-option schema")
				}
				return jsonResponse(http.StatusOK, map[string]any{
					"model": "gpt-4o-mini",
					"choices": []map[string]any{
						{"finish_reason": "length", "message": map[string]any{"content": `{"options":[{"title":"By Topic","summary":"cut off`}},
					},
				}), nil
			}
			// Fallback attempt must switch cleanly to single-plan schema ("tame_plan")
			if !strings.Contains(string(b), `"tame_plan"`) {
				t.Errorf("expected fallback attempt to use single-plan schema, got: %s", string(b))
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "gpt-4o-mini",
				"choices": []map[string]any{
					{"finish_reason": "stop", "message": map[string]any{"content": `{"summary":"single plan ok","operations":[{"from":"receipt.pdf","to":"finance/receipt.pdf","reason":"r"}]}`}},
				},
			}), nil
		}),
	}

	resp, err := client.Plan(context.Background(), PlanRequest{Scan: sampleScan()})
	if err != nil {
		t.Fatalf("expected fallback to succeed, got: %v", err)
	}
	if atomic.LoadInt32(&attempts) != 2 || len(resp.Options) != 1 || resp.Options[0].Operations[0].To != "finance/receipt.pdf" {
		t.Fatalf("unexpected fallback result: attempts=%d resp=%+v", attempts, resp)
	}
}

func TestLargeFolderAutoUsesHybridPipeline(t *testing.T) {
	entries := make([]scanner.FileEntry, LargeFolderSinglePlanThreshold+5)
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
			return jsonResponse(http.StatusOK, map[string]any{
				"model": "gpt-6-luna",
				"choices": []map[string]any{
					{"finish_reason": "stop", "message": map[string]any{"content": `{"options":[{"title":"By Topic","summary":"large folder hybrid","folders":[{"name":"Scans","desc":"Scanned PDFs"}],"cluster_assignments":[{"cluster_id":"C1","folder_idx":0}]}]}`}},
				},
			}), nil
		}),
	}

	if _, err := client.Plan(context.Background(), PlanRequest{Scan: bigScan}); err != nil {
		t.Fatalf("large folder Plan failed: %v", err)
	}
	if !strings.Contains(seenSchema, `"tame_large_taxonomy"`) || strings.Contains(seenSchema, `"tame_multi_plan"`) {
		t.Fatalf("expected large folder (>80 files) to use hybrid taxonomy schema, got: %s", seenSchema)
	}
}
