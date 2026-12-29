package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osykdev/tame/internal/config"
	"github.com/osykdev/tame/internal/llm"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/tui"
	"github.com/osykdev/tame/internal/updater"
)

type stubProvider struct {
	ops     []planner.RawOperation
	options []llm.PlanOption
}

func (s *stubProvider) Plan(_ context.Context, _ llm.PlanRequest) (*llm.PlanResponse, error) {
	if len(s.options) > 0 {
		return &llm.PlanResponse{
			Options:    s.options,
			Summary:    s.options[0].Summary,
			Operations: s.options[0].Operations,
			Model:      "stub-model",
		}, nil
	}
	return &llm.PlanResponse{
		Options: []llm.PlanOption{{Title: "By Topic", Summary: "Organized into finance and docs", Operations: s.ops}},
		Summary: "Organized into finance and docs",
		Operations: s.ops,
		Model:      "stub-model",
	}, nil
}

func (s *stubProvider) EstimateTokens(_ llm.PlanRequest) int { return 310 }
func (s *stubProvider) ModelName() string                    { return "stub-model" }

func testDeps(t *testing.T, ops []planner.RawOperation) (Deps, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	t.Setenv("TAME_API_KEY", "sk-test")
	t.Setenv("OPENAI_API_KEY", "")

	var stdout, stderr bytes.Buffer
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	histDir := filepath.Join(t.TempDir(), "history")

	return Deps{
		Stdout:     &stdout,
		Stderr:     &stderr,
		Stdin:      strings.NewReader(""),
		ConfigPath: cfgPath,
		HistoryDir: histDir,
		Version:    "0.1.0-test",
		NewProvider: func(_ *config.Config) llm.Provider {
			return &stubProvider{ops: ops}
		},
	}, &stdout, &stderr
}

func TestHeadlessDryRunJSONApplyHistoryAndUndo(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "invoice.pdf"), []byte("pdf"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "notes.md"), []byte("md"), 0o644)

	ops := []planner.RawOperation{
		{From: "invoice.pdf", To: "finance/invoice.pdf", Reason: "invoice"},
		{From: "notes.md", To: "docs/notes.md", Reason: "notes"},
	}

	deps, stdout, _ := testDeps(t, ops)

	// 1. --dry-run --json must not touch disk and must emit valid JSON with estimated_tokens
	cmd := NewRootCmd(deps)
	cmd.SetArgs([]string{root, "--dry-run", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("dry-run --json failed: %v", err)
	}
	var dryPayload map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &dryPayload); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, stdout.String())
	}
	if dryPayload["estimated_tokens"].(float64) != 310 {
		t.Fatalf("expected estimated_tokens=310, got %v", dryPayload["estimated_tokens"])
	}
	if _, err := os.Stat(filepath.Join(root, "invoice.pdf")); err != nil {
		t.Fatalf("dry-run should not move files: %v", err)
	}

	// 2. --yes applies moves cleanly
	stdout.Reset()
	cmd = NewRootCmd(deps)
	cmd.SetArgs([]string{root, "--yes"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("--yes apply failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Undo anytime: tame undo ") {
		t.Fatalf("expected undo hint, got:\n%s", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(root, "finance/invoice.pdf")); err != nil {
		t.Fatalf("expected moved file: %v", err)
	}

	// 3. history lists the applied transaction
	stdout.Reset()
	cmd = NewRootCmd(deps)
	cmd.SetArgs([]string{"history"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("history failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "applied") {
		t.Fatalf("expected applied tx in history:\n%s", stdout.String())
	}

	// 4. undo restores everything cleanly
	stdout.Reset()
	cmd = NewRootCmd(deps)
	cmd.SetArgs([]string{"undo"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("undo failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "invoice.pdf")); err != nil {
		t.Fatalf("expected invoice.pdf restored: %v", err)
	}
}

func TestHeadlessYesAbortsAllOrNothingOnConflict(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "a.pdf"), []byte("1"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "b.pdf"), []byte("2"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "docs", "b.pdf"), []byte("existing"), 0o644)

	ops := []planner.RawOperation{
		{From: "a.pdf", To: "docs/a.pdf", Reason: "ok"},
		{From: "b.pdf", To: "docs/b.pdf", Reason: "collides"},
	}

	deps, _, _ := testDeps(t, ops)
	cmd := NewRootCmd(deps)
	cmd.SetArgs([]string{root, "--yes"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected --yes to abort on conflict")
	}

	// Neither file should have moved
	if _, err := os.Stat(filepath.Join(root, "a.pdf")); err != nil {
		t.Fatalf("expected a.pdf untouched on abort: %v", err)
	}
}

func TestConfigInitSetAndShow(t *testing.T) {
	deps, stdout, _ := testDeps(t, nil)

	cmd := NewRootCmd(deps)
	cmd.SetArgs([]string{"config", "init"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("config init: %v", err)
	}

	cmd = NewRootCmd(deps)
	cmd.SetArgs([]string{"config", "set", "model", "qwen2.5:7b"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("config set: %v", err)
	}

	stdout.Reset()
	cmd = NewRootCmd(deps)
	cmd.SetArgs([]string{"config", "show"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("config show: %v", err)
	}
	if !strings.Contains(stdout.String(), "qwen2.5:7b") {
		t.Fatalf("expected updated model in config show:\n%s", stdout.String())
	}
}

func TestBareTameLaunchesHomeAndFirstRunSetup(t *testing.T) {
	t.Setenv("TAME_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("TAME_BASE_URL", "")

	var captured tui.Options
	deps := Deps{
		Stdout:     &bytes.Buffer{},
		Stderr:     &bytes.Buffer{},
		Stdin:      strings.NewReader(""),
		ConfigPath: filepath.Join(t.TempDir(), "nonexistent.yaml"),
		HistoryDir: filepath.Join(t.TempDir(), "history"),
		Version:    "test",
		NewProvider: func(_ *config.Config) llm.Provider {
			return &stubProvider{}
		},
		RunTUI: func(opts tui.Options) (tui.Model, error) {
			captured = opts
			return tui.Model{}, nil
		},
	}

	// Bare `tame` without config -> StartHome + NeedsSetup=true
	cmd := NewRootCmd(deps)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("bare tame failed: %v", err)
	}
	if captured.StartMode != tui.StartHome || !captured.NeedsSetup {
		t.Fatalf("expected StartHome + NeedsSetup=true, got mode=%v needsSetup=%v", captured.StartMode, captured.NeedsSetup)
	}

	// Bare `tame` with env key configured -> StartHome + NeedsSetup=false
	t.Setenv("OPENAI_API_KEY", "sk-configured")
	cmd = NewRootCmd(deps)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("bare tame (configured) failed: %v", err)
	}
	if captured.StartMode != tui.StartHome || captured.NeedsSetup {
		t.Fatalf("expected StartHome + NeedsSetup=false, got mode=%v needsSetup=%v", captured.StartMode, captured.NeedsSetup)
	}

	// Explicit path `tame /tmp` -> StartScan
	cmd = NewRootCmd(deps)
	cmd.SetArgs([]string{"/tmp"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("tame /tmp failed: %v", err)
	}
	if captured.StartMode != tui.StartScan || captured.TargetPath != "/tmp" {
		t.Fatalf("expected StartScan for /tmp, got mode=%v target=%s", captured.StartMode, captured.TargetPath)
	}
}

func TestHeadlessOptionFlagSelectsSecondStrategy(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "invoice.pdf"), []byte("pdf"), 0o644)

	deps, _, _ := testDeps(t, nil)
	deps.NewProvider = func(_ *config.Config) llm.Provider {
		return &stubProvider{
			options: []llm.PlanOption{
				{Title: "By Topic", Summary: "topic", Operations: []planner.RawOperation{{From: "invoice.pdf", To: "finance/invoice.pdf", Reason: "r"}}},
				{Title: "Numbered", Summary: "num", Operations: []planner.RawOperation{{From: "invoice.pdf", To: "01_finance/invoice.pdf", Reason: "r"}}},
			},
		}
	}

	cmd := NewRootCmd(deps)
	cmd.SetArgs([]string{root, "--yes", "--option", "2"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("--yes --option 2 failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "01_finance", "invoice.pdf")); err != nil {
		t.Fatalf("expected Option 2 destination 01_finance/invoice.pdf: %v", err)
	}
}

func TestVersionFlagMatchesSubcommand(t *testing.T) {
	deps, stdout, _ := testDeps(t, nil)
	cmd := NewRootCmd(deps)
	cmd.SetArgs([]string{"--version"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("--version failed: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "tame 0.1.0-test" {
		t.Fatalf("unexpected --version output: %q", stdout.String())
	}
}

func TestUpdateCommandCheckAndApply(t *testing.T) {
	deps, stdout, _ := testDeps(t, nil)
	deps.Version = "0.1.1"
	available := true
	deps.CheckUpdate = func(_ context.Context, cur string, bypass bool) (*updater.CheckResult, error) {
		if !bypass {
			t.Errorf("expected --check to bypass cache")
		}
		latest := "0.1.1"
		if available {
			latest = "0.1.2"
		}
		return &updater.CheckResult{
			CurrentVersion:  cur,
			LatestVersion:   latest,
			UpdateAvailable: available,
		}, nil
	}
	deps.PerformUpdate = func(_ context.Context, cur string, force bool, _, _ io.Writer) (*updater.UpdateOutcome, error) {
		return &updater.UpdateOutcome{
			PreviousVersion: cur,
			NewVersion:      "0.1.2",
			Method:          updater.MethodHomebrew,
		}, nil
	}

	// 1. tame update --check (update available)
	cmd := NewRootCmd(deps)
	cmd.SetArgs([]string{"update", "--check"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("update --check failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Update 0.1.2 available") {
		t.Fatalf("unexpected check output: %q", stdout.String())
	}

	// 2. tame update --check (already up to date)
	available = false
	stdout.Reset()
	cmd = NewRootCmd(deps)
	cmd.SetArgs([]string{"update", "--check"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("update --check (current) failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "is up to date") {
		t.Fatalf("unexpected up-to-date output: %q", stdout.String())
	}

	// 3. tame update (performs quiet upgrade with clean Complete output)
	stdout.Reset()
	cmd = NewRootCmd(deps)
	cmd.SetArgs([]string{"update"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "✓ Complete (tame 0.1.1 → 0.1.2)") {
		t.Fatalf("unexpected update output: %q", stdout.String())
	}
}
