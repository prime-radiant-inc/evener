package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// planTestHost is the configured host the plan tests plan against.
func planTestHost() hostreg.Host {
	return hostreg.Host{
		Name:       "m4",
		SSH:        "m4.example",
		User:       "ops",
		EvenerPath: "/opt/evener/bin/evener",
		Roots:      []string{"/srv/work"},
	}
}

// planTestHubTOML renders a machine-managed hub.toml declaring entries, so the
// plan's entry-fingerprint binding is exercised against a file that really
// carries the host rather than the absent marker.
func planTestHubTOML(entries []hostreg.Host) string {
	var b strings.Builder
	b.WriteString(hostTOMLBanner)
	for _, entry := range entries {
		b.WriteString("\n[[hosts]]\n")
		fmt.Fprintf(&b, "name = %q\nssh = %q\n", entry.Name, entry.SSH)
		if entry.User != "" {
			fmt.Fprintf(&b, "user = %q\n", entry.User)
		}
		if entry.EvenerPath != "" {
			fmt.Fprintf(&b, "evener_path = %q\n", entry.EvenerPath)
		}
		for _, root := range entry.Roots {
			fmt.Fprintf(&b, "roots = [%q]\n", root)
		}
	}
	return b.String()
}

// planTestFacts is the refreshed fact set the happy path plans from.
func planTestFacts(host hostreg.Host) hubcore.HostPlanFacts {
	return hubcore.HostPlanFacts{
		OS:          "linux",
		Arch:        "amd64",
		Home:        "/home/ops",
		Roots:       append([]string(nil), host.Roots...),
		UID:         "1000",
		Version:     "v1.0.0",
		Protocol:    appwire.ProtocolVersion,
		LaunchFlags: []string{"--config", "/etc/evener.toml"},
		CapturedAt:  time.Now().UTC(),
	}
}

// planTestProbe is the running-state probe the happy path plans from.
func planTestProbe() hubcore.HostRuntimeProbe {
	return hubcore.HostRuntimeProbe{
		Version:          "v0.9.0",
		RunningHealthy:   true,
		LaunchPath:       planTestHost().EvenerPath,
		RestartSupported: true,
	}
}

// planSeams is the test's control over the plan's seams: nil fields take the
// happy-path values (facts, probe) or leave the seam unwired (dirty), which is
// what a hub with no seam reports.
type planSeams struct {
	facts func(ctx context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error)
	probe func(ctx context.Context, host hostreg.Host, client *appwire.Client, epoch appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error)
	dirty func() bool
}

// planTestManager builds a manager wired the way the plan tests need it: the
// live registry, an operation store of its own, an attached-only client seam
// that reports the host attached, and the test's seams.
func planTestManager(t *testing.T, configPath string, entries []hostreg.Host, seams planSeams) (*hubHostManager, *hostops.Store, *hostreg.Registry) {
	t.Helper()
	registry, err := hostreg.New(entries)
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	store, err := hostops.Open(hostops.StorePath(t.TempDir()), hostops.RetentionPolicy{})
	if err != nil {
		t.Fatalf("hostops.Open: %v", err)
	}
	facts := seams.facts
	if facts == nil {
		facts = func(_ context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error) {
			return planTestFacts(host), nil
		}
	}
	probe := seams.probe
	if probe == nil {
		probe = func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
			return planTestProbe(), nil
		}
	}
	cfg := hubcore.WebConfig{
		RemoteHostRegistry:         registry,
		RemoteHostOpsStore:         store,
		RemoteHostConfigPath:       configPath,
		RemoteHostClientIfAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		RemoteHostPlanFacts:        facts,
		RemoteHostPlanProbe:        probe,
		// Every plan persists a durable probe epoch before probing, so the
		// fixture hub needs the boot id the epoch is minted under.
		HubBootID: "test-boot",
	}
	m := newHubHostManager(nil, nil, cfg, configPath, registry, nil)
	if seams.dirty != nil {
		m.cfg.planControllerDirty = seams.dirty
	}
	return m, store, registry
}

// planNoTokenReasonOf fails the test unless result carries the no-token arm the
// caller expected.
func planNoTokenReasonOf(t *testing.T, result appwire.HostPlanResult, reason string, terminal bool) appwire.HostPlanNoToken {
	t.Helper()
	if result.HostPlanPlanned != nil {
		t.Fatalf("result carried the planned arm, want the %q no-token arm: %+v", reason, result)
	}
	if result.HostPlanNoToken == nil {
		t.Fatalf("result carried no arm at all, want the %q no-token arm", reason)
	}
	arm := *result.HostPlanNoToken
	if arm.Outcome != appwire.HostPlanOutcomeNoToken {
		t.Fatalf("outcome = %q, want %q", arm.Outcome, appwire.HostPlanOutcomeNoToken)
	}
	if arm.StaleFacts.Reason != reason {
		t.Fatalf("reason = %q, want %q", arm.StaleFacts.Reason, reason)
	}
	if arm.Terminal != terminal {
		t.Fatalf("terminal = %v, want %v for %q", arm.Terminal, terminal, reason)
	}
	if arm.StaleFacts.Message == "" {
		t.Fatalf("the %q arm carries no message", reason)
	}
	return arm
}

// errOf returns the error half of a (result, error) pair, failing the test when
// no error came back.
func errOf(result appwire.HostPlanResult, err error) error {
	if err == nil {
		return fmt.Errorf("call returned %+v, want an error", result)
	}
	return err
}

// wantStaleEntry fails the test unless err is §11's stale-entry refusal, and
// returns its data.
func wantStaleEntry(t *testing.T, err error) appwire.StaleEntryErrorData {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("err = %T (%v), want an appwire.WireError", err, err)
	}
	if wire.Code != appwire.CodeConflict {
		t.Fatalf("code = %d, want the conflict class %d", wire.Code, appwire.CodeConflict)
	}
	data, ok := wire.Data.(appwire.StaleEntryErrorData)
	if !ok {
		t.Fatalf("data = %T, want appwire.StaleEntryErrorData", wire.Data)
	}
	if data.EvenerErrorInfo != appwire.ErrorStaleEntry {
		t.Fatalf("evenerErrorInfo = %q, want %q", data.EvenerErrorInfo, appwire.ErrorStaleEntry)
	}
	return data
}

// wantBusy fails the test unless err is a busy refusal of the expected holder
// class, and returns its wire data.
func wantBusy(t *testing.T, err error, kind hostops.HolderKind, operationID string) {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("err = %T (%v), want an appwire.WireError", err, err)
	}
	if wire.Code != appwire.CodeConflict {
		t.Fatalf("busy code = %d, want the conflict class %d", wire.Code, appwire.CodeConflict)
	}
	switch kind {
	case hostops.HolderOperation:
		data, ok := wire.Data.(appwire.HostBusyOperationErrorData)
		if !ok {
			t.Fatalf("busy data = %T, want HostBusyOperationErrorData", wire.Data)
		}
		if data.EvenerErrorInfo != appwire.ErrorHostBusyOperation || data.OperationID != operationID {
			t.Fatalf("busy data = %+v, want %q naming %q", data, appwire.ErrorHostBusyOperation, operationID)
		}
	default:
		data, ok := wire.Data.(appwire.ErrorData)
		if !ok {
			t.Fatalf("busy data = %T, want ErrorData", wire.Data)
		}
		if data.EvenerErrorInfo != appwire.ErrorHostBusyTransient {
			t.Fatalf("busy discriminator = %q, want %q", data.EvenerErrorInfo, appwire.ErrorHostBusyTransient)
		}
	}
}
