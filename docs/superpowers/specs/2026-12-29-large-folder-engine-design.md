# Large-Folder Organization Engine Design (Approach B: Hybrid Clustering + 2-Stage Parallel Classification)

**Date:** 2026-12-29
**Status:** Draft (Pending User Approval)
**Target Release:** `v0.1.4` (bundled with quiet `tame update` spinner)

---

## 1. Intent & Why

The core value of `tame` is organizing directories too large and chaotic for a human to sort manually (hundreds to thousands of files in `~/Downloads`, desktop dumps, receipts, screenshots, and project archives) while preserving `tame`'s Git-style safety (`Plan → Interactive Before/After Diff & Edit → Atomic Apply → Guaranteed Undo`).

Today, `tame` hits four scaling walls above ~80–500 files:
1. `scanner.DefaultMaxFiles = 500` rejects larger folders outright unless `--max-files` is passed.
2. `llm.OpenAICompatClient` asks the LLM to echo every filename and reason verbatim in JSON (`{"from": "...", "to": "...", "reason": "..."}`), which explodes output tokens (~45 tokens/file/strategy), hits `finish_reason=length`, and risks the 90s timeout.
3. Above 80 files (`LargeFolderSinglePlanThreshold`), `tame` drops from 3 distinct strategies down to 1 strategy.
4. `tui` review rendering does linear scans (`findOp`, `findOpByFrom`, `countFolderOps`) per visible row, which degrades on multi-thousand-file plans.

This design solves all four walls so a 500–5,000+ file folder organizes accurately in seconds, keeps **3 distinct strategies**, stays cost-transparent, and remains responsive in the TUI.

---

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
- Support directories up to **5,000 eligible files by default** (still overridable via `--max-files`), scaling smoothly from 100 to 5,000+ files.
- Preserve **3 distinct, non-overlapping organizational strategies** (`←/→`) on large folders just like small folders.
- Eliminate output-token truncation and filename typos/hallucinations by using **integer-ID folder assignments** rather than echoing filenames.
- Dramatically reduce latency and token cost on real-world messy folders via **conservative local pattern clustering** + **concurrent batch classification**.
- Show **compression stats upfront in Preflight** and **real-time stage/batch progress** during `StatePlanning` (with instant `Esc` cancellation across all worker goroutines).
- Keep TUI scrolling and folder toggling **O(1) / 60fps smooth** even with 5,000 operations.

### Non-Goals
- Reading file contents (metadata-only privacy guarantee remains strictly intact).
- Replacing the existing fast single-call path for small folders (`<= 80` files).
- Distributed caching or persistent embeddings/vector databases (stay single static binary, zero external dependencies).

### Anti-Goals (Failure Conditions)
- **Aggressive clustering that merges unrelated topics:** Never lump `2025_계약서.pdf` and `2025_영수증.pdf` into one cluster just because both start with a year.
- **Cross-batch folder fragmentation:** Never let Batch 1 create `Receipts/` while Batch 2 creates `영수증/` or `Invoices/`. All batches must classify strictly against a single Stage-1 locked folder taxonomy.
- **Silent partial drops:** Every eligible scanned file must remain accounted for in the resulting `planner.Plan`; missing IDs from a batch fall back safely to root (`StatusNoOp`) with a visible warning rather than silently vanishing or crashing the entire run.
- **Overloading local Ollama:** Never fire 4 concurrent requests at `localhost:11434` where local inference serializes requests and risks per-request timeouts.

---

## 3. Approaches Considered

| Approach | Summary | Trade-offs | Decision |
|---|---|---|---|
| **A. 2-Stage Parallel ID Batching (No Clustering)** | Stage 1 designs 3 taxonomies from sample; Stage 2 classifies every single file in parallel chunks via integer IDs. | Highest per-file granularity, but sends 3,000 `IMG_xxxx.jpg` files through 30 redundant LLM calls (higher cost/latency). | Not chosen |
| **B. Hybrid Conservative Pattern Clustering + 2-Stage Parallel ID Classification** | Step 0 locally clusters strictly repetitive machine-generated filename patterns (keyed by template + ext + year); Stage 1 designs 3 taxonomies and assigns clusters; Stage 2 classifies remaining unique files in parallel integer-ID chunks. | Fast and cheap on repetitive dumps (screenshots/photos/installers) while preserving full semantic LLM judgment on every unique human filename and keeping 3 strategies consistent across batches. | **Chosen by user** |
| **C. Rule-Generation Only** | LLM emits regex/glob/ext rules from 100 samples; Go applies locally to all files. | Instant & cheapest, but breaks on irregular real-world human filenames (`Coupang.pdf`, `수강확인서.pdf`, `예비군_소집통지서.pdf`). | Not chosen |

---

## 4. Architecture & Pipeline Design

### 4.1 Routing Threshold & Scanner Cap
- **`scanner.DefaultMaxFiles`:** Raise from `500` → **`5000`** (still overridable via `--max-files` or `config.yaml`).
- **Existing `config.yaml` migration (our call):** Prior versions (`v0.1.0`–`v0.1.3`) automatically wrote `max_files: 500` into `~/.config/tame/config.yaml` during setup/init. To ensure existing users automatically benefit from the new `5000` cap on upgrade, `config.Load` treats a persisted value equal to the legacy default (`500`) as `5000` (while preserving any other explicitly chosen value like `200`, `1000`, or `10000`), and `config.Save` omits `max_files` when equal to the default (`omitempty`) unless explicitly set.
- **Small folder path (`<= 80` files):** Keep the existing single-call 3-strategy path in `internal/llm/client.go` unchanged.
- **Large folder path (`> 80` files):**
  - Default (`AllowRename == false`): Run the **Hybrid 3-Stage Pipeline (Step 0 + Stage 1 + Stage 2)** below.
  - Opt-in `--rename` (`AllowRename == true`, `> 80` files): Keep Step 0 clustering active (so repetitive machine-generated patterns like 600 `IMG_####.HEIC` files stay fast and verbatim) and run Stage 1 (1 focused taxonomy) + Stage 2 chunked rename batches (50 unique files/chunk against locked Stage-1 folders). During `r` refinement with `AllowRename == true`, also use the 50-file rename batcher so renamed filenames can be refined consistently.

---

### 4.2 Step 0: Conservative Local Pattern Clustering (`internal/llm/cluster.go`)

Pure Go, deterministic, runs in `< 10ms` for 5,000 files.

#### Template Normalization
For each `scanner.FileEntry`:
1. Normalize `RelPath` to Unicode NFC. (When `--recursive` is enabled, include the parent directory prefix in the template so files from different subdirectories are not blindly merged unless they share the same directory.)
2. Extract the base stem (without extension) and normalize tokens left-to-right:
   - ISO/compact dates (`YYYY-MM-DD`, `YYYY.MM.DD`, `YYYY_MM_DD`, `YYYYMMDD` with plausible year `1990..2099`) → `<DATE>`
   - Time sequences (`HH.MM.SS`, `HH_MM_SS`, `HH-MM-SS`, or `at <NUM>.<NUM>.<NUM>`) → `<TIME>`
   - UUIDs (`8-4-4-4-12` hex) and long hex strings (`>= 8` hex chars containing at least one digit) → `<HEX>`
   - Remaining digit runs (`\d+`) → `<NUM>`
   - Lowercase ASCII letters; preserve Hangul/CJK words and punctuation verbatim.
3. Extract **year bucket**:
   - First 4-digit plausible year (`1990..2099`) found in the filename; fallback to `entry.ModTime.UTC().Year()`.
4. **Cluster key:** `fmt.Sprintf("%s|%s|%d", template, strings.ToLower(entry.Ext), year)`.

#### Conservative Qualification Rules
A group becomes a **Pattern Cluster** ONLY IF:
1. Group size **`>= 4`** (`MinClusterSize = 4`), **AND**
2. Its `template` contains at least one dynamic placeholder (`<DATE>`, `<TIME>`, `<HEX>`, or `<NUM>`).
   - Files with identical templates containing no placeholder cannot occur in flat mode anyway, and in recursive mode are kept individual unless patterned.
3. **Max clusters sent to Stage 1:** Up to **`60`** largest clusters (by file count). Any smaller overflow clusters beyond 60 are unwrapped back into `UniqueFiles` so Stage 1 stays compact and bounded.

#### Output of Step 0 (`ClusterSummary`)
- `Clusters []PatternCluster`: sorted descending by file count, IDs `"C1"`, `"C2"`, … Each has `ID`, `Pattern`, `Ext`, `Year`, `Count`, `Samples` (up to 3 NFC filenames: first, middle, last), and `EntryIndices []int` (indices into `scan.Entries`).
- `UniqueIndices []int`: sorted indices into `scan.Entries` for all files not in a qualifying cluster.
- `ExtCounts map[string]int` and `YearCounts map[int]int`: aggregate folder profile.

*Why year is part of the cluster key:* Including `year` guarantees that Option 3 ("By Timeline / Year") can assign `IMG_<NUM>.heic (2024)` to `2024년/` and `IMG_<NUM>.heic (2026)` to `2026년/` accurately with zero extra LLM calls.

---

### 4.3 Stage 1: Taxonomy Design & Cluster Assignment (1 LLM Call)

#### Input Payload (bounded ~1,500–3,500 input tokens regardless of total file count)
```json
{
  "folder_language": "Korean",
  "total_files": 1240,
  "existing_dirs": ["기존폴더"],
  "ext_counts": {".png": 412, ".heic": 520, ".pdf": 180, ".docx": 45},
  "year_counts": {"2024": 310, "2025": 540, "2026": 390},
  "clusters": [
    {"id": "C1", "pattern": "img_<NUM>.heic", "ext": ".heic", "year": 2025, "count": 320, "samples": ["IMG_4001.HEIC", "IMG_4180.HEIC", "IMG_4320.HEIC"]}
  ],
  "sample_unique_files": [
    {"name": "Coupang.pdf", "ext": ".pdf", "year": 2026}
  ],
  "instruction": ""
}
```
- `sample_unique_files`: Stratified sample of up to **80** unique files (round-robin across extensions and years so rare but important categories like `.json` or `.pptx` are represented).

#### Output Schema (`tame_large_taxonomy`)
- Produces **3 distinct strategies** (`options`, length 3) following the exact same English-title / native-`folder_language` / non-duplicate rules as small folders:
  ```json
  {
    "options": [
      {
        "title": "By Topic",
        "summary": "Grouped into clear subject domains",
        "folders": [
          {"name": "사진_미디어", "desc": "Photos and camera captures"},
          {"name": "스크린샷", "desc": "Screen captures"},
          {"name": "결제_영수증", "desc": "Receipts and orders"}
        ],
        "cluster_assignments": [
          {"cluster_id": "C1", "folder_idx": 0}
        ]
      }
    ]
  }
  ```
- `folder_idx`: `0..len(folders)-1`, or **`-1`** to keep files at root (`"."`).
- **Validation, Sanitization & Omitted Clusters:**
  - Sanitize folder names (reject `..`, absolute paths, `.git`, `.DS_Store`, macOS bundles); drop duplicate/empty folder entries.
  - If Stage 1 omits any cluster ID from `cluster_assignments` in any option, retry Stage 1 once if `> 20%` of clusters were omitted; otherwise unwrap the omitted cluster's `EntryIndices` into `UniqueIndices` so Stage 2 classifies those files cleanly across all 3 options.
  - If `len(UniqueIndices) == 0` after validation (100% of files covered by assigned clusters), **skip Stage 2 completely** — total work finishes in 1 LLM call!

---

### 4.4 Stage 2: Parallel Integer-ID Classification (Concurrent Worker Pool)

Runs only for `UniqueIndices` (if non-empty).

#### Chunking & Concurrency
- **Chunk size (`BatchSize`):** `100` unique files per request.
- **Concurrency:**
  - Cloud endpoints (OpenAI, Gemini, OpenRouter, non-local Custom): **`4` concurrent workers**.
  - Local endpoints (`config.IsLocalURL(c.BaseURL)` — e.g. Ollama, LM Studio): **`1` worker** (sequential) so local inference doesn't contend or time out.
- **Context cancellation:** Shared `ctx` passed to every worker; pressing `Esc` cancels all in-flight HTTP calls immediately.

#### Compact Request Payload (~1,200–2,000 input tokens per batch)
Sends the locked Stage-1 folder definitions for all 3 options (`title` + indexed `folders` with `name` and `desc`), plus the chunk's files with local integer IDs `0..len(chunk)-1`:
```json
{
  "options": [
    {"idx": 0, "title": "By Topic", "folders": ["0: 사진_미디어 (Photos)", "1: 결제_영수증 (Receipts)"]},
    {"idx": 1, "title": "Numbered", "folders": ["0: 01_업무_문서 (...)", "1: 02_결제_영수증 (...)"]},
    {"idx": 2, "title": "By Timeline", "folders": ["0: 2024년", "1: 2025년", "2: 2026년"]}
  ],
  "files": [
    {"id": 0, "p": "Coupang.pdf", "y": 2026},
    {"id": 1, "p": "수강확인서.pdf", "y": 2025}
  ]
}
```

#### Compact Response Schema (`tame_batch_assign`, ~900–1,100 output tokens for 100 files × 3 strategies!)
```json
{
  "assignments": [
    {"id": 0, "f": [1, 1, 2]},
    {"id": 1, "f": [0, 0, 1]}
  ]
}
```
- `f` is an array of length `len(options)` giving the `folder_idx` (`-1` for root, `0..K-1` for folder) for each strategy simultaneously!
- **Mapping back in Go:**
  - Look up `entry := scan.Entries[entryIdx]`.
  - Never trust LLM to reproduce filenames: compute `To = path.Join(folderName, path.Base(entry.RelPath))` (or `entry.RelPath` when `folder_idx == -1`), preserving exact on-disk filenames (including macOS NFD bytes) verbatim!
  - Set `Reason` from the Stage-1 folder's `desc` (and for clustered files: `"Pattern <pattern> · <desc>"`).

#### Resilience, Hard-Failure Policy & Warning Propagation
- **Fatal / Hard-Failure Policy (fail-fast for `--yes` safety):**
  - Auth/config errors (401/403/404), context cancellation (`Esc`), Stage 1 failure, or **any Stage 2 batch that still fails after retries** immediately cancels sibling workers and returns an error from `Plan()` (`StateError` in TUI, non-zero exit in CLI). `tame` never silently applies a half-failed batch in `--yes` mode.
- **Transient HTTP errors (429 / 500 / 502 / 503 / 504):** Retry up to 2 times per batch with exponential backoff (`1s`, `2s`), honoring `ctx.Done()`.
- **Missing or out-of-range IDs inside an otherwise valid batch response:**
  - If a batch returns `< 80%` of its requested file IDs, retry that batch once (if still `< 80%`, treat as hard batch failure).
  - Any remaining omitted or out-of-range individual IDs (`<= 20%`) default safely to root (`-1` → `StatusNoOp`) and attach an explicit warning string propagated via `PlanOption.Warnings` → `planner.PlanInput.Warnings` → `Plan.Warnings` (`"N file(s) were left at root because batch classification omitted them"`).
- **Schema fallback:** Uses the same `json_schema` → `json_object` → plain JSON + temperature-stripping fallback already proven in `planOnce`.

---

### 4.5 Refinement (`r` Key) on Large Folders
When `req.CurrentPlan != nil` and `len(scan.Entries) > LargeFolderSinglePlanThreshold`:
- **Sticky current-folder context:**
  - Stage 1 (single-option refinement mode) receives the current folder list + file counts, each pattern cluster's current dominant folder (`cur_folder`), stratified sample unique files with their current folder, and `refinement_instruction` → returns 1 updated folder taxonomy + cluster assignments.
  - Stage 2 includes each unique file's current folder index (`{"id": 0, "p": "Coupang.pdf", "y": 2026, "cur": "기타"}`) so incremental refinements like *"merge Receipts/ and Invoices/ into Finance/"* or *"move only PDFs out of Misc/"* preserve unrelated folders instead of reshuffling everything from scratch. (If `AllowRename == true`, Stage 2 uses the 50-file rename batcher.)
- Merge into the existing plan via `planner.MergeRefinedPlan`, preserving all `UserEdited` and `UserToggled` entries exactly as before!

---

### 4.6 Token Estimation, Progress UI, and TUI Scaling

1. **Accurate Token Estimate (`EstimateTokens`):**
   - When `len(scan.Entries) > LargeFolderSinglePlanThreshold`: run Step 0 locally (`BuildClusterSummary`) and compute Stage-1 input/output estimate + `numBatches × perBatch` estimate so `StatePreflight` and `--dry-run --json` remain honest before any API call.
2. **Preflight Transparency (`viewPreflight`):**
   - When Step 0 finds pattern clusters on a large folder, display a concise line:
     `Large-folder mode : 12 pattern clusters (980 files) · 260 unique files (3 parallel batches)`
3. **Real-Time Planning Progress (`PlanProgress`):**
   - Add `OnProgress func(PlanProgress)` to `llm.PlanRequest` with fields `Stage` (`"taxonomy"` / `"classify"`), `Message`, `CompletedBatches`, `TotalBatches`, `ClassifiedFiles`, `TotalUniqueFiles`.
   - In `StatePlanning`, display live stage & batch progress alongside the spinner and elapsed timer:
     `⠋ Stage 2/2 · Classifying unique files · batch 2/3 (200/260) (6s)`
   - In headless CLI (`--dry-run` / `--yes`, non-`--json`), print concise progress to `stderr`.
4. **TUI Review O(1) Performance & Collapsed Overview (`internal/tui/review.go`):**
   - Add cached lookup maps on `Model`: `opByID map[string]*planner.Operation`, `opByFrom map[string]*planner.Operation`, and `folderCounts map[string]int`, rebuilt inside `rebuildAfterRows()` / `switchPlan()`.
   - When initial `len(m.plan.Operations) > 150`, default-collapse destination folders in `After` across all strategies so the user immediately sees the clean folder summary (`▸ 사진_미디어/ (520)`, `▸ 스크린샷/ (412)`, …).
   - **Focus & sync rule (preserving `focus = paneBefore`):** `StateReview` still opens with initial focus on `Before` (as requested previously). When `After` has collapsed folders, `syncAfterFromBefore()` highlights the destination folder row **without forcefully expanding a 500-file folder** on entry or `←/→` strategy switches; users expand/collapse folders intentionally with `c` (in `After`) or expand automatically when entering inline edit (`e`).

---

## 5. Key Calls Made (For User Confirmation)

1. **Default safety cap raised to `5,000` files** (`scanner.DefaultMaxFiles = 5000`; still overridable with `--max-files`), with automatic upgrade of legacy auto-saved `max_files: 500` in existing `~/.config/tame/config.yaml` files.
2. **Keep 3 strategies upfront even on large folders:** Thanks to integer-ID encoding (`{"id":0,"f":[0,2,1]}`), generating all 3 strategies in Stage 2 adds almost zero extra latency or tokens compared to 1 strategy, preserving `tame`'s core UX.
3. **Fail-fast batch error policy:** Any Stage 2 batch that fails after retries cancels sibling workers and aborts `Plan()` rather than silently returning an incomplete plan (protecting `--yes` automation). Minor missing IDs (`<= 20%`) inside a valid batch fall back to root with an explicit plan warning.
4. **Default-collapse `After` folders when `> 150` files while keeping `Before` initial focus:** `syncAfterFromBefore()` highlights the matching collapsed folder row without blowing open 500+ rows on entry or `←/→` tab switches; `c` toggles fold and `e` expands on demand.
5. **Sticky current-folder context on large `r` refinements:** Stage 1 & Stage 2 include each item's current folder so follow-up prompts merge/adjust targeted folders without randomly reshuffling untouched folders.
6. **Local Ollama concurrency = 1, Cloud concurrency = 4:** Prevents local GPU/CPU contention while giving ~4× speedup on OpenAI/Gemini/OpenRouter.
7. **Small folders (`<= 80` files) stay on the existing single-call path:** Zero regression risk for small folders and keeps rich per-file custom reasons for small directories.

---

## 6. Left to the Builder

- Exact regex/tokenizer implementation details for `cluster.go` date/time/hex/number normalization (as long as conservative rules and unit tests cover macOS screenshots, `IMG_####`, `KakaoTalk_YYYYMMDD_HHMMSS`, pure-numeric PDFs, Korean/English mixed names, and non-merging of distinct topic stems).
- Exact Bubble Tea channel/message wiring for streaming `PlanProgress` updates into `Model.Update`.
- Exact unit/benchmark test fixtures (e.g., 1,000-file and 5,000-file synthetic directories verifying clustering speed, 3-strategy assembly, missing-ID fallback, cancellation, and O(1) TUI rendering).
