package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

// PlanProgress reports live stage and batch progress during large-folder planning.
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
	Scan        *scanner.ScanResult
	Prompt      string
	AllowRename bool
	CurrentPlan *planner.Plan // Non-nil when refining an existing plan (TUI `r`).
	OnProgress  func(PlanProgress)
}

// LargeFolderSinglePlanThreshold switches from the single-call path to the hybrid
// 2-stage clustering + parallel integer-ID classification pipeline.
const LargeFolderSinglePlanThreshold = 80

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

type fileMetadataPayload struct {
	Path      string `json:"path"`
	Ext       string `json:"ext"`
	SizeBytes int64  `json:"size_bytes"`
	Modified  string `json:"modified"`
}

type currentOpPayload struct {
	From       string `json:"from"`
	To         string `json:"to"`
	Selected   bool   `json:"selected"`
	UserEdited bool   `json:"user_edited,omitempty"`
}

type userPromptPayload struct {
	FolderLanguage        string                `json:"folder_language"`
	Files                 []fileMetadataPayload `json:"files"`
	ExistingDirs          []string              `json:"existing_dirs"`
	AllowRename           bool                  `json:"allow_rename"`
	Instruction           string                `json:"instruction,omitempty"`
	CurrentPlan           []currentOpPayload    `json:"current_plan,omitempty"`
	RefinementInstruction string                `json:"refinement_instruction,omitempty"`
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

// EstimateTokens computes a deterministic local pre-flight token estimate.
func (c *OpenAICompatClient) EstimateTokens(req PlanRequest) int {
	if req.Scan != nil && len(req.Scan.Entries) > LargeFolderSinglePlanThreshold {
		return estimateLargePlanTokens(req)
	}
	singleMode := req.CurrentPlan != nil
	msgs := buildMessagesWithMode(req, singleMode)
	raw, _ := json.Marshal(msgs)
	// Roughly 4 bytes per token plus framing overhead (higher for initial 3-option schema).
	overhead := 180
	if !singleMode {
		overhead = 320
	}
	return int(math.Ceil(float64(len(raw))/4.0)) + overhead
}

// Plan calls the OpenAI-compatible chat completions API with structured JSON outputs
// and automatic graceful fallback for local servers (e.g. Ollama) and large-folder pipelines.
func (c *OpenAICompatClient) Plan(ctx context.Context, req PlanRequest) (*PlanResponse, error) {
	if req.Scan == nil || len(req.Scan.Entries) == 0 {
		return &PlanResponse{
			Options: []PlanOption{{Title: "Default", Summary: "No eligible files to organize.", Operations: []planner.RawOperation{}}},
			Summary: "No eligible files to organize.",
			Model:   c.Model,
		}, nil
	}

	if len(req.Scan.Entries) > LargeFolderSinglePlanThreshold {
		return c.planLarge(ctx, req)
	}

	singleMode := req.CurrentPlan != nil
	resp, truncated, err := c.planOnce(ctx, req, singleMode)
	if err != nil && truncated && !singleMode {
		// Multi-option response hit finish_reason="length": retry once cleanly with 1 focused strategy.
		fallbackResp, _, fallbackErr := c.planOnce(ctx, req, true)
		if fallbackErr == nil {
			return fallbackResp, nil
		}
		return nil, fmt.Errorf("3-strategy response was truncated (max output tokens) and single-plan fallback failed: %w", fallbackErr)
	}
	return resp, err
}

func (c *OpenAICompatClient) planOnce(ctx context.Context, req PlanRequest, singleMode bool) (*PlanResponse, bool, error) {
	msgs := buildMessagesWithMode(req, singleMode)
	schema := multiOptionJSONSchema()
	if singleMode {
		schema = singlePlanJSONSchema()
	}

	modes := []map[string]any{
		schema,
		{"type": "json_object"},
		nil,
	}

	var lastErr error
	var sawTruncated bool
	temp := defaultTemperatureForModel(c.Model)

	for idx := 0; idx < len(modes); idx++ {
		rf := modes[idx]
		body := chatCompletionRequest{
			Model:          c.Model,
			Temperature:    temp,
			Messages:       msgs,
			ResponseFormat: rf,
		}
		resp, statusCode, err := c.doRequest(ctx, body)
		if err != nil {
			lastErr = err
			// If a model rejects custom temperature, strip temperature and retry the SAME schema mode once.
			if (statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity) &&
				temp != nil && strings.Contains(strings.ToLower(err.Error()), "temperature") {
				temp = nil
				idx--
				continue
			}
			// Retry with simpler response_format only on 400/422 format incompatibility.
			if (statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity) && idx < len(modes)-1 {
				continue
			}
			return nil, sawTruncated, err
		}

		if strings.EqualFold(resp.FinishReason, "length") {
			sawTruncated = true
			return nil, true, errors.New("LLM response truncated by max output token limit (finish_reason=length)")
		}

		parsed, err := parsePlanJSON(resp.Content)
		if err != nil {
			lastErr = fmt.Errorf("parse model JSON response: %w", err)
			if idx < len(modes)-1 {
				continue
			}
			return nil, sawTruncated, lastErr
		}
		if resp.Model != "" {
			parsed.Model = resp.Model
		} else {
			parsed.Model = c.Model
		}
		return parsed, false, nil
	}

	return nil, sawTruncated, lastErr
}

type rawCompletion struct {
	Content      string
	Model        string
	FinishReason string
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

func buildMessages(req PlanRequest) []chatMessage {
	singleMode := req.CurrentPlan != nil || (req.Scan != nil && len(req.Scan.Entries) > LargeFolderSinglePlanThreshold)
	return buildMessagesWithMode(req, singleMode)
}

func buildMessagesWithMode(req PlanRequest, singleMode bool) []chatMessage {
	var systemPrompt string
	if req.CurrentPlan != nil {
		systemPrompt = `You are tame, a safe local directory organizer.
Refine the provided "current_plan" according to "refinement_instruction".

Strict rules:
1. Return an operation entry for EVERY SINGLE file in the input "files" list (len(operations) must equal len(files)). Never drop files. If a file should remain at root, set "to" equal to "from".
2. Only include files that exist verbatim in "files". Never invent or delete files.
3. Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle paths (.app, .pkg, etc.).
4. Preserve entries marked "user_edited": true unless impossible.
5. Language rule: "summary" and "reason" MUST be concise English. Proposed folder names in "to" MUST match "folder_language" in the input JSON.
6. If "allow_rename" is false, keep every original filename exact (only change its parent folder).
7. Return ONLY a JSON object:
{"summary":"short English summary","operations":[{"from":"orig.pdf","to":"folder/orig.pdf","reason":"brief English rationale"}]}`
	} else if singleMode {
		systemPrompt = `You are tame, a safe local directory organizer.
Given file metadata (never file contents), "folder_language", and existing top-level directory names, propose ONE clean, cohesive, practical folder organization plan with 3 to 7 semantic folders.

Strict rules:
1. Return an operation entry for EVERY SINGLE file in "files" (len(operations) must equal len(files)). Never drop or duplicate files.
2. Only include files that exist verbatim in "files". Never invent or delete files.
3. Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle paths (.app, .pkg, etc.).
4. Only reuse an existing directory from "existing_dirs" if the file genuinely matches that folder's topic.
5. Language rule: "summary" and "reason" MUST be concise English. ALL proposed folder names in "to" MUST be written in the language specified by "folder_language".
6. If "allow_rename" is false, copy every original filename character-for-character verbatim into "to".
7. Return ONLY a JSON object:
{"summary":"short English summary","operations":[{"from":"orig.pdf","to":"folder/orig.pdf","reason":"brief English rationale"}]}`
	} else {
		systemPrompt = `You are tame, a safe local directory organizer.
Given file metadata (never file contents), "folder_language", and existing top-level directory names, propose EXACTLY 3 genuinely distinct, practical, non-overlapping organizational strategies tailored to this folder.

Strict rules:
1. MANDATORY LANGUAGE RULE (NEVER VIOLATE):
   - Every option's "title" (1–3 words, e.g. "By Topic", "Numbered", "By Timeline"), "summary", and each operation's "reason" MUST ALWAYS be written in concise English.
   - ALL proposed folder names in "folders" and "to" MUST be written in the exact language specified by "folder_language" in the input JSON (e.g. if "folder_language" is "Korean", write natural Korean folder names like "교육_수료", "병무_행정", "쇼핑_결제", "웹_스크랩", "개발_설정", "01_공문_행정", "2026년" — NEVER English names like "Education Documents" or "Personal Records").
2. THREE STRUCTURALLY DIFFERENT STRATEGIES (NO SYNONYM DUPLICATES):
   - NEVER output two strategies that group the exact same files with synonym folder names (e.g. "By Document Type" vs "By Category" with the same file groups).
   - Design 3 genuinely distinct organizational perspectives adapted to the files:
     * Option 1 (Semantic Topic / Domain): 4–6 specific, descriptive folders when there are >= 8 files. Distinguish clearly between domains — e.g. separate school/education certificates, civic/military notices (such as "예비군" -> military/civic, NOT school education), shopping/receipts ("Coupang"), web saves ("Safari"), dev/config files (".json"/config), and opaque numeric scans. Never dump recognizable items into a lazy "Personal Files" / "기타" bucket.
     * Option 2 (Numbered Category Workflow): Use clean zero-padded numbered CATEGORY folders ("01_...", "02_...", "03_...", "04_...") ordered by importance/workflow (3–6 folders total). Multiple files MUST share each numbered category folder. NEVER create one folder per file, and NEVER repeat the same label with different numbers (no "02_기타", "03_기타").
     * Option 3 (Timeline / Year, or Nested Year/Category): Group chronologically by year (e.g. "2024년", "2025년", "2026년" when Korean; "2024", "2025", "2026" when English) using dates inside filenames first, falling back to "modified". If all files share one year, choose a third distinct axis (e.g. "By Actionability": archive vs reference vs config, or "By File Format").
3. CATEGORY-FIRST TAXONOMY:
   - For each option, FIRST list the 3–6 unique folder names in "folders", THEN assign EVERY file in "operations" into one of those folders (or keep at root).
   - Never output duplicate "from" entries within the same option.
   - Return an operation for EVERY SINGLE file in "files" (len(operations) == len(files)).
4. SAFETY & VERBATIM FILENAMES:
   - Only include files that exist verbatim in "files". Never invent or delete files.
   - Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle paths (.app, .pkg, etc.).
   - Only reuse an existing directory from "existing_dirs" if the file genuinely belongs to that folder's topic.
   - If "allow_rename" is false, copy every filename character-for-character verbatim into "to" (never alter typos or unusual characters).
5. Return ONLY a JSON object with exact shape:
{"options":[{"title":"By Topic","summary":"Grouped into specific subject domains","folders":["folder_a","folder_b","folder_c"],"operations":[{"from":"orig.pdf","to":"folder_a/orig.pdf","reason":"brief English rationale"}]}]}`
	}

	files := make([]fileMetadataPayload, 0, len(req.Scan.Entries))
	for _, e := range req.Scan.Entries {
		files = append(files, fileMetadataPayload{
			Path:      norm.NFC.String(e.RelPath),
			Ext:       e.Ext,
			SizeBytes: e.SizeBytes,
			Modified:  e.ModTime.UTC().Format("2006-01-02"),
		})
	}

	existingDirs := make([]string, 0, len(req.Scan.ExistingDirs))
	for _, d := range req.Scan.ExistingDirs {
		existingDirs = append(existingDirs, norm.NFC.String(d))
	}

	payload := userPromptPayload{
		FolderLanguage: DetectFolderLanguage(req.Scan),
		Files:          files,
		ExistingDirs:   existingDirs,
		AllowRename:    req.AllowRename,
	}

	if req.CurrentPlan != nil {
		curr := make([]currentOpPayload, 0, len(req.CurrentPlan.Operations))
		for _, op := range req.CurrentPlan.Operations {
			curr = append(curr, currentOpPayload{
				From:       norm.NFC.String(op.From),
				To:         norm.NFC.String(op.To),
				Selected:   op.Selected,
				UserEdited: op.UserEdited,
			})
		}
		payload.CurrentPlan = curr
		payload.RefinementInstruction = req.Prompt
	} else {
		payload.Instruction = req.Prompt
	}

	userJSON, _ := json.Marshal(payload)

	return []chatMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: string(userJSON)},
	}
}

func multiOptionJSONSchema() map[string]any {
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "tame_multi_plan",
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
							"required":             []string{"title", "summary", "folders", "operations"},
							"properties": map[string]any{
								"title":   map[string]any{"type": "string"},
								"summary": map[string]any{"type": "string"},
								"folders": map[string]any{
									"type":  "array",
									"items": map[string]any{"type": "string"},
								},
								"operations": map[string]any{
									"type": "array",
									"items": map[string]any{
										"type":                 "object",
										"additionalProperties": false,
										"required":             []string{"from", "to", "reason"},
										"properties": map[string]any{
											"from":   map[string]any{"type": "string"},
											"to":     map[string]any{"type": "string"},
											"reason": map[string]any{"type": "string"},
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

func singlePlanJSONSchema() map[string]any {
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "tame_plan",
			"strict": true,
			"schema": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"summary", "operations"},
				"properties": map[string]any{
					"summary": map[string]any{"type": "string"},
					"operations": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             []string{"from", "to", "reason"},
							"properties": map[string]any{
								"from":   map[string]any{"type": "string"},
								"to":     map[string]any{"type": "string"},
								"reason": map[string]any{"type": "string"},
							},
						},
					},
				},
			},
		},
	}
}

func normalizePlanResponse(parsed *PlanResponse) *PlanResponse {
	if len(parsed.Options) == 0 && parsed.Operations != nil {
		parsed.Options = []PlanOption{
			{
				Title:      "Suggested",
				Summary:    strings.TrimSpace(parsed.Summary),
				Operations: parsed.Operations,
			},
		}
	}
	for i := range parsed.Options {
		parsed.Options[i].Title = strings.TrimSpace(parsed.Options[i].Title)
		if parsed.Options[i].Title == "" {
			parsed.Options[i].Title = fmt.Sprintf("Option %d", i+1)
		}
		parsed.Options[i].Summary = strings.TrimSpace(parsed.Options[i].Summary)
	}
	if len(parsed.Options) > 0 {
		parsed.Summary = parsed.Options[0].Summary
		parsed.Operations = parsed.Options[0].Operations
	}
	return parsed
}

func parsePlanJSON(content string) (*PlanResponse, error) {
	cleaned := strings.TrimSpace(content)
	if cleaned == "" {
		return nil, errors.New("empty response content")
	}

	// Strip optional ```json ... ``` markdown code fences.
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

	tryDecode := func(raw string) (*PlanResponse, bool) {
		var parsed PlanResponse
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return nil, false
		}
		if len(parsed.Options) > 0 || parsed.Operations != nil {
			return normalizePlanResponse(&parsed), true
		}
		return nil, false
	}

	if parsed, ok := tryDecode(cleaned); ok {
		return parsed, nil
	}

	// Fallback: extract outermost JSON object if the model added prose around it.
	start := strings.IndexByte(cleaned, '{')
	end := strings.LastIndexByte(cleaned, '}')
	if start >= 0 && end > start {
		if parsed, ok := tryDecode(cleaned[start : end+1]); ok {
			return parsed, nil
		}
	}

	return nil, fmt.Errorf("could not extract valid plan JSON from response")
}
