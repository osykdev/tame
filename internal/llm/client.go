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

// PlanResponse is the parsed raw response returned by an LLM provider.
type PlanResponse struct {
	Summary    string                 `json:"summary"`
	Operations []planner.RawOperation `json:"operations"`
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
	// Roughly 4 bytes per token plus ~150 tokens for response schema & framing overhead.
	return int(math.Ceil(float64(len(raw))/4.0)) + 150
}

// Plan calls the OpenAI-compatible chat completions API with structured JSON outputs
// and automatic graceful fallback for local servers (e.g. Ollama).
func (c *OpenAICompatClient) Plan(ctx context.Context, req PlanRequest) (*PlanResponse, error) {
	if req.Scan == nil || len(req.Scan.Entries) == 0 {
		return &PlanResponse{Summary: "No eligible files to organize.", Operations: []planner.RawOperation{}, Model: c.Model}, nil
	}

	msgs := buildMessages(req)
	modes := []map[string]any{
		jsonSchemaResponseFormat(),
		{"type": "json_object"},
		nil,
	}

	var lastErr error
	for idx, rf := range modes {
		body := chatCompletionRequest{
			Model:          c.Model,
			Temperature:    0.1,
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
	systemPrompt := `You are tame, a safe local directory organizer.
Given file metadata (never file contents) and existing top-level directory names, propose a clean, intuitive folder organization plan.

Strict rules:
1. Return an operation entry for EVERY SINGLE file in the input "files" list (len(operations) must equal len(files)). Never drop or omit files. If a file should remain where it is, set "to" equal to "from".
2. Only include files that exist verbatim in the input "files" list. Never invent files and never delete files.
3. Never use absolute paths, "..", ".git", ".DS_Store", or macOS bundle paths (.app, .pkg, etc.).
4. Only reuse an existing directory from "existing_dirs" if the file genuinely matches that folder's topic or meaning. NEVER force unrelated files into an existing folder just because it exists; create clean, descriptive new folders instead (e.g. matching the language/topic of the files).
5. If "allow_rename" is false, keep every original filename exact (only change its parent folder).
6. If "current_plan" and "refinement_instruction" are provided, refine the existing plan according to the user's instruction while preserving entries marked "user_edited": true.
7. Return ONLY a JSON object with exact shape:
{"summary":"short overall summary","operations":[{"from":"orig.pdf","to":"folder/orig.pdf","reason":"brief rationale"}]}`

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

func jsonSchemaResponseFormat() map[string]any {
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

	var parsed PlanResponse
	if err := json.Unmarshal([]byte(cleaned), &parsed); err == nil && parsed.Operations != nil {
		return &parsed, nil
	}

	// Fallback: extract outermost JSON object if the model added prose around it.
	start := strings.IndexByte(cleaned, '{')
	end := strings.LastIndexByte(cleaned, '}')
	if start >= 0 && end > start {
		sub := cleaned[start : end+1]
		if err := json.Unmarshal([]byte(sub), &parsed); err == nil && parsed.Operations != nil {
			return &parsed, nil
		}
	}

	return nil, fmt.Errorf("could not extract valid plan JSON from response")
}
