package hubcore

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/afero"
)

const (
	supervisorWarningMarkerVersion = 1
	supervisorWarningMarkerFile    = "killmode-warning.json"
)

// SupervisorWarningMarker is the durable note that the hub already warned
// about a supervisor KillMode, keyed by unit and mode: a boot that finds the
// same condition stays silent, and one that finds the mode safe drops the
// note so a later regression warns again.
type SupervisorWarningMarker struct {
	Version  int    `json:"version"`
	Unit     string `json:"unit"`
	KillMode string `json:"kill_mode"`
}

func supervisorWarningMarkerPath(stateRoot string) string {
	return filepath.Join(stateRoot, supervisorWarningMarkerFile)
}

// ReadSupervisorWarningMarker returns the recorded warning note. A missing or
// unreadable note reads as none: the worst a lost note does is warn once
// more.
func ReadSupervisorWarningMarker(stateRoot string) SupervisorWarningMarker {
	data, ok, err := readStateFile(afero.NewOsFs(), supervisorWarningMarkerPath(stateRoot), "supervisor KillMode warning")
	if err != nil || !ok {
		return SupervisorWarningMarker{}
	}
	var marker SupervisorWarningMarker
	if err := decodeStateFileStrict(data, "supervisor KillMode warning", &marker); err != nil {
		return SupervisorWarningMarker{}
	}
	return marker
}

// WriteSupervisorWarningMarker durably records the warned unit and mode.
func WriteSupervisorWarningMarker(stateRoot, unit, killMode string) error {
	data, err := json.Marshal(SupervisorWarningMarker{Version: supervisorWarningMarkerVersion, Unit: unit, KillMode: killMode})
	if err != nil {
		return fmt.Errorf("marshal supervisor KillMode warning: %w", err)
	}
	if _, err := writeStateFileAtomic(afero.NewOsFs(), supervisorWarningMarkerPath(stateRoot), stateRoot, "supervisor KillMode warning", data, nil, nil); err != nil {
		return err
	}
	return nil
}

// ClearSupervisorWarningMarker removes the recorded note; removing an absent
// note is a no-op.
func ClearSupervisorWarningMarker(stateRoot string) error {
	if err := afero.NewOsFs().Remove(supervisorWarningMarkerPath(stateRoot)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear supervisor KillMode warning: %w", err)
	}
	return nil
}
