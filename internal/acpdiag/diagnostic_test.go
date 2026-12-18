package acpdiag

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

func TestBuildMatchesSettingsFacts(t *testing.T) {
	root := registerMissingAgentPi(t)
	entry, found, err := acpprofile.Inspect(root, "pi")
	if err != nil || !found || entry.Missing == nil {
		t.Fatalf("Inspect = %+v, %v, %v; want a registered row with a missing program", entry, found, err)
	}

	d, ok := Build(context.Background(), Input{
		Root: root, ID: "pi", Launcher: LauncherSession, WorkingDir: "/work",
		Err: errors.New("lookup failed"), Env: []string{"PATH=/usr/bin"}, Now: time.Unix(100, 0).UTC(),
	})
	if !ok {
		t.Fatal("Build declined a failure")
	}
	if d.Class != ClassProgramMissing {
		t.Fatalf("Class = %q, want %q", d.Class, ClassProgramMissing)
	}
	if !reflect.DeepEqual(d.Resolution.Missing, entry.Missing) {
		t.Fatalf("Resolution.Missing = %+v, Inspect Missing = %+v", d.Resolution.Missing, entry.Missing)
	}
	if d.PATH != "/usr/bin" || d.Launcher != LauncherSession || d.WorkingDir != "/work" || d.ID != "pi" {
		t.Fatalf("diagnostic context wrong: %+v", d)
	}
}

func TestBuildUnregisteredHarnessIsNotEnabled(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	d, ok := Build(context.Background(), Input{Root: root, ID: "no-such-harness", Err: errors.New("lookup failed")})
	if !ok || d.Class != ClassNotEnabled {
		t.Fatalf("Build = %+v, %v; want not_enabled", d, ok)
	}
}

func TestBuildUnreadableRegistryNamesFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "acp-harnesses.toml")
	if err := os.WriteFile(path, []byte("this is = = not toml"), 0600); err != nil {
		t.Fatal(err)
	}
	d, ok := Build(context.Background(), Input{Root: root, ID: "pi", Err: errors.New("lookup failed")})
	if !ok || d.Class != ClassRegistryUnreadable {
		t.Fatalf("Build = %+v, %v; want registry_unreadable", d, ok)
	}
	if !strings.Contains(d.Resolution.RegistryError, path) {
		t.Fatalf("RegistryError %q does not name %s", d.Resolution.RegistryError, path)
	}
}

func TestBuildCopiesLaunchFacts(t *testing.T) {
	root := t.TempDir()
	le := &acpclient.LaunchError{
		Step: acpclient.StepSessionNew, Elapsed: time.Second, Exit: acpclient.Exit{Code: 3, Confirmed: true},
		Peer: &acpclient.PeerError{Code: -32000, Message: "peer text"}, Stderr: "stderr text",
		InitializeName: "pi-acp", InitializeVersion: "0.0.35",
	}
	d, ok := Build(context.Background(), Input{Root: root, ID: "x", Err: le})
	if !ok {
		t.Fatal("Build declined a failure")
	}
	if d.Step != string(le.Step) || d.ElapsedMS != le.Elapsed.Milliseconds() || d.Exit != le.Exit || d.Peer != le.Peer ||
		d.Stderr != le.Stderr || d.InitializeName != "pi-acp" || d.InitializeVersion != "0.0.35" {
		t.Fatalf("launch facts not copied: %+v", d)
	}
	if d.AgentVersion != "" {
		t.Fatalf("AgentVersion %q set for an unresolved profile", d.AgentVersion)
	}
}

func TestBuildScrubsTheAgentVersion(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	const token = "tokenvalue123"
	t.Setenv("PATH", bin)
	t.Setenv("OFFICE_TOKEN", token)
	agent := filepath.Join(bin, "office-agent")
	script := "#!/bin/sh\nprintf '\\033[31mv1 \\001 %s ' \"$OFFICE_TOKEN\"\n" +
		"i=0; while [ $i -lt 60 ]; do printf 'abcdefghi '; i=$((i+1)); done\necho\n"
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

	d, ok := Build(context.Background(), Input{
		Root: root, ID: "office", Profile: profile, Resolved: true, Err: errors.New("failed"), Env: os.Environ(),
	})
	if !ok {
		t.Fatal("Build declined a failure")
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

func TestBuildSkipsCancellation(t *testing.T) {
	for _, err := range []error{nil, context.Canceled, errors.Join(errors.New("x"), context.Canceled)} {
		if _, ok := Build(context.Background(), Input{Root: t.TempDir(), ID: "pi", Err: err}); ok {
			t.Fatalf("Build produced a diagnostic for %v", err)
		}
	}
}

// A caller that asks to keep cancelled launches still gets a diagnostic for a
// cancellation, and none for a launch with no error.
func TestBuildKeepsCancellationWhenAsked(t *testing.T) {
	for _, err := range []error{context.Canceled, errors.Join(errors.New("x"), context.Canceled)} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		d, ok := Build(ctx, Input{Root: t.TempDir(), ID: "pi", Err: err, KeepCancelled: true})
		if !ok || d.Error == "" {
			t.Fatalf("Build = %+v, %v for %v", d, ok, err)
		}
	}
	if _, ok := Build(context.Background(), Input{Root: t.TempDir(), ID: "pi", KeepCancelled: true}); ok {
		t.Fatal("Build produced a diagnostic for no error")
	}
}

func TestBuildKeepsEvenerSideErrorAndNextStep(t *testing.T) {
	root := t.TempDir()
	d, ok := Build(context.Background(), Input{Root: root, ID: "x", Err: errors.New("mcp setup failed: boom")})
	if !ok {
		t.Fatal("Build declined a failure")
	}
	if d.Error != "mcp setup failed: boom" || d.NextStep == "" {
		t.Fatalf("Error %q NextStep %q", d.Error, d.NextStep)
	}
}

func TestBuildNamesTheCommandOfAManualEntryThatDoesNotResolve(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses.toml"), []byte("[[harness]]\nid='mine'\ncommand='/absent/executable'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d, ok := Build(context.Background(), Input{Root: root, ID: "mine", Err: errors.New("lookup failed")})
	if !ok || d.Class != ClassSpawnFailed || d.Resolution.Command != "/absent/executable" {
		t.Fatalf("Build = %+v, %v", d, ok)
	}
}

func TestSummaryHasNoDetail(t *testing.T) {
	d := Diagnostic{
		Class: ClassHarnessError, Step: "session_new", PATH: "/bin", Account: "me", NextStep: "step", Error: "err",
		DeclaredEnv: []EnvName{{Name: "KEY", Set: true}}, Peer: &acpclient.PeerError{Message: "m"}, Stderr: "e",
	}
	s := d.Summary()
	if s.Stderr != "" || s.PATH != "" || s.Account != "" || s.Peer != nil || s.DeclaredEnv != nil || s.Error != "" {
		t.Fatalf("Summary kept detail: %+v", s)
	}
	if s.Class != d.Class || s.Step != d.Step || s.NextStep != d.NextStep {
		t.Fatalf("Summary dropped summary fields: %+v", s)
	}
	if d.Stderr == "" {
		t.Fatal("Summary mutated its receiver")
	}
}

// A Diagnostic with every field set must keep each Summary-tier field and drop
// each Detail-tier field. The non-zero guard makes a field added to Diagnostic
// fail here until it is assigned a tier.
func TestSummaryKeepsExactlyTheSummaryTier(t *testing.T) {
	d := Diagnostic{
		ID: "pi", Time: time.Unix(1700000000, 0).UTC(), Launcher: LauncherCheck, WorkingDir: "/work",
		Class: ClassHarnessError, NextStep: "step", Step: "session_new", ElapsedMS: 1500,
		Exit:              acpclient.Exit{Code: 3, Signal: "killed", ByEvener: true, Confirmed: true},
		Resolution:        Resolution{Source: "path", Agent: "pi", AgentPath: "/bin/pi"},
		InitializeName:    "peer-agent",
		InitializeVersion: "1.2",
		AgentVersion:      "9.9",
		PATH:              "/bin", Account: "me", DeclaredEnv: []EnvName{{Name: "KEY", Set: true}},
		Peer: &acpclient.PeerError{Message: "m"}, Stderr: "e", Error: "err",
	}
	full := reflect.ValueOf(d)
	for i := 0; i < full.NumField(); i++ {
		if full.Field(i).IsZero() {
			t.Fatalf("test fixture leaves %s zero", full.Type().Field(i).Name)
		}
	}
	s := d.Summary()
	if s.ID != d.ID || !s.Time.Equal(d.Time) || s.Launcher != d.Launcher || s.WorkingDir != d.WorkingDir ||
		s.Class != d.Class || s.NextStep != d.NextStep || s.Step != d.Step || s.ElapsedMS != d.ElapsedMS ||
		s.Exit != d.Exit || !reflect.DeepEqual(s.Resolution, d.Resolution) ||
		s.InitializeName != d.InitializeName || s.InitializeVersion != d.InitializeVersion || s.AgentVersion != d.AgentVersion {
		t.Fatalf("Summary dropped a summary field: %+v", s)
	}
	if s.PATH != "" || s.Account != "" || s.DeclaredEnv != nil || s.Peer != nil || s.Stderr != "" || s.Error != "" {
		t.Fatalf("Summary kept a detail field: %+v", s)
	}
}
