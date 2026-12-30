package scanner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDetectExactDuplicatesPrefersCanonicalAndIgnoresSameSizeDifferentContent(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "계약서.pdf"), []byte("identical-contract-bytes-12345"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "계약서 (1).pdf"), []byte("identical-contract-bytes-12345"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "다른문서.pdf"), []byte("different-contract-bytes-99999"), 0o644)
	// Empty 0-byte files must not be flagged as duplicates
	_ = os.WriteFile(filepath.Join(root, "empty1.txt"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(root, "empty2.txt"), nil, 0o644)

	res, err := Scan(root, Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	if len(res.Duplicates) != 1 {
		t.Fatalf("expected exactly 1 duplicate copy, got %+v", res.Duplicates)
	}
	if orig := res.Duplicates["계약서 (1).pdf"]; orig != "계약서.pdf" {
		t.Fatalf("expected '계약서 (1).pdf' -> '계약서.pdf', got %q", orig)
	}
}
