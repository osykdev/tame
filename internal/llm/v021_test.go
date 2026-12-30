package llm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
)

func TestBuildStyleMemoryExtractsRecentAppliedPreferencesOnly(t *testing.T) {
	txs := []*history.Transaction{
		{
			ID:     "tx-1",
			Status: history.StatusReverted, // should be ignored
			Moves:  []history.RecordedMove{{From: "a.pdf", To: "RevertedDir/a.pdf"}},
		},
		{
			ID:     "tx-2",
			Status: history.StatusApplied,
			Moves: []history.RecordedMove{
				{From: "KB거래내역_01.pdf", To: "금융·주거/거래·대출/KB거래내역_01.pdf"},
				{From: "KB거래내역_02.pdf", To: "금융·주거/거래·대출/KB거래내역_02.pdf"},
				{From: "Docker.dmg", To: "개발·설치/Docker.dmg"},
			},
		},
	}

	mem := BuildStyleMemory(txs, 8)
	if len(mem) != 2 {
		t.Fatalf("expected 2 style memory entries, got %+v", mem)
	}
	joined := strings.Join(mem, "\n")
	if strings.Contains(joined, "RevertedDir") {
		t.Fatalf("reverted transactions must not enter style memory: %s", joined)
	}
	if !strings.Contains(joined, "금융·주거/거래·대출") || !strings.Contains(joined, "KB거래내역_01.pdf") {
		t.Fatalf("expected applied folder preference in style memory, got: %s", joined)
	}
}

func TestEnforceSiblingCoLocationKeepsMultiFormatAndVersionPairsTogether(t *testing.T) {
	root := t.TempDir()
	files := []string{
		"풍진검사결과_보고서.pdf",
		"풍진검사결과_보고서.png",
		"기말고사_양식(수정중).hwp",
		"기말고사_양식[읽기 전용].hwp",
		"1.pdf", // opaque: must NOT be paired with 1.jpg
		"1.jpg",
	}
	for _, f := range files {
		_ = os.WriteFile(filepath.Join(root, f), []byte("data"), 0o644)
	}

	scan, err := scanner.Scan(root, scanner.Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	ops := make([]planner.RawOperation, len(scan.Entries))
	for i, e := range scan.Entries {
		switch e.RelPath {
		case "풍진검사결과_보고서.pdf":
			ops[i] = planner.RawOperation{From: e.RelPath, To: "건강·의료/" + e.RelPath, Reason: "medical doc"}
		case "풍진검사결과_보고서.png":
			ops[i] = planner.RawOperation{From: e.RelPath, To: "이미지/" + e.RelPath, Reason: "image"}
		case "기말고사_양식(수정중).hwp":
			ops[i] = planner.RawOperation{From: e.RelPath, To: "교육/시험/" + e.RelPath, Reason: "exam"}
		case "기말고사_양식[읽기 전용].hwp":
			ops[i] = planner.RawOperation{From: e.RelPath, To: "문서/" + e.RelPath, Reason: "doc"}
		case "1.pdf":
			ops[i] = planner.RawOperation{From: e.RelPath, To: "문서/1.pdf", Reason: "pdf"}
		case "1.jpg":
			ops[i] = planner.RawOperation{From: e.RelPath, To: "사진/1.jpg", Reason: "photo"}
		}
	}

	EnforceSiblingCoLocation(scan, ops)

	byFrom := map[string]string{}
	for _, op := range ops {
		byFrom[op.From] = planner.DestDir(op.To)
	}
	// Tie between .pdf (priority 3) and .png (priority 1) -> .pdf's folder 건강·의료 wins!
	if byFrom["풍진검사결과_보고서.png"] != "건강·의료" {
		t.Errorf("expected 풍진검사결과_보고서.png co-located into 건강·의료, got %s", byFrom["풍진검사결과_보고서.png"])
	}
	// Both versions of 기말고사_양식 must land in the exact same folder
	if byFrom["기말고사_양식(수정중).hwp"] != byFrom["기말고사_양식[읽기 전용].hwp"] {
		t.Errorf("expected sibling hwp versions in same folder, got %q vs %q", byFrom["기말고사_양식(수정중).hwp"], byFrom["기말고사_양식[읽기 전용].hwp"])
	}
	// Opaque 1.pdf and 1.jpg must stay independent
	if byFrom["1.pdf"] == byFrom["1.jpg"] {
		t.Errorf("opaque 1.pdf and 1.jpg should NOT be forced into same folder")
	}
}

func TestSanitizeStage1RelabelsFlatNestedTreeToByTopic(t *testing.T) {
	resp := &stage1Response{
		Options: []stage1Option{
			{
				Title: "Nested Tree",
				Folders: []stage1Folder{
					{Name: "교육·수업"},
					{Name: "금융·주거"},
				},
			},
			{
				Title: "Nested Tree",
				Folders: []stage1Folder{
					{Name: "교육/수업"},
					{Name: "생활/금융·주거"},
				},
			},
		},
	}
	sanitizeStage1Response(resp, false)
	if resp.Options[0].Title != "By Topic" {
		t.Errorf("expected flat 'Nested Tree' relabeled honestly to 'By Topic', got %q", resp.Options[0].Title)
	}
	if resp.Options[1].Title != "Nested Tree" {
		t.Errorf("expected genuinely nested 'Nested Tree' to keep its title, got %q", resp.Options[1].Title)
	}
}

func TestStage1PromptIncludesBackboneAndPeerExtensionForMatchExisting(t *testing.T) {
	scan := &scanner.ScanResult{
		Root: "/tmp/test",
		Entries: []scanner.FileEntry{
			{RelPath: "contract.pdf", Ext: ".pdf", SizeBytes: 1024},
			{RelPath: "main.py", Ext: ".py", SizeBytes: 512},
			{RelPath: "schema.sql", Ext: ".sql", SizeBytes: 512},
		},
		ExistingDirProfiles: []scanner.ExistingDirProfile{
			{RelPath: "01_DOCUMENT", Depth: 1, FileCount: 10},
			{RelPath: "02_IMAGE", Depth: 1, FileCount: 5},
			{RelPath: "03_MUSIC", Depth: 1, FileCount: 3},
			{RelPath: "04_FILES", Depth: 1, FileCount: 8},
			{RelPath: "stitch", Depth: 1, FileCount: 2, IsOutlier: true},
		},
		ExistingConvention: &scanner.NamingConvention{
			Pattern:    "numbered",
			NextPrefix: "05_",
			CaseStyle:  "UPPER",
			Backbone:   []string{"01_DOCUMENT", "02_IMAGE", "03_MUSIC", "04_FILES"},
			Summary:    `"01_..." UPPER (next: 05_)`,
		},
	}
	req := PlanRequest{Scan: scan}
	sum := BuildClusterSummary(scan)
	msgs := buildUnifiedStage1Messages(req, sum, nil, []int{0, 1, 2}, false, nil)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	sys := msgs[0].Content
	for _, want := range []string{
		"05_",
		"01_DOCUMENT, 02_IMAGE, 03_MUSIC, 04_FILES",
		"EXTEND TOP-LEVEL PEERS",
		"CREATE 1-3 NEW TOP-LEVEL PEER FOLDERS",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("expected stage 1 system prompt to contain %q", want)
		}
	}
}
