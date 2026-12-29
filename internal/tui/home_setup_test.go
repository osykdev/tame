package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/osykdev/tame/internal/config"
	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/llm"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"github.com/osykdev/tame/internal/updater"
)

func TestFirstRunOpenAISetupSavesConfigAndOpensHomeMenu(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")

	var builtCfg *config.Config
	liveModels := []llm.ModelInfo{
		{ID: "gpt-5-mini", DisplayName: "openai"},
		{ID: "gpt-4.1-mini", DisplayName: "openai"},
		{ID: "gpt-4o-mini", DisplayName: "openai"},
	}
	m := NewModel(Options{
		StartMode:  StartHome,
		NeedsSetup: true,
		ConfigPath: cfgPath,
		Config:     config.Default(),
		NewProvider: func(c *config.Config) llm.Provider {
			builtCfg = c
			return &fakeProvider{}
		},
		ListModels: func(_ context.Context, providerID, baseURL, apiKey string) ([]llm.ModelInfo, error) {
			if apiKey == "bad-key" {
				return nil, errors.New("HTTP 401: Incorrect API key provided")
			}
			return liveModels, nil
		},
		Store: history.NewStore(t.TempDir()),
	})

	if m.State() != StateSetup {
		t.Fatalf("expected StateSetup on first run, got %v", m.State())
	}
	if !strings.Contains(m.View(), "Choose your LLM provider") {
		t.Fatalf("expected provider picker view:\n%s", m.View())
	}

	// Select OpenAI (index 0) -> moves to masked API key step
	next, _ := m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.setup.step != setupStepAPIKey {
		t.Fatalf("expected setupStepAPIKey, got %v", m.setup.step)
	}
	if m.input.EchoMode != textinput.EchoPassword {
		t.Fatalf("expected masked password input for API key")
	}

	// Submitting empty key must show validation error
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.setup.errText == "" {
		t.Fatal("expected error for empty API key")
	}

	// Enter API key -> enters live model fetch loading state
	m = typeString(m, "sk-demo-12345678")
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.setup.step != setupStepModel || !m.setup.loadingModels {
		t.Fatalf("expected setupStepModel loading live models, got step=%v loading=%v", m.setup.step, m.setup.loadingModels)
	}

	// Deliver live API models response
	fetchMsg := m.fetchModelsCmd(m.setup.fetchSeq, m.setup.selectedPreset.ID, m.setup.baseURL, m.setup.apiKey)()
	next, _ = m.Update(fetchMsg)
	m = next.(Model)
	if m.setup.loadingModels || len(m.setup.allModels) != 3 {
		t.Fatalf("expected 3 live API models, got loading=%v all=%+v", m.setup.loadingModels, m.setup.allModels)
	}
	if !strings.Contains(m.View(), "3 live models") || !strings.Contains(m.View(), "gpt-5-mini") {
		t.Fatalf("expected live model count & gpt-5-mini in view:\n%s", m.View())
	}

	// Filter with '/' for "4.1" -> narrows to gpt-4.1-mini + Custom
	next, _ = m.Update(keyMsg("/"))
	m = next.(Model)
	m = typeString(m, "4.1")
	next, _ = m.Update(keyMsg("enter")) // apply filter
	m = next.(Model)
	if m.setup.filteredModels[0].ID != "gpt-4.1-mini" {
		t.Fatalf("expected filtered first model gpt-4.1-mini, got %+v", m.setup.filteredModels)
	}

	// Confirm gpt-4.1-mini -> saves config.yaml and opens StateHome!
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.State() != StateHome {
		t.Fatalf("expected StateHome after setup, got %v (err=%s)", m.State(), m.setup.errText)
	}
	if builtCfg == nil || builtCfg.APIKey != "sk-demo-12345678" || builtCfg.Model != "gpt-4.1-mini" {
		t.Fatalf("unexpected built config: %+v", builtCfg)
	}

	// Verify persisted file has 0600 permissions
	fi, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("expected saved config file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("expected config file perms 0600, got %o", fi.Mode().Perm())
	}

	// Re-open Settings (key 's') -> OpenAI shows [key saved] and SKIPS API key input straight to live model list!
	next, _ = m.Update(keyMsg("s"))
	m = next.(Model)
	if m.State() != StateSetup || !strings.Contains(m.View(), "[key saved]") {
		t.Fatalf("expected [key saved] badge in settings view:\n%s", m.View())
	}
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.setup.step != setupStepModel {
		t.Fatalf("expected saved key to skip setupStepAPIKey straight to setupStepModel, got %v", m.setup.step)
	}
	// Deliver live models again -> current model gpt-4.1-mini must be pre-selected!
	fetchMsg = m.fetchModelsCmd(m.setup.fetchSeq, m.setup.selectedPreset.ID, m.setup.baseURL, m.setup.apiKey)()
	next, _ = m.Update(fetchMsg)
	m = next.(Model)
	if !strings.Contains(m.View(), "(current)") || m.setup.filteredModels[m.setup.modelCursor].ID != "gpt-4.1-mini" {
		t.Fatalf("expected current model gpt-4.1-mini pre-selected:\n%s", m.View())
	}

	// Pressing 'k' on model picker allows editing API key on demand
	next, _ = m.Update(keyMsg("k"))
	m = next.(Model)
	if m.setup.step != setupStepAPIKey {
		t.Fatalf("expected 'k' to open API key editor, got %v", m.setup.step)
	}
	// Esc returns to model list, then Esc returns to provider, Esc returns to Home
	next, _ = m.Update(keyMsg("esc"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("esc"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("esc"))
	m = next.(Model)
	if m.State() != StateHome {
		t.Fatalf("expected return to StateHome, got %v", m.State())
	}

	// Verify Home Menu renders animated ASCII banner and Mole-style choices
	homeView := m.View()
	for _, want := range []string{"github.com/osykdev/tame", "1. Organize current folder", "2. Choose a folder", "3. History & Undo", "4. LLM & Settings"} {
		if !strings.Contains(homeView, want) {
			t.Errorf("expected %q in home view:\n%s", want, homeView)
		}
	}

	// Verify logo shimmer tick advances animation frame cleanly
	prevFrame := m.logoFrame
	next, cmd := m.Update(logoTickMsg{id: m.logoTickID})
	m = next.(Model)
	if m.logoFrame != prevFrame+1 || cmd == nil {
		t.Fatalf("expected logoFrame to increment and reschedule tick, got frame=%d cmd=%v", m.logoFrame, cmd)
	}

	// Verify numeric quick-select shortcut ("3" -> History & Undo)
	next, _ = m.Update(keyMsg("3"))
	m = next.(Model)
	if m.State() != StateHistory {
		t.Fatalf("expected key '3' to open StateHistory, got %v", m.State())
	}
}

func TestFirstRunOllamaSetupSkipsAPIKeyAndResumesExplicitTarget(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	target := t.TempDir()
	_ = os.WriteFile(filepath.Join(target, "a.pdf"), []byte("pdf"), 0o644)

	m := NewModel(Options{
		StartMode:  StartScan,
		NeedsSetup: true,
		TargetPath: target,
		ConfigPath: cfgPath,
		Config:     config.Default(),
		NewProvider: func(c *config.Config) llm.Provider {
			return &fakeProvider{}
		},
		Store: history.NewStore(t.TempDir()),
	})

	// Move down twice to Ollama (index 2: OpenAI=0, Gemini=1, Ollama=2)
	next, _ := m.Update(keyMsg("down"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("down"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)

	// Ollama must skip API key step directly to live model fetch
	if m.setup.step != setupStepModel || !m.setup.loadingModels {
		t.Fatalf("expected Ollama to skip API key step straight to live model fetch, got step=%v loading=%v", m.setup.step, m.setup.loadingModels)
	}

	// Simulate discovered local Ollama models arriving asynchronously
	next, _ = m.Update(discoveredModelsMsg{
		providerID: "ollama",
		baseURL:    "http://localhost:11434/v1",
		models:     []llm.ModelInfo{{ID: "qwen2.5:14b", DisplayName: "Installed in Ollama"}},
	})
	m = next.(Model)
	if m.setup.filteredModels[0].ID != "qwen2.5:14b" {
		t.Fatalf("expected live Ollama model first, got %+v", m.setup.filteredModels)
	}

	// Confirm first model from list -> resumes scanning explicit target path!
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.State() != StateScanning || m.opts.TargetPath != target {
		t.Fatalf("expected StateScanning for %s, got state=%v target=%s", target, m.State(), m.opts.TargetPath)
	}
}

func TestHomeFolderPickerAndHistoryUndo(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "finance"), 0o755)
	movedPath := filepath.Join(root, "finance", "receipt.pdf")
	_ = os.WriteFile(movedPath, []byte("receipt-bytes"), 0o644)
	fi, _ := os.Stat(movedPath)

	store := history.NewStore(t.TempDir())
	tx := &history.Transaction{
		ID:          "20261229-150000-abcd",
		Timestamp:   time.Now().UTC(),
		Root:        root,
		Status:      history.StatusApplied,
		Moves:       []history.RecordedMove{{From: "receipt.pdf", To: "finance/receipt.pdf", SizeBytes: fi.Size(), ModTime: fi.ModTime().UTC()}},
		CreatedDirs: []string{"finance"},
	}
	if err := store.Save(tx); err != nil {
		t.Fatalf("Save tx: %v", err)
	}

	m := NewModel(Options{
		StartMode:     StartHome,
		NeedsSetup:    false,
		ConfigPath:    filepath.Join(t.TempDir(), "config.yaml"),
		Config:        config.Default(),
		Provider:      &fakeProvider{},
		EndpointLabel: "openai/gpt-4o-mini",
		Store:         store,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
	})

	// 1. Open "History & Undo" (index 2) and undo transaction right inside TUI
	next, _ := m.Update(keyMsg("down"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("down"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.State() != StateHistory {
		t.Fatalf("expected StateHistory, got %v", m.State())
	}
	if !strings.Contains(m.View(), "receipt.pdf → finance/receipt.pdf") {
		t.Fatalf("expected move preview in History view:\n%s", m.View())
	}

	next, _ = m.Update(keyMsg("u"))
	m = next.(Model)
	if _, err := os.Stat(filepath.Join(root, "receipt.pdf")); err != nil {
		t.Fatalf("expected receipt.pdf restored via TUI history undo: %v", err)
	}

	// Return to Home menu via Esc
	next, _ = m.Update(keyMsg("esc"))
	m = next.(Model)
	if m.State() != StateHome {
		t.Fatalf("expected return to StateHome, got %v", m.State())
	}

	// 2. Open "Choose a folder..." (index 1) -> "Type a custom path..." -> enter root
	m.homeCursor = 1
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.State() != StateFolderPicker {
		t.Fatalf("expected StateFolderPicker, got %v", m.State())
	}

	// Select last item ("Type a custom path…")
	m.picker.cursor = len(m.picker.quickItems) - 1
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if !m.picker.typingPath {
		t.Fatal("expected typingPath mode")
	}

	m.input.SetValue(root)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.State() != StateScanning || m.opts.TargetPath != root {
		t.Fatalf("expected StateScanning for %s, got state=%v target=%s", root, m.State(), m.opts.TargetPath)
	}

	// 3. Verify folder browser excludes macOS bundles (.app, .xcodeproj) and symlinks
	browseRoot := t.TempDir()
	_ = os.MkdirAll(filepath.Join(browseRoot, "NormalDir"), 0o755)
	_ = os.MkdirAll(filepath.Join(browseRoot, "Demo.app"), 0o755)
	_ = os.MkdirAll(filepath.Join(browseRoot, "Proj.xcodeproj"), 0o755)
	_ = os.Symlink(filepath.Join(browseRoot, "NormalDir"), filepath.Join(browseRoot, "LinkDir"))

	m.loadBrowseDir(browseRoot)
	for _, item := range m.picker.browseItems {
		if strings.Contains(item.label, "Demo.app") || strings.Contains(item.label, "Proj.xcodeproj") || strings.Contains(item.label, "LinkDir") {
			t.Errorf("folder browser should exclude bundle/symlink, found %q", item.label)
		}
	}
}

func TestHomeUpdateBannerAndManualHotkey(t *testing.T) {
	var sawBypassCache bool
	m := NewModel(Options{
		StartMode:     StartHome,
		NeedsSetup:    false,
		Version:       "0.1.1",
		ConfigPath:    filepath.Join(t.TempDir(), "config.yaml"),
		Config:        config.Default(),
		Provider:      &fakeProvider{},
		EndpointLabel: "openai/gpt-4o-mini",
		Store:         history.NewStore(t.TempDir()),
		CheckUpdate: func(_ context.Context, bypassCache bool) (*updater.CheckResult, error) {
			sawBypassCache = bypassCache
			return &updater.CheckResult{
				CurrentVersion:  "0.1.1",
				LatestVersion:   "0.1.1",
				UpdateAvailable: false,
			}, nil
		},
	})

	// 1. Pressing 'u' before an update is known triggers a manual cache-bypassing check.
	next, cmd := m.Update(keyMsg("u"))
	m = next.(Model)
	if cmd == nil {
		t.Fatal("expected manual checkUpdateCmd when pressing u")
	}
	msg := cmd()
	next, _ = m.Update(msg)
	m = next.(Model)
	if !sawBypassCache {
		t.Fatal("expected manual 'u' update check to bypass cache")
	}
	if m.WantUpdate() {
		t.Fatal("expected WantUpdate=false when already up to date")
	}
	if !strings.Contains(m.View(), "already up to date") {
		t.Fatalf("expected up-to-date notice in home view:\n%s", m.View())
	}

	// 2. Receiving an available update renders Mole-style banner and 'u' exits with WantUpdate=true.
	next, _ = m.Update(updateCheckMsg{
		res: &updater.CheckResult{
			CurrentVersion:  "0.1.1",
			LatestVersion:   "0.1.2",
			UpdateAvailable: true,
		},
	})
	m = next.(Model)
	homeView := m.View()
	if !strings.Contains(homeView, "Update 0.1.2 available, run ") || !strings.Contains(homeView, "tame update") {
		t.Fatalf("expected Mole-style update banner in home view:\n%s", homeView)
	}
	if !strings.Contains(homeView, "U Update") {
		t.Fatalf("expected U Update in home help bar:\n%s", homeView)
	}

	next, _ = m.Update(keyMsg("u"))
	m = next.(Model)
	if !m.WantUpdate() {
		t.Fatal("expected pressing 'u' with available update to set WantUpdate=true")
	}
}

func TestLogoTickDoesNotMultiplyAcrossSettingsRoundTripsAndShowsVersion(t *testing.T) {
	m := NewModel(Options{
		StartMode:     StartHome,
		NeedsSetup:    false,
		Version:       "0.1.3",
		ConfigPath:    filepath.Join(t.TempDir(), "config.yaml"),
		Config:        config.Default(),
		Provider:      &fakeProvider{},
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})

	if !strings.Contains(m.View(), "v0.1.3") {
		t.Fatalf("expected version badge v0.1.3 in home logo header:\n%s", m.View())
	}

	initialID := m.logoTickID

	// Enter menu 4 (LLM & Settings) and return to Home twice.
	for i := 0; i < 2; i++ {
		next, _ := m.Update(keyMsg("4"))
		m = next.(Model)
		if m.State() != StateSetup {
			t.Fatalf("expected StateSetup on key '4', got %v", m.State())
		}
		next, _ = m.Update(keyMsg("esc"))
		m = next.(Model)
		if m.State() != StateHome {
			t.Fatalf("expected StateHome on esc, got %v", m.State())
		}
	}

	if m.logoTickID <= initialID {
		t.Fatalf("expected logoTickID to advance across transitions, initial=%d current=%d", initialID, m.logoTickID)
	}

	// Any stale tick from before or mid-transition must be ignored and must NOT reschedule.
	frameBefore := m.logoFrame
	for staleID := initialID; staleID < m.logoTickID; staleID++ {
		next, cmd := m.Update(logoTickMsg{id: staleID})
		m = next.(Model)
		if m.logoFrame != frameBefore || cmd != nil {
			t.Fatalf("stale logoTickMsg{id:%d} should be dropped without advancing frame or rescheduling (frame=%d, cmd=%v)", staleID, m.logoFrame, cmd)
		}
	}

	// Only the active generation ID advances the frame once and reschedules.
	next, cmd := m.Update(logoTickMsg{id: m.logoTickID})
	m = next.(Model)
	if m.logoFrame != frameBefore+1 || cmd == nil {
		t.Fatalf("active logoTickMsg{id:%d} should advance frame once and reschedule (frame=%d, cmd=%v)", m.logoTickID, m.logoFrame, cmd)
	}
}
