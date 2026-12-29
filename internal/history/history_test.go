package history

import (
	"errors"
	"testing"
	"time"
)

func TestStoreSaveLoadListAndLatestRevertible(t *testing.T) {
	store := NewStore(t.TempDir())

	t1 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)

	tx1 := &Transaction{
		ID:        "20261229-100000-aaaa",
		Timestamp: t1,
		Root:      "/tmp/demo",
		Status:    StatusApplied,
		Moves:     []RecordedMove{{From: "a.pdf", To: "docs/a.pdf", SizeBytes: 12, ModTime: t1}},
	}
	tx2 := &Transaction{
		ID:        "20261229-100100-bbbb",
		Timestamp: t2,
		Root:      "/tmp/demo",
		Status:    StatusPartial,
	}
	tx3 := &Transaction{
		ID:        "20261229-100200-cccc",
		Timestamp: t3,
		Root:      "/tmp/demo",
		Status:    StatusReverted,
	}

	for _, tx := range []*Transaction{tx1, tx2, tx3} {
		if err := store.Save(tx); err != nil {
			t.Fatalf("Save(%s): %v", tx.ID, err)
		}
	}

	loaded, err := store.Load(tx1.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Root != tx1.Root || len(loaded.Moves) != 1 || loaded.Moves[0].To != "docs/a.pdf" {
		t.Fatalf("unexpected loaded tx: %+v", loaded)
	}

	list, err := store.List(2)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0].ID != tx3.ID || list[1].ID != tx2.ID {
		t.Fatalf("unexpected list order: %+v", list)
	}

	latest, err := store.LatestRevertible()
	if err != nil {
		t.Fatalf("LatestRevertible: %v", err)
	}
	if latest.ID != tx2.ID {
		t.Fatalf("got latest revertible %s, want %s", latest.ID, tx2.ID)
	}
}

func TestStoreEmptyLatestRevertible(t *testing.T) {
	store := NewStore(t.TempDir())
	_, err := store.LatestRevertible()
	if !errors.Is(err, ErrNoRevertibleTransaction) {
		t.Fatalf("expected ErrNoRevertibleTransaction, got %v", err)
	}
}

func TestStoreRejectsPathTraversalID(t *testing.T) {
	store := NewStore(t.TempDir())
	if _, err := store.Load("../evil"); err == nil {
		t.Fatal("expected error for traversal ID")
	}
}

func TestWALAppendCommitAndCrashRecovery(t *testing.T) {
	store := NewStore(t.TempDir())
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	// 1. Simulated abrupt crash mid-apply: WAL written, Commit never called.
	txCrash := &Transaction{
		ID:        "20261229-120000-c0de",
		Timestamp: now,
		Root:      "/tmp/demo",
		Status:    StatusInProgress,
	}
	wal, err := store.OpenWAL(txCrash)
	if err != nil {
		t.Fatalf("OpenWAL: %v", err)
	}
	_ = wal.AppendDir("docs")
	_ = wal.AppendMove(RecordedMove{From: "a.pdf", To: "docs/a.pdf", SizeBytes: 42, ModTime: now})
	_ = wal.AppendMove(RecordedMove{From: "b.pdf", To: "docs/b.pdf", SizeBytes: 99, ModTime: now})
	_ = wal.Close() // Crash without Commit!

	recovered, err := store.Load(txCrash.ID)
	if err != nil {
		t.Fatalf("Load crashed WAL: %v", err)
	}
	if recovered.Status != StatusPartial || len(recovered.Moves) != 2 || len(recovered.CreatedDirs) != 1 {
		t.Fatalf("expected recovered partial tx with 2 moves & 1 dir, got %+v", recovered)
	}

	// 2. Normal Commit consolidates JSON and removes WAL sidecar.
	recovered.Status = StatusApplied
	if err := wal.Commit(recovered); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	reloaded, err := store.Load(txCrash.ID)
	if err != nil || reloaded.Status != StatusApplied || len(reloaded.Moves) != 2 {
		t.Fatalf("unexpected committed tx: %+v err=%v", reloaded, err)
	}
}
