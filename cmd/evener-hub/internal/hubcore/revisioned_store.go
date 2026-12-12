package hubcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

// This file owns the revisioned-store spine the hub's optimistic-revisioned
// settings stores share: open-with-fallback, read-through views, the
// validate-marshal-publish save, and the patch spine's refuse-reject-absorb-
// overflow-then-publish sequence. What one revision means, how a patch
// advances it, and what the store's typed errors carry are per-store
// decisions, declared as each store's policies value.

// storeFaults names the two fault-injection seams a revisioned store's
// durable write honors; writeStateFileAtomic fires them.
type storeFaults struct {
	BeforeRename func() error
	AfterRename  func() error
}

// revisionedStore is the machinery every optimistic-revisioned settings
// store in the hub shares: one mutex serializing durable updates, the
// published snapshot held in memory, the load diagnostic retained for
// Patch's refusal while it is set, and the post-commit sink.
type revisionedStore[S any, P any] struct {
	mu      sync.Mutex
	fs      afero.Fs
	root    string
	state   S
	loadErr error
	faults  storeFaults
	hook    CommitHook[P]
}

// openRevisionedStore loads the persisted state below root. A load failure
// yields the fallback state together with the diagnostic, which Patch later
// refuses through; callers retain both values.
func openRevisionedStore[S any, P any](fs afero.Fs, root string, faults storeFaults, load func(afero.Fs, string) (S, error), fallback func() S) (*revisionedStore[S, P], error) {
	state, err := load(fs, root)
	if err != nil {
		state = fallback()
	}
	return &revisionedStore[S, P]{fs: fs, root: root, state: state, loadErr: err, faults: faults}, err
}

// loadError reports the retained load diagnostic under the store's lock.
func (s *revisionedStore[S, P]) loadError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadErr
}

// onCommitted registers the post-commit sink under the store's lock; the
// patch spine fires it outside the lock with the new canonical value.
func (s *revisionedStore[S, P]) onCommitted(fn func(P)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook.OnCommitted(fn)
}

// revisionedView runs fn under the store's lock and returns its result;
// Snapshot's deep clone and LoadErr both read through it.
func revisionedView[S, P, T any](s *revisionedStore[S, P], fn func(S) T) T {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(s.state)
}

// loadRevisionedSnapshot reads one store's persisted state: no root, no
// file, or a blank file yields the fallback with no error; a present file
// must strictly decode and pass the store's validation, else the fallback
// returns with the diagnostic. validate may repair the decoded state in
// place (the transcript-display store's legacy fixup does).
func loadRevisionedSnapshot[S any](fs afero.Fs, root string, label string, path func(string) string, fallback func() S, validate func(raw []byte, state *S) error) (S, error) {
	empty := fallback()
	if root == "" {
		return empty, nil
	}
	data, ok, err := readStateFile(fs, path(root), label)
	if err != nil {
		return empty, err
	}
	if !ok || len(bytes.TrimSpace(data)) == 0 {
		return empty, nil
	}
	var state S
	if err := decodeStateFileStrict(data, label, &state); err != nil {
		return empty, err
	}
	if err := validate(data, &state); err != nil {
		return empty, err
	}
	return state, nil
}

// saveRevisionedSnapshot validates, marshals, and atomically publishes
// state. A store with no root keeps its state in memory only and reports
// the write as published. renamed reports the rename landed, even when a
// later durable step failed.
func saveRevisionedSnapshot[S any](fs afero.Fs, root string, label string, path func(string) string, state S, validate func(S) error, faults storeFaults) (renamed bool, err error) {
	if err := validate(state); err != nil {
		return false, err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return false, fmt.Errorf("marshal %s state: %w", label, err)
	}
	if root == "" {
		return true, nil
	}
	return writeStateFileAtomic(fs, path(root), root, label, data, faults.BeforeRename, faults.AfterRename)
}

// revisionedPolicies carries the decisions one revisioned store makes that
// the shared spine cannot. K is the key one patch targets - a layout for a
// per-layout store, the unit value for a whole-store revision. The two
// behaviors the hub's clients depend on that this struct deliberately leaves
// to the store's own surface: whether the load diagnostic is exposed for Get
// to surface, and what the typed post-rename error carries for the handler
// to reconcile from.
type revisionedPolicies[S any, K comparable, C any, R any, P any] struct {
	// Unavailable wraps the retained load diagnostic for Patch's refusal.
	Unavailable func(loadErr error) error
	// Revision reads the key's current revision.
	Revision func(state S, key K) uint64
	// Conflict builds the optimistic-revision refusal for the key.
	Conflict func(state S, key K, expected uint64) appwire.WireError
	// Unchanged reports the patch is a no-op and builds its response.
	Unchanged func(state S, key K, config C) (result R, unchanged bool)
	// Overflow builds the revision-overflow refusal for the key.
	Overflow func(key K) error
	// Next builds the next snapshot and the response a published patch
	// returns.
	Next func(state S, key K, config C) (next S, result R)
	// Changed derives the value the post-commit sink hears from the
	// response a published patch returns.
	Changed func(result R) P
	// Save durably publishes the next snapshot.
	Save func(fs afero.Fs, root string, state S, faults storeFaults) (renamed bool, err error)
	// PostRename builds the typed error reporting a write that stood.
	PostRename func(err error, next S, key K) error
}

// patchRevisioned runs the shared optimistic-revision spine for one key:
// refuse while the retained load diagnostic says the state is unavailable,
// reject a stale expected revision, absorb a no-op, refuse at revision
// overflow, then save and publish, and report a write that stood through
// the store's typed post-rename error. The sink hears the change - and every
// other client learns it - exactly when the save published it.
func patchRevisioned[S any, K comparable, C any, R any, P any](s *revisionedStore[S, P], pol revisionedPolicies[S, K, C, R, P], key K, config C, expected uint64) (R, error) {
	var zero R
	s.mu.Lock()
	if s.loadErr != nil {
		err := pol.Unavailable(s.loadErr)
		s.mu.Unlock()
		return zero, err
	}
	current := pol.Revision(s.state, key)
	if current != expected {
		err := pol.Conflict(s.state, key, expected)
		s.mu.Unlock()
		return zero, err
	}
	if result, unchanged := pol.Unchanged(s.state, key, config); unchanged {
		s.mu.Unlock()
		return result, nil
	}
	if current == math.MaxUint64 {
		err := pol.Overflow(key)
		s.mu.Unlock()
		return zero, err
	}
	next, result := pol.Next(s.state, key, config)
	renamed, err := pol.Save(s.fs, s.root, next, s.faults)
	if renamed {
		s.state = next
	}
	s.hook.FireOutside(renamed, s.mu.Unlock, pol.Changed(result))
	if err != nil {
		if renamed {
			return zero, pol.PostRename(err, next, key)
		}
		return zero, err
	}
	return result, nil
}

// snapshotObjectFields decodes one JSON object's fields for a stored-state
// shape check.
func snapshotObjectFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, errors.New("expected JSON object")
	}
	return fields, nil
}

// requireSnapshotFields reports the first of names the object lacks.
func requireSnapshotFields(fields map[string]json.RawMessage, names ...string) error {
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			return fmt.Errorf("missing required field %q", name)
		}
	}
	return nil
}
