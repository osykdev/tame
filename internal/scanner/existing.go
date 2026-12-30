package scanner

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const (
	maxProfiledTopDirs       = 40
	maxProfiledSubdirsPerDir = 15
	maxTotalDirProfiles      = 80
	maxSampleFilesPerDir     = 4
)

// ExistingDirProfile summarizes an existing directory (depth 1 or 2) inside the target root
// using metadata only (file contents are never read).
type ExistingDirProfile struct {
	RelPath         string   `json:"rel_path"`
	Depth           int      `json:"depth"`
	FileCount       int      `json:"file_count"`
	SubdirCount     int      `json:"subdir_count,omitempty"`
	SampleFiles     []string `json:"sample_files,omitempty"`
	TopExts         []string `json:"top_exts,omitempty"`
	Protected       bool     `json:"protected,omitempty"`       // True for code/project repos (.git, package.json, go.mod, etc.)
	IsGeneric       bool     `json:"is_generic,omitempty"`      // True for vague placeholders (temp, 새 폴더, etc.)
	IsOutlier       bool     `json:"is_outlier,omitempty"`      // True when top-level dir does not follow the dominant root naming convention (e.g. "stitch" next to "01_DOCUMENT".."04_FILES")
	ChildConvention string   `json:"child_convention,omitempty"` // Detected naming convention among this folder's depth-2 children, if any
}

// NamingConvention describes a consistent directory naming pattern detected across
// meaningful (non-protected, non-generic) top-level existing folders.
type NamingConvention struct {
	Pattern    string   `json:"pattern"`               // e.g. "numbered", "bracket_prefix", "year", "nested"
	NextPrefix string   `json:"next_prefix,omitempty"` // e.g. "05_" when 01_..04_ exist
	CaseStyle  string   `json:"case_style,omitempty"`  // "UPPER", "Title Case", "lower", "Korean", "Mixed"
	HasNesting bool     `json:"has_nesting,omitempty"`
	Backbone   []string `json:"backbone,omitempty"`    // Exemplar top-level dirs forming this convention (e.g. ["01_DOCUMENT", "02_IMAGE", "03_MUSIC", "04_FILES"])
	Summary    string   `json:"summary"`               // concise human/LLM summary, e.g. `"01_..." UPPER (next: 05_)`
}

var projectMarkerFiles = map[string]struct{}{
	".git":               {},
	".hg":                {},
	".svn":               {},
	"package.json":       {},
	"go.mod":             {},
	"cargo.toml":         {},
	"pyproject.toml":     {},
	"requirements.txt":   {},
	"pom.xml":            {},
	"build.gradle":       {},
	"build.gradle.kts":   {},
	"cmakelists.txt":     {},
	"gemfile":            {},
	"composer.json":      {},
	"pubspec.yaml":       {},
	"package.swift":      {},
	"node_modules":       {},
	".venv":              {},
	"venv":               {},
}

var reGenericDirName = regexp.MustCompile(`(?i)^(?:new\s*folder|untitled(?:\s*folder)?|temp|tmp|misc|etc|other|others|old|backup|test|testing|stuff|files|data|downloads?|desktop|새\s*폴더|이름\s*없는\s*폴더|임시|기타|백업|테스트|자료|파일|폴더)(?:[\s._\-()]*\d*)?$`)
var reNumericOnlyDir = regexp.MustCompile(`^[\d\s._\-()]+$`)
var reNumberedPrefix = regexp.MustCompile(`^(\d{1,3})([_\-. ]+)(.+)$`)
var reBracketPrefix = regexp.MustCompile(`^\[([^\]]+)\]\s*(.+)$`)
var reYearDir = regexp.MustCompile(`^(199\d|20\d{2})(년|年)?$`)

// IsGenericDirName reports whether a folder name is a vague placeholder (e.g. "새 폴더", "temp", "etc").
func IsGenericDirName(name string) bool {
	s := strings.TrimSpace(norm.NFC.String(filepath.Base(name)))
	if s == "" {
		return true
	}
	if reYearDir.MatchString(s) {
		return false
	}
	return reGenericDirName.MatchString(s) || reNumericOnlyDir.MatchString(s)
}

func isProjectMarker(name string) bool {
	low := strings.ToLower(name)
	if _, ok := projectMarkerFiles[low]; ok {
		return true
	}
	return IsMacOSBundle(name)
}

// ReusableDirProfiles returns non-protected existing directories eligible for reuse.
func (r *ScanResult) ReusableDirProfiles() []ExistingDirProfile {
	if r == nil || len(r.ExistingDirProfiles) == 0 {
		return nil
	}
	out := make([]ExistingDirProfile, 0, len(r.ExistingDirProfiles))
	for _, p := range r.ExistingDirProfiles {
		if !p.Protected {
			out = append(out, p)
		}
	}
	return out
}

// profileExistingDirs inspects top-level existing directories and their depth-2 subfolders
// (metadata only) to populate ExistingDirProfiles and ExistingConvention.
func profileExistingDirs(absRoot string, res *ScanResult) {
	if len(res.ExistingDirs) == 0 {
		return
	}

	profiles := make([]ExistingDirProfile, 0, min(len(res.ExistingDirs)*2, maxTotalDirProfiles))
	topLimit := min(len(res.ExistingDirs), maxProfiledTopDirs)

	for i := 0; i < topLimit && len(profiles) < maxTotalDirProfiles; i++ {
		topName := res.ExistingDirs[i]
		topPath := filepath.Join(absRoot, topName)
		prof, subNames := inspectSingleDir(topPath, norm.NFC.String(topName), 1)
		profiles = append(profiles, prof)

		// Do not descend into protected code/project repos.
		if prof.Protected || len(subNames) == 0 {
			continue
		}

		subLimit := min(len(subNames), maxProfiledSubdirsPerDir)
		for j := 0; j < subLimit && len(profiles) < maxTotalDirProfiles; j++ {
			subName := subNames[j]
			subRel := norm.NFC.String(topName) + "/" + norm.NFC.String(subName)
			subProf, _ := inspectSingleDir(filepath.Join(topPath, subName), subRel, 2)
			profiles = append(profiles, subProf)
		}
	}

	res.ExistingDirProfiles = profiles
	res.ExistingConvention = DetectNamingConvention(profiles)

	// Tag top-level outliers (dirs that don't match a strong root prefix/year convention,
	// e.g. "stitch" alongside "01_DOCUMENT".."04_FILES") and detect per-parent child conventions.
	if res.ExistingConvention != nil {
		for i := range res.ExistingDirProfiles {
			p := &res.ExistingDirProfiles[i]
			if p.Depth != 1 || p.Protected || p.IsGeneric {
				continue
			}
			if !matchesConventionPattern(p.RelPath, res.ExistingConvention.Pattern) {
				p.IsOutlier = true
			}
		}
	}

	childrenByParent := make(map[string][]ExistingDirProfile)
	for _, p := range res.ExistingDirProfiles {
		if p.Depth == 2 && !p.Protected {
			parent := filepath.ToSlash(filepath.Dir(filepath.FromSlash(p.RelPath)))
			childCopy := p
			childCopy.RelPath = filepath.Base(filepath.FromSlash(p.RelPath))
			childCopy.Depth = 1
			childrenByParent[parent] = append(childrenByParent[parent], childCopy)
		}
	}
	for i := range res.ExistingDirProfiles {
		p := &res.ExistingDirProfiles[i]
		if p.Depth != 1 || p.Protected {
			continue
		}
		if kids := childrenByParent[p.RelPath]; len(kids) >= 2 {
			if childConv := DetectNamingConvention(kids); childConv != nil {
				p.ChildConvention = childConv.Summary
			}
		}
	}
}

func matchesConventionPattern(name, pattern string) bool {
	switch pattern {
	case "numbered":
		return reNumberedPrefix.MatchString(name) && !reYearDir.MatchString(name)
	case "year":
		return reYearDir.MatchString(name)
	case "bracket_prefix":
		return reBracketPrefix.MatchString(name)
	default:
		return true
	}
}

func inspectSingleDir(absDir, relSlash string, depth int) (ExistingDirProfile, []string) {
	prof := ExistingDirProfile{
		RelPath:   relSlash,
		Depth:     depth,
		IsGeneric: IsGenericDirName(relSlash),
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		return prof, nil
	}

	extCounts := make(map[string]int)
	var fileNames []string
	var subNames []string

	for _, e := range entries {
		name := e.Name()
		if isProjectMarker(name) {
			prof.Protected = true
			return prof, nil
		}
		if strings.HasPrefix(name, ".") || IsProtectedName(name) {
			continue
		}
		typ := e.Type()
		if typ&fs.ModeSymlink != 0 {
			continue
		}
		if e.IsDir() {
			if IsMacOSBundle(name) {
				continue
			}
			subNames = append(subNames, name)
			continue
		}
		if !typ.IsRegular() {
			continue
		}
		prof.FileCount++
		ext := strings.ToLower(filepath.Ext(name))
		if ext != "" {
			extCounts[ext]++
		}
		fileNames = append(fileNames, norm.NFC.String(name))
	}

	sort.Strings(subNames)
	prof.SubdirCount = len(subNames)

	if len(fileNames) > 0 {
		sort.Strings(fileNames)
		// Pick evenly spaced samples so bursts don't hide diverse file types.
		if len(fileNames) <= maxSampleFilesPerDir {
			prof.SampleFiles = fileNames
		} else {
			samples := make([]string, 0, maxSampleFilesPerDir)
			step := float64(len(fileNames)-1) / float64(maxSampleFilesPerDir-1)
			for k := 0; k < maxSampleFilesPerDir; k++ {
				idx := int(float64(k)*step + 0.5)
				if idx >= len(fileNames) {
					idx = len(fileNames) - 1
				}
				samples = append(samples, fileNames[idx])
			}
			prof.SampleFiles = samples
		}
	}

	if len(extCounts) > 0 {
		type kv struct {
			ext string
			cnt int
		}
		pairs := make([]kv, 0, len(extCounts))
		for k, v := range extCounts {
			pairs = append(pairs, kv{k, v})
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].cnt != pairs[j].cnt {
				return pairs[i].cnt > pairs[j].cnt
			}
			return pairs[i].ext < pairs[j].ext
		})
		lim := min(3, len(pairs))
		prof.TopExts = make([]string, 0, lim)
		for i := 0; i < lim; i++ {
			prof.TopExts = append(prof.TopExts, pairs[i].ext)
		}
	}

	return prof, subNames
}

// DetectNamingConvention analyzes meaningful (non-protected, non-generic) top-level existing
// directories and returns a NamingConvention ONLY when a clear consistent pattern (>= 60%) exists.
func DetectNamingConvention(profiles []ExistingDirProfile) *NamingConvention {
	var topMeaningful []ExistingDirProfile
	hasNestingCount := 0
	for _, p := range profiles {
		if p.Depth != 1 || p.Protected || p.IsGeneric {
			continue
		}
		topMeaningful = append(topMeaningful, p)
		if p.SubdirCount > 0 {
			hasNestingCount++
		}
	}
	if len(topMeaningful) < 2 {
		return nil
	}

	total := len(topMeaningful)
	hasNesting := hasNestingCount*2 >= total

	// 1. Check numbered prefix convention (e.g. 01_WORK, 02_FINANCE or 01_업무, 02_금융).
	// Supports BOTH:
	//   (a) Majority rule: >= 2 numbered dirs forming >= 60% of meaningful top-level dirs
	//   (b) Sequential backbone rule: >= 3 distinct numbered dirs sharing the same separator &
	//       padding style starting near 0 or 1 (e.g. 01_DOCUMENT..04_FILES), even when many
	//       ad-hoc/outlier folders sit alongside them in the same root.
	type numInfo struct {
		relPath string
		num     int
		width   int
		sep     string
		rest    string
	}
	type numGroupKey struct {
		sep    string
		padded bool
	}
	groups := make(map[numGroupKey][]numInfo)
	for _, p := range topMeaningful {
		if m := reNumberedPrefix.FindStringSubmatch(p.RelPath); m != nil {
			// Avoid misclassifying 4-digit years (handled separately).
			if reYearDir.MatchString(p.RelPath) {
				continue
			}
			n, err := strconv.Atoi(m[1])
			if err != nil {
				continue
			}
			ni := numInfo{
				relPath: p.RelPath,
				num:     n,
				width:   len(m[1]),
				sep:     m[2],
				rest:    strings.TrimSpace(m[3]),
			}
			key := numGroupKey{sep: ni.sep, padded: ni.width >= 2}
			groups[key] = append(groups[key], ni)
		}
	}

	var bestKey numGroupKey
	var bestGroup []numInfo
	bestDistinct := 0
	for k, g := range groups {
		uniq := make(map[int]struct{}, len(g))
		for _, ni := range g {
			uniq[ni.num] = struct{}{}
		}
		d := len(uniq)
		better := false
		if d > bestDistinct {
			better = true
		} else if d == bestDistinct && len(g) > len(bestGroup) {
			better = true
		} else if d == bestDistinct && len(g) == len(bestGroup) && k.padded && !bestKey.padded {
			better = true
		} else if d == bestDistinct && len(g) == len(bestGroup) && k.padded == bestKey.padded && k.sep == "_" && bestKey.sep != "_" {
			better = true
		}
		if better {
			bestKey = k
			bestGroup = g
			bestDistinct = d
		}
	}

	isMajorityNumbered := len(bestGroup) >= 2 && len(bestGroup)*100 >= total*60
	isSequentialBackbone := false
	if bestDistinct >= 3 {
		minNum, maxNum := bestGroup[0].num, bestGroup[0].num
		for _, ni := range bestGroup[1:] {
			if ni.num < minNum {
				minNum = ni.num
			}
			if ni.num > maxNum {
				maxNum = ni.num
			}
		}
		if minNum <= 1 && maxNum <= bestDistinct+3 {
			isSequentialBackbone = true
		}
	}

	if isMajorityNumbered || isSequentialBackbone {
		sort.Slice(bestGroup, func(i, j int) bool {
			if bestGroup[i].num != bestGroup[j].num {
				return bestGroup[i].num < bestGroup[j].num
			}
			return bestGroup[i].relPath < bestGroup[j].relPath
		})
		domSep := bestKey.sep
		maxNum := 0
		padWidth := 0
		rests := make([]string, 0, len(bestGroup))
		backbone := make([]string, 0, min(len(bestGroup), 12))
		for _, ni := range bestGroup {
			if ni.num > maxNum {
				maxNum = ni.num
			}
			if ni.width >= 2 && (padWidth == 0 || ni.width < padWidth) {
				padWidth = ni.width
			}
			rests = append(rests, ni.rest)
			if len(backbone) < 12 {
				backbone = append(backbone, ni.relPath)
			}
		}
		nextPrefix := fmt.Sprintf("%d%s", maxNum+1, domSep)
		if padWidth >= 2 {
			nextPrefix = fmt.Sprintf("%0*d%s", padWidth, maxNum+1, domSep)
		}
		caseStyle := detectCaseStyle(rests)
		samplePrefix := fmt.Sprintf("%0*d%s", max(1, padWidth), 1, domSep)
		summary := fmt.Sprintf(`"%s..." %s (next: %s)`, samplePrefix, caseStyle, nextPrefix)
		if caseStyle == "" || caseStyle == "Mixed" {
			summary = fmt.Sprintf(`"%s..." (next: %s)`, samplePrefix, nextPrefix)
		}
		return &NamingConvention{
			Pattern:    "numbered",
			NextPrefix: nextPrefix,
			CaseStyle:  caseStyle,
			HasNesting: hasNesting,
			Backbone:   backbone,
			Summary:    summary,
		}
	}

	// 2. Check year-based folders (e.g. 2024년, 2025년 or 2024, 2025).
	yearCount := 0
	withKorSuffix := 0
	var yearBackbone []string
	for _, p := range topMeaningful {
		if m := reYearDir.FindStringSubmatch(p.RelPath); m != nil {
			yearCount++
			if m[2] == "년" {
				withKorSuffix++
			}
			if len(yearBackbone) < 10 {
				yearBackbone = append(yearBackbone, p.RelPath)
			}
		}
	}
	if yearCount*100 >= total*60 {
		label := "YYYY"
		if withKorSuffix*2 >= yearCount {
			label = "YYYY년"
		}
		return &NamingConvention{
			Pattern:    "year",
			CaseStyle:  label,
			HasNesting: hasNesting,
			Backbone:   yearBackbone,
			Summary:    label + " chronological folders",
		}
	}

	// 3. Check bracket prefix convention (e.g. [업무] ..., [개인] ...).
	bracketCount := 0
	var bracketBackbone []string
	for _, p := range topMeaningful {
		if reBracketPrefix.MatchString(p.RelPath) {
			bracketCount++
			if len(bracketBackbone) < 10 {
				bracketBackbone = append(bracketBackbone, p.RelPath)
			}
		}
	}
	if bracketCount*100 >= total*60 {
		return &NamingConvention{
			Pattern:    "bracket_prefix",
			HasNesting: hasNesting,
			Backbone:   bracketBackbone,
			Summary:    `"[Category] Name" prefix style`,
		}
	}

	// 4. Consistent 2-level nested hierarchy or consistent casing without prefix.
	names := make([]string, 0, total)
	for _, p := range topMeaningful {
		names = append(names, p.RelPath)
	}
	caseStyle := detectCaseStyle(names)
	if hasNesting {
		summary := "2-level nested folders"
		if caseStyle != "" && caseStyle != "Mixed" {
			summary = fmt.Sprintf("2-level nested (%s)", caseStyle)
		}
		return &NamingConvention{
			Pattern:    "nested",
			CaseStyle:  caseStyle,
			HasNesting: true,
			Summary:    summary,
		}
	}
	if caseStyle == "UPPER" || caseStyle == "lower" {
		return &NamingConvention{
			Pattern:   "case_style",
			CaseStyle: caseStyle,
			Summary:   caseStyle + " folder names",
		}
	}

	return nil
}

func detectCaseStyle(names []string) string {
	upper, lower, title, korean := 0, 0, 0, 0
	for _, name := range names {
		hasHangul := false
		hasUpper := false
		hasLower := false
		firstASCIIUpper := false
		seenASCII := false
		for _, r := range name {
			if unicode.In(r, unicode.Hangul) {
				hasHangul = true
			} else if r <= unicode.MaxASCII && unicode.IsLetter(r) {
				if !seenASCII {
					seenASCII = true
					firstASCIIUpper = unicode.IsUpper(r)
				}
				if unicode.IsUpper(r) {
					hasUpper = true
				} else {
					hasLower = true
				}
			}
		}
		switch {
		case hasHangul:
			korean++
		case hasUpper && !hasLower:
			upper++
		case hasLower && !hasUpper:
			lower++
		case firstASCIIUpper && hasLower:
			title++
		}
	}
	n := len(names)
	if n == 0 {
		return ""
	}
	switch {
	case korean*100 >= n*60:
		return "Korean"
	case upper*100 >= n*60:
		return "UPPER"
	case lower*100 >= n*60:
		return "lower"
	case title*100 >= n*60:
		return "Title Case"
	default:
		return "Mixed"
	}
}
