package planner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/osykdev/tame/internal/scanner"
	"golang.org/x/text/unicode/norm"
)

func writeFixture(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestBuildPlanSecurityAndGuards(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "invoice.pdf"))
	writeFixture(t, filepath.Join(root, "photo.png"))
	writeFixture(t, filepath.Join(root, "already.txt"))
	writeFixture(t, filepath.Join(root, "existing", "keep.pdf"))

	scan, err := scanner.Scan(root, scanner.Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	raw := []RawOperation{
		// Path traversal -> invalid
		{From: "photo.png", To: "../outside/photo.png", Reason: "bad"},
		// Rename attempt with AllowRename=false -> filename preserved automatically
		{From: "invoice.pdf", To: "finance/renamed_invoice.pdf", Reason: "grouped"},
		// No-op -> StatusNoOp and unselected
		{From: "already.txt", To: "already.txt", Reason: "stay"},
		// Hallucinated file -> ignored with warning
		{From: "ghost.pdf", To: "docs/ghost.pdf", Reason: "hallucinated"},
	}

	plan := BuildPlan(scan, "summary", "", raw, Options{AllowRename: false, CaseInsensitive: true})
	if len(plan.Warnings) == 0 {
		t.Fatal("expected warning for hallucinated file")
	}

	byFrom := map[string]Operation{}
	for _, op := range plan.Operations {
		byFrom[op.From] = op
	}

	if op := byFrom["photo.png"]; op.Status != StatusInvalid {
		t.Errorf("expected photo.png invalid, got %+v", op)
	}
	if op := byFrom["invoice.pdf"]; op.Status != StatusValid || op.To != "finance/invoice.pdf" {
		t.Errorf("expected preserved filename finance/invoice.pdf, got %+v", op)
	}
	if op := byFrom["already.txt"]; op.Status != StatusNoOp || op.Selected {
		t.Errorf("expected already.txt noop+unselected, got %+v", op)
	}
}

func TestCollisionDetectionNFCAndCaseInsensitive(t *testing.T) {
	root := t.TempDir()
	// Create an existing file on disk in NFD Korean form ("보고서.pdf")
	nfdName := norm.NFD.String("보고서.pdf")
	nfcName := norm.NFC.String("보고서.pdf")
	writeFixture(t, filepath.Join(root, "docs", nfdName))
	writeFixture(t, filepath.Join(root, "Report.pdf"))
	writeFixture(t, filepath.Join(root, "report.txt"))
	writeFixture(t, filepath.Join(root, nfcName))

	scan, err := scanner.Scan(root, scanner.Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	raw := []RawOperation{
		// Collides with existing NFD file on disk
		{From: nfcName, To: "docs/" + nfcName, Reason: "move to docs"},
		// Collides with another staged op case-insensitively (AllowRename=true)
		{From: "Report.pdf", To: "out/File.pdf", Reason: "a"},
		{From: "report.txt", To: "out/file.pdf", Reason: "b"},
	}

	plan := BuildPlan(scan, "s", "", raw, Options{AllowRename: true, CaseInsensitive: true})
	for _, op := range plan.Operations {
		if op.Status != StatusConflict {
			t.Errorf("expected StatusConflict for %+v", op)
		}
	}

	// Unchecking one peer op should resolve the peer conflict immediately!
	var pdfOpID string
	for _, op := range plan.Operations {
		if op.From == "Report.pdf" {
			pdfOpID = op.ID
		}
	}
	ToggleOperation(plan, scan, pdfOpID, Options{AllowRename: true, CaseInsensitive: true})

	for _, op := range plan.Operations {
		if op.From == "report.txt" && op.Status != StatusValid {
			t.Errorf("expected report.txt to become valid after peer toggle, got %+v", op)
		}
	}
}

func TestDisallowChainMoves(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "a.txt"))
	writeFixture(t, filepath.Join(root, "b.txt"))

	scan, err := scanner.Scan(root, scanner.Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	raw := []RawOperation{
		{From: "a.txt", To: "b.txt", Reason: "chain"},
		{From: "b.txt", To: "c.txt", Reason: "chain"},
	}

	plan := BuildPlan(scan, "s", "", raw, Options{AllowRename: true, CaseInsensitive: true})
	for _, op := range plan.Operations {
		if op.From == "a.txt" && op.Status != StatusConflict {
			t.Errorf("expected chain move a.txt->b.txt to be StatusConflict, got %+v", op)
		}
	}
}

func TestInlineEditFolderRenameAndRefinementLocks(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "a.pdf"))
	writeFixture(t, filepath.Join(root, "b.pdf"))

	scan, err := scanner.Scan(root, scanner.Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	opts := Options{AllowRename: false, CaseInsensitive: true}

	plan := BuildPlan(scan, "v1", "", []RawOperation{
		{From: "a.pdf", To: "receipts/a.pdf", Reason: "r1"},
		{From: "b.pdf", To: "receipts/b.pdf", Reason: "r2"},
	}, opts)

	// Inline edit destination directory of a.pdf
	if err := EditDestination(plan, scan, plan.Operations[0].ID, "taxes/2026", opts); err != nil {
		t.Fatalf("EditDestination: %v", err)
	}
	if plan.Operations[0].To != "taxes/2026/a.pdf" || !plan.Operations[0].UserEdited {
		t.Fatalf("unexpected edited op: %+v", plan.Operations[0])
	}

	// Reject traversal in inline edit
	if err := EditDestination(plan, scan, plan.Operations[0].ID, "../evil", opts); err == nil {
		t.Fatal("expected error for traversal edit")
	}

	// Reject macOS bundle in inline edit
	if err := EditDestination(plan, scan, plan.Operations[0].ID, "Fake.app/inside", opts); err == nil {
		t.Fatal("expected error for macOS bundle edit")
	}

	// Toggle b.pdf off
	ToggleOperation(plan, scan, plan.Operations[1].ID, opts)
	if plan.Operations[1].Selected || !plan.Operations[1].UserToggled {
		t.Fatalf("expected b.pdf unselected + UserToggled")
	}

	// MergeRefinedPlan must preserve a.pdf's manual destination and b.pdf's manual toggle!
	merged := MergeRefinedPlan(plan, "v2", "combine", []RawOperation{
		{From: "a.pdf", To: "finance/a.pdf", Reason: "ai new"},
		{From: "b.pdf", To: "finance/b.pdf", Reason: "ai new"},
	}, scan, opts)

	if merged.Operations[0].To != "taxes/2026/a.pdf" {
		t.Errorf("expected locked destination taxes/2026/a.pdf, got %s", merged.Operations[0].To)
	}
	if merged.Operations[1].To != "finance/b.pdf" || merged.Operations[1].Selected {
		t.Errorf("expected b.pdf updated dest with preserved unselected toggle, got %+v", merged.Operations[1])
	}

	// Batch folder rename
	if err := RenameFolderGroup(merged, scan, "finance", "archive/finance", opts); err != nil {
		t.Fatalf("RenameFolderGroup: %v", err)
	}
	if merged.Operations[1].To != "archive/finance/b.pdf" {
		t.Errorf("expected archive/finance/b.pdf, got %s", merged.Operations[1].To)
	}
}

func TestBuildPlanPreservesOmittedFilesAndNFCMatchWithoutFalseWarning(t *testing.T) {
	root := t.TempDir()
	nfdFile := norm.NFD.String("수강확인서.pdf")
	writeFixture(t, filepath.Join(root, nfdFile))
	writeFixture(t, filepath.Join(root, "Coupang.pdf"))

	scan, err := scanner.Scan(root, scanner.Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	// LLM responds in NFC for only 1 of 2 files
	plan := BuildPlan(scan, "s", "", []RawOperation{
		{From: norm.NFC.String("수강확인서.pdf"), To: norm.NFC.String("교육/수강확인서.pdf"), Reason: "edu"},
	}, Options{AllowRename: false, CaseInsensitive: true})

	if len(plan.Operations) != 2 {
		t.Fatalf("expected omitted file to remain in plan (2 ops), got %d: %+v", len(plan.Operations), plan.Operations)
	}
	if len(plan.Warnings) == 0 {
		t.Fatal("expected warning noting AI left 1 file unassigned")
	}
	for _, op := range plan.Operations {
		if strings.Contains(op.Warning, "preserved original filename") {
			t.Errorf("unexpected false rename warning for NFD/NFC identical Korean filename: %+v", op)
		}
	}
}

func TestBuildPlansDeduplicatesIdenticalStrategies(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "a.pdf"))
	writeFixture(t, filepath.Join(root, "b.pdf"))
	scan, _ := scanner.Scan(root, scanner.Options{})

	plans := BuildPlans(scan, "", []PlanInput{
		{Title: "By Topic", Summary: "topic", Operations: []RawOperation{{From: "a.pdf", To: "docs/a.pdf"}, {From: "b.pdf", To: "docs/b.pdf"}}},
		{Title: "Duplicate", Summary: "dup", Operations: []RawOperation{{From: "a.pdf", To: "docs/a.pdf"}, {From: "b.pdf", To: "docs/b.pdf"}}},
		{Title: "Numbered", Summary: "num", Operations: []RawOperation{{From: "a.pdf", To: "01_docs/a.pdf"}, {From: "b.pdf", To: "02_misc/b.pdf"}}},
	}, DefaultOptions())

	if len(plans) != 2 {
		t.Fatalf("expected duplicate option removed (2 plans), got %d", len(plans))
	}
	if plans[0].Title != "By Topic" || plans[1].Title != "Numbered" {
		t.Errorf("unexpected titles: %s, %s", plans[0].Title, plans[1].Title)
	}
}

func TestBuildPlansFiltersDegenerateOneFolderPerFilePlan(t *testing.T) {
	root := t.TempDir()
	files := []string{"f1.pdf", "f2.pdf", "f3.pdf", "f4.pdf", "f5.pdf", "f6.pdf"}
	for _, f := range files {
		writeFixture(t, filepath.Join(root, f))
	}
	scan, _ := scanner.Scan(root, scanner.Options{})

	goodOps := []RawOperation{
		{From: "f1.pdf", To: "docs/f1.pdf"},
		{From: "f2.pdf", To: "docs/f2.pdf"},
		{From: "f3.pdf", To: "finance/f3.pdf"},
		{From: "f4.pdf", To: "finance/f4.pdf"},
		{From: "f5.pdf", To: "work/f5.pdf"},
		{From: "f6.pdf", To: "work/f6.pdf"},
	}
	badOnePerFile := []RawOperation{
		{From: "f1.pdf", To: "01_misc/f1.pdf"},
		{From: "f2.pdf", To: "02_misc/f2.pdf"},
		{From: "f3.pdf", To: "03_misc/f3.pdf"},
		{From: "f4.pdf", To: "04_misc/f4.pdf"},
		{From: "f5.pdf", To: "05_misc/f5.pdf"},
		{From: "f6.pdf", To: "06_misc/f6.pdf"},
	}

	plans := BuildPlans(scan, "", []PlanInput{
		{Title: "By Topic", Summary: "good", Operations: goodOps},
		{Title: "Broken Numbered", Summary: "bad", Operations: badOnePerFile},
	}, DefaultOptions())

	if len(plans) != 1 || plans[0].Title != "By Topic" {
		t.Fatalf("expected degenerate 1-folder-per-file plan to be filtered out, got %+v", plans)
	}
}

func TestBuildPlansDropsSynonymDuplicatePartitionButKeepsNumberedVariant(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "a.pdf"))
	writeFixture(t, filepath.Join(root, "b.pdf"))
	scan, _ := scanner.Scan(root, scanner.Options{})

	plans := BuildPlans(scan, "", []PlanInput{
		{Title: "By Document Type", Summary: "a", Operations: []RawOperation{{From: "a.pdf", To: "Education/a.pdf"}, {From: "b.pdf", To: "Finance/b.pdf"}}},
		{Title: "By Category", Summary: "synonym", Operations: []RawOperation{{From: "a.pdf", To: "Academic/a.pdf"}, {From: "b.pdf", To: "Billing/b.pdf"}}},
		{Title: "Numbered", Summary: "numbered", Operations: []RawOperation{{From: "a.pdf", To: "01_Education/a.pdf"}, {From: "b.pdf", To: "02_Finance/b.pdf"}}},
	}, DefaultOptions())

	if len(plans) != 2 {
		t.Fatalf("expected synonym duplicate removed while keeping numbered variant (2 plans), got %d", len(plans))
	}
	if plans[0].Title != "By Document Type" || plans[1].Title != "Numbered" {
		t.Errorf("unexpected remaining plans: %s, %s", plans[0].Title, plans[1].Title)
	}
}

func TestSmartRenameOnlyAllowsOpaqueFilenamesAndPreservesExtension(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "Safari.pdf"))
	writeFixture(t, filepath.Join(root, "수강확인서.pdf"))
	scan, _ := scanner.Scan(root, scanner.Options{})

	opts := DefaultOptions()
	opts.SmartRename = true

	plan := BuildPlan(scan, "smart rename", "", []RawOperation{
		{From: "Safari.pdf", To: "영수증/2026-01_카드결제내역", Reason: "decoded from content"},
		{From: "수강확인서.pdf", To: "교육/renamed_clear_file.pdf", Reason: "should not rename clear name"},
	}, opts)

	byFrom := map[string]Operation{}
	for _, op := range plan.Operations {
		byFrom[op.From] = op
	}

	if got := byFrom["Safari.pdf"]; got.Status != StatusValid || got.To != "영수증/2026-01_카드결제내역.pdf" {
		t.Fatalf("expected opaque Safari.pdf smart-renamed with preserved .pdf extension, got %+v", got)
	}
	if got := byFrom["수강확인서.pdf"]; got.Status != StatusValid || got.To != "교육/수강확인서.pdf" {
		t.Fatalf("expected clear filename 수강확인서.pdf kept verbatim under SmartRename, got %+v", got)
	}

	// Inline editing an opaque file under SmartRename allows editing both folder & filename (preserving extension).
	if err := EditDestination(plan, scan, byFrom["Safari.pdf"].ID, "금융/카드명세서", opts); err != nil {
		t.Fatalf("EditDestination opaque: %v", err)
	}
	// Inline editing a clear file under SmartRename edits folder only and preserves original basename.
	if err := EditDestination(plan, scan, byFrom["수강확인서.pdf"].ID, "문서/2026", opts); err != nil {
		t.Fatalf("EditDestination clear: %v", err)
	}
	if plan.RenamedCount() != 1 {
		t.Fatalf("expected RenamedCount=1, got %d", plan.RenamedCount())
	}
	for _, op := range plan.Operations {
		if op.From == "Safari.pdf" && op.To != "금융/카드명세서.pdf" {
			t.Errorf("expected opaque inline edit -> 금융/카드명세서.pdf, got %s", op.To)
		}
		if op.From == "수강확인서.pdf" && op.To != "문서/2026/수강확인서.pdf" {
			t.Errorf("expected clear inline edit -> 문서/2026/수강확인서.pdf, got %s", op.To)
		}
	}
}

func TestToggleAndRenameParentFolderAffectsNestedSubfolders(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "a.pdf"))
	writeFixture(t, filepath.Join(root, "b.pdf"))
	writeFixture(t, filepath.Join(root, "c.pdf"))
	scan, _ := scanner.Scan(root, scanner.Options{})
	opts := DefaultOptions()

	plan := BuildPlan(scan, "nested", "", []RawOperation{
		{From: "a.pdf", To: "Finance/Statements/a.pdf"},
		{From: "b.pdf", To: "Finance/Tax/b.pdf"},
		{From: "c.pdf", To: "Work/c.pdf"},
	}, opts)

	// Toggle parent folder Finance -> unselects both nested subfolders, leaves Work/ selected
	ToggleFolder(plan, scan, "Finance", opts)
	for _, op := range plan.Operations {
		if (op.From == "a.pdf" || op.From == "b.pdf") && op.Selected {
			t.Errorf("expected %s unselected when toggling parent Finance, got selected", op.From)
		}
		if op.From == "c.pdf" && !op.Selected {
			t.Errorf("expected c.pdf in Work/ untouched")
		}
	}

	// Rename parent folder Finance -> Personal/Money preserves nested subfolder suffixes!
	if err := RenameFolderGroup(plan, scan, "Finance", "Personal/Money", opts); err != nil {
		t.Fatalf("RenameFolderGroup parent: %v", err)
	}
	byFrom := map[string]Operation{}
	for _, op := range plan.Operations {
		byFrom[op.From] = op
	}
	if byFrom["a.pdf"].To != "Personal/Money/Statements/a.pdf" {
		t.Errorf("expected Personal/Money/Statements/a.pdf, got %s", byFrom["a.pdf"].To)
	}
	if byFrom["b.pdf"].To != "Personal/Money/Tax/b.pdf" {
		t.Errorf("expected Personal/Money/Tax/b.pdf, got %s", byFrom["b.pdf"].To)
	}
	if byFrom["c.pdf"].To != "Work/c.pdf" {
		t.Errorf("expected Work/c.pdf untouched, got %s", byFrom["c.pdf"].To)
	}
}
