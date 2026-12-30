package tui

import (
	"fmt"
	"path"
	"sort"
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
	case modeSearch:
		return m.handleSearchKey(msg)
	case modeApplyConfirm:
		return m.handleApplyConfirmKey(msg)
	case modeHelp:
		switch msg.String() {
		case "?", "esc", "enter", "q":
			m.mode = modeNormal
		}
		return m, nil
	}

	switch msg.String() {
	case "?":
		m.mode = modeHelp
		return m, nil
	case "q":
		return m, tea.Quit
	case "esc":
		if m.searchQuery != "" || m.renamedOnly {
			m.searchQuery = ""
			m.renamedOnly = false
			m.statusMsg = ""
			m.rebuildAfterRows()
			m.adjustScroll()
			return m, nil
		}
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

	case "1", "2", "3":
		idx := int(msg.String()[0] - '1')
		if idx >= 0 && idx < len(m.plans) && idx != m.activePlanIdx {
			m.switchPlan(idx)
		}
		return m, nil

	case "/":
		m.mode = modeSearch
		m.focus = paneAfter
		m.input.EchoMode = textinput.EchoNormal
		m.input.Placeholder = "filter by filename or folder (esc to clear)"
		m.input.SetValue(m.searchQuery)
		m.input.Focus()
		return m, textinput.Blink

	case "f":
		if !m.renamedOnly && m.plan.RenamedCount() == 0 {
			// Check if any renamed op exists (even unselected)
			anyRen := false
			for _, op := range m.plan.Operations {
				if planner.IsRenamed(op) {
					anyRen = true
					break
				}
			}
			if !anyRen {
				m.statusMsg = "No renamed files in this strategy."
				m.statusIsErr = false
				return m, nil
			}
		}
		m.renamedOnly = !m.renamedOnly
		m.focus = paneAfter
		m.afterCursor = 0
		m.afterOffset = 0
		m.statusMsg = ""
		m.rebuildAfterRows()
		m.syncBeforeFromAfter()
		m.adjustScroll()
		return m, nil

	case "x":
		var op *planner.Operation
		if m.focus == paneBefore && m.scan != nil && m.beforeCursor < len(m.scan.Entries) {
			op = m.findOpByFrom(m.scan.Entries[m.beforeCursor].RelPath)
		} else if len(m.afterRows) > 0 && m.afterCursor < len(m.afterRows) {
			row := m.afterRows[m.afterCursor]
			if !row.isFolder {
				op = m.findOp(row.opID)
			}
		}
		if op == nil || !planner.AllowFileRename(op.From, m.opts.PlanOpts) {
			return m, nil
		}
		if m.savedRenameBase == nil {
			m.savedRenameBase = make(map[string]string)
		}
		dir := planner.DestDir(op.To)
		origBase := path.Base(op.From)
		if planner.IsRenamed(*op) {
			m.savedRenameBase[op.ID] = path.Base(op.To)
			newDest := origBase
			if dir != "." {
				newDest = path.Join(dir, origBase)
			}
			if err := planner.EditDestination(m.plan, m.scan, op.ID, newDest, m.opts.PlanOpts); err == nil {
				m.rebuildAfterRows()
				m.selectOpRow(op.ID)
				m.adjustScroll()
				m.statusMsg = fmt.Sprintf("Kept original filename %s (press x again to restore rename).", displayNFC(origBase))
				m.statusIsErr = false
			}
		} else if prevBase, ok := m.savedRenameBase[op.ID]; ok && prevBase != "" {
			newDest := prevBase
			if dir != "." {
				newDest = path.Join(dir, prevBase)
			}
			if err := planner.EditDestination(m.plan, m.scan, op.ID, newDest, m.opts.PlanOpts); err == nil {
				delete(m.savedRenameBase, op.ID)
				m.rebuildAfterRows()
				m.selectOpRow(op.ID)
				m.adjustScroll()
				m.statusMsg = fmt.Sprintf("Restored renamed filename %s.", displayNFC(prevBase))
				m.statusIsErr = false
			}
		}
		return m, nil

	case " ", "c":
		if m.focus == paneAfter && len(m.afterRows) > 0 && m.afterCursor < len(m.afterRows) {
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
		} else if m.focus == paneBefore && m.scan != nil && len(m.scan.Entries) > 0 {
			rel := m.scan.Entries[m.beforeCursor].RelPath
			if op := m.findOpByFrom(rel); op != nil {
				dir := planner.DestDir(op.To)
				m.collapsed[dir] = !m.collapsed[dir]
				m.rebuildAfterRows()
				m.syncAfterFromBefore()
				m.adjustScroll()
			}
		}
		return m, nil

	case "C":
		if m.plan != nil && len(m.plan.Operations) > 0 {
			dirs := allTreeDirs(m.plan)
			anyCollapsed := false
			for _, d := range dirs {
				if m.collapsed[d] {
					anyCollapsed = true
					break
				}
			}
			curDir := ""
			if len(m.afterRows) > 0 && m.afterCursor < len(m.afterRows) {
				row := m.afterRows[m.afterCursor]
				curDir = row.dir
				if !row.isFolder {
					if op := m.findOp(row.opID); op != nil {
						curDir = planner.DestDir(op.To)
					}
				}
			}
			for _, d := range dirs {
				m.collapsed[d] = !anyCollapsed
			}
			m.rebuildAfterRows()
			if curDir != "" {
				if !anyCollapsed {
					// When collapsing all, select the shallowest ancestor (top-level folder) so cursor lands cleanly.
					ancs := dirAncestors(curDir)
					m.selectFolderRow(ancs[0])
				} else {
					m.selectFolderRow(curDir)
				}
			}
			m.adjustScroll()
		}
		return m, nil

	case "t":
		if m.focus == paneAfter && len(m.afterRows) > 0 {
			row := m.afterRows[m.afterCursor]
			if row.isFolder {
				planner.ToggleFolder(m.plan, m.scan, row.dir, m.opts.PlanOpts)
			} else {
				planner.ToggleOperation(m.plan, m.scan, row.opID, m.opts.PlanOpts)
			}
			m.rebuildOpIndexes()
			m.statusMsg = ""
		} else if m.focus == paneBefore && m.scan != nil && len(m.scan.Entries) > 0 {
			rel := m.scan.Entries[m.beforeCursor].RelPath
			if op := m.findOpByFrom(rel); op != nil {
				planner.ToggleOperation(m.plan, m.scan, op.ID, m.opts.PlanOpts)
				m.rebuildOpIndexes()
				m.statusMsg = ""
			}
		}
		return m, nil

	case "a":
		planner.ToggleAll(m.plan, m.scan, m.opts.PlanOpts)
		m.rebuildOpIndexes()
		m.statusMsg = ""
		return m, nil

	case "e":
		if m.focus == paneBefore && m.scan != nil && len(m.scan.Entries) > 0 {
			rel := m.scan.Entries[m.beforeCursor].RelPath
			if op := m.findOpByFrom(rel); op != nil {
				expandedAny := false
				for _, anc := range dirAncestors(planner.DestDir(op.To)) {
					if m.collapsed[anc] {
						m.collapsed[anc] = false
						expandedAny = true
					}
				}
				if expandedAny {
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
		if planner.AllowFileRename(op.From, m.opts.PlanOpts) {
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
			m.statusMsg = fmt.Sprintf("Cannot apply: %d staged item(s) have conflicts or invalid paths (press e to fix or t to uncheck).", stagedBlocked)
			m.statusIsErr = true
			return m, nil
		}
		if stagedValid == 0 {
			m.statusMsg = "Nothing staged to apply — press t to stage files."
			m.statusIsErr = true
			return m, nil
		}
		m.applyConfirmCnt = stagedValid
		m.applyConfirmRen = m.plan.RenamedCount()
		m.mode = modeApplyConfirm
		m.statusMsg = ""
		m.statusIsErr = false
		return m, nil
	}

	return m, nil
}

func (m Model) handleSearchKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeNormal
		m.searchQuery = ""
		m.input.Blur()
		m.rebuildAfterRows()
		m.adjustScroll()
		return m, nil
	case "enter":
		m.mode = modeNormal
		m.input.Blur()
		return m, nil
	case "up":
		if m.afterCursor > 0 {
			m.afterCursor--
			m.syncBeforeFromAfter()
			m.adjustScroll()
		}
		return m, nil
	case "down":
		if m.afterCursor < len(m.afterRows)-1 {
			m.afterCursor++
			m.syncBeforeFromAfter()
			m.adjustScroll()
		}
		return m, nil
	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.searchQuery = m.input.Value()
		m.afterCursor = 0
		m.afterOffset = 0
		m.rebuildAfterRows()
		m.syncBeforeFromAfter()
		m.adjustScroll()
		return m, cmd
	}
}

func (m Model) handleApplyConfirmKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "n":
		m.mode = modeNormal
		return m, nil
	case "enter", "y":
		m.mode = modeNormal
		return m, m.startApplying(m.applyConfirmCnt)
	}
	return m, nil
}

func (m Model) handleReviewMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.mode == modeHelp {
		if msg.Action == tea.MouseActionPress && msg.Button == tea.MouseButtonLeft {
			m.mode = modeNormal
		}
		return m, nil
	}
	if m.mode != modeNormal || m.scan == nil {
		return m, nil
	}

	isWide := m.width >= 100
	vis := m.paneVisibleLines()

	// Wide layout geometry:
	// y=0: header, y=1: top border, y=2: pane title/tabs row, y=3..3+vis-1: list rows.
	// x: MarginLeft(2) + leftBox(leftW+2) + gap(1) + rightBox(rightW+2).
	avail := max(86, m.width-7)
	leftW := avail * 44 / 100
	leftBoxEndX := 2 + leftW + 2 // exclusive x end of left box
	rightBoxStartX := leftBoxEndX + 1

	overBefore := isWide && msg.X >= 2 && msg.X < leftBoxEndX
	overAfter := (isWide && msg.X >= rightBoxStartX) || (!isWide && m.focus == paneAfter)
	if !isWide && m.focus == paneBefore {
		overBefore = true
		overAfter = false
	}

	switch msg.Button {
	case tea.MouseButtonWheelUp:
		if overAfter {
			if m.afterCursor > 0 {
				m.afterCursor = max(0, m.afterCursor-3)
				m.syncBeforeFromAfter()
				m.adjustScroll()
			}
		} else if overBefore {
			if m.beforeCursor > 0 {
				m.beforeCursor = max(0, m.beforeCursor-3)
				m.syncAfterFromBefore()
				m.adjustScroll()
			}
		}
		return m, nil

	case tea.MouseButtonWheelDown:
		if overAfter {
			if len(m.afterRows) > 0 {
				m.afterCursor = min(len(m.afterRows)-1, m.afterCursor+3)
				m.syncBeforeFromAfter()
				m.adjustScroll()
			}
		} else if overBefore {
			if len(m.scan.Entries) > 0 {
				m.beforeCursor = min(len(m.scan.Entries)-1, m.beforeCursor+3)
				m.syncAfterFromBefore()
				m.adjustScroll()
			}
		}
		return m, nil

	case tea.MouseButtonLeft:
		if msg.Action != tea.MouseActionPress {
			return m, nil
		}
		titleRowY := 2
		contentStartY := 3
		if !isWide {
			titleRowY = 3
			contentStartY = 4
		}

		// Clicking strategy tabs in After pane header switches strategy immediately!
		if overAfter && msg.Y == titleRowY && len(m.plans) > 1 {
			relX := msg.X - (rightBoxStartX + 2)
			if !isWide {
				relX = msg.X - 4
			}
			col := lipgloss.Width("After · ")
			for i, p := range m.plans {
				lbl := fmt.Sprintf("%d/%d %s", i+1, len(m.plans), p.Title)
				if i == m.activePlanIdx {
					lbl = "[" + lbl + "]"
				}
				w := lipgloss.Width(lbl)
				if relX >= col && relX < col+w {
					if i != m.activePlanIdx {
						m.switchPlan(i)
					}
					return m, nil
				}
				col += w + 2
			}
			return m, nil
		}

		// Clicking content rows selects item (and toggles fold on folder rows in After).
		rowOff := msg.Y - contentStartY
		if rowOff < 0 || rowOff >= vis {
			return m, nil
		}
		if overAfter {
			idx := m.afterOffset + rowOff
			if idx >= 0 && idx < len(m.afterRows) {
				m.focus = paneAfter
				m.afterCursor = idx
				row := m.afterRows[idx]
				if row.isFolder {
					m.collapsed[row.dir] = !m.collapsed[row.dir]
					m.rebuildAfterRows()
					if m.collapsed[row.dir] {
						m.selectFolderRow(row.dir)
					}
				} else {
					m.syncBeforeFromAfter()
				}
				m.adjustScroll()
			}
		} else if overBefore {
			idx := m.beforeOffset + rowOff
			if idx >= 0 && idx < len(m.scan.Entries) {
				m.focus = paneBefore
				m.beforeCursor = idx
				m.syncAfterFromBefore()
				m.adjustScroll()
			}
		}
		return m, nil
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
		// Migrate collapsed state from oldDir (and its subtree) to newDir cleanly.
		if m.editOldDir != "." && m.editOldDir != newDir {
			prefix := m.editOldDir + "/"
			updated := make(map[string]bool, len(m.collapsed))
			for k, v := range m.collapsed {
				if !v {
					continue
				}
				if k == m.editOldDir {
					if newDir != "." {
						updated[newDir] = true
					}
				} else if strings.HasPrefix(k, prefix) {
					sub := strings.TrimPrefix(k, prefix)
					if newDir == "." {
						updated[sub] = true
					} else {
						updated[path.Join(newDir, sub)] = true
					}
				} else {
					updated[k] = true
				}
			}
			m.collapsed = updated
			if m.collapsedByPlan != nil {
				m.collapsedByPlan[m.activePlanIdx] = updated
			}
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
			Scan:               m.scan,
			Prompt:             instr,
			AllowRename:        m.opts.PlanOpts.AllowRename,
			SmartRename:        m.opts.PlanOpts.SmartRename,
			IgnoreExistingDirs: !m.reuseExisting,
			DeepHints:          m.activeDeepHints(),
			CurrentPlan:        m.plan,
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

// dirAncestors returns the ordered chain of directory paths from shallowest to deepest.
// For "Finance/Statements", returns ["Finance", "Finance/Statements"]. For ".", returns ["."].
func dirAncestors(dir string) []string {
	if dir == "" || dir == "." {
		return []string{"."}
	}
	parts := strings.Split(dir, "/")
	out := make([]string, 0, len(parts))
	cur := ""
	for _, p := range parts {
		if p == "" || p == "." {
			continue
		}
		if cur == "" {
			cur = p
		} else {
			cur = cur + "/" + p
		}
		out = append(out, cur)
	}
	if len(out) == 0 {
		return []string{"."}
	}
	return out
}

// allTreeDirs returns every folder path (including intermediate parent folders) present in plan.
func allTreeDirs(plan *planner.Plan) []string {
	if plan == nil {
		return nil
	}
	seen := make(map[string]bool)
	for _, op := range plan.Operations {
		for _, anc := range dirAncestors(planner.DestDir(op.To)) {
			seen[anc] = true
		}
	}
	dirs := make([]string, 0, len(seen))
	for d := range seen {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return dirs
}

// leafTreeDirs returns folders that do NOT contain child subdirectories (i.e. leaf folders
// directly holding files). Collapsing only leaf folders keeps depth-1 parent trunks expanded
// so 2-depth trees immediately reveal their full folder hierarchy on load.
func leafTreeDirs(plan *planner.Plan) []string {
	all := allTreeDirs(plan)
	if len(all) == 0 {
		return nil
	}
	hasChild := make(map[string]bool, len(all))
	for _, d := range all {
		if d == "." || !strings.Contains(d, "/") {
			continue
		}
		ancs := dirAncestors(d)
		for _, anc := range ancs[:len(ancs)-1] {
			hasChild[anc] = true
		}
	}
	var leaves []string
	for _, d := range all {
		if !hasChild[d] {
			leaves = append(leaves, d)
		}
	}
	return leaves
}

func (m *Model) rebuildOpIndexes() {
	if m.plan == nil {
		m.opByID = nil
		m.opByFrom = nil
		m.sizeByRel = nil
		m.folderCounts = nil
		m.folderStaged = nil
		m.folderRenamed = nil
		m.folderBytes = nil
		return
	}
	n := len(m.plan.Operations)
	m.opByID = make(map[string]*planner.Operation, n)
	m.opByFrom = make(map[string]*planner.Operation, n)
	m.sizeByRel = make(map[string]int64, n)
	if m.scan != nil {
		for _, e := range m.scan.Entries {
			m.sizeByRel[e.RelPath] = e.SizeBytes
		}
	}
	m.folderCounts = make(map[string]int)
	m.folderStaged = make(map[string]int)
	m.folderRenamed = make(map[string]int)
	m.folderBytes = make(map[string]int64)
	for i := range m.plan.Operations {
		op := &m.plan.Operations[i]
		m.opByID[op.ID] = op
		m.opByFrom[op.From] = op
		sz := m.sizeByRel[op.From]
		isStaged := op.Selected && op.Status == planner.StatusValid
		isRenamed := isStaged && planner.IsRenamed(*op)
		for _, anc := range dirAncestors(planner.DestDir(op.To)) {
			m.folderCounts[anc]++
			m.folderBytes[anc] += sz
			if isStaged {
				m.folderStaged[anc]++
			}
			if isRenamed {
				m.folderRenamed[anc]++
			}
		}
	}
}

type afterTreeNode struct {
	dir      string
	name     string
	children map[string]*afterTreeNode
	ops      []*planner.Operation
}

func (m Model) isFilterActive() bool {
	return m.renamedOnly || strings.TrimSpace(m.searchQuery) != ""
}

func (m Model) matchesFilter(op *planner.Operation) bool {
	if op == nil {
		return false
	}
	if m.renamedOnly && !planner.IsRenamed(*op) {
		return false
	}
	q := strings.ToLower(strings.TrimSpace(m.searchQuery))
	if q != "" {
		fromLow := strings.ToLower(displayNFC(op.From))
		toLow := strings.ToLower(displayNFC(op.To))
		if !strings.Contains(fromLow, q) && !strings.Contains(toLow, q) {
			return false
		}
	}
	return true
}

func (m *Model) rebuildAfterRows() {
	m.rebuildOpIndexes()
	groups := planner.GroupByDestDir(m.plan)
	filtering := m.isFilterActive()
	m.filteredMatches = 0

	rootChildren := make(map[string]*afterTreeNode)
	var dotOps []*planner.Operation

	for _, g := range groups {
		var ops []*planner.Operation
		if filtering {
			for _, op := range g.Operations {
				if m.matchesFilter(op) {
					ops = append(ops, op)
					m.filteredMatches++
				}
			}
			if len(ops) == 0 {
				continue
			}
		} else {
			ops = g.Operations
		}

		if g.Dir == "." {
			dotOps = append(dotOps, ops...)
			continue
		}
		parts := strings.Split(g.Dir, "/")
		currMap := rootChildren
		curPath := ""
		var leaf *afterTreeNode
		for _, seg := range parts {
			if seg == "" || seg == "." {
				continue
			}
			if curPath == "" {
				curPath = seg
			} else {
				curPath = curPath + "/" + seg
			}
			node, ok := currMap[seg]
			if !ok {
				node = &afterTreeNode{
					dir:      curPath,
					name:     seg,
					children: make(map[string]*afterTreeNode),
				}
				currMap[seg] = node
			}
			leaf = node
			currMap = node.children
		}
		if leaf != nil {
			leaf.ops = append(leaf.ops, ops...)
		}
	}

	rows := make([]treeRow, 0, len(m.plan.Operations)+len(groups)*2)
	if len(dotOps) > 0 {
		rows = append(rows, treeRow{isFolder: true, dir: ".", label: ".", depth: 0})
		if filtering || !m.collapsed["."] {
			for _, op := range dotOps {
				rows = append(rows, treeRow{isFolder: false, dir: ".", depth: 1, opID: op.ID})
			}
		}
	}

	var walk func(children map[string]*afterTreeNode, depth int)
	walk = func(children map[string]*afterTreeNode, depth int) {
		names := make([]string, 0, len(children))
		for name := range children {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			node := children[name]
			rows = append(rows, treeRow{
				isFolder: true,
				dir:      node.dir,
				label:    node.name,
				depth:    depth,
			})
			if filtering || !m.collapsed[node.dir] {
				walk(node.children, depth+1)
				for _, op := range node.ops {
					rows = append(rows, treeRow{
						isFolder: false,
						dir:      node.dir,
						depth:    depth + 1,
						opID:     op.ID,
					})
				}
			}
		}
	}
	walk(rootChildren, 0)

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
	// Keep collapsed ancestor folders closed so large plans stay scannable; highlight shallowest collapsed ancestor.
	for _, anc := range dirAncestors(planner.DestDir(op.To)) {
		if m.collapsed[anc] {
			m.selectFolderRow(anc)
			return
		}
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
	m.savedRenameBase = make(map[string]string)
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
	if m.mode == modeHelp {
		return m.viewReviewHelpOverlay()
	}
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
	if renamed := m.plan.RenamedCount(); renamed > 0 {
		header += "  ·  " + m.theme.renameBadge.Render(fmt.Sprintf("%d renamed", renamed))
	}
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

	// Strategy & fixed 1-line context detail (prevents vertical jitter between folder & file rows).
	if m.plan.Summary != "" {
		stratLabel := m.plan.Title
		if len(m.plans) > 1 {
			stratLabel = fmt.Sprintf("%d/%d %s", m.activePlanIdx+1, len(m.plans), m.plan.Title)
		}
		b.WriteString("  " + m.theme.meta.Render(truncateStr(fmt.Sprintf("strategy [%s]: %s", stratLabel, m.plan.Summary), max(30, m.width-4))) + "\n")
	}
	detailLine := m.currentDetailLine()
	b.WriteString("  " + m.theme.meta.Render(truncateStr(detailLine, max(30, m.width-4))) + "\n")

	// Inline editor / refinement confirmation box.
	switch m.mode {
	case modeEditFile:
		label := "Edit destination folder"
		if op := m.findOp(m.editOpID); op != nil && planner.AllowFileRename(op.From, m.opts.PlanOpts) {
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

	case modeSearch:
		eb := m.theme.paneTitle.Render("Search") + ": " + m.input.View()
		if m.isFilterActive() {
			eb += "  " + m.theme.dimText.Render(fmt.Sprintf("(%d match(es))", m.filteredMatches))
		}
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(m.theme.inputBox.Width(max(44, m.width-6)).Render(eb)) + "\n")

	case modeApplyConfirm:
		renNote := ""
		if m.applyConfirmRen > 0 {
			renNote = fmt.Sprintf(" (%d renamed)", m.applyConfirmRen)
		}
		msg := fmt.Sprintf("Apply %d move(s)%s to disk?  [enter/y] apply   [esc/n] cancel", m.applyConfirmCnt, renNote)
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(m.theme.inputBox.Width(max(44, m.width-6)).Render(m.theme.statusWarn.Render(msg))) + "\n")
	}

	if m.statusMsg != "" {
		st := m.theme.statusOK
		if m.statusIsErr {
			st = m.theme.statusErr
		}
		b.WriteString("  " + st.Render(truncateStr(m.statusMsg, max(30, m.width-4))) + "\n")
	} else if m.isFilterActive() && m.mode == modeNormal {
		var parts []string
		if m.renamedOnly {
			parts = append(parts, "renamed only")
		}
		if q := strings.TrimSpace(m.searchQuery); q != "" {
			parts = append(parts, fmt.Sprintf("%q", q))
		}
		filterNote := fmt.Sprintf("filter [%s]: %d match(es)  —  [/] search  [f] renamed  [esc] clear", strings.Join(parts, " · "), m.filteredMatches)
		b.WriteString("  " + m.theme.renameBadge.Render(truncateStr(filterNote, max(30, m.width-4))) + "\n")
	} else if len(m.plan.Warnings) > 0 {
		b.WriteString("  " + m.theme.statusWarn.Render("⚠ "+truncateStr(m.plan.Warnings[0], max(30, m.width-6))) + "\n")
	}

	help := "[↑/↓] move    [space] fold    [t] toggle    [/] find    [enter] apply    [?] keys"
	if len(m.plans) > 1 {
		help = "[←/→] plan    [space] fold    [t] toggle    [/] find    [enter] apply    [?] keys"
	}
	switch m.mode {
	case modeEditFile, modeEditFolder, modeReplanInput:
		help = "[enter] confirm    [esc] cancel"
	case modeSearch:
		help = "[type] filter live    [↑/↓] move    [enter] keep filter    [esc] clear"
	case modeApplyConfirm:
		help = "[enter/y] apply staged moves    [esc/n] cancel"
	}
	b.WriteString("  " + m.theme.helpBar.Render(truncateStr(help, max(30, m.width-4))) + "\n")
	return b.String()
}

func (m Model) viewReviewHelpOverlay() string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString("  " + m.theme.title.Render("tame") + " " + m.theme.dimText.Render("·") + " " + m.theme.paneTitle.Render("Keyboard & Mouse Shortcuts") + "\n\n")

	boxW := min(78, max(54, m.width-4))
	innerW := boxW - 2
	sec := m.theme.dimText.Bold(true)
	row := func(k, desc string) string {
		const kw = 18
		pad := max(2, kw-lipgloss.Width(k))
		return "  " + m.theme.paneTitle.Render(k) + strings.Repeat(" ", pad) + truncateStr(desc, max(16, innerW-kw-2))
	}

	lines := []string{
		sec.Render("NAVIGATION & VIEW"),
		row("←/→  or  1 / 2 / 3", "Switch between the 3 proposed organization strategies"),
		row("↑/↓  or  Wheel", "Move cursor / scroll (Before & After stay synchronized)"),
		row("PgUp / PgDn", "Jump-scroll long lists (Ctrl+U/D, Home/End)"),
		row("Tab", "Switch focus between After and Before panes"),
		row("Space / C / Click", "Collapse or expand one folder (Space/click) or all folders (C)"),
		"",
		sec.Render("FILTER & INSPECT"),
		row("/", "Live search by original filename, renamed name, or folder"),
		row("f", "Toggle renamed-only filter (quickly inspect Smart Renames)"),
		row("Esc", "Clear active filter, or return to Home menu"),
		"",
		sec.Render("STAGE, EDIT & APPLY"),
		row("t  /  a", "Toggle file or folder subtree (t), or toggle all (a)"),
		row("e", "Edit destination folder, smart-renamed path, or folder name"),
		row("x", "Keep original filename on a smart-renamed file (toggle)"),
		row("r", "Refine the active strategy with a follow-up prompt"),
		row("Enter", "Open 1-step confirmation to apply staged moves atomically"),
	}

	box := m.theme.activeBorder.Width(boxW).Render(strings.Join(lines, "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")
	b.WriteString("  " + m.theme.helpBar.Render("[?/esc/enter] close shortcuts") + "\n")
	return b.String()
}

func (m Model) renderBeforePane(innerW int, vis int) string {
	lines := make([]string, 0, vis+1)
	titleStyle := m.theme.paneTitleDim
	if m.focus == paneBefore {
		titleStyle = m.theme.paneTitle
	}
	beforeHeader := fmt.Sprintf("Before (current · %d)", len(m.scan.Entries))
	if len(m.scan.Entries) > 0 {
		beforeHeader = fmt.Sprintf("Before (current · %d/%d)", m.beforeCursor+1, len(m.scan.Entries))
	}
	lines = append(lines, titleStyle.Render(truncateStr(beforeHeader, innerW)))

	// Determine if After currently focuses a folder so matching Before files get a subtle accent link.
	focusedAfterDir := ""
	if m.focus == paneAfter && len(m.afterRows) > 0 && m.afterCursor < len(m.afterRows) {
		if r := m.afterRows[m.afterCursor]; r.isFolder {
			focusedAfterDir = r.dir
		}
	}
	inFocusedFolder := func(op *planner.Operation) bool {
		if op == nil || focusedAfterDir == "" {
			return false
		}
		d := planner.DestDir(op.To)
		if focusedAfterDir == "." {
			return d == "."
		}
		return d == focusedAfterDir || strings.HasPrefix(d, focusedAfterDir+"/")
	}

	start := m.beforeOffset
	end := min(len(m.scan.Entries), start+vis)
	for i := start; i < end; i++ {
		e := m.scan.Entries[i]
		sizeStr := formatBytes(e.SizeBytes)
		isCur := i == m.beforeCursor
		isActiveCur := isCur && m.focus == paneBefore
		prefix := "  "
		if isActiveCur {
			prefix = "▸ "
		} else if isCur {
			prefix = "› "
		}

		op := m.findOpByFrom(e.RelPath)
		linked := inFocusedFolder(op)
		markerPlain := " "
		markerStyled := " "
		if op != nil && op.Selected && op.Status == planner.StatusValid {
			if planner.IsRenamed(*op) {
				markerPlain = "✎"
				st := m.theme.renameMarker
				if isActiveCur {
					st = st.Background(m.theme.highlightBg)
				}
				markerStyled = st.Render(markerPlain)
			} else {
				markerPlain = "→"
				if isActiveCur {
					markerStyled = m.theme.cursorRow.Render(markerPlain)
				} else if linked {
					markerStyled = m.theme.paneTitle.Render(markerPlain)
				} else {
					markerStyled = markerPlain
				}
			}
		} else if op != nil && (op.Status == planner.StatusConflict || op.Status == planner.StatusInvalid) {
			markerPlain = "!"
			st := m.theme.conflictBadge
			if isActiveCur {
				st = st.Background(m.theme.highlightBg)
			}
			markerStyled = st.Render(markerPlain)
		} else if op != nil && !op.Selected && op.Status != planner.StatusNoOp {
			markerPlain = "·"
			st := m.theme.dimText
			if isActiveCur {
				st = st.Background(m.theme.highlightBg)
			}
			markerStyled = st.Render(markerPlain)
		} else if isActiveCur {
			markerStyled = m.theme.cursorRow.Render(markerPlain)
		}

		nameMax := max(8, innerW-lipgloss.Width(prefix)-lipgloss.Width(markerPlain)-1-lipgloss.Width(sizeStr)-2)
		name := truncateStr(e.RelPath, nameMax)
		plainLeftW := lipgloss.Width(prefix) + lipgloss.Width(markerPlain) + 1 + lipgloss.Width(name)
		pad := max(1, innerW-plainLeftW-lipgloss.Width(sizeStr))
		if plainLeftW+pad+lipgloss.Width(sizeStr) > innerW {
			name = truncateStr(e.RelPath, max(4, innerW-lipgloss.Width(prefix)-lipgloss.Width(markerPlain)-1-lipgloss.Width(sizeStr)-1))
			plainLeftW = lipgloss.Width(prefix) + lipgloss.Width(markerPlain) + 1 + lipgloss.Width(name)
			pad = max(1, innerW-plainLeftW-lipgloss.Width(sizeStr))
		}

		if isActiveCur {
			sizeStyled := m.theme.dimText.Background(m.theme.highlightBg).Render(sizeStr)
			line := m.theme.cursorRow.Render(prefix) + markerStyled + m.theme.cursorRow.Render(" "+name+strings.Repeat(" ", pad)) + sizeStyled
			lines = append(lines, m.theme.cursorRow.Width(innerW).MaxWidth(innerW).Render(line))
		} else {
			prefixStyled := prefix
			if isCur {
				prefixStyled = m.theme.dimText.Render(prefix)
			}
			line := prefixStyled + markerStyled + " " + name + strings.Repeat(" ", pad) + m.theme.dimText.Render(sizeStr)
			lines = append(lines, line)
		}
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
		emptyMsg := "  (no proposed changes)"
		if m.isFilterActive() {
			emptyMsg = "  (no matching files — press Esc to clear filter)"
		}
		lines = append(lines, m.theme.dimText.Render(emptyMsg))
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
		isActiveCur := isCur && m.focus == paneAfter
		prefix := "  "
		if isActiveCur {
			prefix = "▸ "
		} else if isCur {
			prefix = "› "
		}

		var line string
		indent := strings.Repeat("  ", row.depth)
		if row.isFolder {
			caret := "▾"
			if !m.isFilterActive() && m.collapsed[row.dir] {
				caret = "▸"
			}
			segName := row.label
			if segName == "" {
				segName = row.dir
			}
			label := displayNFC(segName) + "/"
			if row.dir == "." {
				label = "./ (root)"
			}
			count := m.countFolderOps(row.dir)
			renCount := m.countFolderRenamed(row.dir)
			fBytes := m.folderBytes[row.dir]
			isExisting := m.isExistingDir(row.dir)

			rowStyle := m.theme.folderRow
			dimStyle := m.theme.dimText
			renStyle := m.theme.renameBadge
			exStyle := m.theme.statusOK
			if isActiveCur {
				rowStyle = rowStyle.Background(m.theme.highlightBg)
				dimStyle = dimStyle.Background(m.theme.highlightBg)
				renStyle = renStyle.Background(m.theme.highlightBg)
				exStyle = exStyle.Background(m.theme.highlightBg)
			}

			sizePlain := ""
			sizeRendered := ""
			if fBytes > 0 {
				sizePlain = " · " + formatBytes(fBytes)
				sizeRendered = dimStyle.Render(sizePlain)
			}
			exPlain := ""
			exRendered := ""
			if isExisting {
				exPlain = " [existing]"
				exRendered = rowStyle.Render(" ") + exStyle.Render("[existing]")
			}

			headPlain := fmt.Sprintf("%s%s%s %s", prefix, indent, caret, label)
			if renCount > 0 {
				// Prefer full form with size if it fits cleanly; gracefully drop size first on narrow panes.
				fullPlain := fmt.Sprintf("%s (%d%s · %d renamed)%s", headPlain, count, sizePlain, renCount, exPlain)
				noSizePlain := fmt.Sprintf("%s (%d · %d renamed)%s", headPlain, count, renCount, exPlain)
				renTxt := fmt.Sprintf("%d renamed", renCount)
				if lipgloss.Width(fullPlain) <= innerW {
					line = rowStyle.Render(fmt.Sprintf("%s (%d", headPlain, count)) + sizeRendered + rowStyle.Render(" · ") + renStyle.Render(renTxt) + rowStyle.Render(")") + exRendered
				} else if lipgloss.Width(noSizePlain) <= innerW {
					line = rowStyle.Render(fmt.Sprintf("%s (%d · ", headPlain, count)) + renStyle.Render(renTxt) + rowStyle.Render(")") + exRendered
				} else {
					line = rowStyle.Render(truncateStr(noSizePlain, innerW))
				}
			} else {
				fullPlain := fmt.Sprintf("%s (%d%s)%s", headPlain, count, sizePlain, exPlain)
				noSizePlain := fmt.Sprintf("%s (%d)%s", headPlain, count, exPlain)
				if lipgloss.Width(fullPlain) <= innerW {
					line = rowStyle.Render(fmt.Sprintf("%s (%d", headPlain, count)) + sizeRendered + rowStyle.Render(")") + exRendered
				} else if lipgloss.Width(noSizePlain) <= innerW {
					line = rowStyle.Render(fmt.Sprintf("%s (%d)", headPlain, count)) + exRendered
				} else {
					line = rowStyle.Render(truncateStr(noSizePlain, innerW))
				}
			}
		} else {
			op := m.findOp(row.opID)
			if op == nil {
				continue
			}

			withCurBg := func(st lipgloss.Style) lipgloss.Style {
				if isActiveCur {
					return st.Background(m.theme.highlightBg)
				}
				return st
			}

			check := withCurBg(m.theme.unstagedCheck).Render("[ ]")
			if op.Status == planner.StatusConflict || op.Status == planner.StatusInvalid {
				check = withCurBg(m.theme.conflictBadge).Render("[!]")
			} else if op.Status == planner.StatusNoOp {
				check = withCurBg(m.theme.noopText).Render("[·]")
			} else if op.Selected {
				check = withCurBg(m.theme.stagedCheck).Render("[x]")
			}

			var badgeRaw string
			var badgeStyled string
			switch {
			case op.Status == planner.StatusConflict || op.Status == planner.StatusInvalid:
				badgeRaw = " (" + displayNFC(op.Warning) + ")"
				badgeStyled = " " + withCurBg(m.theme.conflictBadge).Render("("+displayNFC(op.Warning)+")")
			case op.Status == planner.StatusNoOp:
				badgeRaw = " (unchanged)"
				badgeStyled = " " + withCurBg(m.theme.noopText).Render("(unchanged)")
			case !op.Selected:
				badgeRaw = " (skipped)"
				badgeStyled = " " + withCurBg(m.theme.dimText).Render("(skipped)")
			case op.UserEdited:
				badgeRaw = " [edited]"
				badgeStyled = " " + withCurBg(m.theme.editedBadge).Render("[edited]")
			case m.scan != nil && m.scan.Duplicates[op.From] != "":
				badgeRaw = " [dup]"
				badgeStyled = " " + withCurBg(m.theme.statusWarn).Render("[dup]")
			}

			fixedW := lipgloss.Width(prefix) + len(indent) + 4 + lipgloss.Width(badgeRaw)
			if fixedW >= innerW-4 {
				badgeStyled = ""
				fixedW = lipgloss.Width(prefix) + len(indent) + 4
			}
			nameBudget := max(4, innerW-fixedW)

			oldBase := displayNFC(path.Base(op.From))
			newBase := displayNFC(path.Base(op.To))
			isRenamed := (m.opts.PlanOpts.AllowRename || m.opts.PlanOpts.SmartRename) && oldBase != newBase

			var nameRendered string
			if isRenamed {
				nameRendered = m.renderRenamedFilename(oldBase, newBase, nameBudget, isActiveCur)
			} else {
				plain := truncateStr(newBase, nameBudget)
				if isActiveCur {
					nameRendered = m.theme.cursorRow.Render(plain)
				} else {
					nameRendered = plain
				}
			}

			if isActiveCur {
				line = m.theme.cursorRow.Render(prefix+indent) + check + m.theme.cursorRow.Render(" ") + nameRendered + badgeStyled
			} else {
				prefixStyled := prefix
				if isCur {
					prefixStyled = m.theme.dimText.Render(prefix)
				}
				line = prefixStyled + indent + check + " " + nameRendered + badgeStyled
			}
		}

		if isActiveCur {
			line = m.theme.cursorRow.Width(innerW).MaxWidth(innerW).Render(line)
		}
		lines = append(lines, line)
	}
	for len(lines) < vis+1 {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderRenamedFilename(oldBase, newBase string, budget int, activeBg bool) string {
	withBg := func(st lipgloss.Style) lipgloss.Style {
		if activeBg {
			return st.Background(m.theme.highlightBg)
		}
		return st
	}
	arrowPlain := " → "
	arrowW := lipgloss.Width(arrowPlain)
	if budget <= arrowW+2 {
		return withBg(m.theme.renameNew).Render(truncateStr(newBase, budget))
	}
	avail := budget - arrowW
	oldW := lipgloss.Width(oldBase)
	newW := lipgloss.Width(newBase)
	if oldW+newW > avail {
		// Prioritize keeping the new descriptive filename readable.
		minNew := max(4, avail*62/100)
		if newW <= minNew {
			oldBase = truncateStr(oldBase, max(2, avail-newW))
		} else {
			maxOld := max(2, avail-minNew)
			if oldW > maxOld {
				oldBase = truncateStr(oldBase, maxOld)
				oldW = lipgloss.Width(oldBase)
			}
			newBase = truncateStr(newBase, max(2, avail-oldW))
		}
	}
	return withBg(m.theme.renameOld).Render(oldBase) +
		withBg(m.theme.renameArrow).Render(arrowPlain) +
		withBg(m.theme.renameNew).Render(newBase)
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

func (m Model) countFolderStaged(dir string) int {
	if m.folderStaged != nil {
		return m.folderStaged[dir]
	}
	n := 0
	for _, op := range m.plan.Operations {
		if planner.DestDir(op.To) == dir && op.Selected && op.Status == planner.StatusValid {
			n++
		}
	}
	return n
}

func (m Model) countFolderRenamed(dir string) int {
	if m.folderRenamed != nil {
		return m.folderRenamed[dir]
	}
	n := 0
	for _, op := range m.plan.Operations {
		if planner.DestDir(op.To) == dir && op.Selected && op.Status == planner.StatusValid && planner.IsRenamed(op) {
			n++
		}
	}
	return n
}

func (m Model) currentDetailLine() string {
	if m.focus == paneBefore && m.scan != nil && m.beforeCursor < len(m.scan.Entries) {
		rel := m.scan.Entries[m.beforeCursor].RelPath
		if op := m.findOpByFrom(rel); op != nil {
			dest := displayNFC(op.To)
			if op.Status == planner.StatusNoOp {
				return fmt.Sprintf("→ (unchanged)  ·  %s", formatOpDetail(op))
			}
			return fmt.Sprintf("→ %s  ·  %s", dest, formatOpDetail(op))
		}
		return "file: " + displayNFC(rel)
	}
	if len(m.afterRows) == 0 || m.afterCursor >= len(m.afterRows) {
		return " "
	}
	row := m.afterRows[m.afterCursor]
	if row.isFolder {
		label := displayNFC(row.dir) + "/"
		if row.dir == "." {
			label = "./ (root)"
		}
		total := m.countFolderOps(row.dir)
		staged := m.countFolderStaged(row.dir)
		renamed := m.countFolderRenamed(row.dir)
		action := "fold"
		if m.collapsed[row.dir] {
			action = "expand"
		}
		exNote := ""
		if m.isExistingDir(row.dir) {
			exNote = " (existing)"
		}
		if renamed > 0 {
			return fmt.Sprintf("folder [%s]%s: %d files (%d staged · %d renamed)  —  [space] %s  [t] toggle  [e] rename", label, exNote, total, staged, renamed, action)
		}
		return fmt.Sprintf("folder [%s]%s: %d files (%d staged)  —  [space] %s  [t] toggle  [e] rename", label, exNote, total, staged, action)
	}
	if op := m.findOp(row.opID); op != nil {
		detail := formatOpDetail(op)
		if m.scan != nil {
			if orig, isDup := m.scan.Duplicates[op.From]; isDup && orig != "" {
				detail = fmt.Sprintf("exact duplicate of %s  ·  %s", displayNFC(orig), detail)
			}
		}
		if planner.AllowFileRename(op.From, m.opts.PlanOpts) {
			if planner.IsRenamed(*op) {
				detail += "  —  [x] keep original name  [e] edit"
			} else if m.savedRenameBase != nil && m.savedRenameBase[op.ID] != "" {
				detail += "  —  [x] restore rename"
			}
		}
		return detail
	}
	return " "
}

func formatOpDetail(op *planner.Operation) string {
	reason := strings.TrimSpace(op.Reason)
	if op.Warning != "" {
		if reason != "" {
			return fmt.Sprintf("reason: %s (%s)", reason, op.Warning)
		}
		return fmt.Sprintf("status: %s", op.Warning)
	}
	if reason != "" {
		return "reason: " + reason
	}
	return fmt.Sprintf("move: %s → %s", displayNFC(op.From), displayNFC(op.To))
}
