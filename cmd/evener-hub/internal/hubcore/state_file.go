package hubcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/afero"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
)

// This file holds the shared writer/reader for the hub's JSON state stores
// (keybindings, transcript display, deletions). Each of those persists one
// snapshot with the same sequence: create the state directory 0o700, write a
// temp file in that directory, fsync it, atomically rename it over the target,
// then fsync the directory. writeStateFileAtomic reports renamed only after
// the rename publishes the new contents, so a caller can tell a pre-rename
// failure (the old state stays authoritative) apart from a post-rename one
// (the new state is authoritative but a follow-up sync or hook failed).
//
// The recovery store deliberately does not use this helper: its writer's
// durability contract differs (see recoveryStore.write) and its reader reports
// its own trailing-data diagnostic.

// storeFaults names the two fault-injection seams a state store's save
// honors; the save hands them to writeStateFileAtomic around the rename.
type storeFaults struct {
	BeforeRename func() error
	AfterRename  func() error
}

// writeStateFileAtomic durably publishes data at path. label names the store
// in wrapped errors ("keybindings", "transcript display", "deletion").
// beforeRename and afterRename, when non-nil, fire around the rename; an
// afterRename fault is reported with renamed=true because the rename has
// already published the new contents. stateRoot caps the write's directory
// syncs at the initialized state root, so a hub whose state root sits
// beneath a traversal-only ancestor keeps saving state. An unsupported sync
// (fsatomic.SyncUnsupported) is tolerated.
//
// The write itself is hostops.WriteStoreFileAtomic, which every state
// store and the hostops store share; its godoc owns the durability
// contract the state stores now adopt.
func writeStateFileAtomic(fs afero.Fs, path, stateRoot, label string, data []byte, beforeRename, afterRename func() error) (renamed bool, err error) {
	return hostops.WriteStoreFileAtomic(fs, path, label+" state", stateRoot, data, hostops.StoreWriteFaults{BeforeRename: beforeRename, AfterRename: afterRename})
}

// readStateFile reads the raw bytes of a state file. ok is false when the file
// does not exist, so the caller can fall back to its shipped default; a real
// read error is wrapped as "read <label> state".
func readStateFile(fs afero.Fs, path, label string) (data []byte, ok bool, err error) {
	data, err = afero.ReadFile(fs, path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s state: %w", label, err)
	}
	return data, true, nil
}

// decodeStateFileStrict decodes data into out, rejecting unknown fields and any
// trailing JSON value so a corrupt or partially overwritten file is reported
// instead of silently truncated. Errors are wrapped with label for the store's
// diagnostics.
func decodeStateFileStrict(data []byte, label string, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("decode %s state: %w", label, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("decode %s state: trailing JSON value", label)
		}
		return fmt.Errorf("decode %s state trailing data: %w", label, err)
	}
	return nil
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
