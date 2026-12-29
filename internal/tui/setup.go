package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/osykdev/tame/internal/config"
)

type setupStep int

const (
	setupStepProvider setupStep = iota
	setupStepBaseURL
	setupStepAPIKey
	setupStepModel
	setupStepCustomModel
)

type modelChoice struct {
	ID          string
	Description string
	IsCustom    bool
}

type providerPreset struct {
	ID          string
	Name        string
	Description string
	BaseURL     string
	DefaultMod  string
	NeedsKey    bool
	IsCustom    bool
	Models      []modelChoice
}

var providerPresets = []providerPreset{
	{
		ID:          "openai",
		Name:        "OpenAI",
		Description: "GPT-4o-mini / GPT-4.1 via OpenAI API key",
		BaseURL:     "https://api.openai.com/v1",
		DefaultMod:  "gpt-4o-mini",
		NeedsKey:    true,
		Models: []modelChoice{
			{ID: "gpt-4o-mini", Description: "Fast & affordable default"},
			{ID: "gpt-4.1-mini", Description: "Sharper categorization, still fast & low-cost"},
			{ID: "gpt-4.1-nano", Description: "Ultra-fast, lowest token cost"},
			{ID: "gpt-4o", Description: "High accuracy for complex folders"},
			{ID: "gpt-4.1", Description: "Flagship precision"},
		},
	},
	{
		ID:          "gemini",
		Name:        "Gemini (Google AI)",
		Description: "Gemini 2.5 Flash / Pro via OpenAI-compatible endpoint",
		BaseURL:     "https://generativelanguage.googleapis.com/v1beta/openai",
		DefaultMod:  "gemini-2.5-flash",
		NeedsKey:    true,
		Models: []modelChoice{
			{ID: "gemini-2.5-flash", Description: "Fast, strong multilingual accuracy (recommended)"},
			{ID: "gemini-2.5-flash-lite", Description: "Ultra-fast & lowest cost"},
			{ID: "gemini-2.5-pro", Description: "Deep reasoning for complex hierarchies"},
			{ID: "gemini-2.0-flash", Description: "Previous-gen fast model"},
		},
	},
	{
		ID:          "ollama",
		Name:        "Ollama (Local · Free)",
		Description: "100% private local model on localhost:11434 (no API key)",
		BaseURL:     "http://localhost:11434/v1",
		DefaultMod:  "qwen2.5:7b",
		NeedsKey:    false,
		Models: []modelChoice{
			{ID: "qwen2.5:7b", Description: "Strong multilingual & JSON accuracy (recommended)"},
			{ID: "llama3.2", Description: "Lightweight & fast general local model"},
			{ID: "gemma3:4b", Description: "Compact local model with low memory usage"},
			{ID: "mistral", Description: "Solid general-purpose 7B model"},
		},
	},
	{
		ID:          "openrouter",
		Name:        "OpenRouter",
		Description: "Access OpenAI, Gemini, Claude, and open models with one key",
		BaseURL:     "https://openrouter.ai/api/v1",
		DefaultMod:  "openai/gpt-4o-mini",
		NeedsKey:    true,
		Models: []modelChoice{
			{ID: "openai/gpt-4o-mini", Description: "Balanced speed & cost (recommended)"},
			{ID: "google/gemini-2.5-flash", Description: "Fast multilingual organizer"},
			{ID: "anthropic/claude-3.5-haiku", Description: "Crisp semantic grouping"},
			{ID: "deepseek/deepseek-chat", Description: "Ultra low-cost reasoning"},
			{ID: "meta-llama/llama-3.3-70b-instruct", Description: "Strong open-weights model"},
		},
	},
	{
		ID:          "custom",
		Name:        "Custom OpenAI-Compatible",
		Description: "LM Studio, vLLM, Azure/proxy, or any custom /v1 endpoint",
		BaseURL:     "http://localhost:1234/v1",
		DefaultMod:  "local-model",
		NeedsKey:    false,
		IsCustom:    true,
		Models: []modelChoice{
			{ID: "local-model", Description: "Default local OpenAI-compatible model"},
		},
	},
}

type discoveredModelsMsg struct {
	providerID string
	baseURL    string
	models     []modelChoice
}

type setupState struct {
	step           setupStep
	cursor         int
	selectedPreset providerPreset
	baseURL        string
	apiKey         string
	modelName      string
	modelChoices   []modelChoice
	modelCursor    int
	loadingModels  bool
	errText        string
	fromHome       bool
	resumeTarget   string // Non-empty when user ran `tame <path>` before setup
}

func (m *Model) enterSetup(fromHome bool, resumeTarget string) {
	m.state = StateSetup
	m.setup = setupState{
		step:         setupStepProvider,
		cursor:       0,
		fromHome:     fromHome,
		resumeTarget: resumeTarget,
	}
	if m.cfg != nil {
		for i, p := range providerPresets {
			if !p.IsCustom && strings.EqualFold(strings.TrimRight(m.cfg.BaseURL, "/"), strings.TrimRight(p.BaseURL, "/")) {
				m.setup.cursor = i
				break
			}
		}
	}
	m.input.EchoMode = textinput.EchoNormal
	m.input.Blur()
}

func (m *Model) enterModelSelection() tea.Cmd {
	m.setup.step = setupStepModel
	m.setup.errText = ""
	m.input.EchoMode = textinput.EchoNormal
	m.input.Blur()

	m.setup.modelChoices = buildModelList(m.setup.selectedPreset, nil, m.currentConfiguredModelForBaseURL(m.setup.baseURL))
	m.setup.modelCursor = 0
	if curMod := m.currentConfiguredModelForBaseURL(m.setup.baseURL); curMod != "" {
		for i, c := range m.setup.modelChoices {
			if c.ID == curMod {
				m.setup.modelCursor = i
				break
			}
		}
	}

	// For local endpoints (Ollama / custom local servers), asynchronously discover installed models.
	if m.setup.selectedPreset.ID == "ollama" || m.setup.selectedPreset.IsCustom {
		m.setup.loadingModels = true
		return discoverModelsCmd(m.setup.selectedPreset.ID, m.setup.baseURL, m.setup.apiKey)
	}
	m.setup.loadingModels = false
	return nil
}

func (m Model) currentConfiguredModelForBaseURL(baseURL string) string {
	if m.cfg == nil || m.cfg.Model == "" {
		return ""
	}
	if strings.EqualFold(strings.TrimRight(m.cfg.BaseURL, "/"), strings.TrimRight(baseURL, "/")) {
		return m.cfg.Model
	}
	return ""
}

func buildModelList(preset providerPreset, discovered []modelChoice, currentModel string) []modelChoice {
	seen := make(map[string]bool)
	var list []modelChoice

	add := func(c modelChoice) {
		if c.ID == "" || seen[c.ID] {
			return
		}
		seen[c.ID] = true
		list = append(list, c)
	}

	for _, d := range discovered {
		add(d)
	}
	for _, p := range preset.Models {
		add(p)
	}
	if currentModel != "" && !seen[currentModel] {
		add(modelChoice{ID: currentModel, Description: "Currently configured model"})
	}
	list = append(list, modelChoice{
		ID:          "__custom__",
		Description: "Type a custom model ID manually",
		IsCustom:    true,
	})
	return list
}

func discoverModelsCmd(providerID, baseURL, apiKey string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()

		client := &http.Client{Timeout: 1500 * time.Millisecond}
		var discovered []modelChoice

		if providerID == "ollama" {
			// Ollama native tags API gives installed local models cleanly.
			tagsURL := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1") + "/api/tags"
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, tagsURL, nil)
			if err == nil {
				if resp, err := client.Do(req); err == nil {
					defer resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						var body struct {
							Models []struct {
								Name string `json:"name"`
							} `json:"models"`
						}
						if json.NewDecoder(resp.Body).Decode(&body) == nil {
							for _, item := range body.Models {
								if item.Name != "" {
									discovered = append(discovered, modelChoice{
										ID:          item.Name,
										Description: "Installed locally in Ollama",
									})
								}
							}
						}
					}
				}
			}
		}

		// Fallback / custom OpenAI-compatible GET /models.
		if len(discovered) == 0 {
			modelsURL := strings.TrimRight(baseURL, "/") + "/models"
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
			if err == nil {
				if apiKey != "" {
					req.Header.Set("Authorization", "Bearer "+apiKey)
				}
				if resp, err := client.Do(req); err == nil {
					defer resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						var body struct {
							Data []struct {
								ID string `json:"id"`
							} `json:"data"`
						}
						if json.NewDecoder(resp.Body).Decode(&body) == nil {
							for _, item := range body.Data {
								if item.ID != "" {
									discovered = append(discovered, modelChoice{
										ID:          item.ID,
										Description: "Available on endpoint",
									})
								}
							}
						}
					}
				}
			}
		}

		return discoveredModelsMsg{
			providerID: providerID,
			baseURL:    baseURL,
			models:     discovered,
		}
	}
}

func (m Model) handleDiscoveredModels(msg discoveredModelsMsg) (tea.Model, tea.Cmd) {
	if m.state != StateSetup || m.setup.step != setupStepModel {
		return m, nil
	}
	if msg.providerID != m.setup.selectedPreset.ID || msg.baseURL != m.setup.baseURL {
		return m, nil
	}
	m.setup.loadingModels = false
	if len(msg.models) > 0 {
		curMod := m.currentConfiguredModelForBaseURL(m.setup.baseURL)
		m.setup.modelChoices = buildModelList(m.setup.selectedPreset, msg.models, curMod)
		m.setup.modelCursor = 0
		if curMod != "" {
			for i, c := range m.setup.modelChoices {
				if c.ID == curMod {
					m.setup.modelCursor = i
					break
				}
			}
		}
	}
	return m, nil
}

func (m Model) handleSetupKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	switch m.setup.step {
	case setupStepProvider:
		switch key {
		case "q", "esc":
			if m.setup.fromHome {
				m.state = StateHome
				return m, logoTickCmd()
			}
			return m, tea.Quit
		case "up", "k":
			if m.setup.cursor > 0 {
				m.setup.cursor--
			}
			return m, nil
		case "down", "j":
			if m.setup.cursor < len(providerPresets)-1 {
				m.setup.cursor++
			}
			return m, nil
		case "enter":
			p := providerPresets[m.setup.cursor]
			m.setup.selectedPreset = p
			m.setup.baseURL = p.BaseURL
			m.setup.modelName = p.DefaultMod
			m.setup.errText = ""

			if p.IsCustom {
				m.setup.step = setupStepBaseURL
				m.input.EchoMode = textinput.EchoNormal
				m.input.Placeholder = "https://your-endpoint/v1"
				if m.cfg != nil && m.cfg.BaseURL != "" {
					m.input.SetValue(m.cfg.BaseURL)
				} else {
					m.input.SetValue(p.BaseURL)
				}
				m.input.Focus()
				return m, textinput.Blink
			}

			// Resolve existing registered API key for this provider.
			existingKey := ""
			if m.cfg != nil {
				existingKey = m.cfg.ResolveProviderKey(p.ID, p.BaseURL)
			}
			m.setup.apiKey = existingKey

			// Skip API key prompt when key is already registered OR provider is local (Ollama).
			if !p.NeedsKey || existingKey != "" {
				cmd := m.enterModelSelection()
				return m, cmd
			}

			m.setup.step = setupStepAPIKey
			m.prepareAPIKeyInput()
			return m, textinput.Blink
		}

	case setupStepBaseURL:
		switch key {
		case "esc":
			m.setup.step = setupStepProvider
			m.setup.errText = ""
			m.input.Blur()
			return m, nil
		case "enter":
			u := strings.TrimSpace(m.input.Value())
			if u == "" || (!strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://")) {
				m.setup.errText = "Please enter a valid http:// or https:// base URL."
				return m, nil
			}
			m.setup.baseURL = strings.TrimRight(u, "/")
			m.setup.errText = ""

			existingKey := ""
			if m.cfg != nil {
				existingKey = m.cfg.ResolveProviderKey("custom", m.setup.baseURL)
			}
			m.setup.apiKey = existingKey

			if config.IsLocalURL(m.setup.baseURL) || existingKey != "" {
				cmd := m.enterModelSelection()
				return m, cmd
			}
			m.setup.step = setupStepAPIKey
			m.prepareAPIKeyInput()
			return m, textinput.Blink
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.setup.errText = ""
			return m, cmd
		}

	case setupStepAPIKey:
		switch key {
		case "esc":
			m.input.EchoMode = textinput.EchoNormal
			m.setup.errText = ""
			if m.setup.apiKey != "" {
				// Returning from explicit [k] key edit goes back to model list.
				cmd := m.enterModelSelection()
				return m, cmd
			}
			if m.setup.selectedPreset.IsCustom {
				m.setup.step = setupStepBaseURL
				m.input.SetValue(m.setup.baseURL)
				m.input.Focus()
				return m, textinput.Blink
			}
			m.setup.step = setupStepProvider
			m.input.Blur()
			return m, nil
		case "enter":
			val := strings.TrimSpace(m.input.Value())
			if val == "" {
				if m.setup.apiKey != "" {
					val = m.setup.apiKey
				} else if !config.IsLocalURL(m.setup.baseURL) {
					m.setup.errText = "API key is required for this provider."
					return m, nil
				}
			}
			m.setup.apiKey = val
			m.setup.errText = ""
			cmd := m.enterModelSelection()
			return m, cmd
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.setup.errText = ""
			return m, cmd
		}

	case setupStepModel:
		switch key {
		case "esc":
			m.setup.errText = ""
			if m.setup.selectedPreset.IsCustom {
				m.setup.step = setupStepBaseURL
				m.input.EchoMode = textinput.EchoNormal
				m.input.SetValue(m.setup.baseURL)
				m.input.Focus()
				return m, textinput.Blink
			}
			m.setup.step = setupStepProvider
			return m, nil
		case "up":
			if m.setup.modelCursor > 0 {
				m.setup.modelCursor--
			}
			return m, nil
		case "down", "j":
			if m.setup.modelCursor < len(m.setup.modelChoices)-1 {
				m.setup.modelCursor++
			}
			return m, nil
		case "k":
			// Allow updating API key anytime when provider uses keys (or up navigation for local providers).
			if m.setup.selectedPreset.NeedsKey || (m.setup.selectedPreset.IsCustom && !config.IsLocalURL(m.setup.baseURL)) {
				m.setup.step = setupStepAPIKey
				m.prepareAPIKeyInput()
				return m, textinput.Blink
			}
			if m.setup.modelCursor > 0 {
				m.setup.modelCursor--
			}
			return m, nil
		case "enter":
			if len(m.setup.modelChoices) == 0 {
				return m, nil
			}
			chosen := m.setup.modelChoices[m.setup.modelCursor]
			if chosen.IsCustom {
				m.setup.step = setupStepCustomModel
				m.setup.errText = ""
				m.input.EchoMode = textinput.EchoNormal
				m.input.Placeholder = m.setup.selectedPreset.DefaultMod
				m.input.SetValue(m.setup.modelName)
				m.input.Focus()
				return m, textinput.Blink
			}
			m.setup.modelName = chosen.ID
			return m.finishSetup()
		}

	case setupStepCustomModel:
		switch key {
		case "esc":
			m.setup.step = setupStepModel
			m.setup.errText = ""
			m.input.Blur()
			return m, nil
		case "enter":
			mod := strings.TrimSpace(m.input.Value())
			if mod == "" {
				m.setup.errText = "Model name cannot be empty."
				return m, nil
			}
			m.setup.modelName = mod
			return m.finishSetup()
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.setup.errText = ""
			return m, cmd
		}
	}

	return m, nil
}

func (m *Model) prepareAPIKeyInput() {
	m.input.EchoMode = textinput.EchoPassword
	m.input.EchoCharacter = '•'
	if m.setup.apiKey != "" {
		m.input.Placeholder = fmt.Sprintf("Press Enter to keep existing (%s), or paste new key", config.MaskKey(m.setup.apiKey))
	} else {
		m.input.Placeholder = "Paste your API key (saved locally with 0600 permissions)"
	}
	m.input.SetValue("")
	m.input.Focus()
}

func (m Model) finishSetup() (tea.Model, tea.Cmd) {
	newCfg := config.Default()
	if m.cfg != nil {
		if m.cfg.MaxFiles > 0 {
			newCfg.MaxFiles = m.cfg.MaxFiles
		}
		for k, v := range m.cfg.ProviderKeys {
			newCfg.SetProviderKey(k, v)
		}
		// Preserve previously active provider's key before switching.
		if m.cfg.APIKey != "" {
			for _, p := range providerPresets {
				if !p.IsCustom && strings.EqualFold(strings.TrimRight(m.cfg.BaseURL, "/"), strings.TrimRight(p.BaseURL, "/")) {
					newCfg.SetProviderKey(p.ID, m.cfg.APIKey)
					break
				}
			}
		}
	}
	newCfg.BaseURL = m.setup.baseURL
	newCfg.Model = m.setup.modelName
	newCfg.APIKey = m.setup.apiKey
	if m.setup.apiKey != "" {
		newCfg.SetProviderKey(m.setup.selectedPreset.ID, m.setup.apiKey)
	}

	if err := newCfg.ValidateForPlan(); err != nil {
		m.setup.errText = err.Error()
		return m, nil
	}

	if m.opts.ConfigPath != "" {
		if err := config.Save(m.opts.ConfigPath, newCfg); err != nil {
			m.setup.errText = fmt.Sprintf("Failed to save config: %v", err)
			return m, nil
		}
	}

	m.cfg = newCfg
	m.opts.EndpointLabel = newCfg.DisplayEndpoint()
	m.opts.ScanOpts.MaxFiles = newCfg.MaxFiles
	if m.opts.NewProvider != nil {
		m.opts.Provider = m.opts.NewProvider(newCfg)
	}
	m.input.EchoMode = textinput.EchoNormal
	m.input.Blur()

	// If user originally ran `tame <path>`, continue directly to scanning that path.
	if m.setup.resumeTarget != "" {
		m.opts.TargetPath = m.setup.resumeTarget
		m.state = StateScanning
		return m, tea.Batch(m.spinner.Tick, m.scanCmd())
	}

	m.homeNotice = fmt.Sprintf("✓ Connected %s (saved to config)", m.opts.EndpointLabel)
	m.launchedFromHome = true
	m.state = StateHome
	return m, logoTickCmd()
}

func (m Model) viewSetup() string {
	var b strings.Builder
	b.WriteString("\n")
	subtitle := "First-time AI setup · File contents are never sent."
	if m.setup.fromHome {
		subtitle = "AI & Provider Settings · Switch provider, model, or key."
	}
	b.WriteString(renderLogoHeader(m.logoFrame, subtitle, "", "") + "\n\n")

	boxW := min(80, max(54, m.width-4))
	var content strings.Builder

	switch m.setup.step {
	case setupStepProvider:
		content.WriteString(m.theme.paneTitle.Render("Step 1 · Choose your AI provider") + "\n\n")
		for i, p := range providerPresets {
			prefix := "  "
			name := p.Name
			if i == m.setup.cursor {
				prefix = "▸ "
				name = m.theme.paneTitle.Render(p.Name)
			}
			badge := ""
			if !p.NeedsKey && !p.IsCustom {
				badge = " " + m.theme.dimText.Render("[local]")
			} else if m.cfg != nil && m.cfg.ResolveProviderKey(p.ID, p.BaseURL) != "" {
				badge = " " + m.theme.statusOK.Render("[key saved]")
			}
			line := fmt.Sprintf("%s%s%s\n    %s", prefix, name, badge, m.theme.dimText.Render(p.Description))
			content.WriteString(line + "\n")
			if i < len(providerPresets)-1 {
				content.WriteString("\n")
			}
		}

	case setupStepBaseURL:
		content.WriteString(m.theme.paneTitle.Render("Custom Endpoint · Base URL") + "\n\n")
		content.WriteString("Base URL: " + m.input.View() + "\n")
		content.WriteString(m.theme.dimText.Render("Example: http://localhost:1234/v1 or https://api.groq.com/openai/v1") + "\n")

	case setupStepAPIKey:
		content.WriteString(m.theme.paneTitle.Render(fmt.Sprintf("%s · API Key", m.setup.selectedPreset.Name)) + "\n\n")
		content.WriteString("API Key: " + m.input.View() + "\n\n")
		content.WriteString(m.theme.dimText.Render("Stored locally at "+m.opts.ConfigPath+" (chmod 0600).") + "\n")
		content.WriteString(m.theme.dimText.Render("Tip: You can also export OPENAI_API_KEY / GEMINI_API_KEY / TAME_API_KEY.") + "\n")

	case setupStepModel:
		header := fmt.Sprintf("Choose Model · %s", m.setup.selectedPreset.Name)
		if m.setup.loadingModels {
			header += " (checking local models…)"
		}
		content.WriteString(m.theme.paneTitle.Render(header) + "\n")
		keySummary := "(none — local mode)"
		if m.setup.apiKey != "" {
			keySummary = config.MaskKey(m.setup.apiKey) + " (saved)"
		}
		content.WriteString(m.theme.dimText.Render("Endpoint: "+m.setup.baseURL+"  ·  Key: "+keySummary) + "\n\n")

		curMod := m.currentConfiguredModelForBaseURL(m.setup.baseURL)
		for i, c := range m.setup.modelChoices {
			prefix := "  "
			label := c.ID
			if c.IsCustom {
				label = "Custom model name…"
			}
			if i == m.setup.modelCursor {
				prefix = "▸ "
				label = m.theme.paneTitle.Render(label)
			}
			curTag := ""
			if !c.IsCustom && c.ID == curMod {
				curTag = " " + m.theme.statusOK.Render("(current)")
			}
			content.WriteString(fmt.Sprintf("%s%s%s\n    %s\n", prefix, label, curTag, m.theme.dimText.Render(c.Description)))
		}

	case setupStepCustomModel:
		content.WriteString(m.theme.paneTitle.Render(fmt.Sprintf("Custom Model · %s", m.setup.selectedPreset.Name)) + "\n\n")
		content.WriteString("Model ID: " + m.input.View() + "\n")
	}

	if m.setup.errText != "" {
		content.WriteString("\n" + m.theme.statusErr.Render("error: "+m.setup.errText))
	}

	box := m.theme.activeBorder.Width(boxW).Render(strings.TrimRight(content.String(), "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")

	switch m.setup.step {
	case setupStepProvider:
		backHint := "[q] quit"
		if m.setup.fromHome {
			backHint = "[esc] back"
		}
		b.WriteString("  " + m.theme.helpBar.Render("[↑/↓] select provider   [enter] continue   "+backHint) + "\n")
	case setupStepModel:
		help := "[↑/↓] select model   [enter] save   [esc] back"
		if m.setup.selectedPreset.NeedsKey || (m.setup.selectedPreset.IsCustom && !config.IsLocalURL(m.setup.baseURL)) {
			help = "[↑/↓] select model   [enter] save   [k] change API key   [esc] back"
		}
		b.WriteString("  " + m.theme.helpBar.Render(help) + "\n")
	default:
		b.WriteString("  " + m.theme.helpBar.Render("[enter] continue   [esc] back   [ctrl+c] quit") + "\n")
	}
	return b.String()
}
