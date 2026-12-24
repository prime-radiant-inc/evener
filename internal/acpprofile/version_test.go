package acpprofile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func versionProbe(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "agent")
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVersionProbesTheAgentStandardFlag(t *testing.T) {
	path := versionProbe(t, "#!/bin/sh\n[ \"$1\" = --version ] && printf 'cli 1.2.3\\nextra\\n'\n")
	if got := (Profile{ID: "pi", agentPath: path}).Version(t.Context()); got != "cli 1.2.3" {
		t.Fatalf("Version = %q", got)
	}
}

func TestVersionDegradesToNoVersion(t *testing.T) {
	for name, body := range map[string]string{
		"fails":  "#!/bin/sh\nexit 7\n",
		"silent": "#!/bin/sh\nexit 0\n",
		"slow":   blockingProbeBody(t),
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			if got := (Profile{ID: "pi", agentPath: versionProbe(t, body)}).Version(t.Context()); got != "" {
				t.Fatalf("Version = %q, want no version", got)
			}
			if name == "slow" {
				if elapsed := time.Since(start); elapsed > 4*time.Second {
					t.Fatalf("version probe outlived its bound: %v", elapsed)
				}
			}
		})
	}
	if got := (Profile{ID: "pi", agentPath: filepath.Join(t.TempDir(), "absent")}).Version(t.Context()); got != "" {
		t.Fatalf("absent agent version = %q", got)
	}
}

// TestVersionRunsInTheProfileEnvironment pins that the probe is a vendor
// invocation like any other: Evener's own environment never reaches the
// child, and the inherited PATH holds only absolute entries.
func TestVersionRunsInTheProfileEnvironment(t *testing.T) {
	t.Setenv("EVENER_HUB_TOKEN", "hub-secret")
	t.Setenv("EVENER_LAUNCH_TOKEN", "launch-secret")
	t.Setenv("PATH", t.TempDir()+string(os.PathListSeparator)+"relative/bin")
	path := versionProbe(t, "#!/bin/sh\n"+
		"[ -n \"$EVENER_HUB_TOKEN\" ] && { echo leaked-token; exit 0; }\n"+
		"[ -n \"$EVENER_LAUNCH_TOKEN\" ] && { echo leaked-launch-token; exit 0; }\n"+
		"case \":$PATH:\" in *:relative/bin:*) echo leaked-relative-path;; *) echo ok;; esac\n")
	if got := (Profile{ID: "pi", agentPath: path}).Version(t.Context()); got != "ok" {
		t.Fatalf("version probe environment = %q, want ok", got)
	}
}

// TestVersionRunsInADisposableWorkingDirectory pins that the probe never
// inherits the hub's own working directory, and that its directory does not
// outlive the probe.
func TestVersionRunsInADisposableWorkingDirectory(t *testing.T) {
	got := (Profile{ID: "pi", agentPath: versionProbe(t, "#!/bin/sh\npwd\n")}).Version(t.Context())
	if got == "" {
		t.Fatal("no working directory reported")
	}
	if wd, err := os.Getwd(); err == nil && got == wd {
		t.Fatalf("probe ran in the hub working directory %q", got)
	}
	if _, err := os.Stat(got); !os.IsNotExist(err) {
		t.Fatalf("probe working directory survived: %q", got)
	}
}

// TestVersionReportsOnlyStandardOutput pins the probe against agents that warn
// on stderr: a diagnostic line is not a version.
func TestVersionReportsOnlyStandardOutput(t *testing.T) {
	path := versionProbe(t, "#!/bin/sh\necho 9.9.9 >&2\necho 1.2.3\n")
	if got := (Profile{ID: "pi", agentPath: path}).Version(t.Context()); got != "1.2.3" {
		t.Fatalf("Version = %q, want the standard-output line", got)
	}
}

// TestVersionBoundsProbeOutput pins that an agent that floods stdout cannot
// make the probe hold an unbounded string.
func TestVersionBoundsProbeOutput(t *testing.T) {
	path := versionProbe(t, "#!/bin/sh\ni=0\nwhile [ $i -lt 5000 ]; do printf a; i=$((i+1)); done\necho\n")
	got := (Profile{ID: "pi", agentPath: path}).Version(t.Context())
	if len(got) == 0 || len(got) > versionProbeOutput {
		t.Fatalf("version length = %d, want at most %d", len(got), versionProbeOutput)
	}
}

// TestVersionProbesTheManualRecipeAgent pins that a commandless manual row
// probes the recipe's underlying agent, never the connector its command runs.
func TestVersionProbesTheManualRecipeAgent(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	for name, probe := range map[string]string{
		"codex-acp": versionProbe(t, "#!/bin/sh\necho connector-9.9.9\n"),
		"codex":     versionProbe(t, "#!/bin/sh\necho agent-1.2.3\n"),
	} {
		if err := os.Symlink(probe, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	writeRegistry(t, root, "[[harness]]\nid='codex'\n")

	p, err := Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Version(t.Context()); got != "agent-1.2.3" {
		t.Fatalf("commandless manual codex version = %q, want agent-1.2.3", got)
	}
}

// TestVersionSkipsAnExplicitManualCommand pins that an explicit manual
// connector command identifies no underlying agent, so its version is not
// reported.
func TestVersionSkipsAnExplicitManualCommand(t *testing.T) {
	root := t.TempDir()
	path := versionProbe(t, "#!/bin/sh\necho manual-1\n")
	writeRegistry(t, root, "[[harness]]\nid='codex'\ncommand='"+path+"'\n")

	p, err := Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Version(t.Context()); got != "" {
		t.Fatalf("explicit manual command version = %q, want none", got)
	}
}

// TestVersionProbesAnExplicitNativeRecipeOverride pins that a manual override
// of a native recipe names the recipe's agent, so its version is probed.
func TestVersionProbesAnExplicitNativeRecipeOverride(t *testing.T) {
	root := t.TempDir()
	command := versionProbe(t, "#!/bin/sh\necho native-4.5.6\n")
	writeRegistry(t, root, "[[harness]]\nid='opencode'\ncommand='"+command+"'\n")

	p, err := Lookup(root, "opencode")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Version(t.Context()); got != "native-4.5.6" {
		t.Fatalf("explicit native recipe version = %q, want native-4.5.6", got)
	}
}

func TestVersionSkipsAnEmptyPath(t *testing.T) {
	if got := (Profile{ID: "pi"}).Version(t.Context()); got != "" {
		t.Fatalf("empty profile version = %q", got)
	}
}

func TestPiVersionSupportsFullMode(t *testing.T) {
	cases := []struct {
		raw       string
		supported bool
		parsed    bool
	}{
		{raw: "1.10.0", supported: true, parsed: true},
		{raw: "1.10.4", supported: true, parsed: true},
		{raw: "2.0.0", supported: true, parsed: true},
		{raw: "pi v1.10.0", supported: true, parsed: true},
		{raw: "@mariozechner/pi-coding-agent 1.12.3", supported: true, parsed: true},
		{raw: "1.9.9", supported: false, parsed: true},
		{raw: "0.85.1", supported: false, parsed: true},
		{raw: "pi v0.9.5-beta.1", supported: false, parsed: true},
		{raw: "", supported: true, parsed: false},
		{raw: "dev-local-build", supported: true, parsed: false},
	}
	for _, tc := range cases {
		supported, parsed := PiVersionSupportsFullMode(tc.raw)
		if supported != tc.supported || parsed != tc.parsed {
			t.Errorf("PiVersionSupportsFullMode(%q) = (%v, %v), want (%v, %v)",
				tc.raw, supported, parsed, tc.supported, tc.parsed)
		}
	}
}

func TestCheckPiFullModeVersion(t *testing.T) {
	oldPi := versionProbe(t, "#!/bin/sh\necho 'pi 0.9.5'\n")
	err := CheckPiFullModeVersion(t.Context(), oldPi, os.Environ())
	unsupported, ok := errors.AsType[*PiVersionUnsupportedError](err)
	if !ok {
		t.Fatalf("CheckPiFullModeVersion(0.9.5) = %v, want *PiVersionUnsupportedError", err)
	}
	if unsupported.Detected != "pi 0.9.5" || unsupported.Minimum != PiFullModeMinVersion {
		t.Fatalf("unexpected PiVersionUnsupportedError: %+v", unsupported)
	}

	newPi := versionProbe(t, "#!/bin/sh\necho 'pi 1.10.0'\n")
	if err := CheckPiFullModeVersion(t.Context(), newPi, os.Environ()); err != nil {
		t.Fatalf("CheckPiFullModeVersion(1.10.0) = %v, want nil", err)
	}

	devPi := versionProbe(t, "#!/bin/sh\necho 'dev-build'\n")
	if err := CheckPiFullModeVersion(t.Context(), devPi, os.Environ()); err != nil {
		t.Fatalf("CheckPiFullModeVersion(dev-build) = %v, want nil", err)
	}
}
