package hub

// evener/host/plan tests (deploy pipeline 08b §6, §10). Two layers: the real
// server construction path drives the planned arm over /rpc — proving the
// method is registered on the host surface through the same manager and the
// same origin guard the settings mutations register through — and direct
// manager calls pin every no-token arm, the supersede-on-mint rule, and the
// drift refusals this slice can reach without the per-host gate.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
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
	return hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true}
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

// TestHostPlanMintsThroughTheRealServer is the proof the plan is wired, not a
// placeholder: the real server construction path installs it, a real /rpc
// dispatch plans against a configured host, the answer is the planned arm with
// a token the operation store holds and validates, and the plan's bindings are
// the ones the store persisted.
func TestHostPlanMintsThroughTheRealServer(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "hub.toml")
	entry := planTestHost()
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{entry})), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	store, err := hostops.Open(hostops.StorePath(t.TempDir()), hostops.RetentionPolicy{})
	if err != nil {
		t.Fatalf("hostops.Open: %v", err)
	}
	facts := planTestFacts(entry)
	// The config is the server constructor's own shape, with the attached-only
	// client seam standing in for a live channel: the host surface resolves
	// attachment through it when no SSH manager is wired (the same fallback the
	// row path documents), so nothing here dials.
	cfg, registry, _ := hostManageWiringConfig(t, configPath, []hostreg.Host{entry}, detachRefusingRunner{})
	cfg.RemoteHostSSHManager = nil
	cfg.RemoteHostOpsStore = store
	cfg.RemoteHostClient = nil
	cfg.RemoteHostClientIfAttached = func(string) (*appwire.Client, bool) { return &appwire.Client{}, true }
	cfg.RemoteHostPlanFacts = func(context.Context, hostreg.Host) (hubcore.HostPlanFacts, error) {
		return facts, nil
	}
	cfg.RemoteHostPlanProbe = func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
		return planTestProbe(), nil
	}
	cfg.HubBootID = "test-boot"
	hub, web := newHubRPCTestServerWithWeb(t, cfg)
	defer hub.Close()
	if web.hostManage == nil {
		t.Fatal("the real server construction did not install the host-management surface")
	}
	client := dialHubRPCInitialized(t, hub)

	var result appwire.HostPlanResult
	if err := client.Request(context.Background(), appwire.MethodEvenerHostPlan, appwire.HostPlanParams{Name: "m4"}, &result); err != nil {
		t.Fatalf("evener/host/plan: %v", err)
	}
	if result.HostPlanPlanned == nil || result.HostPlanNoToken != nil {
		t.Fatalf("result = %+v, want exactly the planned arm", result)
	}
	planned := *result.HostPlanPlanned
	if planned.Outcome != appwire.HostPlanOutcomePlanned {
		t.Fatalf("outcome = %q, want %q", planned.Outcome, appwire.HostPlanOutcomePlanned)
	}
	if len(planned.Token) < 32 {
		t.Fatalf("token = %q, want at least 32 characters", planned.Token)
	}
	live, ok := registry.Get("m4")
	if !ok {
		t.Fatal("the configured host vanished from the registry")
	}
	wantFingerprint := hostEntryFingerprint(hostreg.Host{Name: "m4", SSH: "m4.example", User: "ops", EvenerPath: "/opt/evener/bin/evener", Roots: []string{"/srv/work"}})
	plan := planned.Plan
	switch {
	case plan.Host != "m4":
		t.Fatalf("plan host = %q", plan.Host)
	case plan.Generation != live.Generation:
		t.Fatalf("plan generation = %d, want the registry's %d", plan.Generation, live.Generation)
	case plan.TargetPath != "/opt/evener/bin/evener":
		t.Fatalf("plan targetPath = %q, want the configured evener_path", plan.TargetPath)
	case plan.ControllerRevision != buildinfo.Version():
		t.Fatalf("plan controllerRevision = %q, want the running controller's %q", plan.ControllerRevision, buildinfo.Version())
	case plan.FactsRevision != facts.Revision():
		t.Fatalf("plan factsRevision = %q, want the refreshed facts' digest %q", plan.FactsRevision, facts.Revision())
	case plan.HubTOMLFingerprint != wantFingerprint:
		t.Fatalf("plan hubTomlFingerprint = %q, want the file entry's %q", plan.HubTOMLFingerprint, wantFingerprint)
	case plan.FactsCapturedAt != facts.CapturedAt.Format(time.RFC3339):
		t.Fatalf("plan factsCapturedAt = %q, want %q", plan.FactsCapturedAt, facts.CapturedAt.Format(time.RFC3339))
	case plan.FactsAgeSec < 0 || plan.FactsAgeSec > 60:
		t.Fatalf("plan factsAgeSec = %d, want the real age of freshly captured facts", plan.FactsAgeSec)
	case plan.RunningVersion != "v0.9.0" || !plan.RunningHealthy:
		t.Fatalf("plan running state = %q/%v, want the probe's", plan.RunningVersion, plan.RunningHealthy)
	case !plan.RestartFollows:
		// The probe reports a verifiable build that is not this controller's, so
		// only a deploy-plus-restart makes the host the build the plan is for.
		t.Fatalf("plan restartFollows = false for probe %q, want true", plan.RunningVersion)
	}

	// The token the plan returned is the store's outstanding row for the host,
	// and it validates: the mint behind the wire is durable.
	row, err := store.ValidateToken("m4", planned.Token)
	if err != nil {
		t.Fatalf("ValidateToken(%q): %v", planned.Token, err)
	}
	if row.Generation != live.Generation || row.IncarnationID != live.IncarnationID {
		t.Fatalf("stored token identity = %d/%q, want the registry's %d/%q", row.Generation, row.IncarnationID, live.Generation, live.IncarnationID)
	}
	if row.FactsRevision != plan.FactsRevision || row.TargetPath != plan.TargetPath ||
		row.HubTOMLFingerprint != plan.HubTOMLFingerprint || row.RunningVersion != plan.RunningVersion {
		t.Fatalf("stored token bindings = %+v, want the plan's", row)
	}

	// Unknown names and remote-originated requests are refused before anything
	// is planned, exactly like the settings mutations.
	var unknown appwire.HostPlanResult
	assertWireCode(t, client.Request(context.Background(), appwire.MethodEvenerHostPlan, appwire.HostPlanParams{Name: "nope"}, &unknown), appwire.CodeInvalidParams)
}

// TestHostPlanNoTokenArms pins every no-token arm this slice can reach: each
// names its reason, carries whether the host was attached, reports the right
// terminal flag, and mints nothing.
func TestHostPlanNoTokenArms(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{planTestHost()})), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	cases := []struct {
		name     string
		seams    planSeams
		entry    hostreg.Host
		detached bool
		reason   string
		attached bool
		terminal bool
	}{
		{
			name:  "a controller built from a dirty tree",
			seams: planSeams{dirty: func() bool { return true }},
			// The refusal is about this hub, but the arm still reports the
			// host's own attachment truthfully: a hard-coded false would send a
			// client into a reconnect it does not need.
			attached: true,
			reason:   appwire.HostPlanReasonControllerDirty,
			terminal: true,
		},
		{
			name:  "a host with no live channel",
			seams: planSeams{},
			// The manager without the attached-only seam reports every host
			// detached; the arm is retryable.
			detached: true,
			reason:   appwire.HostPlanReasonUnattached,
		},
		{
			name: "a facts refresh that fails",
			seams: planSeams{facts: func(context.Context, hostreg.Host) (hubcore.HostPlanFacts, error) {
				return hubcore.HostPlanFacts{}, errors.New("the channel dropped mid-read")
			}},
			reason:   appwire.HostPlanReasonRefreshFailed,
			attached: true,
		},
		{
			name: "facts that went stale before the mint",
			seams: planSeams{facts: func(_ context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error) {
				stale := planTestFacts(host)
				stale.CapturedAt = time.Now().UTC().Add(-hostops.DefaultFreshnessBound - time.Minute)
				return stale, nil
			}},
			reason:   appwire.HostPlanReasonRefreshFailed,
			attached: true,
		},
		{
			name: "a running probe that fails",
			seams: planSeams{probe: func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				return hubcore.HostRuntimeProbe{}, errors.New("probe read timed out")
			}},
			reason:   appwire.HostPlanReasonProbeFailed,
			attached: true,
		},
		{
			name: "a remote that predates the probe handler",
			seams: planSeams{probe: func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				return hubcore.HostRuntimeProbe{}, fmt.Errorf("%w (running: method not found)", PlanHandlerAbsentError{})
			}},
			reason:   appwire.HostPlanReasonHandlerAbsent,
			attached: true,
		},
		{
			name:     "a run target a hub cannot serve",
			seams:    planSeams{},
			entry:    hostreg.Host{Name: "m4", SSH: "m4.example", User: "ops", EvenerPath: "/opt/evener-dev"},
			reason:   appwire.HostPlanReasonTargetMissingPrereq,
			attached: true,
			terminal: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry := tc.entry
			if entry.Name == "" {
				entry = planTestHost()
			}
			m, store, _ := planTestManager(t, configPath, []hostreg.Host{entry}, tc.seams)
			if tc.detached {
				m.cfg.clientIfAttached = nil
			}
			result, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			arm := planNoTokenReasonOf(t, result, tc.reason, tc.terminal)
			if arm.StaleFacts.Attached != tc.attached {
				t.Fatalf("attached = %v, want %v", arm.StaleFacts.Attached, tc.attached)
			}
			if _, ok := store.OutstandingToken("m4"); ok {
				t.Fatal("a refusing plan left a token behind")
			}
		})
	}
}

// TestHostPlanRestartFollows pins the plan's restart-follows answer from the
// inputs a plan has: §6's stated rule that a probed unverifiable revision (`dev`
// or a dirty `<sha>-dirty`) always reads as outdated, the two other ways a
// running host is already known to need a restart (an unhealthy host, a host
// running a verifiable revision that is not the controller's), and the one case
// that reads as no restart (healthy and already on the controller's revision).
func TestHostPlanRestartFollows(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	for _, tc := range []struct {
		name     string
		revision string
		stamp    string
		healthy  bool
		want     bool
	}{
		{name: "a dev probe", revision: "dev", healthy: true, want: true},
		{name: "a dirty probe", revision: "0123abc-dirty", healthy: true, want: true},
		{name: "another verifiable build", revision: "v0.9.0", healthy: true, want: true},
		{name: "the controller's own build, unhealthy", revision: "0123abc", stamp: "0123abc", healthy: false, want: true},
		{name: "the controller's own build, healthy", revision: "0123abc", stamp: "0123abc", healthy: true, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.stamp != "" {
				// A stamped controller: the revision comparison only means
				// something when this process carries a verifiable build.
				previousSHA, previousDirty := buildinfo.GitSHA, buildinfo.GitDirty
				buildinfo.GitSHA, buildinfo.GitDirty = tc.stamp, ""
				t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty = previousSHA, previousDirty })
			}
			seams := planSeams{probe: func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				probe := planTestProbe()
				probe.Version = tc.revision
				probe.RunningHealthy = tc.healthy
				return probe, nil
			}}
			m, _, _ := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, seams)
			result, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
			if err != nil || result.HostPlanPlanned == nil {
				t.Fatalf("Plan = %+v/%v, want the planned arm", result, err)
			}
			if got := result.Plan.RestartFollows; got != tc.want {
				t.Fatalf("restartFollows = %v for revision %q healthy=%v, want %v", got, tc.revision, tc.healthy, tc.want)
			}
		})
	}
}

// TestHostPlanNoProbeSeamIsHandlerAbsent pins the hub's honest answer while the
// gated probe ships: with no probe seam wired at all, a plan refuses
// handler-absent rather than inventing a running state.
func TestHostPlanNoProbeSeamIsHandlerAbsent(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	m, store, _ := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, planSeams{})
	m.cfg.planProbe = nil
	result, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	planNoTokenReasonOf(t, result, appwire.HostPlanReasonHandlerAbsent, false)
	if _, ok := store.OutstandingToken("m4"); ok {
		t.Fatal("a plan with no probe seam stored a token")
	}
}

// TestHostPlanSupersedesOutstandingToken pins supersede-on-mint through the
// handler: a second plan replaces the first token, and the first reads as
// superseded, never as valid and never as missing.
func TestHostPlanSupersedesOutstandingToken(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{planTestHost()})), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	m, store, _ := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, planSeams{})
	first, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
	if err != nil || first.HostPlanPlanned == nil {
		t.Fatalf("first Plan = %+v/%v, want the planned arm", first, err)
	}
	second, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
	if err != nil || second.HostPlanPlanned == nil {
		t.Fatalf("second Plan = %+v/%v, want the planned arm", second, err)
	}
	firstToken, secondToken := first.Token, second.Token
	if firstToken == secondToken {
		t.Fatal("two plans minted the same token")
	}
	if _, err := store.ValidateToken("m4", firstToken); !errors.Is(err, hostops.ErrTokenSuperseded) {
		t.Fatalf("the superseded token = %v, want ErrTokenSuperseded", err)
	}
	if _, err := store.ValidateToken("m4", secondToken); err != nil {
		t.Fatalf("the current token does not validate: %v", err)
	}
}

// TestHostPlanRefusesDriftAndConcurrentTerminalOp pins §6 step 2's re-checks as
// far as this slice can run them: an entry that moves and an operation that
// finishes while the plan is being built are typed stale-entry refusals with the
// binding named, and nothing is minted.
func TestHostPlanRefusesDriftAndConcurrentTerminalOp(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{planTestHost()})), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}

	t.Run("the entry moves while the plan is being built", func(t *testing.T) {
		m, store, registry := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, planSeams{})
		m.cfg.planFacts = func(_ context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error) {
			edited := host
			edited.SSH = "m4.new.example"
			if err := registry.Update(edited); err != nil {
				return hubcore.HostPlanFacts{}, err
			}
			return planTestFacts(host), nil
		}
		_, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if data := wantStaleEntry(t, err); data.Binding != appwire.StaleEntryBindingGeneration {
			t.Fatalf("binding = %q, want %q", data.Binding, appwire.StaleEntryBindingGeneration)
		}
		if _, ok := store.OutstandingToken("m4"); ok {
			t.Fatal("a plan against a moved entry stored a token")
		}
	})

	t.Run("an operation on the host finishes while the plan is being built", func(t *testing.T) {
		m, store, registry := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, planSeams{})
		m.cfg.planFacts = func(_ context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error) {
			live, ok := registry.Get(host.Name)
			if !ok {
				return hubcore.HostPlanFacts{}, errors.New("host vanished")
			}
			outcome, err := store.Create(hostops.OperationCreateRequest{
				ClientOperationID: "client-1", Host: host.Name, Kind: hostops.KindDeploy,
				Pair:           hostops.OperationPair{Generation: live.Generation, IncarnationID: live.IncarnationID},
				BootID:         "test-boot",
				SequenceBefore: store.Sequence(),
			})
			if err != nil {
				return hubcore.HostPlanFacts{}, err
			}
			if _, err := store.Transition(outcome.Record.ID, hostops.StateComplete, func(r *hostops.Record) {
				r.Result = &hostops.Result{OK: true, Message: "probe-time completion"}
			}); err != nil {
				return hubcore.HostPlanFacts{}, err
			}
			return planTestFacts(host), nil
		}
		_, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if data := wantStaleEntry(t, err); data.Binding != appwire.StaleEntryBindingConcurrentTerminalOp {
			t.Fatalf("binding = %q, want %q", data.Binding, appwire.StaleEntryBindingConcurrentTerminalOp)
		}
		if _, ok := store.OutstandingToken("m4"); ok {
			t.Fatal("a plan after a concurrent terminal operation stored a token")
		}
	})
}

// TestHostPlanRefusesRemoteOriginAndUnknownNames directly pins the two
// refusals every host-management method owes: the origin guard and the unknown
// name.
func TestHostPlanRefusesRemoteOriginAndUnknownNames(t *testing.T) {
	m, _, _ := planTestManager(t, filepath.Join(t.TempDir(), "hub.toml"), []hostreg.Host{planTestHost()}, planSeams{})
	remote := withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)
	assertWireCode(t, errOf(m.Plan(remote, appwire.HostPlanParams{Name: "m4"})), appwire.CodeInvalidParams)
	assertWireCode(t, errOf(m.Plan(context.Background(), appwire.HostPlanParams{Name: "nope"})), appwire.CodeInvalidParams)
	assertWireCode(t, errOf(m.Plan(context.Background(), appwire.HostPlanParams{Name: "  "})), appwire.CodeInvalidParams)
}

// TestPlanNoTokenBuilderCoversTheSpecSet pins the builder against §10's closed
// reason set: every reason renders, the terminal flag is exactly the spec's four
// terminal arms, and a reason outside the set is refused rather than rendered
// with a wrong flag.
func TestPlanNoTokenBuilderCoversTheSpecSet(t *testing.T) {
	terminal := map[string]bool{
		appwire.HostPlanReasonControllerDirty:     true,
		appwire.HostPlanReasonTargetUnwritable:    true,
		appwire.HostPlanReasonTargetMissingPrereq: true,
		appwire.HostPlanReasonTargetUnitFindings:  true,
		appwire.HostPlanReasonUnattached:          false,
		appwire.HostPlanReasonRefreshFailed:       false,
		appwire.HostPlanReasonProbeFailed:         false,
		appwire.HostPlanReasonHandlerAbsent:       false,
		appwire.HostPlanReasonRemnantOpen:         false,
	}
	for reason, wantTerminal := range terminal {
		remnant := ""
		if reason == appwire.HostPlanReasonRemnantOpen {
			remnant = "remnant-1"
		}
		result, err := planNoToken(reason, "because", true, remnant)
		if err != nil {
			t.Fatalf("planNoToken(%q): %v", reason, err)
		}
		arm := planNoTokenReasonOf(t, result, reason, wantTerminal)
		if arm.RemnantID != remnant {
			t.Fatalf("the %q arm carries remnantId %q, want %q", reason, arm.RemnantID, remnant)
		}
	}
	if _, err := planNoToken("not-a-reason", "because", true, ""); err == nil {
		t.Fatal("planNoToken accepted a reason outside §10's set")
	}
	// §10's remnantId contract, both directions: present exactly on remnant-open,
	// refused anywhere else.
	if _, err := planNoToken(appwire.HostPlanReasonRemnantOpen, "because", true, ""); err == nil {
		t.Fatal("the remnant-open arm rendered without the remnant it names")
	}
	for reason := range terminal {
		if reason == appwire.HostPlanReasonRemnantOpen {
			continue
		}
		if _, err := planNoToken(reason, "because", true, "remnant-1"); err == nil {
			t.Fatalf("the %q arm accepted a remnantId §10 reserves for remnant-open", reason)
		}
	}
}

// TestHostRemoveRevokesOutstandingTokens pins §3's live-removal revocation: the
// successful removal path drops the host's outstanding confirmation token, so a
// removed name holds none and the value can never validate again.
func TestHostRemoveRevokesOutstandingTokens(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{planTestHost()})), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	m, store, registry := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, planSeams{})
	live, ok := registry.Get("m4")
	if !ok {
		t.Fatal("the configured host vanished from the registry")
	}
	minted, err := store.MintTokenIfQuiescent(hostops.MintRequest{
		Host:               live.Name,
		Generation:         live.Generation,
		IncarnationID:      live.IncarnationID,
		EntryHash:          testHubHash("entry"),
		HubTOMLFingerprint: testHubHash("toml"),
		FactsRevision:      testHubHash("facts"),
		FactsCapturedAt:    time.Now().UTC(),
		TargetPath:         live.EvenerPath,
		ControllerRevision: buildinfo.Version(),
		RunningVersion:     "v0.9.0",
		RunningHealthy:     true,
	}, store.Sequence())
	if err != nil {
		t.Fatalf("MintTokenIfQuiescent: %v", err)
	}
	if _, ok := store.OutstandingToken("m4"); !ok {
		t.Fatal("the mint stored no token")
	}
	if _, err := m.Remove(context.Background(), removeRequest(t, m, "m4")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, ok := store.OutstandingToken("m4"); ok {
		t.Fatal("the removal left the host's outstanding token behind")
	}
	if _, err := store.ValidateToken("m4", minted.Value); !errors.Is(err, hostops.ErrTokenMissing) {
		t.Fatalf("ValidateToken after removal = %v, want %v", err, hostops.ErrTokenMissing)
	}
}

// testHubHash renders a canonical digest for the fixtures that need the shape a
// real caller passes; the store never interprets these values.
func testHubHash(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// expiredTokenStoreJSON is a store file carrying one expired confirmation-token
// row — the deadline and the mark both long past — for the boot-reap test. It
// repeats the row schema package hostops pins in its own tests because the boot
// wiring is this package's; a schema change has to update both.
func expiredTokenStoreJSON() string {
	digest := strings.Repeat("a", 64)
	return `{"version":1,"sequence":0,"allocatorHighWaterMark":0,"records":[],` +
		`"boundaries":{},"wallClockHighWaterMark":"2026-01-01T00:00:00Z","tokens":[` +
		`{"host":"m4","value":"` + strings.Repeat("A", 32) + `","generation":7,` +
		`"incarnationId":"inc-m4","entryHash":"` + digest + `",` +
		`"hubTomlFingerprint":"` + digest + `","factsRevision":"` + digest + `",` +
		`"factsCapturedAt":"2026-01-01T00:00:00Z","targetPath":"/opt/evener/bin/evener",` +
		`"controllerRevision":"v1.2.3","runningVersion":"v1.1.0","runningHealthy":true,` +
		`"freshnessBoundSec":300,"mintedAt":"2026-01-01T00:00:00Z",` +
		`"expiresAt":"2026-01-01T00:05:00Z"}]}`
}

// TestHostPlanRefusesAnInvalidHubTOML pins the refusal for a selected hub.toml
// that does not validate: the entry fingerprint cannot be bound, and no retry
// clears a file the hub itself owns, so the plan refuses as an internal error
// rather than as a retryable no-token arm that would blame the host.
func TestHostPlanRefusesAnInvalidHubTOML(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte("[[hosts\nname = \"m4\"\n"), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	m, _, _ := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, planSeams{})
	err := errOf(m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"}))
	assertWireCode(t, err, appwire.CodeInternalError)
}

// TestOpenHostOpsStoreReapsExpiredTokens pins §3's boot reap at the wiring: the
// store the hub opens at startup drops an expired token row before it is served,
// so a restart never leaves a stale row for a later pass to trust.
func TestOpenHostOpsStoreReapsExpiredTokens(t *testing.T) {
	stateRoot := t.TempDir()
	path := hostops.StorePath(stateRoot)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(expiredTokenStoreJSON()), 0o600); err != nil {
		t.Fatalf("write store: %v", err)
	}
	var logged strings.Builder
	store, err := openHostOpsStore(stateRoot, &logged, hostops.RetentionPolicy{})
	if err != nil || store == nil {
		t.Fatalf("openHostOpsStore: store=%v err=%v (log: %s)", store, err, logged.String())
	}
	if _, ok := store.OutstandingToken("m4"); ok {
		t.Fatal("the boot reap left an expired token row behind")
	}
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

// TestHostPlanRefusesAMutationInFlight pins the fence this slice puts around the
// final re-checks and the mint: while a removal or edit holds the name, a plan
// refuses with the same transient conflict the other host mutations report, and
// mints nothing — so a removal can never have its revocation land between a
// plan's checks and its mint.
func TestHostPlanRefusesAMutationInFlight(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{planTestHost()})), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	m, store, _ := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, planSeams{})
	// The mark is what Remove sets for its teardown window; setting it directly
	// is the deterministic way to hold that window still for this assertion.
	m.cfg.mu.Lock()
	m.markMutating("m4")
	m.cfg.mu.Unlock()

	err := errOf(m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"}))
	assertWireCode(t, err, appwire.CodeConflict)
	if _, ok := store.OutstandingToken("m4"); ok {
		t.Fatal("a plan refused by an in-flight mutation stored a token")
	}

	// Once the mutation finishes the name is plannable again, so the fence is a
	// transient hold rather than a permanent refusal.
	m.cfg.mu.Lock()
	m.unmarkMutating("m4")
	m.cfg.mu.Unlock()
	result, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
	if err != nil || result.HostPlanPlanned == nil {
		t.Fatalf("Plan after the mutation finished = %+v/%v, want the planned arm", result, err)
	}
}

// TestHostPlanRefusesADetachDuringThePlan pins §6 step 2's attachment re-check
// from the fence: a host that drops its channel while the refresh and the probe
// run refuses the unattached arm and mints nothing, rather than minting with the
// attachment answer the plan started with.
func TestHostPlanRefusesADetachDuringThePlan(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{planTestHost()})), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	m, store, _ := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, planSeams{})
	m.cfg.planFacts = func(_ context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error) {
		// The channel drops mid-plan: the attached-only seam stops answering.
		m.cfg.clientIfAttached = nil
		return planTestFacts(host), nil
	}
	result, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	arm := planNoTokenReasonOf(t, result, appwire.HostPlanReasonUnattached, false)
	if arm.StaleFacts.Attached {
		t.Fatal("the unattached arm reported an attached host")
	}
	if _, ok := store.OutstandingToken("m4"); ok {
		t.Fatal("a plan whose host detached mid-flight stored a token")
	}
}

// probeEpochStoreJSON is a store file carrying one probe-epoch row — a crash
// between a plan's epoch persist and its mint — for the boot-reap test. It
// repeats the row schema package hostops pins in its own tests because the boot
// wiring is this package's; a schema change has to update both.
func probeEpochStoreJSON() string {
	return `{"version":1,"sequence":0,"allocatorHighWaterMark":0,"records":[],` +
		`"boundaries":{},"tokens":[],` +
		`"probeEpochs":[{"host":"m4","bootId":"boot-1","opSeq":3,"generation":7,` +
		`"incarnationId":"inc-m4","createdAt":"2026-09-27T12:00:00Z"}],` +
		`"probeEpochSeq":{"m4":3}}`
}

// TestOpenHostOpsStoreReapsProbeEpochs pins §7's boot disposition at the
// wiring: an epoch-only row is deleted silently before the store is served,
// and the per-host op sequence it advanced survives, so the next plan's epoch
// never reuses the abandoned epoch's sequence.
func TestOpenHostOpsStoreReapsProbeEpochs(t *testing.T) {
	stateRoot := t.TempDir()
	path := hostops.StorePath(stateRoot)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(probeEpochStoreJSON()), 0o600); err != nil {
		t.Fatalf("write store: %v", err)
	}
	var logged strings.Builder
	store, err := openHostOpsStore(stateRoot, &logged, hostops.RetentionPolicy{})
	if err != nil || store == nil {
		t.Fatalf("openHostOpsStore: store=%v err=%v (log: %s)", store, err, logged.String())
	}
	if _, ok := store.ProbeEpoch("m4"); ok {
		t.Fatal("the boot pass left a probe-epoch row behind")
	}
	next, err := store.PersistProbeEpoch(hostops.ProbeEpochRequest{
		Host: "m4", BootID: "boot-2", Generation: 7, IncarnationID: "inc-m4",
	})
	if err != nil {
		t.Fatalf("PersistProbeEpoch: %v", err)
	}
	if next.OpSeq <= 3 {
		t.Fatalf("the next epoch's opSeq = %d, want above the reaped epoch's 3", next.OpSeq)
	}
}

// TestHostPlanCarriesTheProbedProcessStartTimePrecisely pins the plan's
// runningProcessStartTime as the same-clock restart proof it feeds: the value
// the probe carried survives to the wire at RFC3339Nano precision, so a deploy
// comparing the pre- and post-restart instants can tell two incarnations
// started within one second apart.
func TestHostPlanCarriesTheProbedProcessStartTimePrecisely(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{planTestHost()})), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	start := time.Date(2026, 9, 27, 12, 0, 0, 123456789, time.UTC)
	seams := planSeams{
		probe: func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
			probe := planTestProbe()
			probe.ProcessStartTime = &start
			return probe, nil
		},
	}
	m, _, _ := planTestManager(t, configPath, []hostreg.Host{planTestHost()}, seams)
	result, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
	if err != nil || result.HostPlanPlanned == nil {
		t.Fatalf("Plan = %+v/%v, want the planned arm", result, err)
	}
	got := result.Plan.RunningProcessStartTime
	if got != "2026-09-27T12:00:00.123456789Z" {
		t.Fatalf("runningProcessStartTime = %q, want the nanosecond-precise RFC3339 form", got)
	}
	parsed, err := time.Parse(time.RFC3339, got)
	if err != nil {
		t.Fatalf("time.Parse(%q): %v", got, err)
	}
	if !parsed.Equal(start) {
		t.Fatalf("parsed runningProcessStartTime = %v, want %v", parsed, start)
	}
}

func TestHostPlanDriftDisabledAndHealDiagnostics(t *testing.T) {
	newPlanManager := func(t *testing.T, host hostreg.Host, seams planSeams) (*hubHostManager, *hostops.Store) {
		t.Helper()
		configPath := filepath.Join(t.TempDir(), "hub.toml")
		if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{host})), 0o600); err != nil {
			t.Fatalf("write hub.toml: %v", err)
		}
		m, store, _ := planTestManager(t, configPath, []hostreg.Host{host}, seams)
		return m, store
	}

	t.Run("deploy-disabled refuses early with terminal diagnostic", func(t *testing.T) {
		m, _ := newPlanManager(t, planTestHost(), planSeams{})
		m.cfg.deployDisabled = func() bool { return true }
		res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil {
			t.Fatalf("Plan = (%+v, %v), want no-token", res, err)
		}
		if res.StaleFacts.Reason != appwire.HostPlanReasonDeployDisabled || !res.Terminal {
			t.Fatalf("no-token = %+v, want terminal deploy-disabled", res.HostPlanNoToken)
		}
		if res.Diagnostic == nil || res.Diagnostic.Code != appwire.HostDiagnosticCodeDeployDisabled {
			t.Fatalf("diagnostic = %+v, want deploy-disabled", res.Diagnostic)
		}
	})

	t.Run("controller on-disk drift refuses own-executable push with restart-controller heal", func(t *testing.T) {
		m, _ := newPlanManager(t, planTestHost(), planSeams{})
		m.cfg.pushesOwnExecutable = func() bool { return true }
		m.cfg.controllerRestartPending = func() bool { return true }
		res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil {
			t.Fatalf("Plan = (%+v, %v), want no-token", res, err)
		}
		if res.StaleFacts.Reason != appwire.HostPlanReasonControllerRestartRequired || res.Terminal {
			t.Fatalf("no-token = %+v, want healable controller-restart-required", res.HostPlanNoToken)
		}
		if res.Diagnostic == nil || res.Diagnostic.Code != appwire.HostDiagnosticCodeControllerRestartRequired ||
			res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindRestartController {
			t.Fatalf("diagnostic = %+v, want controller-restart-required + restart-controller heal", res.Diagnostic)
		}

		// Explicit -deploy-binary (pushesOwnExecutable == false) is not blocked by controller disk drift.
		m.cfg.pushesOwnExecutable = func() bool { return false }
		okRes, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || okRes.HostPlanPlanned == nil {
			t.Fatalf("Plan(explicit source) = (%+v, %v), want planned", okRes, err)
		}
	})

	t.Run("explicit mismatched deploy source refuses cross-platform-no-source instead of published channel", func(t *testing.T) {
		m, _ := newPlanManager(t, planTestHost(), planSeams{})
		m.cfg.willPush = func(sshconn.Preflight) bool { return false }
		m.cfg.hasExplicitSource = func() bool { return true }
		res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil {
			t.Fatalf("Plan = (%+v, %v), want no-token", res, err)
		}
		if res.StaleFacts.Reason != appwire.HostPlanReasonCrossPlatformNoSource || !res.Terminal {
			t.Fatalf("no-token = %+v, want terminal cross-platform-no-source", res.HostPlanNoToken)
		}
		if res.Diagnostic == nil || res.Diagnostic.Code != appwire.HostDiagnosticCodeCrossPlatformNoSource {
			t.Fatalf("diagnostic = %+v, want cross-platform-no-source", res.Diagnostic)
		}
	})

	t.Run("detached host with retained old-remote-binary attach diagnostic refuses with upgrade-legacy-binary heal and zero dials", func(t *testing.T) {
		factsCalled := false
		host := planTestHost()
		m, _ := newPlanManager(t, host, planSeams{
			facts: func(context.Context, hostreg.Host) (hubcore.HostPlanFacts, error) {
				factsCalled = true
				return planTestFacts(host), nil
			},
		})
		m.cfg.clientIfAttached = func(string) (*appwire.Client, bool) { return nil, false }
		m.cfg.state.observe(sshconn.Event{
			Host: "m4",
			Kind: sshconn.EventFailed,
			Err:  fmt.Errorf("%w: unexpected arguments: endpoint", sshconn.ErrEndpointMigration),
		})
		res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil {
			t.Fatalf("Plan = (%+v, %v), want no-token", res, err)
		}
		if factsCalled {
			t.Fatal("Plan dialed facts for a detached host with a retained old-remote-binary diagnostic")
		}
		if res.StaleFacts.Reason != appwire.HostPlanReasonEndpointMigration || res.StaleFacts.Attached || res.Terminal {
			t.Fatalf("no-token = %+v, want detached healable endpoint-migration", res.HostPlanNoToken)
		}
		if res.Diagnostic == nil || res.Diagnostic.Code != appwire.HostDiagnosticCodeOldRemoteBinary ||
			res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindUpgradeLegacyBinary {
			t.Fatalf("diagnostic = %+v, want old-remote-binary + upgrade-legacy-binary", res.Diagnostic)
		}

		// Retiring that generation drops the stale pre-edit diagnostic.
		entry, _ := m.cfg.hosts.Get("m4")
		m.cfg.state.retire("m4", entry.Generation)
		afterEdit, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || afterEdit.HostPlanNoToken == nil || afterEdit.StaleFacts.Reason != appwire.HostPlanReasonUnattached {
			t.Fatalf("Plan(after retire) = (%+v, %v), want unattached", afterEdit, err)
		}
	})
}

func TestHostPlanTargetPathMismatchAndAdoption(t *testing.T) {
	newPlanManager := func(t *testing.T, host hostreg.Host, probe hubcore.HostRuntimeProbe, factsErr error, resolveFn func(context.Context, hostreg.Host, string) (string, error)) (*hubHostManager, *hostops.Store) {
		t.Helper()
		configPath := filepath.Join(t.TempDir(), "hub.toml")
		if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{host})), 0o600); err != nil {
			t.Fatalf("write hub.toml: %v", err)
		}
		seams := planSeams{
			probe: func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				return probe, nil
			},
		}
		if factsErr != nil {
			seams.facts = func(context.Context, hostreg.Host) (hubcore.HostPlanFacts, error) {
				return hubcore.HostPlanFacts{}, factsErr
			}
		}
		m, store, _ := planTestManager(t, configPath, []hostreg.Host{host}, seams)
		m.cfg.resolveRemotePath = resolveFn
		return m, store
	}

	t.Run("configured evener_path differing from running hub offers adopt-running-path", func(t *testing.T) {
		host := planTestHost()
		host.EvenerPath = "/opt/old/bin/evener"
		m, _ := newPlanManager(t, host, hubcore.HostRuntimeProbe{
			Version:            "v0.3.34",
			RunningHealthy:     true,
			LaunchPath:         "/Users/jesse/.local/bin/evener",
			ResolvedLaunchPath: "/Users/jesse/.local/share/evener/bin/evener",
			RestartSupported:   true,
		}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			switch p {
			case "/opt/old/bin/evener":
				return "/opt/old/share/evener/bin/evener", nil
			case "/Users/jesse/.local/bin/evener":
				return "/Users/jesse/.local/share/evener/bin/evener", nil
			default:
				return "", sshconn.ErrRemotePathMissing
			}
		})
		res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil {
			t.Fatalf("Plan = (%+v, %v), want no-token", res, err)
		}
		if res.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch || res.Terminal {
			t.Fatalf("no-token = %+v, want healable target-path-mismatch", res.HostPlanNoToken)
		}
		if res.Diagnostic == nil || res.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch ||
			res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindAdoptRunningPath ||
			res.Diagnostic.Heal.TargetPath != "/Users/jesse/.local/bin/evener" {
			t.Fatalf("diagnostic = %+v, want adopt-running-path /Users/jesse/.local/bin/evener", res.Diagnostic)
		}
	})

	t.Run("live-repointed configured symlink refuses deploy and recovers companion launcher or edit-host", func(t *testing.T) {
		const (
			configuredLink = "/Users/jesse/.local/bin/evener"
			installABack   = "/opt/install-a/share/evener/bin/evener"
			installALink   = "/opt/install-a/bin/evener"
			installBBack   = "/opt/install-b/share/evener/bin/evener"
		)
		for _, tc := range []struct {
			name           string
			hasInstallALnk bool
			wantHealKind   string
			wantTargetPath string
		}{
			{
				name:           "surviving companion launcher is offered for adoption",
				hasInstallALnk: true,
				wantHealKind:   appwire.HostHealKindAdoptRunningPath,
				wantTargetPath: installALink,
			},
			{
				name:           "bare managed backing path without companion launcher falls back to edit-host",
				hasInstallALnk: false,
				wantHealKind:   appwire.HostHealKindEditHost,
				wantTargetPath: "",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				host := planTestHost()
				host.EvenerPath = configuredLink
				m, _ := newPlanManager(t, host, hubcore.HostRuntimeProbe{
					Version:            "v0.3.34",
					RunningHealthy:     true,
					LaunchPath:         configuredLink,
					ResolvedLaunchPath: installABack, // Startup-captured backing executable
					RestartSupported:   true,
				}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
					switch p {
					case configuredLink:
						return installBBack, nil // Symlink repointed live to install-b
					case installABack:
						return installABack, nil
					case installALink:
						if tc.hasInstallALnk {
							return installABack, nil
						}
						return "", sshconn.ErrRemotePathMissing
					default:
						return "", sshconn.ErrRemotePathMissing
					}
				})
				m.cfg.willPush = func(sshconn.Preflight) bool { return false } // Cross-platform remote-installer
				m.cfg.planRunningExecutable = func(_ context.Context, _ hostreg.Host, _, _ string) (string, string, error) {
					if tc.hasInstallALnk {
						return installALink, installABack, nil
					}
					return installABack, installABack, nil
				}
				res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
				if err != nil || res.HostPlanNoToken == nil {
					t.Fatalf("Plan = (%+v, %v), want no-token", res, err)
				}
				if res.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch || res.Terminal {
					t.Fatalf("no-token = %+v, want healable target-path-mismatch", res.HostPlanNoToken)
				}
				if res.Diagnostic == nil || res.Diagnostic.Heal == nil ||
					res.Diagnostic.Heal.Kind != tc.wantHealKind || res.Diagnostic.Heal.TargetPath != tc.wantTargetPath {
					t.Fatalf("diagnostic = %+v, want heal (%q, %q)", res.Diagnostic, tc.wantHealKind, tc.wantTargetPath)
				}
			})
		}
	})

	t.Run("direct managed backing launch promotes verified companion bin/evener launcher or offers edit-host", func(t *testing.T) {
		const (
			backing = "/Users/jesse/.local/share/evener/bin/evener"
			link    = "/Users/jesse/.local/bin/evener"
		)
		for _, hasLauncher := range []bool{true, false} {
			name := "without companion launcher"
			if hasLauncher {
				name = "with verified companion launcher"
			}
			t.Run(name, func(t *testing.T) {
				host := planTestHost()
				host.EvenerPath = "/opt/other/bin/evener"
				m, _ := newPlanManager(t, host, hubcore.HostRuntimeProbe{
					Version:            "v0.3.34",
					RunningHealthy:     true,
					LaunchPath:         backing,
					ResolvedLaunchPath: backing,
					RestartSupported:   true,
				}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
					switch p {
					case "/opt/other/bin/evener":
						return "/opt/other/bin/evener", nil
					case backing:
						return backing, nil
					case link:
						if hasLauncher {
							return backing, nil
						}
						return "", sshconn.ErrRemotePathMissing
					default:
						return "", sshconn.ErrRemotePathMissing
					}
				})
				m.cfg.willPush = func(sshconn.Preflight) bool { return false }
				res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
				if err != nil || res.HostPlanNoToken == nil || res.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
					t.Fatalf("Plan = (%+v, %v), want target-path-mismatch", res, err)
				}
				if hasLauncher {
					if res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindAdoptRunningPath || res.Diagnostic.Heal.TargetPath != link {
						t.Fatalf("heal = %+v, want adopt-running-path %q", res.Diagnostic.Heal, link)
					}
				} else {
					if res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindEditHost {
						t.Fatalf("heal = %+v, want edit-host (must not adopt bare backing path)", res.Diagnostic.Heal)
					}
				}
			})
		}
	})

	t.Run("deleted running binary while configured path points elsewhere refuses with edit-host", func(t *testing.T) {
		host := planTestHost()
		host.EvenerPath = "/opt/new/bin/evener"
		m, _ := newPlanManager(t, host, hubcore.HostRuntimeProbe{
			Version:            "v0.3.34",
			RunningHealthy:     true,
			LaunchPath:         "/opt/deleted/evener",
			ResolvedLaunchPath: "/opt/deleted/evener",
			RestartSupported:   true,
		}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			if p == "/opt/new/bin/evener" {
				return "/opt/new/bin/evener", nil
			}
			return "", sshconn.ErrRemotePathMissing
		})
		res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil || res.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan = (%+v, %v), want target-path-mismatch", res, err)
		}
		if res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindEditHost {
			t.Fatalf("heal = %+v, want edit-host for deleted running binary", res.Diagnostic.Heal)
		}
	})

	t.Run("custom-named running binary refuses with edit-host instead of adopt-running-path", func(t *testing.T) {
		host := planTestHost()
		host.EvenerPath = "/opt/evener/bin/evener"
		m, _ := newPlanManager(t, host, hubcore.HostRuntimeProbe{
			Version:            "v0.3.34",
			RunningHealthy:     true,
			LaunchPath:         "/opt/custom/evener-hub",
			ResolvedLaunchPath: "/opt/custom/evener-hub",
			RestartSupported:   true,
		}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			return p, nil
		})
		res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil || res.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan = (%+v, %v), want target-path-mismatch", res, err)
		}
		if res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindEditHost {
			t.Fatalf("heal = %+v, want edit-host for custom basename", res.Diagnostic.Heal)
		}
	})

	t.Run("dangling configured evener_path causing ErrEndpointMigration probes live hub for path drift", func(t *testing.T) {
		host := planTestHost()
		host.EvenerPath = "/opt/dangling/evener"
		m, _ := newPlanManager(t, host, hubcore.HostRuntimeProbe{
			Version:            "v0.3.34",
			RunningHealthy:     true,
			LaunchPath:         "/Users/jesse/.local/bin/evener",
			ResolvedLaunchPath: "/Users/jesse/.local/share/evener/bin/evener",
			RestartSupported:   true,
		}, sshconn.ErrEndpointMigration, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			if p == "/Users/jesse/.local/bin/evener" {
				return "/Users/jesse/.local/share/evener/bin/evener", nil
			}
			return "", sshconn.ErrRemotePathMissing
		})
		res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil || res.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan(dangling symlink ErrEndpointMigration) = (%+v, %v), want target-path-mismatch", res, err)
		}
		if res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindAdoptRunningPath ||
			res.Diagnostic.Heal.TargetPath != "/Users/jesse/.local/bin/evener" {
			t.Fatalf("heal = %+v, want adopt-running-path /Users/jesse/.local/bin/evener", res.Diagnostic.Heal)
		}
	})

	t.Run("Day-1 older hub omitting LaunchPath uses planRunningExecutable for mismatch and unset target binding", func(t *testing.T) {
		host := planTestHost()
		host.EvenerPath = ""
		m, store := newPlanManager(t, host, hubcore.HostRuntimeProbe{
			Version:        "v0.3.34",
			RunningHealthy: true,
		}, nil, nil)
		m.cfg.planRunningExecutable = func(_ context.Context, _ hostreg.Host, _, _ string) (string, string, error) {
			return "/opt/custom/bin/evener", "/opt/custom/share/evener/bin/evener", nil
		}
		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || planned.HostPlanPlanned == nil {
			t.Fatalf("Plan(Day-1 unset evener_path) = (%+v, %v), want planned", planned, err)
		}
		if planned.Plan.TargetPath != "/opt/custom/bin/evener" {
			t.Fatalf("Plan.TargetPath = %q, want /opt/custom/bin/evener", planned.Plan.TargetPath)
		}
		tok, err := store.ValidateToken("m4", planned.Token)
		if err != nil {
			t.Fatalf("ValidateToken: %v", err)
		}
		if tok.RunningLaunchPath != "/opt/custom/bin/evener" {
			t.Fatalf("token.RunningLaunchPath = %q, want /opt/custom/bin/evener", tok.RunningLaunchPath)
		}
	})

	t.Run("intermediate remote without ResolvedLaunchPathPinned cross-checks repointed symlink via PID once; pinned matching remote skips PID", func(t *testing.T) {
		const (
			configuredLink = "/Users/jesse/.local/bin/evener"
			installABack   = "/opt/install-a/share/evener/bin/evener"
			installALink   = "/opt/install-a/bin/evener"
			installBBack   = "/opt/install-b/share/evener/bin/evener"
		)
		host := planTestHost()
		host.EvenerPath = configuredLink

		// Intermediate remote (before startup capture): live-evaluates EvalSymlinks(configuredLink)
		// at probe time and reports installBBack with ResolvedLaunchPathPinned=false.
		pidCalls := 0
		mOld, _ := newPlanManager(t, host, hubcore.HostRuntimeProbe{
			Version:                  "v0.3.35",
			RunningHealthy:           true,
			LaunchPath:               configuredLink,
			ResolvedLaunchPath:       installBBack,
			ResolvedLaunchPathPinned: false,
			RestartSupported:         true,
		}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			switch p {
			case configuredLink:
				return installBBack, nil
			case installALink, installABack:
				return installABack, nil
			default:
				return "", sshconn.ErrRemotePathMissing
			}
		})
		mOld.cfg.planRunningExecutable = func(_ context.Context, _ hostreg.Host, _, _ string) (string, string, error) {
			pidCalls++
			return installALink, installABack, nil
		}
		res, err := mOld.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil || res.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan(intermediate repointed symlink) = (%+v, %v), want target-path-mismatch", res, err)
		}
		if res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindAdoptRunningPath || res.Diagnostic.Heal.TargetPath != installALink {
			t.Fatalf("heal = %+v, want adopt-running-path %q", res.Diagnostic.Heal, installALink)
		}
		if pidCalls != 1 {
			t.Fatalf("planRunningExecutable calls = %d, want 1 (memoized per Plan)", pidCalls)
		}

		// Pinned modern remote whose startup-captured backing matches configuredLink makes zero PID calls.
		pinnedCalls := 0
		mNew, _ := newPlanManager(t, host, hubcore.HostRuntimeProbe{
			Version:                  "v0.3.36",
			RunningHealthy:           true,
			LaunchPath:               configuredLink,
			ResolvedLaunchPath:       installBBack,
			ResolvedLaunchPathPinned: true,
			RestartSupported:         true,
		}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			if p == configuredLink {
				return installBBack, nil
			}
			return "", sshconn.ErrRemotePathMissing
		})
		mNew.cfg.planRunningExecutable = func(_ context.Context, _ hostreg.Host, _, _ string) (string, string, error) {
			pinnedCalls++
			return configuredLink, installBBack, nil
		}
		okRes, err := mNew.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || okRes.HostPlanPlanned == nil {
			t.Fatalf("Plan(pinned matching remote) = (%+v, %v), want planned", okRes, err)
		}
		if pinnedCalls != 0 {
			t.Fatalf("planRunningExecutable calls on pinned matching remote = %d, want 0", pinnedCalls)
		}
	})

	t.Run("older hub omitting paths with deleted backing binary refuses drift with edit-host and excludes deleted path from unset target", func(t *testing.T) {
		const (
			deletedBacking  = "/opt/deleted/evener"
			otherConfigured = "/opt/other/bin/evener"
			otherBacking    = "/opt/other/share/evener/bin/evener"
		)
		// Configured evener_path points to a separate, intact installation while the
		// running Linux v0.3.34 hub's executable was deleted from disk.
		host := planTestHost()
		host.EvenerPath = otherConfigured
		mDrift, _ := newPlanManager(t, host, hubcore.HostRuntimeProbe{
			Version:        "v0.3.34",
			RunningHealthy: true,
		}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			if p == otherConfigured {
				return otherBacking, nil
			}
			return "", sshconn.ErrRemotePathMissing
		})
		mDrift.cfg.planRunningExecutable = func(_ context.Context, _ hostreg.Host, _, _ string) (string, string, error) {
			return "", deletedBacking, fmt.Errorf("%w: deleted", sshconn.ErrRemotePathMissing)
		}
		res, err := mDrift.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || res.HostPlanNoToken == nil || res.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan(v0.3.34 deleted binary + distinct evener_path) = (%+v, %v), want target-path-mismatch", res, err)
		}
		if res.Diagnostic == nil || res.Diagnostic.Heal == nil || res.Diagnostic.Heal.Kind != appwire.HostHealKindEditHost {
			t.Fatalf("heal = %+v, want edit-host (must not adopt deleted binary)", res.Diagnostic)
		}

		// When evener_path is unset, the deleted backing path must not become the
		// implicit deploy target or Token.RunningLaunchPath.
		unsetHost := planTestHost()
		unsetHost.EvenerPath = ""
		mUnset, storeUnset := newPlanManager(t, unsetHost, hubcore.HostRuntimeProbe{
			Version:        "v0.3.34",
			RunningHealthy: true,
		}, nil, func(_ context.Context, _ hostreg.Host, _ string) (string, error) {
			return "", sshconn.ErrRemotePathMissing
		})
		mUnset.cfg.planRunningExecutable = func(_ context.Context, _ hostreg.Host, _, _ string) (string, string, error) {
			return "", deletedBacking, fmt.Errorf("%w: deleted", sshconn.ErrRemotePathMissing)
		}
		planned, err := mUnset.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || planned.HostPlanPlanned == nil {
			t.Fatalf("Plan(v0.3.34 deleted binary + unset evener_path) = (%+v, %v), want planned", planned, err)
		}
		if planned.Plan.TargetPath == deletedBacking {
			t.Fatalf("Plan.TargetPath = %q, must not bind deleted backing path as implicit target", planned.Plan.TargetPath)
		}
		tok, err := storeUnset.ValidateToken("m4", planned.Token)
		if err != nil {
			t.Fatalf("ValidateToken: %v", err)
		}
		if tok.RunningLaunchPath != "" {
			t.Fatalf("token.RunningLaunchPath = %q, want empty for deleted backing path", tok.RunningLaunchPath)
		}
	})

	t.Run("older hub backing file replaced by symlink or Darwin versioned binary refuses drift with edit-host", func(t *testing.T) {
		const (
			origRegular      = "/opt/old/evener"
			otherTarget      = "/opt/install-b/evener"
			configuredLink   = "/Users/jesse/.local/bin/evener"
			versionedBacking = "/opt/evener/evener-v0.3.34"
		)
		// Linux v0.3.34 regular file replaced by a symlink pointing to another installation.
		linuxHost := planTestHost()
		linuxHost.EvenerPath = origRegular
		mLinux, _ := newPlanManager(t, linuxHost, hubcore.HostRuntimeProbe{
			Version:        "v0.3.34",
			RunningHealthy: true,
		}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			if p == origRegular {
				return otherTarget, nil
			}
			return "", sshconn.ErrRemotePathMissing
		})
		mLinux.cfg.planRunningExecutable = func(_ context.Context, _ hostreg.Host, _, _ string) (string, string, error) {
			return "", origRegular, fmt.Errorf("%w: replaced by symlink", sshconn.ErrRemotePathMissing)
		}
		linuxRes, err := mLinux.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || linuxRes.HostPlanNoToken == nil || linuxRes.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan(backing replaced by symlink) = (%+v, %v), want target-path-mismatch", linuxRes, err)
		}
		if linuxRes.Diagnostic == nil || linuxRes.Diagnostic.Heal == nil || linuxRes.Diagnostic.Heal.Kind != appwire.HostHealKindEditHost {
			t.Fatalf("heal(backing replaced by symlink) = %+v, want edit-host", linuxRes.Diagnostic)
		}

		// Darwin v0.3.34 versioned binary whose configured bin/evener symlink was repointed.
		darwinHost := planTestHost()
		darwinHost.EvenerPath = configuredLink
		mDarwin, _ := newPlanManager(t, darwinHost, hubcore.HostRuntimeProbe{
			Version:        "v0.3.34",
			RunningHealthy: true,
		}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			switch p {
			case configuredLink:
				return otherTarget, nil
			case versionedBacking:
				return versionedBacking, nil
			default:
				return "", sshconn.ErrRemotePathMissing
			}
		})
		mDarwin.cfg.planRunningExecutable = func(_ context.Context, _ hostreg.Host, _, _ string) (string, string, error) {
			return versionedBacking, versionedBacking, nil
		}
		darwinRes, err := mDarwin.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || darwinRes.HostPlanNoToken == nil || darwinRes.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan(darwin versioned binary) = (%+v, %v), want target-path-mismatch", darwinRes, err)
		}
		if darwinRes.Diagnostic == nil || darwinRes.Diagnostic.Heal == nil || darwinRes.Diagnostic.Heal.Kind != appwire.HostHealKindEditHost {
			t.Fatalf("heal(darwin versioned binary) = %+v, want edit-host (versioned basename is not adoptable)", darwinRes.Diagnostic)
		}

		// Pinned modern hub launched via configured symlink whose standalone
		// backing file /opt/a/evener was replaced by a symlink to /opt/b/evener:
		// must offer edit-host instead of adopting /opt/a/evener (which now
		// points to /opt/b/evener).
		const (
			standaloneBacking = "/opt/a/evener"
			otherInstall      = "/opt/b/evener"
		)
		pinnedHost := planTestHost()
		pinnedHost.EvenerPath = configuredLink
		mPinned, _ := newPlanManager(t, pinnedHost, hubcore.HostRuntimeProbe{
			Version:                  "v0.3.36",
			RunningHealthy:           true,
			LaunchPath:               configuredLink,
			ResolvedLaunchPath:       standaloneBacking,
			ResolvedLaunchPathPinned: true,
			RestartSupported:         true,
		}, nil, func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			switch p {
			case configuredLink, standaloneBacking:
				return otherInstall, nil
			default:
				return "", sshconn.ErrRemotePathMissing
			}
		})
		mPinned.cfg.planRunningExecutable = func(_ context.Context, _ hostreg.Host, _, _ string) (string, string, error) {
			return "", standaloneBacking, fmt.Errorf("%w: replaced by symlink", sshconn.ErrRemotePathMissing)
		}
		pinnedRes, err := mPinned.Plan(context.Background(), appwire.HostPlanParams{Name: "m4"})
		if err != nil || pinnedRes.HostPlanNoToken == nil || pinnedRes.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan(pinned standalone backing replaced by symlink) = (%+v, %v), want target-path-mismatch", pinnedRes, err)
		}
		if pinnedRes.Diagnostic == nil || pinnedRes.Diagnostic.Heal == nil || pinnedRes.Diagnostic.Heal.Kind != appwire.HostHealKindEditHost {
			t.Fatalf("heal(pinned standalone backing replaced by symlink) = %+v, want edit-host (must not adopt %q that now resolves to %q)", pinnedRes.Diagnostic, standaloneBacking, otherInstall)
		}
	})
}
