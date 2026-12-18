package acpprofile

import (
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
		"slow":   "#!/bin/sh\nsleep 5\necho 1.0.0\n",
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

// TestVersionProbesAManualCommand pins that a manual registry row, which
// resolves no operator agent path, still gets a version from its command.
func TestVersionProbesAManualCommand(t *testing.T) {
	path := versionProbe(t, "#!/bin/sh\necho manual-1\n")
	if got := (Profile{ID: "mine", Command: path}).Version(t.Context()); got != "manual-1" {
		t.Fatalf("manual command version = %q", got)
	}
}

func TestVersionSkipsAnEmptyPath(t *testing.T) {
	if got := (Profile{ID: "pi"}).Version(t.Context()); got != "" {
		t.Fatalf("empty profile version = %q", got)
	}
}
