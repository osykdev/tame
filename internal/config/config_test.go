package config

import (
	"path/filepath"
	"testing"
)

func TestConfigPrecedenceAndLocalOllama(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")

	if _, err := SetValue(cfgPath, "base_url", "http://localhost:11434/v1"); err != nil {
		t.Fatalf("SetValue base_url: %v", err)
	}
	if _, err := SetValue(cfgPath, "model", "qwen2.5:7b"); err != nil {
		t.Fatalf("SetValue model: %v", err)
	}
	if _, err := SetValue(cfgPath, "max_files", "250"); err != nil {
		t.Fatalf("SetValue max_files: %v", err)
	}

	t.Setenv("TAME_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("TAME_BASE_URL", "")
	t.Setenv("TAME_MODEL", "")

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Model != "qwen2.5:7b" || cfg.MaxFiles != 250 {
		t.Fatalf("unexpected loaded cfg: %+v", cfg)
	}
	// Localhost Ollama must validate without API key
	if err := cfg.ValidateForPlan(); err != nil {
		t.Fatalf("expected localhost Ollama to validate without key: %v", err)
	}

	// Env var precedence: TAME_API_KEY > OPENAI_API_KEY
	t.Setenv("OPENAI_API_KEY", "sk-openai-12345678")
	cfg2, _ := Load(cfgPath)
	if cfg2.APIKey != "sk-openai-12345678" {
		t.Fatalf("expected OPENAI_API_KEY fallback, got %q", cfg2.APIKey)
	}

	t.Setenv("TAME_API_KEY", "sk-tame-99999999")
	cfg3, _ := Load(cfgPath)
	if cfg3.APIKey != "sk-tame-99999999" {
		t.Fatalf("expected TAME_API_KEY to win, got %q", cfg3.APIKey)
	}
	if MaskKey(cfg3.APIKey) != "sk-t...9999" {
		t.Fatalf("unexpected mask: %s", MaskKey(cfg3.APIKey))
	}
}

func TestConfigNonLocalRequiresAPIKey(t *testing.T) {
	t.Setenv("TAME_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	cfg := Default()
	if err := cfg.ValidateForPlan(); err == nil {
		t.Fatal("expected error when non-local endpoint has no API key")
	}
}

func TestConfigPerProviderKeyPersistenceAndResolve(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("TAME_API_KEY", "")

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := Default()
	cfg.BaseURL = "https://api.openai.com/v1"
	cfg.APIKey = "sk-openai-saved"
	cfg.SetProviderKey("openai", "sk-openai-saved")
	cfg.SetProviderKey("gemini", "AIza-gemini-saved")
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := loaded.ResolveProviderKey("openai", "https://api.openai.com/v1"); got != "sk-openai-saved" {
		t.Fatalf("expected openai key, got %q", got)
	}
	if got := loaded.ResolveProviderKey("gemini", "https://generativelanguage.googleapis.com/v1beta/openai"); got != "AIza-gemini-saved" {
		t.Fatalf("expected gemini key, got %q", got)
	}
	if got := loaded.ResolveProviderKey("openrouter", "https://openrouter.ai/api/v1"); got != "" {
		t.Fatalf("expected empty key for unconfigured openrouter, got %q", got)
	}
}
