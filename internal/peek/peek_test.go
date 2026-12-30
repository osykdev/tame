package peek

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsOpaqueFilename(t *testing.T) {
	opaque := []string{
		"1.pdf",
		"104-1401.pdf",
		"120241218052697665.pdf",
		"20241108-141856.pdf",
		"20231016084828707.hwp",
		"2024. 3. 25..pdf",
		"465563.jpg",
		"1-8.xlsx",
		"_________.jpeg",
		"Safari.pdf",
		"Safari 2.pdf",
		"image-2.jpg",
		"untitled.docx",
		"무제 2.pdf",
		"a1.pdf",
	}
	for _, fn := range opaque {
		if !IsOpaqueFilename(fn) {
			t.Errorf("expected %q to be detected as opaque", fn)
		}
	}

	clear := []string{
		"수강확인서.pdf",
		"Coupang.pdf",
		"1반.pdf",
		"예비군_교육훈련_소집통지서.pdf",
		"2025 한국사 세특, 동아리 활동.xlsx",
		"acme_spec_v2.docx",
		"blog-automation-config.json.txt",
		"Chrome.dmg",
	}
	for _, fn := range clear {
		if IsOpaqueFilename(fn) {
			t.Errorf("expected %q NOT to be opaque", fn)
		}
	}
}

func TestRedactPII(t *testing.T) {
	in := "성명: 홍길동 주민번호 990126-1234567 연락처 010-9876-5432 이메일 test.user@example.com 카드 1234-5678-9012-3456 키 sk-abcdef1234567890abcdef"
	got := RedactPII(in)
	for _, leak := range []string{"990126-1234567", "010-9876-5432", "test.user@example.com", "1234-5678-9012-3456", "sk-abcdef1234567890abcdef"} {
		if strings.Contains(got, leak) {
			t.Errorf("PII leaked %q in redacted output: %s", leak, got)
		}
	}
	if !strings.Contains(got, "홍길동") || !strings.Contains(got, "[RRN]") || !strings.Contains(got, "[PHONE]") || !strings.Contains(got, "[EMAIL]") || !strings.Contains(got, "[CARD]") || !strings.Contains(got, "[SECRET]") {
		t.Errorf("unexpected redacted output: %s", got)
	}
}

func TestExtractPDFWithFlateAndToUnicodeCMap(t *testing.T) {
	// Build a minimal valid PDF with FlateDecode ToUnicode CMap mapping <0001><0002> -> "영수"
	cmapSrc := "beginbfchar\n<0001> <C601>\n<0002> <C218>\n<0003> <C99D>\nendbfchar\n"
	contentSrc := "BT /F1 12 Tf [<000100020003>] TJ ( Invoice 2026 ) Tj ET"

	compress := func(s string) []byte {
		var buf bytes.Buffer
		w := zlib.NewWriter(&buf)
		_, _ = w.Write([]byte(s))
		_ = w.Close()
		return buf.Bytes()
	}

	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n1 0 obj << /Title (Receipt Summary) >> endobj\n")
	pdf.WriteString("2 0 obj << /Filter /FlateDecode >>\nstream\n")
	pdf.Write(compress(cmapSrc))
	pdf.WriteString("\nendstream\nendobj\n")
	pdf.WriteString("3 0 obj << /Filter /FlateDecode >>\nstream\n")
	pdf.Write(compress(contentSrc))
	pdf.WriteString("\nendstream\nendobj\n%%EOF\n")

	p := filepath.Join(t.TempDir(), "Safari.pdf")
	if err := os.WriteFile(p, pdf.Bytes(), 0o644); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	hint := Extract(p, ".pdf", 240)
	if !strings.Contains(hint, "Receipt Summary") || !strings.Contains(hint, "영수증") || !strings.Contains(hint, "Invoice 2026") {
		t.Fatalf("expected Korean CMap + title + text extracted from PDF, got: %q", hint)
	}
}

func TestExtractDOCXZipAndPNGMetadata(t *testing.T) {
	dir := t.TempDir()

	// 1. Minimal DOCX
	docxPath := filepath.Join(dir, "untitled.docx")
	writeTestZip(t, docxPath, map[string]string{
		"docProps/core.xml": `<cp:coreProperties xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Q1 Tax Guide</dc:title></cp:coreProperties>`,
		"word/document.xml": `<w:document><w:body><w:p><w:r><w:t>연말정산 소득공제 안내서 연락처 010-1234-5678</w:t></w:r></w:p></w:body></w:document>`,
	})
	docxHint := Extract(docxPath, ".docx", 240)
	if !strings.Contains(docxHint, "Q1 Tax Guide") || !strings.Contains(docxHint, "연말정산 소득공제") || strings.Contains(docxHint, "010-1234-5678") {
		t.Fatalf("unexpected DOCX hint: %q", docxHint)
	}

	// 2. ZIP archive manifest
	zipPath := filepath.Join(dir, "archive.zip")
	writeTestZip(t, zipPath, map[string]string{
		"__MACOSX/._hidden":        "x",
		"resume/jinwoo_cv_2026.pdf": "pdf",
		"resume/portfolio.pptx":     "ppt",
	})
	zipHint := Extract(zipPath, ".zip", 240)
	if !strings.Contains(zipHint, "jinwoo_cv_2026.pdf") || strings.Contains(zipHint, "__MACOSX") {
		t.Fatalf("unexpected ZIP hint: %q", zipHint)
	}

	// 3. Non-camera PNG image dimensions
	pngPath := filepath.Join(dir, "quote.png")
	img := image.NewRGBA(image.Rect(0, 0, 1200, 720))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	f, _ := os.Create(pngPath)
	_ = png.Encode(f, img)
	_ = f.Close()
	pngHint := Extract(pngPath, ".png", 240)
	if !strings.Contains(pngHint, "1200x720") || !strings.Contains(pngHint, "non-camera") {
		t.Fatalf("unexpected PNG hint: %q", pngHint)
	}
	if HasSemanticHint(pngHint) {
		t.Errorf("expected generic image dimension hint NOT to qualify as semantic rename hint")
	}
	if !HasSemanticHint(docxHint) || !HasSemanticHint(zipHint) {
		t.Errorf("expected DOCX and ZIP hints to qualify as semantic hints")
	}
}

func writeTestZip(t *testing.T, dst string, files map[string]string) {
	t.Helper()
	f, err := os.Create(dst)
	if err != nil {
		t.Fatalf("create zip: %v", err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip entry %s: %v", name, err)
		}
		_, _ = w.Write([]byte(body))
	}
	_ = zw.Close()
	_ = f.Close()
}
