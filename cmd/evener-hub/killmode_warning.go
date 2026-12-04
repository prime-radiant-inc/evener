package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"primeradiant.com/evener/execsupport/componentlog"
)

const (
	supervisorWarningMarkerVersion = 1
	supervisorWarningMarkerFile    = "killmode-warning.json"
	// systemctlShowTimeout bounds the one `systemctl show` the check runs at
	// startup; a wedged systemd must not hold the hub's boot.
	systemctlShowTimeout = 2 * time.Second
)

// supervisorSurvey is what the hub could determine about the supervisor that
// would restart it. Outside systemd (launchd, a container, a bare terminal)
// nothing is claimed: the restart path there is whoever runs the hub, and the
// documented guidance already covers it.
type supervisorSurvey struct {
	UnderSystemd bool
	// Unit is the systemd unit the hub's own cgroup resolves to.
	Unit string
	// UserSession is true when that unit is a user service, whose KillMode
	// the user manager owns.
	UserSession bool
	// KillMode is the unit's KillMode when KillModeKnown is true.
	KillMode      string
	KillModeKnown bool
}

// surveySupervisorKillMode determines what a supervisor restart would do to
// the hub's detached session daemons: read the hub's own cgroup, and under
// systemd ask the manager for the unit's KillMode. Every failure is an
// honest "cannot say" — UnderSystemd false, or a known unit with an unknown
// mode — never a guess.
func surveySupervisorKillMode(readCgroup func() (string, error), showKillMode func(unit string, userSession bool) (string, error)) supervisorSurvey {
	text, err := readCgroup()
	if err != nil {
		return supervisorSurvey{}
	}
	unit, userSession, ok := parseCgroupUnit(text)
	if !ok {
		return supervisorSurvey{}
	}
	survey := supervisorSurvey{UnderSystemd: true, Unit: unit, UserSession: userSession}
	mode, err := showKillMode(unit, userSession)
	if err != nil || strings.TrimSpace(mode) == "" {
		return survey
	}
	survey.KillMode, survey.KillModeKnown = strings.TrimSpace(mode), true
	return survey
}

// readProcSelfCgroup reads the process's own cgroup membership. The unified
// hierarchy line (`0::/path`) names it on cgroup v2; the `name=systemd`
// controller line names it on v1.
func readProcSelfCgroup() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// systemctlShowKillMode asks the system or user manager for a unit's
// KillMode. An absent systemctl is an error, which the survey reports as an
// unknown mode.
func systemctlShowKillMode(unit string, userSession bool) (string, error) {
	path, err := exec.LookPath("systemctl")
	if err != nil {
		return "", err
	}
	args := make([]string, 0, 5)
	if userSession {
		args = append(args, "--user")
	}
	args = append(args, "show", unit, "--property=KillMode", "--value")
	ctx, cancel := context.WithTimeout(context.Background(), systemctlShowTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, args...).Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// readSupervisorSurvey is the production survey Run wires into mainDeps.
func readSupervisorSurvey() supervisorSurvey {
	return surveySupervisorKillMode(readProcSelfCgroup, systemctlShowKillMode)
}

// parseCgroupUnit resolves the systemd service unit whose cgroup contains
// this process: the deepest path segment that names a service. A hub held
// only by a scope (a manual run from a login session, a systemd-run scope)
// names no unit an operator configures, so it is not under a supervising
// service: ok is false for the root cgroup, a container runtime's paths, a
// host without systemd, and those scopes alike. A user@<uid>.service
// anywhere in the path marks a user service, whose KillMode the user
// manager owns.
func parseCgroupUnit(text string) (unit string, userSession bool, ok bool) {
	path := ""
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' }) {
		line = strings.TrimSpace(line)
		if rest, is := strings.CutPrefix(line, "0::"); is {
			path = rest
			break
		}
		if path != "" {
			continue
		}
		// cgroup v1: the systemd controller rides a hierarchy number the
		// kernel assigns at mount order, so match the controller name, not
		// any particular number.
		if idx := strings.Index(line, "name=systemd:"); idx >= 0 {
			path = line[idx+len("name=systemd:"):]
		}
	}
	if path == "" {
		return "", false, false
	}
	segments := strings.Split(strings.Trim(path, "/"), "/")
	unit = ""
	for _, segment := range segments {
		if strings.HasPrefix(segment, "user@") && strings.HasSuffix(segment, ".service") {
			userSession = true
			continue
		}
		if strings.HasSuffix(segment, ".service") {
			// Forward iteration keeps the deepest unit: the last service
			// segment in the path is the one this process lives in.
			unit = segment
		}
	}
	if unit == "" {
		return "", userSession, false
	}
	return unit, userSession, true
}

// killModeWarningDecision is what one boot should do about the supervisor
// KillMode warning.
type killModeWarningDecision struct {
	// Warn is true on the one boot that surfaces the warning.
	Warn bool
	// RecordMarker persists the warned unit, so every later boot under the
	// same condition stays silent.
	RecordMarker bool
	// ClearMarker drops a recorded unit once the mode is safe, so a later
	// regression warns again.
	ClearMarker bool
}

// killModeEndangersDaemons reports whether a stop under this KillMode signals
// the whole cgroup: control-group by design, and mixed, whose second phase
// SIGKILLs every remaining process without the SIGTERM grace the main
// process gets. Daemons the hub detached with Setsid survive signal-scoped
// stops, not cgroup-scoped ones (docs/evener-hub.md, "Restarting the hub").
func killModeEndangersDaemons(killMode string) bool {
	return killMode == "control-group" || killMode == "mixed"
}

// decideKillModeWarning applies the warn-once rule. An unreadable survey
// decides nothing and never touches the marker: a transient survey failure
// must not erase the warning's memory, and must not warn from a guess.
func decideKillModeWarning(survey supervisorSurvey, warned supervisorWarningMarker) killModeWarningDecision {
	if !survey.UnderSystemd || !survey.KillModeKnown {
		return killModeWarningDecision{}
	}
	if killModeEndangersDaemons(survey.KillMode) {
		if warned.Unit == survey.Unit && warned.KillMode == survey.KillMode {
			return killModeWarningDecision{}
		}
		return killModeWarningDecision{Warn: true, RecordMarker: true}
	}
	if warned.Unit != "" {
		return killModeWarningDecision{ClearMarker: true}
	}
	return killModeWarningDecision{}
}

type supervisorWarningMarker struct {
	Version  int    `json:"version"`
	Unit     string `json:"unit"`
	KillMode string `json:"kill_mode"`
}

func supervisorWarningMarkerPath(stateRoot string) string {
	return filepath.Join(stateRoot, supervisorWarningMarkerFile)
}

// readSupervisorWarningMarker returns the unit the hub already warned about.
// A missing or unreadable marker reads as none: the worst a lost marker does
// is warn once more.
func readSupervisorWarningMarker(stateRoot string) supervisorWarningMarker {
	data, err := os.ReadFile(supervisorWarningMarkerPath(stateRoot))
	if err != nil {
		return supervisorWarningMarker{}
	}
	var marker supervisorWarningMarker
	if json.Unmarshal(data, &marker) != nil {
		return supervisorWarningMarker{}
	}
	return marker
}

func writeSupervisorWarningMarker(stateRoot, unit, killMode string) error {
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(supervisorWarningMarker{Version: supervisorWarningMarkerVersion, Unit: unit, KillMode: killMode})
	if err != nil {
		return err
	}
	return os.WriteFile(supervisorWarningMarkerPath(stateRoot), data, 0o600)
}

func clearSupervisorWarningMarker(stateRoot string) error {
	if err := os.Remove(supervisorWarningMarkerPath(stateRoot)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// warnOnceAboutSupervisorKillMode applies the warn-once decision at startup:
// the first boot that finds a daemon-endangering KillMode for a unit it has
// not warned about says so; every later boot under the same condition stays
// silent; a boot that finds the mode safe drops the marker so a regression
// warns again. Best-effort throughout — a marker that cannot be written or
// read logs and leaves the state alone, and the hub always starts.
func warnOnceAboutSupervisorKillMode(stderr io.Writer, stateRoot string, survey supervisorSurvey) {
	log := componentlog.NewWriter("hub", stderr)
	warned := readSupervisorWarningMarker(stateRoot)
	decision := decideKillModeWarning(survey, warned)
	switch {
	case decision.Warn:
		log.Info(fmt.Sprintf(
			"systemd unit %s runs with KillMode=%s, so a systemctl restart kills every session daemon mid-turn; set KillMode=process in the unit's [Service] section, or restart with `evener hub restart` (docs/evener-hub.md, \"Restarting the hub\"). This warning appears once per unit and mode.",
			survey.Unit, survey.KillMode))
		if err := writeSupervisorWarningMarker(stateRoot, survey.Unit, survey.KillMode); err != nil {
			log.Info(fmt.Sprintf("record the supervisor KillMode warning marker: %v", err))
		}
	case decision.ClearMarker:
		if err := clearSupervisorWarningMarker(stateRoot); err != nil {
			log.Info(fmt.Sprintf("clear the supervisor KillMode warning marker: %v", err))
		}
	}
}
