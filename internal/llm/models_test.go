package llm

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestListModelsOpenAIFiltersNonChatAndSortsNewestFirst(t *testing.T) {
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/models") {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			if r.Header.Get("Authorization") != "Bearer sk-live" {
				t.Errorf("missing bearer auth: %q", r.Header.Get("Authorization"))
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"data": []map[string]any{
					{"id": "text-embedding-3-small", "created": 900},
					{"id": "whisper-1", "created": 950},
					{"id": "dall-e-3", "created": 960},
					{"id": "gpt-4o-mini", "created": 1000, "owned_by": "openai"},
					{"id": "gpt-5-mini", "created": 2000, "owned_by": "openai"},
					{"id": "o4-mini", "created": 1500, "owned_by": "openai"},
				},
			}), nil
		}),
	}

	models, err := ListModels(context.Background(), "openai", "https://api.openai.com/v1", "sk-live", httpClient)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	if len(models) != 3 {
		t.Fatalf("expected 3 chat models, got %+v", models)
	}
	if models[0].ID != "gpt-5-mini" || models[1].ID != "o4-mini" || models[2].ID != "gpt-4o-mini" {
		t.Fatalf("expected newest-first sort, got %+v", models)
	}
}

func TestListModelsGeminiStripsModelsPrefix(t *testing.T) {
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, map[string]any{
				"data": []map[string]any{
					{"id": "models/gemini-2.5-flash"},
					{"id": "models/text-embedding-004"},
					{"id": "models/gemini-3-pro"},
				},
			}), nil
		}),
	}

	models, err := ListModels(context.Background(), "gemini", "https://generativelanguage.googleapis.com/v1beta/openai", "AIza-key", httpClient)
	if err != nil {
		t.Fatalf("ListModels gemini: %v", err)
	}
	if len(models) != 2 || models[0].ID != "gemini-2.5-flash" || models[1].ID != "gemini-3-pro" {
		t.Fatalf("unexpected gemini models: %+v", models)
	}
}

func TestListModelsOllamaTags(t *testing.T) {
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/api/tags") {
				t.Errorf("expected /api/tags for Ollama, got %s", r.URL.Path)
			}
			return jsonResponse(http.StatusOK, map[string]any{
				"models": []map[string]any{
					{"name": "qwen2.5:7b", "modified_at": "2026-12-20T10:00:00Z"},
					{"name": "nomic-embed-text:latest", "modified_at": "2026-12-21T10:00:00Z"},
					{"name": "llama3.3:latest", "modified_at": "2026-12-28T10:00:00Z"},
				},
			}), nil
		}),
	}

	models, err := ListModels(context.Background(), "ollama", "http://localhost:11434/v1", "", httpClient)
	if err != nil {
		t.Fatalf("ListModels ollama: %v", err)
	}
	if len(models) != 2 || models[0].ID != "llama3.3:latest" || models[1].ID != "qwen2.5:7b" {
		t.Fatalf("unexpected ollama models: %+v", models)
	}
}

func TestListModelsPropagatesAPIAuthError(t *testing.T) {
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusUnauthorized, `{"error":{"message":"Incorrect API key provided"}}`), nil
		}),
	}

	_, err := ListModels(context.Background(), "openai", "https://api.openai.com/v1", "bad-key", httpClient)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected HTTP 401 error, got %v", err)
	}
}
