package acplaunch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
)

// registerMissingAgentPi enables the built-in pi row with its connector staged
// and no agent on PATH, the state Settings reports as a missing program.
func registerMissingAgentPi(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses-managed.toml"), []byte("enabled = [\"pi\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "pi-acp"), []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestDiagnoseMatchesSettingsFacts(t *testing.T) {
	root := registerMissingAgentPi(t)
	entry, found, err := acpprofile.Inspect(root, "pi")
	if err != nil || !found || entry.Missing == nil {
		t.Fatalf("Inspect = %+v, %v, %v; want a registered row with a missing program", entry, found, err)
	}

	d, ok := Diagnose(context.Background(), Input{
		Root: root, ID: "pi", Launcher: acpdiag.LauncherSession, WorkingDir: "/work",
		Err: errors.New("lookup failed"), Env: []string{"PATH=/usr/bin"}, Now: time.Unix(100, 0).UTC(),
	})
	if !ok {
		t.Fatal("Diagnose declined a failure")
	}
	if d.Class != acpdiag.ClassProgramMissing {
		t.Fatalf("Class = %q, want %q", d.Class, acpdiag.ClassProgramMissing)
	}
	if !reflect.DeepEqual(d.Resolution.Missing, entry.Missing) {
		t.Fatalf("Resolution.Missing = %+v, Inspect Missing = %+v", d.Resolution.Missing, entry.Missing)
	}
	if d.PATH != "/usr/bin" || d.Launcher != acpdiag.LauncherSession || d.WorkingDir != "/work" || d.ID != "pi" {
		t.Fatalf("diagnostic context wrong: %+v", d)
	}
}

func TestDiagnoseUnregisteredHarnessIsNotEnabled(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	d, ok := Diagnose(context.Background(), Input{Root: root, ID: "no-such-harness", Err: errors.New("lookup failed")})
	if !ok || d.Class != acpdiag.ClassNotEnabled {
		t.Fatalf("Diagnose = %+v, %v; want not_enabled", d, ok)
	}
}

func TestDiagnoseUnreadableRegistryNamesFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "acp-harnesses.toml")
	if err := os.WriteFile(path, []byte("this is = = not toml"), 0600); err != nil {
		t.Fatal(err)
	}
	d, ok := Diagnose(context.Background(), Input{Root: root, ID: "pi", Err: errors.New("lookup failed")})
	if !ok || d.Class != acpdiag.ClassRegistryUnreadable {
		t.Fatalf("Diagnose = %+v, %v; want registry_unreadable", d, ok)
	}
	if !strings.Contains(d.Resolution.RegistryError, path) {
		t.Fatalf("RegistryError %q does not name %s", d.Resolution.RegistryError, path)
	}
}

func TestDiagnoseCopiesLaunchFacts(t *testing.T) {
	root := t.TempDir()
	le := &acpclient.LaunchError{
		Step: acpclient.StepSessionNew, Elapsed: time.Second, Exit: acpclient.Exit{Code: 3, Confirmed: true},
		Peer: &acpclient.PeerError{Code: -32000, Message: "peer text"}, Stderr: "stderr text",
		InitializeName: "pi-acp", InitializeVersion: "0.0.35",
	}
	d, ok := Diagnose(context.Background(), Input{Root: root, ID: "x", Err: le})
	if !ok {
		t.Fatal("Diagnose declined a failure")
	}
	if d.Step != string(le.Step) || d.ElapsedMS != le.Elapsed.Milliseconds() || d.Exit != (acpdiag.Exit{Code: 3, Confirmed: true}) ||
		!reflect.DeepEqual(d.Peer, &acpdiag.PeerError{Code: -32000, Message: "peer text"}) ||
		d.Stderr != le.Stderr || d.InitializeName != "pi-acp" || d.InitializeVersion != "0.0.35" {
		t.Fatalf("launch facts not copied: %+v", d)
	}
	if d.AgentVersion != "" {
		t.Fatalf("AgentVersion %q set for an unresolved profile", d.AgentVersion)
	}
}

func TestDiagnoseScrubsTheAgentVersion(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	const token = "tokenvalue123"
	t.Setenv("PATH", bin)
	t.Setenv("OFFICE_TOKEN", token)
	if err := os.WriteFile(filepath.Join(bin, "codex-acp"), []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '\\033[31mv1 \\001 %s ' \"$OFFICE_TOKEN\"\n" +
		"i=0; while [ $i -lt 60 ]; do printf 'abcdefghi '; i=$((i+1)); done\necho\n"
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	registry := "[[harness]]\nid='codex'\nenv=['OFFICE_TOKEN']\n"
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	profile, err := acpprofile.Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}

	d, ok := Diagnose(context.Background(), Input{
		Root: root, ID: "codex", Profile: profile, Resolved: true, Err: errors.New("failed"), Env: os.Environ(),
	})
	if !ok {
		t.Fatal("Diagnose declined a failure")
	}
	if d.AgentVersion == "" {
		t.Fatal("AgentVersion is empty; the probe did not run")
	}
	if strings.ContainsAny(d.AgentVersion, "\x1b\x01") || strings.Contains(d.AgentVersion, token) {
		t.Fatalf("AgentVersion kept harness output: %q", d.AgentVersion)
	}
	if len(d.AgentVersion) > 256 || !utf8.ValidString(d.AgentVersion) {
		t.Fatalf("AgentVersion length %d, valid UTF-8 %v", len(d.AgentVersion), utf8.ValidString(d.AgentVersion))
	}
}

func TestDiagnoseSkipsCancellation(t *testing.T) {
	for _, err := range []error{nil, context.Canceled, errors.Join(errors.New("x"), context.Canceled)} {
		if _, ok := Diagnose(context.Background(), Input{Root: t.TempDir(), ID: "pi", Err: err}); ok {
			t.Fatalf("Diagnose produced a diagnostic for %v", err)
		}
	}
}

// A caller that asks to keep cancelled launches still gets a diagnostic for a
// cancellation, and none for a launch with no error.
func TestDiagnoseKeepsCancellationWhenAsked(t *testing.T) {
	for _, err := range []error{context.Canceled, errors.Join(errors.New("x"), context.Canceled)} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		d, ok := Diagnose(ctx, Input{Root: t.TempDir(), ID: "pi", Err: err, KeepCancelled: true})
		if !ok || d.Error == "" {
			t.Fatalf("Diagnose = %+v, %v for %v", d, ok, err)
		}
	}
	if _, ok := Diagnose(context.Background(), Input{Root: t.TempDir(), ID: "pi", KeepCancelled: true}); ok {
		t.Fatal("Diagnose produced a diagnostic for no error")
	}
}

func TestDiagnoseKeepsEvenerSideErrorAndNextStep(t *testing.T) {
	root := t.TempDir()
	d, ok := Diagnose(context.Background(), Input{Root: root, ID: "x", Err: errors.New("mcp setup failed: boom")})
	if !ok {
		t.Fatal("Diagnose declined a failure")
	}
	if d.Error != "mcp setup failed: boom" || d.NextStep == "" {
		t.Fatalf("Error %q NextStep %q", d.Error, d.NextStep)
	}
}

func TestDiagnoseNamesTheCommandOfAManualEntryThatDoesNotResolve(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte("[[harness]]\nid='mine'\ncommand='/absent/executable'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d, ok := Diagnose(context.Background(), Input{Root: root, ID: "mine", Err: errors.New("lookup failed")})
	if !ok || d.Class != acpdiag.ClassSpawnFailed || d.Resolution.Command != "/absent/executable" {
		t.Fatalf("Diagnose = %+v, %v", d, ok)
	}
}

// A spawn-step failure holds no process, so its rendering carries no exit. The
// initialize-step control shows the same exit does render for a process that
// ran. This pins acpdiag's spawn step to the client's.
func TestDiagnoseSpawnFailureRendersNoExit(t *testing.T) {
	render := func(step acpclient.Step) (with, without string) {
		d, ok := Diagnose(context.Background(), Input{
			Root: t.TempDir(), ID: "x",
			Err: &acpclient.LaunchError{Step: step, Exit: acpclient.Exit{Confirmed: true}},
		})
		if !ok {
			t.Fatal("Diagnose declined a failure")
		}
		noExit := d
		noExit.Exit = acpdiag.Exit{}
		return acpdiag.Render(d), acpdiag.Render(noExit)
	}
	if with, without := render(acpclient.StepSpawn); with != without {
		t.Fatalf("spawn-step render reports an exit:\n%s\n%s", with, without)
	}
	if with, without := render(acpclient.StepInitialize); with == without {
		t.Fatal("control: an initialize-step render dropped the exit")
	}
}

func TestDiagnoseSandboxRefusedNeverRunsAgent(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	marker := filepath.Join(bin, "ran")
	agent := filepath.Join(bin, "office-agent")
	script := "#!/bin/sh\ntouch '" + marker + "'\n"
	if err := os.WriteFile(agent, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	registry := "[[harness]]\nid='office'\ncommand='" + agent + "'\nenv=['OFFICE_TOKEN']\n"
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	profile, err := acpprofile.Lookup(root, "office")
	if err != nil {
		t.Fatal(err)
	}

	d, ok := Diagnose(context.Background(), Input{
		Root: root, ID: "office", Profile: profile, Resolved: true, SandboxRefused: true,
		Err: errors.New("refused"), Env: os.Environ(),
	})
	if !ok {
		t.Fatal("Diagnose declined a failure")
	}
	if d.Class != acpdiag.ClassSandboxRefused {
		t.Fatalf("Class = %q, want %q", d.Class, acpdiag.ClassSandboxRefused)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the agent ran (stat err %v)", err)
	}
	if d.AgentVersion != "" || d.DeclaredEnv != nil {
		t.Fatalf("agent facts set for a refused launch: version %q env %v", d.AgentVersion, d.DeclaredEnv)
	}
	if d.NextStep == "" {
		t.Fatal("NextStep is empty")
	}
}
