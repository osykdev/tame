package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

// PlanProgress reports live stage and batch progress during planning.
type PlanProgress struct {
	Stage            string // "taxonomy" or "classify"
	Message          string
	CompletedBatches int
	TotalBatches     int
	ClassifiedFiles  int
	TotalUniqueFiles int
}

// PlanRequest holds all metadata and instructions sent to the LLM provider.
type PlanRequest struct {
	Scan               *scanner.ScanResult
	Prompt             string
	AllowRename        bool
	SmartRename        bool              // Allow renaming only opaque/unreadable filenames (e.g. Safari.pdf, 1.pdf).
	IgnoreExistingDirs bool              // When true, ignore existing folders and design completely fresh structures.
	DeepHints          map[string]string // Optional PII-redacted local content/metadata snippets keyed by RelPath.
	StyleMemory        []string          // Optional compact preference signals derived from recent applied history.
	CurrentPlan        *planner.Plan     // Non-nil when refining an existing plan (TUI `r`).
	OnProgress         func(PlanProgress)
}

// InlineClassifyThreshold is the maximum number of remaining unique files (after Step 0
// pattern clustering) that Stage 1 classifies inline in a single LLM round-trip.
// Folders with more unique files stream remaining chunks through parallel Stage 2 workers.
const InlineClassifyThreshold = 40

// LargeFolderSinglePlanThreshold is retained as an alias for UI/CLI progress display thresholds.
const LargeFolderSinglePlanThreshold = InlineClassifyThreshold

// PlanOption represents one distinct organizational strategy returned by the LLM.
type PlanOption struct {
	Title      string                 `json:"title"`
	Summary    string                 `json:"summary"`
	Folders    []string               `json:"folders,omitempty"`
	Operations []planner.RawOperation `json:"operations"`
	Warnings   []string               `json:"warnings,omitempty"`
}

// PlanResponse is the parsed raw response returned by an LLM provider.
type PlanResponse struct {
	Options    []PlanOption           `json:"options,omitempty"`
	Summary    string                 `json:"summary,omitempty"`
	Operations []planner.RawOperation `json:"operations,omitempty"`
	Model      string                 `json:"model,omitempty"`
}

// Provider abstracts LLM plan generation and token estimation.
type Provider interface {
	Plan(ctx context.Context, req PlanRequest) (*PlanResponse, error)
	EstimateTokens(req PlanRequest) int
	ModelName() string
}

// OpenAICompatClient calls any OpenAI-compatible /chat/completions endpoint
// (OpenAI, Ollama, OpenRouter, Gemini OpenAI-compat) using Go stdlib net/http.
type OpenAICompatClient struct {
	BaseURL    string
	Model      string
	APIKey     string
	HTTPClient *http.Client
}

// NewOpenAICompatClient constructs a client with a generous timeout suited for local models.
func NewOpenAICompatClient(baseURL, model, apiKey string) *OpenAICompatClient {
	return &OpenAICompatClient{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Model:   strings.TrimSpace(model),
		APIKey:  strings.TrimSpace(apiKey),
		HTTPClient: &http.Client{
			Timeout: 90 * time.Second,
		},
	}
}

func (c *OpenAICompatClient) ModelName() string {
	return c.Model
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionRequest struct {
	Model          string         `json:"model"`
	Temperature    *float64       `json:"temperature,omitempty"`
	Messages       []chatMessage  `json:"messages"`
	ResponseFormat map[string]any `json:"response_format,omitempty"`
}

func defaultTemperatureForModel(model string) *float64 {
	lower := strings.ToLower(strings.TrimSpace(model))
	// Strip provider prefix (e.g. "openai/gpt-5-mini") if present.
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		lower = lower[idx+1:]
	}
	// Reasoning and newer OpenAI families only accept the default temperature (omitted).
	noTempPrefixes := []string{"o1", "o3", "o4", "gpt-5", "gpt-6"}
	for _, p := range noTempPrefixes {
		if strings.HasPrefix(lower, p) {
			return nil
		}
	}
	t := 0.2
	return &t
}

type chatCompletionResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type rawCompletion struct {
	Content      string
	Model        string
	FinishReason string
}

// DetectFolderLanguage infers the preferred folder naming language from the root folder name,
// filenames, and existing subdirectories so mixed ASCII/non-ASCII folders still get native names.
func DetectFolderLanguage(scan *scanner.ScanResult) string {
	if scan == nil {
		return "English"
	}
	var hangulFiles, kanaFiles, hanFiles int
	check := func(s string) (hasHangul, hasKana, hasHan bool) {
		for _, r := range norm.NFC.String(s) {
			switch {
			case unicode.In(r, unicode.Hangul):
				hasHangul = true
			case unicode.In(r, unicode.Hiragana, unicode.Katakana):
				hasKana = true
			case unicode.In(r, unicode.Han):
				hasHan = true
			}
		}
		return
	}

	rootBase := filepath.Base(scan.Root)
	rh, rk, rc := check(rootBase)
	if rh {
		return "Korean"
	}
	if rk {
		return "Japanese"
	}

	for _, e := range scan.Entries {
		h, k, c := check(e.RelPath)
		if h {
			hangulFiles++
		}
		if k {
			kanaFiles++
		}
		if c {
			hanFiles++
		}
	}
	for _, d := range scan.ExistingDirs {
		h, k, c := check(d)
		if h {
			hangulFiles++
		}
		if k {
			kanaFiles++
		}
		if c {
			hanFiles++
		}
	}

	total := max(1, len(scan.Entries))
	if hangulFiles >= 2 || hangulFiles*4 >= total {
		return "Korean"
	}
	if kanaFiles >= 2 || kanaFiles*4 >= total {
		return "Japanese"
	}
	if rc || hanFiles >= 2 || hanFiles*4 >= total {
		return "Chinese"
	}
	return "English"
}

// EstimateTokens computes a deterministic local pre-flight token estimate for the unified engine.
func (c *OpenAICompatClient) EstimateTokens(req PlanRequest) int {
	if req.Scan == nil || len(req.Scan.Entries) == 0 {
		return 0
	}
	return estimateUnifiedPlanTokens(req)
}

// Plan organizes any directory (1 to 5,000+ files) using tame's unified integer-ID algorithm:
//   Step 0: conservative local pattern clustering + unambiguous extension detection
//   Stage 1: taxonomy design (3 strategies) + cluster/fast-track assignment (+ inline file assignment when <= 40 unique files)
//   Stage 2: deterministic pure-year Timeline + parallel integer-ID batch classification for remaining unique files
func (c *OpenAICompatClient) Plan(ctx context.Context, req PlanRequest) (*PlanResponse, error) {
	if req.Scan == nil || len(req.Scan.Entries) == 0 {
		return &PlanResponse{
			Options: []PlanOption{{Title: "Default", Summary: "No eligible files to organize.", Operations: []planner.RawOperation{}}},
			Summary: "No eligible files to organize.",
			Model:   c.Model,
		}, nil
	}
	return c.planUnified(ctx, req)
}

func (c *OpenAICompatClient) doRequest(ctx context.Context, payload chatCompletionRequest) (*rawCompletion, int, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal LLM request: %w", err)
	}

	endpoint := c.BaseURL + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, 0, fmt.Errorf("create HTTP request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}

	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, 0, fmt.Errorf("call LLM endpoint %s: %w", endpoint, err)
	}
	defer httpResp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(httpResp.Body, 4<<20))
	if err != nil {
		return nil, httpResp.StatusCode, fmt.Errorf("read LLM response: %w", err)
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		var apiErr chatCompletionResponse
		if json.Unmarshal(respBytes, &apiErr) == nil && apiErr.Error != nil && apiErr.Error.Message != "" {
			return nil, httpResp.StatusCode, fmt.Errorf("LLM API error (%d): %s", httpResp.StatusCode, apiErr.Error.Message)
		}
		snippet := strings.TrimSpace(string(respBytes))
		if len(snippet) > 240 {
			snippet = snippet[:240] + "..."
		}
		return nil, httpResp.StatusCode, fmt.Errorf("LLM API returned HTTP %d: %s", httpResp.StatusCode, snippet)
	}

	var decoded chatCompletionResponse
	if err := json.Unmarshal(respBytes, &decoded); err != nil {
		return nil, httpResp.StatusCode, fmt.Errorf("decode LLM API response: %w", err)
	}
	if len(decoded.Choices) == 0 {
		return nil, httpResp.StatusCode, errors.New("LLM API returned no choices")
	}

	return &rawCompletion{
		Content:      decoded.Choices[0].Message.Content,
		Model:        decoded.Model,
		FinishReason: decoded.Choices[0].FinishReason,
	}, httpResp.StatusCode, nil
}
