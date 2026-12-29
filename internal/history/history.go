package history

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Status represents the lifecycle state of a recorded transaction.
type Status string

const (
	StatusInProgress Status = "in_progress"
	StatusApplied    Status = "applied"
	StatusPartial    Status = "partial"
	StatusReverted   Status = "reverted"
)

// ErrNoRevertibleTransaction is returned when no applied/partial transaction exists.
var ErrNoRevertibleTransaction = errors.New("no revertible transaction found")

// RecordedMove captures a single completed filesystem move for undo verification.
type RecordedMove struct {
	From      string    `json:"from"`
	To        string    `json:"to"`
	SizeBytes int64     `json:"size_bytes"`
	ModTime   time.Time `json:"mod_time"`
}

// Transaction is the JSON journal written for every tame execution.
type Transaction struct {
	ID          string         `json:"id"`
	Timestamp   time.Time      `json:"timestamp"`
	Root        string         `json:"root"`
	Prompt      string         `json:"prompt,omitempty"`
	Model       string         `json:"model,omitempty"`
	Status      Status         `json:"status"`
	Moves       []RecordedMove `json:"moves"`
	CreatedDirs []string       `json:"created_dirs"`
}

// Store persists Transaction journals as atomic JSON files.
type Store struct {
	dir string
}

// DefaultDir returns the XDG-compliant state directory for tame history journals.
func DefaultDir() (string, error) {
	if stateHome := os.Getenv("XDG_STATE_HOME"); stateHome != "" {
		return filepath.Join(stateHome, "tame", "history"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "tame", "history"), nil
}

// NewStore creates a Store backed by dir.
func NewStore(dir string) *Store {
	return &Store{dir: dir}
}

// NewID generates a sortable, collision-resistant transaction identifier.
func NewID(now time.Time) (string, error) {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate tx id: %w", err)
	}
	return fmt.Sprintf("%s-%s", now.UTC().Format("20060102-150405"), hex.EncodeToString(b[:])), nil
}

func validateID(id string) error {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return fmt.Errorf("invalid transaction id: %q", id)
	}
	return nil
}

func (s *Store) filePath(id string) string {
	return filepath.Join(s.dir, id+".json")
}

func (s *Store) walPath(id string) string {
	return filepath.Join(s.dir, id+".wal.jsonl")
}

type walRecord struct {
	Type string        `json:"t"` // "move" or "dir"
	Move *RecordedMove `json:"m,omitempty"`
	Dir  string        `json:"d,omitempty"`
}

// WALWriter appends individual moves and created directories in O(1) time per file
// while preserving crash-safe rollback recovery via Store.Load.
type WALWriter struct {
	store *Store
	id    string
	file  *os.File
}

// OpenWAL writes the initial transaction header and opens an append-only WAL sidecar.
func (s *Store) OpenWAL(tx *Transaction) (*WALWriter, error) {
	if err := s.Save(tx); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.walPath(tx.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open transaction wal: %w", err)
	}
	return &WALWriter{store: s, id: tx.ID, file: f}, nil
}

// AppendMove appends a single completed move record in O(1) time.
func (w *WALWriter) AppendMove(mv RecordedMove) error {
	if w == nil || w.file == nil {
		return errors.New("wal writer is closed")
	}
	line, err := json.Marshal(walRecord{Type: "move", Move: &mv})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	_, err = w.file.Write(line)
	return err
}

// AppendDir appends a newly created directory path in O(1) time.
func (w *WALWriter) AppendDir(dir string) error {
	if w == nil || w.file == nil {
		return errors.New("wal writer is closed")
	}
	line, err := json.Marshal(walRecord{Type: "dir", Dir: dir})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	_, err = w.file.Write(line)
	return err
}

// Commit flushes and closes the WAL, writes the consolidated atomic JSON journal,
// and removes the WAL sidecar file.
func (w *WALWriter) Commit(tx *Transaction) error {
	if w != nil && w.file != nil {
		_ = w.file.Sync()
		_ = w.file.Close()
		w.file = nil
	}
	if err := w.store.Save(tx); err != nil {
		return err
	}
	_ = os.Remove(w.store.walPath(tx.ID))
	return nil
}

// Close closes the underlying WAL file without deleting it (leaving crash recovery intact).
func (w *WALWriter) Close() error {
	if w == nil || w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// Save writes tx atomically via a temporary file and rename.
func (s *Store) Save(tx *Transaction) error {
	if tx == nil {
		return errors.New("transaction is nil")
	}
	if err := validateID(tx.ID); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create history directory: %w", err)
	}

	data, err := json.MarshalIndent(tx, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal transaction: %w", err)
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(s.dir, tx.ID+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp journal: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp journal: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp journal: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp journal: %w", err)
	}

	if err := os.Rename(tmpPath, s.filePath(tx.ID)); err != nil {
		return fmt.Errorf("commit journal file: %w", err)
	}
	tmpPath = ""
	if tx.Status != StatusInProgress {
		_ = os.Remove(s.walPath(tx.ID))
	}
	return nil
}

// Load reads a single transaction journal by ID, replaying any uncompacted WAL sidecar
// so interrupted or crashed runs remain cleanly revertible.
func (s *Store) Load(id string) (*Transaction, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.filePath(id))
	if err != nil {
		return nil, fmt.Errorf("read journal %s: %w", id, err)
	}
	var tx Transaction
	if err := json.Unmarshal(data, &tx); err != nil {
		return nil, fmt.Errorf("decode journal %s: %w", id, err)
	}
	s.replayWAL(&tx)
	return &tx, nil
}

func (s *Store) replayWAL(tx *Transaction) {
	f, err := os.Open(s.walPath(tx.ID))
	if err != nil {
		return
	}
	defer f.Close()

	seenDir := make(map[string]bool, len(tx.CreatedDirs))
	for _, d := range tx.CreatedDirs {
		seenDir[d] = true
	}
	seenMove := make(map[string]bool, len(tx.Moves))
	for _, m := range tx.Moves {
		seenMove[m.From+"\x00"+m.To] = true
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	replayed := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec walRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			// Ignore a torn trailing line from an abrupt crash.
			continue
		}
		switch rec.Type {
		case "dir":
			if rec.Dir != "" && !seenDir[rec.Dir] {
				seenDir[rec.Dir] = true
				tx.CreatedDirs = append(tx.CreatedDirs, rec.Dir)
				replayed = true
			}
		case "move":
			if rec.Move != nil {
				key := rec.Move.From + "\x00" + rec.Move.To
				if !seenMove[key] {
					seenMove[key] = true
					tx.Moves = append(tx.Moves, *rec.Move)
					replayed = true
				}
			}
		}
	}
	if replayed && tx.Status == StatusInProgress && (len(tx.Moves) > 0 || len(tx.CreatedDirs) > 0) {
		tx.Status = StatusPartial
	}
}

// List returns stored transactions ordered newest-first. If limit > 0, at most limit entries are returned.
func (s *Store) List(limit int) ([]*Transaction, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []*Transaction{}, nil
		}
		return nil, fmt.Errorf("list history directory: %w", err)
	}

	var txs []*Transaction
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		tx, err := s.Load(id)
		if err != nil {
			continue
		}
		txs = append(txs, tx)
	}

	sort.Slice(txs, func(i, j int) bool {
		if !txs[i].Timestamp.Equal(txs[j].Timestamp) {
			return txs[i].Timestamp.After(txs[j].Timestamp)
		}
		return txs[i].ID > txs[j].ID
	})

	if limit > 0 && len(txs) > limit {
		txs = txs[:limit]
	}
	return txs, nil
}

// LatestRevertible returns the most recent transaction in applied or partial state.
func (s *Store) LatestRevertible() (*Transaction, error) {
	txs, err := s.List(0)
	if err != nil {
		return nil, err
	}
	for _, tx := range txs {
		if tx.Status == StatusApplied || tx.Status == StatusPartial {
			return tx, nil
		}
	}
	return nil, ErrNoRevertibleTransaction
}
