package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/planner"
	"github.com/osykdev/tame/internal/scanner"
)

func mustCreate(t *testing.T, p string, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func assertExists(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("expected %s to exist: %v", p, err)
	}
}

func assertNotExists(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s not to exist, got err=%v", p, err)
	}
}

func TestApplyAndUndoRoundtripCleansOnlyCreatedDirs(t *testing.T) {
	root := t.TempDir()
	store := history.NewStore(t.TempDir())

	mustCreate(t, filepath.Join(root, "invoice.pdf"), "pdf-bytes")
	mustCreate(t, filepath.Join(root, "spec.md"), "spec-bytes")
	// Pre-existing directory with its own file must survive undo!
	mustCreate(t, filepath.Join(root, "existing", "keep.txt"), "keep")

	scan, err := scanner.Scan(root, scanner.Options{})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	plan := planner.BuildPlan(scan, "test", "sort", []planner.RawOperation{
		{From: "invoice.pdf", To: "finance/2026/invoice.pdf", Reason: "receipt"},
		{From: "spec.md", To: "existing/spec.md", Reason: "docs"},
	}, planner.DefaultOptions())

	var progressCalls int
	tx, err := Apply(context.Background(), plan, store, ApplyMeta{Prompt: "sort", Model: "test"}, func(p Progress) {
		progressCalls++
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if tx.Status != history.StatusApplied || progressCalls != 2 {
		t.Fatalf("unexpected tx status=%s progress=%d", tx.Status, progressCalls)
	}

	assertExists(t, filepath.Join(root, "finance/2026/invoice.pdf"))
	assertExists(t, filepath.Join(root, "existing/spec.md"))
	assertNotExists(t, filepath.Join(root, "invoice.pdf"))
	assertNotExists(t, filepath.Join(root, "spec.md"))

	if len(tx.CreatedDirs) != 2 || tx.CreatedDirs[0] != "finance" || tx.CreatedDirs[1] != "finance/2026" {
		t.Fatalf("unexpected CreatedDirs: %+v", tx.CreatedDirs)
	}

	// Undo must restore both files, remove finance/2026 & finance, and keep existing/
	if err := ExecuteUndo(tx, store, false); err != nil {
		t.Fatalf("ExecuteUndo: %v", err)
	}
	assertExists(t, filepath.Join(root, "invoice.pdf"))
	assertExists(t, filepath.Join(root, "spec.md"))
	assertNotExists(t, filepath.Join(root, "finance"))
	assertExists(t, filepath.Join(root, "existing/keep.txt"))

	reloaded, err := store.Load(tx.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.Status != history.StatusReverted {
		t.Fatalf("expected reverted status, got %s", reloaded.Status)
	}
}

func TestUndoAllOrNothingAbortOnCollision(t *testing.T) {
	root := t.TempDir()
	store := history.NewStore(t.TempDir())

	mustCreate(t, filepath.Join(root, "a.txt"), "aaa")
	mustCreate(t, filepath.Join(root, "b.txt"), "bbb")

	scan, _ := scanner.Scan(root, scanner.Options{})
	plan := planner.BuildPlan(scan, "s", "", []planner.RawOperation{
		{From: "a.txt", To: "sub/a.txt", Reason: "r"},
		{From: "b.txt", To: "sub/b.txt", Reason: "r"},
	}, planner.DefaultOptions())

	tx, err := Apply(context.Background(), plan, store, ApplyMeta{}, nil)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Create a new file at original location of a.txt to trigger collision
	mustCreate(t, filepath.Join(root, "a.txt"), "new-file")

	err = ExecuteUndo(tx, store, false)
	var blocked *UndoBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("expected UndoBlockedError, got %v", err)
	}

	// All-or-nothing: b.txt must STILL be at sub/b.txt (nothing moved!)
	assertExists(t, filepath.Join(root, "sub/a.txt"))
	assertExists(t, filepath.Join(root, "sub/b.txt"))
	assertNotExists(t, filepath.Join(root, "b.txt"))
}

func TestUndoModifiedFileRequiresConfirmation(t *testing.T) {
	root := t.TempDir()
	store := history.NewStore(t.TempDir())

	mustCreate(t, filepath.Join(root, "notes.txt"), "v1")
	scan, _ := scanner.Scan(root, scanner.Options{})
	plan := planner.BuildPlan(scan, "s", "", []planner.RawOperation{
		{From: "notes.txt", To: "docs/notes.txt", Reason: "r"},
	}, planner.DefaultOptions())

	tx, err := Apply(context.Background(), plan, store, ApplyMeta{}, nil)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Modify file content after move
	mustCreate(t, filepath.Join(root, "docs/notes.txt"), "v2-longer-content")

	err = ExecuteUndo(tx, store, false)
	var modErr *UndoModifiedError
	if !errors.As(err, &modErr) {
		t.Fatalf("expected UndoModifiedError, got %v", err)
	}

	// With allowModified=true, undo succeeds and preserves modified content
	if err := ExecuteUndo(tx, store, true); err != nil {
		t.Fatalf("ExecuteUndo(allowModified=true): %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "notes.txt"))
	if string(got) != "v2-longer-content" {
		t.Fatalf("got content %q, want v2-longer-content", string(got))
	}
}

func TestApplyPreCheckAbortsOnExternalChange(t *testing.T) {
	root := t.TempDir()
	store := history.NewStore(t.TempDir())

	mustCreate(t, filepath.Join(root, "a.txt"), "1")
	mustCreate(t, filepath.Join(root, "b.txt"), "2")
	scan, _ := scanner.Scan(root, scanner.Options{})
	plan := planner.BuildPlan(scan, "s", "", []planner.RawOperation{
		{From: "a.txt", To: "out/a.txt", Reason: "r"},
		{From: "b.txt", To: "out/b.txt", Reason: "r"},
	}, planner.DefaultOptions())

	// Externally create out/b.txt before Apply runs
	mustCreate(t, filepath.Join(root, "out/b.txt"), "conflict")

	if _, err := Apply(context.Background(), plan, store, ApplyMeta{}, nil); err == nil {
		t.Fatal("expected pre-check error")
	}
	// Neither file should have moved
	assertExists(t, filepath.Join(root, "a.txt"))
	assertNotExists(t, filepath.Join(root, "out/a.txt"))
}
