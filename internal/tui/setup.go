package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/osykdev/tame/internal/config"
	"github.com/osykdev/tame/internal/llm"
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
	NeedsKey    bool
	IsCustom    bool
}

var providerPresets = []providerPreset{
	{
		ID:          "openai",
		Name:        "OpenAI",
		Description: "Fetch live GPT / reasoning models via OpenAI API",
		BaseURL:     "https://api.openai.com/v1",
		NeedsKey:    true,
	},
	{
		ID:          "gemini",
		Name:        "Gemini (Google)",
		Description: "Fetch live Gemini models via OpenAI-compatible API",
		BaseURL:     "https://generativelanguage.googleapis.com/v1beta/openai",
		NeedsKey:    true,
	},
	{
		ID:          "ollama",
		Name:        "Ollama (Local · Free)",
		Description: "Fetch locally installed Ollama models on localhost:11434",
		BaseURL:     "http://localhost:11434/v1",
		NeedsKey:    false,
	},
	{
		ID:          "openrouter",
		Name:        "OpenRouter",
		Description: "Fetch live OpenRouter catalog with one API key",
		BaseURL:     "https://openrouter.ai/api/v1",
		NeedsKey:    true,
	},
	{
		ID:          "custom",
		Name:        "Custom OpenAI-Compatible",
		Description: "Fetch /models from LM Studio, vLLM, Azure, or custom proxy",
		BaseURL:     "http://localhost:1234/v1",
		NeedsKey:    false,
		IsCustom:    true,
	},
}

type discoveredModelsMsg struct {
	seq        int
	providerID string
	baseURL    string
	models     []llm.ModelInfo
	err        error
}

type setupState struct {
	step           setupStep
	cursor         int
	selectedPreset providerPreset
	baseURL        string
	apiKey         string
	modelName      string
	allModels      []modelChoice
	filteredModels []modelChoice
	modelCursor    int
	modelOffset    int
	filtering      bool
	filterQuery    string
	loadingModels  bool
	fetchSeq       int
	fetchErr       string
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
	m.setup.fetchErr = ""
	m.setup.filtering = false
	m.setup.filterQuery = ""
	m.setup.allModels = nil
	m.setup.filteredModels = nil
	m.setup.modelCursor = 0
	m.setup.modelOffset = 0
	m.setup.loadingModels = true
	m.setup.fetchSeq++
	seq := m.setup.fetchSeq
	m.input.EchoMode = textinput.EchoNormal
	m.input.Blur()

	return tea.Batch(
		m.spinner.Tick,
		m.fetchModelsCmd(seq, m.setup.selectedPreset.ID, m.setup.baseURL, m.setup.apiKey),
	)
}

func (m Model) fetchModelsCmd(seq int, providerID, baseURL, apiKey string) tea.Cmd {
	fetcher := m.opts.ListModels
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()

		var (
			models []llm.ModelInfo
			err    error
		)
		if fetcher != nil {
			models, err = fetcher(ctx, providerID, baseURL, apiKey)
		} else {
			models, err = llm.ListModels(ctx, providerID, baseURL, apiKey, nil)
		}
		return discoveredModelsMsg{
			seq:        seq,
			providerID: providerID,
			baseURL:    baseURL,
			models:     models,
			err:        err,
		}
	}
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

func (m *Model) applyModelFilter() {
	q := strings.ToLower(strings.TrimSpace(m.setup.filterQuery))
	filtered := make([]modelChoice, 0, len(m.setup.allModels)+1)
	for _, c := range m.setup.allModels {
		if q == "" || strings.Contains(strings.ToLower(c.ID), q) || strings.Contains(strings.ToLower(c.Description), q) {
			filtered = append(filtered, c)
		}
	}
	// Always keep a manual escape hatch at the end of the list.
	filtered = append(filtered, modelChoice{
		ID:          "__custom__",
		Description: "Enter a custom model ID manually",
		IsCustom:    true,
	})
	m.setup.filteredModels = filtered
	if m.setup.modelCursor >= len(filtered) {
		m.setup.modelCursor = max(0, len(filtered)-1)
	}
	m.setup.modelOffset = 0
	m.adjustModelScroll()
}

func (m Model) modelListVisibleRows() int {
	vis := max(6, min(12, m.height-18))
	return vis
}

func (m *Model) adjustModelScroll() {
	vis := m.modelListVisibleRows()
	if m.setup.modelCursor < m.setup.modelOffset {
		m.setup.modelOffset = m.setup.modelCursor
	} else if m.setup.modelCursor >= m.setup.modelOffset+vis {
		m.setup.modelOffset = m.setup.modelCursor - vis + 1
	}
	if m.setup.modelOffset < 0 {
		m.setup.modelOffset = 0
	}
}

func (m Model) handleDiscoveredModels(msg discoveredModelsMsg) (tea.Model, tea.Cmd) {
	if m.state != StateSetup || m.setup.step != setupStepModel {
		return m, nil
	}
	if msg.seq != 0 && msg.seq != m.setup.fetchSeq {
		return m, nil
	}
	if msg.providerID != m.setup.selectedPreset.ID || msg.baseURL != m.setup.baseURL {
		return m, nil
	}
	m.setup.loadingModels = false

	if msg.err != nil {
		m.setup.fetchErr = msg.err.Error()
		m.setup.allModels = nil
		m.applyModelFilter()
		return m, nil
	}

	m.setup.fetchErr = ""
	choices := make([]modelChoice, 0, len(msg.models))
	for _, info := range msg.models {
		choices = append(choices, modelChoice{
			ID:          info.ID,
			Description: info.DisplayName,
		})
	}
	m.setup.allModels = choices
	m.applyModelFilter()

	// Pre-select currently configured model if present in the live list.
	if curMod := m.currentConfiguredModelForBaseURL(m.setup.baseURL); curMod != "" {
		for i, c := range m.setup.filteredModels {
			if !c.IsCustom && c.ID == curMod {
				m.setup.modelCursor = i
				m.adjustModelScroll()
				break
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
				return m, m.startLogoTick()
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

			// Resolve already-registered API key for this provider.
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
		if m.setup.filtering {
			switch key {
			case "esc":
				m.setup.filtering = false
				m.setup.filterQuery = ""
				m.input.Blur()
				m.applyModelFilter()
				return m, nil
			case "enter":
				m.setup.filtering = false
				m.input.Blur()
				return m, nil
			case "up":
				if m.setup.modelCursor > 0 {
					m.setup.modelCursor--
					m.adjustModelScroll()
				}
				return m, nil
			case "down":
				if m.setup.modelCursor < len(m.setup.filteredModels)-1 {
					m.setup.modelCursor++
					m.adjustModelScroll()
				}
				return m, nil
			default:
				var cmd tea.Cmd
				m.input, cmd = m.input.Update(msg)
				m.setup.filterQuery = m.input.Value()
				m.setup.modelCursor = 0
				m.applyModelFilter()
				return m, cmd
			}
		}

		switch key {
		case "esc":
			if m.setup.filterQuery != "" {
				m.setup.filterQuery = ""
				m.applyModelFilter()
				return m, nil
			}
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
				m.adjustModelScroll()
			}
			return m, nil
		case "down", "j":
			if m.setup.modelCursor < len(m.setup.filteredModels)-1 {
				m.setup.modelCursor++
				m.adjustModelScroll()
			}
			return m, nil
		case "pgup", "ctrl+u":
			vis := m.modelListVisibleRows()
			step := max(1, vis-1)
			if key == "ctrl+u" {
				step = max(1, vis/2)
			}
			m.setup.modelCursor = max(0, m.setup.modelCursor-step)
			m.adjustModelScroll()
			return m, nil
		case "pgdown", "ctrl+d":
			if len(m.setup.filteredModels) > 0 {
				vis := m.modelListVisibleRows()
				step := max(1, vis-1)
				if key == "ctrl+d" {
					step = max(1, vis/2)
				}
				m.setup.modelCursor = min(len(m.setup.filteredModels)-1, m.setup.modelCursor+step)
				m.adjustModelScroll()
			}
			return m, nil
		case "home":
			m.setup.modelCursor = 0
			m.adjustModelScroll()
			return m, nil
		case "end":
			if len(m.setup.filteredModels) > 0 {
				m.setup.modelCursor = len(m.setup.filteredModels) - 1
				m.adjustModelScroll()
			}
			return m, nil
		case "/":
			if !m.setup.loadingModels && len(m.setup.allModels) > 0 {
				m.setup.filtering = true
				m.input.EchoMode = textinput.EchoNormal
				m.input.Placeholder = "type to filter models (e.g. flash, mini, qwen)"
				m.input.SetValue(m.setup.filterQuery)
				m.input.Focus()
				return m, textinput.Blink
			}
			return m, nil
		case "r":
			cmd := m.enterModelSelection()
			return m, cmd
		case "k":
			if m.setup.selectedPreset.NeedsKey || (m.setup.selectedPreset.IsCustom && !config.IsLocalURL(m.setup.baseURL)) {
				m.setup.step = setupStepAPIKey
				m.prepareAPIKeyInput()
				return m, textinput.Blink
			}
			if m.setup.modelCursor > 0 {
				m.setup.modelCursor--
				m.adjustModelScroll()
			}
			return m, nil
		case "enter":
			if m.setup.loadingModels || len(m.setup.filteredModels) == 0 {
				return m, nil
			}
			chosen := m.setup.filteredModels[m.setup.modelCursor]
			if chosen.IsCustom {
				m.setup.step = setupStepCustomModel
				m.setup.errText = ""
				m.input.EchoMode = textinput.EchoNormal
				m.input.Placeholder = "e.g. gpt-6-luna or gemini-3.8-flash"
				m.input.SetValue(m.currentConfiguredModelForBaseURL(m.setup.baseURL))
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
	return m, m.startLogoTick()
}

func (m Model) viewSetup() string {
	var b strings.Builder
	b.WriteString("\n")
	subtitle := "First-time LLM setup · File contents are never sent."
	if m.setup.fromHome {
		subtitle = "LLM & Provider Settings · Live model discovery from API."
	}
	b.WriteString(renderLogoHeader(m.logoFrame, m.opts.Version, subtitle, "", "") + "\n\n")

	boxW := min(82, max(54, m.width-4))
	innerW := boxW - 4
	var content strings.Builder

	switch m.setup.step {
	case setupStepProvider:
		content.WriteString(m.theme.paneTitle.Render("Step 1 · Choose your LLM provider") + "\n\n")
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
		content.WriteString(m.theme.dimText.Render("Tip: Models will be fetched live from the API once you continue.") + "\n")

	case setupStepModel:
		keySummary := "(none — local mode)"
		if m.setup.apiKey != "" {
			keySummary = config.MaskKey(m.setup.apiKey) + " (saved)"
		}
		header := fmt.Sprintf("Choose Model · %s", m.setup.selectedPreset.Name)
		if !m.setup.loadingModels && len(m.setup.allModels) > 0 {
			header = fmt.Sprintf("Choose Model · %s (%d live models)", m.setup.selectedPreset.Name, len(m.setup.allModels))
		}
		content.WriteString(m.theme.paneTitle.Render(header) + "\n")
		content.WriteString(m.theme.dimText.Render(truncateStr("Endpoint: "+m.setup.baseURL+"  ·  Key: "+keySummary, innerW)) + "\n\n")

		if m.setup.loadingModels {
			content.WriteString(fmt.Sprintf("  %s Fetching available models from %s...\n", m.spinner.View(), m.setup.selectedPreset.Name))
		} else {
			if m.setup.fetchErr != "" {
				content.WriteString(m.theme.statusErr.Render("⚠ Could not fetch models: "+truncateStr(m.setup.fetchErr, innerW-26)) + "\n")
				content.WriteString(m.theme.dimText.Render("Check your API key [k], retry [r], or enter a custom model ID below.") + "\n\n")
			} else if len(m.setup.allModels) == 0 {
				content.WriteString(m.theme.statusWarn.Render("No chat models returned by endpoint.") + "\n")
				content.WriteString(m.theme.dimText.Render("Press [r] to refresh or enter a custom model ID below.") + "\n\n")
			}

			if m.setup.filtering {
				content.WriteString(m.theme.paneTitle.Render("Filter: ") + m.input.View() + "\n\n")
			} else if m.setup.filterQuery != "" {
				content.WriteString(m.theme.dimText.Render(fmt.Sprintf("Filter: %q  (press / to edit, esc to clear)", m.setup.filterQuery)) + "\n\n")
			}

			curMod := m.currentConfiguredModelForBaseURL(m.setup.baseURL)
			vis := m.modelListVisibleRows()
			start := m.setup.modelOffset
			end := min(len(m.setup.filteredModels), start+vis)

			for i := start; i < end; i++ {
				c := m.setup.filteredModels[i]
				prefix := "  "
				label := c.ID
				if c.IsCustom {
					label = "Custom model name…"
				}
				if i == m.setup.modelCursor {
					prefix = "▸ "
					label = m.theme.paneTitle.Render(label)
				}
				extra := ""
				if !c.IsCustom && c.ID == curMod {
					extra += " " + m.theme.statusOK.Render("(current)")
				}
				if c.Description != "" && !c.IsCustom {
					rem := max(10, innerW-lipgloss.Width(c.ID)-16)
					extra += "  " + m.theme.dimText.Render(truncateStr(c.Description, rem))
				}
				line := prefix + label + extra
				if i == m.setup.modelCursor {
					line = m.theme.cursorRow.Width(innerW).MaxWidth(innerW).Render(line)
				}
				content.WriteString(line + "\n")
			}

			if len(m.setup.filteredModels) > vis {
				content.WriteString("\n" + m.theme.dimText.Render(fmt.Sprintf("Showing %d–%d of %d", start+1, end, len(m.setup.filteredModels))))
			}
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
		if m.setup.filtering {
			b.WriteString("  " + m.theme.helpBar.Render("[type] filter   [↑/↓] move   [enter] apply filter   [esc] clear") + "\n")
		} else {
			help := "[↑/↓] select   [/] search   [r] refresh   [enter] save   [esc] back"
			if m.setup.selectedPreset.NeedsKey || (m.setup.selectedPreset.IsCustom && !config.IsLocalURL(m.setup.baseURL)) {
				help = "[↑/↓] select   [/] search   [k] change key   [r] refresh   [enter] save   [esc] back"
			}
			b.WriteString("  " + m.theme.helpBar.Render(help) + "\n")
		}
	default:
		b.WriteString("  " + m.theme.helpBar.Render("[enter] continue   [esc] back   [ctrl+c] quit") + "\n")
	}
	return b.String()
}
