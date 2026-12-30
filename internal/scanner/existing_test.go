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

func TestDetectNamingConventionSequentialBackboneWithManyAdHocDirs(t *testing.T) {
	root := t.TempDir()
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

	// 4 sequential numbered trunks alongside 10 ad-hoc folders (4/14 = 28.5% < 60%)
	mustWrite("01_DOCUMENT/note.pdf")
	mustWrite("02_IMAGE/photo.jpg")
	mustWrite("03_MUSIC/song.mp3")
	mustWrite("04_FILES/app.dmg")
	for _, adhoc := range []string{
		"stitch", "보고서", "어머니강의노트", "여행사진", "결혼준비",
		"부동산", "건강검진", "세금정리", "강의자료", "디자인참고",
	} {
		mustWrite(adhoc + "/a.txt")
	}
	mustWrite("loose.pdf")

	res, err := Scan(root, Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if res.ExistingConvention == nil {
		t.Fatal("expected sequential numbered backbone to be detected despite many ad-hoc folders")
	}
	c := res.ExistingConvention
	if c.Pattern != "numbered" || c.NextPrefix != "05_" || c.CaseStyle != "UPPER" {
		t.Fatalf("unexpected convention: %+v", c)
	}
	wantBackbone := []string{"01_DOCUMENT", "02_IMAGE", "03_MUSIC", "04_FILES"}
	if len(c.Backbone) != len(wantBackbone) {
		t.Fatalf("expected backbone %v, got %v", wantBackbone, c.Backbone)
	}
	for i := range wantBackbone {
		if c.Backbone[i] != wantBackbone[i] {
			t.Fatalf("backbone[%d] = %q, want %q", i, c.Backbone[i], wantBackbone[i])
		}
	}

	byPath := make(map[string]ExistingDirProfile)
	for _, p := range res.ReusableDirProfiles() {
		byPath[p.RelPath] = p
	}
	if !byPath["stitch"].IsOutlier || !byPath["보고서"].IsOutlier || !byPath["어머니강의노트"].IsOutlier {
		t.Fatalf("expected ad-hoc folders to be tagged IsOutlier=true, got stitch=%v 보고서=%v 어머니강의노트=%v",
			byPath["stitch"].IsOutlier, byPath["보고서"].IsOutlier, byPath["어머니강의노트"].IsOutlier)
	}
	if byPath["01_DOCUMENT"].IsOutlier || byPath["04_FILES"].IsOutlier {
		t.Fatalf("backbone folders must not be marked IsOutlier")
	}
}

func TestDetectNamingConventionRejectsSparseRandomNumbers(t *testing.T) {
	profiles := []ExistingDirProfile{
		{RelPath: "10_legacy", Depth: 1},
		{RelPath: "50_Archive", Depth: 1},
		{RelPath: "99_OLD", Depth: 1},
		{RelPath: "Alpha", Depth: 1},
		{RelPath: "계약서", Depth: 1},
		{RelPath: "MyPhotos", Depth: 1},
		{RelPath: "보고서", Depth: 1},
		{RelPath: "gamma", Depth: 1},
	}
	if conv := DetectNamingConvention(profiles); conv != nil {
		t.Fatalf("expected nil convention for sparse non-sequential numbers among ad-hoc dirs, got %+v", conv)
	}
}
