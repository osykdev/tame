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

Rule-based organizers work great for *"put every `.png` into `Images/`"*, but break down on messy real-world folders full of invoices, client specs, screenshots, and meeting notes. Meanwhile, most AI file organizers require heavy Python/Node runtimes, read file contents silently, or move files in bulk without fine-grained review.

`tame` treats directory cleanup like `git add -p` + `git commit` + `git revert`:

- **Single static binary (`CGO_ENABLED=0`)**: Instant startup, zero runtime dependencies, macOS & Linux ready.
- **Metadata-only & cost-transparent**: Shows file count, active model, and estimated tokens before any API call.
- **BYOK + Local-first**: One OpenAI-compatible HTTP client works with **Ollama**, **OpenAI**, **OpenRouter**, and **Gemini** (with automatic fallback from `json_schema` to `json_object` for local models).
- **3 Distinct Organization Strategies**: Proposes 3 non-overlapping folder structures per run (e.g., *By Topic*, *Numbered*, *By Timeline*) adapted to your files — flip through them instantly with `←`/`→` while keeping `Before` synchronized.
- **Split-pane Before | After TUI**: Side-by-side preview (with responsive tabbed fallback under 100 columns), `Space` per-file/per-folder staging toggles, **`e` inline destination editing** with live validation, and **`r` natural-language re-planning** that preserves your manual edits.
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
tame config set model qwen2.5:7b
```

**OpenAI / OpenRouter / Gemini (OpenAI-compatible):**
```bash
export OPENAI_API_KEY="sk-..."   # or TAME_API_KEY
# Optional overrides:
# tame config set base_url https://openrouter.ai/api/v1
# tame config set model openai/gpt-4o-mini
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
| `←/→` or `h/l` | Switch between the 3 proposed organization strategies (`1/3`, `2/3`, `3/3`) |
| `↑/↓` or `j/k` | Move cursor (Before & After panes stay synchronized across all 3 strategies) |
| `Space` | Stage/unstage a file or an entire destination folder |
| `c` | Collapse / expand a destination folder |
| `a` | Toggle all valid moves |
| `e` | Edit destination folder inline (or batch-rename a folder group) with live validation |
| `r` | Refine the active strategy with a follow-up prompt (shows token estimate first; preserves manual edits & toggles) |
| `Tab` | Switch pane focus (or switch Before/After view on narrow `< 100` col terminals) |
| `Enter` | Apply staged moves from the active strategy atomically |
| `q` / `Esc` | Quit without touching disk |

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
tame ~/Downloads --recursive        # include subdirectories
tame ~/Downloads --rename           # allow filename renaming in addition to folder moves
tame ~/Downloads --include-hidden   # include dotfiles (.git & .DS_Store remain always protected)
tame ~/Downloads --max-files 1000   # override default 500-file safety cap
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
│   ├── llm/           # Stdlib net/http OpenAI-compatible client & token estimator
│   ├── planner/       # Deterministic validator, live editor & refinement merger
│   ├── executor/      # Atomic mover, pre-flight checks & all-or-nothing undo
│   ├── history/       # Atomic XDG JSON journal store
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
