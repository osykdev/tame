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
	"strings"
	"time"

	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

// PlanRequest holds all metadata and instructions sent to the LLM provider.
type PlanRequest struct {
	Scan        *scanner.ScanResult
	Prompt      string
	AllowRename bool
	CurrentPlan *planner.Plan // Non-nil when refining an existing plan (TUI `r`).
}

// PlanOption represents one distinct organizational strategy returned by the LLM.
type PlanOption struct {
	Title      string                 `json:"title"`
	Summary    string                 `json:"summary"`
	Folders    []string               `json:"folders,omitempty"`
	Operations []planner.RawOperation `json:"operations"`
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
	Temperature    float64        `json:"temperature"`
	Messages       []chatMessage  `json:"messages"`
	ResponseFormat map[string]any `json:"response_format,omitempty"`
}

type chatCompletionResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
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
	Files                 []fileMetadataPayload `json:"files"`
	ExistingDirs          []string              `json:"existing_dirs"`
	AllowRename           bool                  `json:"allow_rename"`
	Instruction           string                `json:"instruction,omitempty"`
	CurrentPlan           []currentOpPayload    `json:"current_plan,omitempty"`
	RefinementInstruction string                `json:"refinement_instruction,omitempty"`
}

// EstimateTokens computes a deterministic local pre-flight token estimate.
func (c *OpenAICompatClient) EstimateTokens(req PlanRequest) int {
	msgs := buildMessages(req)
	raw, _ := json.Marshal(msgs)
	// Roughly 4 bytes per token plus framing overhead (higher for initial 3-option schema).
	overhead := 180
	if req.CurrentPlan == nil {
		overhead = 320
	}
	return int(math.Ceil(float64(len(raw))/4.0)) + overhead
}

// Plan calls the OpenAI-compatible chat completions API with structured JSON outputs
// and automatic graceful fallback for local servers (e.g. Ollama).
func (c *OpenAICompatClient) Plan(ctx context.Context, req PlanRequest) (*PlanResponse, error) {
	if req.Scan == nil || len(req.Scan.Entries) == 0 {
		return &PlanResponse{
			Options: []PlanOption{{Title: "Default", Summary: "No eligible files to organize.", Operations: []planner.RawOperation{}}},
			Summary: "No eligible files to organize.",
			Model:   c.Model,
		}, nil
	}

	msgs := buildMessages(req)
	schema := multiOptionJSONSchema()
	if req.CurrentPlan != nil {
		schema = singlePlanJSONSchema()
	}

	modes := []map[string]any{
		schema,
		{"type": "json_object"},
		nil,
	}

	var lastErr error
	for idx, rf := range modes {
		body := chatCompletionRequest{
			Model:          c.Model,
			Temperature:    0.2,
			Messages:       msgs,
			ResponseFormat: rf,
		}
		resp, statusCode, err := c.doRequest(ctx, body)
		if err != nil {
			lastErr = err
			// Retry with simpler response_format only on 400/422 format incompatibility.
			if (statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity) && idx < len(modes)-1 {
				continue
			}
			return nil, err
		}

		parsed, err := parsePlanJSON(resp.Content)
		if err != nil {
			lastErr = fmt.Errorf("parse model JSON response: %w", err)
			if idx < len(modes)-1 {
				continue
			}
			return nil, lastErr
		}
		if resp.Model != "" {
			parsed.Model = resp.Model
		} else {
			parsed.Model = c.Model
		}
		return parsed, nil
	}

	return nil, lastErr
}

type rawCompletion struct {
	Content string
	Model   string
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
		Content: decoded.Choices[0].Message.Content,
		Model:   decoded.Model,
	}, httpResp.StatusCode, nil
}

func buildMessages(req PlanRequest) []chatMessage {
	var systemPrompt string
	if req.CurrentPlan != nil {
		systemPrompt = `You are tame, a safe local directory organizer.
Refine the provided "current_plan" according to "refinement_instruction".

Strict rules:
1. Return an operation entry for EVERY SINGLE file in the input "files" list (len(operations) must equal len(files)). Never drop files. If a file should remain at root, set "to" equal to "from".
2. Only include files that exist verbatim in "files". Never invent or delete files.
3. Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle paths (.app, .pkg, etc.).
4. Preserve entries marked "user_edited": true unless impossible.
5. Language rule: "summary" and "reason" MUST be concise English. Proposed folder names in "to" MUST match the primary language of the user's filenames (e.g. Korean folder names for Korean files, English for English files).
6. If "allow_rename" is false, keep every original filename exact (only change its parent folder).
7. Return ONLY a JSON object:
{"summary":"short English summary","operations":[{"from":"orig.pdf","to":"folder/orig.pdf","reason":"brief English rationale"}]}`
	} else {
		systemPrompt = `You are tame, a safe local directory organizer.
Given file metadata (never file contents) and existing top-level directory names, propose EXACTLY 3 genuinely distinct, practical, non-overlapping organizational strategies tailored to this specific folder.

Strict rules:
1. CATEGORY-FIRST DESIGN (CRITICAL):
   - For each option, FIRST design a compact, cohesive list of 3 to 6 unique folder names in "folders" (fewer only if there are fewer than 4 files total), and THEN assign every file in "operations" to one of those folders (or keep at root if truly best).
   - NEVER create one folder per file. Multiple related files MUST share the same folder.
   - For numbered strategies (e.g. "01_...", "02_...", "03_..."), number the CATEGORIES (e.g. 4–5 numbered folders), NEVER individual files, and NEVER repeat the same category name with different numbers (never output "02_기타", "03_기타", "05_기타").
2. SEMANTIC PRECISION & NO LAZY CATCH-ALLS:
   - Avoid dumping recognizable files into a broad "기타" / "Misc" / "Other" folder. Use a catch-all folder ONLY for genuinely opaque filenames (e.g. raw numeric IDs) and keep it small.
   - Read the full meaning of filenames rather than matching a single keyword superficially (for example, a military reserve notice like "예비군_교육훈련" is civic/military administration, NOT school/course education; shopping receipts like "Coupang" are shopping/billing; ".json"/config files are dev/config; browser saves like "Safari" are web clips/downloads).
3. THREE TRULY DIFFERENT DIMENSIONS:
   - The 3 options MUST use meaningfully different organizing axes adapted to the files — e.g. pick 3 distinct axes from: Topic/Domain, Numbered Priority/Category (01_..., 02_...), Timeline/Year (using dates in filenames or modified timestamps), Purpose/Actionability (e.g. Certificates/Official vs Reference vs Config), or Document Type/Source.
   - Choose accurate, tailored English titles (1–3 words) rather than repeating generic labels if a sharper dimension fits the files better.
4. COMPLETENESS & SAFETY:
   - In EACH option, return an operation entry for EVERY SINGLE file in "files" (len(operations) must equal len(files)). Never drop or omit files.
   - Only include files that exist verbatim in "files". Never invent or delete files.
   - Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle paths (.app, .pkg, etc.).
   - Only reuse an existing directory from "existing_dirs" if the file genuinely belongs to that folder's topic. NEVER force unrelated files into an existing folder.
5. LANGUAGE RULE (CRITICAL):
   - Every option's "title" (1–3 words), "summary", and each operation's "reason" MUST ALWAYS be written in concise English.
   - Proposed folder names in "folders" and "to" MUST match the primary language of the user's filenames (e.g. natural Korean folder names like "교육_수료", "공문_행정", "01_공문_행정" when files are predominantly Korean; English folder names when files are English).
6. VERBATIM FILENAMES:
   - If "allow_rename" is false, copy every filename character-for-character verbatim into "to" (never "fix" typos or unusual characters in filenames; only change the parent folder).
7. Return ONLY a JSON object with exact shape:
{"options":[{"title":"By Topic","summary":"Grouped into specific subject categories","folders":["folder_a","folder_b","folder_c"],"operations":[{"from":"orig.pdf","to":"folder_a/orig.pdf","reason":"brief English rationale"}]}]}`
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
		Files:        files,
		ExistingDirs: existingDirs,
		AllowRename:  req.AllowRename,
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
