package peek

import (
	"archive/zip"
	"encoding/xml"
	"io"
	"path"
	"strings"
)

// extractOfficeZipText extracts title and body text snippets from ZIP-based document formats
// (.docx, .xlsx, .pptx, .hwpx, .odt, .epub) using Go stdlib archive/zip + encoding/xml.
func extractOfficeZipText(absPath string, ext string, maxChars int) string {
	zr, err := zip.OpenReader(absPath)
	if err != nil {
		return ""
	}
	defer zr.Close()

	targets := officeXMLTargets(strings.ToLower(ext))
	if len(targets) == 0 {
		return ""
	}

	var buf strings.Builder
	// Also grab core title metadata when present (Office docProps/core.xml).
	for _, f := range zr.File {
		if strings.EqualFold(f.Name, "docProps/core.xml") {
			if title := extractXMLTagText(f, "title", 120); title != "" {
				buf.WriteString("title: ")
				buf.WriteString(title)
				buf.WriteString(" · ")
			}
			break
		}
	}

	filesRead := 0
	for _, f := range zr.File {
		if buf.Len() >= maxChars*4 || filesRead >= 3 {
			break
		}
		if matchesAnyTarget(f.Name, targets) {
			text := extractXMLBodyText(f, maxChars*3)
			if text != "" {
				buf.WriteString(text)
				buf.WriteByte(' ')
				filesRead++
			}
		}
	}

	cleaned := cleanSnippet(buf.String())
	if readableScore(cleaned) < 3 {
		return ""
	}
	return truncateRunes(cleaned, maxChars)
}

func officeXMLTargets(ext string) []string {
	switch ext {
	case ".docx":
		return []string{"word/document.xml"}
	case ".xlsx":
		return []string{"xl/sharedStrings.xml"}
	case ".pptx":
		return []string{"ppt/slides/slide1.xml", "ppt/slides/slide2.xml"}
	case ".hwpx":
		return []string{"Contents/section0.xml", "Preview/PrvText.txt"}
	case ".odt", ".ods", ".odp":
		return []string{"content.xml"}
	case ".epub":
		return []string{".opf", ".xhtml", ".html"}
	default:
		return nil
	}
}

func matchesAnyTarget(name string, targets []string) bool {
	low := strings.ToLower(name)
	for _, t := range targets {
		tl := strings.ToLower(t)
		if strings.HasPrefix(tl, ".") {
			if strings.HasSuffix(low, tl) {
				return true
			}
		} else if low == tl {
			return true
		}
	}
	return false
}

func extractXMLTagText(f *zip.File, tagName string, limit int) string {
	rc, err := f.Open()
	if err != nil {
		return ""
	}
	defer rc.Close()

	dec := xml.NewDecoder(io.LimitReader(rc, 64*1024))
	inTag := false
	var sb strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if strings.EqualFold(t.Name.Local, tagName) {
				inTag = true
			}
		case xml.EndElement:
			if strings.EqualFold(t.Name.Local, tagName) {
				inTag = false
			}
		case xml.CharData:
			if inTag {
				sb.Write(t)
				if sb.Len() >= limit {
					return cleanSnippet(sb.String())
				}
			}
		}
	}
	return cleanSnippet(sb.String())
}

func extractXMLBodyText(f *zip.File, byteLimit int) string {
	rc, err := f.Open()
	if err != nil {
		return ""
	}
	defer rc.Close()

	// Plain text preview inside HWPX (Preview/PrvText.txt)
	if strings.HasSuffix(strings.ToLower(f.Name), ".txt") {
		raw, err := io.ReadAll(io.LimitReader(rc, 16*1024))
		if err != nil {
			return ""
		}
		return cleanSnippet(string(raw))
	}

	dec := xml.NewDecoder(io.LimitReader(rc, 256*1024))
	var sb strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		if cd, ok := tok.(xml.CharData); ok {
			s := strings.TrimSpace(string(cd))
			if s == "" {
				continue
			}
			sb.WriteString(s)
			sb.WriteByte(' ')
			if sb.Len() >= byteLimit {
				break
			}
		}
	}
	return cleanSnippet(sb.String())
}

// extractZipListing lists up to 8 meaningful non-hidden filenames inside a .zip archive
// without extracting anything to disk.
func extractZipListing(absPath string, maxChars int) string {
	zr, err := zip.OpenReader(absPath)
	if err != nil {
		return ""
	}
	defer zr.Close()

	var names []string
	seen := make(map[string]bool)
	totalFiles := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		clean := strings.Trim(strings.ReplaceAll(f.Name, "\\", "/"), "/")
		if clean == "" || strings.HasPrefix(clean, "__MACOSX/") || strings.HasPrefix(path.Base(clean), ".") {
			continue
		}
		totalFiles++
		if len(names) < 8 && !seen[clean] {
			seen[clean] = true
			names = append(names, clean)
		}
	}
	if len(names) == 0 {
		return ""
	}
	summary := "zip contents: " + strings.Join(names, ", ")
	if totalFiles > len(names) {
		summary += " (+" + itoa(totalFiles-len(names)) + " more)"
	}
	return truncateRunes(cleanSnippet(summary), maxChars)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
