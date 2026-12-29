package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// ModelInfo describes a model returned live from an LLM provider API.
type ModelInfo struct {
	ID          string
	DisplayName string
	Created     int64
}

// ListModels fetches available chat-capable models directly from the provider API.
// For Ollama endpoints it tries /api/tags first, then falls back to OpenAI-compatible GET /models.
func ListModels(ctx context.Context, providerID, baseURL, apiKey string, httpClient *http.Client) ([]ModelInfo, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("base URL is empty")
	}
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}

	if strings.EqualFold(providerID, "ollama") {
		models, err := listOllamaTags(ctx, base, client)
		if err == nil && len(models) > 0 {
			return models, nil
		}
		// Fall through to OpenAI-compatible /v1/models if /api/tags failed or returned empty.
		oaiModels, oaiErr := listOpenAICompatModels(ctx, providerID, base, apiKey, client)
		if oaiErr == nil {
			return oaiModels, nil
		}
		if err != nil {
			return nil, fmt.Errorf("connect to Ollama at %s: %w", base, err)
		}
		return nil, oaiErr
	}

	return listOpenAICompatModels(ctx, providerID, base, apiKey, client)
}

func listOllamaTags(ctx context.Context, baseURL string, client *http.Client) ([]ModelInfo, error) {
	tagsURL := strings.TrimSuffix(baseURL, "/v1") + "/api/tags"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tagsURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var decoded struct {
		Models []struct {
			Name       string `json:"name"`
			ModifiedAt string `json:"modified_at"`
		} `json:"models"`
	}
	if err := json.Unmarshal(bodyBytes, &decoded); err != nil {
		return nil, err
	}

	out := make([]ModelInfo, 0, len(decoded.Models))
	for _, m := range decoded.Models {
		id := strings.TrimSpace(m.Name)
		if id == "" || isNonChatModel(id) {
			continue
		}
		var ts int64
		if t, err := time.Parse(time.RFC3339Nano, m.ModifiedAt); err == nil {
			ts = t.Unix()
		}
		out = append(out, ModelInfo{
			ID:          id,
			DisplayName: "Installed in Ollama",
			Created:     ts,
		})
	}
	sortModels(out)
	return out, nil
}

func listOpenAICompatModels(ctx context.Context, providerID, baseURL, apiKey string, client *http.Client) ([]ModelInfo, error) {
	endpoint := baseURL + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create models request: %w", err)
	}
	if k := strings.TrimSpace(apiKey); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch models from %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read models response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(bodyBytes, &apiErr) == nil && apiErr.Error != nil && apiErr.Error.Message != "" {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, apiErr.Error.Message)
		}
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, endpoint)
	}

	var decoded struct {
		Data []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			OwnedBy string `json:"owned_by"`
			Created int64  `json:"created"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bodyBytes, &decoded); err != nil {
		return nil, fmt.Errorf("decode models JSON: %w", err)
	}

	seen := make(map[string]bool, len(decoded.Data))
	out := make([]ModelInfo, 0, len(decoded.Data))
	for _, item := range decoded.Data {
		id := strings.TrimSpace(item.ID)
		// Gemini OpenAI-compat sometimes prefixes IDs with "models/".
		if strings.EqualFold(providerID, "gemini") || strings.Contains(strings.ToLower(baseURL), "googleapis.com") {
			id = strings.TrimPrefix(id, "models/")
		}
		if id == "" || seen[id] || isNonChatModel(id) {
			continue
		}
		// For OpenAI, keep chat-capable families and skip legacy completion-only/internal models.
		if strings.EqualFold(providerID, "openai") && !isOpenAIChatCandidate(id) {
			continue
		}
		seen[id] = true

		desc := strings.TrimSpace(item.Name)
		if desc == "" || strings.EqualFold(desc, id) {
			if item.OwnedBy != "" {
				desc = item.OwnedBy
			}
		}
		out = append(out, ModelInfo{
			ID:          id,
			DisplayName: desc,
			Created:     item.Created,
		})
	}

	sortModels(out)
	return out, nil
}

func isNonChatModel(id string) bool {
	lower := strings.ToLower(id)
	blockedSubstrings := []string{
		"embed",
		"whisper",
		"tts",
		"dall-e",
		"moderation",
		"transcribe",
		"realtime",
		"audio",
		"image",
		"imagen",
		"veo",
		"sora",
		"babbage",
		"davinci",
		"aqa",
		"diarize",
		"search-preview",
	}
	for _, bad := range blockedSubstrings {
		if strings.Contains(lower, bad) {
			return true
		}
	}
	return false
}

func isOpenAIChatCandidate(id string) bool {
	lower := strings.ToLower(id)
	prefixes := []string{"gpt-", "o1", "o3", "o4", "chatgpt-"}
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

func sortModels(models []ModelInfo) {
	sort.Slice(models, func(i, j int) bool {
		if models[i].Created != models[j].Created {
			return models[i].Created > models[j].Created
		}
		return models[i].ID < models[j].ID
	})
}
