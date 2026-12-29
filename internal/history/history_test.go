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
