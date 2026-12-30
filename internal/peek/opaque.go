package peek

import (
	"path"
	"regexp"
	"strings"
	"unicode"

	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

var (
	reNumericOnlyStem = regexp.MustCompile(`^[\d\s._\-()\[\]#]+$`)
	reGenericStem     = regexp.MustCompile(`(?i)^(?:document|doc|file|scan|scanned|untitled|download|downloads|image|img|photo|pic|picture|capture|screenshot|screen\s*shot|kakaotalk(?:_photo)?|pxl|dsc|dcim|archive|backup|export|output|temp|tmp|data|sheet|book|presentation|slide|note|notes|무제|제목\s*없음|새\s*문서|새\s*파일|다운로드|스크린샷|화면\s*캡처|이미지|사진|스캔)(?:[\s._\-()\[\]]*(?:\d+|copy|복사본|final|v\d+))*$`)
	reBrowserExport   = regexp.MustCompile(`(?i)^(?:safari|chrome|edge|firefox)(?:[\s._\-()\[\]]*(?:\d+|copy|복사본))*$`)
	reObviousImage    = regexp.MustCompile(`(?i)^(?:screenshot|screen\s*shot|스크린샷|화면\s*캡처|chatgpt\s*image|gemini_generated_image|dall[-_]?e|midjourney|kakaotalk)`)
	reOpaqueHashStem  = regexp.MustCompile(`(?i)^[0-9a-f\-_]{8,}$`)
	reUnderscoreOnly  = regexp.MustCompile(`^[_.\-\s()0-9]+$`)
)

// IsOpaqueFilename reports whether a filename carries too little semantic meaning on its own
// to classify reliably without peeking inside (e.g. "Safari.pdf", "1.pdf", "120241218052697665.pdf",
// "20231016084828707.hwp", "465563.jpg", "_________.jpeg", "1-8.xlsx").
func IsOpaqueFilename(relPath string) bool {
	base := norm.NFC.String(path.Base(relPath))
	ext := path.Ext(base)
	stem := strings.TrimSpace(strings.TrimSuffix(base, ext))
	if stem == "" {
		return true
	}
	if reNumericOnlyStem.MatchString(stem) || reUnderscoreOnly.MatchString(stem) {
		return true
	}
	if reGenericStem.MatchString(stem) {
		return true
	}
	if reBrowserExport.MatchString(stem) {
		switch strings.ToLower(ext) {
		case ".pdf", ".html", ".htm", ".webarchive", ".png", ".jpg", ".jpeg", ".txt":
			return true
		}
	}
	if reOpaqueHashStem.MatchString(stem) {
		hasDigit := false
		for _, r := range stem {
			if unicode.IsDigit(r) {
				hasDigit = true
				break
			}
		}
		if hasDigit {
			return true
		}
	}

	// Count meaningful letters (Hangul/CJK count strongly; pure 1-2 ASCII letters with digits like "a1" are opaque).
	asciiLetters := 0
	nonASCIILetters := 0
	for _, r := range stem {
		if unicode.IsLetter(r) {
			if r <= unicode.MaxASCII {
				asciiLetters++
			} else {
				nonASCIILetters++
			}
		}
	}
	if nonASCIILetters == 0 && asciiLetters <= 2 {
		return true
	}
	return false
}

// CountOpaqueFiles returns the number of scanned entries with opaque/unreadable filenames.
func CountOpaqueFiles(scan *scanner.ScanResult) int {
	if scan == nil {
		return 0
	}
	n := 0
	for _, e := range scan.Entries {
		if IsOpaqueFilename(e.RelPath) {
			n++
		}
	}
	return n
}

// SampleOpaqueFilenames returns up to limit representative unreadable filenames for Preflight preview,
// prioritizing documents/archives (PDF/HWP/Office/text/ZIP) over raw camera image bursts.
func SampleOpaqueFilenames(scan *scanner.ScanResult, limit int) []string {
	if scan == nil || limit <= 0 {
		return nil
	}
	var docs, others []string
	for _, e := range scan.Entries {
		if !IsOpaqueFilename(e.RelPath) {
			continue
		}
		name := norm.NFC.String(path.Base(e.RelPath))
		switch strings.ToLower(e.Ext) {
		case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".heic", ".bmp":
			others = append(others, name)
		default:
			docs = append(docs, name)
		}
	}
	out := make([]string, 0, limit)
	for _, d := range docs {
		if len(out) >= limit {
			break
		}
		out = append(out, d)
	}
	for _, o := range others {
		if len(out) >= limit {
			break
		}
		out = append(out, o)
	}
	return out
}

// ShouldPeek reports whether Deep Peek should locally inspect entry's header/snippet.
// It targets opaque filenames, ZIP archives (fast manifest listing), and ambiguous standalone
// images (skipping already-obvious screenshots and AI-generated images).
func ShouldPeek(entry scanner.FileEntry) bool {
	if IsOpaqueFilename(entry.RelPath) {
		return true
	}
	switch strings.ToLower(entry.Ext) {
	case ".zip":
		return true
	case ".jpg", ".jpeg", ".png", ".webp":
		base := norm.NFC.String(path.Base(entry.RelPath))
		if reObviousImage.MatchString(base) {
			return false
		}
		return true
	}
	return false
}

// HasSemanticHint reports whether a Deep Peek hint contains actual document/text/archive
// subject content (not just generic image dimensions or an OCR-less scanned-PDF notice),
// making it safe and valuable for Smart Cryptic Rename.
func HasSemanticHint(hint string) bool {
	h := strings.TrimSpace(hint)
	if h == "" {
		return false
	}
	low := strings.ToLower(h)
	if strings.HasPrefix(low, "image (non-camera") ||
		strings.HasPrefix(low, "camera photo (") ||
		strings.HasPrefix(low, "scanned image pdf") {
		return false
	}
	return true
}
