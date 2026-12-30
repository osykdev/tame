package peek

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/osykdev/tame/internal/scanner"
)

const DefaultMaxSnippetChars = 160

var (
	reHTMLTag    = regexp.MustCompile(`<[^>]{1,120}>`)
	reMultiSpace = regexp.MustCompile(`\s+`)
)

// Extract inspects a single file on disk and returns a compact, PII-redacted content or
// metadata hint (<= maxChars runes), or "" if nothing useful could be extracted.
func Extract(absPath string, ext string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = DefaultMaxSnippetChars
	}
	extLow := strings.ToLower(strings.TrimSpace(ext))
	if extLow == "" {
		extLow = strings.ToLower(filepath.Ext(absPath))
	}

	var raw string
	switch extLow {
	case ".pdf":
		raw = extractPDFText(absPath, maxChars)
	case ".hwp":
		raw = extractHWPPrvText(absPath, maxChars)
	case ".docx", ".xlsx", ".pptx", ".hwpx", ".odt", ".ods", ".odp", ".epub":
		raw = extractOfficeZipText(absPath, extLow, maxChars)
	case ".zip":
		raw = extractZipListing(absPath, maxChars)
	case ".jpg", ".jpeg", ".png", ".gif", ".webp":
		raw = extractImageMetadata(absPath, extLow)
	case ".txt", ".md", ".markdown", ".json", ".yaml", ".yml", ".toml", ".ini", ".cfg",
		".csv", ".tsv", ".xml", ".html", ".htm", ".sql", ".log", ".env",
		".py", ".go", ".js", ".ts", ".jsx", ".tsx", ".sh", ".zsh", ".bash", ".java", ".swift", ".rs", ".rb", ".php", ".css":
		raw = extractPlainText(absPath, extLow, maxChars)
	}

	// Enrich with macOS download-origin domain (xattr kMDItemWhereFroms — domain only, zero PII).
	// Especially valuable for scanned/encrypted PDFs, screenshots, archives, and opaque downloads!
	if srcDomain := extractWhereFromDomain(absPath); srcDomain != "" {
		if raw == "" {
			raw = "downloaded from " + srcDomain
		} else if !strings.Contains(strings.ToLower(raw), srcDomain) {
			raw = "from " + srcDomain + " · " + raw
		}
	}

	if raw == "" {
		return ""
	}
	redacted := RedactPII(raw)
	return truncateRunes(cleanSnippet(redacted), maxChars)
}

// ExtractBatch concurrently runs Smart Deep Peek over eligible files in scan and returns
// a map of RelPath -> PII-redacted hint.
func ExtractBatch(scan *scanner.ScanResult) map[string]string {
	if scan == nil || len(scan.Entries) == 0 {
		return nil
	}

	var targets []scanner.FileEntry
	for _, e := range scan.Entries {
		if ShouldPeek(e) {
			targets = append(targets, e)
		}
	}
	if len(targets) == 0 {
		return nil
	}

	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	if workers < 2 {
		workers = 2
	}
	if workers > len(targets) {
		workers = len(targets)
	}

	jobs := make(chan scanner.FileEntry, len(targets))
	var mu sync.Mutex
	out := make(map[string]string, len(targets))

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range jobs {
				abs := filepath.Join(scan.Root, filepath.FromSlash(e.RelPath))
				if hint := Extract(abs, e.Ext, DefaultMaxSnippetChars); hint != "" {
					mu.Lock()
					out[e.RelPath] = hint
					mu.Unlock()
				}
			}
		}()
	}
	for _, e := range targets {
		jobs <- e
	}
	close(jobs)
	wg.Wait()

	if len(out) == 0 {
		return nil
	}
	return out
}

func extractPlainText(absPath string, ext string, maxChars int) string {
	f, err := os.Open(absPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil || len(raw) == 0 || !utf8.Valid(raw) {
		return ""
	}
	s := string(raw)
	if ext == ".html" || ext == ".htm" || ext == ".xml" {
		s = reHTMLTag.ReplaceAllString(s, " ")
	}
	cleaned := cleanSnippet(s)
	if readableScore(cleaned) < 3 {
		return ""
	}
	return truncateRunes(cleaned, maxChars)
}

func cleanSnippet(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == 0 || unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(b.String(), " "))
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(runes[:maxRunes])) + "…"
}
