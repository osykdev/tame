package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/osykdev/tame/internal/config"
	"github.com/osykdev/tame/internal/executor"
	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/llm"
	"github.com/osykdev/tame/internal/peek"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"github.com/osykdev/tame/internal/tui"
	"github.com/osykdev/tame/internal/updater"
	"github.com/spf13/cobra"
	"golang.org/x/text/unicode/norm"
)

// Deps allows injecting I/O streams, paths, and providers for testing.
type Deps struct {
	Stdout        io.Writer
	Stderr        io.Writer
	Stdin         io.Reader
	ConfigPath    string
	HistoryDir    string
	Version       string
	NewProvider   func(cfg *config.Config) llm.Provider
	RunTUI        func(opts tui.Options) (tui.Model, error)
	CheckUpdate   func(ctx context.Context, currentVersion string, bypassCache bool) (*updater.CheckResult, error)
	PerformUpdate func(ctx context.Context, currentVersion string, force bool, stdout, stderr io.Writer) (*updater.UpdateOutcome, error)
}

// DefaultDeps returns production runtime dependencies.
func DefaultDeps(version string) Deps {
	if version == "" {
		version = "dev"
	}
	return Deps{
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		Stdin:   os.Stdin,
		Version: version,
		NewProvider: func(cfg *config.Config) llm.Provider {
			return llm.NewOpenAICompatClient(cfg.BaseURL, cfg.Model, cfg.APIKey)
		},
		RunTUI: tui.Run,
		CheckUpdate: func(ctx context.Context, currentVersion string, manual bool) (*updater.CheckResult, error) {
			return updater.CheckForUpdate(ctx, currentVersion, updater.CheckOptions{
				ForceDevCheck: manual,
				IgnoreOptOut:  manual,
			})
		},
		PerformUpdate: func(ctx context.Context, currentVersion string, force bool, stdout, stderr io.Writer) (*updater.UpdateOutcome, error) {
			return updater.PerformUpdate(ctx, currentVersion, updater.UpdateOptions{
				Force:  force,
				Stdout: stdout,
				Stderr: stderr,
			})
		},
	}
}

func (d Deps) resolveConfigPath() (string, error) {
	if d.ConfigPath != "" {
		return d.ConfigPath, nil
	}
	return config.DefaultPath()
}

func (d Deps) resolveHistoryStore() (*history.Store, error) {
	if d.HistoryDir != "" {
		return history.NewStore(d.HistoryDir), nil
	}
	dir, err := history.DefaultDir()
	if err != nil {
		return nil, err
	}
	return history.NewStore(dir), nil
}

// NewRootCmd constructs the Cobra root command for tame.
func NewRootCmd(deps Deps) *cobra.Command {
	var (
		prompt          string
		recursive       bool
		allowRename     bool
		smartRename     bool
		deepPeek        bool
		noReuseExisting bool
		includeHidden   bool
		dryRun          bool
		yes             bool
		jsonOut         bool
		optionIdx       int
		maxFiles        int
		modelOverride   string
		urlOverride     string
	)

	rootCmd := &cobra.Command{
		Use:   "tame [path]",
		Short: "Tame chaotic folders with Git-style safety",
		Long: `tame is a safe, Git-style LLM directory organizer.
It sends only file metadata (never file contents), lets you review and edit
Before/After changes interactively, applies moves atomically, and guarantees undo.`,
		Args:          cobra.MaximumNArgs(1),
		Version:       deps.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			hasExplicitPath := len(args) == 1
			target := "."
			if hasExplicitPath {
				target = args[0]
			}

			cfgPath, err := deps.resolveConfigPath()
			if err != nil {
				return err
			}
			cfg, err := config.Load(cfgPath)
			if err != nil {
				return err
			}
			if urlOverride != "" {
				cfg.BaseURL = urlOverride
			}
			if modelOverride != "" {
				cfg.Model = modelOverride
			}
			if maxFiles > 0 {
				cfg.MaxFiles = maxFiles
			}

			store, err := deps.resolveHistoryStore()
			if err != nil {
				return err
			}

			scanOpts := scanner.Options{
				Recursive:     recursive,
				IncludeHidden: includeHidden,
				MaxFiles:      cfg.MaxFiles,
			}
			planOpts := planner.DefaultOptions()
			planOpts.AllowRename = allowRename
			planOpts.SmartRename = smartRename

			if dryRun || yes {
				if err := cfg.ValidateForPlan(); err != nil {
					return err
				}
				provider := deps.NewProvider(cfg)
				return runHeadless(cmd.Context(), deps, target, prompt, scanOpts, planOpts, deepPeek, noReuseExisting, cfg, provider, store, dryRun, jsonOut, optionIdx)
			}

			needsSetup := config.NeedsSetup(cfgPath, cfg)
			if urlOverride != "" && cfg.ValidateForPlan() == nil {
				needsSetup = false
			}

			startMode := tui.StartHome
			if hasExplicitPath {
				startMode = tui.StartScan
			}

			var provider llm.Provider
			if !needsSetup {
				provider = deps.NewProvider(cfg)
			}

			var checkUpdateFn func(ctx context.Context, bypassCache bool) (*updater.CheckResult, error)
			if deps.CheckUpdate != nil {
				ver := deps.Version
				checkUpdateFn = func(ctx context.Context, bypassCache bool) (*updater.CheckResult, error) {
					return deps.CheckUpdate(ctx, ver, bypassCache)
				}
			}

			finalModel, err := deps.RunTUI(tui.Options{
				StartMode:          startMode,
				NeedsSetup:         needsSetup,
				Version:            deps.Version,
				ConfigPath:         cfgPath,
				Config:             cfg,
				NewProvider:        deps.NewProvider,
				CheckUpdate:        checkUpdateFn,
				TargetPath:         target,
				ScanOpts:           scanOpts,
				PlanOpts:           planOpts,
				DeepPeek:           deepPeek,
				IgnoreExistingDirs: noReuseExisting,
				Prompt:             prompt,
				Provider:           provider,
				EndpointLabel:      cfg.DisplayEndpoint(),
				Store:              store,
			})
			if err != nil {
				return err
			}
			if finalModel.WantUpdate() {
				return runUpdateCommand(cmd.Context(), deps, false, false)
			}
			return nil
		},
	}

	rootCmd.SetOut(deps.Stdout)
	rootCmd.SetErr(deps.Stderr)
	rootCmd.SetVersionTemplate("tame {{.Version}}\n")

	rootCmd.Flags().StringVarP(&prompt, "prompt", "p", "", "Natural-language organizing instruction")
	rootCmd.Flags().BoolVar(&recursive, "recursive", false, "Scan subdirectories recursively (default: top-level files only)")
	rootCmd.Flags().BoolVar(&allowRename, "rename", false, "Allow renaming all filenames in addition to moving folders")
	rootCmd.Flags().BoolVar(&smartRename, "smart-rename", false, "Rename only unreadable filenames (e.g. Safari.pdf, 1.pdf) while keeping clear names intact")
	rootCmd.Flags().BoolVar(&deepPeek, "deep", false, "Locally peek inside unreadable files (PDF/HWP/Office/ZIP/EXIF) with automatic PII redaction")
	rootCmd.Flags().BoolVar(&noReuseExisting, "no-reuse-existing", false, "Ignore existing directories and organize into completely fresh folders")
	rootCmd.Flags().BoolVar(&includeHidden, "include-hidden", false, "Include dotfiles (except .git and .DS_Store)")
	rootCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the proposed plan without moving any files")
	rootCmd.Flags().BoolVar(&yes, "yes", false, "Skip interactive confirmation and apply plan directly")
	rootCmd.Flags().BoolVar(&jsonOut, "json", false, "Output machine-readable JSON")
	rootCmd.Flags().IntVar(&optionIdx, "option", 1, "Strategy option number to apply in --yes mode (1-3)")
	rootCmd.Flags().IntVar(&maxFiles, "max-files", 0, "Override maximum eligible files cap (default: 5000)")
	rootCmd.Flags().StringVar(&modelOverride, "model", "", "Override LLM model for this run")
	rootCmd.Flags().StringVar(&urlOverride, "base-url", "", "Override OpenAI-compatible API base URL for this run")

	rootCmd.AddCommand(
		newUndoCmd(deps),
		newHistoryCmd(deps),
		newConfigCmd(deps),
		newUpdateCmd(deps),
		newVersionCmd(deps),
	)

	return rootCmd
}

func runHeadless(
	ctx context.Context,
	deps Deps,
	target string,
	prompt string,
	scanOpts scanner.Options,
	planOpts planner.Options,
	deepPeek bool,
	noReuseExisting bool,
	cfg *config.Config,
	provider llm.Provider,
	store *history.Store,
	dryRun bool,
	jsonOut bool,
	optionIdx int,
) error {
	scan, err := scanner.Scan(target, scanOpts)
	if err != nil {
		return err
	}

	if len(scan.Entries) == 0 {
		if jsonOut {
			return writeJSON(deps.Stdout, map[string]any{
				"root":             scan.Root,
				"summary":          "No eligible files found to organize.",
				"estimated_tokens": 0,
				"options":          []any{},
				"operations":       []any{},
			})
		}
		fmt.Fprintln(deps.Stdout, "No eligible files found to organize.")
		return nil
	}

	var deepHints map[string]string
	if deepPeek || (planOpts.SmartRename && peek.CountOpaqueFiles(scan) > 0) {
		deepHints = peek.ExtractBatch(scan)
	}

	var styleMem []string
	if store != nil {
		if recentTxs, err := store.List(10); err == nil {
			styleMem = llm.BuildStyleMemory(recentTxs, llm.DefaultMaxStyleMemory)
		}
	}

	req := llm.PlanRequest{
		Scan:               scan,
		Prompt:             prompt,
		AllowRename:        planOpts.AllowRename,
		SmartRename:        planOpts.SmartRename,
		IgnoreExistingDirs: noReuseExisting,
		DeepHints:          deepHints,
		StyleMemory:        styleMem,
	}
	estTokens := provider.EstimateTokens(req)
	if !jsonOut {
		modeNote := "metadata only"
		if len(deepHints) > 0 {
			modeNote = fmt.Sprintf("deep peek: %d files · PII masked", len(deepHints))
		}
		fmt.Fprintf(deps.Stderr, "tame: %d files · %s · ~%d tokens (%s)\n", len(scan.Entries), cfg.DisplayEndpoint(), estTokens, modeNote)
		if len(scan.Entries) > llm.InlineClassifyThreshold {
			req.OnProgress = func(p llm.PlanProgress) {
				if p.Message != "" {
					fmt.Fprintf(deps.Stderr, "tame: %s\n", p.Message)
				}
			}
		}
	}

	resp, err := provider.Plan(ctx, req)
	if err != nil {
		return err
	}

	inputs := make([]planner.PlanInput, 0, len(resp.Options))
	if len(resp.Options) > 0 {
		for _, opt := range resp.Options {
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
			Summary:    resp.Summary,
			Operations: resp.Operations,
		})
	}
	plans := planner.BuildPlans(scan, prompt, inputs, planOpts)

	if dryRun {
		if jsonOut {
			return writeJSON(deps.Stdout, map[string]any{
				"root":             scan.Root,
				"model":            resp.Model,
				"estimated_tokens": estTokens,
				"options":          plans,
				"summary":          plans[0].Summary,
				"operations":       plans[0].Operations,
				"warnings":         plans[0].Warnings,
			})
		}
		for i, p := range plans {
			if len(plans) > 1 {
				fmt.Fprintf(deps.Stdout, "=== Option %d/%d: %s ===\n", i+1, len(plans), p.Title)
			}
			printPlanText(deps.Stdout, p)
			if i < len(plans)-1 {
				fmt.Fprintln(deps.Stdout)
			}
		}
		return nil
	}

	if optionIdx < 1 || optionIdx > len(plans) {
		return fmt.Errorf("--option %d out of range (available: 1..%d)", optionIdx, len(plans))
	}
	plan := plans[optionIdx-1]

	// --yes mode: strict all-or-nothing gate on conflicts/invalid operations.
	stagedValid, stagedBlocked, _ := plan.Stats()
	if stagedBlocked > 0 {
		var details []string
		for _, op := range plan.Operations {
			if op.Selected && op.Status != planner.StatusValid {
				details = append(details, fmt.Sprintf("  - %s -> %s [%s]: %s", op.From, op.To, op.Status, op.Warning))
			}
		}
		return fmt.Errorf("aborted (--yes): %d operation(s) have conflicts or invalid paths:\n%s", stagedBlocked, strings.Join(details, "\n"))
	}
	if stagedValid == 0 {
		if jsonOut {
			return writeJSON(deps.Stdout, map[string]any{"root": plan.Root, "moved": 0, "summary": "No changes needed."})
		}
		fmt.Fprintln(deps.Stdout, "No changes needed.")
		return nil
	}

	tx, err := executor.Apply(ctx, plan, store, executor.ApplyMeta{
		Prompt: prompt,
		Model:  resp.Model,
	}, nil)
	if err != nil {
		if tx != nil && len(tx.Moves) > 0 {
			return fmt.Errorf("%w (partial moves recorded; undo with: tame undo %s)", err, tx.ID)
		}
		return err
	}

	if jsonOut {
		return writeJSON(deps.Stdout, map[string]any{
			"transaction_id": tx.ID,
			"root":           tx.Root,
			"status":         tx.Status,
			"moved":          len(tx.Moves),
			"created_dirs":   tx.CreatedDirs,
			"undo_command":   "tame undo " + tx.ID,
		})
	}

	fmt.Fprintf(deps.Stdout, "✓ Organized %d file(s) (%d new folder(s))\n", len(tx.Moves), len(tx.CreatedDirs))
	fmt.Fprintf(deps.Stdout, "Undo anytime: tame undo %s\n", tx.ID)
	return nil
}

func newUndoCmd(deps Deps) *cobra.Command {
	var (
		dryRun bool
		yes    bool
	)

	cmd := &cobra.Command{
		Use:   "undo [tx-id]",
		Short: "Revert the latest (or specified) tame transaction",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := deps.resolveHistoryStore()
			if err != nil {
				return err
			}

			var tx *history.Transaction
			if len(args) == 1 {
				tx, err = store.Load(args[0])
			} else {
				tx, err = store.LatestRevertible()
			}
			if err != nil {
				return err
			}

			insp, err := executor.InspectUndo(tx)
			if err != nil {
				return err
			}
			if len(insp.Blockers) > 0 {
				return &executor.UndoBlockedError{Blockers: insp.Blockers}
			}

			if dryRun {
				fmt.Fprintf(deps.Stdout, "Dry-run undo for %s (%s):\n", tx.ID, tx.Root)
				for i := len(tx.Moves) - 1; i >= 0; i-- {
					m := tx.Moves[i]
					fmt.Fprintf(deps.Stdout, "  %s -> %s\n", m.To, m.From)
				}
				if len(insp.Modified) > 0 {
					fmt.Fprintf(deps.Stdout, "Warning: %d file(s) were modified after moving.\n", len(insp.Modified))
				}
				return nil
			}

			allowModified := yes
			if len(insp.Modified) > 0 && !yes {
				fmt.Fprintf(deps.Stderr, "Warning: %d file(s) were modified after being moved:\n", len(insp.Modified))
				for _, m := range insp.Modified {
					fmt.Fprintf(deps.Stderr, "  - %s\n", m.Path)
				}
				fmt.Fprint(deps.Stderr, "Restore them to their original paths anyway? [y/N]: ")
				reader := bufio.NewReader(deps.Stdin)
				line, _ := reader.ReadString('\n')
				ans := strings.ToLower(strings.TrimSpace(line))
				if ans != "y" && ans != "yes" {
					fmt.Fprintln(deps.Stdout, "Undo cancelled.")
					return nil
				}
				allowModified = true
			}

			if err := executor.ExecuteUndo(tx, store, allowModified); err != nil {
				return err
			}

			fmt.Fprintf(deps.Stdout, "✓ Reverted %d file(s) from transaction %s\n", len(tx.Moves), tx.ID)
			return nil
		},
	}

	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview undo actions without moving files")
	cmd.Flags().BoolVar(&yes, "yes", false, "Proceed without prompting when moved files were modified")
	return cmd
}

func newHistoryCmd(deps Deps) *cobra.Command {
	var (
		limit   int
		jsonOut bool
	)

	cmd := &cobra.Command{
		Use:   "history",
		Short: "List past tame transactions",
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := deps.resolveHistoryStore()
			if err != nil {
				return err
			}
			txs, err := store.List(limit)
			if err != nil {
				return err
			}
			if jsonOut {
				return writeJSON(deps.Stdout, txs)
			}
			if len(txs) == 0 {
				fmt.Fprintln(deps.Stdout, "No transactions recorded yet.")
				return nil
			}

			tw := tabwriter.NewWriter(deps.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "TX ID\tSTATUS\tMOVES\tTIMESTAMP\tROOT")
			for _, tx := range txs {
				fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\n",
					tx.ID,
					tx.Status,
					len(tx.Moves),
					tx.Timestamp.Local().Format("2006-01-02 15:04"),
					tx.Root,
				)
			}
			return tw.Flush()
		},
	}

	cmd.Flags().IntVarP(&limit, "limit", "n", 20, "Maximum number of transactions to show")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output machine-readable JSON")
	return cmd
}

func newConfigCmd(deps Deps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Manage tame LLM provider and safety configuration",
	}

	var force bool
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Create default config file (~/.config/tame/config.yaml)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath, err := deps.resolveConfigPath()
			if err != nil {
				return err
			}
			if !force {
				if _, err := os.Stat(cfgPath); err == nil {
					return fmt.Errorf("config already exists at %s (use --force to overwrite)", cfgPath)
				}
			}
			if err := config.Save(cfgPath, config.Default()); err != nil {
				return err
			}
			fmt.Fprintf(deps.Stdout, "✓ Created config at %s\n", cfgPath)
			fmt.Fprintln(deps.Stdout, "\nQuick setup examples:")
			fmt.Fprintln(deps.Stdout, "  OpenAI : export OPENAI_API_KEY=sk-...")
			fmt.Fprintln(deps.Stdout, "  Ollama : tame config set base_url http://localhost:11434/v1 && tame config set model qwen3.5:9b")
			return nil
		},
	}
	initCmd.Flags().BoolVar(&force, "force", false, "Overwrite existing config file")

	showCmd := &cobra.Command{
		Use:   "show",
		Short: "Display effective configuration (API key masked)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath, err := deps.resolveConfigPath()
			if err != nil {
				return err
			}
			cfg, err := config.Load(cfgPath)
			if err != nil {
				return err
			}
			fmt.Fprintf(deps.Stdout, "config_file : %s\n", cfgPath)
			fmt.Fprintf(deps.Stdout, "provider    : %s\n", cfg.Provider)
			fmt.Fprintf(deps.Stdout, "base_url    : %s\n", cfg.BaseURL)
			fmt.Fprintf(deps.Stdout, "model       : %s\n", cfg.Model)
			fmt.Fprintf(deps.Stdout, "api_key     : %s\n", config.MaskKey(cfg.APIKey))
			fmt.Fprintf(deps.Stdout, "max_files   : %d\n", cfg.MaxFiles)
			return nil
		},
	}

	setCmd := &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Update a configuration key (base_url, model, api_key, max_files)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath, err := deps.resolveConfigPath()
			if err != nil {
				return err
			}
			if _, err := config.SetValue(cfgPath, args[0], args[1]); err != nil {
				return err
			}
			displayVal := args[1]
			if strings.EqualFold(args[0], "api_key") {
				displayVal = config.MaskKey(args[1])
			}
			fmt.Fprintf(deps.Stdout, "✓ Updated %s = %s (%s)\n", args[0], displayVal, cfgPath)
			return nil
		},
	}

	cmd.AddCommand(initCmd, showCmd, setCmd)
	return cmd
}

func newUpdateCmd(deps Deps) *cobra.Command {
	var (
		checkOnly bool
		force     bool
	)

	cmd := &cobra.Command{
		Use:   "update",
		Short: "Check for updates and upgrade tame to the latest release",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpdateCommand(cmd.Context(), deps, checkOnly, force)
		},
	}

	cmd.Flags().BoolVar(&checkOnly, "check", false, "Check if a newer release is available without installing")
	cmd.Flags().BoolVar(&force, "force", false, "Force reinstall even if already on the latest version or dev build")
	return cmd
}

func runUpdateCommand(ctx context.Context, deps Deps, checkOnly bool, force bool) error {
	if checkOnly {
		checkFn := deps.CheckUpdate
		if checkFn == nil {
			checkFn = func(ctx context.Context, cur string, manual bool) (*updater.CheckResult, error) {
				return updater.CheckForUpdate(ctx, cur, updater.CheckOptions{ForceDevCheck: true, IgnoreOptOut: true})
			}
		}
		res, err := checkFn(ctx, deps.Version, true)
		if err != nil {
			return err
		}
		if res.UpdateAvailable {
			fmt.Fprintf(deps.Stdout, "Update %s available (current: %s). Run 'tame update' to upgrade.\n", res.LatestVersion, res.CurrentVersion)
		} else {
			fmt.Fprintf(deps.Stdout, "✓ tame %s is up to date (latest: %s).\n", res.CurrentVersion, res.LatestVersion)
		}
		return nil
	}

	performFn := deps.PerformUpdate
	if performFn == nil {
		performFn = func(ctx context.Context, cur string, force bool, stdout, stderr io.Writer) (*updater.UpdateOutcome, error) {
			return updater.PerformUpdate(ctx, cur, updater.UpdateOptions{
				Force:  force,
				Stdout: stdout,
				Stderr: stderr,
			})
		}
	}

	stopSpinner := startInlineSpinner(deps.Stderr, "Upgrading tame...")
	out, err := performFn(ctx, deps.Version, force, io.Discard, io.Discard)
	stopSpinner()
	if err != nil {
		return err
	}
	if out.AlreadyUpToDate {
		fmt.Fprintf(deps.Stdout, "✓ tame %s is already up to date.\n", out.PreviousVersion)
		return nil
	}
	if isTerminalWriter(deps.Stdout) {
		fmt.Fprintf(deps.Stdout, "\033[32m✓\033[0m Complete (tame %s → %s)\n", out.PreviousVersion, out.NewVersion)
	} else {
		fmt.Fprintf(deps.Stdout, "✓ Complete (tame %s → %s)\n", out.PreviousVersion, out.NewVersion)
	}
	return nil
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func startInlineSpinner(w io.Writer, label string) func() {
	if !isTerminalWriter(w) {
		return func() {}
	}
	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	done := make(chan struct{})
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)
		ticker := time.NewTicker(80 * time.Millisecond)
		defer ticker.Stop()
		i := 0
		fmt.Fprintf(w, "\r\033[2K\033[38;5;75m%s\033[0m %s", frames[0], label)
		for {
			select {
			case <-done:
				fmt.Fprint(w, "\r\033[2K")
				return
			case <-ticker.C:
				i = (i + 1) % len(frames)
				fmt.Fprintf(w, "\r\033[2K\033[38;5;75m%s\033[0m %s", frames[i], label)
			}
		}
	}()

	return func() {
		close(done)
		<-stopped
	}
}

func newVersionCmd(deps Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print tame version",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Fprintf(deps.Stdout, "tame %s\n", deps.Version)
		},
	}
}

func printPlanText(w io.Writer, plan *planner.Plan) {
	if plan.Summary != "" {
		fmt.Fprintf(w, "Summary: %s\n\n", plan.Summary)
	}
	groups := planner.GroupByDestDir(plan)
	for _, g := range groups {
		label := norm.NFC.String(g.Dir) + "/"
		if g.Dir == "." {
			label = "./"
		}
		fmt.Fprintf(w, "%s (%d)\n", label, len(g.Operations))
		for _, op := range g.Operations {
			tag := "[x]"
			switch op.Status {
			case planner.StatusConflict, planner.StatusInvalid:
				tag = "[!]"
			case planner.StatusNoOp:
				tag = "[·]"
			}
			line := fmt.Sprintf("  %s %s -> %s", tag, norm.NFC.String(op.From), norm.NFC.String(op.To))
			if op.Warning != "" {
				line += fmt.Sprintf("  (%s)", norm.NFC.String(op.Warning))
			}
			fmt.Fprintln(w, line)
		}
	}
	for _, warn := range plan.Warnings {
		fmt.Fprintf(w, "\nwarning: %s\n", norm.NFC.String(warn))
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// Execute runs the root command with production dependencies.
func Execute(version string) int {
	deps := DefaultDeps(version)
	cmd := NewRootCmd(deps)
	if err := cmd.Execute(); err != nil {
		var blocked *executor.UndoBlockedError
		if errors.As(err, &blocked) {
			fmt.Fprintln(deps.Stderr, blocked.Error())
		} else {
			fmt.Fprintf(deps.Stderr, "error: %v\n", err)
		}
		return 1
	}
	return 0
}
