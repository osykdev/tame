package tui

import (
	"fmt"
	"path"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/osykdev/tame/internal/llm"
	"github.com/osykdev/tame/internal/planner"
)

const largePlanAutoCollapseThreshold = 150

func (m Model) handleReviewKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch m.mode {
	case modeEditFile:
		return m.handleEditFileKey(msg)
	case modeEditFolder:
		return m.handleEditFolderKey(msg)
	case modeReplanInput:
		return m.handleReplanInputKey(msg)
	case modeReplanConfirm:
		return m.handleReplanConfirmKey(msg)
	}

	switch msg.String() {
	case "q":
		return m, tea.Quit
	case "esc":
		if m.launchedFromHome {
			m.resetToHome()
			return m, m.startLogoTick()
		}
		return m, tea.Quit

	case "tab":
		if m.focus == paneAfter {
			m.focus = paneBefore
		} else {
			m.focus = paneAfter
		}
		return m, nil

	case "up", "k":
		if m.focus == paneAfter {
			if m.afterCursor > 0 {
				m.afterCursor--
				m.syncBeforeFromAfter()
			}
		} else {
			if m.beforeCursor > 0 {
				m.beforeCursor--
				m.syncAfterFromBefore()
			}
		}
		m.adjustScroll()
		return m, nil

	case "down", "j":
		if m.focus == paneAfter {
			if m.afterCursor < len(m.afterRows)-1 {
				m.afterCursor++
				m.syncBeforeFromAfter()
			}
		} else {
			if m.scan != nil && m.beforeCursor < len(m.scan.Entries)-1 {
				m.beforeCursor++
				m.syncAfterFromBefore()
			}
		}
		m.adjustScroll()
		return m, nil

	case "pgup", "ctrl+u":
		vis := m.paneVisibleLines()
		step := max(1, vis-1)
		if msg.String() == "ctrl+u" {
			step = max(1, vis/2)
		}
		if m.focus == paneAfter {
			m.afterCursor = max(0, m.afterCursor-step)
			m.syncBeforeFromAfter()
		} else {
			m.beforeCursor = max(0, m.beforeCursor-step)
			m.syncAfterFromBefore()
		}
		m.adjustScroll()
		return m, nil

	case "pgdown", "ctrl+d":
		vis := m.paneVisibleLines()
		step := max(1, vis-1)
		if msg.String() == "ctrl+d" {
			step = max(1, vis/2)
		}
		if m.focus == paneAfter {
			if len(m.afterRows) > 0 {
				m.afterCursor = min(len(m.afterRows)-1, m.afterCursor+step)
				m.syncBeforeFromAfter()
			}
		} else if m.scan != nil && len(m.scan.Entries) > 0 {
			m.beforeCursor = min(len(m.scan.Entries)-1, m.beforeCursor+step)
			m.syncAfterFromBefore()
		}
		m.adjustScroll()
		return m, nil

	case "home":
		if m.focus == paneAfter {
			m.afterCursor = 0
			m.syncBeforeFromAfter()
		} else {
			m.beforeCursor = 0
			m.syncAfterFromBefore()
		}
		m.adjustScroll()
		return m, nil

	case "end":
		if m.focus == paneAfter {
			if len(m.afterRows) > 0 {
				m.afterCursor = len(m.afterRows) - 1
				m.syncBeforeFromAfter()
			}
		} else if m.scan != nil && len(m.scan.Entries) > 0 {
			m.beforeCursor = len(m.scan.Entries) - 1
			m.syncAfterFromBefore()
		}
		m.adjustScroll()
		return m, nil

	case "left", "h":
		if len(m.plans) > 1 {
			nextIdx := (m.activePlanIdx - 1 + len(m.plans)) % len(m.plans)
			m.switchPlan(nextIdx)
		}
		return m, nil

	case "right", "l":
		if len(m.plans) > 1 {
			nextIdx := (m.activePlanIdx + 1) % len(m.plans)
			m.switchPlan(nextIdx)
		}
		return m, nil

	case "c":
		if len(m.afterRows) > 0 && m.afterCursor < len(m.afterRows) {
			row := m.afterRows[m.afterCursor]
			dir := row.dir
			if !row.isFolder {
				if op := m.findOp(row.opID); op != nil {
					dir = planner.DestDir(op.To)
				}
			}
			m.collapsed[dir] = !m.collapsed[dir]
			m.rebuildAfterRows()
			if m.collapsed[dir] {
				m.selectFolderRow(dir)
			}
			m.adjustScroll()
		}
		return m, nil

	case " ":
		if m.focus == paneAfter && len(m.afterRows) > 0 {
			row := m.afterRows[m.afterCursor]
			if row.isFolder {
				planner.ToggleFolder(m.plan, m.scan, row.dir, m.opts.PlanOpts)
			} else {
				planner.ToggleOperation(m.plan, m.scan, row.opID, m.opts.PlanOpts)
			}
			m.statusMsg = ""
		} else if m.focus == paneBefore && m.scan != nil && len(m.scan.Entries) > 0 {
			rel := m.scan.Entries[m.beforeCursor].RelPath
			if op := m.findOpByFrom(rel); op != nil {
				planner.ToggleOperation(m.plan, m.scan, op.ID, m.opts.PlanOpts)
				m.statusMsg = ""
			}
		}
		return m, nil

	case "a":
		planner.ToggleAll(m.plan, m.scan, m.opts.PlanOpts)
		m.statusMsg = ""
		return m, nil

	case "e":
		if m.focus == paneBefore && m.scan != nil && len(m.scan.Entries) > 0 {
			rel := m.scan.Entries[m.beforeCursor].RelPath
			if op := m.findOpByFrom(rel); op != nil {
				d := planner.DestDir(op.To)
				if m.collapsed[d] {
					m.collapsed[d] = false
					m.rebuildAfterRows()
				}
				m.selectOpRow(op.ID)
			}
			m.focus = paneAfter
		}
		if len(m.afterRows) == 0 {
			return m, nil
		}
		row := m.afterRows[m.afterCursor]
		if row.isFolder {
			m.mode = modeEditFolder
			m.editOldDir = row.dir
			m.editLiveErr = ""
			m.input.Placeholder = "new folder path (e.g. finance/2026)"
			if row.dir == "." {
				m.input.SetValue("")
			} else {
				m.input.SetValue(displayNFC(row.dir))
			}
			m.input.Focus()
			return m, textinput.Blink
		}
		op := m.findOp(row.opID)
		if op == nil {
			return m, nil
		}
		m.mode = modeEditFile
		m.editOpID = op.ID
		m.editLiveErr = ""
		if m.opts.PlanOpts.AllowRename {
			m.input.Placeholder = "destination relative path (e.g. docs/report.pdf)"
			m.input.SetValue(displayNFC(op.To))
		} else {
			m.input.Placeholder = "destination folder (e.g. finance/2026)"
			d := planner.DestDir(op.To)
			if d == "." {
				m.input.SetValue("")
			} else {
				m.input.SetValue(displayNFC(d))
			}
		}
		m.validateEditLive()
		m.input.Focus()
		return m, textinput.Blink

	case "r":
		m.mode = modeReplanInput
		m.input.Placeholder = "refinement instruction (e.g. merge receipts & invoices into finance/)"
		m.input.SetValue("")
		m.input.Focus()
		return m, textinput.Blink

	case "enter":
		stagedValid, stagedBlocked, _ := m.plan.Stats()
		if stagedBlocked > 0 {
			m.statusMsg = fmt.Sprintf("Cannot apply: %d staged item(s) have conflicts or invalid paths (press e to fix or Space to uncheck).", stagedBlocked)
			m.statusIsErr = true
			return m, nil
		}
		if stagedValid == 0 {
			m.statusMsg = "Nothing staged to apply — press Space to stage files."
			m.statusIsErr = true
			return m, nil
		}
		m.state = StateApplying
		m.planningLabel = fmt.Sprintf("Applying %d move(s)...", stagedValid)
		return m, tea.Batch(m.spinner.Tick, m.applyCmd())
	}

	return m, nil
}

func (m Model) handleEditFileKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeNormal
		m.editLiveErr = ""
		m.input.Blur()
		return m, nil
	case "enter":
		if m.editLiveErr != "" {
			return m, nil
		}
		if err := planner.EditDestination(m.plan, m.scan, m.editOpID, m.input.Value(), m.opts.PlanOpts); err != nil {
			m.editLiveErr = err.Error()
			return m, nil
		}
		m.mode = modeNormal
		m.input.Blur()
		m.rebuildAfterRows()
		m.selectOpRow(m.editOpID)
		m.syncBeforeFromAfter()
		m.adjustScroll()
		m.statusMsg = "Updated destination (locked against re-plan)."
		m.statusIsErr = false
		return m, nil
	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.validateEditLive()
		return m, cmd
	}
}

func (m Model) handleEditFolderKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeNormal
		m.editLiveErr = ""
		m.input.Blur()
		return m, nil
	case "enter":
		if err := planner.RenameFolderGroup(m.plan, m.scan, m.editOldDir, m.input.Value(), m.opts.PlanOpts); err != nil {
			m.editLiveErr = err.Error()
			return m, nil
		}
		newDir := strings.TrimSpace(strings.TrimSuffix(m.input.Value(), "/"))
		if newDir == "" {
			newDir = "."
		}
		m.mode = modeNormal
		m.editLiveErr = ""
		m.input.Blur()
		m.rebuildAfterRows()
		m.selectFolderRow(newDir)
		m.adjustScroll()
		m.statusMsg = fmt.Sprintf("Renamed folder %s/ → %s/ (locked against re-plan).", displayNFC(m.editOldDir), newDir)
		m.statusIsErr = false
		return m, nil
	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.editLiveErr = ""
		return m, cmd
	}
}

func (m Model) handleReplanInputKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeNormal
		m.input.Blur()
		return m, nil
	case "enter":
		instr := strings.TrimSpace(m.input.Value())
		if instr == "" {
			return m, nil
		}
		m.pendingRefineStr = instr
		m.refineEstTokens = m.opts.Provider.EstimateTokens(llm.PlanRequest{
			Scan:        m.scan,
			Prompt:      instr,
			AllowRename: m.opts.PlanOpts.AllowRename,
			CurrentPlan: m.plan,
		})
		m.mode = modeReplanConfirm
		m.input.Blur()
		return m, nil
	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	}
}

func (m Model) handleReplanConfirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "n":
		m.mode = modeNormal
		return m, nil
	case "enter", "y":
		m.mode = modeNormal
		cmd := m.startPlanning(m.pendingRefineStr, true, fmt.Sprintf("Refining plan with %s…", m.opts.EndpointLabel))
		return m, cmd
	}
	return m, nil
}

func (m *Model) validateEditLive() {
	op := m.findOp(m.editOpID)
	if op == nil {
		return
	}
	dest, err := planner.ValidateEditInput(m.scan, *op, m.input.Value(), m.opts.PlanOpts)
	if err != nil {
		m.editLiveErr = err.Error()
		m.editLiveDest = ""
		return
	}
	m.editLiveErr = ""
	m.editLiveDest = dest
}

func (m *Model) rebuildOpIndexes() {
	if m.plan == nil {
		m.opByID = nil
		m.opByFrom = nil
		m.folderCounts = nil
		return
	}
	n := len(m.plan.Operations)
	m.opByID = make(map[string]*planner.Operation, n)
	m.opByFrom = make(map[string]*planner.Operation, n)
	m.folderCounts = make(map[string]int)
	for i := range m.plan.Operations {
		op := &m.plan.Operations[i]
		m.opByID[op.ID] = op
		m.opByFrom[op.From] = op
		m.folderCounts[planner.DestDir(op.To)]++
	}
}

func (m *Model) rebuildAfterRows() {
	m.rebuildOpIndexes()
	groups := planner.GroupByDestDir(m.plan)
	rows := make([]treeRow, 0, len(m.plan.Operations)+len(groups))
	for _, g := range groups {
		rows = append(rows, treeRow{isFolder: true, dir: g.Dir})
		if !m.collapsed[g.Dir] {
			for _, op := range g.Operations {
				rows = append(rows, treeRow{isFolder: false, dir: g.Dir, opID: op.ID})
			}
		}
	}
	m.afterRows = rows
	if m.afterCursor >= len(m.afterRows) {
		m.afterCursor = max(0, len(m.afterRows)-1)
	}
}

func (m *Model) selectOpRow(opID string) {
	for i, r := range m.afterRows {
		if !r.isFolder && r.opID == opID {
			m.afterCursor = i
			return
		}
	}
}

func (m *Model) selectFolderRow(dir string) {
	for i, r := range m.afterRows {
		if r.isFolder && r.dir == dir {
			m.afterCursor = i
			return
		}
	}
}

func (m *Model) syncBeforeFromAfter() {
	if m.scan == nil || len(m.afterRows) == 0 || m.afterCursor >= len(m.afterRows) {
		return
	}
	row := m.afterRows[m.afterCursor]
	if row.isFolder {
		return
	}
	op := m.findOp(row.opID)
	if op == nil {
		return
	}
	for i, e := range m.scan.Entries {
		if e.RelPath == op.From {
			m.beforeCursor = i
			return
		}
	}
}

func (m *Model) syncAfterFromBefore() {
	if m.scan == nil || len(m.scan.Entries) == 0 || m.beforeCursor >= len(m.scan.Entries) {
		return
	}
	rel := m.scan.Entries[m.beforeCursor].RelPath
	op := m.findOpByFrom(rel)
	if op == nil {
		return
	}
	d := planner.DestDir(op.To)
	if m.collapsed[d] {
		// Keep collapsed folders closed so large plans stay scannable; highlight the folder row.
		m.selectFolderRow(d)
		return
	}
	m.selectOpRow(op.ID)
}

func (m *Model) switchPlan(idx int) {
	if idx < 0 || idx >= len(m.plans) {
		return
	}
	m.activePlanIdx = idx
	m.plan = m.plans[idx]
	if m.collapsedByPlan == nil {
		m.collapsedByPlan = make(map[int]map[string]bool)
	}
	if m.collapsedByPlan[idx] == nil {
		m.collapsedByPlan[idx] = make(map[string]bool)
	}
	m.collapsed = m.collapsedByPlan[idx]
	m.statusMsg = ""
	m.statusIsErr = false
	m.afterOffset = 0
	m.rebuildAfterRows()
	if m.focus == paneBefore {
		m.syncAfterFromBefore()
	} else {
		m.afterCursor = 0
		m.syncBeforeFromAfter()
	}
	m.adjustScroll()
}

func (m *Model) paneVisibleLines() int {
	// Reserve lines for header, borders, strategy/reason/status/input bar, and help bar.
	reserved := 11
	if m.mode != modeNormal {
		reserved += 3
	}
	v := m.height - reserved
	if v < 6 {
		return 6
	}
	return v
}

func (m *Model) adjustScroll() {
	vis := m.paneVisibleLines()
	if m.afterCursor < m.afterOffset {
		m.afterOffset = m.afterCursor
	} else if m.afterCursor >= m.afterOffset+vis {
		m.afterOffset = m.afterCursor - vis + 1
	}
	if m.beforeCursor < m.beforeOffset {
		m.beforeOffset = m.beforeCursor
	} else if m.beforeCursor >= m.beforeOffset+vis {
		m.beforeOffset = m.beforeCursor - vis + 1
	}
}

func (m Model) findOp(id string) *planner.Operation {
	if m.plan == nil {
		return nil
	}
	if m.opByID != nil {
		return m.opByID[id]
	}
	for i := range m.plan.Operations {
		if m.plan.Operations[i].ID == id {
			return &m.plan.Operations[i]
		}
	}
	return nil
}

func (m Model) findOpByFrom(rel string) *planner.Operation {
	if m.plan == nil {
		return nil
	}
	if m.opByFrom != nil {
		return m.opByFrom[rel]
	}
	for i := range m.plan.Operations {
		if m.plan.Operations[i].From == rel {
			return &m.plan.Operations[i]
		}
	}
	return nil
}

func (m Model) viewReview() string {
	var b strings.Builder
	stagedValid, stagedBlocked, totalActionable := m.plan.Stats()

	header := fmt.Sprintf("  %s %s  ·  %d files  ·  %s  ·  %d/%d staged",
		m.theme.title.Render("tame"),
		m.theme.meta.Render(displayNFC(m.scan.Root)),
		len(m.scan.Entries),
		m.theme.meta.Render(m.opts.EndpointLabel),
		stagedValid,
		totalActionable,
	)
	if stagedBlocked > 0 {
		header += "  ·  " + m.theme.conflictBadge.Render(fmt.Sprintf("%d conflict(s)", stagedBlocked))
	}
	b.WriteString(header + "\n")

	isWide := m.width >= 100
	vis := m.paneVisibleLines()

	if isWide {
		// MarginLeft(2) + leftBox(leftW+2 borders) + gap(1) + rightBox(rightW+2 borders) == leftW + rightW + 7
		avail := max(86, m.width-7)
		leftW := avail * 44 / 100
		rightW := avail - leftW

		// Padding(0, 1) consumes 2 columns inside Width(w).
		leftContent := m.renderBeforePane(leftW-2, vis)
		rightContent := m.renderAfterPane(rightW-2, vis)

		leftStyle, rightStyle := m.theme.dimBorder, m.theme.activeBorder
		if m.focus == paneBefore {
			leftStyle, rightStyle = m.theme.activeBorder, m.theme.dimBorder
		}

		// Force identical inner height (1 title row + vis content rows) on both panes.
		paneH := vis + 1
		leftBox := leftStyle.Width(leftW).Height(paneH).Render(leftContent)
		rightBox := rightStyle.Width(rightW).Height(paneH).Render(rightContent)
		joined := lipgloss.JoinHorizontal(lipgloss.Top, leftBox, " ", rightBox)
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(joined) + "\n")
	} else {
		tabBefore := m.theme.tabInactive.Render("Before")
		tabAfter := m.theme.tabInactive.Render("After")
		if m.focus == paneBefore {
			tabBefore = m.theme.tabActive.Render("Before")
		} else {
			tabAfter = m.theme.tabActive.Render("After")
		}
		b.WriteString("  " + tabBefore + "  " + m.theme.dimText.Render("|") + "  " + tabAfter + "  " + m.theme.dimText.Render("(tab to switch)") + "\n")

		paneW := max(44, m.width-6)
		var content string
		if m.focus == paneBefore {
			content = m.renderBeforePane(paneW-2, vis)
		} else {
			content = m.renderAfterPane(paneW-2, vis)
		}
		box := m.theme.activeBorder.Width(paneW).Height(vis + 1).Render(content)
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n")
	}

	// Strategy & reason lines for currently active option and focused item.
	if m.plan.Summary != "" {
		stratLabel := m.plan.Title
		if len(m.plans) > 1 {
			stratLabel = fmt.Sprintf("%d/%d %s", m.activePlanIdx+1, len(m.plans), m.plan.Title)
		}
		b.WriteString("  " + m.theme.meta.Render(truncateStr(fmt.Sprintf("strategy [%s]: %s", stratLabel, m.plan.Summary), max(30, m.width-4))) + "\n")
	}
	if reason := m.currentReasonLine(); reason != "" && reason != m.plan.Summary {
		b.WriteString("  " + m.theme.meta.Render("reason: "+truncateStr(reason, max(30, m.width-12))) + "\n")
	}

	// Inline editor / refinement confirmation box.
	switch m.mode {
	case modeEditFile:
		label := "Edit destination folder"
		if m.opts.PlanOpts.AllowRename {
			label = "Edit destination path"
		}
		var eb strings.Builder
		eb.WriteString(m.theme.paneTitle.Render(label) + ": " + m.input.View())
		if m.editLiveErr != "" {
			eb.WriteString("\n" + m.theme.statusErr.Render("error: "+m.editLiveErr))
		} else if m.editLiveDest != "" {
			eb.WriteString("\n" + m.theme.dimText.Render("→ "+displayNFC(m.editLiveDest)))
		}
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(m.theme.inputBox.Width(max(44, m.width-6)).Render(eb.String())) + "\n")

	case modeEditFolder:
		var eb strings.Builder
		eb.WriteString(m.theme.paneTitle.Render(fmt.Sprintf("Rename folder %s/ →", displayNFC(m.editOldDir))) + " " + m.input.View())
		if m.editLiveErr != "" {
			eb.WriteString("\n" + m.theme.statusErr.Render("error: "+m.editLiveErr))
		}
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(m.theme.inputBox.Width(max(44, m.width-6)).Render(eb.String())) + "\n")

	case modeReplanInput:
		eb := m.theme.paneTitle.Render("Re-plan instruction") + ": " + m.input.View()
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(m.theme.inputBox.Width(max(44, m.width-6)).Render(eb)) + "\n")

	case modeReplanConfirm:
		msg := fmt.Sprintf("Send refinement %q (~%d tokens; manual edits preserved)?  [enter] send   [esc] cancel", m.pendingRefineStr, m.refineEstTokens)
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(m.theme.inputBox.Width(max(44, m.width-6)).Render(m.theme.statusWarn.Render(msg))) + "\n")
	}

	if m.statusMsg != "" {
		st := m.theme.statusOK
		if m.statusIsErr {
			st = m.theme.statusErr
		}
		b.WriteString("  " + st.Render(truncateStr(m.statusMsg, max(30, m.width-4))) + "\n")
	} else if len(m.plan.Warnings) > 0 {
		b.WriteString("  " + m.theme.statusWarn.Render("⚠ "+truncateStr(m.plan.Warnings[0], max(30, m.width-6))) + "\n")
	}

	exitHint := "[q] quit"
	if m.launchedFromHome {
		exitHint = "[esc] menu  [q] quit"
	}
	help := "[↑/↓] move  [space] toggle  [e] edit  [r] re-plan  [c] fold  [a] all  [tab] pane  [enter] apply  " + exitHint
	if len(m.plans) > 1 {
		help = fmt.Sprintf("[←/→] plan (%d/%d)  [↑/↓] move  [space] toggle  [e] edit  [r] re-plan  [c] fold  [tab] pane  [enter] apply  %s", m.activePlanIdx+1, len(m.plans), exitHint)
	}
	if m.mode == modeEditFile || m.mode == modeEditFolder || m.mode == modeReplanInput {
		help = "[enter] confirm  [esc] cancel"
	}
	b.WriteString("  " + m.theme.helpBar.Render(truncateStr(help, max(30, m.width-4))) + "\n")
	return b.String()
}

func (m Model) renderBeforePane(innerW int, vis int) string {
	lines := make([]string, 0, vis+1)
	titleStyle := m.theme.paneTitleDim
	if m.focus == paneBefore {
		titleStyle = m.theme.paneTitle
	}
	lines = append(lines, titleStyle.Render(truncateStr(fmt.Sprintf("Before (current · %d)", len(m.scan.Entries)), innerW)))

	start := m.beforeOffset
	end := min(len(m.scan.Entries), start+vis)
	for i := start; i < end; i++ {
		e := m.scan.Entries[i]
		sizeStr := formatBytes(e.SizeBytes)
		prefix := "  "
		if i == m.beforeCursor {
			prefix = "▸ "
		}

		op := m.findOpByFrom(e.RelPath)
		marker := " "
		if op != nil && op.Selected && op.Status == planner.StatusValid {
			marker = "→"
		} else if op != nil && (op.Status == planner.StatusConflict || op.Status == planner.StatusInvalid) {
			marker = "!"
		}

		nameMax := max(8, innerW-lipgloss.Width(prefix)-lipgloss.Width(marker)-1-lipgloss.Width(sizeStr)-2)
		name := truncateStr(e.RelPath, nameMax)
		leftPart := fmt.Sprintf("%s%s %s", prefix, marker, name)
		pad := max(1, innerW-lipgloss.Width(leftPart)-lipgloss.Width(sizeStr))
		line := leftPart + strings.Repeat(" ", pad) + m.theme.dimText.Render(sizeStr)
		if lipgloss.Width(line) > innerW {
			line = truncateStr(leftPart, max(4, innerW-lipgloss.Width(sizeStr)-1)) + " " + m.theme.dimText.Render(sizeStr)
		}
		if i == m.beforeCursor {
			line = m.theme.cursorRow.Width(innerW).MaxWidth(innerW).Render(line)
		}
		lines = append(lines, line)
	}
	for len(lines) < vis+1 {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderAfterHeader(innerW int) string {
	titleStyle := m.theme.paneTitleDim
	if m.focus == paneAfter {
		titleStyle = m.theme.paneTitle
	}
	if len(m.plans) <= 1 {
		label := "After (proposed)"
		if m.plan != nil && m.plan.Title != "" {
			label = fmt.Sprintf("After · %s", m.plan.Title)
		}
		return titleStyle.Render(truncateStr(label, innerW))
	}

	var parts []string
	var plainParts []string
	for i, p := range m.plans {
		lbl := fmt.Sprintf("%d/%d %s", i+1, len(m.plans), p.Title)
		if i == m.activePlanIdx {
			br := "[" + lbl + "]"
			plainParts = append(plainParts, br)
			parts = append(parts, m.theme.tabActive.Render(br))
		} else {
			plainParts = append(plainParts, lbl)
			parts = append(parts, m.theme.tabInactive.Render(lbl))
		}
	}

	prefixPlain := "After · "
	fullPlain := prefixPlain + strings.Join(plainParts, "  ")
	if lipgloss.Width(fullPlain) <= innerW {
		return titleStyle.Render(prefixPlain) + strings.Join(parts, "  ")
	}

	// Compact fallback when terminal width is tight: ◀ [1/3 By Topic] ▶
	compact := fmt.Sprintf("After · ◀ [%d/%d %s] ▶", m.activePlanIdx+1, len(m.plans), m.plan.Title)
	return titleStyle.Render(truncateStr(compact, innerW))
}

func (m Model) renderAfterPane(innerW int, vis int) string {
	lines := make([]string, 0, vis+1)
	lines = append(lines, m.renderAfterHeader(innerW))

	if len(m.afterRows) == 0 {
		lines = append(lines, m.theme.dimText.Render("  (no proposed changes)"))
		for len(lines) < vis+1 {
			lines = append(lines, "")
		}
		return strings.Join(lines, "\n")
	}

	start := m.afterOffset
	end := min(len(m.afterRows), start+vis)
	for i := start; i < end; i++ {
		row := m.afterRows[i]
		isCur := i == m.afterCursor
		prefix := "  "
		if isCur {
			prefix = "▸ "
		}

		var line string
		if row.isFolder {
			caret := "▾"
			if m.collapsed[row.dir] {
				caret = "▸"
			}
			label := displayNFC(row.dir) + "/"
			if row.dir == "." {
				label = "./ (root)"
			}
			count := m.countFolderOps(row.dir)
			raw := fmt.Sprintf("%s%s %s (%d)", prefix, caret, label, count)
			line = m.theme.folderRow.Render(truncateStr(raw, innerW))
		} else {
			op := m.findOp(row.opID)
			if op == nil {
				continue
			}
			check := m.theme.unstagedCheck.Render("[ ]")
			if op.Status == planner.StatusConflict || op.Status == planner.StatusInvalid {
				check = m.theme.conflictBadge.Render("[!]")
			} else if op.Status == planner.StatusNoOp {
				check = m.theme.noopText.Render("[·]")
			} else if op.Selected {
				check = m.theme.stagedCheck.Render("[x]")
			}

			displayName := displayNFC(path.Base(op.To))
			if m.opts.PlanOpts.AllowRename && displayNFC(path.Base(op.From)) != displayName {
				displayName = fmt.Sprintf("%s → %s", displayNFC(path.Base(op.From)), displayName)
			}

			var badgeRaw string
			var badgeStyled string
			switch {
			case op.Status == planner.StatusConflict || op.Status == planner.StatusInvalid:
				badgeRaw = " (" + displayNFC(op.Warning) + ")"
				badgeStyled = " " + m.theme.conflictBadge.Render("("+displayNFC(op.Warning)+")")
			case op.Status == planner.StatusNoOp:
				badgeRaw = " (unchanged)"
				badgeStyled = " " + m.theme.noopText.Render("(unchanged)")
			case !op.Selected:
				badgeRaw = " (skipped)"
				badgeStyled = " " + m.theme.dimText.Render("(skipped)")
			case op.UserEdited:
				badgeRaw = " [edited]"
				badgeStyled = " " + m.theme.editedBadge.Render("[edited]")
			}

			fixedW := lipgloss.Width(prefix) + 6 + lipgloss.Width(badgeRaw)
			if fixedW >= innerW-4 {
				badgeStyled = ""
				fixedW = lipgloss.Width(prefix) + 6
			}
			nameBudget := max(4, innerW-fixedW)
			line = fmt.Sprintf("%s  %s %s%s", prefix, check, truncateStr(displayName, nameBudget), badgeStyled)
		}

		if isCur {
			line = m.theme.cursorRow.Width(innerW).MaxWidth(innerW).Render(line)
		}
		lines = append(lines, line)
	}
	for len(lines) < vis+1 {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (m Model) countFolderOps(dir string) int {
	if m.folderCounts != nil {
		return m.folderCounts[dir]
	}
	n := 0
	for _, op := range m.plan.Operations {
		if planner.DestDir(op.To) == dir {
			n++
		}
	}
	return n
}

func (m Model) currentReasonLine() string {
	if len(m.afterRows) == 0 || m.afterCursor >= len(m.afterRows) {
		return m.plan.Summary
	}
	row := m.afterRows[m.afterCursor]
	if row.isFolder {
		return m.plan.Summary
	}
	if op := m.findOp(row.opID); op != nil {
		if op.Warning != "" {
			return fmt.Sprintf("%s (%s)", op.Reason, op.Warning)
		}
		return op.Reason
	}
	return m.plan.Summary
}
