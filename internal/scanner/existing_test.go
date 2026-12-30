package scanner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScanProfilesDepth1And2ProtectsReposAndDetectsNumberedConvention(t *testing.T) {
	root := t.TempDir()

	// Meaningful numbered directories with a depth-2 hierarchy
	mustWrite := func(rel string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	mustWrite("01_WORK/roadmap.pptx")
	mustWrite("01_WORK/spec.md")
	mustWrite("02_FINANCE/Receipts/apple_receipt.pdf")
	mustWrite("02_FINANCE/Tax/tax_2025.pdf")
	mustWrite("03_PHOTO/IMG_0001.jpg")
	// Non-convention outlier folder alongside 01_..03_ trunks
	mustWrite("stitch/mockup.fig")
	// Code repository -> MUST be marked Protected and excluded from reusable profiles
	mustWrite("my-webapp/package.json")
	mustWrite("my-webapp/index.ts")
	// Generic placeholder dir -> marked IsGeneric=true
	mustWrite("새 폴더/random.txt")
	// Loose top-level file to organize
	mustWrite("invoice_2026.pdf")

	res, err := Scan(root, Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	reusable := res.ReusableDirProfiles()
	byPath := make(map[string]ExistingDirProfile, len(reusable))
	for _, p := range reusable {
		byPath[p.RelPath] = p
	}

	if _, ok := byPath["my-webapp"]; ok {
		t.Fatalf("expected code repo my-webapp to be protected/excluded from ReusableDirProfiles, got %+v", reusable)
	}
	if p, ok := byPath["02_FINANCE/Receipts"]; !ok || p.Depth != 2 || p.FileCount != 1 || len(p.SampleFiles) != 1 {
		t.Fatalf("expected depth-2 profile 02_FINANCE/Receipts with sample file, got %+v (ok=%v)", p, ok)
	}
	if p, ok := byPath["새 폴더"]; !ok || !p.IsGeneric {
		t.Fatalf("expected '새 폴더' marked IsGeneric=true, got %+v (ok=%v)", p, ok)
	}
	if p, ok := byPath["stitch"]; !ok || !p.IsOutlier {
		t.Fatalf("expected non-convention folder 'stitch' marked IsOutlier=true, got %+v (ok=%v)", p, ok)
	}
	if p, ok := byPath["01_WORK"]; !ok || p.IsOutlier {
		t.Fatalf("expected '01_WORK' NOT marked IsOutlier, got %+v", p)
	}

	if res.ExistingConvention == nil {
		t.Fatal("expected numbered naming convention to be detected")
	}
	if res.ExistingConvention.Pattern != "numbered" || res.ExistingConvention.NextPrefix != "04_" || res.ExistingConvention.CaseStyle != "UPPER" {
		t.Fatalf("unexpected detected convention: %+v", res.ExistingConvention)
	}
}

func TestDetectNamingConventionReturnsNilForMessyInconsistentDirs(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"새 폴더", "temp", "계약서", "MyPhotos"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	_ = os.WriteFile(filepath.Join(root, "doc.pdf"), []byte("x"), 0o644)

	res, err := Scan(root, Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if res.ExistingConvention != nil {
		t.Fatalf("expected nil convention for inconsistent/messy folders, got %+v", res.ExistingConvention)
	}
}
