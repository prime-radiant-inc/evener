// Package credentials owns credentials.toml, a sibling of providers.toml
// under the evener config root (userdirs.DefaultConfigRoot,
// ~/.config/evener by default). Provider API keys are stored verbatim with
// chmod 600; encryption-at-rest is deliberately not provided (see spec
// §5.5 non-goals).
package credentials

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"primeradiant.com/evener/execsupport/fsatomic"
)

type fileShape struct {
	Schema    int                        `toml:"schema"`
	Providers map[string]providerSection `toml:"providers"`
}

type providerSection struct {
	APIKey string `toml:"api_key,omitempty"`
}

// Store is the in-memory + on-disk credentials.toml. One Store is shared by
// every evener/auth/* RPC handler plus evener/instance/remove on the hub's
// single hubAuthController, and AppWire serializes requests only within a
// single connection - two browser tabs, or a browser and the TUI, can call
// Set/Clear/Get concurrently. mu guards data (a plain map, unsafe for
// concurrent read+write) and serializes each mutation's persist, so two racing
// writers can't drop each other's update. path is set once at construction
// (LoadStore) and never mutated again, so reading it needs no lock.
type Store struct {
	path string

	mu   sync.RWMutex
	data fileShape
}

// ErrNoFile is every write's refusal on a store with no file: LoadStore("")
// when no config root resolves. There is nowhere to persist the change, and a
// write kept only in memory would be a credential no launch can resolve.
var ErrNoFile = errors.New("credentials: no credentials file: no config root resolves")

// LoadStore reads path. Missing returns an empty Store. Non-missing files
// must have mode 0600 (group/world bits unset).
func LoadStore(path string) (*Store, error) {
	s := &Store{path: path, data: fileShape{Schema: 1}}
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.data.Providers = map[string]providerSection{}
			return s, nil
		}
		return nil, fmt.Errorf("credentials: stat %s: %w", path, err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("credentials: %s has mode %o; require 0600", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("credentials: read %s: %w", path, err)
	}
	if _, err := toml.Decode(string(raw), &s.data); err != nil {
		return nil, fmt.Errorf("credentials: parse %s: %w", path, err)
	}
	if s.data.Providers == nil {
		s.data.Providers = map[string]providerSection{}
	}
	return s, nil
}

// Get returns the file-layer key stored under name (an instance name, spec
// §10). The environment is the registry's business, not the store's.
func (s *Store) Get(name string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.data.Providers[strings.ToLower(name)]
	if !ok || strings.TrimSpace(p.APIKey) == "" {
		return "", false
	}
	return p.APIKey, true
}

// Names lists every entry, sorted, so a caller can report entries that
// name no instance (spec §14.1).
func (s *Store) Names() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.data.Providers))
	for name := range s.data.Providers {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// Path is the file the store reads and writes.
func (s *Store) Path() string { return s.path }

// Set writes an instance's API key into the in-memory store and persists.
// A failed save puts the entry back the way it was: the hub answers auth
// status from this map and reloads the registry from the file, so memory
// that leads the file is a credential the pane reports and no launch can
// resolve.
func (s *Store) Set(name, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	name = strings.ToLower(name)
	if s.data.Providers == nil {
		s.data.Providers = map[string]providerSection{}
	}
	prev, had := s.data.Providers[name]
	s.data.Providers[name] = providerSection{APIKey: strings.TrimSpace(value)}
	if err := s.save(); err != nil {
		restoreEntry(s.data.Providers, name, prev, had)
		return err
	}
	return nil
}

// Clear removes the entry, restoring it if the save fails (see Set). No error
// if absent.
func (s *Store) Clear(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	name = strings.ToLower(name)
	prev, had := s.data.Providers[name]
	if !had {
		return nil
	}
	delete(s.data.Providers, name)
	if err := s.save(); err != nil {
		restoreEntry(s.data.Providers, name, prev, had)
		return err
	}
	return nil
}

// Move files the entry under newName instead of oldName in one persist, which
// is what a renamed instance carries its stored key with: a Set-then-Clear
// pair whose second half failed would leave the key under both names, and the
// reverse order would lose it outright. A name with no entry is nothing to
// move, not a failure. A failed save leaves both names exactly as they were,
// for the reason Set gives.
func (s *Store) Move(oldName, newName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldName, newName = strings.ToLower(oldName), strings.ToLower(newName)
	entry, ok := s.data.Providers[oldName]
	// Names that differ only in case are one entry here, and moving it onto
	// itself would delete the copy that was just made.
	if !ok || oldName == newName {
		return nil
	}
	prev, had := s.data.Providers[newName]
	s.data.Providers[newName] = entry
	delete(s.data.Providers, oldName)
	if err := s.save(); err != nil {
		s.data.Providers[oldName] = entry
		restoreEntry(s.data.Providers, newName, prev, had)
		return err
	}
	return nil
}

// restoreEntry puts one name back the way a mutation found it, after a save
// that did not happen.
func restoreEntry(providers map[string]providerSection, name string, prev providerSection, had bool) {
	if had {
		providers[name] = prev
		return
	}
	delete(providers, name)
}

// save persists s.data. Callers must hold mu (Lock, not RLock): it reads data
// for encoding, and holding the lock across the write keeps a racing pair from
// dropping one update. fsatomic.Write publishes the file under a random temp
// name, never a fixed <path>.tmp: a planted symlink at a predictable temp name
// would otherwise redirect the saved credentials into a file of the attacker's
// choosing, the same class #1040 fixed for the target itself.
func (s *Store) save() error {
	if s.path == "" {
		return ErrNoFile
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("credentials: mkdir: %w", err)
	}
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(s.data); err != nil {
		return fmt.Errorf("credentials: encode: %w", err)
	}
	// A directory sync that fails after the rename leaves the new file in
	// place, which is what memory now holds, so it is not a failed save.
	if err := fsatomic.Write(s.path, encoded.Bytes(), 0o600); err != nil && !errors.Is(err, fsatomic.ErrPublished) {
		return err
	}
	return nil
}
