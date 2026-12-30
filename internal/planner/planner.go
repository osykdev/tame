package planner

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/osykdev/tame/internal/peek"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

// OpStatus describes the validation state of an Operation.
type OpStatus string

const (
	StatusValid    OpStatus = "valid"
	StatusNoOp     OpStatus = "noop"
	StatusConflict OpStatus = "conflict"
	StatusInvalid  OpStatus = "invalid"
)

// Options controls validation behavior.
type Options struct {
	AllowRename     bool
	SmartRename     bool // Rename only opaque/unreadable filenames (e.g. Safari.pdf, 1202412.pdf) while keeping clear names verbatim.
	CaseInsensitive bool
}

// AllowFileRename reports whether opts permit renaming the file at fromRel.
func AllowFileRename(fromRel string, opts Options) bool {
	return opts.AllowRename || (opts.SmartRename && peek.IsOpaqueFilename(fromRel))
}

// IsRenamed reports whether an operation changes the file's basename (Unicode NFC normalized).
func IsRenamed(op Operation) bool {
	return norm.NFC.String(path.Base(op.From)) != norm.NFC.String(path.Base(op.To))
}

// DefaultOptions returns platform-appropriate planner defaults.
func DefaultOptions() Options {
	return Options{
		AllowRename:     false,
		CaseInsensitive: runtime.GOOS == "darwin" || runtime.GOOS == "windows",
	}
}

// RawOperation is an unvalidated move proposal returned by an LLM or external source.
type RawOperation struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

// Operation is a validated move entry inside a Plan.
type Operation struct {
	ID          string   `json:"id"`
	From        string   `json:"from"`
	To          string   `json:"to"`
	Reason      string   `json:"reason"`
	Selected    bool     `json:"selected"`
	UserEdited  bool     `json:"user_edited,omitempty"`
	UserToggled bool     `json:"user_toggled,omitempty"`
	Status      OpStatus `json:"status"`
	Warning     string   `json:"warning,omitempty"`
}

// Plan holds the full validated reorganization proposal for a directory.
type Plan struct {
	Title      string      `json:"title,omitempty"`
	Root       string      `json:"root"`
	Prompt     string      `json:"prompt,omitempty"`
	Summary    string      `json:"summary,omitempty"`
	Operations []Operation `json:"operations"`
	Warnings   []string    `json:"warnings,omitempty"`
}

// PlanInput bundles a named strategy proposal for BuildPlans.
type PlanInput struct {
	Title      string
	Summary    string
	Operations []RawOperation
	Warnings   []string
}

// BuildPlans validates multiple candidate strategies, drops structurally duplicate
// or synonym-identical partition plans, and filters out degenerate one-folder-per-file plans
// when healthier strategies exist.
func BuildPlans(scan *scanner.ScanResult, prompt string, inputs []PlanInput, opts Options) []*Plan {
	seenSig := make(map[string]bool, len(inputs))
	seenPartition := make(map[string]bool, len(inputs))
	candidates := make([]*Plan, 0, len(inputs))

	for _, in := range inputs {
		p := BuildPlan(scan, in.Summary, prompt, in.Operations, opts)
		if len(in.Warnings) > 0 {
			p.Warnings = append(p.Warnings, in.Warnings...)
		}
		title := strings.TrimSpace(in.Title)
		if title == "" {
			title = fmt.Sprintf("Option %d", len(candidates)+1)
		}
		p.Title = title

		sig := planSignature(p, opts.CaseInsensitive)
		if seenSig[sig] {
			continue
		}
		// Reject synonym-only duplicates (identical file clustering + identical naming style).
		partSig := partitionSignature(p, opts.CaseInsensitive)
		if seenPartition[partSig] {
			continue
		}
		seenSig[sig] = true
		seenPartition[partSig] = true
		candidates = append(candidates, p)
	}

	// Filter degenerate 1-folder-per-file plans if at least one well-grouped plan exists.
	healthy := make([]*Plan, 0, len(candidates))
	for _, p := range candidates {
		if !isDegenerateOnePerFile(p) {
			healthy = append(healthy, p)
		}
	}
	if len(healthy) > 0 {
		candidates = healthy
	}
	if len(candidates) > 3 {
		candidates = candidates[:3]
	}

	if len(candidates) == 0 && scan != nil {
		fallback := BuildPlan(scan, "No changes proposed.", prompt, nil, opts)
		fallback.Title = "Default"
		candidates = append(candidates, fallback)
	}
	return candidates
}

func isDegenerateOnePerFile(p *Plan) bool {
	moved := 0
	dirCounts := make(map[string]int)
	for _, op := range p.Operations {
		if op.Status == StatusNoOp || op.Status == StatusInvalid {
			continue
		}
		d := DestDir(op.To)
		if d == "." {
			continue
		}
		moved++
		dirCounts[d]++
	}
	// Only flag when a folder has >= 6 moved files and nearly every file got its own unique folder.
	if moved < 6 {
		return false
	}
	singletons := 0
	for _, c := range dirCounts {
		if c == 1 {
			singletons++
		}
	}
	return len(dirCounts) >= moved-1 && singletons >= moved-1
}

func planSignature(p *Plan, caseInsensitive bool) string {
	var b strings.Builder
	for _, op := range p.Operations {
		b.WriteString(NormalizeKey(op.From, caseInsensitive))
		b.WriteString("->")
		b.WriteString(NormalizeKey(op.To, caseInsensitive))
		b.WriteByte('\n')
	}
	return b.String()
}

// partitionSignature canonically encodes which files are grouped together plus whether
// folders use numbered prefixes (e.g. 01_...) or nested depth, catching synonym-only duplicates.
func partitionSignature(p *Plan, caseInsensitive bool) string {
	groups := make(map[string][]string)
	numbered := false
	nested := false
	for _, op := range p.Operations {
		d := NormalizeKey(DestDir(op.To), caseInsensitive)
		if hasNumberedPrefix(d) {
			numbered = true
		}
		if strings.Contains(d, "/") {
			nested = true
		}
		groups[d] = append(groups[d], NormalizeKey(op.From, caseInsensitive))
	}

	clusters := make([]string, 0, len(groups))
	for _, members := range groups {
		sort.Strings(members)
		clusters = append(clusters, strings.Join(members, ","))
	}
	sort.Strings(clusters)
	return fmt.Sprintf("num=%t|nest=%t|%s", numbered, nested, strings.Join(clusters, ";"))
}

func hasNumberedPrefix(dir string) bool {
	if len(dir) < 2 || dir[0] < '0' || dir[0] > '9' {
		return false
	}
	i := 0
	for i < len(dir) && dir[i] >= '0' && dir[i] <= '9' {
		i++
	}
	return i < len(dir) && (dir[i] == '_' || dir[i] == '-' || dir[i] == '.' || dir[i] == ' ')
}

// TreeGroup groups operations by destination directory for tree display.
type TreeGroup struct {
	Dir        string
	Operations []*Operation
}

// NormalizeKey produces a Unicode NFC (and optionally case-folded) key for collision checks.
func NormalizeKey(relPath string, caseInsensitive bool) string {
	k := norm.NFC.String(relPath)
	if caseInsensitive {
		k = strings.ToLower(k)
	}
	return k
}

// DestDir returns the slash-normalized destination directory for a relative path,
// using "." for files placed directly in Root.
func DestDir(relPath string) string {
	d := path.Dir(relPath)
	if d == "" {
		return "."
	}
	return d
}

// BuildPlan validates raw LLM operations against scan and produces a deterministic Plan.
func BuildPlan(scan *scanner.ScanResult, summary string, prompt string, raw []RawOperation, opts Options) *Plan {
	plan := &Plan{
		Root:       scan.Root,
		Prompt:     prompt,
		Summary:    summary,
		Operations: make([]Operation, 0, len(raw)),
		Warnings:   []string{},
	}

	known := make(map[string]scanner.FileEntry, len(scan.Entries))
	knownByKey := make(map[string]scanner.FileEntry, len(scan.Entries))
	for _, e := range scan.Entries {
		known[e.RelPath] = e
		knownByKey[NormalizeKey(e.RelPath, opts.CaseInsensitive)] = e
	}

	seenFrom := make(map[string]bool, len(raw))
	opIdx := 0

	for _, r := range raw {
		cleanFrom, err := cleanRelativePath(r.From)
		if err != nil {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("ignored invalid source path %q: %v", r.From, err))
			continue
		}

		entry, ok := known[cleanFrom]
		if !ok {
			if matched, okKey := knownByKey[NormalizeKey(cleanFrom, opts.CaseInsensitive)]; okKey {
				entry = matched
				ok = true
			}
		}
		if !ok {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("ignored unknown source path %q", r.From))
			continue
		}

		fromKey := NormalizeKey(entry.RelPath, opts.CaseInsensitive)
		if seenFrom[fromKey] {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("ignored duplicate proposal for %q", entry.RelPath))
			continue
		}
		seenFrom[fromKey] = true

		toStr := strings.TrimSpace(r.To)
		cleanedTo, err := cleanRelativePath(toStr)
		allowFileRename := AllowFileRename(entry.RelPath, opts)
		if err == nil && !allowFileRename {
			origBase := path.Base(entry.RelPath)
			if path.Base(cleanedTo) != origBase {
				dir := path.Dir(cleanedTo)
				if dir == "." {
					cleanedTo = origBase
				} else {
					cleanedTo = path.Join(dir, origBase)
				}
			}
		} else if err == nil && opts.SmartRename && !opts.AllowRename {
			// Enforce extension preservation for smart-renamed unreadable files.
			cleanedTo = preserveOriginalExt(entry.RelPath, cleanedTo)
		}

		opIdx++
		finalTo := toStr
		if err == nil {
			finalTo = cleanedTo
		}

		op := Operation{
			ID:       fmt.Sprintf("op-%03d", opIdx),
			From:     entry.RelPath,
			To:       finalTo,
			Reason:   strings.TrimSpace(r.Reason),
			Selected: true,
		}
		plan.Operations = append(plan.Operations, op)
	}

	// Preserve any scanned files omitted by the LLM as explicit unchanged entries
	// so Before/After stay 1:1 and users can still assign folders inline via `e`.
	omitted := 0
	for _, entry := range scan.Entries {
		fromKey := NormalizeKey(entry.RelPath, opts.CaseInsensitive)
		if seenFrom[fromKey] {
			continue
		}
		omitted++
		opIdx++
		plan.Operations = append(plan.Operations, Operation{
			ID:       fmt.Sprintf("op-%03d", opIdx),
			From:     entry.RelPath,
			To:       entry.RelPath,
			Reason:   "left in place (press e to assign folder or r to re-plan)",
			Selected: false,
		})
	}
	if omitted > 0 && len(raw) > 0 {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("LLM left %d file(s) unassigned (shown under ./ — press e to assign or r to re-plan)", omitted))
	}

	// Ensure deterministic order by source path.
	sort.Slice(plan.Operations, func(i, j int) bool {
		return plan.Operations[i].From < plan.Operations[j].From
	})
	for i := range plan.Operations {
		plan.Operations[i].ID = fmt.Sprintf("op-%03d", i+1)
	}

	Revalidate(plan, scan, opts)

	// No-ops default to unselected initially.
	for i := range plan.Operations {
		if plan.Operations[i].Status == StatusNoOp {
			plan.Operations[i].Selected = false
		}
	}

	return plan
}

// Revalidate re-checks every operation in plan against filesystem state and peer operations.
func Revalidate(plan *Plan, scan *scanner.ScanResult, opts Options) {
	// Pass 1: individual path validation, noop check, and disk collision check.
	for i := range plan.Operations {
		op := &plan.Operations[i]
		preservedNote := ""
		if strings.Contains(op.Warning, "preserved original filename") {
			preservedNote = op.Warning
		}
		op.Warning = preservedNote

		cleanedTo, err := cleanRelativePath(op.To)
		if err != nil {
			op.Status = StatusInvalid
			op.Warning = err.Error()
			continue
		}
		op.To = cleanedTo

		allowFileRename := AllowFileRename(op.From, opts)
		if !allowFileRename && NormalizeKey(path.Base(op.To), false) != NormalizeKey(path.Base(op.From), false) {
			op.Status = StatusInvalid
			op.Warning = "renaming files requires --rename"
			continue
		}

		if err := checkSymlinkAncestors(scan.Root, op.To); err != nil {
			op.Status = StatusInvalid
			op.Warning = err.Error()
			continue
		}

		if NormalizeKey(op.From, opts.CaseInsensitive) == NormalizeKey(op.To, opts.CaseInsensitive) {
			op.Status = StatusNoOp
			if op.Warning == "" {
				op.Warning = "unchanged"
			}
			continue
		}

		if existsOnDisk(scan.Root, op.To, opts.CaseInsensitive) {
			op.Status = StatusConflict
			op.Warning = "destination already exists on disk"
			continue
		}

		op.Status = StatusValid
	}

	// Pass 2: cross-operation collision detection among selected valid operations.
	destBuckets := make(map[string][]int)
	for i := range plan.Operations {
		op := &plan.Operations[i]
		if !op.Selected || op.Status != StatusValid {
			continue
		}
		key := NormalizeKey(op.To, opts.CaseInsensitive)
		destBuckets[key] = append(destBuckets[key], i)
	}

	for _, idxs := range destBuckets {
		if len(idxs) > 1 {
			for _, idx := range idxs {
				plan.Operations[idx].Status = StatusConflict
				plan.Operations[idx].Warning = "destination collides with another staged move"
			}
		}
	}
}

// ValidateEditInput checks a candidate inline edit string without mutating the plan.
// Returns the resolved relative destination path or a validation error.
func ValidateEditInput(scan *scanner.ScanResult, op Operation, input string, opts Options) (string, error) {
	trimmed := strings.TrimSpace(input)
	origBase := path.Base(op.From)

	var candidate string
	if !AllowFileRename(op.From, opts) {
		if trimmed == "" || trimmed == "." || trimmed == "/" {
			candidate = origBase
		} else {
			cleanedDir, err := cleanRelativePath(strings.TrimSuffix(trimmed, "/"))
			if err != nil {
				return "", err
			}
			candidate = path.Join(cleanedDir, origBase)
		}
	} else {
		cleaned, err := cleanRelativePath(trimmed)
		if err != nil {
			return "", err
		}
		if opts.SmartRename && !opts.AllowRename {
			cleaned = preserveOriginalExt(op.From, cleaned)
		}
		candidate = cleaned
	}

	if err := checkSymlinkAncestors(scan.Root, candidate); err != nil {
		return "", err
	}
	return candidate, nil
}

func preserveOriginalExt(fromRel, destRel string) string {
	origExt := path.Ext(fromRel)
	if origExt == "" {
		return destRel
	}
	newBase := path.Base(destRel)
	if strings.EqualFold(path.Ext(newBase), origExt) {
		return destRel
	}
	newBase = strings.TrimSuffix(newBase, path.Ext(newBase)) + origExt
	dir := path.Dir(destRel)
	if dir == "." {
		return newBase
	}
	return path.Join(dir, newBase)
}

// EditDestination applies an inline destination edit to a single operation and revalidates live.
func EditDestination(plan *Plan, scan *scanner.ScanResult, opID string, input string, opts Options) error {
	idx := findOpIndex(plan, opID)
	if idx < 0 {
		return fmt.Errorf("operation %s not found", opID)
	}

	candidate, err := ValidateEditInput(scan, plan.Operations[idx], input, opts)
	if err != nil {
		return err
	}

	plan.Operations[idx].To = candidate
	plan.Operations[idx].UserEdited = true
	plan.Operations[idx].Warning = ""
	if NormalizeKey(plan.Operations[idx].From, opts.CaseInsensitive) == NormalizeKey(candidate, opts.CaseInsensitive) {
		plan.Operations[idx].Selected = false
	} else {
		plan.Operations[idx].Selected = true
	}

	Revalidate(plan, scan, opts)
	return nil
}

// isDirOrDescendant reports whether destDir equals targetDir or is nested inside targetDir.
// Root (".") matches only root itself so renaming/toggling root does not sweep subfolders.
func isDirOrDescendant(destDir, targetDir string) bool {
	if targetDir == "." {
		return destDir == "."
	}
	return destDir == targetDir || strings.HasPrefix(destDir, targetDir+"/")
}

// RenameFolderGroup batch-renames the destination folder (and any nested subfolders under it)
// for all operations currently grouped under oldDir.
func RenameFolderGroup(plan *Plan, scan *scanner.ScanResult, oldDir string, newDirInput string, opts Options) error {
	trimmed := strings.TrimSpace(newDirInput)
	var cleanDir string
	if trimmed == "" || trimmed == "." {
		cleanDir = ""
	} else {
		c, err := cleanRelativePath(strings.TrimSuffix(trimmed, "/"))
		if err != nil {
			return err
		}
		if err := checkSymlinkAncestors(scan.Root, c); err != nil {
			return err
		}
		cleanDir = c
	}

	changed := false
	for i := range plan.Operations {
		curDir := DestDir(plan.Operations[i].To)
		if !isDirOrDescendant(curDir, oldDir) {
			continue
		}
		base := path.Base(plan.Operations[i].To)
		subRel := ""
		if oldDir != "." && curDir != oldDir {
			subRel = strings.TrimPrefix(curDir, oldDir+"/")
		}
		var nextDir string
		switch {
		case cleanDir != "" && subRel != "":
			nextDir = path.Join(cleanDir, subRel)
		case cleanDir != "":
			nextDir = cleanDir
		default:
			nextDir = subRel
		}
		if nextDir == "" {
			plan.Operations[i].To = base
		} else {
			plan.Operations[i].To = path.Join(nextDir, base)
		}
		plan.Operations[i].UserEdited = true
		plan.Operations[i].Warning = ""
		changed = true
	}

	if !changed {
		return fmt.Errorf("folder group %q not found", oldDir)
	}

	Revalidate(plan, scan, opts)
	return nil
}

// ToggleOperation flips Selected for one operation and marks UserToggled.
func ToggleOperation(plan *Plan, scan *scanner.ScanResult, opID string, opts Options) {
	idx := findOpIndex(plan, opID)
	if idx < 0 {
		return
	}
	if plan.Operations[idx].Status == StatusNoOp || plan.Operations[idx].Status == StatusInvalid {
		return
	}
	plan.Operations[idx].Selected = !plan.Operations[idx].Selected
	plan.Operations[idx].UserToggled = true
	Revalidate(plan, scan, opts)
}

// ToggleFolder toggles all non-noop operations under dir and any nested subfolders
// (if any is unselected, selects all; else unselects all).
func ToggleFolder(plan *Plan, scan *scanner.ScanResult, dir string, opts Options) {
	anyUnselected := false
	for i := range plan.Operations {
		op := &plan.Operations[i]
		if !isDirOrDescendant(DestDir(op.To), dir) || op.Status == StatusNoOp || op.Status == StatusInvalid {
			continue
		}
		if !op.Selected {
			anyUnselected = true
			break
		}
	}
	for i := range plan.Operations {
		op := &plan.Operations[i]
		if !isDirOrDescendant(DestDir(op.To), dir) || op.Status == StatusNoOp || op.Status == StatusInvalid {
			continue
		}
		op.Selected = anyUnselected
		op.UserToggled = true
	}
	Revalidate(plan, scan, opts)
}

// ToggleAll selects all non-noop/valid ops if any are unselected, otherwise unselects all.
func ToggleAll(plan *Plan, scan *scanner.ScanResult, opts Options) {
	anyUnselected := false
	for i := range plan.Operations {
		op := &plan.Operations[i]
		if op.Status == StatusNoOp || op.Status == StatusInvalid {
			continue
		}
		if !op.Selected {
			anyUnselected = true
			break
		}
	}
	for i := range plan.Operations {
		op := &plan.Operations[i]
		if op.Status == StatusNoOp || op.Status == StatusInvalid {
			continue
		}
		op.Selected = anyUnselected
		op.UserToggled = true
	}
	Revalidate(plan, scan, opts)
}

// MergeRefinedPlan merges a refined LLM proposal with the current plan while
// preserving all UserEdited destinations and UserToggled selections.
func MergeRefinedPlan(current *Plan, summary string, prompt string, refinedRaw []RawOperation, scan *scanner.ScanResult, opts Options) *Plan {
	merged := BuildPlan(scan, summary, prompt, refinedRaw, opts)
	merged.Title = current.Title

	prevByKey := make(map[string]Operation, len(current.Operations))
	for _, op := range current.Operations {
		prevByKey[NormalizeKey(op.From, opts.CaseInsensitive)] = op
	}

	present := make(map[string]bool, len(merged.Operations))
	for i := range merged.Operations {
		op := &merged.Operations[i]
		key := NormalizeKey(op.From, opts.CaseInsensitive)
		present[key] = true
		if prev, ok := prevByKey[key]; ok {
			if prev.UserEdited {
				op.To = prev.To
				op.UserEdited = true
				op.Reason = prev.Reason
			}
			if prev.UserToggled {
				op.Selected = prev.Selected
				op.UserToggled = true
			}
		}
	}

	// Keep any manually edited operations even if the refined LLM response omitted them.
	for _, prev := range current.Operations {
		key := NormalizeKey(prev.From, opts.CaseInsensitive)
		if !present[key] && (prev.UserEdited || prev.UserToggled) {
			merged.Operations = append(merged.Operations, prev)
		}
	}

	sort.Slice(merged.Operations, func(i, j int) bool {
		return merged.Operations[i].From < merged.Operations[j].From
	})
	for i := range merged.Operations {
		merged.Operations[i].ID = fmt.Sprintf("op-%03d", i+1)
	}

	Revalidate(merged, scan, opts)
	return merged
}

// GroupByDestDir organizes operations by destination directory in deterministic order.
func GroupByDestDir(plan *Plan) []TreeGroup {
	byDir := make(map[string][]*Operation)
	for i := range plan.Operations {
		op := &plan.Operations[i]
		d := DestDir(op.To)
		byDir[d] = append(byDir[d], op)
	}

	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	groups := make([]TreeGroup, 0, len(dirs))
	for _, d := range dirs {
		ops := byDir[d]
		sort.Slice(ops, func(i, j int) bool {
			return ops[i].From < ops[j].From
		})
		groups = append(groups, TreeGroup{Dir: d, Operations: ops})
	}
	return groups
}

// Stats returns counts of staged valid operations, staged conflicts/invalids, and total actionable ops.
func (p *Plan) Stats() (stagedValid int, stagedBlocked int, totalActionable int) {
	for _, op := range p.Operations {
		if op.Status == StatusNoOp {
			continue
		}
		totalActionable++
		if !op.Selected {
			continue
		}
		if op.Status == StatusValid {
			stagedValid++
		} else {
			stagedBlocked++
		}
	}
	return stagedValid, stagedBlocked, totalActionable
}

// RenamedCount returns the number of staged valid operations that also rename the filename.
func (p *Plan) RenamedCount() int {
	n := 0
	for _, op := range p.Operations {
		if op.Selected && op.Status == StatusValid && IsRenamed(op) {
			n++
		}
	}
	return n
}

func findOpIndex(plan *Plan, opID string) int {
	for i := range plan.Operations {
		if plan.Operations[i].ID == opID {
			return i
		}
	}
	return -1
}

func cleanRelativePath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("path cannot be empty")
	}
	if strings.ContainsRune(s, '\x00') {
		return "", errors.New("path contains null byte")
	}
	s = strings.ReplaceAll(s, "\\", "/")
	if strings.HasPrefix(s, "/") {
		return "", errors.New("absolute paths are not allowed")
	}
	if len(s) >= 2 && s[1] == ':' {
		return "", errors.New("drive-letter paths are not allowed")
	}

	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("path escapes target root directory")
	}

	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("path contains invalid segment")
		}
		if scanner.IsProtectedName(seg) {
			return "", fmt.Errorf("protected path segment %q is not allowed", seg)
		}
		if scanner.IsMacOSBundle(seg) {
			return "", fmt.Errorf("macOS bundle path %q is not allowed", seg)
		}
	}
	return cleaned, nil
}

func checkSymlinkAncestors(root string, relSlash string) error {
	segs := strings.Split(relSlash, "/")
	curr := root
	for _, seg := range segs {
		curr = filepath.Join(curr, seg)
		fi, err := os.Lstat(curr)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("inspect destination %q: %w", relSlash, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination %q crosses symbolic link", relSlash)
		}
	}
	return nil
}

func existsOnDisk(root string, relSlash string, caseInsensitive bool) bool {
	full := filepath.Join(root, filepath.FromSlash(relSlash))
	if _, err := os.Lstat(full); err == nil {
		return true
	}

	// Walk segment-by-segment checking Unicode NFC + optional case-insensitivity
	// so NFD/NFC or case collisions are caught deterministically across OSes.
	segs := strings.Split(relSlash, "/")
	curr := root
	for _, seg := range segs {
		entries, err := os.ReadDir(curr)
		if err != nil {
			return false
		}
		targetKey := NormalizeKey(seg, caseInsensitive)
		matchedName := ""
		for _, e := range entries {
			if NormalizeKey(e.Name(), caseInsensitive) == targetKey {
				matchedName = e.Name()
				break
			}
		}
		if matchedName == "" {
			return false
		}
		curr = filepath.Join(curr, matchedName)
	}
	return true
}
