package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpdiag/diagfixture"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func TestHarnessEntryCarriesResolutionFacts(t *testing.T) {
	entry := harnessEntry(acpprofile.InventoryEntry{
		ID: "codex", BuiltIn: true,
		Connector: "/state/harnesses/codex/bin/codex-acp", ConnectorVersion: "2.12.1",
		Agent: "codex", AgentPath: "/usr/local/bin/codex", AgentSource: "path",
		ConfiguredCommand: "/opt/agents/bin/codex-acp",
		Missing:           &acpprofile.MissingFact{Program: "node", Install: "https://nodejs.org/"},
		Leftover:          true,
		Shadowed:          []acpprofile.Candidate{{Program: "codex", Path: "/opt/homebrew/bin/codex", State: acpprofile.CandidateShadowed}, {Program: "node", Path: "/usr/bin/node", State: acpprofile.CandidateNotExecutable}},
	})
	if entry.Connector != "/state/harnesses/codex/bin/codex-acp" || entry.ConnectorVersion != "2.12.1" {
		t.Fatalf("connector facts: %+v", entry)
	}
	if entry.Agent != "codex" || entry.AgentPath != "/usr/local/bin/codex" || entry.AgentSource != "path" {
		t.Fatalf("agent facts: %+v", entry)
	}
	if entry.ConfiguredCommand != "/opt/agents/bin/codex-acp" {
		t.Fatalf("configured command: %+v", entry)
	}
	if entry.Missing == nil || entry.Missing.Program != "node" || entry.Missing.Install != "https://nodejs.org/" {
		t.Fatalf("missing fact: %+v", entry.Missing)
	}
	if !entry.Leftover {
		t.Fatalf("leftover fact: %+v", entry)
	}
	want := []appwire.HarnessCandidate{{Program: "codex", Path: "/opt/homebrew/bin/codex", State: "shadowed"}, {Program: "node", Path: "/usr/bin/node", State: "not_executable"}}
	if !slices.Equal(entry.Shadowed, want) {
		t.Fatalf("shadowed copies: %+v", entry.Shadowed)
	}
	if bare := harnessEntry(acpprofile.InventoryEntry{ID: "codex"}); bare.Shadowed != nil {
		t.Fatalf("no shadowed copies must stay nil: %+v", bare.Shadowed)
	}
}

func TestHarnessInstallGatesOnTheConnector(t *testing.T) {
	supported := &appwire.HarnessRecipe{Supported: true}
	entry := func(mutate func(*appwire.HarnessEntry)) appwire.HarnessEntry {
		e := appwire.HarnessEntry{ID: "codex", BuiltIn: true, Recipe: supported}
		mutate(&e)
		return e
	}
	for _, tc := range []struct {
		name string
		got  appwire.HarnessEntry
		want bool
	}{
		{"connector missing, agent present", entry(func(e *appwire.HarnessEntry) { e.Agent, e.AgentPath = "codex", "/usr/bin/codex" }), true},
		{"connector missing, agent missing", entry(func(e *appwire.HarnessEntry) {
			e.Missing = &appwire.HarnessMissing{Program: "codex"}
		}), true},
		{"connector present, agent missing", entry(func(e *appwire.HarnessEntry) {
			e.Connector = "/state/harnesses/codex/bin/codex-acp"
			e.Missing = &appwire.HarnessMissing{Program: "codex"}
		}), false},
		{"connector present, launchable", entry(func(e *appwire.HarnessEntry) {
			e.Connector, e.Installed = "/state/harnesses/codex/bin/codex-acp", true
		}), false},
		{"manual", entry(func(e *appwire.HarnessEntry) { e.Manual = true }), false},
		{"no connector recipe", entry(func(e *appwire.HarnessEntry) { e.Recipe = nil }), false},
		{"unsupported recipe", entry(func(e *appwire.HarnessEntry) { e.Recipe = &appwire.HarnessRecipe{} }), false},
		{"repair required", entry(func(e *appwire.HarnessEntry) { e.RepairRequired = true }), false},
	} {
		if got := harnessActionAllowed(tc.got, "install"); got != tc.want {
			t.Errorf("%s: install allowed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHarnessNativeRecipeEnablesAndChecksFromPath(t *testing.T) {
	dir := acpTestHost(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	body := fmt.Sprintf("#!/bin/sh\nexport PROBE_TRACE=%q\nexec %q -test.run=^TestHarnessProbePeer$ -- harness-probe-peer\n", filepath.Join(dir, "trace"), exe)
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	h := new(harnessAdmin)
	h.cfg.LaunchConfigRoot = t.TempDir()
	row := harnessRow(t, h, "opencode")
	if e := row(); !e.Installed || e.Connector != "" || e.Leftover || e.Recipe != nil {
		t.Fatalf("native inventory = %+v", e)
	}
	op := func(action string) appwire.HarnessOperation {
		t.Helper()
		result, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "opencode", Action: action})
		if err != nil {
			t.Fatal(err)
		}
		testwait.Until(t, action+" completion", func() bool {
			e := row().Operation
			return e != nil && e.ID == result.Operation.ID && (e.Stage == "complete" || e.Stage == "failed")
		})
		return *row().Operation
	}
	if op := op("enable"); op.Stage != "complete" || !row().Registered {
		t.Fatalf("native enable = %+v", op)
	}
	if op := op("check"); op.Stage != "complete" || row().Connection != "opened" {
		t.Fatalf("native check = %+v", op)
	}
}

func TestHarnessRemoveRequiresManagedFiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry appwire.HarnessEntry
		want  bool
	}{
		{"connector present", appwire.HarnessEntry{ID: "codex", BuiltIn: true, Connector: "/state/harnesses/codex/bin/codex-acp"}, true},
		{"damaged connector install", appwire.HarnessEntry{ID: "codex", BuiltIn: true, LaunchBlocked: true}, true},
		{"damaged publication without a connector", appwire.HarnessEntry{ID: "codex", BuiltIn: true, RepairRequired: true}, true},
		{"pre-upgrade leftover", appwire.HarnessEntry{ID: "opencode", BuiltIn: true, Leftover: true}, true},
		{"nothing managed", appwire.HarnessEntry{ID: "opencode", BuiltIn: true}, false},
		{"manual", appwire.HarnessEntry{ID: "mine", Manual: true, Connector: "/bin/sh"}, false},
	} {
		if got := harnessActionAllowed(tc.entry, "remove"); got != tc.want {
			t.Errorf("%s: remove allowed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHarnessRemoveDeletesOnlyItsManagedDirectory(t *testing.T) {
	h, bin, row := managedCodex(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(bin)))
	sibling := filepath.Join(root, "harnesses", "sibling")
	if err := os.MkdirAll(sibling, 0700); err != nil {
		t.Fatal(err)
	}
	// A check result describes the publication that removal deletes.
	h.mu.Lock()
	h.checks = map[string]harnessCheck{"codex": {opID: "stale", profile: "stale", result: "opened", agentVersion: "9.9.9"}}
	h.mu.Unlock()
	result, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "remove"})
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "remove completion", func() bool {
		h.mu.Lock()
		op, ok := h.operations["codex"]
		h.mu.Unlock()
		return ok && op.ID == result.Operation.ID && (op.Stage == "complete" || op.Stage == "failed")
	})
	// Removal retires the cached publication state: a check result describes
	// the directory that is now gone.
	h.mu.Lock()
	op := h.operations["codex"]
	_, checked := h.checks["codex"]
	_, inspected := h.inspections["codex"]
	h.mu.Unlock()
	if op.Stage != "complete" {
		t.Fatalf("remove operation = %+v", op)
	}
	if checked || inspected {
		t.Fatalf("removal kept cached publication state: check=%v inspection=%v", checked, inspected)
	}
	if _, err := os.Stat(filepath.Join(root, "harnesses", "codex")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed directory survived: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("remove touched a sibling: %v", err)
	}
	if e := row(); !e.Registered || e.Installed || e.Connector != "" {
		t.Fatalf("row after remove = %+v", e)
	}
	registry, err := os.ReadFile(filepath.Join(root, "acp-harnesses-managed.toml"))
	if err != nil || !strings.Contains(string(registry), "codex") {
		t.Fatalf("enabled state did not survive: %q, %v", registry, err)
	}
}

// A native harness has no connector, but a managed directory left by a
// pre-upgrade bundle is still a leftover the operator can clear: Remove is
// filesystem work and must not need a connector catalog.
func TestHarnessRemoveClearsANativeLeftover(t *testing.T) {
	acpTestHost(t)
	t.Setenv("PATH", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	published := filepath.Join(root, "harnesses", "opencode")
	if err := os.MkdirAll(filepath.Join(published, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(published, "bin", "opencode"), []byte("pre-upgrade"), 0700); err != nil {
		t.Fatal(err)
	}
	h := new(harnessAdmin)
	h.cfg.LaunchConfigRoot = t.TempDir()
	row := harnessRow(t, h, "opencode")
	if e := row(); !e.Leftover || e.Connector != "" {
		t.Fatalf("native leftover inventory = %+v", e)
	}
	result, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "opencode", Action: "remove"})
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "native leftover removal", func() bool {
		e := row().Operation
		return e != nil && e.ID == result.Operation.ID && (e.Stage == "complete" || e.Stage == "failed")
	})
	if op := row().Operation; op == nil || op.Stage != "complete" {
		t.Fatalf("remove operation = %+v", op)
	}
	if _, err := os.Stat(published); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("leftover directory survived removal: %v", err)
	}
}

func TestHarnessRemoveRefusesWhileTheHarnessRuns(t *testing.T) {
	h, bin, _ := managedCodex(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(bin)))
	stateDir, sessionID := t.TempDir(), "live-codex"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: sessionID, ACPHarness: "codex"}); err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID: os.Getpid(), Protocol: appwire.ProtocolVersion, SourceID: "local",
		ThreadID: sessionID, SessionID: sessionID, StateDir: stateDir, WorkingDir: t.TempDir(),
	})
	roster := hubcore.NewRoster(runDir, fakeProber{sessionID: sessionID, status: appwire.ThreadStatusActive})
	roster.Refresh()
	h.cfg.Roster = roster
	_, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "remove"})
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeConflict {
		t.Fatalf("remove under a live session = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "harnesses", "codex")); statErr != nil {
		t.Fatalf("remove deleted a running installation: %v", statErr)
	}
}

func TestHarnessRemoveRefusesWhileAnotherOperationRuns(t *testing.T) {
	h, bin, _ := managedCodex(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(bin)))
	h.mu.Lock()
	h.operations = map[string]appwire.HarnessOperation{"codex": {ID: "running", Action: "install", Stage: "installing"}}
	h.mu.Unlock()
	_, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "remove"})
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeConflict {
		t.Fatalf("remove beside a running operation = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "harnesses", "codex")); statErr != nil {
		t.Fatalf("remove raced a running operation: %v", statErr)
	}
}

func TestHarnessFailedInstallReceipt(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	deny := installDenyTransport(t)
	h := harnessAdmin{operations: map[string]appwire.HarnessOperation{}}
	h.run(root, appwire.HarnessEntry{ID: "codex"}, appwire.HarnessOperation{Action: "install"})
	if len(deny.Attempts()) != 1 {
		t.Fatalf("download attempts: %v", deny.Attempts())
	}
	b, err := json.Marshal(h.operations["codex"])
	if err != nil {
		t.Fatal(err)
	}
	var op map[string]string
	if err := json.Unmarshal(b, &op); err != nil {
		t.Fatal(err)
	}
	if op["failedStage"] != "installing" || op["failureReason"] != "download" {
		t.Fatalf("receipt: %s", b)
	}
}

func TestHarnessAdminSettingsReconnect(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	bin := stageOperatorPATH(t, "codex", "node")
	marker := filepath.Join(bin, "executed")
	stageManagedConnector(t, root, "codex", "codex-acp", "eb0823ed12856193624dd1aeaf293f4fe63d4d44ef82666a35a4567923986cce", []byte("#!/bin/sh\n: >"+marker+"\n"))
	host := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{LocalHostName: "selected-host"}))
	defer host.Close()
	client := dialHubRPCInitialized(t, host)
	type row struct {
		ID                            string
		Manual, Installed, Registered bool
		Inspecting, RepairRequired    bool
		Operation                     *struct{ ID, Stage string }
	}
	list := func() map[string]row {
		t.Helper()
		var raw json.RawMessage
		if err := client.Request(t.Context(), "evener/harness/list", appwire.EmptyParams{}, &raw); err != nil {
			t.Fatal(err)
		}
		var result struct {
			Host, Account string
			Entries       []row
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		if result.Host != "selected-host" || result.Account == "" || strings.Contains(string(raw), "OWNER_OUTPUT") {
			t.Fatalf("unsafe or unbound inventory: %s", raw)
		}
		rows := map[string]row{}
		for _, r := range result.Entries {
			rows[r.ID] = r
		}
		return rows
	}
	rows := list()
	if len(rows) != 6 || !rows["fixture"].Manual || !rows["fixture"].Registered || !rows["codex"].Installed || rows["codex"].Registered {
		t.Fatalf("wrong inventory: %+v", rows)
	}
	// Inspection runs before an enable, so wait for the first pass to settle
	// instead of racing it: the hub correctly refuses Enable while the row is
	// still being verified.
	testwait.Until(t, "initial inspection", func() bool {
		r := list()["codex"]
		return r.Installed && !r.Inspecting && !r.RepairRequired
	})
	for _, action := range []string{"enable", "disable"} {
		var result struct{ Operation struct{ ID, Action string } }
		if err := client.Request(t.Context(), "evener/harness/action", map[string]string{"id": "codex", "action": action}, &result); err != nil {
			t.Fatal(err)
		}
		if result.Operation.ID == "" || result.Operation.Action != action {
			t.Fatalf("no operation: %+v", result)
		}
		client.Close()
		client = dialHubRPCInitialized(t, host)
		testwait.Until(t, "operation receipt after reconnect", func() bool {
			r := list()["codex"]
			return r.Operation != nil && r.Operation.ID == result.Operation.ID && r.Operation.Stage == "complete" && r.Registered == (action == "enable")
		})
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("inventory or registry edit launched executable: %v", err)
	}
	for _, a := range []map[string]string{{"id": "fixture", "action": "install"}, {"id": "fixture", "action": "disable"}, {"id": "../bad", "action": "install"}, {"id": "codex", "action": "install"}, {"id": "codex", "action": "upgrade"}} {
		if err := client.Request(t.Context(), "evener/harness/action", a, nil); err == nil {
			t.Fatalf("accepted %v", a)
		}
	}
}

func TestHarnessCheckCachesAgentVersion(t *testing.T) {
	h, _, row := managedCodex(t)
	agent := filepath.Join(os.Getenv("PATH"), "codex")
	check := func(version, body string) {
		t.Helper()
		if err := os.WriteFile(agent, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		result, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "check"})
		if err != nil {
			t.Fatal(err)
		}
		testwait.Until(t, "check completion", func() bool {
			e := row()
			return e.Operation != nil && e.Operation.ID == result.Operation.ID && e.Operation.Stage == "complete"
		})
		if e := row(); e.AgentVersion != version {
			t.Fatalf("cached agent version = %+v", e)
		}
	}
	check("9.9.9", "#!/bin/sh\necho 9.9.9\n")
	check("1.2.3", "#!/bin/sh\necho 1.2.3\n")
	check("", "#!/bin/sh\nexit 1\n")
}

// A check that finds the harness signed out reuses the version its diagnostic
// already probed, so the agent runs once, not twice.
func TestHarnessCheckLoginRequiredProbesVersionOnce(t *testing.T) {
	h, _, row := managedCodex(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "probe-mode"), []byte("login"), 0600); err != nil {
		t.Fatal(err)
	}
	count := filepath.Join(t.TempDir(), "version-probes")
	agent := filepath.Join(os.Getenv("PATH"), "codex")
	script := fmt.Sprintf("#!/bin/sh\necho x >> %q\necho 4.5.6\n", count)
	if err := os.WriteFile(agent, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	result, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "check"})
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "check completion", func() bool {
		e := row()
		return e.Operation != nil && e.Operation.ID == result.Operation.ID && e.Operation.Stage == "failed"
	})
	if e := row(); e.AgentVersion != "4.5.6" {
		t.Fatalf("cached agent version = %q", e.AgentVersion)
	}
	probes, err := os.ReadFile(count)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(probes), "\n"); n != 1 {
		t.Fatalf("version probed %d times, want 1", n)
	}
}

func TestHarnessCheckInvalidatesAfterProfileChange(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	h := new(harnessAdmin)
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte("[[harness]]\nid='fixture'\ncommand='/usr/bin/true'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "fixture", Action: "check"})
	if err != nil {
		t.Fatal(err)
	}
	row := func() appwire.HarnessEntry {
		t.Helper()
		inv, err := h.list(t.Context(), appwire.EmptyParams{})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range inv.Entries {
			if e.ID == "fixture" {
				return e
			}
		}
		t.Fatal("missing custom fixture")
		return appwire.HarnessEntry{}
	}
	testwait.Until(t, "connection refusal", func() bool {
		e := row()
		return e.Connection == "failed" && e.Operation != nil && e.Operation.Stage == "failed" && e.Operation.ID == res.Operation.ID
	})
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte("[[harness]]\nid='fixture'\ncommand='/usr/bin/false'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if e := row(); e.Connection != "" || e.Operation != nil {
		t.Fatalf("superseded profile retained old check: %+v", e)
	}
}

// runHarnessAction runs action for id and waits for the operation to finish.
func runHarnessAction(t *testing.T, h *harnessAdmin, row func() appwire.HarnessEntry, id, action string) appwire.HarnessOperation {
	t.Helper()
	result, err := h.action(t.Context(), appwire.HarnessActionParams{ID: id, Action: action})
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, action+" completion", func() bool {
		e := row()
		return e.Operation != nil && e.Operation.ID == result.Operation.ID && (e.Operation.Stage == "complete" || e.Operation.Stage == "failed")
	})
	return *row().Operation
}

func TestHarnessCheckFailureRecordsHistory(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	const marker = "CHECK-STDERR-MARKER-5c1e"
	script := filepath.Join(t.TempDir(), "harness")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho "+marker+" >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(fmt.Sprintf("[[harness]]\nid='fixture'\ncommand=%q\n", script)), 0600); err != nil {
		t.Fatal(err)
	}
	logs := new(logCapture)
	h := &harnessAdmin{cfg: hubcore.WebConfig{Log: logs.logger()}}
	row := harnessRow(t, h, "fixture")
	if op := runHarnessAction(t, h, row, "fixture", "check"); op.Stage != "failed" {
		t.Fatalf("check = %+v", op)
	}
	d, found, err := acpdiag.Load(root, "fixture")
	if err != nil || !found {
		t.Fatalf("Load = %v, %v", found, err)
	}
	if d.Launcher != acpdiag.LauncherCheck || d.Class == "" || d.Step == "" {
		t.Fatalf("recorded diagnostic = %+v", d)
	}
	if logs.len() != 1 {
		t.Fatalf("hub log lines = %+v", logs.all())
	}
	if line := fmt.Sprint(logs.all()[0]); strings.Contains(line, marker) {
		t.Fatalf("harness output reached the hub log: %s", line)
	}
}

func TestHarnessCheckSuccessClearsHistory(t *testing.T) {
	h, _, row := managedCodex(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := acpdiag.Record(root, acpdiag.Diagnostic{ID: "codex", Class: acpdiag.ClassExited}); err != nil {
		t.Fatal(err)
	}
	if op := runHarnessAction(t, h, row, "codex", "check"); op.Stage != "complete" {
		t.Fatalf("check = %+v", op)
	}
	if _, found, err := acpdiag.Load(root, "codex"); err != nil || found {
		t.Fatalf("Load after a successful check = %v, %v", found, err)
	}
}

func TestHarnessDisableAndRemoveClearTheLatestFailure(t *testing.T) {
	for _, action := range []string{"disable", "remove"} {
		t.Run(action, func(t *testing.T) {
			h, _, row := managedCodex(t)
			root, err := userdirs.DefaultStateRoot()
			if err != nil {
				t.Fatal(err)
			}
			if err := acpdiag.Record(root, acpdiag.Diagnostic{ID: "codex", Class: acpdiag.ClassExited}); err != nil {
				t.Fatal(err)
			}
			if op := runHarnessAction(t, h, row, "codex", action); op.Stage != "complete" {
				t.Fatalf("%s = %+v", action, op)
			}
			if _, found, err := acpdiag.Load(root, "codex"); err != nil || found {
				t.Fatalf("Load after %s = %v, %v", action, found, err)
			}
		})
	}
}

// A removal that fails leaves the harness in place, so its latest failure
// stays.
func TestHarnessFailedRemoveKeepsTheLatestFailure(t *testing.T) {
	h, _, row := managedCodex(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := acpdiag.Record(root, acpdiag.Diagnostic{ID: "codex", Class: acpdiag.ClassExited}); err != nil {
		t.Fatal(err)
	}
	testperm.RequireUnwritableDirEnforced(t)
	harnesses := filepath.Join(root, "harnesses")
	if err := os.Chmod(harnesses, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(harnesses, 0o700) })
	if op := runHarnessAction(t, h, row, "codex", "remove"); op.Stage != "failed" {
		t.Fatalf("remove = %+v", op)
	}
	if _, found, err := acpdiag.Load(root, "codex"); err != nil || !found {
		t.Fatalf("Load after a failed remove = %v, %v", found, err)
	}
}

// A profile that does not resolve has no harness to probe, so a Check attempt
// leaves the history alone.
func TestHarnessCheckLookupFailureRecordsNothing(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses-managed.toml"), []byte("enabled = [\"pi\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h := new(harnessAdmin)
	row := harnessRow(t, h, "pi")
	if e := row(); !e.Registered || e.Installed {
		t.Fatalf("fixture row = %+v", e)
	}
	// Admission may refuse the action outright; if it starts, it must fail.
	if result, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "pi", Action: "check"}); err == nil {
		testwait.Until(t, "check completion", func() bool {
			e := row()
			return e.Operation != nil && e.Operation.ID == result.Operation.ID && e.Operation.Stage == "failed"
		})
	}
	if _, found, err := acpdiag.Load(root, "pi"); err != nil || found {
		t.Fatalf("Load after a lookup failure = %v, %v", found, err)
	}
}

// An install publishes the connector and stops there: it does not register the
// harness, because the operator's agent and runtime may still be missing.
func TestHarnessInstallPublishesWithoutEnabling(t *testing.T) {
	acpTestHost(t)
	// Neither the agent nor the Node runtime is on PATH.
	t.Setenv("PATH", t.TempDir())
	orig := installHarness
	installHarness = func(_ context.Context, stateDir, id string) error {
		stageManagedConnector(t, stateDir, id, "codex-acp", "eb0823ed12856193624dd1aeaf293f4fe63d4d44ef82666a35a4567923986cce", []byte("#!/bin/sh\nexit 0\n"))
		return nil
	}
	t.Cleanup(func() { installHarness = orig })
	h := new(harnessAdmin)
	h.cfg.LaunchConfigRoot = t.TempDir()
	row := harnessRow(t, h, "codex")
	result, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "install"})
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "install completion", func() bool {
		e := row()
		return e.Operation != nil && e.Operation.ID == result.Operation.ID && (e.Operation.Stage == "complete" || e.Operation.Stage == "failed")
	})
	if op := row().Operation; op == nil || op.Stage != "complete" {
		t.Fatalf("install operation = %+v", op)
	}
	if e := row(); e.Connector == "" || e.Registered {
		t.Fatalf("row after install = %+v", e)
	}
}

// A retained record outlives its daemon; there is no process left to close, so
// it must not hold the managed directory for the retention window.
func TestHarnessRemoveIgnoresACrashedRecord(t *testing.T) {
	h, bin, _ := managedCodex(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(bin)))
	stateDir, sessionID := t.TempDir(), "crashed-codex"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: sessionID, ACPHarness: "codex"}); err != nil {
		t.Fatal(err)
	}
	h.cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		PID: os.Getpid(), StateDir: stateDir, SessionID: sessionID, Crashed: true,
	})
	result, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "remove"})
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "remove completion", func() bool {
		e := rowOperation(h, "codex")
		return e != nil && e.ID == result.Operation.ID && (e.Stage == "complete" || e.Stage == "failed")
	})
	if op := rowOperation(h, "codex"); op == nil || op.Stage != "complete" {
		t.Fatalf("remove operation = %+v", op)
	}
	if _, err := os.Stat(filepath.Join(root, "harnesses", "codex")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a crashed record blocked removal: %v", err)
	}
}

// A claim the hub cannot identify is still a process that may be running this
// harness: removal must count it as live rather than delete underneath it.
func TestHarnessRemoveTreatsAnUnconfirmedOwnerAsLive(t *testing.T) {
	h, bin, _ := managedCodex(t)
	root := filepath.Dir(filepath.Dir(filepath.Dir(bin)))
	stateDir, sessionID := t.TempDir(), "unconfirmed-codex"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: sessionID, ACPHarness: "codex"}); err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID: os.Getpid(), Protocol: appwire.ProtocolVersion, SourceID: "local",
		ThreadID: sessionID, SessionID: sessionID, StateDir: stateDir, WorkingDir: t.TempDir(),
	})
	roster := hubcore.NewRoster(runDir, fakeProber{shouldFail: true})
	roster.SetProcessIdentity(func(rendezvous.Entry) hubcore.ProcessIdentity { return hubcore.ProcessIdentityUnknown })
	roster.Refresh()
	if len(roster.Snapshot().Unconfirmed) == 0 {
		t.Fatalf("fixture is not unconfirmed: %+v", roster.Snapshot())
	}
	h.cfg.Roster = roster
	_, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "remove"})
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeConflict {
		t.Fatalf("remove under an unconfirmed owner = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "harnesses", "codex")); statErr != nil {
		t.Fatalf("remove deleted a possibly running installation: %v", statErr)
	}
}

// rowOperation reads the receipt the inventory publishes for id.
func rowOperation(h *harnessAdmin, id string) *appwire.HarnessOperation {
	result, err := h.list(context.Background(), appwire.EmptyParams{})
	if err != nil {
		return nil
	}
	for _, e := range result.Entries {
		if e.ID == id {
			return e.Operation
		}
	}
	return nil
}

// An operation rewrites the tree it owns; a scan started inside that window
// would record the intermediate state as damage.
func TestHarnessRecoveryWaitsForAnActiveOperation(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "harnesses", "codex", "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		h := new(harnessAdmin)
		h.operations = map[string]appwire.HarnessOperation{"codex": {ID: "op", Action: "remove", Stage: "removing"}}
		row := harnessRow(t, h, "codex")
		time.Sleep(10 * time.Second)
		row()
		synctest.Wait()
		h.mu.Lock()
		i := h.inspections["codex"]
		h.mu.Unlock()
		if i == nil || !i.pending {
			t.Fatalf("recovery verified a tree under an active operation")
		}
	})
}

func harnessListRows(t *testing.T, h *harnessAdmin) map[string]appwire.HarnessEntry {
	t.Helper()
	result, err := h.list(t.Context(), appwire.EmptyParams{})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]appwire.HarnessEntry{}
	for _, e := range result.Entries {
		rows[e.ID] = e
	}
	return rows
}

func TestHarnessListCarriesTheLatestFailureSummary(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := acpdiag.Record(root, diagfixture.Recorded(t, "fixture")); err != nil {
		t.Fatal(err)
	}
	rows := harnessListRows(t, new(harnessAdmin))
	row := rows["fixture"]
	f := row.LastFailure
	if f == nil {
		t.Fatal("fixture row has no LastFailure")
	}
	if f.Class != "harness_error" || f.Headline == "" {
		t.Fatalf("LastFailure = %+v", f)
	}
	if f.Path != "" || f.Account != "" || f.Stderr != "" || f.Error != "" || f.Peer != nil || f.DeclaredEnv != nil {
		t.Fatalf("LastFailure carries detail: %+v", f)
	}
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range diagfixture.Markers {
		if strings.Contains(string(data), m) {
			t.Errorf("row carries marker %q", m)
		}
	}
	if rows["opencode"].LastFailure != nil {
		t.Fatal("opencode row carries another harness's failure")
	}
}

func TestHarnessListOmitsUnreadableRecord(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "harness-diagnostics")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.json"), []byte(`{"id":"fixture","stderr":"RECORD-MARKER`), 0600); err != nil {
		t.Fatal(err)
	}
	rows := harnessListRows(t, new(harnessAdmin))
	if _, ok := rows["fixture"]; !ok {
		t.Fatal("fixture row missing")
	}
	if rows["fixture"].LastFailure != nil {
		t.Fatal("unreadable record produced a LastFailure")
	}
	if _, ok := rows["opencode"]; !ok {
		t.Fatal("other rows were not listed")
	}
}

func TestHarnessListNeverRunsTheAgent(t *testing.T) {
	dir := acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	count := filepath.Join(dir, "runs")
	body := fmt.Sprintf("#!/bin/sh\necho ran >> %q\n", count)
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if err := acpdiag.Record(root, diagfixture.Recorded(t, "opencode")); err != nil {
		t.Fatal(err)
	}
	h := new(harnessAdmin)
	for range 2 {
		if harnessListRows(t, h)["opencode"].LastFailure == nil {
			t.Fatal("opencode row has no LastFailure")
		}
	}
	if _, err := os.Stat(count); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("agent ran during list: %v", err)
	}
}

func TestHarnessDiagnosticRequestReturnsDetailAndText(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := acpdiag.Record(root, diagfixture.Recorded(t, "fixture")); err != nil {
		t.Fatal(err)
	}
	got, err := new(harnessAdmin).diagnostic(t.Context(), appwire.HarnessDiagnosticParams{ID: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Diagnostic == nil {
		t.Fatal("no Diagnostic")
	}
	if !strings.Contains(got.Diagnostic.Stderr, "STDERR-MARKER-7d1") || got.Diagnostic.Peer == nil || got.Diagnostic.Peer.Message != "PEER-MARKER-7d1" {
		t.Fatalf("Diagnostic lacks detail: %+v", got.Diagnostic)
	}
	loaded, found, err := acpdiag.Load(root, "fixture")
	if err != nil || !found {
		t.Fatalf("Load = %v, %v", found, err)
	}
	if got.Text != acpdiag.Render(loaded) || !strings.Contains(got.Text, "STDERR-MARKER-7d1") {
		t.Fatalf("Text = %q", got.Text)
	}
}

func TestHarnessDiagnosticRequestWithoutRecordIsEmpty(t *testing.T) {
	acpTestHost(t)
	got, err := new(harnessAdmin).diagnostic(t.Context(), appwire.HarnessDiagnosticParams{ID: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Diagnostic != nil || got.Text != "" {
		t.Fatalf("response = %+v", got)
	}
}

func TestHarnessDiagnosticRequestRejectsANonProfileID(t *testing.T) {
	acpTestHost(t)
	_, err := new(harnessAdmin).diagnostic(t.Context(), appwire.HarnessDiagnosticParams{ID: "../escape"})
	assertWireCode(t, err, appwire.CodeInvalidParams)
}

func TestHarnessDiagnosticRequestUnreadableRecordIsUnavailable(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "harness-diagnostics")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.json"), []byte(`{"id":"fixture","stderr":"RECORD-MARKER`), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = new(harnessAdmin).diagnostic(t.Context(), appwire.HarnessDiagnosticParams{ID: "fixture"})
	assertWireCode(t, err, appwire.CodeUnavailable)
	if strings.Contains(err.Error(), "RECORD-MARKER") {
		t.Fatalf("error echoes the record: %v", err)
	}
}

func TestHarnessSetModeRoundTripAndValidation(t *testing.T) {
	acpTestHost(t)
	h := new(harnessAdmin)
	row := func(id string) appwire.HarnessEntry {
		t.Helper()
		return harnessRow(t, h, id)()
	}

	if e := row("claude"); e.MCPMode != acpprofile.MCPModeTraditional || !e.FullModeSupported {
		t.Fatalf("initial claude row = %+v", e)
	}
	if e := row("codex"); e.MCPMode != acpprofile.MCPModeTraditional || e.FullModeSupported {
		t.Fatalf("initial codex row = %+v", e)
	}

	res, err := h.setMode(t.Context(), appwire.HarnessSetModeParams{ID: "claude", Mode: acpprofile.MCPModeFull})
	if err != nil {
		t.Fatalf("setMode full: %v", err)
	}
	if res.ID != "claude" || res.MCPMode != acpprofile.MCPModeFull {
		t.Fatalf("setMode response = %+v", res)
	}
	if e := row("claude"); e.MCPMode != acpprofile.MCPModeFull {
		t.Fatalf("claude row after full = %+v", e)
	}

	res, err = h.setMode(t.Context(), appwire.HarnessSetModeParams{ID: "claude", Mode: acpprofile.MCPModeTraditional})
	if err != nil {
		t.Fatalf("setMode traditional: %v", err)
	}
	if res.ID != "claude" || res.MCPMode != acpprofile.MCPModeTraditional {
		t.Fatalf("setMode response = %+v", res)
	}
	if e := row("claude"); e.MCPMode != acpprofile.MCPModeTraditional {
		t.Fatalf("claude row after traditional = %+v", e)
	}

	// Unsupported harness, unknown harness, invalid id, and invalid mode all return InvalidParams.
	for _, tc := range []appwire.HarnessSetModeParams{
		{ID: "codex", Mode: acpprofile.MCPModeFull},
		{ID: "missing", Mode: acpprofile.MCPModeFull},
		{ID: "../bad", Mode: acpprofile.MCPModeFull},
		{ID: "claude", Mode: "invalid"},
	} {
		_, err := h.setMode(t.Context(), tc)
		assertWireCode(t, err, appwire.CodeInvalidParams)
	}

	// Active operation on the same harness blocks mode changes with Conflict.
	h.mu.Lock()
	h.operations = map[string]appwire.HarnessOperation{"claude": {ID: "op-1", Action: "install", Stage: "installing"}}
	h.mu.Unlock()
	_, err = h.setMode(t.Context(), appwire.HarnessSetModeParams{ID: "claude", Mode: acpprofile.MCPModeFull})
	assertWireCode(t, err, appwire.CodeConflict)
}

func TestHarnessListReportsAndCachesPiFullModeVersionError(t *testing.T) {
	acpTestHost(t)
	bin := stageOperatorPATH(t, "node")
	probeLog := filepath.Join(t.TempDir(), "pi-probes")
	piPath := filepath.Join(bin, "pi")
	writePi := func(version string) {
		t.Helper()
		script := fmt.Sprintf("#!/bin/sh\necho x >> %q\necho %s\n", probeLog, version)
		if err := os.WriteFile(piPath, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		// Advance mtime explicitly so back-to-back writes within a coarse
		// filesystem timestamp tick still register as a changed binary.
		now := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(piPath, now, now); err != nil {
			t.Fatal(err)
		}
	}
	writePi("0.9.5")

	h := new(harnessAdmin)
	row := harnessRow(t, h, "pi")

	// Traditional mode must not probe pi --version or report FullModeError.
	if e := row(); e.FullModeError != "" {
		t.Fatalf("traditional mode reported FullModeError: %q", e.FullModeError)
	}
	if _, err := os.Stat(probeLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("traditional mode probed pi binary: %v", err)
	}

	// Switching to full mode surfaces the version-floor error and caches it across polls.
	if _, err := h.setMode(t.Context(), appwire.HarnessSetModeParams{ID: "pi", Mode: acpprofile.MCPModeFull}); err != nil {
		t.Fatalf("setMode pi full: %v", err)
	}
	if e := row(); e.MCPMode != acpprofile.MCPModeFull || e.FullModeError == "" {
		t.Fatalf("pi row below version floor = %+v", e)
	}
	if e := row(); e.FullModeError == "" {
		t.Fatalf("cached pi row lost FullModeError: %+v", e)
	}
	probes, err := os.ReadFile(probeLog)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(probes), "\n"); n != 1 {
		t.Fatalf("steady-state polls probed pi %d times, want 1", n)
	}

	// Upgrading pi on disk invalidates the stat cache and clears FullModeError.
	writePi("1.10.0")
	if e := row(); e.FullModeError != "" {
		t.Fatalf("upgraded pi still reported FullModeError: %q", e.FullModeError)
	}
	probes, err = os.ReadFile(probeLog)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(probes), "\n"); n != 2 {
		t.Fatalf("upgrade re-probed pi %d times total, want 2", n)
	}

	// Swapping a symlink target invalidates the cache immediately even if
	// the symlink path stays identical.
	oldBin := filepath.Join(t.TempDir(), "pi-old")
	if err := os.WriteFile(oldBin, []byte(fmt.Sprintf("#!/bin/sh\necho x >> %q\necho 0.8.0\n", probeLog)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(piPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(oldBin, piPath); err != nil {
		t.Fatal(err)
	}
	if e := row(); e.FullModeError == "" {
		t.Fatalf("symlink downgrade did not invalidate cache: %+v", e)
	}
}

func TestHarnessListDoesNotCacheCanceledOrMissingNodePiProbe(t *testing.T) {
	acpTestHost(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	probeLog := filepath.Join(t.TempDir(), "pi-probes")
	piPath := filepath.Join(bin, "pi")
	if err := os.WriteFile(piPath, []byte(fmt.Sprintf("#!/bin/sh\necho x >> %q\necho 0.9.0\n", probeLog)), 0700); err != nil {
		t.Fatal(err)
	}
	h := new(harnessAdmin)
	if _, err := h.setMode(t.Context(), appwire.HarnessSetModeParams{ID: "pi", Mode: acpprofile.MCPModeFull}); err != nil {
		t.Fatalf("setMode pi full: %v", err)
	}

	// Without node on PATH, entry.Missing is non-nil so pi is not probed or cached.
	rowWithCtx := func(ctx context.Context) appwire.HarnessEntry {
		t.Helper()
		resp, err := h.list(ctx, appwire.EmptyParams{})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range resp.Entries {
			if e.ID == "pi" {
				return e
			}
		}
		t.Fatal("missing pi row")
		return appwire.HarnessEntry{}
	}
	if e := rowWithCtx(t.Context()); e.FullModeError != "" {
		t.Fatalf("probed pi while node missing: %+v", e)
	}
	if _, err := os.Stat(probeLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pi executed while node missing: %v", err)
	}

	// Install node on PATH, then call list with an already-canceled context:
	// it must not poison the cache with an empty error.
	if err := os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if e := rowWithCtx(canceled); e.FullModeError != "" {
		t.Fatalf("canceled poll unexpectedly reported error: %+v", e)
	}
	// A subsequent live poll must still detect pi < 1.10.0.
	if e := rowWithCtx(t.Context()); e.FullModeError == "" {
		t.Fatalf("canceled poll poisoned pi version cache: %+v", e)
	}
}
