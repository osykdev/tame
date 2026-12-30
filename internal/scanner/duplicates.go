package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"
)

const (
	// maxDuplicateHashBytes skips multi-gigabyte video/ISO files so scanning stays instantaneous.
	maxDuplicateHashBytes = 64 * 1024 * 1024
	quickHashPrefixBytes  = 64 * 1024
)

var reDupCopyMarker = regexp.MustCompile(`(?i)(?:\s*\(\d+\)|\s+copy(?:\s+\d+)?|\s+복사본(?:\s*\d+)?|\[읽기\s*전용\])$`)

// detectExactDuplicates performs a fast 2-phase (size -> 64KB prefix -> full SHA-256) check
// across scanned regular files and records exact duplicate copies in res.Duplicates
// (mapping duplicate RelPath -> canonical original RelPath). Never deletes or modifies files.
func detectExactDuplicates(absRoot string, res *ScanResult) {
	if res == nil || len(res.Entries) < 2 {
		return
	}

	bySize := make(map[int64][]int)
	for i, e := range res.Entries {
		if e.SizeBytes <= 0 || e.SizeBytes > maxDuplicateHashBytes {
			continue
		}
		bySize[e.SizeBytes] = append(bySize[e.SizeBytes], i)
	}

	dups := make(map[string]string)
	for _, idxs := range bySize {
		if len(idxs) < 2 {
			continue
		}

		// Phase 1: quick 64KB prefix hash to eliminate non-matching same-size files cheaply.
		byQuick := make(map[string][]int, len(idxs))
		for _, idx := range idxs {
			h, err := hashFilePrefix(filepath.Join(absRoot, filepath.FromSlash(res.Entries[idx].RelPath)), quickHashPrefixBytes)
			if err != nil {
				continue
			}
			byQuick[h] = append(byQuick[h], idx)
		}

		// Phase 2: full SHA-256 confirmation for exact byte-for-byte identity.
		for _, qIdxs := range byQuick {
			if len(qIdxs) < 2 {
				continue
			}
			byFull := make(map[string][]int, len(qIdxs))
			for _, idx := range qIdxs {
				h, err := hashFileFull(filepath.Join(absRoot, filepath.FromSlash(res.Entries[idx].RelPath)))
				if err != nil {
					continue
				}
				byFull[h] = append(byFull[h], idx)
			}

			for _, fIdxs := range byFull {
				if len(fIdxs) < 2 {
					continue
				}
				// Pick canonical original: prefer names WITHOUT copy suffixes like "(1)"/"복사본", then shortest name.
				sort.Slice(fIdxs, func(a, b int) bool {
					ea := res.Entries[fIdxs[a]]
					eb := res.Entries[fIdxs[b]]
					ca := hasCopySuffix(ea.Name)
					cb := hasCopySuffix(eb.Name)
					if ca != cb {
						return !ca
					}
					if len(ea.Name) != len(eb.Name) {
						return len(ea.Name) < len(eb.Name)
					}
					return ea.RelPath < eb.RelPath
				})
				origRel := res.Entries[fIdxs[0]].RelPath
				for _, dupIdx := range fIdxs[1:] {
					dups[res.Entries[dupIdx].RelPath] = origRel
				}
			}
		}
	}

	if len(dups) > 0 {
		res.Duplicates = dups
	}
}

func hasCopySuffix(name string) bool {
	nfc := norm.NFC.String(name)
	stem := strings.TrimSuffix(nfc, filepath.Ext(nfc))
	return reDupCopyMarker.MatchString(strings.TrimSpace(stem))
}

func hashFilePrefix(absPath string, limit int64) (string, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, limit)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashFileFull(absPath string) (string, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
