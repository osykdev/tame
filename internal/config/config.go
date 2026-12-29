package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/osykdev/tame/internal/scanner"
	"gopkg.in/yaml.v3"
)

const (
	DefaultProvider       = "openai-compatible"
	DefaultBaseURL        = "https://api.openai.com/v1"
	DefaultModel          = "gpt-6-luna"
	legacyDefaultMaxFiles = 500
)

// Config holds tame's LLM provider and safety configuration.
type Config struct {
	Provider     string            `yaml:"provider" json:"provider"`
	BaseURL      string            `yaml:"base_url" json:"base_url"`
	Model        string            `yaml:"model" json:"model"`
	APIKey       string            `yaml:"api_key" json:"api_key"`
	ProviderKeys map[string]string `yaml:"provider_keys,omitempty" json:"provider_keys,omitempty"`
	MaxFiles     int               `yaml:"max_files,omitempty" json:"max_files"`
}

// Default returns a Config populated with sensible defaults.
func Default() *Config {
	return &Config{
		Provider:     DefaultProvider,
		BaseURL:      DefaultBaseURL,
		Model:        DefaultModel,
		APIKey:       "",
		ProviderKeys: map[string]string{},
		MaxFiles:     scanner.DefaultMaxFiles,
	}
}

// DefaultPath returns the XDG-compliant config file path.
func DefaultPath() (string, error) {
	if cfgHome := os.Getenv("XDG_CONFIG_HOME"); cfgHome != "" {
		return filepath.Join(cfgHome, "tame", "config.yaml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "tame", "config.yaml"), nil
}

// Load reads config from path (if it exists) and overlays environment variables.
// Precedence: env vars (TAME_API_KEY > OPENAI_API_KEY, TAME_BASE_URL, TAME_MODEL) > file > defaults.
func Load(path string) (*Config, error) {
	cfg := Default()

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		if err == nil && len(data) > 0 {
			var fileCfg Config
			if err := yaml.Unmarshal(data, &fileCfg); err != nil {
				return nil, fmt.Errorf("parse config %s: %w", path, err)
			}
			if fileCfg.Provider != "" {
				cfg.Provider = fileCfg.Provider
			}
			if fileCfg.BaseURL != "" {
				cfg.BaseURL = fileCfg.BaseURL
			}
			if fileCfg.Model != "" {
				cfg.Model = fileCfg.Model
			}
			if fileCfg.APIKey != "" {
				cfg.APIKey = fileCfg.APIKey
			}
			if len(fileCfg.ProviderKeys) > 0 {
				for k, v := range fileCfg.ProviderKeys {
					if strings.TrimSpace(v) != "" {
						cfg.ProviderKeys[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
					}
				}
			}
			if fileCfg.MaxFiles > 0 {
				if fileCfg.MaxFiles == legacyDefaultMaxFiles {
					// Auto-upgrade legacy v0.1.0–v0.1.3 auto-saved default (500) to the new 5,000 cap.
					cfg.MaxFiles = scanner.DefaultMaxFiles
				} else {
					cfg.MaxFiles = fileCfg.MaxFiles
				}
			}
		}
	}

	if v := strings.TrimSpace(os.Getenv("TAME_BASE_URL")); v != "" {
		cfg.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("TAME_MODEL")); v != "" {
		cfg.Model = v
	}

	// TAME_API_KEY always wins as an explicit override; provider-specific env vars
	// only apply when the active base_url matches that provider (preventing e.g.
	// OPENAI_API_KEY in a developer's shell from clobbering Gemini/OpenRouter/Ollama).
	if v := strings.TrimSpace(os.Getenv("TAME_API_KEY")); v != "" {
		cfg.APIKey = v
	} else {
		switch ProviderIDForURL(cfg.BaseURL) {
		case "openai":
			if v := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); v != "" {
				cfg.APIKey = v
			}
		case "gemini":
			if v := strings.TrimSpace(os.Getenv("GEMINI_API_KEY")); v != "" {
				cfg.APIKey = v
			}
		case "openrouter":
			if v := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); v != "" {
				cfg.APIKey = v
			}
		}
	}

	return cfg, nil
}

// Save writes cfg to path with restrictive 0600 permissions.
func Save(path string, cfg *Config) error {
	if cfg == nil {
		return errors.New("config is nil")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	toSave := *cfg
	if toSave.MaxFiles == scanner.DefaultMaxFiles {
		toSave.MaxFiles = 0
	}
	data, err := yaml.Marshal(&toSave)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write config %s: %w", path, err)
	}
	return nil
}

// SetValue updates a single named field in the config file at path.
func SetValue(path string, key string, value string) (*Config, error) {
	cfg := Default()
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read config: %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(key)) {
	case "provider":
		cfg.Provider = strings.TrimSpace(value)
	case "base_url":
		cfg.BaseURL = strings.TrimSpace(value)
	case "model":
		cfg.Model = strings.TrimSpace(value)
	case "api_key":
		val := strings.TrimSpace(value)
		cfg.APIKey = val
		if pid := ProviderIDForURL(cfg.BaseURL); pid != "" && pid != "local" {
			cfg.SetProviderKey(pid, val)
		}
	case "max_files":
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("max_files must be a positive integer, got %q", value)
		}
		cfg.MaxFiles = n
	default:
		return nil, fmt.Errorf("unknown config key %q (valid: provider, base_url, model, api_key, max_files)", key)
	}

	if err := Save(path, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// IsLocalURL reports whether rawURL points to a loopback/local endpoint (e.g. Ollama).
func IsLocalURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".local")
}

// ValidateForPlan verifies that enough provider details are configured to call the LLM.
func (c *Config) ValidateForPlan() error {
	if strings.TrimSpace(c.BaseURL) == "" {
		return errors.New("base_url is not configured (run `tame config init` or set TAME_BASE_URL)")
	}
	if strings.TrimSpace(c.Model) == "" {
		return errors.New("model is not configured (run `tame config init` or set TAME_MODEL)")
	}
	if strings.TrimSpace(c.APIKey) == "" && !IsLocalURL(c.BaseURL) {
		return errors.New("API key is required for non-local endpoints (set TAME_API_KEY or OPENAI_API_KEY, or point base_url to local Ollama)")
	}
	return nil
}

// ProviderIDForURL maps a base URL to its canonical provider ID ("openai", "gemini", "openrouter", "local", "custom").
func ProviderIDForURL(rawURL string) string {
	if IsLocalURL(rawURL) {
		return "local"
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "custom"
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case strings.Contains(host, "openai.com"):
		return "openai"
	case strings.Contains(host, "googleapis.com"):
		return "gemini"
	case strings.Contains(host, "openrouter.ai"):
		return "openrouter"
	default:
		return "custom"
	}
}

// DisplayEndpoint returns a short provider/model label for TUI headers.
func (c *Config) DisplayEndpoint() string {
	u, err := url.Parse(c.BaseURL)
	if err == nil && u.Hostname() != "" {
		host := strings.ToLower(u.Hostname())
		switch {
		case IsLocalURL(c.BaseURL):
			return "local/" + c.Model
		case strings.Contains(host, "openai.com"):
			return "openai/" + c.Model
		case strings.Contains(host, "openrouter.ai"):
			return "openrouter/" + c.Model
		case strings.Contains(host, "googleapis.com"):
			return "gemini/" + c.Model
		default:
			return host + "/" + c.Model
		}
	}
	return c.Model
}

// ResolveProviderKey finds an already-registered API key for a provider ID or matching base URL
// across saved per-provider keys, active config key (when URL matches), and provider env vars.
func (c *Config) ResolveProviderKey(providerID string, baseURL string) string {
	id := strings.ToLower(strings.TrimSpace(providerID))
	if c != nil {
		if c.ProviderKeys != nil {
			if k := strings.TrimSpace(c.ProviderKeys[id]); k != "" {
				return k
			}
		}
		if k := strings.TrimSpace(c.APIKey); k != "" {
			if strings.EqualFold(strings.TrimRight(strings.TrimSpace(c.BaseURL), "/"), strings.TrimRight(strings.TrimSpace(baseURL), "/")) {
				return k
			}
		}
	}

	switch id {
	case "openai":
		if k := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); k != "" {
			return k
		}
	case "gemini":
		if k := strings.TrimSpace(os.Getenv("GEMINI_API_KEY")); k != "" {
			return k
		}
	case "openrouter":
		if k := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); k != "" {
			return k
		}
	}
	return ""
}

// SetProviderKey records an API key for providerID inside ProviderKeys.
func (c *Config) SetProviderKey(providerID string, apiKey string) {
	if c == nil {
		return
	}
	if c.ProviderKeys == nil {
		c.ProviderKeys = make(map[string]string)
	}
	id := strings.ToLower(strings.TrimSpace(providerID))
	key := strings.TrimSpace(apiKey)
	if id != "" && key != "" {
		c.ProviderKeys[id] = key
	}
}

// NeedsSetup reports whether interactive first-run AI configuration should be shown.
func NeedsSetup(path string, cfg *Config) bool {
	if cfg == nil {
		return true
	}
	if cfg.ValidateForPlan() != nil {
		return true
	}
	// If config file does not exist and no env overrides were supplied, run onboarding.
	if path != "" {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			hasEnv := strings.TrimSpace(os.Getenv("TAME_API_KEY")) != "" ||
				strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) != "" ||
				strings.TrimSpace(os.Getenv("TAME_BASE_URL")) != ""
			if !hasEnv {
				return true
			}
		}
	}
	return false
}

// MaskKey hides most of an API key for safe display.
func MaskKey(key string) string {
	k := strings.TrimSpace(key)
	if k == "" {
		return "(not set)"
	}
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "..." + k[len(k)-4:]
}
