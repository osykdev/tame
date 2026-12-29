package tui

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/osykdev/tame/internal/config"
	"github.com/osykdev/tame/internal/executor"
	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/llm"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
)

// State tracks the top-level screen of the TUI state machine.
type State int

const (
	StateScanning State = iota
	StatePreflight
	StatePlanning
	StateReview
	StateApplying
	StateDone
	StateError
	StateSetup
	StateHome
	StateFolderPicker
	StateHistory
)

// StartMode controls which initial screen the TUI opens on.
type StartMode int

const (
	StartScan StartMode = iota
	StartHome
)

type paneFocus int

const (
	paneAfter paneFocus = iota
	paneBefore
)

type reviewMode int

const (
	modeNormal reviewMode = iota
	modeEditFile
	modeEditFolder
	modeReplanInput
	modeReplanConfirm
)

// Options configures a TUI session.
type Options struct {
	StartMode     StartMode
	NeedsSetup    bool
	ConfigPath    string
	Config        *config.Config
	NewProvider   func(cfg *config.Config) llm.Provider
	ListModels    func(ctx context.Context, providerID, baseURL, apiKey string) ([]llm.ModelInfo, error)
	TargetPath    string
	ScanOpts      scanner.Options
	PlanOpts      planner.Options
	Prompt        string
	Provider      llm.Provider
	EndpointLabel string
	Store         *history.Store
}

// Async tea.Msg payloads.
type scanDoneMsg struct {
	res *scanner.ScanResult
	err error
}

type planDoneMsg struct {
	resp      *llm.PlanResponse
	isRefine  bool
	usedInput string
	err       error
}

type applyDoneMsg struct {
	tx  *history.Transaction
	err error
}

type treeRow struct {
	isFolder bool
	dir      string
	opID     string
}

// Model implements tea.Model for tame's split-pane TUI.
type Model struct {
	opts   Options
	theme  theme
	state  State
	width  int
	height int

	spinner spinner.Model
	input   textinput.Model

	scan             *scanner.ScanResult
	plans            []*planner.Plan
	activePlanIdx    int
	plan             *planner.Plan
	tx               *history.Transaction
	estimatedTokens  int
	refineEstTokens  int
	pendingRefineStr string
	editingPreflight bool
	errMsg           string
	statusMsg        string
	statusIsErr      bool

	// Launcher / onboarding state
	cfg              *config.Config
	launchedFromHome bool
	homeCursor       int
	homeNotice       string
	logoFrame        int
	setup            setupState
	picker           folderPickerState
	histView         historyViewState

	// Review pane state
	focus           paneFocus
	mode            reviewMode
	collapsedByPlan map[int]map[string]bool
	collapsed       map[string]bool
	afterRows       []treeRow
	afterCursor   int
	afterOffset   int
	beforeCursor  int
	beforeOffset  int
	editOpID      string
	editOldDir    string
	editLiveErr   string
	editLiveDest  string
	planningLabel string
}

// NewModel initializes a TUI Model according to opts.StartMode and opts.NeedsSetup.
func NewModel(opts Options) Model {
	sp := spinner.New()
	sp.Spinner = spinner.Dot

	ti := textinput.New()
	ti.CharLimit = 256
	ti.Width = 52

	m := Model{
		opts:          opts,
		cfg:           opts.Config,
		theme:         defaultTheme(),
		state:         StateScanning,
		width:         110,
		height:        30,
		spinner:         sp,
		input:           ti,
		focus:           paneBefore,
		mode:            modeNormal,
		collapsedByPlan: make(map[int]map[string]bool),
		collapsed:       make(map[string]bool),
		planningLabel:   "Analyzing filenames and building 3 organization strategies...",
	}

	if opts.NeedsSetup {
		resume := ""
		if opts.StartMode == StartScan {
			resume = opts.TargetPath
		}
		m.enterSetup(false, resume)
	} else if opts.StartMode == StartHome {
		m.state = StateHome
		m.launchedFromHome = true
	}

	return m
}

// Run launches the interactive Bubble Tea program on the alt screen.
func Run(opts Options) (Model, error) {
	p := tea.NewProgram(NewModel(opts), tea.WithAltScreen())
	finalModel, err := p.Run()
	if err != nil {
		return Model{}, err
	}
	if m, ok := finalModel.(Model); ok {
		return m, nil
	}
	return Model{}, nil
}

func (m Model) Init() tea.Cmd {
	switch m.state {
	case StateScanning:
		return tea.Batch(m.spinner.Tick, m.scanCmd())
	case StateHome, StateSetup:
		return logoTickCmd()
	default:
		return nil
	}
}

func (m Model) scanCmd() tea.Cmd {
	target := m.opts.TargetPath
	scanOpts := m.opts.ScanOpts
	return func() tea.Msg {
		res, err := scanner.Scan(target, scanOpts)
		return scanDoneMsg{res: res, err: err}
	}
}

func (m Model) planCmd(prompt string, isRefine bool) tea.Cmd {
	req := llm.PlanRequest{
		Scan:        m.scan,
		Prompt:      prompt,
		AllowRename: m.opts.PlanOpts.AllowRename,
	}
	if isRefine {
		req.CurrentPlan = m.plan
	}
	provider := m.opts.Provider
	return func() tea.Msg {
		resp, err := provider.Plan(context.Background(), req)
		return planDoneMsg{resp: resp, isRefine: isRefine, usedInput: prompt, err: err}
	}
}

func (m Model) applyCmd() tea.Cmd {
	plan := m.plan
	store := m.opts.Store
	meta := executor.ApplyMeta{
		Prompt: m.opts.Prompt,
		Model:  m.opts.Provider.ModelName(),
	}
	return func() tea.Msg {
		tx, err := executor.Apply(context.Background(), plan, store, meta, nil)
		return applyDoneMsg{tx: tx, err: err}
	}
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if m.width > 16 {
			m.input.Width = min(72, m.width-16)
		}
		return m, nil

	case discoveredModelsMsg:
		return m.handleDiscoveredModels(msg)

	case logoTickMsg:
		if m.state == StateHome || m.state == StateSetup {
			m.logoFrame++
			return m, logoTickCmd()
		}
		return m, nil

	case spinner.TickMsg:
		if m.state == StateScanning || m.state == StatePlanning || m.state == StateApplying || (m.state == StateSetup && m.setup.loadingModels) {
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			return m, cmd
		}
		return m, nil

	case scanDoneMsg:
		if msg.err != nil {
			m.state = StateError
			m.errMsg = msg.err.Error()
			return m, nil
		}
		m.scan = msg.res
		if len(m.scan.Entries) == 0 {
			m.state = StateDone
			m.statusMsg = "No eligible files found to organize."
			return m, nil
		}
		m.estimatedTokens = m.opts.Provider.EstimateTokens(llm.PlanRequest{
			Scan:        m.scan,
			Prompt:      m.opts.Prompt,
			AllowRename: m.opts.PlanOpts.AllowRename,
		})
		m.state = StatePreflight
		return m, nil

	case planDoneMsg:
		if msg.err != nil {
			if msg.isRefine && m.plan != nil {
				// Return gracefully to review screen on refinement failure.
				m.state = StateReview
				m.mode = modeNormal
				m.statusMsg = fmt.Sprintf("Re-plan failed: %v", msg.err)
				m.statusIsErr = true
				return m, nil
			}
			m.state = StateError
			m.errMsg = msg.err.Error()
			return m, nil
		}

		if msg.isRefine && m.plan != nil {
			refinedOps := msg.resp.Operations
			refinedSummary := msg.resp.Summary
			if len(msg.resp.Options) > 0 {
				refinedOps = msg.resp.Options[0].Operations
				refinedSummary = msg.resp.Options[0].Summary
			}
			merged := planner.MergeRefinedPlan(m.plan, refinedSummary, msg.usedInput, refinedOps, m.scan, m.opts.PlanOpts)
			m.plan = merged
			if m.activePlanIdx >= 0 && m.activePlanIdx < len(m.plans) {
				m.plans[m.activePlanIdx] = merged
			}
			m.statusMsg = fmt.Sprintf("Refined option %d/%d (%s); manual edits & toggles preserved.", m.activePlanIdx+1, max(1, len(m.plans)), merged.Title)
			m.statusIsErr = false
		} else {
			inputs := make([]planner.PlanInput, 0, len(msg.resp.Options))
			if len(msg.resp.Options) > 0 {
				for _, opt := range msg.resp.Options {
					inputs = append(inputs, planner.PlanInput{
						Title:      opt.Title,
						Summary:    opt.Summary,
						Operations: opt.Operations,
					})
				}
			} else {
				inputs = append(inputs, planner.PlanInput{
					Title:      "Suggested",
					Summary:    msg.resp.Summary,
					Operations: msg.resp.Operations,
				})
			}
			m.plans = planner.BuildPlans(m.scan, msg.usedInput, inputs, m.opts.PlanOpts)
			m.activePlanIdx = 0
			m.plan = m.plans[0]
			m.collapsedByPlan = map[int]map[string]bool{0: {}}
			m.collapsed = m.collapsedByPlan[0]
			m.statusMsg = ""
			m.statusIsErr = false
		}

		m.state = StateReview
		m.mode = modeNormal
		m.rebuildAfterRows()
		if !msg.isRefine {
			m.focus = paneBefore
			m.beforeCursor = 0
			m.beforeOffset = 0
			m.afterCursor = 0
			m.afterOffset = 0
			m.syncAfterFromBefore()
		} else {
			m.syncBeforeFromAfter()
		}
		m.adjustScroll()
		return m, nil

	case applyDoneMsg:
		m.tx = msg.tx
		if msg.err != nil {
			m.state = StateError
			if msg.tx != nil && len(msg.tx.Moves) > 0 {
				m.errMsg = fmt.Sprintf("%v\nPartial changes recorded. Roll back with: tame undo %s", msg.err, msg.tx.ID)
			} else {
				m.errMsg = msg.err.Error()
			}
			return m, nil
		}
		m.state = StateDone
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	return m, nil
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	if key == "ctrl+c" {
		return m, tea.Quit
	}

	switch m.state {
	case StateSetup:
		return m.handleSetupKey(msg)
	case StateHome:
		return m.handleHomeKey(msg)
	case StateFolderPicker:
		return m.handleFolderPickerKey(msg)
	case StateHistory:
		return m.handleHistoryKey(msg)
	case StatePreflight:
		return m.handlePreflightKey(msg)
	case StateReview:
		return m.handleReviewKey(msg)
	case StateDone, StateError:
		if key == "b" || (key == "esc" && m.launchedFromHome) {
			if m.launchedFromHome {
				m.resetToHome()
				return m, logoTickCmd()
			}
		}
		if key == "q" || key == "enter" || key == "esc" {
			if m.launchedFromHome && key == "enter" {
				m.resetToHome()
				return m, logoTickCmd()
			}
			return m, tea.Quit
		}
	case StateScanning, StatePlanning:
		if key == "q" {
			return m, tea.Quit
		}
	}

	return m, nil
}

func (m Model) handlePreflightKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.editingPreflight {
		switch msg.String() {
		case "esc":
			m.editingPreflight = false
			m.input.Blur()
			return m, nil
		case "enter":
			m.opts.Prompt = strings.TrimSpace(m.input.Value())
			m.editingPreflight = false
			m.input.Blur()
			m.estimatedTokens = m.opts.Provider.EstimateTokens(llm.PlanRequest{
				Scan:        m.scan,
				Prompt:      m.opts.Prompt,
				AllowRename: m.opts.PlanOpts.AllowRename,
			})
			return m, nil
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			return m, cmd
		}
	}

	switch msg.String() {
	case "q":
		return m, tea.Quit
	case "esc":
		if m.launchedFromHome {
			m.resetToHome()
			return m, logoTickCmd()
		}
		return m, tea.Quit
	case "p":
		m.editingPreflight = true
		m.input.Placeholder = "e.g. group by project and year"
		m.input.SetValue(m.opts.Prompt)
		m.input.Focus()
		return m, textinput.Blink
	case "enter":
		m.state = StatePlanning
		m.planningLabel = "Analyzing metadata and proposing directory layout..."
		return m, tea.Batch(m.spinner.Tick, m.planCmd(m.opts.Prompt, false))
	}
	return m, nil
}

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
			return m, logoTickCmd()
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
			m.syncAfterFromBefore()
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
				m.input.SetValue(row.dir)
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
			m.input.SetValue(op.To)
		} else {
			m.input.Placeholder = "destination folder (e.g. finance/2026)"
			d := planner.DestDir(op.To)
			if d == "." {
				m.input.SetValue("")
			} else {
				m.input.SetValue(d)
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
		m.statusMsg = fmt.Sprintf("Renamed folder %s/ → %s/ (locked against re-plan).", m.editOldDir, newDir)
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
		m.state = StatePlanning
		m.mode = modeNormal
		m.planningLabel = "Refining plan with your instruction..."
		return m, tea.Batch(m.spinner.Tick, m.planCmd(m.pendingRefineStr, true))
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

func (m *Model) rebuildAfterRows() {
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
		m.collapsed[d] = false
		m.rebuildAfterRows()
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
	for i := range m.plan.Operations {
		if m.plan.Operations[i].From == rel {
			return &m.plan.Operations[i]
		}
	}
	return nil
}

// View renders the active TUI screen.
func (m Model) View() string {
	switch m.state {
	case StateSetup:
		return m.viewSetup()
	case StateHome:
		return m.viewHome()
	case StateFolderPicker:
		return m.viewFolderPicker()
	case StateHistory:
		return m.viewHistory()
	case StateScanning:
		return fmt.Sprintf("\n  %s Scanning %s...\n", m.spinner.View(), m.opts.TargetPath)
	case StatePreflight:
		return m.viewPreflight()
	case StatePlanning, StateApplying:
		return fmt.Sprintf("\n  %s %s\n", m.spinner.View(), m.planningLabel)
	case StateReview:
		return m.viewReview()
	case StateDone:
		return m.viewDone()
	case StateError:
		return m.viewError()
	default:
		return ""
	}
}

func (m *Model) resetToHome() {
	m.scan = nil
	m.plans = nil
	m.activePlanIdx = 0
	m.plan = nil
	m.tx = nil
	m.errMsg = ""
	m.statusMsg = ""
	m.statusIsErr = false
	m.mode = modeNormal
	m.state = StateHome
}

func (m Model) viewPreflight() string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString("  " + m.theme.title.Render("tame") + " " + m.theme.meta.Render(m.scan.Root) + "\n\n")

	lines := []string{
		fmt.Sprintf("Files to analyze : %d eligible (%d skipped/protected)", len(m.scan.Entries), len(m.scan.Skipped)),
		fmt.Sprintf("Existing folders : %d top-level folders available to reuse", len(m.scan.ExistingDirs)),
		fmt.Sprintf("Provider / Model : %s", m.opts.EndpointLabel),
		fmt.Sprintf("Privacy mode     : metadata only (file contents are never read or sent)"),
		fmt.Sprintf("Estimated tokens : ~%d tokens", m.estimatedTokens),
	}
	if m.opts.Prompt != "" {
		lines = append(lines, fmt.Sprintf("Instruction      : %q", m.opts.Prompt))
	} else {
		lines = append(lines, "Instruction      : (auto semantic grouping)")
	}

	box := m.theme.activeBorder.Width(min(78, max(50, m.width-4))).Render(strings.Join(lines, "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")

	if m.editingPreflight {
		b.WriteString("  Instruction: " + m.input.View() + "\n")
		b.WriteString("  " + m.theme.helpBar.Render("[enter] save instruction   [esc] cancel") + "\n")
	} else {
		backHint := "[q] quit"
		if m.launchedFromHome {
			backHint = "[esc] back to menu   [q] quit"
		}
		b.WriteString("  " + m.theme.helpBar.Render("[enter] generate plan   [p] edit instruction   "+backHint) + "\n")
	}
	return b.String()
}

func (m Model) viewReview() string {
	var b strings.Builder
	stagedValid, stagedBlocked, totalActionable := m.plan.Stats()

	header := fmt.Sprintf("  %s %s  ·  %d files  ·  %s  ·  %d/%d staged",
		m.theme.title.Render("tame"),
		m.theme.meta.Render(m.scan.Root),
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
			eb.WriteString("\n" + m.theme.dimText.Render("→ "+m.editLiveDest))
		}
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(m.theme.inputBox.Width(max(44, m.width-6)).Render(eb.String())) + "\n")

	case modeEditFolder:
		var eb strings.Builder
		eb.WriteString(m.theme.paneTitle.Render(fmt.Sprintf("Rename folder %s/ →", m.editOldDir)) + " " + m.input.View())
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

	help := "[↑/↓] move  [space] toggle  [e] edit dest  [r] re-plan  [c] fold  [a] all  [tab] pane  [enter] apply  [q] quit"
	if len(m.plans) > 1 {
		help = fmt.Sprintf("[←/→] plan (%d/%d)  [↑/↓] move  [space] toggle  [e] edit  [r] re-plan  [c] fold  [tab] pane  [enter] apply  [q] quit", m.activePlanIdx+1, len(m.plans))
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

			// prefix (2) + "  " (2) + check (3) + " " (1) = 8 columns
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

func (m Model) viewDone() string {
	var b strings.Builder
	b.WriteString("\n")
	exitHint := "[enter/q] exit"
	if m.launchedFromHome {
		exitHint = "[enter/esc] back to menu   [q] quit"
	}
	if m.tx == nil {
		b.WriteString("  " + m.theme.statusOK.Render("Done") + " · " + m.statusMsg + "\n\n")
		b.WriteString("  " + m.theme.helpBar.Render(exitHint) + "\n")
		return b.String()
	}

	lines := []string{
		m.theme.statusOK.Render(fmt.Sprintf("✓ Organized %d file(s)", len(m.tx.Moves))),
		fmt.Sprintf("Created directories : %d", len(m.tx.CreatedDirs)),
		fmt.Sprintf("Transaction ID      : %s", m.tx.ID),
		"",
		m.theme.paneTitle.Render("Undo anytime: ") + fmt.Sprintf("tame undo %s", m.tx.ID),
	}
	box := m.theme.activeBorder.Width(min(74, max(48, m.width-4))).Render(strings.Join(lines, "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")
	b.WriteString("  " + m.theme.helpBar.Render(exitHint) + "\n")
	return b.String()
}

func (m Model) viewError() string {
	var b strings.Builder
	b.WriteString("\n")
	box := m.theme.dimBorder.Width(min(74, max(48, m.width-4))).Render(
		m.theme.statusErr.Render("Error") + "\n\n" + m.errMsg,
	)
	exitHint := "[enter/q] exit"
	if m.launchedFromHome {
		exitHint = "[enter/esc] back to menu   [q] quit"
	}
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")
	b.WriteString("  " + m.theme.helpBar.Render(exitHint) + "\n")
	return b.String()
}

// State returns the current TUI state (exported for testing).
func (m Model) State() State {
	return m.state
}

// Transaction returns the completed transaction if applied.
func (m Model) Transaction() *history.Transaction {
	return m.tx
}
