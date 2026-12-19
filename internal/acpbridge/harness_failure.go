package acpbridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpdiag"
)

// The harness failure sits beside acp.json, never inside it: a failed write to
// acp.json faults the owner Store and retires the thread's receipts, and a
// diagnostic write must never retire a healthy session.
func harnessFailurePath(stateDir, sessionID string) (string, error) {
	dir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "acp-harness-failure.json"), nil
}

// SaveHarnessFailure replaces the thread's harness failure with d.
func SaveHarnessFailure(stateDir, sessionID string, d acpdiag.Diagnostic) error {
	path, err := harnessFailurePath(stateDir, sessionID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return acpdiag.WriteLaunchFile(path, d)
}

// LoadHarnessFailure returns the thread's harness failure. found is false,
// with a nil error, when none is stored. NextStep is derived from the loaded
// diagnostic, so a file written under older text shows the current text. A
// corrupt or unreadable file returns a non-nil error.
func LoadHarnessFailure(stateDir, sessionID string) (d acpdiag.Diagnostic, found bool, err error) {
	path, err := harnessFailurePath(stateDir, sessionID)
	if err != nil {
		return acpdiag.Diagnostic{}, false, err
	}
	f, err := identifier.OpenRegularNoFollow(path)
	if errors.Is(err, os.ErrNotExist) {
		return acpdiag.Diagnostic{}, false, nil
	}
	if err != nil {
		return acpdiag.Diagnostic{}, false, fmt.Errorf("read harness failure for %s: %w", sessionID, err)
	}
	data, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil {
		return acpdiag.Diagnostic{}, false, fmt.Errorf("read harness failure for %s: %w", sessionID, err)
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return acpdiag.Diagnostic{}, false, fmt.Errorf("decode harness failure for %s: %w", sessionID, err)
	}
	d.NextStep = acpdiag.NextStep(d)
	return d, true, nil
}

// ClearHarnessFailure removes the thread's harness failure. A missing file is
// not an error.
func ClearHarnessFailure(stateDir, sessionID string) error {
	path, err := harnessFailurePath(stateDir, sessionID)
	if err != nil {
		return err
	}
	// Every successful resume clears; a file that is not there needs no
	// directory sync.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return fsatomic.Remove(path)
}
