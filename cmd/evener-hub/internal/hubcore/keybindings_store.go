package hubcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

const (
	keybindingsSnapshotVersion uint64 = 1
	keybindingsStateSubdir            = "keybindings"
	keybindingsStateFilename          = "state.json"
)

type keybindingsSnapshot struct {
	Version  uint64                    `json:"version"`
	Revision uint64                    `json:"revision"`
	Config   appwire.KeybindingsConfig `json:"config"`
}

// KeybindingsPostRenameError wraps a durable failure that happened AFTER the
// rename published the new snapshot: the stored overrides advanced to the new
// revision, but a follow-up directory sync or hook failed. Callers must treat
// the patch as APPLIED - in particular the RPC layer must still broadcast the
// new canonical state, or every other client stays on the pre-patch revision.
type KeybindingsPostRenameError struct{ Err error }

func (e *KeybindingsPostRenameError) Error() string { return e.Err.Error() }

// Unwrap reports ErrWriteApplied beside the failure itself: this type is the
// keybindings store's name for that state, so a generic errors.Is(err,
// ErrWriteApplied) check recognizes it too.
func (e *KeybindingsPostRenameError) Unwrap() []error { return []error{e.Err, ErrWriteApplied} }

// KeybindingsStore is the hub-authoritative store for user keybinding
// overrides. One mutex serializes each durable update; the revisioned-store
// spine owns that ceremony, and the policies below name this store's
// decisions.
type KeybindingsStore struct {
	store *revisionedStore[keybindingsSnapshot, appwire.KeybindingsOverrides]
}

// NewKeybindingsStore opens the keybindings state below stateRoot. A malformed
// snapshot returns a usable shipped-default fallback together with the load
// diagnostic; callers must retain both values and report the error.
func NewKeybindingsStore(stateRoot string) (*KeybindingsStore, error) {
	return newKeybindingsStoreFS(afero.NewOsFs(), stateRoot, storeFaults{})
}

// NewKeybindingsStoreForTest is NewKeybindingsStore plus a fault hook fired
// after each rename publishes a patch, so tests outside this package can
// exercise post-rename failure handling (KeybindingsPostRenameError).
func NewKeybindingsStoreForTest(stateRoot string, afterRenameFault func() error) (*KeybindingsStore, error) {
	return newKeybindingsStoreFS(afero.NewOsFs(), stateRoot, storeFaults{AfterRename: afterRenameFault})
}

func newKeybindingsStoreFS(fs afero.Fs, stateRoot string, faults storeFaults) (*KeybindingsStore, error) {
	opened, err := openRevisionedStore[keybindingsSnapshot, appwire.KeybindingsOverrides](fs, stateRoot, faults, loadKeybindingsSnapshotFS, keybindingsShippedSnapshot)
	return &KeybindingsStore{store: opened}, err
}

// Snapshot returns a deep value copy of the canonical overrides. The returned
// rules slice is never shared with the store.
func (s *KeybindingsStore) Snapshot() appwire.KeybindingsOverrides {
	if s == nil {
		return appwire.KeybindingsShippedDefaults()
	}
	return revisionedView(s.store, keybindingsSnapshotOverrides)
}

// LoadErr reports the diagnostic captured when the persisted state failed to
// load at construction (Snapshot serves the shipped-default fallback in that
// case, and Patch rejects). Nil when the state loaded cleanly.
func (s *KeybindingsStore) LoadErr() error {
	if s == nil {
		return nil
	}
	return s.store.loadError()
}

// OnCommitted registers the store's one post-commit sink. It runs after a
// patch actually advanced the published revision, with the new canonical
// snapshot, including the post-rename-failure case where the state applied but
// a follow-up durable step failed. The callback runs after the store unlocks,
// so it may broadcast. A handler cannot bypass it: the only way to advance the
// state is Patch.
func (s *KeybindingsStore) OnCommitted(fn func(appwire.KeybindingsOverrides)) {
	if s == nil {
		return
	}
	s.store.onCommitted(fn)
}

// Patch validates and durably replaces the overrides using optimistic
// revision checking. A durable error before rename leaves the old state
// published; an error after rename publishes the new canonical state in
// memory and is returned wrapped in *KeybindingsPostRenameError so callers
// can tell the applied-but-unfinished case apart from a rejected patch.
func (s *KeybindingsStore) Patch(params appwire.KeybindingsPatchParams) (appwire.KeybindingsOverrides, error) {
	if s == nil {
		return appwire.KeybindingsOverrides{}, errors.New("keybindings store is not configured")
	}
	if err := appwire.ValidateKeybindingsConfig(params.Config); err != nil {
		return appwire.KeybindingsOverrides{}, err
	}
	return patchRevisioned(s.store, keybindingsPatchPolicies, struct{}{}, params.Config, params.ExpectedRevision)
}

// keybindingsPatchPolicies is the keybindings store's declaration on the
// revisioned-store spine: the whole store is one revision, the response a
// published patch returns is the canonical snapshot itself, and the
// post-rename error carries no payload - the handler re-reads the snapshot
// to tell the requesting client what applied.
var keybindingsPatchPolicies = revisionedPolicies[keybindingsSnapshot, struct{}, appwire.KeybindingsConfig, appwire.KeybindingsOverrides, appwire.KeybindingsOverrides]{
	Unavailable: func(loadErr error) error {
		return fmt.Errorf("keybindings state is unavailable: %w", loadErr)
	},
	Revision: func(state keybindingsSnapshot, _ struct{}) uint64 {
		return state.Revision
	},
	Conflict: func(state keybindingsSnapshot, _ struct{}, expected uint64) appwire.WireError {
		return keybindingsConflict(state, expected)
	},
	Unchanged: func(state keybindingsSnapshot, _ struct{}, config appwire.KeybindingsConfig) (appwire.KeybindingsOverrides, bool) {
		if !reflect.DeepEqual(state.Config, config) {
			return appwire.KeybindingsOverrides{}, false
		}
		return keybindingsSnapshotOverrides(state), true
	},
	Overflow: func(struct{}) error {
		return errors.New("keybindings revision overflow")
	},
	Next: func(state keybindingsSnapshot, _ struct{}, config appwire.KeybindingsConfig) (keybindingsSnapshot, appwire.KeybindingsOverrides) {
		next := keybindingsSnapshot{
			Version:  state.Version,
			Revision: state.Revision + 1,
			Config:   cloneKeybindingsConfig(config),
		}
		// A nil Rules slice marshals as "rules":null, which the loader's shape
		// check rejects on restart (it would silently fall back to defaults) -
		// normalize to the empty slice the shipped defaults use so a direct Go
		// caller's nil round-trips.
		if next.Config.Rules == nil {
			next.Config.Rules = []appwire.KeybindingsRule{}
		}
		return next, keybindingsSnapshotOverrides(next)
	},
	Changed: func(result appwire.KeybindingsOverrides) appwire.KeybindingsOverrides {
		return result
	},
	Save: saveKeybindingsSnapshotFS,
	PostRename: func(err error, _ keybindingsSnapshot, _ struct{}) error {
		return &KeybindingsPostRenameError{Err: err}
	},
}

func keybindingsConflict(state keybindingsSnapshot, expected uint64) appwire.WireError {
	return appwire.WireError{
		Code:    appwire.CodeConflict,
		Message: fmt.Sprintf("keybindings revision conflict: expected %d, current %d", expected, state.Revision),
		Data: appwire.KeybindingsConflictData{
			EvenerErrorInfo: appwire.ErrorConflict,
			Current:         keybindingsSnapshotOverrides(state),
		},
	}
}

func keybindingsStatePath(stateRoot string) string {
	return filepath.Join(stateRoot, keybindingsStateSubdir, keybindingsStateFilename)
}

func loadKeybindingsSnapshotFS(fs afero.Fs, stateRoot string) (keybindingsSnapshot, error) {
	return loadRevisionedSnapshot(fs, stateRoot, "keybindings", keybindingsStatePath, keybindingsShippedSnapshot, validateLoadedKeybindingsSnapshot)
}

func validateLoadedKeybindingsSnapshot(raw []byte, state *keybindingsSnapshot) error {
	if err := validateKeybindingsSnapshotShape(raw); err != nil {
		return fmt.Errorf("validate keybindings state shape: %w", err)
	}
	if err := validateKeybindingsSnapshot(*state); err != nil {
		return fmt.Errorf("validate keybindings state: %w", err)
	}
	return nil
}

func saveKeybindingsSnapshotFS(fs afero.Fs, stateRoot string, state keybindingsSnapshot, faults storeFaults) (renamed bool, err error) {
	return saveRevisionedSnapshot(fs, stateRoot, "keybindings", keybindingsStatePath, state, validateKeybindingsSnapshot, faults)
}

func validateKeybindingsSnapshot(state keybindingsSnapshot) error {
	if state.Version != keybindingsSnapshotVersion {
		return fmt.Errorf("unsupported keybindings state version %d", state.Version)
	}
	return appwire.ValidateKeybindingsConfig(state.Config)
}

func validateKeybindingsSnapshotShape(raw []byte) error {
	top, err := snapshotObjectFields(raw)
	if err != nil {
		return err
	}
	if err := requireSnapshotFields(top, "version", "revision", "config"); err != nil {
		return err
	}
	if bytes.Equal(bytes.TrimSpace(top["revision"]), []byte("null")) {
		return errors.New("revision must be an unsigned integer")
	}
	configFields, err := snapshotObjectFields(top["config"])
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := requireSnapshotFields(configFields, "version", "rules"); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if bytes.Equal(bytes.TrimSpace(configFields["rules"]), []byte("null")) {
		return errors.New("config: rules must be an array")
	}
	var rules []json.RawMessage
	if err := json.Unmarshal(configFields["rules"], &rules); err != nil {
		return fmt.Errorf("config: rules: %w", err)
	}
	for i, rawRule := range rules {
		ruleFields, err := snapshotObjectFields(rawRule)
		if err != nil {
			return fmt.Errorf("rule %d: %w", i, err)
		}
		if err := requireSnapshotFields(ruleFields, "action", "chord"); err != nil {
			return fmt.Errorf("rule %d: %w", i, err)
		}
	}
	return nil
}

func keybindingsShippedSnapshot() keybindingsSnapshot {
	defaults := appwire.KeybindingsShippedDefaults()
	return keybindingsSnapshot{
		Version:  keybindingsSnapshotVersion,
		Revision: defaults.Revision,
		Config:   appwire.KeybindingsConfig{Version: defaults.Version, Rules: cloneKeybindingsRules(defaults.Rules)},
	}
}

func keybindingsSnapshotOverrides(state keybindingsSnapshot) appwire.KeybindingsOverrides {
	return appwire.KeybindingsOverrides{
		Version:  state.Config.Version,
		Revision: state.Revision,
		Rules:    cloneKeybindingsRules(state.Config.Rules),
	}
}

func cloneKeybindingsConfig(config appwire.KeybindingsConfig) appwire.KeybindingsConfig {
	return appwire.KeybindingsConfig{Version: config.Version, Rules: cloneKeybindingsRules(config.Rules)}
}

func cloneKeybindingsRules(rules []appwire.KeybindingsRule) []appwire.KeybindingsRule {
	if rules == nil {
		return nil
	}
	cloned := make([]appwire.KeybindingsRule, len(rules))
	for i, rule := range rules {
		cloned[i] = rule
		if rule.Chord != nil {
			chord := *rule.Chord
			cloned[i].Chord = &chord
		}
	}
	return cloned
}
