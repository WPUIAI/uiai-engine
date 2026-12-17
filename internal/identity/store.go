package identity

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Store persists identities as one JSON file per identity inside a data
// directory (#338: identities survive engine restarts and export/import like
// #81 storage states). Writes are atomic (temp file + rename) so a crash
// mid-save never corrupts the index.
type Store struct {
	dir string
	mu  sync.RWMutex
	ids map[string]*Identity
}

// NewStore opens (or creates) an identity store at dir, loading every valid
// identity file. Corrupt files are skipped, not fatal — one bad export must
// not brick the engine.
func NewStore(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("identity store requires a directory")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("identity store dir: %w", err)
	}
	s := &Store{dir: dir, ids: map[string]*Identity{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("identity store read: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		id, err := Import(data)
		if err != nil {
			continue // corrupt file: skip, keep serving the rest
		}
		s.ids[id.ID] = id
	}
	return s, nil
}

// Get returns the identity with the given id (nil when absent).
func (s *Store) Get(id string) (*Identity, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	idt, ok := s.ids[id]
	return idt, ok
}

// List returns all identities sorted by id.
func (s *Store) List() []*Identity {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Identity, 0, len(s.ids))
	for _, id := range s.ids {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Save validates, derives, and atomically persists an identity.
func (s *Store) Save(id *Identity) error {
	if id == nil {
		return fmt.Errorf("nil identity")
	}
	if err := id.Validate(); err != nil {
		return err
	}
	id.Derive()
	data, err := id.Export()
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "."+id.ID+".json.tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("identity write: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, id.ID+".json")); err != nil {
		return fmt.Errorf("identity rename: %w", err)
	}
	s.mu.Lock()
	s.ids[id.ID] = id
	s.mu.Unlock()
	return nil
}

// Delete removes an identity. Deleting an absent identity is not an error.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	delete(s.ids, id)
	s.mu.Unlock()
	if err := os.Remove(filepath.Join(s.dir, id+".json")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("identity delete: %w", err)
	}
	return nil
}

// ImportFile ingests an exported identity envelope and stores it under its
// own id (the canonical #338 restart-survival path).
func (s *Store) ImportFile(data []byte) (*Identity, error) {
	id, err := Import(data)
	if err != nil {
		return nil, err
	}
	if err := s.Save(id); err != nil {
		return nil, err
	}
	return id, nil
}

// Dir exposes the backing directory (diagnostics/telemetry).
func (s *Store) Dir() string { return s.dir }

// MarshalIdentity is a helper for routes: export one identity.
func MarshalIdentity(id *Identity) ([]byte, error) { return id.Export() }
