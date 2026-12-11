package hub

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func TestParseCgroupUnitResolvesSystemdUnits(t *testing.T) {
	cases := []struct {
		name        string
		text        string
		unit        string
		userSession bool
		ok          bool
	}{
		{
			name: "unified hierarchy system service",
			text: "0::/system.slice/evener.service",
			unit: "evener.service",
			ok:   true,
		},
		{
			name:        "unified hierarchy user service",
			text:        "0::/user.slice/user-1000.slice/user@1000.service/app.slice/evener-hub.service",
			unit:        "evener-hub.service",
			userSession: true,
			ok:          true,
		},
		{
			name: "legacy name=systemd controller line",
			text: "10:devices:/system.slice/evener.service\n1:name=systemd:/system.slice/evener.service\n",
			unit: "evener.service",
			ok:   true,
		},
		{
			name: "transient login scope is not a supervised unit",
			text: "0::/system.slice/session-12345.scope",
			ok:   false,
		},
		{
			name: "name=systemd at another hierarchy number",
			text: "12:name=systemd:/system.slice/evener.service\n",
			unit: "evener.service",
			ok:   true,
		},
		{name: "root cgroup", text: "0::/", ok: false},
		{name: "container without systemd units", text: "0::/docker/0f2a7c31", ok: false},
		{name: "no cgroup lines", text: "", ok: false},
	}
	for _, tc := range cases {
		unit, userSession, ok := parseCgroupUnit(tc.text)
		if unit != tc.unit || userSession != tc.userSession || ok != tc.ok {
			t.Errorf("%s: parseCgroupUnit = (%q, %v, %v), want (%q, %v, %v)",
				tc.name, unit, userSession, ok, tc.unit, tc.userSession, tc.ok)
		}
	}
}

func TestSurveySupervisorKillModeCombinesCgroupAndSystemctl(t *testing.T) {
	t.Run("systemd unit with known KillMode", func(t *testing.T) {
		var gotUnit string
		var gotUser bool
		survey := surveySupervisorKillMode(
			func() (string, error) { return "0::/system.slice/evener.service", nil },
			func(unit string, userSession bool) (string, error) {
				gotUnit, gotUser = unit, userSession
				return "control-group", nil
			})
		if !survey.UnderSystemd || survey.Unit != "evener.service" || survey.KillMode != "control-group" {
			t.Fatalf("survey = %+v, want a known control-group answer", survey)
		}
		if gotUnit != "evener.service" || gotUser {
			t.Fatalf("showKillMode asked for (%q, %v), want (evener.service, false)", gotUnit, gotUser)
		}
	})
	t.Run("user service asks the user manager", func(t *testing.T) {
		var gotUser bool
		survey := surveySupervisorKillMode(
			func() (string, error) {
				return "0::/user.slice/user-1000.slice/user@1000.service/app.slice/evener.service", nil
			},
			func(unit string, userSession bool) (string, error) {
				gotUser = userSession
				return "process", nil
			})
		if !survey.UnderSystemd || !survey.UserSession || !gotUser {
			t.Fatalf("survey = %+v with user show=%v, want the user manager asked", survey, gotUser)
		}
	})
	t.Run("unreadable cgroup is not under systemd", func(t *testing.T) {
		survey := surveySupervisorKillMode(
			func() (string, error) { return "", errors.New("no /proc") },
			func(string, bool) (string, error) { return "control-group", nil })
		if survey.UnderSystemd || survey.KillMode != "" {
			t.Fatalf("survey = %+v, want nothing claimed", survey)
		}
	})
	t.Run("missing systemctl leaves the mode unknown", func(t *testing.T) {
		survey := surveySupervisorKillMode(
			func() (string, error) { return "0::/system.slice/evener.service", nil },
			func(string, bool) (string, error) { return "", errors.New("systemctl not found") })
		if !survey.UnderSystemd || survey.KillMode != "" {
			t.Fatalf("survey = %+v, want under systemd with an unknown mode", survey)
		}
	})
}

func TestKillModeWarningDecisionWarnsOncePerCondition(t *testing.T) {
	controlGroup := supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "control-group"}
	cases := []struct {
		name     string
		survey   supervisorSurvey
		warned   hubcore.SupervisorWarningMarker
		decision killModeWarningDecision
	}{
		{
			name:     "first boot under control-group warns and records",
			survey:   controlGroup,
			decision: killModeDecisionWarnAndRecord,
		},
		{
			name:     "later boots under the same unit and mode stay silent",
			survey:   controlGroup,
			warned:   hubcore.SupervisorWarningMarker{Unit: "evener.service", KillMode: "control-group"},
			decision: killModeDecisionNone,
		},
		{
			name:     "a renamed unit warns again",
			survey:   controlGroup,
			warned:   hubcore.SupervisorWarningMarker{Unit: "evener-old.service", KillMode: "control-group"},
			decision: killModeDecisionWarnAndRecord,
		},
		{
			name:     "a changed mode on the same unit warns again",
			survey:   controlGroup,
			warned:   hubcore.SupervisorWarningMarker{Unit: "evener.service", KillMode: "mixed"},
			decision: killModeDecisionWarnAndRecord,
		},
		{
			name:     "mixed kills the cgroup too and warns",
			survey:   supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "mixed"},
			decision: killModeDecisionWarnAndRecord,
		},
		{
			name:     "a safe mode clears the marker so a regression re-warns",
			survey:   supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "process"},
			warned:   hubcore.SupervisorWarningMarker{Unit: "evener.service", KillMode: "control-group"},
			decision: killModeDecisionClearMarker,
		},
		{
			name:     "a safe mode with no marker stays silent",
			survey:   supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "process"},
			decision: killModeDecisionNone,
		},
		{
			name:     "an unknown survey never touches the marker",
			survey:   supervisorSurvey{UnderSystemd: true, Unit: "evener.service"},
			warned:   hubcore.SupervisorWarningMarker{Unit: "evener.service", KillMode: "control-group"},
			decision: killModeDecisionNone,
		},
		{
			name:     "outside systemd there is nothing to warn about",
			survey:   supervisorSurvey{},
			warned:   hubcore.SupervisorWarningMarker{Unit: "evener.service", KillMode: "control-group"},
			decision: killModeDecisionNone,
		},
	}
	for _, tc := range cases {
		if got := decideKillModeWarning(tc.survey, tc.warned); got != tc.decision {
			t.Errorf("%s: decision = %d, want %d", tc.name, got, tc.decision)
		}
	}
}

func TestWarnOnceAboutSupervisorKillModeRecordsClearsAndKeepsMarker(t *testing.T) {
	stateRoot := t.TempDir()
	unsafe := supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "control-group"}
	safe := supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "process"}
	unknown := supervisorSurvey{UnderSystemd: true, Unit: "evener.service"}

	// Each boot's warning records are counted, never matched: the warn-once
	// contract is how many records a boot emits, not what they say.
	var out bytes.Buffer
	emitted := func() int {
		n := strings.Count(out.String(), "\n")
		out.Reset()
		return n
	}

	warnOnceAboutSupervisorKillMode(&out, stateRoot, unsafe)
	if marker := hubcore.ReadSupervisorWarningMarker(stateRoot); marker.Unit != "evener.service" || marker.KillMode != "control-group" {
		t.Fatalf("marker after the warning = %+v, want the warned unit and mode recorded", marker)
	}
	if n := emitted(); n != 1 {
		t.Fatalf("the first boot emitted %d records, want exactly the one warning", n)
	}

	// A repeated boot with the same condition stays silent: the marker is
	// the proof it already warned, and it is left exactly as it was.
	warnOnceAboutSupervisorKillMode(&out, stateRoot, unsafe)
	if marker := hubcore.ReadSupervisorWarningMarker(stateRoot); marker.Unit != "evener.service" || marker.KillMode != "control-group" {
		t.Fatalf("marker after a repeated warning = %+v, want it kept", marker)
	}
	if n := emitted(); n != 0 {
		t.Fatalf("the repeated boot emitted %d records, want silence under the same condition", n)
	}

	// The same unit switching to the other daemon-endangering mode warns
	// once more, and records the new condition.
	mixed := supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "mixed"}
	warnOnceAboutSupervisorKillMode(&out, stateRoot, mixed)
	if marker := hubcore.ReadSupervisorWarningMarker(stateRoot); marker.KillMode != "mixed" {
		t.Fatalf("marker after a mode change = %+v, want the new mode recorded", marker)
	}
	if n := emitted(); n != 1 {
		t.Fatalf("the mode-change boot emitted %d records, want exactly the one warning", n)
	}

	// A survey that cannot say leaves the marker alone: a transient failure
	// must not erase the warn-once memory.
	warnOnceAboutSupervisorKillMode(&out, stateRoot, unknown)
	if marker := hubcore.ReadSupervisorWarningMarker(stateRoot); marker.Unit != "evener.service" || marker.KillMode != "mixed" {
		t.Fatalf("marker after an unknown survey = %+v, want it kept", marker)
	}
	if n := emitted(); n != 0 {
		t.Fatalf("the unknown-survey boot emitted %d records, want no warning from a guess", n)
	}

	// A safe mode drops the marker, so a later regression warns again.
	warnOnceAboutSupervisorKillMode(&out, stateRoot, safe)
	if marker := hubcore.ReadSupervisorWarningMarker(stateRoot); marker.Unit != "" {
		t.Fatalf("marker after a safe survey = %+v, want it cleared", marker)
	}
	if _, err := os.Stat(filepath.Join(stateRoot, "killmode-warning.json")); !os.IsNotExist(err) {
		t.Fatalf("the cleared marker file still exists (stat err %v)", err)
	}
	if n := emitted(); n != 0 {
		t.Fatalf("the safe boot emitted %d records, want no warning for a safe mode", n)
	}
}
