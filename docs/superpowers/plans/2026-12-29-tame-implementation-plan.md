# `tame` Implementation Plan

**Design Spec:** `docs/superpowers/specs/2026-12-29-tame-design.md`  
**Module:** `github.com/osykdev/tame`  
**Toolchain:** Go 1.26+ (`CGO_ENABLED=0`)

---

## Phase 1 — Core File Engine & Safety Net (No TUI / No LLM Network)

### 1.1 Project Bootstrap
- Initialize `go.mod` (`module github.com/osykdev/tame`), `.gitignore`, and minimal `cmd/tame/main.go`.
- Add only required dependencies as each phase needs them (`golang.org/x/text` in Phase 1).

### 1.2 `internal/scanner`
- Implement `Scan(root string, opts Options) (*ScanResult, error)`:
  - `Options{Recursive, IncludeHidden, MaxFiles}` (defaults: `false, false, 500`).
  - Always exclude: `.git`, `.hg`, `.svn`, `.DS_Store`, `Thumbs.db`, symlinks (`os.ModeSymlink`), and macOS bundles (`.app`, `.pkg`, `.bundle`, `.framework`, `.xcodeproj`, `.xcworkspace`, `.photoslibrary`, `.kext`, `.plugin`).
  - Exclude hidden files/dirs unless `IncludeHidden` (`.git` and `.DS_Store` stay always excluded).
  - Default (`!Recursive`): collect direct regular files (`depth == 1`) into `Entries` and non-protected top-level directory names into `ExistingDirs`.
  - Enforce `MaxFiles` hard abort with `ErrTooManyFiles` containing actual count & limit.
  - Sort `Entries` and `ExistingDirs` deterministically by relative path.
- Unit tests (`t.TempDir()`): depth=1 vs recursive, symlinks, hidden files, `.git`/`.DS_Store`, macOS `.app`/`.xcodeproj` bundles excluded from both `Entries` and `ExistingDirs`, `MaxFiles` overflow abort.

### 1.3 `internal/planner`
- Define `Plan`, `Operation` (`ID`, `From`, `To`, `Reason`, `Selected`, `UserEdited`, `UserToggled`, `Status`, `Warning`), `RawOperation`, and `TreeGroup`.
- Implement `BuildPlan(scan *scanner.ScanResult, raw []RawOperation, opts Options) *Plan` and `Revalidate(plan *Plan, scan *scanner.ScanResult, opts Options)`:
  - Clean & normalize relative paths (`path.Clean`, slash-separated).
  - Reject empty paths, absolute paths, `..` traversal, protected segments (`.git`, `.DS_Store`), macOS bundle destinations, or symlink ancestors inside `Root`.
  - Drop hallucinated or duplicate `From` paths with plan-level warnings.
  - Enforce `--rename=false`: auto-preserve `path.Base(From)` on LLM outputs with a warning note.
  - Detect `StatusNoOp` (`From == To`, default `Selected = false`).
  - Detect collisions using Unicode NFC (`norm.NFC.String`) + case-folding (`strings.ToLower` on case-insensitive FS / Darwin):
    - Duplicate destinations across selected operations.
    - Any destination path already existing on disk (strictly non-overlapping: disallows chains `A→B, B→C` and swaps `A↔B`).
- Implement TUI editing helpers:
  - `EditDestination(plan, scan, opID, input, opts)`: edits directory when `!Rename`, full relative path when `Rename`; sets `UserEdited = true`, revalidates live.
  - `RenameFolderGroup(plan, scan, oldDir, newDir, opts)`: batch-updates destination folder for operations in `oldDir`, marks `UserEdited = true`, revalidates live.
  - `ToggleOperation`, `ToggleFolder`, `ToggleAll`: marks `UserToggled = true`, revalidates live.
  - `MergeRefinedPlan(current *Plan, refinedRaw []RawOperation, scan *scanner.ScanResult, opts Options)`: preserves `UserEdited` destinations and `UserToggled` selections, then runs full `Revalidate`.
  - `GroupByDestDir(plan *Plan) []TreeGroup`: sorted tree grouping for After pane.
- Unit tests: path traversal, hallucinated sources, `--rename=false` guard, macOS NFD vs NFC collision, case-insensitive collision, existing-file collision, chain/swap rejection, inline edit live conflict resolution, folder batch rename, `MergeRefinedPlan` lock preservation.

### 1.4 `internal/history`
- Define `Transaction` (`ID`, `Timestamp`, `Root`, `Prompt`, `Model`, `Status`, `Moves []RecordedMove`, `CreatedDirs []string`).
- Implement `Store` rooted at `$XDG_STATE_HOME/tame/history` (fallback `~/.local/state/tame/history`):
  - `NewID(now time.Time)` → `YYYYMMDD-HHMMSS-<4hex>`.
  - `Save(tx *Transaction)` using atomic temp-file write + `os.Rename`.
  - `Load(id string)`, `List(limit int)` (newest first), `LatestRevertible()`.
- Unit tests (`t.TempDir()`): atomic save/load, ordering, latest revertible skips `reverted` transactions.

### 1.5 `internal/executor`
- Implement `Apply(ctx, plan, store, meta, onProgress)`:
  - Reject if any selected operation is not `StatusValid`.
  - Pre-apply re-stat: verify every selected `From` still exists as regular file and `To` does not exist on disk; abort before any move if mismatch.
  - Save initial `in_progress` transaction journal.
  - For each selected op: record newly created parent dirs (`CreatedDirs`), execute `os.Rename`, append `RecordedMove` with `SizeBytes` & `ModTime`, flush journal incrementally.
  - Mark `applied` on success or `partial` on mid-run failure.
- Implement `InspectUndo(tx)` & `ExecuteUndo(tx, store)`:
  - All-or-nothing pre-check: check every move in reverse (`To` exists, `From` unoccupied); return structured `UndoCheckResult{Blockers, ModifiedFiles}`.
  - Abort with zero filesystem changes if `len(Blockers) > 0`.
  - Caller confirms if `len(ModifiedFiles) > 0` (or bypasses with `--yes`).
  - Move files back in reverse order, remove empty `CreatedDirs` deepest-first, mark transaction `reverted`.
- Unit tests (`t.TempDir()`): clean apply + undo roundtrip, created empty dir cleanup, preserving pre-existing non-empty dirs, pre-apply external modification abort, undo blocker (missing `To` / occupied `From`) all-or-nothing abort, undo modified-file detection, mid-run `partial` journal rollback.

---

## Phase 2 — Config, BYOK LLM Client & Headless CLI

### 2.1 `internal/config`
- XDG config at `$XDG_CONFIG_HOME/tame/config.yaml` (fallback `~/.config/tame/config.yaml`).
- Resolution: CLI flags → env (`TAME_API_KEY`, `OPENAI_API_KEY`, `TAME_BASE_URL`, `TAME_MODEL`) → config file → defaults.
- Localhost URL detection allowing empty API key for Ollama.
- Unit tests for precedence, key masking, init/set roundtrip.

### 2.2 `internal/llm`
- `Provider` interface: `Plan(ctx, req) (*PlanResponse, error)`, `EstimateTokens(req) int`.
- `OpenAICompatClient` (`net/http`, 60s timeout):
  - System + user prompt builder (initial & refinement mode with current plan JSON).
  - Primary request with `response_format: json_schema`, automatic one-shot fallback to `json_object` + fenced JSON stripping on HTTP 400/422.
- Unit tests with `httptest.Server`: `json_schema` success, 400 fallback to `json_object`, markdown fence extraction, Ollama keyless auth, refinement payload verification.

### 2.3 `internal/cli`
- Cobra commands: `tame [path]`, `tame undo [tx-id]`, `tame history`, `tame config [init|show|set]`, `tame version`.
- Headless execution for `--dry-run`, `--yes`, `--json` sharing Phase 1 engine & Phase 2 LLM client.
- Integration tests covering `--dry-run --json`, `--yes` conflict abort, `undo`, `history`, `config`.

---

## Phase 3 — Split-Pane Bubble Tea TUI (Approach B)

### 3.1 `internal/tui`
- Minimalist `lipgloss.AdaptiveColor` theme.
- Async `tea.Cmd` state machine: `StateScanning` → `StatePreflight` → `StatePlanning` → `StateReview` → `StateApplying` → `StateDone`.
- `StateReview`:
  - Wide (`width >= 100`): synchronized Before (left) | After (right) split panes.
  - Narrow (`width < 100`): single active pane with `[Before | After]` tab toggle (`Tab`).
  - Full keybindings: `↑/↓`/`j/k`, `Space`, `←/→`, `a`, `e` (file dest + folder batch rename with live inline validation), `r` (refinement prompt + inline token estimate confirm), `Tab`, `Enter`, `q`/`Ctrl+C`.
- Bubble Tea model unit tests for state transitions, wide/narrow rendering, inline edit validation, and `r` refinement lock preservation.

---

## Phase 4 — Packaging, CI, Demo & Launch Docs

- `.github/workflows/ci.yml` (`go test -race ./...`, `go vet ./...`, cross-compile check).
- `.goreleaser.yaml` + `.github/workflows/release.yml` (macOS/Linux `CGO_ENABLED=0` + Homebrew Tap config).
- `demo/demo.tape` (VHS script) + `demo/setup-demo.sh`.
- English `README.md` + MIT `LICENSE`.
