package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/osykdev/tame/internal/executor"
	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/scanner"
)

type homeMenuItem struct {
	id    string
	label string
	desc  string
}

type folderOption struct {
	label    string
	path     string
	section  string // "quick", "recent", or "other"
	isDir    bool
	isRecent bool
}

type folderPickerState struct {
	browseMode     bool // false = quick shortcuts + enter path; true = directory browser
	typingPath     bool
	cursor         int
	offset         int
	currentDir     string
	quickItems     []folderOption
	browseItems    []folderOption
	completionHint string
	errText        string
}

type historyViewState struct {
	allTxs        []*history.Transaction
	txs           []*history.Transaction
	cursor        int
	filtering     bool
	filterQuery   string
	confirmModTx  *history.Transaction
	confirmModCnt int
	notice        string
	noticeIsErr   bool
}

func (m *Model) refreshHomeSummary() {
	m.lastRunSummary = ""
	m.undoableCount = 0
	if m.opts.Store == nil {
		return
	}
	txs, err := m.opts.Store.List(20)
	if err != nil || len(txs) == 0 {
		return
	}
	for _, tx := range txs {
		if tx.Status == history.StatusApplied || tx.Status == history.StatusPartial {
			m.undoableCount++
		}
	}
	latest := txs[0]
	if latest != nil {
		ago := formatRelativeTime(latest.Timestamp)
		m.lastRunSummary = fmt.Sprintf("Last run: %s · %d files · %s (%s)",
			displayShortPath(latest.Root), len(latest.Moves), ago, latest.Status)
	}
}

func formatRelativeTime(ts time.Time) string {
	if ts.IsZero() {
		return "recently"
	}
	d := time.Since(ts)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func (m Model) homeMenuItems() []homeMenuItem {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	return []homeMenuItem{
		{
			id:    "current",
			label: "Organize current folder",
			desc:  cwd,
		},
		{
			id:    "pick",
			label: "Choose a folder…",
			desc:  "Pick ~/Downloads, ~/Desktop, browse directories, or type a path",
		},
		{
			id:    "history",
			label: "History & Undo",
			desc:  m.historyMenuDesc(),
		},
		{
			id:    "settings",
			label: "LLM & Settings",
			desc:  fmt.Sprintf("Active: %s", m.opts.EndpointLabel),
		},
		{
			id:    "quit",
			label: "Quit",
			desc:  "Exit tame",
		},
	}
}

func (m Model) historyMenuDesc() string {
	if m.undoableCount > 0 {
		return fmt.Sprintf("Review past transactions · %d undoable", m.undoableCount)
	}
	return "Review past transactions and roll back safely"
}

func (m Model) handleHomeKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	items := m.homeMenuItems()
	switch msg.String() {
	case "q", "esc":
		return m, tea.Quit
	case "up", "k":
		if m.homeCursor > 0 {
			m.homeCursor--
		}
		return m, nil
	case "down", "j":
		if m.homeCursor < len(items)-1 {
			m.homeCursor++
		}
		return m, nil
	case "enter":
		return m.activateHomeIndex(m.homeCursor)
	case "1", "2", "3", "4", "5":
		idx := int(msg.String()[0] - '1')
		if idx >= 0 && idx < len(items) {
			m.homeCursor = idx
			return m.activateHomeIndex(idx)
		}
		return m, nil
	case "s", "S":
		m.enterSetup(true, "")
		return m, m.startLogoTick()
	case "u", "U":
		if m.updateInfo != nil && m.updateInfo.UpdateAvailable {
			m.wantUpdate = true
			return m, tea.Quit
		}
		if m.opts.CheckUpdate != nil {
			m.homeNotice = "Checking for updates…"
			return m, m.checkUpdateCmd(true)
		}
		m.homeNotice = fmt.Sprintf("✓ tame %s is already up to date.", m.opts.Version)
		return m, nil
	}
	return m, nil
}

func (m Model) activateHomeIndex(idx int) (tea.Model, tea.Cmd) {
	items := m.homeMenuItems()
	if idx < 0 || idx >= len(items) {
		return m, nil
	}
	selected := items[idx]
	m.homeNotice = ""
	switch selected.id {
	case "current":
		m.opts.TargetPath = "."
		m.launchedFromHome = true
		m.state = StateScanning
		return m, tea.Batch(m.spinner.Tick, m.scanCmd())
	case "pick":
		m.enterFolderPicker()
		return m, nil
	case "history":
		m.enterHistoryView()
		return m, nil
	case "settings":
		m.enterSetup(true, "")
		return m, m.startLogoTick()
	case "quit":
		return m, tea.Quit
	}
	return m, nil
}

func (m Model) viewHome() string {
	var b strings.Builder
	b.WriteString("\n")

	statusBadge := m.theme.dimText.Render("LLM: ") + m.theme.statusOK.Render(m.opts.EndpointLabel)
	b.WriteString(renderLogoHeader(
		m.logoFrame,
		m.opts.Version,
		"Tame chaotic folders with Git-style safety.",
		"Metadata only · Interactive diff · Guaranteed undo",
		statusBadge,
	) + "\n\n")

	if m.updateInfo != nil && m.updateInfo.UpdateAvailable {
		cmdStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.AdaptiveColor{Light: "#059669", Dark: "#86EFAC"})
		b.WriteString(fmt.Sprintf("  Update %s available, run %s\n\n", m.updateInfo.LatestVersion, cmdStyle.Render("tame update")))
	}

	if m.homeNotice != "" {
		b.WriteString("  " + m.theme.statusOK.Render(m.homeNotice) + "\n\n")
	} else if m.lastRunSummary != "" {
		b.WriteString("  " + m.theme.dimText.Render(truncateStr(m.lastRunSummary, max(36, m.width-4))) + "\n\n")
	}

	items := m.homeMenuItems()
	labelColW := 28
	descMaxW := max(26, m.width-labelColW-10)
	selectedColor := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.AdaptiveColor{Light: "#0284C7", Dark: "#38BDF8"})
	normalLabel := lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#111827", Dark: "#F3F4F6"})
	normalDesc := lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#4B5563", Dark: "#D1D5DB"})

	for i, item := range items {
		numLabel := fmt.Sprintf("%d. %s", i+1, item.label)
		pad := max(2, labelColW-lipgloss.Width(numLabel))
		desc := truncateStr(item.desc, descMaxW)
		if i == m.homeCursor {
			prefix := selectedColor.Render("▸ ")
			b.WriteString("  " + prefix + selectedColor.Render(numLabel) + strings.Repeat(" ", pad) + selectedColor.Render(desc) + "\n")
		} else {
			b.WriteString("    " + normalLabel.Render(numLabel) + strings.Repeat(" ", pad) + normalDesc.Render(desc) + "\n")
		}
	}

	b.WriteString("\n  " + m.theme.helpBar.Render("↑↓  │  Enter  │  1-5 Select  │  S Settings  │  U Update  │  Q Quit") + "\n")
	return b.String()
}

// --- Folder Picker ---

func (m *Model) enterFolderPicker() {
	m.state = StateFolderPicker
	m.picker = folderPickerState{
		browseMode: false,
		typingPath: false,
		cursor:     0,
	}

	home, _ := os.UserHomeDir()
	cwd, _ := os.Getwd()
	seenPaths := make(map[string]bool)

	addIfExists := func(label, p, section string, isRecent bool) {
		if p == "" {
			return
		}
		cleanP := filepath.Clean(p)
		if seenPaths[cleanP] {
			return
		}
		if fi, err := os.Stat(cleanP); err == nil && fi.IsDir() {
			seenPaths[cleanP] = true
			m.picker.quickItems = append(m.picker.quickItems, folderOption{
				label:    label,
				path:     cleanP,
				section:  section,
				isDir:    true,
				isRecent: isRecent,
			})
		}
	}

	if home != "" {
		addIfExists("Downloads", filepath.Join(home, "Downloads"), "quick", false)
		addIfExists("Desktop", filepath.Join(home, "Desktop"), "quick", false)
		addIfExists("Documents", filepath.Join(home, "Documents"), "quick", false)
	}
	if cwd != "" {
		addIfExists("Current directory", cwd, "quick", false)
	}
	// Populate up to 3 recent unique directories from transaction history.
	if m.opts.Store != nil {
		if txs, err := m.opts.Store.List(20); err == nil {
			recentAdded := 0
			for _, tx := range txs {
				if recentAdded >= 3 {
					break
				}
				if tx.Root == "" {
					continue
				}
				cleanRoot := filepath.Clean(tx.Root)
				if seenPaths[cleanRoot] {
					continue
				}
				if fi, err := os.Stat(cleanRoot); err == nil && fi.IsDir() {
					label := displayNFC(filepath.Base(cleanRoot))
					addIfExists(label, cleanRoot, "recent", true)
					recentAdded++
				}
			}
		}
	}
	m.picker.quickItems = append(m.picker.quickItems,
		folderOption{label: "Browse directories…", path: "__browse__", section: "other"},
		folderOption{label: "Type a custom path…", path: "__type__", section: "other"},
	)

	if home != "" {
		m.picker.currentDir = home
	} else {
		m.picker.currentDir = cwd
	}
}

func (m *Model) loadBrowseDir(dir string) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		m.picker.errText = err.Error()
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		m.picker.errText = err.Error()
		return
	}
	m.picker.currentDir = abs
	m.picker.cursor = 0
	m.picker.offset = 0
	m.picker.errText = ""

	items := []folderOption{
		{label: "✓ Organize this folder", path: "__select_current__"},
	}
	parent := filepath.Dir(abs)
	if parent != abs {
		items = append(items, folderOption{label: ".. (parent directory)", path: parent, isDir: true})
	}

	var dirs []string
	for _, e := range entries {
		name := e.Name()
		if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
			continue
		}
		if strings.HasPrefix(name, ".") || scanner.IsProtectedName(name) || scanner.IsMacOSBundle(name) {
			continue
		}
		dirs = append(dirs, name)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		items = append(items, folderOption{
			label: d + "/",
			path:  filepath.Join(abs, d),
			isDir: true,
		})
	}
	m.picker.browseItems = items
}

func expandPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			if trimmed == "~" {
				return home
			}
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}

func completeFolderPath(raw string) (completed string, matches []string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw, nil
	}
	useTilde := trimmed == "~" || strings.HasPrefix(trimmed, "~/")
	home, _ := os.UserHomeDir()
	expanded := expandPath(trimmed)

	var searchDir, prefix string
	if strings.HasSuffix(expanded, string(filepath.Separator)) {
		searchDir = expanded
		prefix = ""
	} else {
		searchDir = filepath.Dir(expanded)
		prefix = filepath.Base(expanded)
	}

	entries, err := os.ReadDir(searchDir)
	if err != nil {
		return raw, nil
	}
	showHidden := strings.HasPrefix(prefix, ".")
	lowPrefix := strings.ToLower(prefix)
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		if lowPrefix == "" || strings.HasPrefix(strings.ToLower(name), lowPrefix) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return raw, nil
	}
	sort.Strings(names)

	formatBack := func(absPath string, trailingSlash bool) string {
		res := absPath
		if useTilde && home != "" && strings.HasPrefix(absPath, home) {
			rel := strings.TrimPrefix(absPath, home)
			if rel == "" {
				res = "~"
			} else {
				res = "~" + rel
			}
		}
		if trailingSlash && !strings.HasSuffix(res, "/") {
			res += "/"
		}
		return res
	}

	if len(names) == 1 {
		full := filepath.Join(searchDir, names[0])
		return formatBack(full, true), names
	}

	// Longest common prefix among matching directory names.
	lcp := names[0]
	for _, n := range names[1:] {
		i := 0
		for i < len(lcp) && i < len(n) && strings.EqualFold(lcp[i:i+1], n[i:i+1]) {
			i++
		}
		lcp = lcp[:i]
	}
	if len(lcp) > len(prefix) {
		full := filepath.Join(searchDir, lcp)
		return formatBack(full, false), names
	}
	return raw, names
}

func (m Model) handleFolderPickerKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	if m.picker.typingPath {
		switch key {
		case "esc":
			m.picker.typingPath = false
			m.picker.errText = ""
			m.picker.completionHint = ""
			m.input.Blur()
			return m, nil
		case "tab":
			comp, matches := completeFolderPath(m.input.Value())
			m.input.SetValue(comp)
			m.input.CursorEnd()
			m.picker.errText = ""
			if len(matches) > 1 {
				preview := matches
				suffix := ""
				if len(preview) > 4 {
					preview = preview[:4]
					suffix = fmt.Sprintf(" (+%d more)", len(matches)-4)
				}
				m.picker.completionHint = "matches: " + strings.Join(preview, "/, ") + "/" + suffix
			} else {
				m.picker.completionHint = ""
			}
			return m, nil
		case "enter":
			target := expandPath(m.input.Value())
			fi, err := os.Stat(target)
			if err != nil || !fi.IsDir() {
				m.picker.errText = fmt.Sprintf("Directory not found: %s", target)
				return m, nil
			}
			m.picker.typingPath = false
			m.picker.completionHint = ""
			m.input.Blur()
			m.opts.TargetPath = target
			m.launchedFromHome = true
			m.state = StateScanning
			return m, tea.Batch(m.spinner.Tick, m.scanCmd())
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.picker.errText = ""
			m.picker.completionHint = ""
			return m, cmd
		}
	}

	if m.picker.browseMode {
		items := m.picker.browseItems
		vis := max(8, m.height-12)
		switch key {
		case "esc", "q":
			m.picker.browseMode = false
			m.picker.cursor = 0
			m.picker.errText = ""
			return m, nil
		case "up", "k":
			if m.picker.cursor > 0 {
				m.picker.cursor--
				if m.picker.cursor < m.picker.offset {
					m.picker.offset = m.picker.cursor
				}
			}
			return m, nil
		case "down", "j":
			if m.picker.cursor < len(items)-1 {
				m.picker.cursor++
				if m.picker.cursor >= m.picker.offset+vis {
					m.picker.offset = m.picker.cursor - vis + 1
				}
			}
			return m, nil
		case "pgup", "ctrl+u":
			step := max(1, vis-1)
			if key == "ctrl+u" {
				step = max(1, vis/2)
			}
			m.picker.cursor = max(0, m.picker.cursor-step)
			if m.picker.cursor < m.picker.offset {
				m.picker.offset = m.picker.cursor
			}
			return m, nil
		case "pgdown", "ctrl+d":
			step := max(1, vis-1)
			if key == "ctrl+d" {
				step = max(1, vis/2)
			}
			if len(items) > 0 {
				m.picker.cursor = min(len(items)-1, m.picker.cursor+step)
				if m.picker.cursor >= m.picker.offset+vis {
					m.picker.offset = m.picker.cursor - vis + 1
				}
			}
			return m, nil
		case "home":
			m.picker.cursor = 0
			m.picker.offset = 0
			return m, nil
		case "end":
			if len(items) > 0 {
				m.picker.cursor = len(items) - 1
				if m.picker.cursor >= m.picker.offset+vis {
					m.picker.offset = m.picker.cursor - vis + 1
				}
			}
			return m, nil
		case "s":
			m.opts.TargetPath = m.picker.currentDir
			m.launchedFromHome = true
			m.state = StateScanning
			return m, tea.Batch(m.spinner.Tick, m.scanCmd())
		case "enter", "right", "l":
			if len(items) == 0 {
				return m, nil
			}
			sel := items[m.picker.cursor]
			if sel.path == "__select_current__" {
				m.opts.TargetPath = m.picker.currentDir
				m.launchedFromHome = true
				m.state = StateScanning
				return m, tea.Batch(m.spinner.Tick, m.scanCmd())
			}
			m.loadBrowseDir(sel.path)
			return m, nil
		case "left", "h":
			parent := filepath.Dir(m.picker.currentDir)
			if parent != m.picker.currentDir {
				m.loadBrowseDir(parent)
			}
			return m, nil
		}
		return m, nil
	}

	// Quick shortcuts mode
	items := m.picker.quickItems
	switch key {
	case "esc", "q":
		m.state = StateHome
		return m, m.startLogoTick()
	case "up", "k":
		if m.picker.cursor > 0 {
			m.picker.cursor--
		}
		return m, nil
	case "down", "j":
		if m.picker.cursor < len(items)-1 {
			m.picker.cursor++
		}
		return m, nil
	case "enter":
		sel := items[m.picker.cursor]
		switch sel.path {
		case "__browse__":
			m.picker.browseMode = true
			m.loadBrowseDir(m.picker.currentDir)
			return m, nil
		case "__type__":
			m.picker.typingPath = true
			m.picker.errText = ""
			m.input.EchoMode = textinput.EchoNormal
			m.input.Placeholder = "~/Downloads or /path/to/folder"
			m.input.SetValue("")
			m.input.Focus()
			return m, textinput.Blink
		default:
			m.opts.TargetPath = sel.path
			m.launchedFromHome = true
			m.state = StateScanning
			return m, tea.Batch(m.spinner.Tick, m.scanCmd())
		}
	}
	return m, nil
}

func (m Model) viewFolderPicker() string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString("  " + m.theme.title.Render("tame") + " " + m.theme.dimText.Render("·") + " " + m.theme.paneTitle.Render("Choose a Folder") + "\n\n")

	boxW := min(78, max(54, m.width-4))
	innerW := boxW - 2 // Padding(0, 1) consumes 2 columns inside Width(boxW)
	var content strings.Builder

	if m.picker.typingPath {
		content.WriteString(m.theme.paneTitle.Render("Enter folder path") + "\n\n")
		content.WriteString("Path: " + m.input.View() + "\n")
		content.WriteString(m.theme.dimText.Render("Supports ~ expansion and Tab completion (e.g. ~/Dow<Tab>)") + "\n")
		if m.picker.completionHint != "" {
			content.WriteString(m.theme.renameBadge.Render(truncateStr(m.picker.completionHint, innerW)) + "\n")
		}
	} else if m.picker.browseMode {
		content.WriteString(m.theme.paneTitle.Render(truncateStr(displayShortPath(m.picker.currentDir), innerW)) + "\n")
		content.WriteString(m.theme.dimText.Render(strings.Repeat("─", innerW)) + "\n")
		vis := max(8, m.height-12)
		start := m.picker.offset
		end := min(len(m.picker.browseItems), start+vis)
		for i := start; i < end; i++ {
			item := m.picker.browseItems[i]
			label := truncateStr(item.label, max(12, innerW-2))
			if i == m.picker.cursor {
				line := m.theme.cursorRow.Render("▸ ") + m.theme.paneTitle.Background(m.theme.highlightBg).Render(label)
				content.WriteString(m.theme.cursorRow.Width(innerW).MaxWidth(innerW).Render(line) + "\n")
			} else {
				content.WriteString("  " + label + "\n")
			}
		}
	} else {
		const labelColW = 22
		pathBudget := max(14, innerW-2-labelColW)
		sectionHeader := m.theme.dimText.Bold(true)
		lastSection := ""

		for i, item := range m.picker.quickItems {
			if item.section != lastSection {
				if lastSection != "" {
					content.WriteString("\n")
				}
				switch item.section {
				case "quick":
					content.WriteString(sectionHeader.Render("QUICK ACCESS") + "\n")
				case "recent":
					content.WriteString(sectionHeader.Render("RECENT") + "\n")
				case "other":
					content.WriteString(m.theme.dimText.Render(strings.Repeat("─", innerW)) + "\n")
				}
				lastSection = item.section
			}

			isCur := i == m.picker.cursor
			labelTxt := truncateStr(item.label, labelColW-2)

			if item.isDir {
				pad := max(2, labelColW-lipgloss.Width(labelTxt))
				shortPath := truncateStr(displayShortPath(item.path), pathBudget)
				if isCur {
					line := m.theme.cursorRow.Render("▸ ") +
						m.theme.paneTitle.Background(m.theme.highlightBg).Render(labelTxt) +
						m.theme.cursorRow.Render(strings.Repeat(" ", pad)) +
						m.theme.dimText.Background(m.theme.highlightBg).Render(shortPath)
					content.WriteString(m.theme.cursorRow.Width(innerW).MaxWidth(innerW).Render(line) + "\n")
				} else {
					content.WriteString("  " + labelTxt + strings.Repeat(" ", pad) + m.theme.dimText.Render(shortPath) + "\n")
				}
			} else {
				if isCur {
					line := m.theme.cursorRow.Render("▸ ") + m.theme.paneTitle.Background(m.theme.highlightBg).Render(labelTxt)
					content.WriteString(m.theme.cursorRow.Width(innerW).MaxWidth(innerW).Render(line) + "\n")
				} else {
					content.WriteString("  " + labelTxt + "\n")
				}
			}
		}
	}

	if m.picker.errText != "" {
		content.WriteString("\n" + m.theme.statusErr.Render("error: "+m.picker.errText))
	}

	box := m.theme.activeBorder.Width(boxW).Render(strings.TrimRight(content.String(), "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")

	if m.picker.typingPath {
		b.WriteString("  " + m.theme.helpBar.Render("[tab] autocomplete    [enter] open folder    [esc] back") + "\n")
	} else if m.picker.browseMode {
		b.WriteString("  " + m.theme.helpBar.Render("[↑/↓] move    [enter/→] open    [←] parent    [s] organize here    [esc] back") + "\n")
	} else {
		b.WriteString("  " + m.theme.helpBar.Render("[↑/↓] move    [enter] select    [esc] back") + "\n")
	}
	return b.String()
}

// --- History & Undo View ---

func (m *Model) enterHistoryView() {
	m.state = StateHistory
	m.histView = historyViewState{}
	if m.opts.Store != nil {
		txs, err := m.opts.Store.List(50)
		if err != nil {
			m.histView.notice = err.Error()
			m.histView.noticeIsErr = true
			return
		}
		m.histView.allTxs = txs
		m.applyHistoryFilter()
	}
}

func (m *Model) applyHistoryFilter() {
	q := strings.ToLower(strings.TrimSpace(m.histView.filterQuery))
	if q == "" {
		m.histView.txs = m.histView.allTxs
	} else {
		filtered := make([]*history.Transaction, 0, len(m.histView.allTxs))
		for _, tx := range m.histView.allTxs {
			if strings.Contains(strings.ToLower(tx.ID), q) ||
				strings.Contains(strings.ToLower(displayNFC(tx.Root)), q) ||
				strings.Contains(strings.ToLower(string(tx.Status)), q) {
				filtered = append(filtered, tx)
			}
		}
		m.histView.txs = filtered
	}
	if m.histView.cursor >= len(m.histView.txs) {
		m.histView.cursor = max(0, len(m.histView.txs)-1)
	}
}

func (m Model) handleHistoryKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	if m.histView.filtering {
		switch key {
		case "esc":
			m.histView.filtering = false
			m.histView.filterQuery = ""
			m.input.Blur()
			m.applyHistoryFilter()
			return m, nil
		case "enter":
			m.histView.filtering = false
			m.input.Blur()
			return m, nil
		case "up":
			if m.histView.cursor > 0 {
				m.histView.cursor--
			}
			return m, nil
		case "down":
			if m.histView.cursor < len(m.histView.txs)-1 {
				m.histView.cursor++
			}
			return m, nil
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.histView.filterQuery = m.input.Value()
			m.histView.cursor = 0
			m.applyHistoryFilter()
			return m, cmd
		}
	}

	if m.histView.confirmModTx != nil {
		switch key {
		case "y", "enter":
			tx := m.histView.confirmModTx
			m.histView.confirmModTx = nil
			if err := executor.ExecuteUndo(tx, m.opts.Store, true); err != nil {
				m.histView.notice = err.Error()
				m.histView.noticeIsErr = true
			} else {
				m.histView.notice = fmt.Sprintf("✓ Reverted %d file(s) from %s", len(tx.Moves), tx.ID)
				m.histView.noticeIsErr = false
				m.refreshHistoryList()
			}
			return m, nil
		case "n", "esc":
			m.histView.confirmModTx = nil
			m.histView.notice = "Undo cancelled."
			m.histView.noticeIsErr = false
			return m, nil
		}
		return m, nil
	}

	switch key {
	case "esc", "q":
		if key == "esc" && m.histView.filterQuery != "" {
			m.histView.filterQuery = ""
			m.applyHistoryFilter()
			return m, nil
		}
		m.state = StateHome
		m.refreshHomeSummary()
		return m, m.startLogoTick()
	case "/":
		if len(m.histView.allTxs) > 0 {
			m.histView.filtering = true
			m.input.EchoMode = textinput.EchoNormal
			m.input.Placeholder = "filter by folder path, tx ID, or status"
			m.input.SetValue(m.histView.filterQuery)
			m.input.Focus()
			return m, textinput.Blink
		}
		return m, nil
	case "up", "k":
		if m.histView.cursor > 0 {
			m.histView.cursor--
		}
		return m, nil
	case "down", "j":
		if m.histView.cursor < len(m.histView.txs)-1 {
			m.histView.cursor++
		}
		return m, nil
	case "pgup", "ctrl+u", "home":
		if key == "home" {
			m.histView.cursor = 0
		} else {
			m.histView.cursor = max(0, m.histView.cursor-5)
		}
		return m, nil
	case "pgdown", "ctrl+d", "end":
		if len(m.histView.txs) > 0 {
			if key == "end" {
				m.histView.cursor = len(m.histView.txs) - 1
			} else {
				m.histView.cursor = min(len(m.histView.txs)-1, m.histView.cursor+5)
			}
		}
		return m, nil
	case "u", "enter":
		if len(m.histView.txs) == 0 {
			return m, nil
		}
		tx := m.histView.txs[m.histView.cursor]
		if tx.Status != history.StatusApplied && tx.Status != history.StatusPartial {
			m.histView.notice = fmt.Sprintf("Transaction %s is already %s.", tx.ID, tx.Status)
			m.histView.noticeIsErr = true
			return m, nil
		}
		err := executor.ExecuteUndo(tx, m.opts.Store, false)
		if err != nil {
			var modErr *executor.UndoModifiedError
			if errors.As(err, &modErr) {
				m.histView.confirmModTx = tx
				m.histView.confirmModCnt = len(modErr.Modified)
				m.histView.notice = ""
				return m, nil
			}
			m.histView.notice = err.Error()
			m.histView.noticeIsErr = true
			return m, nil
		}
		m.histView.notice = fmt.Sprintf("✓ Reverted %d file(s) from %s", len(tx.Moves), tx.ID)
		m.histView.noticeIsErr = false
		m.refreshHistoryList()
		return m, nil
	}
	return m, nil
}

func (m *Model) refreshHistoryList() {
	if m.opts.Store == nil {
		return
	}
	if txs, err := m.opts.Store.List(50); err == nil {
		m.histView.allTxs = txs
		m.applyHistoryFilter()
	}
}

func (m Model) viewHistory() string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString("  " + m.theme.title.Render("tame · History & Undo") + "\n\n")

	boxW := min(88, max(54, m.width-4))
	var content strings.Builder

	if m.histView.filtering {
		content.WriteString(m.theme.paneTitle.Render("Filter: ") + m.input.View() + "\n\n")
	} else if m.histView.filterQuery != "" {
		content.WriteString(m.theme.renameBadge.Render(fmt.Sprintf("Filter: %q (%d/%d)  —  [/] edit  [esc] clear", m.histView.filterQuery, len(m.histView.txs), len(m.histView.allTxs))) + "\n\n")
	}

	if len(m.histView.txs) == 0 {
		if m.histView.filterQuery != "" {
			content.WriteString(m.theme.dimText.Render("No matching transactions."))
		} else {
			content.WriteString(m.theme.dimText.Render("No transactions recorded yet."))
		}
	} else {
		maxRows := min(len(m.histView.txs), 12)
		start := 0
		if m.histView.cursor >= maxRows {
			start = m.histView.cursor - maxRows + 1
		}
		end := min(len(m.histView.txs), start+maxRows)
		for i := start; i < end; i++ {
			tx := m.histView.txs[i]
			prefix := "  "
			if i == m.histView.cursor {
				prefix = "▸ "
			}
			statusStyle := m.theme.statusOK
			if tx.Status == history.StatusReverted {
				statusStyle = m.theme.dimText
			} else if tx.Status == history.StatusPartial {
				statusStyle = m.theme.statusWarn
			}
			line := fmt.Sprintf("%s%s  %s  %2d moves  %s",
				prefix,
				tx.ID,
				statusStyle.Render(fmt.Sprintf("%-8s", tx.Status)),
				len(tx.Moves),
				m.theme.dimText.Render(truncateStr(displayShortPath(tx.Root), max(16, boxW-48))),
			)
			if i == m.histView.cursor {
				line = m.theme.cursorRow.Render(line)
			}
			content.WriteString(line + "\n")
		}
	}

	box := m.theme.activeBorder.Width(boxW).Render(strings.TrimRight(content.String(), "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n")

	// Move detail preview for the highlighted transaction.
	if len(m.histView.txs) > 0 && m.histView.cursor < len(m.histView.txs) {
		sel := m.histView.txs[m.histView.cursor]
		var detail strings.Builder
		detail.WriteString(m.theme.paneTitleDim.Render(fmt.Sprintf("Moves in %s (%s)", sel.ID, displayNFC(sel.Root))) + "\n")
		maxPreview := 6
		limit := min(len(sel.Moves), maxPreview)
		for i := 0; i < limit; i++ {
			mv := sel.Moves[i]
			line := fmt.Sprintf("  %s → %s", displayNFC(mv.From), displayNFC(mv.To))
			detail.WriteString(m.theme.dimText.Render(truncateStr(line, boxW-6)) + "\n")
		}
		if len(sel.Moves) > maxPreview {
			detail.WriteString(m.theme.dimText.Render(fmt.Sprintf("  … and %d more move(s)", len(sel.Moves)-maxPreview)))
		}
		detailBox := m.theme.dimBorder.Width(boxW).Render(strings.TrimRight(detail.String(), "\n"))
		b.WriteString("\n" + lipgloss.NewStyle().MarginLeft(2).Render(detailBox) + "\n")
	}

	if m.histView.confirmModTx != nil {
		warn := fmt.Sprintf("Warning: %d file(s) were modified after moving. Restore anyway?  [y/enter] yes   [n/esc] cancel", m.histView.confirmModCnt)
		b.WriteString("\n  " + m.theme.statusWarn.Render(warn) + "\n")
	} else if m.histView.notice != "" {
		st := m.theme.statusOK
		if m.histView.noticeIsErr {
			st = m.theme.statusErr
		}
		b.WriteString("\n  " + st.Render(m.histView.notice) + "\n")
	}

	if m.histView.filtering {
		b.WriteString("\n  " + m.theme.helpBar.Render("[type] filter    [↑/↓] move    [enter] apply    [esc] clear") + "\n")
	} else {
		b.WriteString("\n  " + m.theme.helpBar.Render("[↑/↓] move    [/] filter    [u/enter] undo selected    [esc] back to menu") + "\n")
	}
	return b.String()
}
