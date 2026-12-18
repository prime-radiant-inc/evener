package acpdiag

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// Path is the file holding profile id's latest failure. It lives under the
// host state root, so it is independent of any project.
func Path(root, id string) string {
	return filepath.Join(root, "harness-diagnostics", id+".json")
}

// Record replaces the profile's latest failure. The file is written whole and
// published atomically, so concurrent writers leave one complete record. No
// record gates a launch.
func Record(root string, d Diagnostic) error {
	path := Path(root, d.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return WriteLaunchFile(path, d)
}

// Load returns the profile's latest failure. found is false, with a nil error,
// when no record exists.
func Load(root, id string) (d Diagnostic, found bool, err error) {
	d, err = read(Path(root, id))
	if errors.Is(err, os.ErrNotExist) {
		return Diagnostic{}, false, nil
	}
	if err != nil {
		return Diagnostic{}, false, err
	}
	return d, true, nil
}

// Clear removes the profile's latest failure after a successful launch. A
// missing record is not an error.
func Clear(root, id string) error {
	return fsatomic.Remove(Path(root, id))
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

// ConsumeLaunchFile moves a worker's diagnostic from path into the profile's
// history and removes the file. ok is false when the file is missing or
// unreadable; the file is kept when it could not be recorded.
func ConsumeLaunchFile(root, path string) (Diagnostic, bool) {
	d, err := read(path)
	if err != nil {
		return Diagnostic{}, false
	}
	if err := Record(root, d); err != nil {
		return d, true
	}
	_ = fsatomic.Remove(path)
	return d, true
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
