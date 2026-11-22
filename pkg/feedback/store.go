package feedback

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

var idPattern = regexp.MustCompile(`^[0-9]{1,25}$`)

// Record is one request a user filed. Linear stays the source of truth for
// status; Identifier and Title are kept so the list renders if Linear is down.
type Record struct {
	LinearID   string    `json:"linear_id"`
	Identifier string    `json:"identifier"`
	Title      string    `json:"title"`
	Type       string    `json:"type"`
	CreatedAt  time.Time `json:"created_at"`
}

type userFile struct {
	Records []Record `json:"records"`
}

// Store keeps one JSON file per Discord user under dir.
type Store struct {
	dir string
	mu  sync.Mutex
}

// NewStore returns a store rooted at dir. The directory is created on first write.
func NewStore(dir string) *Store { return &Store{dir: dir} }

func (s *Store) path(discordID string) (string, error) {
	if !idPattern.MatchString(discordID) {
		return "", errors.New("invalid discord id")
	}
	return filepath.Join(s.dir, discordID+".json"), nil
}

func (s *Store) read(p string) ([]Record, error) {
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f userFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("feedback store: %w", err)
	}
	return f.Records, nil
}

// Add appends a record for the user.
func (s *Store) Add(discordID string, rec Record) error {
	p, err := s.path(discordID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.read(p)
	if err != nil {
		return err
	}
	recs = append(recs, rec)
	b, err := json.MarshalIndent(userFile{Records: recs}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, p); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// List returns the user's records in the order they were added.
func (s *Store) List(discordID string) ([]Record, error) {
	p, err := s.path(discordID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read(p)
}

// CountSince counts the user's records created at or after t.
func (s *Store) CountSince(discordID string, t time.Time) (int, error) {
	recs, err := s.List(discordID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range recs {
		if !r.CreatedAt.Before(t) {
			n++
		}
	}
	return n, nil
}
