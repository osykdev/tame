package tui

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/osykdev/tame/internal/config"
	"github.com/osykdev/tame/internal/executor"
	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/llm"
	"github.com/osykdev/tame/internal/peek"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"github.com/osykdev/tame/internal/updater"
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
	modeSearch
	modeApplyConfirm
	modeHelp
)

// Options configures a TUI session.
type Options struct {
	StartMode     StartMode
	NeedsSetup    bool
	Version       string
	ConfigPath    string
	Config        *config.Config
	NewProvider   func(cfg *config.Config) llm.Provider
	ListModels    func(ctx context.Context, providerID, baseURL, apiKey string) ([]llm.ModelInfo, error)
	CheckUpdate   func(ctx context.Context, bypassCache bool) (*updater.CheckResult, error)
	TargetPath         string
	ScanOpts           scanner.Options
	PlanOpts           planner.Options
	DeepPeek           bool
	IgnoreExistingDirs bool
	Prompt             string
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
	reqID     int
	resp      *llm.PlanResponse
	isRefine  bool
	usedInput string
	err       error
}

type planElapsedTickMsg struct {
	reqID int
}

type planProgressMsg struct {
	reqID    int
	progress llm.PlanProgress
}

type applyDoneMsg struct {
	tx  *history.Transaction
	err error
}

type applyProgressMsg struct {
	progress executor.Progress
}

type updateCheckMsg struct {
	res    *updater.CheckResult
	manual bool
}

type treeRow struct {
	isFolder bool
	dir      string
	label    string
	depth    int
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
	opaqueCount      int
	opaqueSamples    []string
	deepPeek         bool
	deepHints        map[string]string
	reuseExisting    bool
	existingDirSet   map[string]bool
	plans            []*planner.Plan
	activePlanIdx    int
	plan             *planner.Plan
	tx               *history.Transaction
	doneUndone       bool
	estimatedTokens  int
	refineEstTokens  int
	pendingRefineStr string
	editingPreflight bool
	errMsg           string
	statusMsg        string
	statusIsErr      bool

	// Active LLM planning cancellation, progress streaming & elapsed timer
	planReqID       int
	planCancel      context.CancelFunc
	planProgressCh  chan llm.PlanProgress
	applyProgressCh chan executor.Progress
	planIsRefine    bool
	planStartedAt   time.Time
	planElapsed     int
	planStage       string
	planPercent     int
	applyCompleted  int
	applyTotal      int

	// Launcher / onboarding state
	cfg              *config.Config
	launchedFromHome bool
	homeCursor       int
	homeNotice       string
	lastRunSummary   string
	undoableCount    int
	updateInfo       *updater.CheckResult
	wantUpdate       bool
	logoFrame        int
	logoTickID       int
	setup            setupState
	picker           folderPickerState
	histView         historyViewState

	// Review pane state
	focus           paneFocus
	mode            reviewMode
	collapsedByPlan map[int]map[string]bool
	collapsed       map[string]bool
	savedRenameBase map[string]string // op.ID -> previous renamed basename for reversible [x] toggle
	searchQuery     string
	renamedOnly     bool
	filteredMatches int
	opByID          map[string]*planner.Operation
	opByFrom        map[string]*planner.Operation
	sizeByRel       map[string]int64
	folderCounts    map[string]int
	folderStaged    map[string]int
	folderRenamed   map[string]int
	folderBytes     map[string]int64
	afterRows       []treeRow
	afterCursor     int
	afterOffset     int
	beforeCursor    int
	beforeOffset    int
	editOpID        string
	editOldDir      string
	editLiveErr     string
	editLiveDest    string
	planningLabel   string
	applyConfirmCnt int
	applyConfirmRen int
}

// NewModel initializes a TUI Model according to opts.StartMode and opts.NeedsSetup.
func NewModel(opts Options) Model {
	sp := spinner.New()
	sp.Spinner = spinner.Dot

	ti := textinput.New()
	ti.CharLimit = 256
	ti.Width = 52

	m := Model{
		opts:            opts,
		cfg:             opts.Config,
		theme:           defaultTheme(),
		state:           StateScanning,
		width:           110,
		height:          30,
		spinner:         sp,
		input:           ti,
		focus:           paneAfter,
		mode:            modeNormal,
		deepPeek:        opts.DeepPeek,
		reuseExisting:   !opts.IgnoreExistingDirs,
		collapsedByPlan: make(map[int]map[string]bool),
		collapsed:       make(map[string]bool),
		savedRenameBase: make(map[string]string),
		planningLabel:   "Analyzing filenames and building 3 organization strategies...",
	}

	if opts.NeedsSetup {
		resume := ""
		if opts.StartMode == StartScan {
			resume = opts.TargetPath
		}
		m.enterSetup(false, resume)
		m.logoTickID = 1
	} else if opts.StartMode == StartHome {
		m.state = StateHome
		m.launchedFromHome = true
		m.logoTickID = 1
		m.refreshHomeSummary()
	}

	return m
}

// Run launches the interactive Bubble Tea program on the alt screen with mouse support.
func Run(opts Options) (Model, error) {
	p := tea.NewProgram(NewModel(opts), tea.WithAltScreen(), tea.WithMouseCellMotion())
	finalModel, err := p.Run()
	if err != nil {
		return Model{}, err
	}
	if m, ok := finalModel.(Model); ok {
		return m, nil
	}
	return Model{}, nil
}

func (m *Model) startLogoTick() tea.Cmd {
	m.logoTickID++
	return logoTickCmd(m.logoTickID)
}

func (m Model) Init() tea.Cmd {
	switch m.state {
	case StateScanning:
		return tea.Batch(m.spinner.Tick, m.scanCmd())
	case StateHome:
		if m.opts.CheckUpdate != nil {
			return tea.Batch(logoTickCmd(m.logoTickID), m.checkUpdateCmd(false))
		}
		return logoTickCmd(m.logoTickID)
	case StateSetup:
		return logoTickCmd(m.logoTickID)
	default:
		return nil
	}
}

func (m Model) checkUpdateCmd(manual bool) tea.Cmd {
	fn := m.opts.CheckUpdate
	if fn == nil {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		res, err := fn(ctx, manual)
		if err != nil {
			return updateCheckMsg{res: nil, manual: manual}
		}
		return updateCheckMsg{res: res, manual: manual}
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

func planElapsedTickCmd(reqID int) tea.Cmd {
	return tea.Tick(time.Second, func(_ time.Time) tea.Msg {
		return planElapsedTickMsg{reqID: reqID}
	})
}

func waitPlanProgressCmd(reqID int, ch <-chan llm.PlanProgress) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		p, ok := <-ch
		if !ok {
			return nil
		}
		return planProgressMsg{reqID: reqID, progress: p}
	}
}

func (m *Model) startPlanning(prompt string, isRefine bool, label string) tea.Cmd {
	if m.planCancel != nil {
		m.planCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	progressCh := make(chan llm.PlanProgress, 32)
	m.planReqID++
	reqID := m.planReqID
	m.planCancel = cancel
	m.planProgressCh = progressCh
	m.planIsRefine = isRefine
	m.planStartedAt = time.Now()
	m.planElapsed = 0
	m.planStage = "taxonomy"
	m.planPercent = 12
	m.state = StatePlanning
	m.planningLabel = label

	return tea.Batch(
		m.spinner.Tick,
		planElapsedTickCmd(reqID),
		waitPlanProgressCmd(reqID, progressCh),
		m.planCmdWithContext(ctx, reqID, prompt, isRefine, progressCh),
	)
}

func (m Model) planCmd(prompt string, isRefine bool) tea.Cmd {
	return m.planCmdWithContext(context.Background(), m.planReqID, prompt, isRefine, nil)
}

func (m Model) activeDeepHints() map[string]string {
	if !m.deepPeek {
		return nil
	}
	return m.deepHints
}

func (m Model) loadStyleMemory() []string {
	if m.opts.Store == nil {
		return nil
	}
	txs, err := m.opts.Store.List(10)
	if err != nil || len(txs) == 0 {
		return nil
	}
	return llm.BuildStyleMemory(txs, llm.DefaultMaxStyleMemory)
}

func (m *Model) refreshPreflightEstimate() {
	if m.scan == nil || m.opts.Provider == nil {
		return
	}
	if m.deepPeek && m.deepHints == nil {
		m.deepHints = peek.ExtractBatch(m.scan)
	}
	m.estimatedTokens = m.opts.Provider.EstimateTokens(llm.PlanRequest{
		Scan:               m.scan,
		Prompt:             m.opts.Prompt,
		AllowRename:        m.opts.PlanOpts.AllowRename,
		SmartRename:        m.opts.PlanOpts.SmartRename,
		IgnoreExistingDirs: !m.reuseExisting,
		DeepHints:          m.activeDeepHints(),
		StyleMemory:        m.loadStyleMemory(),
	})
}

func (m Model) planCmdWithContext(ctx context.Context, reqID int, prompt string, isRefine bool, progressCh chan llm.PlanProgress) tea.Cmd {
	req := llm.PlanRequest{
		Scan:               m.scan,
		Prompt:             prompt,
		AllowRename:        m.opts.PlanOpts.AllowRename,
		SmartRename:        m.opts.PlanOpts.SmartRename,
		IgnoreExistingDirs: !m.reuseExisting,
		DeepHints:          m.activeDeepHints(),
		StyleMemory:        m.loadStyleMemory(),
	}
	if isRefine {
		req.CurrentPlan = m.plan
	}
	if progressCh != nil {
		req.OnProgress = func(p llm.PlanProgress) {
			select {
			case progressCh <- p:
			default:
			}
		}
	}
	provider := m.opts.Provider
	return func() tea.Msg {
		if progressCh != nil {
			defer close(progressCh)
		}
		resp, err := provider.Plan(ctx, req)
		return planDoneMsg{reqID: reqID, resp: resp, isRefine: isRefine, usedInput: prompt, err: err}
	}
}

func waitApplyProgressCmd(ch <-chan executor.Progress) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		p, ok := <-ch
		if !ok {
			return nil
		}
		return applyProgressMsg{progress: p}
	}
}

func (m *Model) startApplying(stagedValid int) tea.Cmd {
	ch := make(chan executor.Progress, 64)
	m.applyProgressCh = ch
	m.applyCompleted = 0
	m.applyTotal = stagedValid
	m.state = StateApplying
	m.planningLabel = fmt.Sprintf("Applying 0/%d moves…", stagedValid)
	return tea.Batch(
		m.spinner.Tick,
		waitApplyProgressCmd(ch),
		m.applyCmdWithProgress(ch),
	)
}

func (m Model) applyCmd() tea.Cmd {
	return m.applyCmdWithProgress(nil)
}

func (m Model) applyCmdWithProgress(ch chan executor.Progress) tea.Cmd {
	plan := m.plan
	store := m.opts.Store
	meta := executor.ApplyMeta{
		Prompt: m.opts.Prompt,
		Model:  m.opts.Provider.ModelName(),
	}
	var onProgress func(executor.Progress)
	if ch != nil {
		onProgress = func(p executor.Progress) {
			select {
			case ch <- p:
			default:
			}
		}
	}
	return func() tea.Msg {
		if ch != nil {
			defer close(ch)
		}
		tx, err := executor.Apply(context.Background(), plan, store, meta, onProgress)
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

	case updateCheckMsg:
		if msg.res != nil {
			m.updateInfo = msg.res
			if msg.manual {
				if msg.res.UpdateAvailable {
					m.wantUpdate = true
					return m, tea.Quit
				}
				ver := msg.res.CurrentVersion
				if ver == "" {
					ver = m.opts.Version
				}
				m.homeNotice = fmt.Sprintf("✓ tame %s is already up to date.", ver)
			}
		} else if msg.manual {
			m.homeNotice = "Could not check for updates right now (offline or unreachable)."
		}
		return m, nil

	case logoTickMsg:
		if msg.id == m.logoTickID && (m.state == StateHome || m.state == StateSetup) {
			m.logoFrame++
			return m, logoTickCmd(msg.id)
		}
		return m, nil

	case planElapsedTickMsg:
		if m.state == StatePlanning && msg.reqID == m.planReqID {
			m.planElapsed = int(time.Since(m.planStartedAt).Seconds())
			if m.planElapsed < 1 {
				m.planElapsed = 1
			}
			return m, planElapsedTickCmd(msg.reqID)
		}
		return m, nil

	case planProgressMsg:
		if m.state == StatePlanning && msg.reqID == m.planReqID {
			if msg.progress.Message != "" {
				m.planningLabel = msg.progress.Message
			}
			if msg.progress.Stage != "" {
				m.planStage = msg.progress.Stage
			}
			switch msg.progress.Stage {
			case "taxonomy":
				if m.planPercent < 20 {
					m.planPercent = 20
				}
			case "classify":
				if msg.progress.TotalUniqueFiles > 0 {
					pct := 25 + (msg.progress.ClassifiedFiles*65)/msg.progress.TotalUniqueFiles
					if pct > 90 {
						pct = 90
					}
					if pct > m.planPercent {
						m.planPercent = pct
					}
				} else if m.planPercent < 55 {
					m.planPercent = 55
				}
			case "audit":
				if m.planPercent < 93 {
					m.planPercent = 93
				}
			}
			return m, waitPlanProgressCmd(msg.reqID, m.planProgressCh)
		}
		return m, nil

	case applyProgressMsg:
		if m.state == StateApplying {
			m.applyCompleted = msg.progress.Completed
			if msg.progress.Total > 0 {
				m.applyTotal = msg.progress.Total
			}
			m.planningLabel = fmt.Sprintf("Applying %d/%d moves…", msg.progress.Completed, msg.progress.Total)
			return m, waitApplyProgressCmd(m.applyProgressCh)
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
		m.opaqueCount = peek.CountOpaqueFiles(m.scan)
		m.opaqueSamples = peek.SampleOpaqueFilenames(m.scan, 3)
		m.deepHints = nil
		m.rebuildExistingDirSet()
		m.refreshPreflightEstimate()
		m.state = StatePreflight
		return m, nil

	case planDoneMsg:
		// Ignore stale responses from cancelled planning requests.
		if msg.reqID != m.planReqID {
			return m, nil
		}
		m.planCancel = nil
		if msg.err != nil {
			if msg.isRefine && m.plan != nil {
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
						Warnings:   opt.Warnings,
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
			m.collapsedByPlan = make(map[int]map[string]bool, len(m.plans))
			defaultCollapse := len(m.plan.Operations) > largePlanAutoCollapseThreshold
			for i, p := range m.plans {
				cm := make(map[string]bool)
				if defaultCollapse {
					// Keep depth-1 parent folders that have child subfolders EXPANDED by default
					// so 2-depth trees (e.g. Nested Tree, Match Existing) reveal their full structure immediately!
					for _, d := range leafTreeDirs(p) {
						cm[d] = true
					}
				}
				m.collapsedByPlan[i] = cm
			}
			m.collapsed = m.collapsedByPlan[0]
			m.savedRenameBase = make(map[string]string)
			m.searchQuery = ""
			m.renamedOnly = false
			m.statusMsg = ""
			m.statusIsErr = false
		}

		m.state = StateReview
		m.mode = modeNormal
		m.rebuildAfterRows()
		if !msg.isRefine {
			m.focus = paneAfter
			m.beforeCursor = 0
			m.beforeOffset = 0
			m.afterCursor = 0
			m.afterOffset = 0
			m.syncBeforeFromAfter()
		} else {
			m.syncBeforeFromAfter()
		}
		m.adjustScroll()
		return m, nil

	case applyDoneMsg:
		m.tx = msg.tx
		m.doneUndone = false
		m.statusMsg = ""
		m.statusIsErr = false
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

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	return m, nil
}

func (m Model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	switch m.state {
	case StateReview:
		return m.handleReviewMouse(msg)
	case StateHome:
		if msg.Button == tea.MouseButtonWheelUp && m.homeCursor > 0 {
			m.homeCursor--
		} else if msg.Button == tea.MouseButtonWheelDown {
			if items := m.homeMenuItems(); m.homeCursor < len(items)-1 {
				m.homeCursor++
			}
		}
		return m, nil
	case StateFolderPicker:
		if !m.picker.typingPath {
			if msg.Button == tea.MouseButtonWheelUp {
				return m.handleFolderPickerKey(tea.KeyMsg{Type: tea.KeyUp})
			} else if msg.Button == tea.MouseButtonWheelDown {
				return m.handleFolderPickerKey(tea.KeyMsg{Type: tea.KeyDown})
			}
		}
		return m, nil
	case StateHistory:
		if !m.histView.filtering {
			if msg.Button == tea.MouseButtonWheelUp {
				return m.handleHistoryKey(tea.KeyMsg{Type: tea.KeyUp})
			} else if msg.Button == tea.MouseButtonWheelDown {
				return m.handleHistoryKey(tea.KeyMsg{Type: tea.KeyDown})
			}
		}
		return m, nil
	}
	return m, nil
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	if key == "ctrl+c" {
		if m.planCancel != nil {
			m.planCancel()
		}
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
	case StateDone:
		if key == "u" && m.tx != nil && !m.doneUndone && m.opts.Store != nil {
			if err := executor.ExecuteUndo(m.tx, m.opts.Store, false); err != nil {
				m.statusMsg = fmt.Sprintf("Undo failed: %v", err)
				m.statusIsErr = true
			} else {
				m.doneUndone = true
				m.statusMsg = fmt.Sprintf("✓ Reverted %d file(s) from transaction %s", len(m.tx.Moves), m.tx.ID)
				m.statusIsErr = false
			}
			return m, nil
		}
		if key == "b" || (key == "esc" && m.launchedFromHome) {
			if m.launchedFromHome {
				m.resetToHome()
				return m, m.startLogoTick()
			}
		}
		if key == "q" || key == "enter" || key == "esc" {
			if m.launchedFromHome && key == "enter" {
				m.resetToHome()
				return m, m.startLogoTick()
			}
			return m, tea.Quit
		}
	case StateError:
		if key == "b" || (key == "esc" && m.launchedFromHome) {
			if m.launchedFromHome {
				m.resetToHome()
				return m, m.startLogoTick()
			}
		}
		if key == "q" || key == "enter" || key == "esc" {
			if m.launchedFromHome && key == "enter" {
				m.resetToHome()
				return m, m.startLogoTick()
			}
			return m, tea.Quit
		}
	case StateScanning:
		if key == "q" {
			return m, tea.Quit
		}
	case StatePlanning:
		if key == "esc" {
			if m.planCancel != nil {
				m.planCancel()
				m.planCancel = nil
			}
			m.planReqID++ // Invalidate any in-flight completion message.
			if m.planIsRefine && m.plan != nil {
				m.state = StateReview
				m.statusMsg = "Re-plan cancelled."
				m.statusIsErr = false
				return m, nil
			}
			m.state = StatePreflight
			return m, nil
		}
		if key == "q" {
			if m.planCancel != nil {
				m.planCancel()
			}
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
			m.refreshPreflightEstimate()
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
			return m, m.startLogoTick()
		}
		return m, tea.Quit
	case "d":
		m.deepPeek = !m.deepPeek
		m.refreshPreflightEstimate()
		return m, nil
	case "n":
		m.opts.PlanOpts.SmartRename = !m.opts.PlanOpts.SmartRename
		if m.opts.PlanOpts.SmartRename && !m.deepPeek && m.opaqueCount > 0 {
			m.deepPeek = true
		}
		m.refreshPreflightEstimate()
		return m, nil
	case "e":
		if m.scan != nil && len(m.scan.ReusableDirProfiles()) > 0 {
			m.reuseExisting = !m.reuseExisting
			m.refreshPreflightEstimate()
		}
		return m, nil
	case "p":
		m.editingPreflight = true
		m.input.Placeholder = "e.g. group by project and year"
		m.input.SetValue(m.opts.Prompt)
		m.input.Focus()
		return m, textinput.Blink
	case "enter":
		label := fmt.Sprintf("Planning with %s…", m.opts.EndpointLabel)
		cmd := m.startPlanning(m.opts.Prompt, false, label)
		return m, cmd
	}
	return m, nil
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
	case StatePlanning:
		return m.viewPlanningCard()
	case StateApplying:
		return m.viewApplyingCard()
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
	if m.planCancel != nil {
		m.planCancel()
		m.planCancel = nil
	}
	m.planReqID++
	m.planProgressCh = nil
	m.scan = nil
	m.opaqueCount = 0
	m.opaqueSamples = nil
	m.deepHints = nil
	m.existingDirSet = nil
	m.plans = nil
	m.activePlanIdx = 0
	m.plan = nil
	m.tx = nil
	m.doneUndone = false
	m.opts.Prompt = ""
	m.editingPreflight = false
	m.collapsedByPlan = make(map[int]map[string]bool)
	m.collapsed = make(map[string]bool)
	m.savedRenameBase = make(map[string]string)
	m.searchQuery = ""
	m.renamedOnly = false
	m.filteredMatches = 0
	m.opByID = nil
	m.opByFrom = nil
	m.sizeByRel = nil
	m.folderCounts = nil
	m.folderStaged = nil
	m.folderRenamed = nil
	m.folderBytes = nil
	m.afterRows = nil
	m.afterCursor = 0
	m.afterOffset = 0
	m.beforeCursor = 0
	m.beforeOffset = 0
	m.errMsg = ""
	m.statusMsg = ""
	m.statusIsErr = false
	m.mode = modeNormal
	m.state = StateHome
	m.refreshHomeSummary()
}

func renderProgressBar(percent int, width int, fillStyle, emptyStyle lipgloss.Style) string {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	if width < 8 {
		width = 8
	}
	filled := (percent * width) / 100
	if percent > 0 && filled == 0 {
		filled = 1
	}
	return fillStyle.Render(strings.Repeat("█", filled)) + emptyStyle.Render(strings.Repeat("░", width-filled))
}

func (m Model) viewPlanningCard() string {
	var b strings.Builder
	b.WriteString("\n")
	rootLabel := ""
	if m.scan != nil {
		rootLabel = displayShortPath(m.scan.Root)
	}
	b.WriteString("  " + m.theme.title.Render("tame") + "  " + m.theme.meta.Render(rootLabel) + "\n\n")

	boxW := min(74, max(50, m.width-4))
	innerW := boxW - 2
	barW := min(36, max(16, innerW-12))

	elapsed := ""
	if m.planElapsed > 0 {
		elapsed = fmt.Sprintf(" (%ds)", m.planElapsed)
	}

	var lines []string
	if m.scan != nil {
		lines = append(lines, m.theme.statusOK.Render("✓")+" "+m.theme.dimText.Render(fmt.Sprintf("Scanned %s files", formatNumber(len(m.scan.Entries)))))
	}
	if m.deepPeek && len(m.deepHints) > 0 {
		lines = append(lines, m.theme.statusOK.Render("✓")+" "+m.theme.dimText.Render(fmt.Sprintf("Peeked %d files locally · PII masked", len(m.deepHints))))
	}
	activeLine := fmt.Sprintf("%s %s%s", m.spinner.View(), truncateStr(m.planningLabel, max(16, innerW-12)), m.theme.dimText.Render(elapsed))
	lines = append(lines, activeLine, "")

	pct := m.planPercent
	if pct < 10 {
		pct = 10
	}
	bar := renderProgressBar(pct, barW, m.theme.paneTitle, m.theme.dimText)
	lines = append(lines, fmt.Sprintf("%s  %s", bar, m.theme.meta.Render(fmt.Sprintf("%3d%%", pct))))

	box := m.theme.activeBorder.Width(boxW).Render(strings.Join(lines, "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")
	b.WriteString("  " + m.theme.helpBar.Render("[esc] cancel    [q] quit") + "\n")
	return b.String()
}

func (m Model) viewApplyingCard() string {
	var b strings.Builder
	b.WriteString("\n")
	rootLabel := ""
	if m.scan != nil {
		rootLabel = displayShortPath(m.scan.Root)
	}
	b.WriteString("  " + m.theme.title.Render("tame") + "  " + m.theme.meta.Render(rootLabel) + "\n\n")

	boxW := min(74, max(50, m.width-4))
	innerW := boxW - 2
	barW := min(36, max(16, innerW-12))

	pct := 0
	if m.applyTotal > 0 {
		pct = (m.applyCompleted * 100) / m.applyTotal
	}
	bar := renderProgressBar(pct, barW, m.theme.statusOK, m.theme.dimText)
	lines := []string{
		fmt.Sprintf("%s %s", m.spinner.View(), truncateStr(m.planningLabel, max(16, innerW-4))),
		"",
		fmt.Sprintf("%s  %s", bar, m.theme.meta.Render(fmt.Sprintf("%3d%%", pct))),
	}

	box := m.theme.activeBorder.Width(boxW).Render(strings.Join(lines, "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n")
	return b.String()
}

func (m Model) viewPreflight() string {
	var b strings.Builder
	b.WriteString("\n")
	b.WriteString("  " + m.theme.title.Render("tame") + "  " + m.theme.meta.Render(displayShortPath(m.scan.Root)) + "\n\n")

	boxW := min(80, max(58, m.width-4))
	innerW := boxW - 2 // Padding(0, 1) consumes 2 columns inside Width(boxW)

	// Line 1: compact high-signal summary strip.
	summaryParts := []string{
		fmt.Sprintf("%s files", formatNumber(len(m.scan.Entries))),
	}
	if len(m.scan.ExistingDirs) == 1 {
		summaryParts = append(summaryParts, "1 existing folder")
	} else if len(m.scan.ExistingDirs) > 1 {
		summaryParts = append(summaryParts, fmt.Sprintf("%d existing folders", len(m.scan.ExistingDirs)))
	}
	summaryParts = append(summaryParts,
		m.opts.EndpointLabel,
		fmt.Sprintf("~%s tokens", formatNumber(m.estimatedTokens)),
	)
	summaryLine := m.theme.folderRow.Render(truncateStr(strings.Join(summaryParts, " · "), innerW))
	divider := m.theme.dimText.Render(strings.Repeat("─", innerW))

	// Helper for aligned interactive option rows: [k] Label         STATE  Detail
	const (
		labelW = 14
		stateW = 5
	)
	detailBudget := max(16, innerW-4-labelW-stateW-2)
	optRow := func(key, label, statePlain string, stateStyled, detailStyled string) string {
		kPart := m.theme.paneTitle.Render("[" + key + "]")
		lPad := max(1, labelW-lipgloss.Width(label))
		sPad := max(1, stateW-lipgloss.Width(statePlain))
		return fmt.Sprintf("%s %s%s%s%s%s", kPart, label, strings.Repeat(" ", lPad), stateStyled, strings.Repeat(" ", sPad), detailStyled)
	}

	// [d] Deep Peek
	var peekStatePlain, peekStateStyled, peekDetail string
	if m.deepPeek {
		peekStatePlain = "ON"
		peekStateStyled = m.theme.statusOK.Render("ON")
		if len(m.deepHints) > 0 {
			peekDetail = truncateStr(fmt.Sprintf("%d peeked locally · PII masked", len(m.deepHints)), detailBudget)
		} else {
			peekDetail = m.theme.dimText.Render(truncateStr("no unreadable files to peek", detailBudget))
		}
	} else {
		peekStatePlain = "OFF"
		peekStateStyled = m.theme.dimText.Render("OFF")
		if m.opaqueCount > 0 {
			note := fmt.Sprintf("%d unreadable files", m.opaqueCount)
			peekDetail = m.theme.dimText.Render("metadata only · ") + m.theme.statusWarn.Render(truncateStr(note, max(8, detailBudget-16)))
		} else {
			peekDetail = m.theme.dimText.Render(truncateStr("metadata only (contents never read)", detailBudget))
		}
	}

	// [n] Smart Rename
	var renStatePlain, renStateStyled, renDetail string
	switch {
	case m.opts.PlanOpts.AllowRename:
		renStatePlain = "ALL"
		renStateStyled = m.theme.statusWarn.Render("ALL")
		renDetail = truncateStr("rename all files (--rename)", detailBudget)
	case m.opts.PlanOpts.SmartRename:
		renStatePlain = "ON"
		renStateStyled = m.theme.statusOK.Render("ON")
		if len(m.opaqueSamples) > 0 {
			maxShow := min(2, len(m.opaqueSamples))
			sample := strings.Join(m.opaqueSamples[:maxShow], ", ")
			if m.opaqueCount > maxShow {
				sample += ", …"
			}
			renDetail = truncateStr(fmt.Sprintf("%d unreadable (%s)", m.opaqueCount, sample), detailBudget)
		} else if m.opaqueCount > 0 {
			renDetail = truncateStr(fmt.Sprintf("%d unreadable filenames only", m.opaqueCount), detailBudget)
		} else {
			renDetail = m.theme.dimText.Render(truncateStr("no unreadable filenames found", detailBudget))
		}
	default:
		renStatePlain = "OFF"
		renStateStyled = m.theme.dimText.Render("OFF")
		renDetail = m.theme.dimText.Render(truncateStr("keep original filenames", detailBudget))
	}

	// [p] Instruction
	var instrStatePlain, instrStateStyled, instrDetail string
	if m.opts.Prompt != "" {
		instrStatePlain = "SET"
		instrStateStyled = m.theme.renameBadge.Render("SET")
		instrDetail = truncateStr(fmt.Sprintf("%q", m.opts.Prompt), detailBudget)
	} else {
		instrStatePlain = "—"
		instrStateStyled = m.theme.dimText.Render("—")
		instrDetail = m.theme.dimText.Render(truncateStr("Auto semantic grouping", detailBudget))
	}

	lines := []string{
		summaryLine,
		divider,
		optRow("d", "Deep Peek", peekStatePlain, peekStateStyled, peekDetail),
		optRow("n", "Smart Rename", renStatePlain, renStateStyled, renDetail),
	}
	if reusable := m.scan.ReusableDirProfiles(); len(reusable) > 0 {
		var exStatePlain, exStateStyled, exDetail string
		if m.reuseExisting {
			exStatePlain = "ON"
			exStateStyled = m.theme.statusOK.Render("ON")
			if m.scan.ExistingConvention != nil {
				exDetail = truncateStr(fmt.Sprintf("reuse %d folders · %s", len(reusable), m.scan.ExistingConvention.Summary), detailBudget)
			} else {
				exDetail = truncateStr(fmt.Sprintf("selectively reuse %d folders (depth 1–2)", len(reusable)), detailBudget)
			}
		} else {
			exStatePlain = "OFF"
			exStateStyled = m.theme.dimText.Render("OFF")
			exDetail = m.theme.dimText.Render(truncateStr("ignore existing · create fresh folders", detailBudget))
		}
		lines = append(lines, optRow("e", "Existing Dirs", exStatePlain, exStateStyled, exDetail))
	}
	lines = append(lines, optRow("p", "Instruction", instrStatePlain, instrStateStyled, instrDetail))

	box := m.theme.activeBorder.Width(boxW).Render(strings.Join(lines, "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")

	if m.editingPreflight {
		b.WriteString("  Instruction: " + m.input.View() + "\n")
		b.WriteString("  " + m.theme.helpBar.Render("[enter] save   [esc] cancel") + "\n")
	} else {
		backHint := "[q] quit"
		if m.launchedFromHome {
			backHint = "[esc] menu    [q] quit"
		}
		b.WriteString("  " + m.theme.helpBar.Render("[enter] organize    "+backHint) + "\n")
	}
	return b.String()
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

	if m.doneUndone {
		lines := []string{
			m.theme.statusOK.Render(fmt.Sprintf("✓ Reverted %d file(s)", len(m.tx.Moves))),
			fmt.Sprintf("Transaction ID      : %s (reverted)", m.tx.ID),
			m.theme.dimText.Render("All files have been restored to their original paths."),
		}
		box := m.theme.activeBorder.Width(min(74, max(48, m.width-4))).Render(strings.Join(lines, "\n"))
		b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n\n")
		b.WriteString("  " + m.theme.helpBar.Render(exitHint) + "\n")
		return b.String()
	}

	renamedCnt := 0
	for _, mv := range m.tx.Moves {
		if displayNFC(path.Base(mv.From)) != displayNFC(path.Base(mv.To)) {
			renamedCnt++
		}
	}

	lines := []string{
		m.theme.statusOK.Render(fmt.Sprintf("✓ Organized %d file(s)", len(m.tx.Moves))),
		fmt.Sprintf("Created directories : %d", len(m.tx.CreatedDirs)),
	}
	if renamedCnt > 0 {
		lines = append(lines, fmt.Sprintf("Renamed files       : %s", m.theme.renameBadge.Render(fmt.Sprintf("%d", renamedCnt))))
	}
	lines = append(lines,
		fmt.Sprintf("Transaction ID      : %s", m.tx.ID),
		"",
		m.theme.paneTitle.Render("Undo anytime: ")+fmt.Sprintf("tame undo %s", m.tx.ID),
	)
	box := m.theme.activeBorder.Width(min(74, max(48, m.width-4))).Render(strings.Join(lines, "\n"))
	b.WriteString(lipgloss.NewStyle().MarginLeft(2).Render(box) + "\n")
	if m.statusMsg != "" {
		st := m.theme.statusOK
		if m.statusIsErr {
			st = m.theme.statusErr
		}
		b.WriteString("\n  " + st.Render(m.statusMsg) + "\n")
	}
	undoHint := ""
	if m.opts.Store != nil {
		undoHint = "[u] undo now   "
	}
	b.WriteString("\n  " + m.theme.helpBar.Render(undoHint+exitHint) + "\n")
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

func (m *Model) rebuildExistingDirSet() {
	m.existingDirSet = make(map[string]bool)
	if m.scan == nil {
		return
	}
	ci := m.opts.PlanOpts.CaseInsensitive
	for _, p := range m.scan.ReusableDirProfiles() {
		m.existingDirSet[planner.NormalizeKey(p.RelPath, ci)] = true
	}
	if len(m.existingDirSet) == 0 {
		for _, d := range m.scan.ExistingDirs {
			m.existingDirSet[planner.NormalizeKey(d, ci)] = true
		}
	}
}

func (m Model) isExistingDir(dir string) bool {
	if dir == "" || dir == "." || len(m.existingDirSet) == 0 {
		return false
	}
	return m.existingDirSet[planner.NormalizeKey(dir, m.opts.PlanOpts.CaseInsensitive)]
}

// State returns the current TUI state (exported for testing).
func (m Model) State() State {
	return m.state
}

// Transaction returns the completed transaction if applied.
func (m Model) Transaction() *history.Transaction {
	return m.tx
}

// WantUpdate reports whether the user pressed U on the home screen to run `tame update`.
func (m Model) WantUpdate() bool {
	return m.wantUpdate
}
