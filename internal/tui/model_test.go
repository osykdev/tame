package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/llm"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

type fakeProvider struct {
	planCalls int
	resp      *llm.PlanResponse
	refine    *llm.PlanResponse
}

func (f *fakeProvider) Plan(_ context.Context, req llm.PlanRequest) (*llm.PlanResponse, error) {
	f.planCalls++
	if req.CurrentPlan != nil && f.refine != nil {
		return f.refine, nil
	}
	return f.resp, nil
}

func (f *fakeProvider) EstimateTokens(req llm.PlanRequest) int {
	if req.CurrentPlan != nil {
		return 780
	}
	return 420
}

func (f *fakeProvider) ModelName() string { return "mock-model" }

func keyMsg(k string) tea.KeyMsg {
	switch k {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case "tab":
		return tea.KeyMsg{Type: tea.KeyTab}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	case "left":
		return tea.KeyMsg{Type: tea.KeyLeft}
	case "right":
		return tea.KeyMsg{Type: tea.KeyRight}
	case "pgup":
		return tea.KeyMsg{Type: tea.KeyPgUp}
	case "pgdown":
		return tea.KeyMsg{Type: tea.KeyPgDown}
	case "home":
		return tea.KeyMsg{Type: tea.KeyHome}
	case "end":
		return tea.KeyMsg{Type: tea.KeyEnd}
	case "ctrl+u":
		return tea.KeyMsg{Type: tea.KeyCtrlU}
	case "ctrl+d":
		return tea.KeyMsg{Type: tea.KeyCtrlD}
	case " ":
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{' '}}
	default:
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
	}
}

func typeString(m Model, s string) Model {
	for _, r := range s {
		next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = next.(Model)
	}
	return m
}

func TestTUISplitPaneEditRefineAndApplyFlow(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "invoice.pdf"), []byte("pdf"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "spec.md"), []byte("md"), 0o644)

	prov := &fakeProvider{
		resp: &llm.PlanResponse{
			Summary: "Initial plan",
			Operations: []planner.RawOperation{
				{From: "invoice.pdf", To: "receipts/invoice.pdf", Reason: "receipt"},
				{From: "spec.md", To: "docs/spec.md", Reason: "doc"},
			},
		},
		refine: &llm.PlanResponse{
			Summary: "Refined plan",
			Operations: []planner.RawOperation{
				{From: "invoice.pdf", To: "finance/invoice.pdf", Reason: "merged"},
				{From: "spec.md", To: "work/spec.md", Reason: "refined"},
			},
		},
	}

	store := history.NewStore(t.TempDir())
	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      prov,
		EndpointLabel: "local/mock-model",
		Store:         store,
	})

	// Resize to wide split-pane
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 34})
	m = next.(Model)

	// Run scan cmd
	scanMsg := m.scanCmd()()
	next, _ = m.Update(scanMsg)
	m = next.(Model)
	if m.State() != StatePreflight {
		t.Fatalf("expected StatePreflight, got %v", m.State())
	}
	if !strings.Contains(m.View(), "~420 tokens") {
		t.Fatalf("expected token estimate in preflight view:\n%s", m.View())
	}

	// Confirm preflight -> trigger planning
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.State() != StatePlanning {
		t.Fatalf("expected StatePlanning, got %v", m.State())
	}
	pMsg := m.planCmd("", false)()
	next, _ = m.Update(pMsg)
	m = next.(Model)
	if m.State() != StateReview {
		t.Fatalf("expected StateReview, got %v", m.State())
	}

	// Verify initial focus is After and wide split-pane renders BOTH panes with aligned borders
	if m.focus != paneAfter {
		t.Fatalf("expected initial focus in StateReview to be paneAfter, got %v", m.focus)
	}
	wideView := m.View()
	if !strings.Contains(wideView, "Before (current") || !strings.Contains(wideView, "After") {
		t.Fatalf("expected split-pane Before & After headers, got:\n%s", wideView)
	}

	// Verify split-pane box top/middle/bottom border lines all have identical visual width (no jagged edges or height drift)
	var boxLines []string
	for _, line := range strings.Split(wideView, "\n") {
		if strings.Contains(line, "╭") || strings.Contains(line, "│") || strings.Contains(line, "╰") {
			boxLines = append(boxLines, line)
		}
	}
	if len(boxLines) < 4 {
		t.Fatalf("expected bordered box lines, got %d", len(boxLines))
	}
	expectedW := lipgloss.Width(boxLines[0])
	for i, bl := range boxLines {
		if gotW := lipgloss.Width(bl); gotW != expectedW {
			t.Errorf("box line %d width mismatch: got %d, want %d\nline: %q", i, gotW, expectedW, bl)
		}
	}
	if strings.Count(boxLines[0], "╭") != 2 || strings.Count(boxLines[len(boxLines)-1], "╰") != 2 {
		t.Errorf("expected both split-pane boxes to share top and bottom border rows:\ntop:    %q\nbottom: %q", boxLines[0], boxLines[len(boxLines)-1])
	}

	// Focused on After: [0]=docs/ folder, [1]=spec.md, [2]=receipts/ folder, [3]=invoice.pdf.
	// Move down to spec.md and inline edit to "engineering"
	next, _ = m.Update(keyMsg("down"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("e"))
	m = next.(Model)
	if m.mode != modeEditFile {
		t.Fatalf("expected modeEditFile, got %v", m.mode)
	}

	// Clear existing "docs" via SetValue test or backspace and type traversal "../bad"
	m.input.SetValue("../bad")
	m.validateEditLive()
	if m.editLiveErr == "" {
		t.Fatal("expected live validation error for ../bad")
	}

	// Now set valid destination "engineering" and confirm
	m.input.SetValue("engineering")
	m.validateEditLive()
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.mode != modeNormal {
		t.Fatalf("expected modeNormal after valid edit, got %v (err=%s)", m.mode, m.editLiveErr)
	}

	// Trigger refinement via `r` -> must show token estimate confirm before sending!
	next, _ = m.Update(keyMsg("r"))
	m = next.(Model)
	m = typeString(m, "move receipts into finance")
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.mode != modeReplanConfirm {
		t.Fatalf("expected modeReplanConfirm, got %v", m.mode)
	}
	if !strings.Contains(m.View(), "~780 tokens") {
		t.Fatalf("expected inline refinement token confirmation in view:\n%s", m.View())
	}

	// Confirm refinement -> spec.md must STAY in engineering/ (UserEdited lock), invoice.pdf moves to finance/
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	refMsg := m.planCmd(m.pendingRefineStr, true)()
	next, _ = m.Update(refMsg)
	m = next.(Model)

	specOp := m.findOpByFrom("spec.md")
	invOp := m.findOpByFrom("invoice.pdf")
	if specOp.To != "engineering/spec.md" {
		t.Fatalf("expected UserEdited spec.md preserved at engineering/spec.md, got %s", specOp.To)
	}
	if invOp.To != "finance/invoice.pdf" {
		t.Fatalf("expected invoice.pdf refined to finance/invoice.pdf, got %s", invOp.To)
	}

	// Verify narrow fallback (< 100 cols) shows tabbed single pane
	next, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 28})
	m = next.(Model)
	narrowView := m.View()
	if !strings.Contains(narrowView, "(tab to switch)") {
		t.Fatalf("expected narrow tab toggle indicator, got:\n%s", narrowView)
	}

	// Apply plan -> enters 1-step confirmation prompt first, then confirms with Enter
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.mode != modeApplyConfirm || !strings.Contains(m.View(), "Apply 2 move(s) to disk?") {
		t.Fatalf("expected modeApplyConfirm gate before applying, mode=%v view:\n%s", m.mode, m.View())
	}
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.State() != StateApplying {
		t.Fatalf("expected StateApplying after confirm, got %v", m.State())
	}
	aMsg := m.applyCmd()()
	next, _ = m.Update(aMsg)
	m = next.(Model)
	if m.State() != StateDone || m.Transaction() == nil {
		t.Fatalf("expected StateDone with transaction, got state=%v err=%s", m.State(), m.errMsg)
	}
	if !strings.Contains(m.View(), "tame undo "+m.Transaction().ID) || !strings.Contains(m.View(), "[u] undo now") {
		t.Fatalf("expected undo command and [u] undo now in Done screen:\n%s", m.View())
	}

	// Pressing 'u' on Done screen immediately reverts the transaction on disk!
	next, _ = m.Update(keyMsg("u"))
	m = next.(Model)
	if !m.doneUndone || !strings.Contains(m.View(), "Reverted 2 file(s)") {
		t.Fatalf("expected instant undo from Done screen, doneUndone=%v view:\n%s", m.doneUndone, m.View())
	}
	if _, err := os.Stat(filepath.Join(root, "invoice.pdf")); err != nil {
		t.Fatalf("expected invoice.pdf restored to root after instant undo: %v", err)
	}
}

func TestLongKoreanNFDFilenamesKeepSplitPaneBordersAligned(t *testing.T) {
	root := t.TempDir()
	longNFD := norm.NFD.String("(부산동여자고등학교-11007 (첨부) 부산광역시교육청 교원인사과) (붙임1) 2026년도 2월말 정년퇴직자 포상안내.pdf")
	_ = os.WriteFile(filepath.Join(root, longNFD), []byte("pdf"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "Coupang.pdf"), []byte("pdf"), 0o644)

	prov := &fakeProvider{
		resp: &llm.PlanResponse{
			Summary: "Korean docs",
			Operations: []planner.RawOperation{
				{From: norm.NFC.String(longNFD), To: "공문서/" + norm.NFC.String(longNFD), Reason: "official doc"},
			},
		},
	}

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      prov,
		EndpointLabel: "openai/gpt-4o-mini",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 112, Height: 30})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)

	view := m.View()
	// Warning for omitted file should be visible
	if !strings.Contains(view, "⚠") {
		t.Errorf("expected warning banner for omitted file in review view:\n%s", view)
	}
	// Every bordered line must keep exact uniform width despite wide Korean characters
	var boxLines []string
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, "╭") || strings.Contains(line, "│") || strings.Contains(line, "╰") {
			boxLines = append(boxLines, line)
		}
	}
	wantW := lipgloss.Width(boxLines[0])
	for i, bl := range boxLines {
		if gotW := lipgloss.Width(bl); gotW != wantW {
			t.Errorf("Korean NFD box line %d width mismatch: got %d, want %d\nline: %q", i, gotW, wantW, bl)
		}
	}
}

func TestSwitchBetweenThreeStrategyOptionsWithLeftRight(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "수강확인서.pdf"), []byte("pdf"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "Coupang.pdf"), []byte("pdf"), 0o644)

	prov := &fakeProvider{
		resp: &llm.PlanResponse{
			Options: []llm.PlanOption{
				{
					Title:   "By Topic",
					Summary: "Grouped by subject",
					Operations: []planner.RawOperation{
						{From: "수강확인서.pdf", To: "교육/수강확인서.pdf", Reason: "education cert"},
						{From: "Coupang.pdf", To: "영수증/Coupang.pdf", Reason: "shopping receipt"},
					},
				},
				{
					Title:   "Numbered",
					Summary: "Numbered prefixes",
					Operations: []planner.RawOperation{
						{From: "수강확인서.pdf", To: "01_교육/수강확인서.pdf", Reason: "numbered edu"},
						{From: "Coupang.pdf", To: "02_결제/Coupang.pdf", Reason: "numbered billing"},
					},
				},
				{
					Title:   "By Year",
					Summary: "Grouped by year",
					Operations: []planner.RawOperation{
						{From: "수강확인서.pdf", To: "2026/수강확인서.pdf", Reason: "2026 doc"},
						{From: "Coupang.pdf", To: "2026/Coupang.pdf", Reason: "2026 doc"},
					},
				},
			},
		},
	}

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      prov,
		EndpointLabel: "openai/gpt-4o-mini",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 124, Height: 32})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)

	if len(m.plans) != 3 || m.activePlanIdx != 0 {
		t.Fatalf("expected 3 plans starting at index 0, got len=%d idx=%d", len(m.plans), m.activePlanIdx)
	}
	if !strings.Contains(m.View(), "[1/3 By Topic]") {
		t.Fatalf("expected active tab [1/3 By Topic] in view:\n%s", m.View())
	}

	// Switch to Before pane to toggle first file off in Option 1 with 't', then switch right to Option 2
	next, _ = m.Update(keyMsg("tab"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("t"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("right"))
	m = next.(Model)
	if m.activePlanIdx != 1 || !strings.Contains(m.View(), "[2/3 Numbered]") || !strings.Contains(m.View(), "01_교육/") {
		t.Fatalf("expected Option 2 Numbered with Korean folders, got idx=%d:\n%s", m.activePlanIdx, m.View())
	}

	// Switch right to Option 3, then right again wraps to Option 1 with toggle preserved!
	next, _ = m.Update(keyMsg("right"))
	m = next.(Model)
	if m.activePlanIdx != 2 || !strings.Contains(m.View(), "[3/3 By Year]") {
		t.Fatalf("expected Option 3 By Year, got idx=%d", m.activePlanIdx)
	}
	next, _ = m.Update(keyMsg("right"))
	m = next.(Model)
	if m.activePlanIdx != 0 {
		t.Fatalf("expected wrap back to Option 1, got %d", m.activePlanIdx)
	}
	if m.findOpByFrom("Coupang.pdf").Selected {
		t.Errorf("expected Option 1 manual toggle state preserved across tab switches")
	}
}

func TestPlanningElapsedTimerAndEscCancellation(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "a.pdf"), []byte("pdf"), 0o644)

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      &fakeProvider{resp: &llm.PlanResponse{Summary: "ok"}},
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(m.scanCmd()())
	m = next.(Model)

	// Start planning -> must show cancel hint and elapsed seconds after tick
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.State() != StatePlanning || m.planCancel == nil {
		t.Fatalf("expected StatePlanning with cancel func, got state=%v", m.State())
	}
	staleReqID := m.planReqID

	next, _ = m.Update(planElapsedTickMsg{reqID: staleReqID})
	m = next.(Model)
	if !strings.Contains(m.View(), "(1s)") || !strings.Contains(m.View(), "[esc] cancel") {
		t.Fatalf("expected elapsed seconds and cancel hint:\n%s", m.View())
	}

	// Press Esc -> cancels planning and returns to StatePreflight
	next, _ = m.Update(keyMsg("esc"))
	m = next.(Model)
	if m.State() != StatePreflight {
		t.Fatalf("expected Esc during planning to return to StatePreflight, got %v", m.State())
	}

	// A stale planDoneMsg from the cancelled request must be ignored
	next, _ = m.Update(planDoneMsg{reqID: staleReqID, resp: &llm.PlanResponse{Summary: "stale"}})
	m = next.(Model)
	if m.State() != StatePreflight {
		t.Fatalf("expected stale planDoneMsg to be ignored, got state=%v", m.State())
	}
}

func TestReviewJumpScrollingKeys(t *testing.T) {
	root := t.TempDir()
	var ops []planner.RawOperation
	for i := 0; i < 25; i++ {
		name := fmt.Sprintf("file_%02d.txt", i)
		_ = os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644)
		ops = append(ops, planner.RawOperation{From: name, To: "docs/" + name, Reason: "r"})
	}

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      &fakeProvider{resp: &llm.PlanResponse{Summary: "docs", Operations: ops}},
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 22})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)

	// pgdown jumps multiple entries down in After pane (1 folder + 25 files = 26 rows)
	next, _ = m.Update(keyMsg("pgdown"))
	m = next.(Model)
	if m.afterCursor < 5 {
		t.Fatalf("expected pgdown to jump multiple rows, got afterCursor=%d", m.afterCursor)
	}

	// end jumps to last row
	next, _ = m.Update(keyMsg("end"))
	m = next.(Model)
	if m.afterCursor != 25 {
		t.Fatalf("expected end to reach last item (25), got %d", m.afterCursor)
	}

	// home jumps back to first row
	next, _ = m.Update(keyMsg("home"))
	m = next.(Model)
	if m.afterCursor != 0 {
		t.Fatalf("expected home to return to 0, got %d", m.afterCursor)
	}
}

func TestLargeFolderPreflightProgressAndCollapsedOverview(t *testing.T) {
	root := t.TempDir()
	var ops []planner.RawOperation
	// Create 180 files (160 clustered IMG_xxxx.jpg + 20 unique docs) -> triggers both >80 large-folder mode and >150 auto-collapse!
	for i := 1; i <= 160; i++ {
		name := fmt.Sprintf("IMG_%04d.jpg", i)
		_ = os.WriteFile(filepath.Join(root, name), []byte("img"), 0o644)
		ops = append(ops, planner.RawOperation{From: name, To: "Photos/" + name, Reason: "Pattern img_<NUM>.jpg"})
	}
	for i := 1; i <= 20; i++ {
		name := fmt.Sprintf("note_%c_file.md", 'a'+(i%26))
		_ = os.WriteFile(filepath.Join(root, name), []byte("md"), 0o644)
		ops = append(ops, planner.RawOperation{From: name, To: "Notes/" + name, Reason: "Notes"})
	}

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      &fakeProvider{resp: &llm.PlanResponse{Summary: "large", Operations: ops}},
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 28})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)

	// 1. Preflight stays clean without exposing internal clustering/batch jargon
	preflightView := m.View()
	if strings.Contains(preflightView, "clusters") || strings.Contains(preflightView, "batch") || strings.Contains(preflightView, "fast-track") {
		t.Fatalf("Preflight should not expose internal algorithm jargon:\n%s", preflightView)
	}
	if !strings.Contains(preflightView, "180 files") {
		t.Fatalf("expected file count in Preflight:\n%s", preflightView)
	}

	// 2. Planning state displays clean user-facing percentage progress when planProgressMsg arrives
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(planProgressMsg{
		reqID: m.planReqID,
		progress: llm.PlanProgress{
			Stage:   "classify",
			Message: "Organizing files · 50% (90/180)",
		},
	})
	m = next.(Model)
	if !strings.Contains(m.View(), "Organizing files · 50% (90/180)") {
		t.Fatalf("expected clean percentage progress in StatePlanning:\n%s", m.View())
	}

	// 3. Arriving at Review with >150 ops starts focused on After AND keeps After folders collapsed!
	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)
	if m.State() != StateReview {
		t.Fatalf("expected StateReview, got %v", m.State())
	}
	if m.focus != paneAfter {
		t.Fatalf("expected initial focus on paneAfter, got %v", m.focus)
	}
	if !m.collapsed["Photos"] || !m.collapsed["Notes"] {
		t.Fatalf("expected After folders collapsed by default for >150 ops, got %+v", m.collapsed)
	}
	// Only the 2 collapsed folder header rows should appear in afterRows initially
	if len(m.afterRows) != 2 {
		t.Fatalf("expected 2 collapsed folder rows in After, got %d", len(m.afterRows))
	}

	// 4. Pressing 'C' expands all folders at once, and pressing 'C' again collapses all back!
	next, _ = m.Update(keyMsg("C"))
	m = next.(Model)
	if m.collapsed["Photos"] || m.collapsed["Notes"] {
		t.Fatalf("expected 'C' to expand all folders, got %+v", m.collapsed)
	}
	if len(m.afterRows) != 182 {
		t.Fatalf("expected 182 expanded rows (2 folders + 180 files), got %d", len(m.afterRows))
	}
	next, _ = m.Update(keyMsg("C"))
	m = next.(Model)
	if !m.collapsed["Photos"] || !m.collapsed["Notes"] {
		t.Fatalf("expected second 'C' to collapse all folders, got %+v", m.collapsed)
	}

	// 5. Switching to Before and pressing 'e' expands the focused file's collapsed folder and enters modeEditFile
	next, _ = m.Update(keyMsg("tab"))
	m = next.(Model)
	next, _ = m.Update(keyMsg("e"))
	m = next.(Model)
	if m.mode != modeEditFile || m.collapsed["Photos"] {
		t.Fatalf("expected 'e' from Before to expand Photos/ and open modeEditFile, mode=%v collapsed=%v", m.mode, m.collapsed["Photos"])
	}
}

func TestPreflightDeepPeekAndSmartRenameToggles(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "Safari.pdf"), []byte("pdf"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "1.txt"), []byte("보험 보장내용표 안내"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "수강확인서.pdf"), []byte("pdf"), 0o644)

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      &fakeProvider{resp: &llm.PlanResponse{Summary: "ok"}},
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(m.scanCmd()())
	m = next.(Model)

	if m.opaqueCount != 2 {
		t.Fatalf("expected 2 opaque files detected, got %d", m.opaqueCount)
	}
	if !strings.Contains(m.View(), "2 unreadable files") {
		t.Fatalf("expected unreadable files hint in Preflight:\n%s", m.View())
	}
	if strings.Contains(strings.ToLower(m.View()), "cryptic") {
		t.Fatalf("expected no 'cryptic' wording in Preflight:\n%s", m.View())
	}

	// Pressing 'n' enables Smart Rename and auto-enables Deep Peek when opaque files exist.
	next, _ = m.Update(keyMsg("n"))
	m = next.(Model)
	if !m.opts.PlanOpts.SmartRename || !m.deepPeek {
		t.Fatalf("expected 'n' to enable SmartRename & DeepPeek, smartRename=%v deepPeek=%v", m.opts.PlanOpts.SmartRename, m.deepPeek)
	}
	if !strings.Contains(m.View(), "Deep Peek") || !strings.Contains(m.View(), "Smart Rename") || !strings.Contains(m.View(), "2 unreadable") {
		t.Fatalf("expected Deep Peek & Smart Rename ON in Preflight:\n%s", m.View())
	}

	// Pressing 'd' toggles Deep Peek back OFF cleanly.
	next, _ = m.Update(keyMsg("d"))
	m = next.(Model)
	if m.deepPeek {
		t.Fatal("expected 'd' to toggle Deep Peek OFF")
	}
}

func TestSmartRenameHighlightsBadgesAndInlinePathEdit(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "1.pdf"), []byte("pdf"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "수강확인서.pdf"), []byte("pdf"), 0o644)

	opts := planner.DefaultOptions()
	opts.SmartRename = true
	prov := &fakeProvider{
		resp: &llm.PlanResponse{
			Summary: "Smart rename test",
			Operations: []planner.RawOperation{
				{From: "1.pdf", To: "금융/보험상품_보장내용.pdf", Reason: "insurance document"},
				{From: "수강확인서.pdf", To: "금융/수강확인서.pdf", Reason: "certificate"},
			},
		},
	}

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      opts,
		Provider:      prov,
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)

	view := m.View()
	if !strings.Contains(view, "1 renamed") {
		t.Fatalf("expected '1 renamed' badge in header & folder row:\n%s", view)
	}
	if !strings.Contains(view, "✎") {
		t.Fatalf("expected rename marker '✎' in Before pane:\n%s", view)
	}
	if !strings.Contains(view, "1.pdf") || !strings.Contains(view, "보험상품_보장내용.pdf") {
		t.Fatalf("expected old -> new filename in After pane:\n%s", view)
	}

	// Verify stable vertical height (no jitter) between folder row [0] and file row [1]
	linesOnFolder := strings.Count(view, "\n")
	next, _ = m.Update(keyMsg("down"))
	m = next.(Model)
	linesOnFile := strings.Count(m.View(), "\n")
	if linesOnFolder != linesOnFile {
		t.Fatalf("expected stable screen height between folder (%d lines) and file (%d lines) rows", linesOnFolder, linesOnFile)
	}

	// Cursor is now on 1.pdf (opaque) -> pressing 'e' opens full destination path editor!
	next, _ = m.Update(keyMsg("e"))
	m = next.(Model)
	if m.mode != modeEditFile {
		t.Fatalf("expected modeEditFile, got %v", m.mode)
	}
	if m.input.Value() != "금융/보험상품_보장내용.pdf" {
		t.Fatalf("expected full smart-renamed destination path prefilled, got %q", m.input.Value())
	}
	// User tweaks filename without typing .pdf -> extension must be preserved automatically!
	m.input.SetValue("금융/자동차보험_보장내역")
	m.validateEditLive()
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if op := m.findOpByFrom("1.pdf"); op == nil || op.To != "금융/자동차보험_보장내역.pdf" {
		t.Fatalf("expected smart-rename inline edit with preserved extension, got %+v", op)
	}

	// Apply (with 1-step confirm) and verify Done screen reports Renamed files count
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	if m.mode != modeApplyConfirm || !strings.Contains(m.View(), "(1 renamed)") {
		t.Fatalf("expected modeApplyConfirm with rename count, mode=%v view:\n%s", m.mode, m.View())
	}
	next, _ = m.Update(keyMsg("y"))
	m = next.(Model)
	next, _ = m.Update(m.applyCmd()())
	m = next.(Model)
	if m.State() != StateDone || !strings.Contains(m.View(), "Renamed files") {
		t.Fatalf("expected Done screen to show Renamed files count:\n%s", m.View())
	}
}

func TestReviewEscReturnsHomeAndClearsPromptState(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "a.pdf"), []byte("pdf"), 0o644)

	m := NewModel(Options{
		StartMode:     StartHome,
		TargetPath:    root,
		Prompt:        "old folder prompt",
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      &fakeProvider{resp: &llm.PlanResponse{Summary: "ok", Operations: []planner.RawOperation{{From: "a.pdf", To: "docs/a.pdf"}}}},
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	m.launchedFromHome = true
	m.state = StateScanning
	next, _ := m.Update(m.scanCmd()())
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(m.planCmd("old folder prompt", false)())
	m = next.(Model)
	if m.State() != StateReview {
		t.Fatalf("expected StateReview, got %v", m.State())
	}

	// Esc from review when launched from home returns to StateHome and clears stale Prompt
	next, _ = m.Update(keyMsg("esc"))
	m = next.(Model)
	if m.State() != StateHome {
		t.Fatalf("expected StateHome on Esc, got %v", m.State())
	}
	if m.opts.Prompt != "" {
		t.Fatalf("expected Prompt cleared on resetToHome, got %q", m.opts.Prompt)
	}
}

func TestNestedTreeIndentationIndependentCollapseAndParentActions(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "1.pdf"), []byte("pdf"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "계약서.pdf"), []byte("pdf"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "세금.pdf"), []byte("pdf"), 0o644)

	opts := planner.DefaultOptions()
	opts.SmartRename = true
	prov := &fakeProvider{
		resp: &llm.PlanResponse{
			Options: []llm.PlanOption{
				{
					Title:   "Nested Tree",
					Summary: "Hierarchical tree",
					Operations: []planner.RawOperation{
						{From: "1.pdf", To: "금융·주거/거래·대출/보험보장내역.pdf", Reason: "insurance"},
						{From: "계약서.pdf", To: "금융·주거/거래·대출/계약서.pdf", Reason: "contract"},
						{From: "세금.pdf", To: "금융·주거/보험·세금/세금.pdf", Reason: "tax"},
					},
				},
			},
		},
	}

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      opts,
		Provider:      prov,
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)

	// Expect hierarchical rows:
	// [0] 금융·주거 (depth 0, folder)
	// [1] 금융·주거/거래·대출 (depth 1, folder, label 거래·대출)
	// [2] 1.pdf (depth 2, file)
	// [3] 계약서.pdf (depth 2, file)
	// [4] 금융·주거/보험·세금 (depth 1, folder, label 보험·세금)
	// [5] 세금.pdf (depth 2, file)
	if len(m.afterRows) != 6 {
		t.Fatalf("expected 6 hierarchical tree rows, got %d: %+v", len(m.afterRows), m.afterRows)
	}
	if !m.afterRows[0].isFolder || m.afterRows[0].dir != "금융·주거" || m.afterRows[0].depth != 0 {
		t.Fatalf("unexpected root folder row: %+v", m.afterRows[0])
	}
	if !m.afterRows[1].isFolder || m.afterRows[1].dir != "금융·주거/거래·대출" || m.afterRows[1].label != "거래·대출" || m.afterRows[1].depth != 1 {
		t.Fatalf("unexpected child folder row: %+v", m.afterRows[1])
	}
	if m.afterRows[2].isFolder || m.afterRows[2].depth != 2 {
		t.Fatalf("unexpected nested file row: %+v", m.afterRows[2])
	}

	view := m.View()
	// Parent shows aggregate count + size + renamed count, child shows segment name without duplicating parent prefix!
	if !strings.Contains(view, "금융·주거/ (3 · 9 B · 1 renamed)") {
		t.Fatalf("expected parent aggregate count and size in tree view:\n%s", view)
	}
	if strings.Contains(view, "금융·주거/거래·대출/") {
		t.Fatalf("expected nested child folder rendered as indented segment '거래·대출/', not flattened '금융·주거/거래·대출/':\n%s", view)
	}
	if !strings.Contains(view, "거래·대출/ (2 · 6 B · 1 renamed)") || !strings.Contains(view, "보험·세금/ (1 · 3 B)") {
		t.Fatalf("expected indented child folders with their own counts and sizes:\n%s", view)
	}

	// Verify split-pane border alignment with nested indented Korean folders
	var boxLines []string
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, "╭") || strings.Contains(line, "│") || strings.Contains(line, "╰") {
			boxLines = append(boxLines, line)
		}
	}
	wantW := lipgloss.Width(boxLines[0])
	for i, bl := range boxLines {
		if gotW := lipgloss.Width(bl); gotW != wantW {
			t.Errorf("nested tree box line %d width mismatch: got %d, want %d\nline: %q", i, gotW, wantW, bl)
		}
	}

	// Collapse ONLY child folder 거래·대출/ (cursor down -> row [1] -> press Space!)
	next, _ = m.Update(keyMsg("down"))
	m = next.(Model)
	next, _ = m.Update(keyMsg(" "))
	m = next.(Model)
	if !m.collapsed["금융·주거/거래·대출"] || m.collapsed["금융·주거"] {
		t.Fatalf("expected only child folder collapsed via Space, got %+v", m.collapsed)
	}
	// Rows should now be: 금융·주거, 거래·대출(collapsed), 보험·세금, 세금.pdf -> 4 rows!
	if len(m.afterRows) != 4 {
		t.Fatalf("expected 4 rows after collapsing child folder, got %d", len(m.afterRows))
	}

	// Move up to parent 금융·주거 and collapse it with Space -> hides all children (1 row total!)
	next, _ = m.Update(keyMsg("up"))
	m = next.(Model)
	next, _ = m.Update(keyMsg(" "))
	m = next.(Model)
	if len(m.afterRows) != 1 {
		t.Fatalf("expected 1 row after collapsing parent folder, got %d", len(m.afterRows))
	}

	// Toggle 't' on parent folder -> unstages all 3 files across both nested subfolders!
	next, _ = m.Update(keyMsg("t"))
	m = next.(Model)
	staged, _, _ := m.plan.Stats()
	if staged != 0 {
		t.Fatalf("expected parent 't' toggle to unstage all 3 descendant files, got staged=%d", staged)
	}

	// Press 'C' -> expands both parent and child folders back to all 6 rows!
	next, _ = m.Update(keyMsg("C"))
	m = next.(Model)
	if len(m.afterRows) != 6 {
		t.Fatalf("expected 'C' to expand all nested folders to 6 rows, got %d", len(m.afterRows))
	}
}

func TestLargeNestedTreeAutoExpandsDepth1AndCollapsesLeafDepth2(t *testing.T) {
	root := t.TempDir()
	var ops []planner.RawOperation
	for i := 1; i <= 100; i++ {
		name := fmt.Sprintf("IMG_%04d.jpg", i)
		_ = os.WriteFile(filepath.Join(root, name), []byte("img"), 0o644)
		ops = append(ops, planner.RawOperation{From: name, To: "이미지/카메라 사진/" + name})
	}
	for i := 1; i <= 60; i++ {
		name := fmt.Sprintf("doc_%03d.pdf", i)
		_ = os.WriteFile(filepath.Join(root, name), []byte("pdf"), 0o644)
		ops = append(ops, planner.RawOperation{From: name, To: "교육/시험·평가/" + name})
	}

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      &fakeProvider{resp: &llm.PlanResponse{Options: []llm.PlanOption{{Title: "Nested Tree", Summary: "2-level", Operations: ops}}}},
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 28})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)

	// Depth-1 parents (이미지, 교육) must stay EXPANDED; depth-2 leaf folders (이미지/카메라 사진, 교육/시험·평가) collapsed!
	if m.collapsed["이미지"] || m.collapsed["교육"] {
		t.Fatalf("expected depth-1 parent folders expanded by default, got %+v", m.collapsed)
	}
	if !m.collapsed["이미지/카메라 사진"] || !m.collapsed["교육/시험·평가"] {
		t.Fatalf("expected depth-2 leaf folders collapsed by default, got %+v", m.collapsed)
	}
	// Total visible rows: 2 depth-1 parents + 2 depth-2 children = 4 rows!
	if len(m.afterRows) != 4 {
		t.Fatalf("expected 4 visible 2-depth tree rows on load, got %d", len(m.afterRows))
	}
}

func TestReviewSearchRenamedFilterRevertXNumberKeysAndBeforeDest(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "1.pdf"), []byte("보험 보장내용"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "계약서.pdf"), []byte("계약"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "회의록.md"), []byte("회의"), 0o644)

	opts := planner.DefaultOptions()
	opts.SmartRename = true
	prov := &fakeProvider{
		resp: &llm.PlanResponse{
			Options: []llm.PlanOption{
				{
					Title:   "Nested Tree",
					Summary: "Tree",
					Operations: []planner.RawOperation{
						{From: "1.pdf", To: "금융/보험/보험보장내역.pdf", Reason: "insurance"},
						{From: "계약서.pdf", To: "금융/계약/계약서.pdf", Reason: "contract"},
						{From: "회의록.md", To: "업무/회의록.md", Reason: "meeting"},
					},
				},
				{
					Title:   "Numbered",
					Summary: "Num",
					Operations: []planner.RawOperation{
						{From: "1.pdf", To: "01_금융/보험보장내역.pdf", Reason: "insurance"},
						{From: "계약서.pdf", To: "01_금융/계약서.pdf", Reason: "contract"},
						{From: "회의록.md", To: "02_업무/회의록.md", Reason: "meeting"},
					},
				},
			},
		},
	}

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      opts,
		Provider:      prov,
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)

	// Preflight must preview sample unreadable filename (1.pdf) inside Smart Rename row
	if !strings.Contains(m.View(), "Smart Rename") || !strings.Contains(m.View(), "1.pdf") {
		t.Fatalf("expected unreadable filename sample preview in Preflight:\n%s", m.View())
	}

	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)

	// 1. Number key '2' jumps directly to Option 2, '1' returns to Option 1
	next, _ = m.Update(keyMsg("2"))
	m = next.(Model)
	if m.activePlanIdx != 1 || m.plan.Title != "Numbered" {
		t.Fatalf("expected key '2' to switch to Numbered, got idx=%d title=%s", m.activePlanIdx, m.plan.Title)
	}
	next, _ = m.Update(keyMsg("1"))
	m = next.(Model)
	if m.activePlanIdx != 0 {
		t.Fatalf("expected key '1' to switch back to Option 1, got %d", m.activePlanIdx)
	}

	// 2. Press 'f' -> Renamed-only filter shows only 1.pdf's branch!
	next, _ = m.Update(keyMsg("f"))
	m = next.(Model)
	if !m.renamedOnly || m.filteredMatches != 1 {
		t.Fatalf("expected renamedOnly with 1 match, renamedOnly=%v matches=%d", m.renamedOnly, m.filteredMatches)
	}
	if !strings.Contains(m.View(), "보험보장내역.pdf") || strings.Contains(m.View(), "회의록.md") {
		// Note: Before pane still shows all current files, check afterRows directly!
		for _, r := range m.afterRows {
			if !r.isFolder {
				op := m.findOp(r.opID)
				if op.From != "1.pdf" {
					t.Fatalf("expected only renamed 1.pdf in filtered afterRows, got %+v", op)
				}
			}
		}
	}
	// Esc clears filter (stays in StateReview instead of quitting!)
	next, _ = m.Update(keyMsg("esc"))
	m = next.(Model)
	if m.State() != StateReview || m.renamedOnly {
		t.Fatalf("expected Esc to clear filter and stay in StateReview, state=%v renamedOnly=%v", m.State(), m.renamedOnly)
	}

	// 3. Live search '/' filters by folder or filename
	next, _ = m.Update(keyMsg("/"))
	m = next.(Model)
	if m.mode != modeSearch {
		t.Fatalf("expected modeSearch, got %v", m.mode)
	}
	m = typeString(m, "회의")
	if m.filteredMatches != 1 {
		t.Fatalf("expected 1 search match for '회의', got %d", m.filteredMatches)
	}
	next, _ = m.Update(keyMsg("esc"))
	m = next.(Model)
	if m.mode != modeNormal || m.searchQuery != "" {
		t.Fatalf("expected Esc in search to clear query and return to normal, mode=%v q=%q", m.mode, m.searchQuery)
	}

	// 4. Press 'x' on renamed 1.pdf keeps original name (1.pdf) in same folder, pressing 'x' again restores rename!
	// Navigate to 1.pdf row: [0]=금융, [1]=계약, [2]=계약서.pdf, [3]=보험, [4]=1.pdf
	for i, r := range m.afterRows {
		if !r.isFolder && m.findOp(r.opID).From == "1.pdf" {
			m.afterCursor = i
			break
		}
	}
	next, _ = m.Update(keyMsg("x"))
	m = next.(Model)
	if op := m.findOpByFrom("1.pdf"); op.To != "금융/보험/1.pdf" {
		t.Fatalf("expected 'x' to keep original filename in same folder (금융/보험/1.pdf), got %s", op.To)
	}
	next, _ = m.Update(keyMsg("x"))
	m = next.(Model)
	if op := m.findOpByFrom("1.pdf"); op.To != "금융/보험/보험보장내역.pdf" {
		t.Fatalf("expected second 'x' to restore renamed filename, got %s", op.To)
	}

	// 5. Tab to Before pane shows scroll position (1/3) and destination path in detail bar!
	next, _ = m.Update(keyMsg("tab"))
	m = next.(Model)
	m.beforeCursor = 0
	bView := m.View()
	if !strings.Contains(bView, "Before (current · 1/3)") || !strings.Contains(bView, "→ 금융/보험/보험보장내역.pdf") {
		t.Fatalf("expected Before scroll counter and destination detail line:\n%s", bView)
	}
}

func TestFolderPickerRecentsAndTabAutocomplete(t *testing.T) {
	base := t.TempDir()
	alphaDir := filepath.Join(base, "AlphaProjects")
	betaDir := filepath.Join(base, "BetaArchive")
	_ = os.MkdirAll(alphaDir, 0o755)
	_ = os.MkdirAll(betaDir, 0o755)

	// Record a history transaction in alphaDir so Folder Picker surfaces it under Recent
	store := history.NewStore(t.TempDir())
	tx := &history.Transaction{
		ID:     "20261230-120000-test",
		Root:   alphaDir,
		Status: history.StatusApplied,
	}
	if err := store.Save(tx); err != nil {
		t.Fatalf("save tx: %v", err)
	}

	m := NewModel(Options{
		StartMode: StartHome,
		Store:     store,
	})
	m.enterFolderPicker()
	foundRecent := false
	for _, it := range m.picker.quickItems {
		if it.isRecent && it.path == alphaDir {
			foundRecent = true
			break
		}
	}
	if !foundRecent {
		t.Fatalf("expected recent folder %s in Folder Picker quickItems: %+v", alphaDir, m.picker.quickItems)
	}
	pickerView := m.viewFolderPicker()
	if !strings.Contains(pickerView, "QUICK ACCESS") || !strings.Contains(pickerView, "RECENT") || !strings.Contains(pickerView, "AlphaProjects") {
		t.Fatalf("expected structured QUICK ACCESS / RECENT sections in Folder Picker:\n%s", pickerView)
	}

	// Test Tab path autocompletion
	comp, matches := completeFolderPath(filepath.Join(base, "Alp"))
	if comp != alphaDir+"/" || len(matches) != 1 {
		t.Fatalf("expected unique Tab completion to %s/, got comp=%q matches=%v", alphaDir, comp, matches)
	}
}

func TestExistingDirsPreflightToggleAndReviewExistingBadge(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "01_WORK"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "02_FINANCE", "Receipts"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "03_PHOTO"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "02_FINANCE", "Receipts", "old_receipt.pdf"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "new_receipt.pdf"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "health_checkup.pdf"), []byte("x"), 0o644)

	prov := &fakeProvider{
		resp: &llm.PlanResponse{
			Options: []llm.PlanOption{
				{
					Title:   "Match Existing",
					Summary: "Reuses existing folders and inherits 01_UPPERCASE naming",
					Operations: []planner.RawOperation{
						{From: "new_receipt.pdf", To: "02_FINANCE/Receipts/new_receipt.pdf", Reason: "existing receipts folder"},
						{From: "health_checkup.pdf", To: "04_HEALTH/health_checkup.pdf", Reason: "new folder matching convention"},
					},
				},
			},
		},
	}

	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      prov,
		EndpointLabel: "openai/gpt-6-luna",
		Store:         history.NewStore(t.TempDir()),
	})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)

	// Preflight should show [e] Existing Dirs ON with detected 04_ convention
	pfView := m.View()
	if !strings.Contains(pfView, "Existing Dirs") || !strings.Contains(pfView, "04_") {
		t.Fatalf("expected Existing Dirs row with detected next prefix 04_ in Preflight:\n%s", pfView)
	}
	// Toggle [e] OFF and back ON
	next, _ = m.Update(keyMsg("e"))
	m = next.(Model)
	if m.reuseExisting {
		t.Fatal("expected 'e' in Preflight to toggle reuseExisting OFF")
	}
	next, _ = m.Update(keyMsg("e"))
	m = next.(Model)
	if !m.reuseExisting {
		t.Fatal("expected second 'e' in Preflight to toggle reuseExisting ON")
	}

	// Proceed to Review -> existing folders must show [existing], new folder 04_HEALTH must NOT
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)
	revView := m.View()
	if !strings.Contains(revView, "02_FINANCE/") || !strings.Contains(revView, "[existing]") {
		t.Fatalf("expected [existing] badge on reused folders in After tree:\n%s", revView)
	}
	if strings.Contains(revView, "04_HEALTH/ (1) [existing]") {
		t.Fatalf("new folder 04_HEALTH/ should NOT have [existing] badge:\n%s", revView)
	}
}

func TestHelpOverlayMouseControlsProgressCardsDupBadgeAndHistorySearch(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "계약서.pdf"), []byte("identical-bytes-0123456789"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "계약서 (1).pdf"), []byte("identical-bytes-0123456789"), 0o644)

	prov := &fakeProvider{
		resp: &llm.PlanResponse{
			Options: []llm.PlanOption{
				{
					Title:   "By Topic",
					Summary: "Topic grouping",
					Operations: []planner.RawOperation{
						{From: "계약서.pdf", To: "문서/계약서.pdf", Reason: "contract"},
						{From: "계약서 (1).pdf", To: "문서/계약서 (1).pdf", Reason: "contract"},
					},
				},
				{
					Title:   "Numbered",
					Summary: "Numbered grouping",
					Operations: []planner.RawOperation{
						{From: "계약서.pdf", To: "01_문서/계약서.pdf", Reason: "contract"},
						{From: "계약서 (1).pdf", To: "01_문서/계약서 (1).pdf", Reason: "contract"},
					},
				},
			},
		},
	}

	store := history.NewStore(t.TempDir())
	_ = store.Save(&history.Transaction{
		ID:     "20261230-100000-aaaa",
		Root:   "/tmp/alpha-folder",
		Status: history.StatusApplied,
		Moves:  []history.RecordedMove{{From: "a.pdf", To: "docs/a.pdf"}},
	})
	_ = store.Save(&history.Transaction{
		ID:     "20261230-110000-bbbb",
		Root:   "/tmp/beta-folder",
		Status: history.StatusReverted,
		Moves:  []history.RecordedMove{{From: "b.pdf", To: "docs/b.pdf"}},
	})

	// 1. Home shows last run summary & undoable count, and History '/' filters live!
	hm := NewModel(Options{
		StartMode:     StartHome,
		Store:         store,
		EndpointLabel: "openai/gpt-6-luna",
	})
	homeView := hm.View()
	if !strings.Contains(homeView, "Last run:") || !strings.Contains(homeView, "1 undoable") {
		t.Fatalf("expected Last run summary and undoable count on Home:\n%s", homeView)
	}
	hm.enterHistoryView()
	next, _ := hm.Update(keyMsg("/"))
	hm = next.(Model)
	hm = typeString(hm, "alpha")
	if len(hm.histView.txs) != 1 || hm.histView.txs[0].Root != "/tmp/alpha-folder" {
		t.Fatalf("expected History '/' filter to match 1 alpha tx, got %+v", hm.histView.txs)
	}

	// 2. Scan -> Planning card -> Review: verify [dup] badge, folder size, slim footer, '?' overlay & mouse wheel!
	m := NewModel(Options{
		TargetPath:    root,
		ScanOpts:      scanner.Options{},
		PlanOpts:      planner.DefaultOptions(),
		Provider:      prov,
		EndpointLabel: "openai/gpt-6-luna",
		Store:         store,
	})
	next, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = next.(Model)
	next, _ = m.Update(m.scanCmd()())
	m = next.(Model)
	next, _ = m.Update(keyMsg("enter"))
	m = next.(Model)
	planView := m.View()
	if !strings.Contains(planView, "Scanned 2 files") || !strings.Contains(planView, "█") {
		t.Fatalf("expected Planning progress card with checklist and progress bar:\n%s", planView)
	}

	next, _ = m.Update(m.planCmd("", false)())
	m = next.(Model)
	revView := m.View()
	if !strings.Contains(revView, "[dup]") || !strings.Contains(revView, "52 B") || !strings.Contains(revView, "[?] keys") {
		t.Fatalf("expected [dup] badge, folder byte size (52 B), and slim '[?] keys' footer:\n%s", revView)
	}

	// Press '?' to open shortcuts overlay, then Esc to close
	next, _ = m.Update(keyMsg("?"))
	m = next.(Model)
	if m.mode != modeHelp || !strings.Contains(m.View(), "Keyboard & Mouse Shortcuts") {
		t.Fatalf("expected '?' to open shortcuts overlay, mode=%v view:\n%s", m.mode, m.View())
	}
	next, _ = m.Update(keyMsg("esc"))
	m = next.(Model)
	if m.mode != modeNormal {
		t.Fatalf("expected Esc to close shortcuts overlay, got mode=%v", m.mode)
	}

	// Mouse wheel down over After moves cursor down
	next, _ = m.Update(tea.MouseMsg{X: 90, Y: 5, Button: tea.MouseButtonWheelDown})
	m = next.(Model)
	if m.afterCursor == 0 {
		t.Fatalf("expected mouse wheel down over After pane to advance afterCursor")
	}
}
