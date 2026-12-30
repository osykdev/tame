package llm

import (
	"path"
	"regexp"
	"strings"

	"github.com/osykdev/tame/internal/peek"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

var reSiblingSuffix = regexp.MustCompile(`(?i)(?:[\s._\-]*(?:\(\d+\)|\[읽기\s*전용\]|\(수정중\)|\(최종\)|copy(?:\s*\d+)?|복사본(?:\s*\d+)?|v\d+(?:\.\d+)?|final|최종|수정본|수정중|draft|초안))+$`)

// NormalizeSiblingStem extracts the canonical document stem for pairing related versions
// and multi-format exports (e.g. "풍진검사결과_보고서.png" + ".pdf", or "기획서_v1.hwp" + "기획서_최종.hwp").
// Returns "" for opaque/numeric-only or very short stems so unrelated files never merge.
func NormalizeSiblingStem(relPath string) string {
	if peek.IsOpaqueFilename(relPath) {
		return ""
	}
	base := norm.NFC.String(path.Base(relPath))
	stem := strings.TrimSuffix(base, path.Ext(base))
	// Strip chained version/copy suffixes cleanly.
	for {
		cleaned := strings.TrimSpace(reSiblingSuffix.ReplaceAllString(stem, ""))
		if cleaned == stem || cleaned == "" {
			break
		}
		stem = cleaned
	}
	stem = strings.TrimSpace(strings.TrimRight(stem, "_-. "))
	if len([]rune(stem)) < 3 {
		return ""
	}
	dir := planner.DestDir(relPath)
	key := strings.ToLower(stem)
	if dir != "." && dir != "" {
		key = strings.ToLower(norm.NFC.String(dir)) + "/" + key
	}
	return key
}

// BuildSiblingGroups returns groups of >= 2 entry indices representing versions or
// multi-format exports of the same document.
func BuildSiblingGroups(scan *scanner.ScanResult) [][]int {
	if scan == nil || len(scan.Entries) < 2 {
		return nil
	}
	byStem := make(map[string][]int)
	var order []string
	for i, e := range scan.Entries {
		key := NormalizeSiblingStem(e.RelPath)
		if key == "" {
			continue
		}
		if _, exists := byStem[key]; !exists {
			order = append(order, key)
		}
		byStem[key] = append(byStem[key], i)
	}
	var groups [][]int
	for _, k := range order {
		if idxs := byStem[k]; len(idxs) >= 2 {
			groups = append(groups, idxs)
		}
	}
	return groups
}

func siblingFormatPriority(ext string) int {
	switch strings.ToLower(ext) {
	case ".pdf", ".hwp", ".hwpx", ".docx", ".doc", ".xlsx", ".xls", ".pptx", ".ppt":
		return 3
	case ".md", ".txt", ".csv", ".json", ".yaml", ".yml", ".html":
		return 2
	default:
		return 1
	}
}

// EnforceSiblingCoLocation guarantees that sibling versions and multi-format pairs
// (e.g. report.pdf + report.png, spec_v1.hwp + spec_final.hwp) stay together in the
// same destination folder instead of splitting across folders.
func EnforceSiblingCoLocation(scan *scanner.ScanResult, ops []planner.RawOperation) {
	if scan == nil || len(ops) != len(scan.Entries) {
		return
	}
	groups := BuildSiblingGroups(scan)
	for _, grp := range groups {
		dirWeight := make(map[string]int)
		dirCount := make(map[string]int)
		dirReason := make(map[string]string)

		for _, idx := range grp {
			d := norm.NFC.String(planner.DestDir(ops[idx].To))
			if d == "." || d == "" {
				continue
			}
			dirCount[d]++
			dirWeight[d] += siblingFormatPriority(scan.Entries[idx].Ext)
			if dirReason[d] == "" {
				dirReason[d] = ops[idx].Reason
			}
		}
		if len(dirCount) <= 1 {
			continue
		}

		// Pick the winning destination folder: highest count, then highest document-format weight, then alphabetical.
		bestDir := ""
		bestCnt := -1
		bestWt := -1
		for d, cnt := range dirCount {
			wt := dirWeight[d]
			if cnt > bestCnt || (cnt == bestCnt && wt > bestWt) || (cnt == bestCnt && wt == bestWt && d < bestDir) {
				bestDir = d
				bestCnt = cnt
				bestWt = wt
			}
		}
		if bestDir == "" {
			continue
		}

		for _, idx := range grp {
			curDir := norm.NFC.String(planner.DestDir(ops[idx].To))
			if curDir == bestDir {
				continue
			}
			base := path.Base(ops[idx].To)
			ops[idx].To = path.Join(bestDir, base)
			if dirReason[bestDir] != "" {
				ops[idx].Reason = dirReason[bestDir]
			}
		}
	}
}
