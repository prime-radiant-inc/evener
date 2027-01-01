package hub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/rendezvous"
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
	if !slices.Equal(args, []string{"--addr", rendezvous.UnixListenAddr, "--dir", plan.workingDir, "--acp-harness", "fixture", "--daemon-idle-timeout", "0s"}) {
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
	want := []string{"--addr", rendezvous.UnixListenAddr, "--dir", plan.workingDir, "--acp-harness", "fixture", "--daemon-idle-timeout", "0s",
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
	if got != fmt.Sprintf("serve\n--addr\n%s\n--dir\n%s\n--state-dir\n%s\n--run-dir\n%s\n--acp-harness\nfixture\n--daemon-idle-timeout\n7m0s\n%s\n%s\n", rendezvous.UnixListenAddr, plan.workingDir, defaultState, run, home, os.Getenv("XDG_STATE_HOME")) {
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
