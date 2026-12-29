package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/osykdev/tame/internal/history"
	"github.com/osykdev/tame/internal/planner"
)

// ApplyMeta carries descriptive metadata stored in the transaction journal.
type ApplyMeta struct {
	Prompt string
	Model  string
}

// Progress reports execution progress for TUI or CLI status updates.
type Progress struct {
	Completed   int
	Total       int
	CurrentFrom string
	CurrentTo   string
}

// UndoBlocker describes why a transaction cannot be safely reverted.
type UndoBlocker struct {
	From   string
	To     string
	Reason string
}

// ModifiedFile records a file whose size or mtime changed after it was moved.
type ModifiedFile struct {
	Path            string
	RecordedSize    int64
	CurrentSize     int64
	RecordedModTime time.Time
	CurrentModTime  time.Time
}

// UndoInspection holds the pre-check result for an undo operation.
type UndoInspection struct {
	Transaction *history.Transaction
	Blockers    []UndoBlocker
	Modified    []ModifiedFile
}

// UndoBlockedError is returned when all-or-nothing pre-checks find blockers.
type UndoBlockedError struct {
	Blockers []UndoBlocker
}

func (e *UndoBlockedError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "undo aborted (no files were moved): %d conflict(s) detected:", len(e.Blockers))
	for _, blk := range e.Blockers {
		fmt.Fprintf(&b, "\n  - %s -> %s: %s", blk.To, blk.From, blk.Reason)
	}
	return b.String()
}

// UndoModifiedError is returned when moved files were modified and allowModified is false.
type UndoModifiedError struct {
	Modified []ModifiedFile
}

func (e *UndoModifiedError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d file(s) were modified after being moved:", len(e.Modified))
	for _, m := range e.Modified {
		fmt.Fprintf(&b, "\n  - %s", m.Path)
	}
	return b.String()
}

// Apply validates disk state, executes staged moves atomically, and persists an incremental JSON journal.
func Apply(
	ctx context.Context,
	plan *planner.Plan,
	store *history.Store,
	meta ApplyMeta,
	onProgress func(Progress),
) (*history.Transaction, error) {
	if plan == nil {
		return nil, errors.New("plan is nil")
	}

	var staged []planner.Operation
	for _, op := range plan.Operations {
		if !op.Selected {
			continue
		}
		if op.Status != planner.StatusValid {
			return nil, fmt.Errorf("cannot apply: staged operation %s -> %s has status %s (%s)", op.From, op.To, op.Status, op.Warning)
		}
		staged = append(staged, op)
	}
	if len(staged) == 0 {
		return nil, errors.New("no staged operations to apply")
	}

	// Pre-apply re-stat: catch any external filesystem drift before touching disk.
	for _, op := range staged {
		absFrom := filepath.Join(plan.Root, filepath.FromSlash(op.From))
		fi, err := os.Lstat(absFrom)
		if err != nil {
			return nil, fmt.Errorf("pre-check failed: source %s is unavailable: %w", op.From, err)
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("pre-check failed: source %s is not a regular file", op.From)
		}

		absTo := filepath.Join(plan.Root, filepath.FromSlash(op.To))
		if _, err := os.Lstat(absTo); err == nil {
			return nil, fmt.Errorf("pre-check failed: destination %s already exists", op.To)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("pre-check failed: stat destination %s: %w", op.To, err)
		}
	}

	now := time.Now().UTC()
	txID, err := history.NewID(now)
	if err != nil {
		return nil, err
	}

	tx := &history.Transaction{
		ID:          txID,
		Timestamp:   now,
		Root:        plan.Root,
		Prompt:      meta.Prompt,
		Model:       meta.Model,
		Status:      history.StatusInProgress,
		Moves:       make([]history.RecordedMove, 0, len(staged)),
		CreatedDirs: []string{},
	}
	wal, err := store.OpenWAL(tx)
	if err != nil {
		return nil, fmt.Errorf("initialize transaction journal: %w", err)
	}
	defer wal.Close()

	createdSet := make(map[string]bool)

	markPartial := func(cause error) (*history.Transaction, error) {
		if len(tx.Moves) > 0 || len(tx.CreatedDirs) > 0 {
			tx.Status = history.StatusPartial
			_ = wal.Commit(tx)
		} else {
			_ = wal.Close()
		}
		return tx, cause
	}

	for i, op := range staged {
		if err := ctx.Err(); err != nil {
			return markPartial(fmt.Errorf("apply cancelled after %d/%d moves: %w", i, len(staged), err))
		}

		absFrom := filepath.Join(plan.Root, filepath.FromSlash(op.From))
		absTo := filepath.Join(plan.Root, filepath.FromSlash(op.To))

		prevDirCount := len(tx.CreatedDirs)
		if err := ensureParentDirs(plan.Root, op.To, createdSet, &tx.CreatedDirs); err != nil {
			return markPartial(fmt.Errorf("create directory for %s: %w", op.To, err))
		}
		for _, newDir := range tx.CreatedDirs[prevDirCount:] {
			if err := wal.AppendDir(newDir); err != nil {
				return markPartial(fmt.Errorf("append wal dir %s: %w", newDir, err))
			}
		}

		fi, err := os.Lstat(absFrom)
		if err != nil {
			return markPartial(fmt.Errorf("stat source %s: %w", op.From, err))
		}
		if _, err := os.Lstat(absTo); err == nil {
			return markPartial(fmt.Errorf("destination %s appeared before move", op.To))
		}

		if err := os.Rename(absFrom, absTo); err != nil {
			return markPartial(fmt.Errorf("move %s -> %s: %w", op.From, op.To, err))
		}

		mv := history.RecordedMove{
			From:      op.From,
			To:        op.To,
			SizeBytes: fi.Size(),
			ModTime:   fi.ModTime().UTC(),
		}
		tx.Moves = append(tx.Moves, mv)
		if err := wal.AppendMove(mv); err != nil {
			return markPartial(fmt.Errorf("flush wal after moving %s: %w", op.From, err))
		}

		if onProgress != nil {
			onProgress(Progress{
				Completed:   i + 1,
				Total:       len(staged),
				CurrentFrom: op.From,
				CurrentTo:   op.To,
			})
		}
	}

	tx.Status = history.StatusApplied
	if err := wal.Commit(tx); err != nil {
		return tx, fmt.Errorf("finalize transaction journal: %w", err)
	}
	return tx, nil
}

// InspectUndo performs an all-or-nothing pre-check for reverting tx without touching disk.
func InspectUndo(tx *history.Transaction) (*UndoInspection, error) {
	if tx == nil {
		return nil, errors.New("transaction is nil")
	}
	if tx.Status != history.StatusApplied && tx.Status != history.StatusPartial {
		return nil, fmt.Errorf("transaction %s has status %q and cannot be undone", tx.ID, tx.Status)
	}

	insp := &UndoInspection{
		Transaction: tx,
		Blockers:    []UndoBlocker{},
		Modified:    []ModifiedFile{},
	}

	for i := len(tx.Moves) - 1; i >= 0; i-- {
		m := tx.Moves[i]
		absTo := filepath.Join(tx.Root, filepath.FromSlash(m.To))
		absFrom := filepath.Join(tx.Root, filepath.FromSlash(m.From))

		fi, err := os.Lstat(absTo)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				insp.Blockers = append(insp.Blockers, UndoBlocker{
					From:   m.From,
					To:     m.To,
					Reason: "moved file is missing",
				})
			} else {
				insp.Blockers = append(insp.Blockers, UndoBlocker{
					From:   m.From,
					To:     m.To,
					Reason: err.Error(),
				})
			}
			continue
		}
		if !fi.Mode().IsRegular() {
			insp.Blockers = append(insp.Blockers, UndoBlocker{
				From:   m.From,
				To:     m.To,
				Reason: "current path is not a regular file",
			})
			continue
		}

		if _, err := os.Lstat(absFrom); err == nil {
			insp.Blockers = append(insp.Blockers, UndoBlocker{
				From:   m.From,
				To:     m.To,
				Reason: "original path is already occupied",
			})
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			insp.Blockers = append(insp.Blockers, UndoBlocker{
				From:   m.From,
				To:     m.To,
				Reason: err.Error(),
			})
			continue
		}

		curMod := fi.ModTime().UTC().Truncate(time.Second)
		recMod := m.ModTime.UTC().Truncate(time.Second)
		if fi.Size() != m.SizeBytes || !curMod.Equal(recMod) {
			insp.Modified = append(insp.Modified, ModifiedFile{
				Path:            m.To,
				RecordedSize:    m.SizeBytes,
				CurrentSize:     fi.Size(),
				RecordedModTime: m.ModTime,
				CurrentModTime:  fi.ModTime().UTC(),
			})
		}
	}

	return insp, nil
}

// ExecuteUndo reverses a transaction atomically after passing all-or-nothing pre-checks.
func ExecuteUndo(tx *history.Transaction, store *history.Store, allowModified bool) error {
	insp, err := InspectUndo(tx)
	if err != nil {
		return err
	}
	if len(insp.Blockers) > 0 {
		return &UndoBlockedError{Blockers: insp.Blockers}
	}
	if len(insp.Modified) > 0 && !allowModified {
		return &UndoModifiedError{Modified: insp.Modified}
	}

	for i := len(tx.Moves) - 1; i >= 0; i-- {
		m := tx.Moves[i]
		absTo := filepath.Join(tx.Root, filepath.FromSlash(m.To))
		absFrom := filepath.Join(tx.Root, filepath.FromSlash(m.From))

		if err := os.MkdirAll(filepath.Dir(absFrom), 0o755); err != nil {
			return fmt.Errorf("restore parent dir for %s: %w", m.From, err)
		}
		if err := os.Rename(absTo, absFrom); err != nil {
			return fmt.Errorf("restore %s -> %s: %w", m.To, m.From, err)
		}
	}

	// Clean up newly created directories in reverse (deepest-first) only if empty.
	for i := len(tx.CreatedDirs) - 1; i >= 0; i-- {
		dirPath := filepath.Join(tx.Root, filepath.FromSlash(tx.CreatedDirs[i]))
		_ = os.Remove(dirPath)
	}

	tx.Status = history.StatusReverted
	if err := store.Save(tx); err != nil {
		return fmt.Errorf("mark transaction reverted: %w", err)
	}
	return nil
}

func ensureParentDirs(root string, relTo string, createdSet map[string]bool, createdDirs *[]string) error {
	dir := filepath.Dir(filepath.FromSlash(relTo))
	if dir == "." || dir == "" {
		return nil
	}

	parts := strings.Split(filepath.ToSlash(dir), "/")
	currRel := ""
	for _, p := range parts {
		if currRel == "" {
			currRel = p
		} else {
			currRel = currRel + "/" + p
		}
		absDir := filepath.Join(root, filepath.FromSlash(currRel))
		if _, err := os.Lstat(absDir); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Mkdir(absDir, 0o755); err != nil {
			return err
		}
		if !createdSet[currRel] {
			createdSet[currRel] = true
			*createdDirs = append(*createdDirs, currRel)
		}
	}
	return nil
}
