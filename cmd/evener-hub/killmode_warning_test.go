package hub

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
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
		if !survey.UnderSystemd || survey.Unit != "evener.service" || !survey.KillModeKnown || survey.KillMode != "control-group" {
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
		if survey.UnderSystemd || survey.KillModeKnown {
			t.Fatalf("survey = %+v, want nothing claimed", survey)
		}
	})
	t.Run("missing systemctl leaves the mode unknown", func(t *testing.T) {
		survey := surveySupervisorKillMode(
			func() (string, error) { return "0::/system.slice/evener.service", nil },
			func(string, bool) (string, error) { return "", errors.New("systemctl not found") })
		if !survey.UnderSystemd || survey.KillModeKnown {
			t.Fatalf("survey = %+v, want under systemd with an unknown mode", survey)
		}
	})
}

func TestKillModeWarningDecisionWarnsOncePerCondition(t *testing.T) {
	controlGroup := supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "control-group", KillModeKnown: true}
	cases := []struct {
		name     string
		survey   supervisorSurvey
		warned   supervisorWarningMarker
		decision killModeWarningDecision
	}{
		{
			name:     "first boot under control-group warns and records",
			survey:   controlGroup,
			decision: killModeWarningDecision{Warn: true, RecordMarker: true},
		},
		{
			name:     "later boots under the same unit and mode stay silent",
			survey:   controlGroup,
			warned:   supervisorWarningMarker{Unit: "evener.service", KillMode: "control-group"},
			decision: killModeWarningDecision{},
		},
		{
			name:     "a renamed unit warns again",
			survey:   controlGroup,
			warned:   supervisorWarningMarker{Unit: "evener-old.service", KillMode: "control-group"},
			decision: killModeWarningDecision{Warn: true, RecordMarker: true},
		},
		{
			name:     "a changed mode on the same unit warns again",
			survey:   controlGroup,
			warned:   supervisorWarningMarker{Unit: "evener.service", KillMode: "mixed"},
			decision: killModeWarningDecision{Warn: true, RecordMarker: true},
		},
		{
			name:     "mixed kills the cgroup too and warns",
			survey:   supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "mixed", KillModeKnown: true},
			decision: killModeWarningDecision{Warn: true, RecordMarker: true},
		},
		{
			name:     "a safe mode clears the marker so a regression re-warns",
			survey:   supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "process", KillModeKnown: true},
			warned:   supervisorWarningMarker{Unit: "evener.service", KillMode: "control-group"},
			decision: killModeWarningDecision{ClearMarker: true},
		},
		{
			name:     "a safe mode with no marker stays silent",
			survey:   supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "process", KillModeKnown: true},
			decision: killModeWarningDecision{},
		},
		{
			name:     "an unknown survey never touches the marker",
			survey:   supervisorSurvey{UnderSystemd: true, Unit: "evener.service"},
			warned:   supervisorWarningMarker{Unit: "evener.service", KillMode: "control-group"},
			decision: killModeWarningDecision{},
		},
		{
			name:     "outside systemd there is nothing to warn about",
			survey:   supervisorSurvey{},
			warned:   supervisorWarningMarker{Unit: "evener.service", KillMode: "control-group"},
			decision: killModeWarningDecision{},
		},
	}
	for _, tc := range cases {
		if got := decideKillModeWarning(tc.survey, tc.warned); got != tc.decision {
			t.Errorf("%s: decision = %+v, want %+v", tc.name, got, tc.decision)
		}
	}
}

func TestWarnOnceAboutSupervisorKillModeRecordsClearsAndKeepsMarker(t *testing.T) {
	stateRoot := t.TempDir()
	unsafe := supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "control-group", KillModeKnown: true}
	safe := supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "process", KillModeKnown: true}
	unknown := supervisorSurvey{UnderSystemd: true, Unit: "evener.service"}

	warnOnceAboutSupervisorKillMode(os.Stdout, stateRoot, unsafe)
	if marker := readSupervisorWarningMarker(stateRoot); marker.Unit != "evener.service" || marker.KillMode != "control-group" {
		t.Fatalf("marker after the warning = %+v, want the warned unit and mode recorded", marker)
	}

	// A repeated boot with the same condition stays silent: the marker is
	// the proof it already warned, and it is left exactly as it was.
	warnOnceAboutSupervisorKillMode(os.Stdout, stateRoot, unsafe)
	if marker := readSupervisorWarningMarker(stateRoot); marker.Unit != "evener.service" || marker.KillMode != "control-group" {
		t.Fatalf("marker after a repeated warning = %+v, want it kept", marker)
	}

	// The same unit switching to the other daemon-endangering mode warns
	// once more, and records the new condition.
	mixed := supervisorSurvey{UnderSystemd: true, Unit: "evener.service", KillMode: "mixed", KillModeKnown: true}
	warnOnceAboutSupervisorKillMode(os.Stdout, stateRoot, mixed)
	if marker := readSupervisorWarningMarker(stateRoot); marker.KillMode != "mixed" {
		t.Fatalf("marker after a mode change = %+v, want the new mode recorded", marker)
	}

	// A survey that cannot say leaves the marker alone: a transient failure
	// must not erase the warn-once memory.
	warnOnceAboutSupervisorKillMode(os.Stdout, stateRoot, unknown)
	if marker := readSupervisorWarningMarker(stateRoot); marker.Unit != "evener.service" || marker.KillMode != "mixed" {
		t.Fatalf("marker after an unknown survey = %+v, want it kept", marker)
	}

	// A safe mode drops the marker, so a later regression warns again.
	warnOnceAboutSupervisorKillMode(os.Stdout, stateRoot, safe)
	if marker := readSupervisorWarningMarker(stateRoot); marker.Unit != "" {
		t.Fatalf("marker after a safe survey = %+v, want it cleared", marker)
	}
	if _, err := os.Stat(filepath.Join(stateRoot, "killmode-warning.json")); !os.IsNotExist(err) {
		t.Fatalf("the cleared marker file still exists (stat err %v)", err)
	}
}
