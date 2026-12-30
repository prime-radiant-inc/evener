package hub

import (
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/credentials"
)

// captureEnvEvenerScript is a fake `evener` that records the environment the
// hub handed it and then registers a rendezvous entry.
func captureEnvEvenerScript(envOut string) string {
	return fmt.Sprintf(`#!/bin/sh
if [ "$1" = "serve" ]; then
  env > %q
  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
  sleep 1
  exit 0
fi
exit 2
`, envOut)
}

// installHarnessAdapter writes an installed-but-never-executed ACP adapter so a
// manual harness row resolves through acpprofile.Lookup.
func installHarnessAdapter(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeHarnessRegistry(t *testing.T, root, body string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// envEntryValue reports one variable's value and whether the spawned env
// carried it at all. Presence matters: an explicitly-empty tri-state value is
// forwarded as KEY=, not dropped.
func envEntryValue(t *testing.T, envOut, key string) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read spawned env: %v", err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok && k == key {
			return v, true
		}
	}
	return "", false
}

func unsetLaunchConfigRoot(t *testing.T) {
	t.Helper()
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	if err := os.Unsetenv("EVENER_LAUNCH_CONFIG_ROOT"); err != nil {
		t.Fatal(err)
	}
}

// envCaptureRuntime builds a hubRuntime whose loadProviders() has run and whose
// spawner launches the env-capturing fake evener for an ACP harness.
func envCaptureRuntime(t *testing.T, harnessBody string) (*hubRuntime, string) {
	t.Helper()
	root := t.TempDir()
	stateRoot := filepath.Join(root, "state")
	t.Setenv("XDG_STATE_HOME", stateRoot)
	t.Setenv("EVENER_PROVIDERS_CONFIG", filepath.Join(root, "providers.toml"))
	t.Setenv("EVENER_CREDENTIALS_CONFIG", filepath.Join(root, "credentials.toml"))
	writeHarnessRegistry(t, filepath.Join(stateRoot, "evener"), harnessBody)

	envOut := filepath.Join(root, "env.out")
	binary := filepath.Join(root, "fake-evener")
	writeFakeEvener(t, binary, captureEnvEvenerScript(envOut))

	r := &hubRuntime{
		opts: hubOptions{evenerBinary: binary},
		deps: mainDeps{
			loadCredentials: func(string) (*credentials.Store, error) { return &credentials.Store{}, nil },
			loadRegistry:    hermeticRegistryLoader,
		},
		stderr: io.Discard,
	}
	r.cfg = DefaultConfig()
	r.cfg.SpawnTimeout = 2 * time.Second
	r.runDir = filepath.Join(root, "run")
	if err := r.loadProviders(); err != nil {
		t.Fatalf("loadProviders: %v", err)
	}
	return r, envOut
}

func singleFixtureHarness(t *testing.T) string {
	t.Helper()
	adapter := installHarnessAdapter(t, t.TempDir(), "fixture-acp")
	return fmt.Sprintf("[[harness]]\nid='fixture'\ncommand=%q\nargs=[]\n", adapter)
}

// TestHubSpawnerForwardsLaunchConfigRoot pins that a hub worker forwards the
// paired launch-config root to the sessions it spawns: the resolved absolute
// default when the root is unset, and explicitly-empty when the operator turned
// the user layer off.
func TestHubSpawnerForwardsLaunchConfigRoot(t *testing.T) {
	t.Run("XDG config home", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		xdg := filepath.Join(t.TempDir(), "config")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		unsetLaunchConfigRoot(t)
		r, envOut := envCaptureRuntime(t, singleFixtureHarness(t))
		if _, err := r.spawner.Spawn(t.Context(), hubcore.SpawnRequest{
			ACPHarness: "fixture",
			WorkingDir: t.TempDir(),
			StateDir:   t.TempDir(),
		}); err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		want := filepath.Join(xdg, "evener")
		got, ok := envEntryValue(t, envOut, "EVENER_LAUNCH_CONFIG_ROOT")
		if !ok || got != want {
			t.Fatalf("EVENER_LAUNCH_CONFIG_ROOT present=%v value=%q, want %q", ok, got, want)
		}
	})

	t.Run("HOME fallback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "unused"))
		if err := os.Unsetenv("XDG_CONFIG_HOME"); err != nil {
			t.Fatal(err)
		}
		unsetLaunchConfigRoot(t)
		r, envOut := envCaptureRuntime(t, singleFixtureHarness(t))
		if _, err := r.spawner.Spawn(t.Context(), hubcore.SpawnRequest{
			ACPHarness: "fixture",
			WorkingDir: t.TempDir(),
			StateDir:   t.TempDir(),
		}); err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		want := filepath.Join(home, ".config", "evener")
		got, ok := envEntryValue(t, envOut, "EVENER_LAUNCH_CONFIG_ROOT")
		if !ok || got != want {
			t.Fatalf("EVENER_LAUNCH_CONFIG_ROOT present=%v value=%q, want %q", ok, got, want)
		}
	})

	t.Run("explicit empty means no user layer", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
		r, envOut := envCaptureRuntime(t, singleFixtureHarness(t))
		if _, err := r.spawner.Spawn(t.Context(), hubcore.SpawnRequest{
			ACPHarness: "fixture",
			WorkingDir: t.TempDir(),
			StateDir:   t.TempDir(),
		}); err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		got, ok := envEntryValue(t, envOut, "EVENER_LAUNCH_CONFIG_ROOT")
		if !ok || got != "" {
			t.Fatalf("EVENER_LAUNCH_CONFIG_ROOT present=%v value=%q, want present with an empty value", ok, got)
		}
	})

	t.Run("Resume forwards the root", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		xdg := filepath.Join(t.TempDir(), "config")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		unsetLaunchConfigRoot(t)
		r, envOut := envCaptureRuntime(t, singleFixtureHarness(t))
		previous := resumeRendezvousTimeout
		resumeRendezvousTimeout = 3 * time.Second
		t.Cleanup(func() { resumeRendezvousTimeout = previous })
		if _, err := r.spawner.Resume(t.Context(), hubcore.ResumeRequest{
			ACPHarness: "fixture",
			SessionID:  identifier.MustNewSessionID(),
			WorkingDir: t.TempDir(),
			StateDir:   t.TempDir(),
		}); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		want := filepath.Join(xdg, "evener")
		got, ok := envEntryValue(t, envOut, "EVENER_LAUNCH_CONFIG_ROOT")
		if !ok || got != want {
			t.Fatalf("EVENER_LAUNCH_CONFIG_ROOT present=%v value=%q, want %q", ok, got, want)
		}
	})
}

// TestHubLaunchConfigRoot pins the tri-state EVENER_LAUNCH_CONFIG_ROOT contract
// startup applies before the hub spawns anything: a relative value is refused
// instead of silently dropping to the no-user-layer state (which would skip
// launch.toml's sandbox policy), set-and-empty disables the user layer, an
// absolute value is forwarded, and unset resolves the default absolute root.
func TestHubLaunchConfigRoot(t *testing.T) {
	t.Run("relative value is refused", func(t *testing.T) {
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "relative/config/root")
		root, noUserLayer, err := (&hubRuntime{}).hubLaunchConfigRoot()
		if err == nil {
			t.Fatalf("relative EVENER_LAUNCH_CONFIG_ROOT resolved to (%q, %v) with no error, want a refusal", root, noUserLayer)
		}
	})

	t.Run("startup refuses a relative root", func(t *testing.T) {
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "relative/config/root")
		r := &hubRuntime{stderr: io.Discard}
		if err := r.loadProviders(); err == nil {
			t.Fatal("loadProviders accepted a relative EVENER_LAUNCH_CONFIG_ROOT")
		}
	})

	t.Run("explicitly empty disables the user layer", func(t *testing.T) {
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
		root, noUserLayer, err := (&hubRuntime{}).hubLaunchConfigRoot()
		if err != nil || root != "" || !noUserLayer {
			t.Fatalf("explicit empty = (%q, %v, %v), want (\"\", true, nil)", root, noUserLayer, err)
		}
	})

	t.Run("unset resolves the absolute default", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		xdg := filepath.Join(t.TempDir(), "config")
		t.Setenv("XDG_CONFIG_HOME", xdg)
		unsetLaunchConfigRoot(t)
		root, noUserLayer, err := (&hubRuntime{}).hubLaunchConfigRoot()
		if err != nil {
			t.Fatalf("unset EVENER_LAUNCH_CONFIG_ROOT: %v", err)
		}
		if want := filepath.Join(xdg, "evener"); root != want || noUserLayer {
			t.Fatalf("unset = (%q, %v), want (%q, false)", root, noUserLayer, want)
		}
	})

	t.Run("unset with no resolvable root disables the user layer", func(t *testing.T) {
		t.Setenv("HOME", "home") // relative: names no home
		t.Setenv("XDG_CONFIG_HOME", "")
		if err := os.Unsetenv("XDG_CONFIG_HOME"); err != nil {
			t.Fatal(err)
		}
		unsetLaunchConfigRoot(t)
		root, noUserLayer, err := (&hubRuntime{}).hubLaunchConfigRoot()
		if err != nil || root != "" || !noUserLayer {
			t.Fatalf("unresolvable default = (%q, %v, %v), want (\"\", true, nil)", root, noUserLayer, err)
		}
	})

	t.Run("absolute value is forwarded", func(t *testing.T) {
		abs := filepath.Join(t.TempDir(), "config")
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", abs)
		root, noUserLayer, err := (&hubRuntime{}).hubLaunchConfigRoot()
		if err != nil || root != abs || noUserLayer {
			t.Fatalf("absolute value = (%q, %v, %v), want (%q, false, nil)", root, noUserLayer, err, abs)
		}
	})
}

// TestBuildWebKeepsThePersonalAgentsDocOnTheUserConfigRoot pins that an
// absolute EVENER_LAUNCH_CONFIG_ROOT overrides only the launch settings:
// Settings' AGENTS.md editor and every spawn's --agents-doc still live under
// the host user config root, and an unresolvable user root yields no personal
// doc rather than the launch override.
func TestBuildWebKeepsThePersonalAgentsDocOnTheUserConfigRoot(t *testing.T) {
	build := func(t *testing.T) (*WebServer, func()) {
		t.Helper()
		r, _ := envCaptureRuntime(t, singleFixtureHarness(t))
		r.cfg.HubStateRoot = t.TempDir()
		return r.buildWeb(nil, "test-host")
	}

	t.Run("absolute launch override", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("HOME", t.TempDir())
		launchRoot := filepath.Join(t.TempDir(), "launch")
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)
		spawner := &recordingSpawner{}
		web, closeWeb := build(t)
		defer closeWeb()

		want := filepath.Join(xdg, "evener", "AGENTS.md")
		if got := hubAgentsDocPath(web.cfg); got != want {
			t.Fatalf("hubAgentsDocPath = %q, want the user config root's %q", got, want)
		}
		if got := hubLaunchConfigRoot(web.cfg); got != launchRoot {
			t.Fatalf("hubLaunchConfigRoot = %q, want the launch override %q", got, launchRoot)
		}

		srv := httptest.NewUnstartedServer(nil)
		srv.Config.Handler = web.Handler()
		srv.Start()
		defer srv.Close()
		client := dialHubRPCInitialized(t, srv)

		var got appwire.AgentsDocResponse
		if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &got); err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.Path != want {
			t.Fatalf("settings get path = %q, want %q", got.Path, want)
		}
		const content = "# mine\n"
		if err := client.Request(context.Background(), appwire.MethodEvenerSettingsAgentsDocSet, appwire.AgentsDocSetParams{Content: content}, &got); err != nil {
			t.Fatalf("set: %v", err)
		}
		if onDisk, err := os.ReadFile(want); err != nil || string(onDisk) != content {
			t.Fatalf("read back = (%q, %v), want the saved content", onDisk, err)
		}

		cfg := web.cfg
		cfg.Spawner = spawner
		if _, err := hubThreadStart(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
			CWD:   t.TempDir(),
			Model: "openai/gpt-5",
		}); err != nil {
			t.Fatalf("ThreadStart: %v", err)
		}
		spawns := spawner.Spawns()
		if len(spawns) != 1 {
			t.Fatalf("spawn calls = %d, want 1", len(spawns))
		}
		if spawns[0].AgentsDocPath != want {
			t.Fatalf("spawn AgentsDocPath = %q, want %q", spawns[0].AgentsDocPath, want)
		}
		if args := buildSpawnArgs(spawns[0]); !slicesContainOrderedFlag(args, "--agents-doc", want) {
			t.Fatalf("spawn args = %v, want --agents-doc %q", args, want)
		}
	})

	t.Run("no resolvable user root", func(t *testing.T) {
		t.Setenv("HOME", "home") // relative: names no home
		t.Setenv("XDG_CONFIG_HOME", "")
		launchRoot := filepath.Join(t.TempDir(), "launch")
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", launchRoot)
		spawner := &recordingSpawner{}
		web, closeWeb := build(t)
		defer closeWeb()

		if got := hubAgentsDocPath(web.cfg); got != "" {
			t.Fatalf("hubAgentsDocPath = %q, want no personal doc when no user config root resolves", got)
		}
		if got := hubLaunchConfigRoot(web.cfg); got != launchRoot {
			t.Fatalf("hubLaunchConfigRoot = %q, want the launch override %q", got, launchRoot)
		}

		cfg := web.cfg
		cfg.Spawner = spawner
		if _, err := hubThreadStart(context.Background(), cfg, appsource.NewRegistry(), appwire.ThreadStartParams{
			CWD:   t.TempDir(),
			Model: "openai/gpt-5",
		}); err != nil {
			t.Fatalf("ThreadStart: %v", err)
		}
		spawns := spawner.Spawns()
		if len(spawns) != 1 {
			t.Fatalf("spawn calls = %d, want 1", len(spawns))
		}
		if spawns[0].AgentsDocPath != "" {
			t.Fatalf("spawn AgentsDocPath = %q, want none when no user config root resolves", spawns[0].AgentsDocPath)
		}
		if args := buildSpawnArgs(spawns[0]); slices.Contains(args, "--agents-doc") {
			t.Fatalf("spawn args = %v, want no --agents-doc", args)
		}
	})
}

// A running command's sandbox masks only files that exist, so the hub's key is
// there before the hub starts any session.
func TestLoadProvidersCreatesTheEndpointFingerprintKey(t *testing.T) {
	r, _ := envCaptureRuntime(t, "")
	info, err := os.Stat(filepath.Join(r.hubReg.Get().StateRoot(), endpointFingerprintKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("key mode = %04o, want owner-only", info.Mode().Perm())
	}
}

// TestHubLaunchConfigRootSet covers the path where cfg.LaunchConfigRoot is set.
func TestHubLaunchConfigRootSet(t *testing.T) {
	cfg := hubcore.WebConfig{LaunchConfigRoot: "/custom/config"}
	got := hubLaunchConfigRoot(cfg)
	if got != "/custom/config" {
		t.Fatalf("expected '/custom/config', got %q", got)
	}
}

// TestHubLaunchConfigRootUnset covers the fallback path.
func TestHubLaunchConfigRootUnset(t *testing.T) {
	cfg := hubcore.WebConfig{}
	got := hubLaunchConfigRoot(cfg)
	if got != userdirs.DefaultConfigRoot() {
		t.Fatalf("expected default config root %q, got %q", userdirs.DefaultConfigRoot(), got)
	}
}

// With only relative HOME and XDG_CONFIG_HOME no default root resolves, so
// launchconfig applies no user-level layer rather than one under the working
// directory.
func TestHubLaunchConfigRootUnsetWithoutConfigRoot(t *testing.T) {
	t.Setenv("HOME", "home")
	t.Setenv("XDG_CONFIG_HOME", "xdg")
	if got := hubLaunchConfigRoot(hubcore.WebConfig{}); got != "" {
		t.Fatalf("hubLaunchConfigRoot = %q, want no root", got)
	}
}
