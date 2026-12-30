# tame

[![CI](https://github.com/osykdev/tame/actions/workflows/ci.yml/badge.svg)](https://github.com/osykdev/tame/actions/workflows/ci.yml)
[![Go Version](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)

**Tame chaotic folders with Git-style safety.**

`tame` is a lightweight, single-binary Go CLI/TUI that organizes messy directories (like `~/Downloads` or mixed project folders) using BYOK or local LLMs (Ollama), wrapped in Git-like safety guarantees: **Plan → Interactive Before/After Diff & Edit → Atomic Apply → Guaranteed Undo**.

![tame interactive TUI demo](demo/tame-demo.gif)

> **Privacy-first by default:** `tame` never reads or uploads your file contents. It sends only filenames, extensions, sizes, modification dates, and existing top-level folder names — and always shows an upfront token estimate before calling an LLM.

---

## Why `tame`?

Rule-based organizers work great for *"put every `.png` into `Images/`"*, but break down on messy real-world folders full of invoices, client specs, screenshots, and meeting notes. Meanwhile, most LLM-powered file organizers require heavy Python/Node runtimes, read file contents silently, or move files in bulk without fine-grained review.

`tame` treats directory cleanup like `git add -p` + `git commit` + `git revert`:

- **Single static binary (`CGO_ENABLED=0`)**: Instant startup, zero runtime dependencies, macOS & Linux ready.
- **Metadata-only & cost-transparent**: Shows file count, active model, and estimated tokens before any API call.
- **BYOK + Local-first**: One OpenAI-compatible HTTP client works with **OpenAI** (`gpt-6-luna`, `gpt-6.2-sol`), **Google Gemini** (`gemini-3.8-flash`), **Ollama** (`qwen3.5:9b`, `gemma4:12b`), and **OpenRouter** — with live `/models` discovery, automatic fixed-temperature compatibility, and `json_schema` → `json_object` fallback for local models.
- **Existing-Folder Intelligence (`Match Existing`, Depth 1–2 Reuse & Convention Inheritance)**: Automatically profiles existing directories up to depth 2 (metadata only — sample filenames, extensions, and naming conventions while auto-protecting code repos like `.git`, `package.json`, `go.mod`). Reuses matching existing folders/subfolders instead of creating duplicates, inherits consistent naming/numbering rules (`01_WORK`, `02_FINANCE` → new `04_HEALTH`), ignores vague placeholders (`temp`, `새 폴더`), tags reused folders `[existing]` in `After`, and lets you toggle it off anytime via `[e]` or `--no-reuse-existing`.
- **3 Adaptive Organization Strategies**: Proposes 3 genuinely distinct, data-driven folder structures per run (drawing from *Match Existing*, *Nested Tree*, *By Topic*, *Numbered*, *Year & Topic*, *By Purpose*, *By Context*, *By Format*) — flip through them instantly with `←`/`→` or `1`/`2`/`3` while keeping `Before` synchronized.
- **Opt-In Smart Deep Peek & Smart Rename (`--deep` / `[d]`, `--smart-rename` / `[n]`)**: Metadata-only by default, with one-keystroke local peeking into unreadable files (`Safari.pdf`, `1.pdf`, `20231016.hwp`, `1-8.xlsx`, `archive.zip`) using pure-Go PDF (`ToUnicode` CMap), HWP (`PrvText`), DOCX/XLSX/PPTX/HWPX, ZIP manifest, EXIF, and **macOS download-origin domain (`kMDItemWhereFroms` xattr — domain only, zero paths/tokens)** extraction — **automatically redacting PII** (Korean RRN, phone numbers, emails, card/bank numbers, API keys) locally before sending snippets, and optionally renaming *only* unreadable filenames while keeping clear human names untouched.
- **Zero-Config Intelligence**: Learns soft folder preferences from your recent applied history (`Personal Style Memory`), guarantees sibling document versions & multi-format exports (`report.pdf` + `report.png`, `spec_v1.hwp` + `spec_final.hwp`) stay co-located, and safely flags byte-identical copies with `[dup]` (never deletes).
- **One Unified Engine from 5 to 5,000+ Files**: Every folder runs the same integer-ID planning engine — conservative local pattern clustering, unambiguous extension fast-track, deterministic timeline resolution, inline 1-call classification (`<= 40` unique files), few-shot grounded parallel batch classification (6 concurrent workers), **Self-Audit Micro-Split** (automatically breaking up overcrowded catch-all folders), O(1) TUI rendering, and an append-only WAL journal that applies thousands of moves in under a second.
- **Split-pane Before | After TUI**: Side-by-side preview (with responsive tabbed fallback under 100 columns), 2-depth auto-expanded collapsible folder tree with softened metadata and total folder sizes, cross-pane folder highlight, full **mouse click & wheel scroll** support, `?` shortcut cheat-sheet overlay, visual progress cards, `Space` folder folding & `t` per-file/per-folder staging toggles, **`e` inline destination editing** with live validation, and **`r` natural-language re-planning** that preserves your manual edits.
- **Transactional JSON journal & `tame undo`**: Every move is flushed incrementally to `~/.local/state/tame/history/<tx-id>.json`. `tame undo` runs all-or-nothing pre-checks, restores files in reverse order, and removes newly created empty folders without ever overwriting existing files.
- **Filesystem & macOS hardening**: Blocks path traversal (`..`), detects Unicode NFD/NFC and case-insensitive APFS collisions, never follows symlinks, and completely protects `.git`, `.DS_Store`, hidden files (by default), and macOS bundles (`.app`, `.pkg`, `.xcodeproj`, etc.).

---

## Install

### Homebrew (macOS & Linux)
```bash
brew tap osykdev/tap
brew trust --formula osykdev/tap/tame   # Required on newer Homebrew for third-party taps (or `brew trust osykdev/tap`)
brew install tame
```

### Go Install
```bash
go install github.com/osykdev/tame/cmd/tame@latest
```

### Build from Source
```bash
git clone https://github.com/osykdev/tame.git
cd tame
CGO_ENABLED=0 go build -o ./bin/tame ./cmd/tame
```

### Updating
`tame` checks GitHub Releases asynchronously on Home launch (via lightweight 302 redirect, zero startup delay) and displays an update banner immediately when a newer version is available. Press `U` on the Home screen or run:
```bash
tame update          # quiet inline spinner · auto-detects Homebrew or SHA-256 verified binary self-update
tame update --check  # check if a newer release is available without installing
```
Set `TAME_NO_UPDATE_CHECK=1` to disable automatic background update checks.

---

## Quick Start

### Option 1 — Interactive Launcher & First-Run Setup (Recommended)

Simply run `tame` with no arguments:
```bash
tame
```
- **First run:** Opens an interactive **LLM Setup Wizard** where you choose your provider (**OpenAI**, **Gemini**, **Ollama (Local · Free)**, **OpenRouter**, or **Custom**), enter your API key once (masked, saved per provider with `0600` permissions — skipped automatically on future visits), and select from a **live, searchable model list** fetched directly from the provider API.
- **Home Menu:** Once connected, choose from **Organize current folder**, **Choose a folder…** (`~/Downloads`, `~/Desktop`, directory browser, or custom path), **History & Undo**, or **LLM & Settings**.

### Option 2 — Direct CLI Usage & Manual Config

Initialize `~/.config/tame/config.yaml` via CLI if you prefer headless setup:
```bash
tame config init
```

**Local Ollama (free, 100% private, no API key required):**
```bash
tame config set base_url http://localhost:11434/v1
tame config set model qwen3.5:9b      # or gemma4:12b
```

**OpenAI / Gemini / OpenRouter (OpenAI-compatible):**
```bash
# OpenAI
export OPENAI_API_KEY="sk-..."        # or TAME_API_KEY
tame config set model gpt-6-luna

# Google Gemini (OpenAI-compatible endpoint)
# export GEMINI_API_KEY="..."
# tame config set base_url https://generativelanguage.googleapis.com/v1beta/openai
# tame config set model gemini-3.8-flash

# OpenRouter
# export OPENROUTER_API_KEY="sk-or-..."
# tame config set base_url https://openrouter.ai/api/v1
# tame config set model openai/gpt-6-luna
```

**Organize a folder directly:**
```bash
tame ~/Downloads
tame ~/Downloads -p "group receipts and invoices by year under finance/"
```

**Undo anytime:**
```bash
tame undo            # reverts the latest transaction
tame undo <tx-id>    # reverts a specific transaction
tame history         # inspect past transactions
```

---

## TUI Keybindings

| Key | Action |
|---|---|
| `←/→`, `h/l`, or `1/2/3` | Switch between the 3 proposed organization strategies (`1/3`, `2/3`, `3/3`) |
| `↑/↓` or `j/k` | Move cursor (Before & After panes stay synchronized; nested folders render as an indented tree) |
| `PgUp/PgDn` or `Ctrl+U/D` | Jump-scroll long file, model, or folder lists (`Home`/`End` for top/bottom) |
| `/` | Live search/filter by original filename, renamed filename, or folder (`Esc` to clear) |
| `f` | Toggle **renamed-only** filter to quickly inspect smart-renamed files (`Esc` to clear) |
| `x` | Keep original filename on a smart-renamed file while preserving its target folder (press again to restore) |
| `Space` / `C` | Collapse or expand the focused parent/child folder (`Space`, or click) or all folders at once (`C`) |
| `t` / `a` | Stage/unstage a file, folder, or entire nested folder subtree (`t`), or toggle all valid moves (`a`) |
| `e` | Edit destination folder inline (or full path for smart-renamed files, or batch-rename a folder/subtree) with live validation |
| `r` | Refine the active strategy with a follow-up prompt (shows token estimate first; preserves manual edits & toggles) |
| `Tab` | Switch pane focus (or autocomplete custom folder paths in the Folder Picker) |
| `Enter` | Open 1-step apply confirmation (`Enter`/`y` applies staged moves atomically; `Esc`/`n` cancels) |
| `u` *(Done)* | Immediately undo the transaction you just applied |
| `q` / `Esc` | Clear active filter, return to menu, cancel an in-flight LLM request, or quit without touching disk |
| `?` | Open the centered Keyboard & Mouse Shortcuts cheat-sheet overlay |
| `Mouse` | Scroll panes with wheel, click strategy tabs (`1/3`, `2/3`, `3/3`) to switch, click folders to fold/expand |
| `U` *(Home)* | Check for updates and run `tame update` when a new release is available |

---

## Headless & Scripting Mode

`tame` shares the exact same validation and execution engine in non-interactive mode:

```bash
# Preview plan as JSON (ideal for scripts & CI)
tame ~/Downloads --dry-run --json

# Apply directly without TUI (aborts all-or-nothing on any conflict)
tame ~/Downloads --yes              # applies option 1 by default
tame ~/Downloads --yes --option 2   # applies option 2

# Opt-in flags (off by default for maximum safety)
tame ~/Downloads --deep             # locally peek inside unreadable files (PDF/HWP/Office/ZIP/EXIF) with PII redaction
tame ~/Downloads --smart-rename     # rename only unreadable filenames (Safari.pdf, 1.pdf) while keeping clear names intact
tame ~/Downloads --no-reuse-existing # ignore existing directories and organize into completely fresh folders
tame ~/Downloads --recursive        # include subdirectories
tame ~/Downloads --rename           # allow renaming all filenames in addition to folder moves
tame ~/Downloads --include-hidden   # include dotfiles (.git & .DS_Store remain always protected)
tame ~/Downloads --max-files 10000  # override default 5,000-file safety cap
```

---

## Safety Guarantees

1. **Default depth=1, move-only**: By default, `tame` only moves top-level files and preserves original filenames. Existing subfolders are never entered unless `--recursive` is passed.
2. **Never deletes**: `tame` has no delete operation. Undo only removes empty directories that `tame` itself created.
3. **Never overwrites**: Both planning and pre-apply/pre-undo checks reject any destination that already exists on disk (including macOS NFD/NFC and case-insensitive APFS collisions).
4. **Incremental journaling**: Each move is persisted to disk immediately so even an interrupted run (`Ctrl+C`) leaves a `partial` journal that `tame undo` can roll back cleanly.

---

## Architecture

```text
tame/
├── cmd/tame/          # Entrypoint
├── internal/
│   ├── cli/           # Cobra commands & headless runners
│   ├── config/        # XDG YAML config + env precedence
│   ├── scanner/       # Metadata extractor & protection filters
│   ├── peek/          # Pure-Go Deep Peek (PDF/HWP/Office/ZIP/EXIF) & local PII redactor
│   ├── llm/           # Unified integer-ID planner, clustering, parallel batches & self-audit
│   ├── planner/       # Deterministic validator, live editor & refinement merger
│   ├── executor/      # Atomic mover, pre-flight checks & all-or-nothing undo
│   ├── history/       # Atomic XDG JSON journal store
│   ├── updater/       # Cached release check, Homebrew delegation & SHA-256 binary self-update
│   └── tui/           # Bubble Tea split-pane Before|After UI
└── demo/              # VHS recording script & demo fixture setup
```

---

## Development

```bash
go vet ./...
go test -race ./...
CGO_ENABLED=0 go build -o ./bin/tame ./cmd/tame
```

---

## License

MIT © 2026 osyk
