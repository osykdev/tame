package llm

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

const (
	// MinClusterSize is the minimum number of files sharing an identical normalized
	// filename template, extension, and year required to form a local pattern cluster.
	MinClusterSize = 4

	// MaxStage1Clusters caps how many pattern clusters are sent to Stage 1 taxonomy design.
	// Overflow smaller clusters are unwrapped back into UniqueIndices for Stage 2 classification.
	MaxStage1Clusters = 60

	// MaxStage1SampleFiles caps stratified unique-file samples sent to Stage 1 taxonomy design.
	MaxStage1SampleFiles = 80
)

// PatternCluster represents a conservative local cluster of repetitive machine-generated files.
type PatternCluster struct {
	ID           string   `json:"id"`
	Pattern      string   `json:"pattern"`
	Ext          string   `json:"ext"`
	Year         int      `json:"year"`
	Count        int      `json:"count"`
	Samples      []string `json:"samples"`
	EntryIndices []int    `json:"-"`
}

// ClusterSummary holds the deterministic Step-0 breakdown of a scanned directory.
type ClusterSummary struct {
	TotalFiles     int
	ClusteredFiles int
	Clusters       []PatternCluster
	UniqueIndices  []int
	ExtCounts      map[string]int
	YearCounts     map[int]int
}

var (
	reUUID          = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reSepDate       = regexp.MustCompile(`(?:19|20)\d{2}[-._](?:0[1-9]|1[0-2])[-._](?:0[1-9]|[12]\d|3[01])`)
	reCompactDate   = regexp.MustCompile(`(?:^|[^0-9])((?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01]))(?:[^0-9]|$)`)
	reTimeSeq       = regexp.MustCompile(`(?:[01]?\d|2[0-3])[-._:][0-5]\d[-._:][0-5]\d`)
	reHexToken      = regexp.MustCompile(`(?i)\b[0-9a-f]{8,}\b`)
	reDigits        = regexp.MustCompile(`\d+`)
	reYearInName    = regexp.MustCompile(`(?:^|[^0-9])((?:199\d|20\d{2}))(?:[^0-9]|$)`)
	reCompactYear   = regexp.MustCompile(`(?:^|[^0-9])((?:199\d|20\d{2}))(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])`)
)

// ExtractFileYear extracts a plausible 4-digit year (1990..2099) from the filename first,
// falling back to the file's UTC modification year.
func ExtractFileYear(nfcRelPath string, modTime time.Time) int {
	base := path.Base(nfcRelPath)
	if m := reCompactYear.FindStringSubmatch(base); len(m) >= 2 {
		if y, err := strconv.Atoi(m[1]); err == nil && y >= 1990 && y <= 2099 {
			return y
		}
	}
	if m := reYearInName.FindStringSubmatch(base); len(m) >= 2 {
		if y, err := strconv.Atoi(m[1]); err == nil && y >= 1990 && y <= 2099 {
			return y
		}
	}
	if !modTime.IsZero() {
		return modTime.UTC().Year()
	}
	return time.Now().UTC().Year()
}

// NormalizeFilenameTemplate turns a relative path into a conservative structural template
// by replacing dates, times, UUIDs/hashes, and digit sequences with typed placeholders while
// preserving all alphabetic, Hangul/CJK, and delimiter tokens verbatim.
func NormalizeFilenameTemplate(nfcRelPath string) (string, bool) {
	dir := path.Dir(nfcRelPath)
	base := path.Base(nfcRelPath)
	ext := strings.ToLower(path.Ext(base))
	stem := strings.TrimSuffix(base, path.Ext(base))

	s := reUUID.ReplaceAllString(stem, "<HEX>")
	s = reSepDate.ReplaceAllString(s, "<DATE>")
	// Replace compact YYYYMMDD dates while preserving surrounding non-digit boundaries.
	for {
		loc := reCompactDate.FindStringSubmatchIndex(s)
		if loc == nil {
			break
		}
		s = s[:loc[2]] + "<DATE>" + s[loc[3]:]
	}
	s = reTimeSeq.ReplaceAllString(s, "<TIME>")

	// Replace hex hashes (>= 8 hex chars that contain BOTH a digit and a hex letter a-f).
	s = reHexToken.ReplaceAllStringFunc(s, func(tok string) string {
		hasDigit, hasAlpha := false, false
		for _, r := range tok {
			if r >= '0' && r <= '9' {
				hasDigit = true
			} else if (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
				hasAlpha = true
			}
		}
		if hasDigit && hasAlpha {
			return "<HEX>"
		}
		return tok
	})

	s = reDigits.ReplaceAllString(s, "<NUM>")

	// Lowercase ASCII letters outside placeholders while preserving Hangul/CJK and placeholder casing.
	s = lowerOutsidePlaceholders(s)

	hasPlaceholder := strings.Contains(s, "<DATE>") ||
		strings.Contains(s, "<TIME>") ||
		strings.Contains(s, "<HEX>") ||
		strings.Contains(s, "<NUM>")

	tmpl := s + ext
	if dir != "." && dir != "" {
		tmpl = strings.ToLower(dir) + "/" + tmpl
	}
	return tmpl, hasPlaceholder
}

func lowerOutsidePlaceholders(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inTag := false
	for _, r := range s {
		if r == '<' {
			inTag = true
			b.WriteRune(r)
			continue
		}
		if r == '>' {
			inTag = false
			b.WriteRune(r)
			continue
		}
		if !inTag && r <= unicode.MaxASCII {
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// BuildClusterSummary performs fast, deterministic local pattern clustering over scan.Entries.
func BuildClusterSummary(scan *scanner.ScanResult) *ClusterSummary {
	summary := &ClusterSummary{
		ExtCounts:  make(map[string]int),
		YearCounts: make(map[int]int),
	}
	if scan == nil || len(scan.Entries) == 0 {
		return summary
	}

	summary.TotalFiles = len(scan.Entries)

	type groupBucket struct {
		pattern string
		ext     string
		year    int
		indices []int
	}
	groups := make(map[string]*groupBucket)
	var unclustered []int

	for i, e := range scan.Entries {
		nfcRel := norm.NFC.String(e.RelPath)
		ext := strings.ToLower(e.Ext)
		extKey := ext
		if extKey == "" {
			extKey = "(no_ext)"
		}
		summary.ExtCounts[extKey]++

		year := ExtractFileYear(nfcRel, e.ModTime)
		summary.YearCounts[year]++

		tmpl, hasPlaceholder := NormalizeFilenameTemplate(nfcRel)
		if !hasPlaceholder {
			unclustered = append(unclustered, i)
			continue
		}

		key := fmt.Sprintf("%s|%s|%d", tmpl, ext, year)
		gb, ok := groups[key]
		if !ok {
			gb = &groupBucket{
				pattern: tmpl,
				ext:     ext,
				year:    year,
			}
			groups[key] = gb
		}
		gb.indices = append(gb.indices, i)
	}

	var candidates []PatternCluster
	for _, gb := range groups {
		if len(gb.indices) < MinClusterSize {
			unclustered = append(unclustered, gb.indices...)
			continue
		}
		samples := pickSamples(scan, gb.indices, 3)
		candidates = append(candidates, PatternCluster{
			Pattern:      gb.pattern,
			Ext:          gb.ext,
			Year:         gb.year,
			Count:        len(gb.indices),
			Samples:      samples,
			EntryIndices: gb.indices,
		})
	}

	// Deterministic sort: largest clusters first, then pattern, then year.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Count != candidates[j].Count {
			return candidates[i].Count > candidates[j].Count
		}
		if candidates[i].Pattern != candidates[j].Pattern {
			return candidates[i].Pattern < candidates[j].Pattern
		}
		return candidates[i].Year < candidates[j].Year
	})

	if len(candidates) > MaxStage1Clusters {
		for _, overflow := range candidates[MaxStage1Clusters:] {
			unclustered = append(unclustered, overflow.EntryIndices...)
		}
		candidates = candidates[:MaxStage1Clusters]
	}

	for i := range candidates {
		candidates[i].ID = fmt.Sprintf("C%d", i+1)
		summary.ClusteredFiles += candidates[i].Count
	}

	sort.Ints(unclustered)
	summary.Clusters = candidates
	summary.UniqueIndices = unclustered
	return summary
}

func pickSamples(scan *scanner.ScanResult, indices []int, maxSamples int) []string {
	if len(indices) == 0 || maxSamples <= 0 {
		return nil
	}
	if len(indices) <= maxSamples {
		out := make([]string, 0, len(indices))
		for _, idx := range indices {
			out = append(out, norm.NFC.String(scan.Entries[idx].RelPath))
		}
		return out
	}
	// First, middle, last for broad coverage.
	picks := []int{indices[0], indices[len(indices)/2], indices[len(indices)-1]}
	out := make([]string, 0, len(picks))
	seen := make(map[int]bool, len(picks))
	for _, idx := range picks {
		if !seen[idx] {
			seen[idx] = true
			out = append(out, norm.NFC.String(scan.Entries[idx].RelPath))
		}
	}
	return out
}

// StratifiedSampleIndices picks up to maxSamples indices spread evenly across (ext, year) strata
// so Stage 1 taxonomy design observes the full diversity of unique filenames.
func StratifiedSampleIndices(scan *scanner.ScanResult, indices []int, maxSamples int) []int {
	if len(indices) <= maxSamples {
		out := make([]int, len(indices))
		copy(out, indices)
		return out
	}

	strata := make(map[string][]int)
	for _, idx := range indices {
		e := scan.Entries[idx]
		y := ExtractFileYear(norm.NFC.String(e.RelPath), e.ModTime)
		key := fmt.Sprintf("%s|%d", strings.ToLower(e.Ext), y)
		strata[key] = append(strata[key], idx)
	}

	keys := make([]string, 0, len(strata))
	for k := range strata {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]int, 0, maxSamples)
	pos := make(map[string]int, len(keys))
	for len(out) < maxSamples {
		added := false
		for _, k := range keys {
			if len(out) >= maxSamples {
				break
			}
			p := pos[k]
			if p < len(strata[k]) {
				out = append(out, strata[k][p])
				pos[k] = p + 1
				added = true
			}
		}
		if !added {
			break
		}
	}
	sort.Ints(out)
	return out
}
