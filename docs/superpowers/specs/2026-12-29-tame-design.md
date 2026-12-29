# `tame` Design Specification

> **Tagline:** Tame chaotic folders with Git-style safety — AI semantic planning, interactive Before/After diff staging, inline editing, and transactional undo in a single Go binary.

**Date:** 2026-12-29  
**Status:** Approved  
**Repository:** `github.com/osykdev/tame`  
**Target Workspace:** `/Users/jinwoo/orca/projects/folder-cli`

---

## 1. Intent & Why

Users often want AI to organize messy local directories (such as `~/Downloads`, `~/Desktop`, or mixed work asset folders) where mechanical extension/date rules fall short. However, people rarely trust AI with their local filesystem because existing tools either:
- require heavy runtimes (Python/Node, vector DBs, background daemons),
- upload file contents blindly without cost or privacy transparency, or
- apply bulk moves without fine-grained Git-style review, inline correction, or guaranteed rollback.

`tame` solves this with a fast, zero-dependency Go CLI/TUI that treats directory reorganization like `git add -p` + `git commit` + `git revert`: scan metadata locally, show estimated tokens upfront, inspect Before/After trees side-by-side, toggle or edit moves inline, apply atomically, and undo cleanly via a local JSON transaction journal.

It is also designed as a compact, high-craft open-source flagship targeting the global developer community (GitHub, Show HN, Reddit `r/commandline`, `r/golang`, `r/macapps`) with Homebrew distribution and a concise VHS terminal demo.

---

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
1. **Single static binary (`CGO_ENABLED=0`)**: Fast startup, zero runtime dependencies, cross-compiles cleanly for macOS (`arm64`/`amd64`) and Linux, distributed via Homebrew Tap + GoReleaser.
2. **Metadata-first privacy & cost transparency**: Never reads or uploads file contents by default; sends only filename, extension, byte size, modification timestamp, and existing top-level directory names. Always displays file count and estimated tokens before calling the LLM.
3. **BYOK + Local-first LLM support**: Works out of the box with OpenAI, Ollama, OpenRouter, and Gemini OpenAI-compatible endpoints using Go's standard `net/http`.
4. **Split-pane Before | After TUI + inline editing**: Side-by-side preview of current vs. proposed structure, per-file/per-folder staging toggles (`Space`), inline destination editing (`e`) with live validation, natural-language re-planning (`r`), and responsive fallback on narrow terminals.
5. **Headless automation parity**: `--dry-run`, `--yes`, and `--json` share the exact same core planner/executor engine as the TUI.
6. **Transactional safety & reliable `undo`**: Every applied move is persisted to a JSON journal (`~/.local/state/tame/history/<tx-id>.json`). `tame undo` restores files in reverse order and removes newly created empty folders without ever silently overwriting existing files.
7. **macOS & filesystem edge-case hardening**: Path traversal blocking, case-insensitive & Unicode NFD/NFC collision detection, protection for `.git`, `.DS_Store`, symlinks, hidden files (default), and macOS bundles (`.app`, `.pkg`, etc.).

### Non-Goals (v1)
- Background watch daemon (`tame watch`).
- Deleting files, trashing files, or deduplicating duplicate files (`tame` only moves/organizes).
- Reading file contents (PDF/Markdown text extraction, EXIF/OCR) in v1.
- Web dashboard, GUI app, cloud sync, or telemetry.
- Cross-device (`EXDEV`) copy-and-delete moves (operations remain strictly within the target directory on the same filesystem).

### Anti-Goals
- **Never overwrite or lose a user's file** under any circumstance (apply, partial failure, or undo).
- **Never call an LLM API silently** in interactive mode without showing pre-flight file count & token estimate (non-interactive headless flags `--dry-run` and `--yes` explicitly opt into direct execution while still reporting estimated tokens to `stderr` or `--json`).
- **Never freeze the TUI** during disk scans, network calls, or file moves (all I/O must run in async `tea.Cmd`).
- **Never break on narrow terminals** (`< 100` columns must degrade cleanly instead of clipping unreadable panes).

---

## 3. Constraints

- **Language & Toolchain**: Go 1.26+ (`CGO_ENABLED=0`).
- **Core Dependencies (kept minimal)**:
  - CLI routing: `github.com/spf13/cobra`
  - TUI: `github.com/charmbracelet/bubbletea`, `github.com/charmbracelet/bubbles`, `github.com/charmbracelet/lipgloss`
  - Config YAML: `gopkg.in/yaml.v3`
  - Unicode normalization (macOS NFD/NFC): `golang.org/x/text/unicode/norm`
  - HTTP / JSON / Testing: Go standard library (`net/http`, `encoding/json`, `testing`)
- **Platform Primary Focus**: macOS (APFS case-insensitive + NFD/NFC quirks) and Linux.

---

## 4. Approaches Considered

| Approach | Summary | Trade-offs | Outcome |
|---|---|---|---|
| **Approach A: Single-focus grouped tree Diff** | Single pane showing proposed folders & files; `Space` to toggle, `r` to re-plan. No inline path editing. | Simplest TUI state and cleanest on narrow screens, but users cannot tweak a single misclassified destination without re-calling the LLM. | Rejected |
| **Approach B: Split-pane Before \| After + Inline Edit** | Left pane shows current files, right pane shows proposed tree; `Space` toggles staging, `e` edits a file's destination or folder name inline with live validation, `r` re-plans. Falls back to tabbed single-pane on `< 100` cols. | Higher TUI & live-validation complexity, but delivers the strongest visual Before/After clarity and immediate human control over the last 10% of AI suggestions. | **Selected (User Decision)** |
| **Approach C: Local rules + AI fallback hybrid** | Deterministic extension rules classify obvious files for 0 tokens; AI handles leftovers. | Saves tokens, but creates inconsistent folder naming between rules and AI and blurs positioning against rule-based tools like `neatcli`. | Rejected |

---

## 5. System Architecture & Core Design

### 5.1 Package Layout (Proposal)

```text
tame/
├── cmd/tame/main.go          # Entrypoint
├── internal/
│   ├── cli/                  # Cobra commands, flags, headless output (--dry-run, --json)
│   ├── config/               # XDG config loading (~/.config/tame/config.yaml + env vars)
│   ├── scanner/              # Directory scanning, safety filters, metadata extraction
│   ├── llm/                  # Provider interface, OpenAI-compatible HTTP client, prompt, token estimator
│   ├── planner/              # Plan model, validation engine, live edit re-validation, tree builder
│   ├── executor/             # Pre-flight stat checks, safe atomic rename, incremental journaling, undo
│   ├── history/              # XDG JSON journal store (~/.local/state/tame/history/)
│   └── tui/                  # Bubble Tea state machine, split-pane Before|After view, inline editor
├── .goreleaser.yaml
└── go.mod
```

### 5.2 CLI Command Surface

- `tame [path]` *(default: `.`)*
  - Scans `[path]` and runs the Plan → Review/Stage → Apply flow.
  - Flags:
    - `-p, --prompt <string>`: Natural-language organizing instruction (e.g., `-p "group by client and year"`).
    - `--recursive`: Opt-in recursive scan of subdirectories *(default: `false`, depth=1 direct files only — User Decision)*.
    - `--rename`: Opt-in allowing the AI (and inline editor) to change filenames in addition to folders *(default: `false`, move-only preserving original filenames — User Decision)*.
    - `--include-hidden`: Include dotfiles other than protected system entries *(default: `false` — Proposal)*.
    - `--dry-run`: Generate and output the validated plan non-interactively without launching TUI or moving files. Prints file count and estimated tokens to `stderr` (or embeds `estimated_tokens` in `--json`) without blocking on stdin *(Engineering Call)*.
    - `--yes`: Skip interactive confirmation & TUI and apply all operations directly (for scripting). Aborts all-or-nothing with a non-zero exit code if any operation has `StatusConflict` or `StatusInvalid` *(Engineering Call)*.
    - `--json`: Machine-readable JSON output for `--dry-run`, apply results, or `history`.
    - `--max-files <n>`: Override the configured `max_files` safety cap (default `500`) *(Engineering Call)*.
    - `--model <name>`, `--base-url <url>`: One-shot overrides for configured LLM settings.
- `tame undo [tx-id]`
  - Reverts the latest applied transaction (or specific `tx-id`). Supports `--dry-run` and `--yes`.
- `tame history`
  - Displays recent transactions (`tx-id`, timestamp, target root, move count, status: `applied`/`partial`/`reverted`). Supports `-n <limit>` and `--json`.
- `tame config [init|show|set]`
  - `init`: Interactive or template creation of `~/.config/tame/config.yaml`.
  - `show`: Prints active config with API key masked.
  - `set <key> <value>`: Updates a config field.

### 5.3 Scanner Rules (Phase 1)

- **Default Mode (`--recursive=false`)**: Collects direct regular files (`depth == 1`) inside `Root`. Also collects names of existing top-level non-protected directories into `ExistingDirs` so the LLM can move loose files into existing folders where sensible without touching what is already inside them.
- **Recursive Mode (`--recursive=true`)**: Walks subdirectories while skipping protected directories entirely (`filepath.SkipDir`). Pre-existing subdirectories that become empty after files are moved out are left in place during v1 (`tame` never deletes pre-existing user directories) *(Engineering Call)*.
- **File Count Safety Cap (`max_files`, default `500`)**: If the scanned eligible file count exceeds `max_files`, abort immediately before calling the LLM with an actionable error suggesting `--max-files <n>` or targeting a narrower subdirectory *(Engineering Call)*.
- **Always Protected / Completely Excluded** *(Engineering Call)*:
  - `.git`, `.hg`, `.svn`, `.DS_Store`, `Thumbs.db`
  - Symbolic links (never followed, never moved)
  - macOS package bundles: `.app`, `.pkg`, `.bundle`, `.framework`, `.xcodeproj`, `.xcworkspace`, `.photoslibrary`, `.kext`, `.plugin` — **completely excluded** (neither entered nor moved, and excluded from `ExistingDirs` so no file can ever be moved inside a bundle)
  - Hidden files/directories (`.` prefix) unless `--include-hidden` is set (`.git` and `.DS_Store` remain always excluded).
- **Extracted Metadata per File**:
  ```go
  type FileEntry struct {
      RelPath   string    // Slash-normalized relative path from Root
      Name      string    // Base filename
      Ext       string    // Lowercase extension including dot (e.g. ".pdf")
      SizeBytes int64
      ModTime   time.Time
  }
  ```

### 5.4 Planner & Live Validation Engine (Phase 1)

The planner is pure business logic shared by both LLM output ingestion and TUI inline editing (`e`).

```go
type OpStatus string

const (
    StatusValid    OpStatus = "valid"
    StatusNoOp     OpStatus = "noop"
    StatusConflict OpStatus = "conflict"
    StatusInvalid  OpStatus = "invalid"
)

type Operation struct {
    ID          string
    From        string   // Original relative path
    To          string   // Proposed/edited relative path
    Reason      string   // Short AI rationale
    Selected    bool     // Staged for execution
    UserEdited  bool     // Locked against overwrite during r (re-plan)
    UserToggled bool     // Preserves explicit Space toggle during r (re-plan)
    Status      OpStatus
    Warning     string   // Human-readable reason if invalid/conflict/normalized
}
```

**Deterministic Validation Rules** (re-run across the entire plan after LLM parse AND after every TUI inline edit):
1. **Path Cleaning & Containment**: Reject absolute paths, empty paths, `..` traversal, or any path resolving outside `Root`. Reject destination components that target protected names (e.g. `.git/...`) or cross a symlink ancestor.
2. **Source Verification**: `From` must match an entry in `ScanResult.Entries` and appear at most once. Hallucinated or duplicate sources from the LLM are discarded with a summary notice.
3. **Rename Guard (`--rename=false`)**:
   - From LLM: if `path.Base(To) != path.Base(From)`, automatically preserve the original filename (`path.Join(path.Dir(To), path.Base(From))`) and attach a minor note rather than failing the whole plan. *(Proposal)*
   - From TUI inline edit: when `--rename=false`, inline editing edits the **destination directory** (e.g., `receipts/2026`), automatically keeping the original filename attached; when `--rename=true`, inline editing allows editing the full relative path (`folder/new_name.ext`). *(Proposal)*
4. **No-Op Detection**: If normalized `From == To`, mark `StatusNoOp` and default `Selected = false`.
5. **Collision Detection (macOS-safe, strictly non-overlapping)**:
   - Normalize comparison keys using Unicode NFC (`norm.NFC.String`) AND case-folding (`strings.ToLower`) on case-insensitive filesystems (macOS APFS default; detectable via probe or enabled conservatively on Darwin). *(Engineering Call)*
   - Flag `StatusConflict` if:
     - Two *selected* operations target the same normalized destination path, OR
     - A *selected* operation targets any path that already exists on disk (chain moves like `A→B, B→C` and swap moves like `A→B, B→A` are both disallowed in v1 so pre-apply/pre-undo validation stays flat, deterministic, and strictly acyclic) *(Engineering Call)*.
   - Unchecking or editing a conflicting operation immediately clears the conflict on the remaining operation via live re-validation.

### 5.5 Executor & Transactional JSON Journal (Phase 1)

- **Journal Location**: `$XDG_STATE_HOME/tame/history/<tx-id>.json` (defaults to `~/.local/state/tame/history/<tx-id>.json`). `tx-id` format: `YYYYMMDD-HHMMSS-<4hex>` (sortable, human-readable, collision-free). *(Proposal)*
- **Pre-Apply Re-check**: Immediately before moving any file, verify every selected operation's `From` still exists on disk and `To` does not exist on disk. If any mismatch is detected (e.g., user modified the folder in Finder while TUI was open), abort before touching any file and report the changed path.
- **Execution & Incremental Journaling**:
  1. Write initial journal with `Status: "in_progress"`.
  2. For each selected valid operation:
     - Determine any missing parent directories to create and record only newly created directories in `CreatedDirs` (in creation order).
     - Execute `os.Rename(absFrom, absTo)`.
     - Append `RecordedMove{From, To, SizeBytes, ModTime}` to the journal and flush atomically (write temp file + rename) so partial progress survives interruption.
  3. On completion, update `Status: "applied"`. On mid-run error, stop immediately, update `Status: "partial"`, and show `tame undo <tx-id>` so the user can cleanly roll back completed moves.
- **Undo (`tame undo [tx-id]`)** *(User Decision)*:
  - Selects the latest transaction with status `applied` or `partial` (or explicit `tx-id`).
  - **All-or-nothing pre-check** across every move in reverse order:
    - If any `To` file is missing on disk, OR any original `From` path is already occupied on disk: **abort the entire undo before moving any file** and print the exact conflicting/missing paths with a non-zero exit code.
    - Check `SizeBytes` and `ModTime` of each `To` file against the journal; if any files were modified since being moved, list the modified files clearly and require interactive confirmation before proceeding (bypassed when `--yes` is explicitly passed).
  - Execute reverse `os.Rename(absTo, absFrom)` for each move.
  - Remove directories in `CreatedDirs` in reverse order (deepest first) ONLY if empty (`os.Remove`, ignoring non-empty dir errors safely).
  - Mark transaction `Status: "reverted"`.

### 5.6 BYOK LLM Client & Config (Phase 2)

- **Config File**: `$XDG_CONFIG_HOME/tame/config.yaml` (default `~/.config/tame/config.yaml`).
  ```yaml
  provider: openai-compatible
  base_url: https://api.openai.com/v1   # or http://localhost:11434/v1 for Ollama
  model: gpt-4o-mini                    # or qwen2.5:7b
  api_key: ""                           # Prefer TAME_API_KEY or OPENAI_API_KEY env var
  max_files: 500                        # Safety cap per run
  ```
- **API Key Resolution Order** *(Proposal)*: `TAME_API_KEY` env → `OPENAI_API_KEY` env → `config.yaml` `api_key`. For `localhost` / `127.0.0.1` `base_url` (e.g. Ollama), an empty API key is permitted without error.
- **Token Estimation**: Local deterministic estimator `ceil(len(payloadBytes) / 4) + promptOverhead` displayed in Pre-flight as `~N tokens`.
- **Structured Output & Local Model Resilience**:
  - Primary request uses OpenAI Chat Completions with `response_format: { type: "json_schema", ... }` enforcing `{ "summary": string, "operations": [{ "from": string, "to": string, "reason": string }] }`.
  - If the endpoint returns HTTP 400/422 indicating unsupported `json_schema` (common on older OpenAI-compatible proxies or some Ollama setups), automatically retry once with `response_format: { type: "json_object" }` and extract JSON cleanly (stripping markdown fences if present).

### 5.7 Interactive TUI Flow — Approach B (Phase 3)

**State Machine**:
`StateScanning` → `StatePreflight` → `StatePlanning` → `StateReview` → `StateApplying` → `StateDone`

**1. Pre-flight Screen (`StatePreflight`)**
Shows target folder, scanned file count, skipped protected count, active provider/model (`ollama/qwen2.5` or `openai/gpt-4o-mini`), privacy guarantee (`metadata only — file contents never sent`), and estimated tokens (`~640 tokens`). Keys: `Enter` send plan request, `p` add/edit prompt instruction, `q` quit.

**2. Split-Pane Review Screen (`StateReview`)**

Wide terminal (`width >= 100`):
```text
 tame ~/Downloads  ·  38 files  ·  gpt-4o-mini  ·  36/38 staged

 ┌─ Before (current) ──────────────────┐ ┌─ After (proposed) ──────────────────────────┐
 │   acme_spec_v2.docx          1.2 MB │ │ ▾ projects/acme/  (2)                       │
 │   cafe_bill.jpg              412 KB │ │   [x] acme_spec_v2.docx                     │
 │ ▸ IMG_8492.pdf               820 KB │ │   [x] wireframe_final.fig                   │
 │   notes.txt                   14 KB │ │ ▾ receipts/  (3)                            │
 │   taxi_0312.png              290 KB │ │ ▸ [x] IMG_8492.pdf                          │
 │   wireframe_final.fig        8.4 MB │ │   [x] taxi_0312.png                         │
 │   ...                               │ │   [ ] cafe_bill.jpg              (skipped)  │
 │                                     │ │ ▸ archives/  (4)                 collapsed  │
 └─────────────────────────────────────┘ └─────────────────────────────────────────────┘
 reason: Tax/expense receipt PDFs grouped under receipts/
 [↑/↓] move  [space] toggle  [e] edit dest  [r] re-plan  [tab] pane  [enter] apply  [q] quit
```

Narrow terminal (`width < 100`):
- Renders the active pane full-width (`After` by default) with a compact `[Before | After]` tab indicator; `Tab` flips between panes.

**Key Interactions in `StateReview`**:
- `↑/↓` or `j/k`: Move cursor in active pane. When moving in `After`, `Before` auto-scrolls/highlights the corresponding source file (and vice versa).
- `Space`: On a file row, toggle staged/unstaged; on a folder header in `After`, toggle all files in that folder; `←/→` collapses/expands folders.
- `a`: Toggle all valid operations staged/unstaged.
- `e`: Open inline `bubbles/textinput` editor right at the bottom/row:
  - On a **file row**: edit destination directory (or full relative path when `--rename` is active).
  - On a **folder header**: batch-rename that destination folder for all files currently grouped under it! *(Proposal — high value for minimal code)*
  - Live validation runs on every keystroke/submit: invalid paths or collisions display an immediate inline error and block confirmation until fixed or cancelled (`Esc`). Confirming (`Enter`) immediately re-sorts/re-groups the `After` tree.
- `r` *(User Decision)*: Open inline refinement prompt input to re-plan with the LLM (e.g., `"put invoices and receipts in the same finance/ folder"`):
  - Sends the **current plan state + original metadata + refinement instruction** so the LLM can apply delta adjustments coherently.
  - Displays the updated **estimated token count** inline before calling the API; user confirms to send (`Enter`) or cancels (`Esc`).
  - When the refined plan returns, any operation with `UserEdited == true` keeps its user-edited destination `To`, and any operation with `UserToggled == true` preserves its `Selected` state, then full live validation re-runs across the merged plan.
- `Enter`: Proceed to `StateApplying` if at least 1 valid operation is staged and 0 staged operations have `StatusConflict`/`StatusInvalid`. Otherwise show an inline status notice explaining what to fix.
- `q` / `Ctrl+C`: Exit cleanly with zero filesystem changes.

**3. Done Screen (`StateDone`)**
Shows count of moved files, created directories, skipped items, and the exact copy-pasteable rollback command:
`Undo anytime: tame undo 20261229-144510-a3f1`

### 5.8 Packaging & Distribution (Phase 4)
- `.goreleaser.yaml` + GitHub Actions workflow triggered on `v*` tags: builds macOS (`arm64`, `amd64`) and Linux (`arm64`, `amd64`) archives with `CGO_ENABLED=0` and pushes Homebrew formula to `homebrew-tap`.
- `demo/demo.tape` (VHS script) recording a crisp ~12-second flow on a realistic sample `Downloads` folder: `tame ./demo-downloads` → split-pane staging + inline edit + apply → `tame undo`.
- English `README.md` with VHS GIF, safety & privacy model, BYOK + Ollama setup, and architecture highlights.

---

## 6. Decisions Left to the Builder

- Exact Lip Gloss color palette and subtle border characters (must use `lipgloss.AdaptiveColor` so both dark and light macOS terminals look clean).
- Internal sub-file breakdown within `internal/*` packages.
- HTTP client timeout values (recommended ~60s for local Ollama cold starts) and retry policy for transient network errors.
- Test fixture construction using `t.TempDir()` for unit and integration tests.
