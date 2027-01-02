package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

func acpTestHost(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte("[[harness]]\nid='fixture'\ncommand='/bin/sh'\nenv=['OWNER_OUTPUT']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return t.TempDir()
}

func TestACPStartUsesOwningHost(t *testing.T) {
	dir := acpTestHost(t)
	cfg := hubcore.WebConfig{Spawner: &fakeRPCSpawner{}, LaunchConfigRoot: t.TempDir()}
	params := appwire.ThreadStartParams{Harness: "fixture", CWD: dir}
	sources := appsource.NewRegistry()
	sources.Add(&scriptedAppSource{id: "fixture"})
	remote, _, err := routeThreadStart(t.Context(), sources, params)
	if err != nil || remote != nil {
		t.Fatalf("runtime resolved as a host: %v %v", remote, err)
	}
	plan, err := prepareLocalSpawn(t.Context(), cfg, params)
	if err != nil {
		t.Fatal(err)
	}
	req := spawnRequestForPlan(cfg, params, plan)
	args := buildSpawnArgs(req)
	if !slices.Equal(args, []string{"--addr", rendezvous.UnixListenAddr, "--dir", plan.workingDir, "--acp-harness", "fixture"}) {
		t.Fatal(args)
	}
}

func TestACPStartCarriesConfigOptions(t *testing.T) {
	dir := acpTestHost(t)
	cfg := hubcore.WebConfig{Spawner: &fakeRPCSpawner{}, LaunchConfigRoot: t.TempDir()}
	choices := []appwire.HarnessConfigOptionChoice{
		{ConfigID: "model", Value: "opus"},
		{ConfigID: "effort", Value: "high"},
	}
	params := appwire.ThreadStartParams{Harness: "fixture", CWD: dir, ConfigOptions: choices}
	plan, err := prepareLocalSpawn(t.Context(), cfg, params)
	if err != nil {
		t.Fatal(err)
	}
	req := spawnRequestForPlan(cfg, params, plan)
	args := buildSpawnArgs(req)
	want := []string{"--addr", rendezvous.UnixListenAddr, "--dir", plan.workingDir, "--acp-harness", "fixture",
		"--acp-config-option", "model=opus", "--acp-config-option", "effort=high"}
	if !slices.Equal(args, want) {
		t.Fatal(args)
	}
	// Config options belong to the harness that offered them; a native
	// Evener launch refuses them rather than silently dropping values.
	_, err = prepareLocalSpawn(t.Context(), cfg, appwire.ThreadStartParams{CWD: dir, ConfigOptions: choices})
	assertWireCode(t, err, appwire.CodeInvalidParams)
	_, err = prepareLocalSpawn(t.Context(), cfg, appwire.ThreadStartParams{Harness: "fixture", CWD: dir,
		ConfigOptions: []appwire.HarnessConfigOptionChoice{{ConfigID: "model", Value: " "}}})
	assertWireCode(t, err, appwire.CodeInvalidParams)
}

func TestACPStartRefusesNativeSelections(t *testing.T) {
	dir := acpTestHost(t)
	cfg := hubcore.WebConfig{Spawner: &fakeRPCSpawner{}, LaunchConfigRoot: t.TempDir()}
	_, err := prepareLocalSpawn(t.Context(), cfg, appwire.ThreadStartParams{Harness: "missing", CWD: dir})
	assertWireCode(t, err, appwire.CodeUnavailable)
	enabled := []string{"example"}
	interactive := false
	for _, params := range []appwire.ThreadStartParams{
		{Manager: true}, {Model: "native"}, {ModelProvider: "native"},
		{Profile: "native"}, {ReasoningEffort: "high"}, {NonInteractive: &interactive},
		{LaunchOverrides: &appwire.LaunchConfigLayer{Env: map[string]string{"HOME": "/other"}}},
		{LaunchOverrides: &appwire.LaunchConfigLayer{EnabledPlugins: &enabled}},
		{Input: []appwire.InputItem{{Type: "image", Name: "pic.png"}}},
	} {
		params.CWD = dir
		params.Harness = "fixture"
		_, err := prepareLocalSpawn(t.Context(), cfg, params)
		assertWireCode(t, err, appwire.CodeInvalidParams)
	}
	if err := os.WriteFile(filepath.Join(cfg.LaunchConfigRoot, "launch.toml"), []byte("sandbox='restricted'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = prepareLocalSpawn(t.Context(), cfg, appwire.ThreadStartParams{Harness: "fixture", CWD: dir})
	assertWireCode(t, err, appwire.CodeInvalidParams)
}

func TestACPStartSandboxAdmission(t *testing.T) {
	netOff, netOn := false, true
	for _, tc := range []struct {
		name            string
		global, project appwire.LaunchConfigLayer
		nativeMode      string
		refuse          bool
	}{
		{
			name: "explicit host Off with network disabled", nativeMode: "off",
			global: appwire.LaunchConfigLayer{Sandbox: "off", SandboxNet: &netOff},
		},
		{
			name: "network disabled with only the builtin mode", nativeMode: "off",
			project: appwire.LaunchConfigLayer{SandboxNet: &netOff},
		},
		{
			name: "project mode activates inherited policy", nativeMode: "workspace-write", refuse: true,
			global: appwire.LaunchConfigLayer{SandboxNet: &netOff}, project: appwire.LaunchConfigLayer{Sandbox: "workspace-write"},
		},
		{
			name: "network enabled under inherited confinement", nativeMode: "read-only", refuse: true,
			global: appwire.LaunchConfigLayer{Sandbox: "read-only"}, project: appwire.LaunchConfigLayer{SandboxNet: &netOn},
		},
		{
			name: "project settings save cannot waive host confinement", nativeMode: "off", refuse: true,
			global: appwire.LaunchConfigLayer{Sandbox: "restricted"}, project: appwire.LaunchConfigLayer{Sandbox: "off"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := acpTestHost(t)
			cfg := hubcore.WebConfig{Spawner: &fakeRPCSpawner{}, LaunchConfigRoot: t.TempDir()}
			settings := newHubLaunchControllerWithEnv(cfg.LaunchConfigRoot, func(string) string { return "" }, false)
			if _, err := settings.SetLayer(t.Context(), appwire.LaunchConfigSetLayerParams{CWD: dir, Layer: "global", Config: tc.global}); err != nil {
				t.Fatal(err)
			}
			preview, err := settings.SetLayer(t.Context(), appwire.LaunchConfigSetLayerParams{CWD: dir, Layer: "project", Config: tc.project})
			if err != nil || preview.Effective.Sandbox != tc.nativeMode {
				t.Fatalf("native sandbox = %q, want %q; err = %v", preview.Effective.Sandbox, tc.nativeMode, err)
			}
			params := appwire.ThreadStartParams{Harness: "fixture", CWD: dir}
			plan, err := prepareLocalSpawn(t.Context(), cfg, params)
			if tc.refuse {
				assertWireCode(t, err, appwire.CodeInvalidParams)
			} else if err != nil || plan.acpHarness != params.Harness {
				t.Fatalf("planned harness = %q, want %q; err = %v", plan.acpHarness, params.Harness, err)
			}
		})
	}
}

// TestACPStartAdmitsLaunchWithNoUserLayer pins that a hub whose launch-config
// root is explicitly empty (EVENER_LAUNCH_CONFIG_ROOT="") applies no user-level
// layer during admission. The hub must not fall back to the default user
// launch.toml and refuse a sandbox the spawned worker never applies.
func TestACPStartAdmitsLaunchWithNoUserLayer(t *testing.T) {
	dir := acpTestHost(t)
	// A default user layer that refuses every ACP launch on its own.
	t.Setenv("HOME", t.TempDir())
	xdg := filepath.Join(t.TempDir(), "config")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	userRoot := filepath.Join(xdg, "evener")
	if err := os.MkdirAll(userRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userRoot, "launch.toml"), []byte("sandbox='restricted'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	params := appwire.ThreadStartParams{Harness: "fixture", CWD: dir}

	// Control: with the user layer in play the same launch is refused.
	_, err := prepareLocalSpawn(t.Context(), hubcore.WebConfig{Spawner: &fakeRPCSpawner{}}, params)
	assertWireCode(t, err, appwire.CodeInvalidParams)

	// Explicit empty: no user layer, so admission admits the launch.
	cfg := hubcore.WebConfig{Spawner: &fakeRPCSpawner{}, NoLaunchConfigUserLayer: true}
	plan, err := prepareLocalSpawn(t.Context(), cfg, params)
	if err != nil || plan.acpHarness != params.Harness {
		t.Fatalf("planned harness = %q, want %q; err = %v", plan.acpHarness, params.Harness, err)
	}
}

func TestACPStartPreservesReviewedRepoSandbox(t *testing.T) {
	dir := acpTestHost(t)
	cfg := hubcore.WebConfig{Spawner: &fakeRPCSpawner{}, LaunchConfigRoot: t.TempDir()}
	paths, err := launchconfig.PathsFor(cfg.LaunchConfigRoot, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := launchconfig.SaveLayer(paths.Repo, launchconfig.Layer{Sandbox: "read-only"}); err != nil {
		t.Fatal(err)
	}
	settings := newHubLaunchController(cfg.LaunchConfigRoot, false)
	preview, err := settings.SetLayer(t.Context(), appwire.LaunchConfigSetLayerParams{
		CWD: dir, Layer: "project", Config: appwire.LaunchConfigLayer{Sandbox: "off"},
	})
	if err != nil {
		t.Fatal(err)
	}
	params := appwire.ThreadStartParams{CWD: dir, Harness: "fixture"}
	if _, err := prepareLocalSpawn(t.Context(), cfg, params); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.TrustRepo(t.Context(), appwire.LaunchConfigTrustRepoParams{CWD: dir, Hash: preview.Repo.Hash}); err != nil {
		t.Fatal(err)
	}
	_, err = prepareLocalSpawn(t.Context(), cfg, params)
	assertWireCode(t, err, appwire.CodeInvalidParams)
}

func TestACPSpawnSkipsNativeChecksAndUsesOnlyHostEnvironment(t *testing.T) {
	dir := acpTestHost(t)
	out := filepath.Join(t.TempDir(), "args")
	t.Setenv("OWNER_OUTPUT", out)
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := hubcore.WebConfig{Spawner: &fakeRPCSpawner{}, LaunchConfigRoot: t.TempDir()}
	configDir := filepath.Join(dir, ".evener")
	if err := os.Mkdir(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "launch.local.toml"), []byte("model='unavailable/no-model'\n[env]\nHOME='/wrong'\nPATH='/wrong'\nXDG_STATE_HOME='/wrong'\nEVENER_STATE_DIR='/wrong'\nOWNER_OUTPUT='/wrong'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	params := appwire.ThreadStartParams{Harness: "fixture", CWD: dir}
	plan, err := prepareLocalSpawn(t.Context(), cfg, params)
	if err != nil {
		t.Fatal(err)
	}
	req := spawnRequestForPlan(cfg, params, plan)
	bin := filepath.Join(t.TempDir(), "observer")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" \"$HOME\" \"$XDG_STATE_HOME\" \"token=$EVENER_HUB_TOKEN\" \"$EVENER_ACP_DIAGNOSTIC_FILE\" >\"$OWNER_OUTPUT\"\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	run := t.TempDir()
	h := HubSpawner{EvenerBinary: bin, RunDir: run, Cfg: Config{DaemonIdleTimeout: 7 * time.Minute}}
	_, err = h.Spawn(t.Context(), req)
	if err == nil {
		t.Fatal("observer exited without rendezvous")
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}

	_, defaultState, err := resolveEvenerLaunchProjectStateDir(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The hub names a per-launch diagnostic file beside the daemon log; its
	// generated name is not part of the contract this test pins. The owner
	// receives no bearer token: it mints its own.
	got, file, _ := strings.Cut(strings.TrimSuffix(string(b), "\n"), "token=\n")
	if filepath.Dir(file) != filepath.Join(run, daemonLogDirName) {
		t.Fatalf("diagnostic file %q is not beside the daemon log", file)
	}
	if got != fmt.Sprintf("serve\n--addr\n%s\n--dir\n%s\n--state-dir\n%s\n--run-dir\n%s\n--acp-harness\nfixture\n%s\n%s\n", rendezvous.UnixListenAddr, plan.workingDir, defaultState, run, home, os.Getenv("XDG_STATE_HOME")) {
		t.Fatalf("unexpected worker arguments or authority: %q", b)
	}
}

func listHarnesses(t *testing.T, client *appwire.Client) []appwire.HarnessDescriptor {
	t.Helper()
	var result appwire.HarnessListResponse
	if err := client.Request(t.Context(), appwire.MethodEvenerHarnessesList, appwire.HarnessListParams{}, &result); err != nil {
		t.Fatal(err)
	}
	return result.Data
}

func TestACPHarnessDiscovery(t *testing.T) {
	acpTestHost(t)
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{}))
	defer hub.Close()
	list := listHarnesses(t, dialHubRPCInitialized(t, hub))
	if len(list) != 2 || list[0].ID != "evener" || list[1].ID != "fixture" || list[1].Kind != "acp" || list[1].FileInput {
		t.Fatal(list)
	}
}

// A hub-side sandbox refusal of an ACP start carries a sandbox_refused
// diagnostic, never runs the agent, and records no history.
func TestThreadStartSandboxRefusalCarriesDiagnostic(t *testing.T) {
	dir := acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "agent-ran")
	agent := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(agent, []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte("[[harness]]\nid='fixture'\ncommand='"+agent+"'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	launchRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte("sandbox='restricted'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	spawner := &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
		t.Fatal("refused launch reached the spawner")
		return rendezvous.Entry{}, nil
	}}
	host := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{Spawner: spawner, LaunchConfigRoot: launchRoot}))
	defer host.Close()
	client := dialHubRPCInitialized(t, host)
	defer client.Close()
	_, err = appwiretest.ThreadStart(t.Context(), client, appwire.ThreadStartParams{Harness: "fixture", CWD: dir})
	data := decodeWireDiagnosticData(t, err)
	if data.Diagnostic == nil || data.Diagnostic.Class != string(acpdiag.ClassSandboxRefused) {
		t.Fatalf("sandbox refusal data = %+v", data)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("the agent ran during a hub-side refusal: %v", statErr)
	}
	if _, found, loadErr := acpdiag.Load(root, "fixture"); loadErr != nil || found {
		t.Fatalf("a hub-side refusal recorded history: found=%t err=%v", found, loadErr)
	}
}

// A launch config that cannot be read is not a harness failure: the refusal
// keeps its own wire error and carries no harness diagnostic.
func TestACPStartMalformedLaunchConfigCarriesNoDiagnostic(t *testing.T) {
	dir := acpTestHost(t)
	cfg := hubcore.WebConfig{Spawner: &fakeRPCSpawner{}, LaunchConfigRoot: t.TempDir()}
	paths, err := launchconfig.PathsFor(cfg.LaunchConfigRoot, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.Global, []byte("sandbox = [\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = prepareLocalSpawn(t.Context(), cfg, appwire.ThreadStartParams{Harness: "fixture", CWD: dir})
	if err == nil {
		t.Fatal("malformed launch config was admitted")
	}
	wire, _ := wireErrorData(t, err)
	if wire.Code == appwire.CodeInvalidParams {
		t.Fatalf("launch config failure took the sandbox refusal code: %v", err)
	}
	if data := decodeWireDiagnosticData(t, err); data.Diagnostic != nil || data.DiagnosticText != "" {
		t.Fatalf("launch config failure carries a harness diagnostic: %+v", data)
	}
}

func TestACPHarnessDiscoveryRecoversAfterRegistryRepair(t *testing.T) {
	dir := acpTestHost(t)
	registry := filepath.Join(os.Getenv("XDG_STATE_HOME"), "evener", "acp-harnesses.toml")
	healthy, err := os.ReadFile(registry)
	if err != nil {
		t.Fatal(err)
	}
	const marker = "private_registry_key"
	if err := os.WriteFile(registry, []byte(marker+"=1\n"+marker+"=2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	log := captureHubDiagnostics(t)
	var got hubcore.SpawnRequest
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{
		RunDir: t.TempDir(), Spawner: memoryTestSpawner(&got, "th_registry"),
	}))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	foreign := appwire.ThreadStartParams{Harness: "fixture", CWD: dir}
	_, err = appwiretest.ThreadStart(t.Context(), client, foreign)
	assertWireCode(t, err, appwire.CodeUnavailable)
	if got.WorkingDir != "" || strings.Contains(err.Error(), marker) {
		t.Error("refused profile reached the spawner or exposed registry content")
	}
	if entries := listHarnesses(t, client); len(entries) != 1 || entries[0].ID != "evener" || entries[0].Kind != "evener" || !entries[0].FileInput {
		t.Fatalf("usable harnesses: %+v", entries)
	}
	if lines := log.recorded(); len(lines) != 1 || strings.Contains(lines[0], marker) {
		t.Fatalf("expected one redacted owner diagnostic, got %d lines", len(lines))
	}
	const model = "openai/gpt-5"
	if _, err := appwiretest.ThreadStart(t.Context(), client, appwire.ThreadStartParams{Harness: "evener", CWD: dir, Model: model}); err != nil || got.ACPHarness != "" || got.Resolved.Effective.Model != model {
		t.Fatalf("native spawn: harness=%q model=%q err=%v", got.ACPHarness, got.Resolved.Effective.Model, err)
	}
	if err := os.WriteFile(registry, healthy, 0600); err != nil {
		t.Fatal(err)
	}
	if entries := listHarnesses(t, client); len(entries) != 2 || entries[0].ID != "evener" || entries[1].ID != foreign.Harness || entries[1].Kind != "acp" {
		t.Fatalf("repaired harnesses: %+v", entries)
	}
	if _, err := appwiretest.ThreadStart(t.Context(), client, foreign); err != nil || got.ACPHarness != foreign.Harness {
		t.Fatalf("ACP spawn: harness=%q err=%v", got.ACPHarness, err)
	}
}

// An opted-in ACP root advertises the shared-notes surface wherever the hub is
// the one answering: a saved read, a saved list row, the two list-merges that
// stamp an archived owner, and the relay's daemon-gone status frames. The
// opt-in is the session's persisted MCPToolsEnabled marker; the roots these
// tests build are the same saved ACP threads the archive suites use, with the
// marker added. A root without the marker keeps today's false, and a closed
// thread never advertises the surface.
//
// Only capability bits are asserted; no assertion reads human-readable copy.

// savedACPMCPThread builds one saved ACP thread through the shared archive
// fixture, sets its persisted opt-in marker, and rebuilds the past index so the
// entry the index hands out carries the marker it was saved with.
func savedACPMCPThread(t *testing.T, optedIn bool) (hubcore.WebConfig, string) {
	t.Helper()
	cfg, id, _ := savedACPThread(t)
	entry, ok := cfg.Past.Find(id)
	if !ok {
		t.Fatalf("saved ACP fixture is not indexed")
	}
	meta, err := schema.LoadSessionMeta(entry.StateDir, id)
	if err != nil {
		t.Fatalf("load saved ACP meta: %v", err)
	}
	meta.MCPToolsEnabled = optedIn
	if err := schema.SaveSessionMeta(entry.StateDir, meta); err != nil {
		t.Fatalf("save saved ACP meta: %v", err)
	}
	cfg.Past = newRebuiltPastIndex(t, filepath.Join(cfg.StateDir, "projects", "*"))
	return cfg, id
}

// TestSavedACPMCPReadAdvertisesSharedNotes pins the saved-read path: an
// archived ACP root that opted in answers SharedNotes on its read, and one that
// did not keeps the read-only set it has today.
func TestSavedACPMCPReadAdvertisesSharedNotes(t *testing.T) {
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			cfg, id := savedACPMCPThread(t, optedIn)
			entry, ok := cfg.Past.Find(id)
			if !ok {
				t.Fatalf("saved ACP fixture is not indexed")
			}
			thread, err := pastEntryThread(t.Context(), cfg, entry, pastThreadMeta(t, entry), false)
			if err != nil {
				t.Fatalf("saved ACP read: %v", err)
			}
			if !thread.Evener.ResumeRequired || !thread.Evener.Capabilities.PageBefore {
				t.Fatalf("saved ACP read lost its archive shape: %+v", thread.Evener)
			}
			if got := thread.Evener.Capabilities.SharedNotes; got != optedIn {
				t.Fatalf("saved ACP read SharedNotes = %t, want %t", got, optedIn)
			}
		})
	}
}

// TestCrashedACPMCPListRowAdvertisesSharedNotes pins the list-merge path that
// stamps an unprobed archived owner: the entry's marker decides the row's
// SharedNotes, so an opted-in root's crashed row still offers the surface the
// resume will wire.
func TestCrashedACPMCPListRowAdvertisesSharedNotes(t *testing.T) {
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			cfg, id := savedACPMCPThread(t, optedIn)
			live := appwire.Thread{
				ID:        id,
				SessionID: id,
				Source:    "local",
				Evener: appwire.EvenerThread{
					Ref: appwire.LocalRef(id).String(),
				},
			}
			merged, err := mergePastMetadataForList(t.Context(), cfg, "local", live)
			if err != nil {
				t.Fatalf("merge past metadata for list: %v", err)
			}
			if !merged.Evener.ResumeRequired || !merged.Evener.Capabilities.PageBefore {
				t.Fatalf("merged ACP row lost its archive shape: %+v", merged.Evener)
			}
			if got := merged.Evener.Capabilities.SharedNotes; got != optedIn {
				t.Fatalf("merged ACP row SharedNotes = %t, want %t", got, optedIn)
			}
		})
	}
}

// TestAmbiguousACPMCPListRowKeepsThreadSharedNotes pins the other list-merge
// stamp, the one taken when the ownership walk cannot name a single entry: the
// live row's own answer is what the daemon probed, so the hub must not flatten
// an opted-in root's SharedNotes away just because the archive lookup failed.
func TestAmbiguousACPMCPListRowKeepsThreadSharedNotes(t *testing.T) {
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			cfg, id := savedACPMCPThread(t, optedIn)
			entry, ok := cfg.Past.Find(id)
			if !ok {
				t.Fatalf("saved ACP fixture is not indexed")
			}
			// Force the unindexed ownership walk, then make it refuse a single
			// owner by giving the same session a second project root.
			cfg.Past = hubcore.NewPastIndex("")
			second := filepath.Join(cfg.StateDir, "projects", "project-second-0000000000")
			entryMeta, err := entry.MetaFor()
			if err != nil {
				t.Fatalf("load the saved fixture's meta: %v", err)
			}
			if err := schema.SaveSessionMeta(second, entryMeta); err != nil {
				t.Fatalf("save the second owner's meta: %v", err)
			}
			live := appwire.Thread{
				ID:        id,
				SessionID: id,
				Source:    "local",
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusSystemError},
				Evener: appwire.EvenerThread{
					Ref:          appwire.LocalRef(id).String(),
					Crashed:      true,
					Capabilities: appwire.ThreadCapabilities{SharedNotes: optedIn},
				},
			}
			merged, err := mergePastMetadataForList(t.Context(), cfg, "local", live)
			if err != nil {
				t.Fatalf("merge past metadata for list: %v", err)
			}
			if !merged.Evener.ResumeRequired || !merged.Evener.Capabilities.PageBefore {
				t.Fatalf("ambiguous ACP row lost its archive shape: %+v", merged.Evener)
			}
			if got := merged.Evener.Capabilities.SharedNotes; got != optedIn {
				t.Fatalf("ambiguous ACP row SharedNotes = %t, want the thread's %t", got, optedIn)
			}
		})
	}
}

// TestRelayGaveUpCapabilitiesKeepACPSharedNotes pins the daemon-gone relay
// path: the synthesized idle set must carry the action the thread itself
// advertised, so an opted-in ACP root's relay does not lose its notes surface
// when the daemon stops answering.
func TestRelayGaveUpCapabilitiesKeepACPSharedNotes(t *testing.T) {
	const relayKey = "local:th_mcp_advertise"
	for _, optedIn := range []bool{true, false} {
		t.Run(map[bool]string{true: "opted in", false: "not opted in"}[optedIn], func(t *testing.T) {
			thread := appwire.Thread{Evener: appwire.EvenerThread{
				Ref:          relayKey,
				Harness:      "fixture",
				Capabilities: appwire.ThreadCapabilities{SharedNotes: optedIn},
			}}
			caps := relayGaveUpCapabilities(hubcore.WebConfig{}, relayKey, thread)
			if caps == nil {
				t.Fatalf("relay gave-up set is absent for a local ACP thread")
			}
			if !caps.PageBefore {
				t.Fatalf("relay gave-up set lost the hub's page capability: %+v", *caps)
			}
			if caps.SharedNotes != optedIn {
				t.Fatalf("relay gave-up SharedNotes = %t, want the thread's %t", caps.SharedNotes, optedIn)
			}
		})
	}
}

// TestClosedStatusStampWithholdsSharedNotes pins the closed relay path: the hub
// mints the action set a close frame carries, and a closed root advertises no
// notes surface even when its root opted in. This is a verification pin, not a
// red: today's saved set is already false, and the guard keeps it false when
// the opted-in set is threaded through the relay.
func TestClosedStatusStampWithholdsSharedNotes(t *testing.T) {
	stamped := stampStatusCapabilities(appwire.Notification{
		Method: appwire.NotifyThreadStatusChanged,
		Params: testRawJSON(t, appwire.ThreadStatusChangedParams{
			ThreadID: "th_mcp_closed",
			Ref:      "local:th_mcp_closed",
			Status:   appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
		}),
	}, relayCapabilityAnswers{foreignOwner: true, pageBefore: true})
	var changed appwire.ThreadStatusChangedParams
	if err := json.Unmarshal(stamped.Params, &changed); err != nil {
		t.Fatalf("unmarshal stamped close frame: %v", err)
	}
	if changed.Capabilities == nil {
		t.Fatal("closed status frame carries no capabilities")
	}
	if changed.Capabilities.SharedNotes {
		t.Fatalf("closed status frame advertises SharedNotes: %+v", *changed.Capabilities)
	}
	if !changed.Capabilities.PageBefore {
		t.Fatalf("closed status frame lost the hub's page capability: %+v", *changed.Capabilities)
	}
}

// These tests pin the hub-side end-to-end contract of an opted-in ACP root's
// shared-notes surfaces. The worker is the real evener binary spawned by a
// real hub over a fixture ACP peer, so the notes/urls calls, their receipts,
// the persisted whiteboard and the thread read all cross the hub's own relay.
// The harness registry is the same [mcp.fixture] overlay the serve-side
// registration tests use; a root without it is the control.
//
// No assertion reads human-readable copy. A handler that does not answer a
// result is observed as a wire error, and a missing receipt is observed as an
// absent list entry.

const acpMCPHubHarness = "fixture"

// bootACPMPCHubStack starts a real hub over the built evener binary with one
// fixture ACP harness installed. The hub's HOME is isolated, so its
// acp-harnesses.toml is the fixture's own, and the worker it spawns resolves
// the same profile. It returns the stack, the host state root the worker
// writes its session metadata under, and the installed harness path (a test
// may rewrite the profile between a start and a resume).
func bootACPMPCHubStack(t *testing.T, optedIn bool, peerMode string) (hubStack, string, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the hub and a detached ACP worker")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	peer := daemonRetirementHelperBinary(t)
	home := t.TempDir()
	state := filepath.Join(home, "state", "evener")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(home, "acp-fixture")
	if err := os.Symlink(peer, installed); err != nil {
		t.Fatal(err)
	}
	writeACPMPCHarnessProfile(t, state, installed, peerMode, optedIn)
	env := append(tutorialChildEnvironment(t, home), "PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR="+t.TempDir())
	stack := startHubStackWithOptions(t, "", "", bin, hubStackOptions{ChildEnv: env})
	return stack, state, installed
}

// writeACPMPCHarnessProfile rewrites the fixture profile. The opt-in is the
// [mcp.fixture] tools overlay the serve-side tests use; the peer mode decides
// whether the harness advertises session resume.
func writeACPMPCHarnessProfile(t *testing.T, stateDir, installed, peerMode string, optedIn bool) {
	t.Helper()
	body := fmt.Sprintf("[[harness]]\nid=%q\ncommand=%q\nargs=['-test.run=^TestServeACPWirePeer$','--',%q]\n", acpMCPHubHarness, installed, peerMode)
	if optedIn {
		body += "\n[mcp.fixture]\ntools = true\n"
	}
	if err := os.WriteFile(filepath.Join(stateDir, "acp-harnesses.toml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// startACPMPCHubThread starts one ACP thread through the hub, completes one
// turn so the binding is committed and the worker is idle, and returns the
// thread's ref, owner instance, session id and the completed turn's id.
func startACPMPCHubThread(ctx context.Context, t *testing.T, client *appwire.Client, stack hubStack) (ref, owner, sessionID, turnID string) {
	t.Helper()
	const prompt = "acp-mcp-human-surfaces"
	params := appwire.ThreadStartParams{
		Harness:          acpMCPHubHarness,
		CWD:              stack.workDir,
		ClientMutationID: prompt,
		Input:            []appwire.InputItem{{Type: "text", Text: prompt}},
	}
	first, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, params)
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref, owner = first.Thread.Evener.Ref, first.Thread.Evener.InstanceID
	parsed, err := appwire.ParseRef(ref)
	if err != nil {
		t.Fatalf("parse thread ref %q: %v", ref, err)
	}
	sessionID = parsed.ThreadID
	turnID = first.Turn.ID
	if owner == "" || sessionID == "" || turnID == "" {
		t.Fatalf("started ACP thread: ref=%q owner=%q session=%q turn=%q", ref, owner, sessionID, turnID)
	}
	awaitACPMPCHubEcho(ctx, t, client, ref, owner, turnID, prompt)
	return ref, owner, sessionID, turnID
}

// awaitACPMPCHubEcho waits until the owner's completed turn carries the
// fixture peer's echo, so the next assertion runs on a settled idle worker.
func awaitACPMPCHubEcho(ctx context.Context, t *testing.T, client *appwire.Client, ref, owner, turnID, prompt string) {
	t.Helper()
	testwait.Until(t, "completed ACP echo through the hub", func() bool {
		read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
		if err != nil || read.Thread.Evener.InstanceID != owner {
			return false
		}
		for _, turn := range read.Thread.Turns {
			if turn.ID != turnID || turn.Status != "completed" {
				continue
			}
			for _, item := range turn.Items {
				if item.Text == "echo:"+prompt {
					return true
				}
			}
		}
		return false
	})
}

// waitACPMPCMetaSettled waits for the worker's post-turn settle. The settle is
// a load-modify-save over the same session metadata a test seeds, so seeding
// ahead of it can be overwritten.
func waitACPMPCMetaSettled(t *testing.T, projectStateDir, sessionID string) {
	t.Helper()
	testwait.Until(t, "the worker's post-turn session meta settle", func() bool {
		meta, err := schema.LoadSessionMeta(projectStateDir, sessionID)
		return err == nil && meta.TurnCount >= 1
	})
}

// acpSessionProjectDir finds the project state directory the hub's spawner
// gave the worker (it is the --state-dir the session metadata lives under).
// The spawner derives it from the isolated HOME rather than the test process's
// environment, so it is located by the session layout instead of re-deriving
// the project hash.
func acpSessionProjectDir(t *testing.T, stateRoot, sessionID string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(stateRoot, "projects", "*", "sessions", sessionID))
	if err != nil {
		t.Fatalf("locate the session's project state dir: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("session %s appears under %d project state dirs (%v), want one", sessionID, len(matches), matches)
	}
	return filepath.Dir(filepath.Dir(matches[0]))
}

// seedACPMPCMeta applies one mutation to a settled session's persisted
// metadata.
func seedACPMPCMeta(t *testing.T, projectStateDir, sessionID string, mutate func(*schema.SessionMeta)) {
	t.Helper()
	meta, err := schema.LoadSessionMeta(projectStateDir, sessionID)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	mutate(&meta)
	if err := schema.SaveSessionMeta(projectStateDir, meta); err != nil {
		t.Fatalf("save session meta: %v", err)
	}
}

func sessionURLPresent(meta schema.SessionMeta, id string) bool {
	for _, entry := range meta.SessionURLs {
		if entry.ID == id {
			return true
		}
	}
	return false
}

// TestHubACPMCPLiveHumanSurfacesReflect pins a live opted-in ACP root's human
// verbs through the hub: notes/human/set and urls/remove answer, the
// persisted whiteboard is the canonical note the reply reports, the removed
// URL is gone, and evener/mutation/status answers both receipts with a
// reflected projection once the note steering has been consumed at a turn
// boundary.
func TestHubACPMCPLiveHumanSurfacesReflect(t *testing.T) {
	stack, state, _ := bootACPMPCHubStack(t, true, "acp-wire-resumable-peer")
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref, owner, sessionID, _ := startACPMPCHubThread(ctx, t, client, stack)
	projectStateDir := acpSessionProjectDir(t, state, sessionID)
	waitACPMPCMetaSettled(t, projectStateDir, sessionID)

	const urlID = "hub-live-url"
	seedACPMPCMeta(t, projectStateDir, sessionID, func(meta *schema.SessionMeta) {
		meta.SessionURLs = append(meta.SessionURLs, schema.SessionURL{ID: urlID, URL: "https://example.invalid/hub-live"})
	})

	const noteID = "hub-live-human-note"
	// The canonical form is the native whiteboard's: control characters
	// stripped, line endings normalized, runs of spaces collapsed, outer blank
	// lines dropped.
	const noteInput = "  Fixing  the importer.\r\n\n\nNow: check the hub.\nNext: report back.  \n"
	const wantNote = "Fixing the importer.\n\nNow: check the hub.\nNext: report back."

	note, err := client.NotesHumanSet(ctx, appwire.NotesHumanSetParams{
		Ref:                ref,
		ExpectedInstanceID: owner,
		ClientMutationID:   noteID,
		Note:               noteInput,
	})
	if err != nil {
		t.Fatalf("notes/human/set through the hub on a live opted-in ACP root: %v", err)
	}
	if note.Note != wantNote {
		t.Fatalf("notes/human/set answered note %q, want the canonical %q", note.Note, wantNote)
	}
	if _, err := client.UrlsRemove(ctx, appwire.UrlsRemoveParams{
		Ref:                ref,
		ExpectedInstanceID: owner,
		ClientMutationID:   "hub-live-urls-remove",
		ID:                 urlID,
	}); err != nil {
		t.Fatalf("urls/remove through the hub on a live opted-in ACP root: %v", err)
	}

	meta, err := schema.LoadSessionMeta(projectStateDir, sessionID)
	if err != nil {
		t.Fatalf("load persisted session meta: %v", err)
	}
	canonicalNote, present, err := agent.ReadCanonicalHumanNote(projectStateDir, sessionID)
	if err != nil || !present || canonicalNote != wantNote {
		t.Errorf("persisted canonical HumanNote = %q (present=%t, err=%v), want %q", canonicalNote, present, err, wantNote)
	}
	if sessionURLPresent(meta, urlID) {
		t.Errorf("persisted SessionURLs still holds %q after urls/remove: %+v", urlID, meta.SessionURLs)
	}

	status, err := clientRequest[appwire.MutationStatusResponse](ctx, client, appwire.MethodEvenerMutationStatus, appwire.MutationStatusParams{
		Ref:               ref,
		ClientMutationIDs: []string{noteID, "hub-live-urls-remove"},
	})
	if err != nil {
		t.Fatalf("evener/mutation/status through the hub: %v", err)
	}
	receiptsByID := func() map[string]appwire.MutationReceipt {
		byID := make(map[string]appwire.MutationReceipt, len(status.Receipts))
		for _, receipt := range status.Receipts {
			byID[receipt.ClientMutationID] = receipt
		}
		return byID
	}
	testwait.Until(t, "human-note steering consumed at a turn boundary", func() bool {
		byID := receiptsByID()
		receipt, ok := byID[noteID]
		return ok && receipt.ProjectionState == appwire.MutationProjectionReflected
	})
	byID := receiptsByID()
	for _, id := range []string{noteID, "hub-live-urls-remove"} {
		receipt, ok := byID[id]
		if !ok {
			t.Errorf("evener/mutation/status omits the live human receipt %q: %+v", id, status.Receipts)
			continue
		}
		if receipt.ProjectionState != appwire.MutationProjectionReflected {
			t.Errorf("receipt %q projection = %q, want reflected", id, receipt.ProjectionState)
		}
		if receipt.Disposition != appwire.MutationDispositionReplayed {
			t.Errorf("receipt %q disposition = %q, want replayed", id, receipt.Disposition)
		}
	}
}

// TestHubACPMCPHumanSurfacesAnswerOnFailedResume pins the history-only resume:
// an opted-in ACP root whose harness cannot restore its session still serves
// its saved whiteboard through the hub read, and its note and URL handlers
// still answer so the saved notes stay human-editable.
func TestHubACPMCPHumanSurfacesAnswerOnFailedResume(t *testing.T) {
	stack, state, installed := bootACPMPCHubStack(t, true, "acp-wire-resumable-peer")
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref, _, sessionID, _ := startACPMPCHubThread(ctx, t, client, stack)
	projectStateDir := acpSessionProjectDir(t, state, sessionID)
	waitACPMPCMetaSettled(t, projectStateDir, sessionID)

	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
		t.Fatalf("shut down the live ACP owner: %v", err)
	}
	testwait.Until(t, "the live ACP owner retired", func() bool {
		entries, err := rendezvous.ListStrict(filepath.Join(stack.home, "state", "evener", "run"))
		return err == nil && len(entries) == 0
	})

	// With no owner running, seed the saved whiteboard a live human edit would
	// have left in the session metadata.
	const savedNote = "Saved: keep this.\nNext: edit after resume."
	const savedURLID = "hub-resume-url"
	seedACPMPCMeta(t, projectStateDir, sessionID, func(meta *schema.SessionMeta) {
		meta.HumanNote = savedNote
		meta.SessionURLs = append(meta.SessionURLs, schema.SessionURL{ID: savedURLID, URL: "https://example.invalid/hub-resume"})
	})
	// A harness that advertises no session resume makes the worker's resume
	// fail after it has bound the surfaces; the owner keeps serving history.
	writeACPMPCHarnessProfile(t, state, installed, "acp-wire-peer", true)
	resumed, err := clientRequest[appwire.ThreadResumeResponse](ctx, client, appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref})
	if err != nil {
		t.Fatalf("resume the opted-in ACP root through the hub: %v", err)
	}
	if resumed.Thread.Evener.Failure == nil {
		t.Fatalf("resumed thread carries no harness failure envelope: %+v", resumed.Thread.Evener)
	}

	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
	if err != nil {
		t.Errorf("thread/read on the history-only resume: %v", err)
	} else if read.Thread.Evener.HumanNote != savedNote {
		t.Errorf("thread/read HumanNote = %q, want the persisted %q", read.Thread.Evener.HumanNote, savedNote)
	}

	note, err := client.NotesHumanSet(ctx, appwire.NotesHumanSetParams{
		Ref:                ref,
		ExpectedInstanceID: sessionID,
		ClientMutationID:   "hub-resume-note",
		Note:               "Edited after resume.",
	})
	if err != nil {
		t.Errorf("notes/human/set on the history-only resume: %v", err)
	} else if note.Note != "Edited after resume." {
		t.Errorf("notes/human/set answered %q, want the submitted %q", note.Note, "Edited after resume.")
	}
	if _, err := client.UrlsRemove(ctx, appwire.UrlsRemoveParams{
		Ref:                ref,
		ExpectedInstanceID: sessionID,
		ClientMutationID:   "hub-resume-urls-remove",
		ID:                 savedURLID,
	}); err != nil {
		t.Errorf("urls/remove on the history-only resume: %v", err)
	}
}

// TestHubACPMCPHumanSurfacesAbsentWithoutOptIn is the control: a live ACP
// root whose profile did not opt in keeps today's behavior, where the hub's
// shared-notes relay has no surface to reach.
func TestHubACPMCPHumanSurfacesAbsentWithoutOptIn(t *testing.T) {
	stack, _, _ := bootACPMPCHubStack(t, false, "acp-wire-peer")
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref, owner, _, _ := startACPMPCHubThread(ctx, t, client, stack)

	if _, err := client.NotesHumanSet(ctx, appwire.NotesHumanSetParams{
		Ref:                ref,
		ExpectedInstanceID: owner,
		ClientMutationID:   "hub-control-note",
		Note:               "must not land",
	}); err == nil {
		t.Error("notes/human/set succeeded on a live ACP root that did not opt in")
	}
	if _, err := client.UrlsRemove(ctx, appwire.UrlsRemoveParams{
		Ref:                ref,
		ExpectedInstanceID: owner,
		ClientMutationID:   "hub-control-urls-remove",
		ID:                 "absent",
	}); err == nil {
		t.Error("urls/remove succeeded on a live ACP root that did not opt in")
	}
}

func TestHubACPPermissionReachesOwningWorker(t *testing.T) {
	const ref = "local:workspace"
	daemon := server.NewServer(server.ServerConfig{})
	identity, err := server.PrepareAppIdentityForRef("local", "instance", ref, "")
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity, nil)
	card := appwire.ACPPermission{RequestID: "boot.18", Options: []appwire.ACPPermissionOption{{OptionID: "allow-this:42"}}}
	daemon.SetACPPermissions([]appwire.ACPPermission{card})
	results := make(chan [2]string, 1)
	daemon.SetACPPermissionResolver(func(id, option string) error { results <- [2]string{id, option}; return nil })
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	defer upstream.Close()
	registry := appsource.NewRegistry()
	registry.Add(appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{SourceID: "local", ThreadID: "instance", SessionID: "instance", WorkspaceRef: ref, Endpoint: upstream.URL, Protocol: appwire.ProtocolVersion}}}
	}, http.DefaultClient))
	client := dialHubClientForConfig(t, hubcore.WebConfig{}, registry)
	p := appwire.ACPPermissionResolveParams{Ref: ref, RequestID: card.RequestID, OptionID: card.Options[0].OptionID}
	if err := client.Request(t.Context(), appwire.MethodEvenerACPPermissionResolve, p, nil); err != nil {
		t.Fatal(err)
	}
	if got := <-results; got != [2]string{p.RequestID, p.OptionID} {
		t.Fatalf("reply %v", got)
	}
}

func hubPromptTexts(t *testing.T, dir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "prompt-texts.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var text string
		if err := json.Unmarshal([]byte(line), &text); err != nil {
			t.Fatalf("prompt text line %q: %v", line, err)
		}
		texts = append(texts, text)
	}
	return texts
}

func awaitHubPromptsThroughACP(t *testing.T, dir string, want ...string) {
	t.Helper()
	testwait.Until(t, "ACP prompts through the hub", func() bool {
		got := hubPromptTexts(t, dir)
		if len(got) != len(want) {
			return false
		}
		for i := range want {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	})
}

func awaitACPHubIdle(ctx context.Context, t *testing.T, client *appwire.Client, ref string) appwire.Thread {
	t.Helper()
	var row appwire.Thread
	testwait.Until(t, "ACP thread idle through the hub", func() bool {
		read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
		if err != nil {
			return false
		}
		row = read.Thread
		return row.Status.Type == appwire.ThreadStatusIdle
	})
	return row
}

func TestHubACPQueueSteerAndDrainForwarding(t *testing.T) {
	stack, _, _ := bootACPMPCHubStack(t, false, "acp-wire-queue-peer")
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	ref, owner, _, _ := startACPMPCHubThread(ctx, t, client, stack)
	awaitACPHubIdle(ctx, t, client, ref)
	base := []string{"acp-mcp-human-surfaces"}

	hold := func(key, token string) {
		t.Helper()
		if _, err := client.TurnStart(ctx, appwire.TurnStartParams{
			Ref: ref, ExpectedInstanceID: owner, ClientMutationID: key,
			Input: []appwire.InputItem{{Type: "text", Text: "hold:" + token}},
		}); err != nil {
			t.Fatalf("start held turn: %v", err)
		}
		base = append(base, "hold:"+token)
		awaitHubPromptsThroughACP(t, stack.workDir, base...)
	}
	release := func(token string, extra ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(stack.workDir, "release-"+token), []byte("1"), 0600); err != nil {
			t.Fatal(err)
		}
		base = append(base, extra...)
		awaitHubPromptsThroughACP(t, stack.workDir, base...)
		awaitACPHubIdle(ctx, t, client, ref)
	}
	queueState := func() appwire.QueueState {
		t.Helper()
		read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
		if err != nil {
			t.Fatalf("thread/read queue: %v", err)
		}
		return read.Thread.Evener.Queue
	}
	sendQueue := func(key, text string) {
		t.Helper()
		if _, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
			Ref: ref, ExpectedInstanceID: owner, ClientMutationID: key,
			Input: []appwire.InputItem{{Type: "text", Text: text}},
		}); err != nil {
			t.Fatalf("turn/queue through hub: %v", err)
		}
	}
	awaitQueue := func(depth int, preview ...string) appwire.QueueState {
		t.Helper()
		var queue appwire.QueueState
		testwait.Until(t, "ACP queue state through the hub", func() bool {
			queue = queueState()
			if queue.Depth != depth || len(queue.Preview) != len(preview) {
				return false
			}
			for i := range preview {
				if queue.Preview[i] != preview[i] {
					return false
				}
			}
			return true
		})
		return queue
	}

	hold("hub-hold-1", "one")
	sendQueue("hub-queue-1", "queued through hub")
	if _, err := clientRequest[appwire.TurnSteerResponse](ctx, client, appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "hub-steer-1",
		Input: []appwire.InputItem{{Type: "text", Text: "steered through hub"}},
	}); err != nil {
		t.Fatalf("turn/steer through hub: %v", err)
	}
	awaitQueue(1, "queued through hub")
	release("one", "queued through hub\n\nsteered through hub")

	hold("hub-hold-2", "two")
	sendQueue("hub-queue-2", "drain one")
	sendQueue("hub-queue-3", "drain two")
	queue := awaitQueue(2, "drain one", "drain two")
	if _, err := clientRequest[appwire.TurnDrainAsSteerResponse](ctx, client, appwire.MethodTurnDrainAsSteer, appwire.TurnDrainAsSteerParams{
		Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "hub-drain-1", ExpectedQueueRevision: queue.Revision,
	}); err != nil {
		t.Fatalf("turn/drainAsSteer through hub: %v", err)
	}
	awaitQueue(0)
	release("two", "drain one\n\ndrain two")

	hold("hub-hold-3", "three")
	sendQueue("hub-queue-4", "promote keep")
	sendQueue("hub-queue-5", "promote now")
	queue = awaitQueue(2, "promote keep", "promote now")
	if _, err := clientRequest[appwire.TurnPromoteQueuedAsSteerResponse](ctx, client, appwire.MethodTurnPromoteQueuedAsSteer, appwire.TurnPromoteQueuedAsSteerParams{
		Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "hub-promote-1", Index: 1, ExpectedEntryID: queue.IDs[1],
	}); err != nil {
		t.Fatalf("turn/promoteQueuedAsSteer through hub: %v", err)
	}
	awaitQueue(1, "promote keep")
	release("three", "promote keep\n\npromote now")

	hold("hub-hold-4", "four")
	sendQueue("hub-queue-6", "cancel me")
	sendQueue("hub-queue-7", "keep me")
	queue = awaitQueue(2, "cancel me", "keep me")
	if _, err := client.TurnCancelQueued(ctx, appwire.TurnCancelQueuedParams{
		Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "hub-cancel-1", Index: 0, ExpectedEntryID: queue.IDs[0],
	}); err != nil {
		t.Fatalf("turn/cancelQueued through hub: %v", err)
	}
	awaitQueue(1, "keep me")
	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read provenance: %v", err)
	}
	if read.Thread.Evener.ConversationProvenance == nil || !slices.Contains(read.Thread.Evener.ConversationProvenance.RetiredInputs, "client:hub-queue-6") {
		t.Fatalf("ACP conversation provenance after cancel = %+v, want canceled queue input retired", read.Thread.Evener.ConversationProvenance)
	}
	release("four", "keep me")
}
