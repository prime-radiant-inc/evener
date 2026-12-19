package acpdiag

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/internal/acpprofile"
)

// recordPath is the file holding profile id's latest failure. It lives under
// the host state root, so it is independent of any project. An id that is not
// a profile id never names a file, so no record can land outside the
// harness-diagnostics directory.
func recordPath(root, id string) (string, error) {
	if !acpprofile.ValidID(id) {
		return "", fmt.Errorf("harness diagnostic id %q is not a profile id", id)
	}
	return filepath.Join(root, "harness-diagnostics", id+".json"), nil
}

// Record replaces the profile's latest failure. The file is written whole and
// published atomically, so concurrent writers leave one complete record. No
// record gates a launch.
func Record(root string, d Diagnostic) error {
	path, err := recordPath(root, d.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return WriteLaunchFile(path, d)
}

// Load returns the profile's latest failure. found is false, with a nil error,
// when no record exists. NextStep is derived from the loaded diagnostic, so a
// record written under older text shows the current text; the file is left as
// written.
func Load(root, id string) (d Diagnostic, found bool, err error) {
	path, err := recordPath(root, id)
	if err != nil {
		return Diagnostic{}, false, err
	}
	d, err = read(path)
	if errors.Is(err, os.ErrNotExist) {
		return Diagnostic{}, false, nil
	}
	if err != nil {
		return Diagnostic{}, false, err
	}
	d.NextStep = NextStep(d)
	return d, true, nil
}

// Clear removes the profile's latest failure after a successful launch. A
// missing record is not an error.
func Clear(root, id string) error {
	path, err := recordPath(root, id)
	if err != nil {
		return err
	}
	return ClearFile(path)
}

// ClearFile removes the diagnostic file at path. A missing file is not an
// error.
func ClearFile(path string) error {
	// Every successful launch clears; a file that is not there needs no
	// directory sync.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return fsatomic.Remove(path)
}

// WriteLaunchFile writes d whole to path with mode 0600. A worker uses it to
// hand its diagnostic to the hub that spawned it.
func WriteLaunchFile(path string, d Diagnostic) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return fsatomic.Write(path, data, 0600)
}

// RecordLaunchFile reads a worker's diagnostic from path and records it into
// the profile's history. ok is true when a diagnostic was read. err reports
// that it could not be recorded, in which case the history is stale. The
// caller owns the file at path and removes it; RecordLaunchFile never does.
func RecordLaunchFile(root, path string) (d Diagnostic, ok bool, err error) {
	return recordLaunchFile(root, path, func(d Diagnostic) Diagnostic { return d })
}

// RecordTimedOutLaunchFile is RecordLaunchFile for a launch the hub stopped at
// its startup deadline: the recorded class is timed_out, and everything the
// worker saw is kept. The caller owns the file at path.
func RecordTimedOutLaunchFile(root, path string) (d Diagnostic, ok bool, err error) {
	return recordLaunchFile(root, path, func(d Diagnostic) Diagnostic {
		d.Class = ClassTimedOut
		d.NextStep = NextStep(d)
		return d
	})
}

func recordLaunchFile(root, path string, adjust func(Diagnostic) Diagnostic) (d Diagnostic, ok bool, err error) {
	d, err = read(path)
	if err != nil {
		return Diagnostic{}, false, nil //nolint:nilerr // a missing or unreadable launch file means the worker wrote no diagnostic; ok=false reports that
	}
	d = adjust(d)
	if err := Record(root, d); err != nil {
		return d, true, err
	}
	return d, true, nil
}

func read(path string) (Diagnostic, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Diagnostic{}, err
	}
	var d Diagnostic
	if err := json.Unmarshal(data, &d); err != nil {
		return Diagnostic{}, fmt.Errorf("read harness diagnostic %s: %w", path, err)
	}
	return d, nil
}
