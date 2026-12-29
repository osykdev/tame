package tui

import (
	"fmt"
	"strings"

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
)

type providerPreset struct {
	Name        string
	Description string
	BaseURL     string
	DefaultMod  string
	NeedsKey    bool
	IsCustom    bool
}

var providerPresets = []providerPreset{
	{
		Name:        "OpenAI",
		Description: "GPT-4o-mini / GPT-4.1 via OpenAI API key",
		BaseURL:     "https://api.openai.com/v1",
		DefaultMod:  "gpt-4o-mini",
		NeedsKey:    true,
	},
	{
		Name:        "Gemini (Google AI)",
		Description: "Gemini 2.5 Flash via OpenAI-compatible endpoint",
		BaseURL:     "https://generativelanguage.googleapis.com/v1beta/openai",
		DefaultMod:  "gemini-2.5-flash",
		NeedsKey:    true,
	},
	{
		Name:        "Ollama (Local · Free)",
		Description: "100% private local model on localhost:11434 (no API key)",
		BaseURL:     "http://localhost:11434/v1",
		DefaultMod:  "qwen2.5:7b",
		NeedsKey:    false,
	},
	{
		Name:        "OpenRouter",
		Description: "Access Claude, GPT, Gemini, and open models with one key",
		BaseURL:     "https://openrouter.ai/api/v1",
		DefaultMod:  "openai/gpt-4o-mini",
		NeedsKey:    true,
	},
	{
		Name:        "Custom OpenAI-Compatible",
		Description: "LM Studio, vLLM, Azure/proxy, or any custom /v1 endpoint",
		BaseURL:     "http://localhost:1234/v1",
		DefaultMod:  "local-model",
		NeedsKey:    false,
		IsCustom:    true,
	},
}

type setupState struct {
	step           setupStep
	cursor         int
	selectedPreset providerPreset
	baseURL        string
	apiKey         string
	modelName      string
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
		// Pre-select matching preset if user is re-opening settings.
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

func (m Model) handleSetupKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	switch m.setup.step {
	case setupStepProvider:
		switch key {
		case "q", "esc":
			if m.setup.fromHome {
				m.state = StateHome
				return m, nil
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
			m.setup.apiKey = ""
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

			if p.NeedsKey {
				m.setup.step = setupStepAPIKey
				m.prepareAPIKeyInput()
				return m, textinput.Blink
			}

			// Local provider (e.g. Ollama): skip API key step straight to model choice.
			m.setup.step = setupStepModel
			m.prepareModelInput()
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
			if config.IsLocalURL(m.setup.baseURL) {
				m.setup.step = setupStepModel
				m.prepareModelInput()
			} else {
				m.setup.step = setupStepAPIKey
				m.prepareAPIKeyInput()
			}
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
				// Allow keeping existing saved key if user already has one configured.
				if m.cfg != nil && m.cfg.APIKey != "" {
					val = m.cfg.APIKey
				} else if !config.IsLocalURL(m.setup.baseURL) {
					m.setup.errText = "API key is required for this provider."
					return m, nil
				}
			}
			m.setup.apiKey = val
			m.setup.errText = ""
			m.setup.step = setupStepModel
			m.prepareModelInput()
			return m, textinput.Blink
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
			if m.setup.selectedPreset.NeedsKey || (m.setup.selectedPreset.IsCustom && !config.IsLocalURL(m.setup.baseURL)) {
				m.setup.step = setupStepAPIKey
				m.prepareAPIKeyInput()
				return m, textinput.Blink
			}
			if m.setup.selectedPreset.IsCustom {
				m.setup.step = setupStepBaseURL
				m.input.EchoMode = textinput.EchoNormal
				m.input.SetValue(m.setup.baseURL)
				m.input.Focus()
				return m, textinput.Blink
			}
			m.setup.step = setupStepProvider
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
	if m.cfg != nil && m.cfg.APIKey != "" {
		m.input.Placeholder = fmt.Sprintf("Press Enter to keep existing (%s), or paste new key", config.MaskKey(m.cfg.APIKey))
	} else {
		m.input.Placeholder = "Paste your API key (saved locally with 0600 permissions)"
	}
	m.input.SetValue("")
	m.input.Focus()
}

func (m *Model) prepareModelInput() {
	m.input.EchoMode = textinput.EchoNormal
	m.input.Placeholder = m.setup.selectedPreset.DefaultMod
	m.input.SetValue(m.setup.modelName)
	m.input.Focus()
}

func (m Model) finishSetup() (tea.Model, tea.Cmd) {
	newCfg := config.Default()
	if m.cfg != nil && m.cfg.MaxFiles > 0 {
		newCfg.MaxFiles = m.cfg.MaxFiles
	}
	newCfg.BaseURL = m.setup.baseURL
	newCfg.Model = m.setup.modelName
	newCfg.APIKey = m.setup.apiKey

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
	return m, nil
}

func (m Model) viewSetup() string {
	var b strings.Builder
	b.WriteString("\n")
	heading := "Welcome to tame · AI Setup"
	if m.setup.fromHome {
		heading = "tame · AI & Provider Settings"
	}
	b.WriteString("  " + m.theme.title.Render(heading) + "\n")
	b.WriteString("  " + m.theme.meta.Render("File contents are never sent — only filenames and metadata.") + "\n\n")

	boxW := min(78, max(52, m.width-4))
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
			line := fmt.Sprintf("%s%s\n    %s", prefix, name, m.theme.dimText.Render(p.Description))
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
		content.WriteString(m.theme.paneTitle.Render(fmt.Sprintf("Step 2 · %s API Key", m.setup.selectedPreset.Name)) + "\n\n")
		content.WriteString("API Key: " + m.input.View() + "\n\n")
		content.WriteString(m.theme.dimText.Render("Stored locally at "+m.opts.ConfigPath+" (chmod 0600).") + "\n")
		content.WriteString(m.theme.dimText.Render("Tip: You can also export TAME_API_KEY or OPENAI_API_KEY instead.") + "\n")

	case setupStepModel:
		stepNum := "Step 3"
		if !m.setup.selectedPreset.NeedsKey && !m.setup.selectedPreset.IsCustom {
			stepNum = "Step 2"
		}
		content.WriteString(m.theme.paneTitle.Render(fmt.Sprintf("%s · Model Name (%s)", stepNum, m.setup.selectedPreset.Name)) + "\n\n")
		content.WriteString("Endpoint : " + m.theme.dimText.Render(m.setup.baseURL) + "\n")
		if m.setup.apiKey != "" {
			content.WriteString("API Key  : " + m.theme.dimText.Render(config.MaskKey(m.setup.apiKey)) + "\n")
		} else {
			content.WriteString("API Key  : " + m.theme.dimText.Render("(none — local mode)") + "\n")
		}
		content.WriteString("\nModel    : " + m.input.View() + "\n")
	}

	if m.setup.errText != "" {
		content.WriteString("\n" + m.theme.statusErr.Render("error: "+m.setup.errText))
	}

	box := m.theme.activeBorder.Width(boxW).Render(strings.TrimRight(content.String(), "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")

	if m.setup.step == setupStepProvider {
		backHint := "[q] quit"
		if m.setup.fromHome {
			backHint = "[esc] back"
		}
		b.WriteString("  " + m.theme.helpBar.Render("[↑/↓] select provider   [enter] continue   "+backHint) + "\n")
	} else {
		b.WriteString("  " + m.theme.helpBar.Render("[enter] continue   [esc] back   [ctrl+c] quit") + "\n")
	}
	return b.String()
}
