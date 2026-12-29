package history

import (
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
	return nil
}

// Load reads a single transaction journal by ID.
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
	return &tx, nil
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
