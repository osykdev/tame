package llm

import (
	"fmt"
	"testing"
	"time"

	"github.com/osykdev/tame/internal/scanner"
)

func TestBuildClusterSummaryConservativeAndYearAware(t *testing.T) {
	t2024 := time.Date(2024, 5, 10, 10, 0, 0, 0, time.UTC)
	t2026 := time.Date(2026, 3, 14, 12, 0, 0, 0, time.UTC)

	var entries []scanner.FileEntry
	// 1. 12 iPhone photos from 2024 + 10 from 2026 -> MUST form 2 separate year-aware clusters!
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("IMG_%04d.HEIC", i)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".heic", ModTime: t2024})
	}
	for i := 100; i < 110; i++ {
		name := fmt.Sprintf("IMG_%04d.HEIC", i)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".heic", ModTime: t2026})
	}

	// 2. 6 macOS screenshots from 2026 -> 1 cluster
	for i := 1; i <= 6; i++ {
		name := fmt.Sprintf("Screenshot 2026-03-14 at 12.0%d.11.png", i)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".png", ModTime: t2026})
	}

	// 3. 5 KakaoTalk photos from 2026 -> 1 cluster
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("KakaoTalk_2026031%d_10150%d.jpg", i, i)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".jpg", ModTime: t2026})
	}

	// 4. Semantically distinct human filenames sharing same year/ext -> MUST NOT merge!
	distinct := []string{
		"2026_계약서.pdf",
		"2026_영수증.pdf",
		"2026_수강확인서.pdf",
		"2026_예비군_소집통지서.pdf",
		"Coupang.pdf",
		"blog-automation-config.json",
	}
	for _, name := range distinct {
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".pdf", ModTime: t2026})
	}

	scan := &scanner.ScanResult{Root: "/tmp/huge", Entries: entries}
	sum := BuildClusterSummary(scan)

	if sum.TotalFiles != len(entries) {
		t.Fatalf("TotalFiles=%d, want %d", sum.TotalFiles, len(entries))
	}
	if len(sum.Clusters) != 4 {
		t.Fatalf("expected 4 clusters (IMG 2024, IMG 2026, Screenshot 2026, KakaoTalk 2026), got %d: %+v", len(sum.Clusters), sum.Clusters)
	}
	if sum.ClusteredFiles != 12+10+6+5 {
		t.Fatalf("ClusteredFiles=%d, want 33", sum.ClusteredFiles)
	}
	if len(sum.UniqueIndices) != len(distinct) {
		t.Fatalf("expected %d unique files untouched, got %d", len(distinct), len(sum.UniqueIndices))
	}

	// Verify 2024 and 2026 IMG clusters were NOT merged across years
	yearsSeen := map[int]int{}
	for _, c := range sum.Clusters {
		if c.Pattern == "img_<NUM>.heic" {
			yearsSeen[c.Year] = c.Count
		}
	}
	if yearsSeen[2024] != 12 || yearsSeen[2026] != 10 {
		t.Fatalf("expected separate year buckets for IMG_<NUM>.heic, got %+v", yearsSeen)
	}
}

func TestBuildClusterSummary5000FilesSpeedAndDeterminism(t *testing.T) {
	t2026 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	entries := make([]scanner.FileEntry, 0, 5000)
	for i := 0; i < 4500; i++ {
		name := fmt.Sprintf("IMG_%05d.JPG", i)
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".jpg", ModTime: t2026})
	}
	for i := 0; i < 500; i++ {
		name := fmt.Sprintf("project_alpha_note_%d_v%d.md", i, i%3)
		if i%2 == 0 {
			name = fmt.Sprintf("unique_topic_%c_%d.pdf", 'a'+(i%26), i)
		}
		entries = append(entries, scanner.FileEntry{RelPath: name, Name: name, Ext: ".pdf", ModTime: t2026})
	}

	scan := &scanner.ScanResult{Root: "/tmp/5k", Entries: entries}
	start := time.Now()
	sum := BuildClusterSummary(scan)
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Errorf("clustering 5,000 files took %v, expected well under 2s", elapsed)
	}
	if sum.ClusteredFiles < 4500 {
		t.Fatalf("expected at least 4500 clustered files, got %d", sum.ClusteredFiles)
	}

	sample := StratifiedSampleIndices(scan, sum.UniqueIndices, MaxStage1SampleFiles)
	if len(sample) > MaxStage1SampleFiles {
		t.Fatalf("expected <= %d stratified samples, got %d", MaxStage1SampleFiles, len(sample))
	}
}

func TestKoreanScreenshotsAMPMAndCopySuffixesAndCohesionSort(t *testing.T) {
	t2026 := time.Date(2026, 3, 14, 10, 0, 0, 0, time.UTC)
	entries := []scanner.FileEntry{
		// 2 오전 + 2 오후 Korean macOS screenshots -> must merge into 1 cluster of 4!
		{RelPath: "스크린샷 2026-03-14 오전 9.15.30.png", Name: "스크린샷 2026-03-14 오전 9.15.30.png", Ext: ".png", ModTime: t2026},
		{RelPath: "스크린샷 2026-03-14 오전 11.20.01.png", Name: "스크린샷 2026-03-14 오전 11.20.01.png", Ext: ".png", ModTime: t2026},
		{RelPath: "스크린샷 2026-03-14 오후 2.15.30.png", Name: "스크린샷 2026-03-14 오후 2.15.30.png", Ext: ".png", ModTime: t2026},
		{RelPath: "스크린샷 2026-03-14 오후 6.45.12 (1).png", Name: "스크린샷 2026-03-14 오후 6.45.12 (1).png", Ext: ".png", ModTime: t2026},
		// Related project files across extensions -> cohesion sort should place adjacent
		{RelPath: "zeta_misc.txt", Name: "zeta_misc.txt", Ext: ".txt", ModTime: t2026},
		{RelPath: "acme_wireframe.fig", Name: "acme_wireframe.fig", Ext: ".fig", ModTime: t2026},
		{RelPath: "alpha_unrelated.pdf", Name: "alpha_unrelated.pdf", Ext: ".pdf", ModTime: t2026},
		{RelPath: "acme_spec.docx", Name: "acme_spec.docx", Ext: ".docx", ModTime: t2026},
	}

	scan := &scanner.ScanResult{Root: "/tmp/ko", Entries: entries}
	sum := BuildClusterSummary(scan)
	if len(sum.Clusters) != 1 || sum.Clusters[0].Count != 4 {
		t.Fatalf("expected Korean AM/PM + copy suffix screenshots to form 1 cluster of 4, got %+v", sum.Clusters)
	}

	ordered := SortUniqueIndicesForCohesion(scan, sum.UniqueIndices)
	// acme_spec.docx and acme_wireframe.fig share topic token "acme" so they must be adjacent at the front!
	firstTwo := []string{entries[ordered[0]].RelPath, entries[ordered[1]].RelPath}
	if !((firstTwo[0] == "acme_spec.docx" && firstTwo[1] == "acme_wireframe.fig") ||
		(firstTwo[0] == "acme_wireframe.fig" && firstTwo[1] == "acme_spec.docx")) {
		t.Fatalf("expected acme siblings adjacent via cohesion sort, got %v", firstTwo)
	}
}
