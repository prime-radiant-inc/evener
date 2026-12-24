package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
)

// manualHarness registers a launchable manual profile named id.
func manualHarness(t *testing.T, root, id string) {
	t.Helper()
	writeFile(t, filepath.Join(root, "acp-harnesses.toml"), "[[harness]]\nid='"+id+"'\ncommand='/bin/sh'\n")
}

func recordFailure(t *testing.T, root string, d acpdiag.Diagnostic) {
	t.Helper()
	if err := acpdiag.Record(root, d); err != nil {
		t.Fatal(err)
	}
}

func harnessByID(t *testing.T, r HarnessReport, id string) HarnessProfileReport {
	t.Helper()
	for _, p := range r.Profiles {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("report has no profile %q", id)
	return HarnessProfileReport{}
}

func TestHarnessesReportsRecordedFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	manualHarness(t, root, "mine")
	recordFailure(t, root, acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, Step: "initialize"})

	report, err := Harnesses(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if report.Root != root {
		t.Errorf("Root = %q, want %q", report.Root, root)
	}
	p := harnessByID(t, report, "mine")
	if !p.Registered || !p.Launchable {
		t.Errorf("mine registered=%v launchable=%v, want both true", p.Registered, p.Launchable)
	}
	if p.LastFailure == nil || p.LastFailure.Class != acpdiag.ClassHarnessError || p.LastFailure.Step != "initialize" {
		t.Errorf("LastFailure = %+v, want the recorded diagnostic", p.LastFailure)
	}
	if p.RecordError != "" {
		t.Errorf("RecordError = %q, want empty", p.RecordError)
	}
}

func TestHarnessesFilter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	manualHarness(t, root, "mine")

	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Profiles) != 1 || report.Profiles[0].ID != "mine" {
		t.Fatalf("profiles = %+v, want only mine", report.Profiles)
	}
	if _, err := Harnesses(root, "nonesuch"); err == nil {
		t.Error("an unknown filter id returned no error")
	}
}

func TestHarnessesShellDiffers(t *testing.T) {
	root := t.TempDir()
	path := t.TempDir()
	t.Setenv("PATH", path)
	manualHarness(t, root, "mine")

	// No record: nothing to differ from.
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers true with no recorded failure")
	}

	same := acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, PATH: path,
		Resolution: acpdiag.Resolution{Command: "/bin/sh"}}
	recordFailure(t, root, same)
	report, _ = Harnesses(root, "mine")
	if harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers true although connector, command, agent path and PATH match")
	}

	other := same
	other.PATH = "/somewhere/else"
	recordFailure(t, root, other)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although PATH differs")
	}

	other = same
	other.Resolution.AgentPath = "/usr/bin/other"
	recordFailure(t, root, other)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the agent path differs")
	}

	other = same
	other.Resolution.Command = "/usr/bin/other"
	recordFailure(t, root, other)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the command differs")
	}
}

// The recorded PATH is the one the harness received, which drops relative and
// empty entries; the shell's raw PATH must be compared after the same
// normalization.
func TestHarnessesShellDiffersComparesNormalizedPath(t *testing.T) {
	root := t.TempDir()
	path := t.TempDir()
	t.Setenv("PATH", path+string(os.PathListSeparator))
	manualHarness(t, root, "mine")
	recordFailure(t, root, acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, PATH: path,
		Resolution: acpdiag.Resolution{Command: "/bin/sh"}})
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers true although only a trailing empty PATH entry differs")
	}
}

func TestHarnessesShellDiffersWhenConnectorDiffers(t *testing.T) {
	root := t.TempDir()
	path := t.TempDir()
	t.Setenv("PATH", path)
	manualHarness(t, root, "mine")
	recordFailure(t, root, acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, PATH: path,
		Resolution: acpdiag.Resolution{Command: "/bin/sh", Connector: "/old/connector"}})
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the connector differs")
	}
}

func TestHarnessesShellDiffersReadsLegacyManualAgentPathAsCommand(t *testing.T) {
	root, path := t.TempDir(), t.TempDir()
	t.Setenv("PATH", path)
	manualHarness(t, root, "mine")
	legacy := acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, PATH: path,
		Resolution: acpdiag.Resolution{Source: "manual", AgentPath: "/bin/sh"}}

	recordFailure(t, root, legacy)
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers true although the legacy manual command matches")
	}

	changedCommand := legacy
	changedCommand.Resolution.AgentPath = "/usr/bin/other"
	recordFailure(t, root, changedCommand)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the legacy manual command differs")
	}

	changedConnector := legacy
	changedConnector.Resolution.Connector = "/old/connector"
	recordFailure(t, root, changedConnector)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the connector differs from a legacy manual record")
	}

	changedPath := legacy
	changedPath.PATH = "/somewhere/else"
	recordFailure(t, root, changedPath)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although PATH differs from a legacy manual record")
	}

	t.Run("historical agent path stays unknown", func(t *testing.T) {
		nativeRoot := t.TempDir()
		writeFile(t, filepath.Join(nativeRoot, "acp-harnesses.toml"), "[[harness]]\nid='opencode'\ncommand='/bin/sh'\n")
		recordFailure(t, nativeRoot, acpdiag.Diagnostic{ID: "opencode", Class: acpdiag.ClassHarnessError, PATH: path,
			Resolution: acpdiag.Resolution{Source: "manual", AgentPath: "/bin/sh"}})
		nativeReport, err := Harnesses(nativeRoot, "opencode")
		if err != nil {
			t.Fatal(err)
		}
		native := harnessByID(t, nativeReport, "opencode")
		if native.Resolution.AgentPath == "" {
			t.Fatal("native override did not identify an agent path")
		}
		if native.ShellDiffers {
			t.Error("ShellDiffers true against an unknown historical agent path")
		}
	})
}

func TestHarnessesUnreadableRecordKeepsOtherProfiles(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	manualHarness(t, root, "mine")
	dir := filepath.Join(root, "harness-diagnostics")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "mine.json"), `{"id":"mine","cla`)

	report, err := Harnesses(root, "")
	if err != nil {
		t.Fatal(err)
	}
	p := harnessByID(t, report, "mine")
	if p.RecordError == "" || p.LastFailure != nil {
		t.Errorf("RecordError=%q LastFailure=%v, want an error and no failure", p.RecordError, p.LastFailure)
	}
	if len(report.Profiles) < 2 {
		t.Errorf("profiles = %d, want the other profiles still reported", len(report.Profiles))
	}
}

func TestHarnessReportSummaryDropsDetail(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	manualHarness(t, root, "mine")
	recordFailure(t, root, acpdiag.Diagnostic{
		ID: "mine", Class: acpdiag.ClassHarnessError, PATH: "path-marker", Account: "account-marker",
		DeclaredEnv: []acpdiag.EnvName{{Name: "env-marker", Set: true}},
		Peer:        &acpdiag.PeerError{Message: "peer-marker"}, Stderr: "stderr-marker",
	})
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}

	summary := report.Summary()
	got := harnessByID(t, summary, "mine").LastFailure
	if got == nil || got.Class != acpdiag.ClassHarnessError {
		t.Fatalf("summary LastFailure = %+v, want the class kept", got)
	}
	if got.PATH != "" || got.Account != "" || got.DeclaredEnv != nil || got.Peer != nil || got.Stderr != "" {
		t.Errorf("summary kept Detail fields: %+v", got)
	}
	if harnessByID(t, report, "mine").LastFailure.Stderr == "" {
		t.Error("Summary mutated the original report")
	}
}

func TestRenderHarnessesShowsResolutionFacts(t *testing.T) {
	report := HarnessReport{Root: "/root-marker", Profiles: []HarnessProfileReport{{
		ID: "mine", Registered: true,
		Resolution: acpdiag.Resolution{
			Connector: "/connector-marker", AgentPath: "/agent-marker", Command: "/command-marker",
			Missing:       &acpprofile.MissingFact{Program: "program-marker", Install: "install-marker"},
			Shadowed:      []acpprofile.Candidate{{Program: "agent", Path: "/shadowed-marker", State: acpprofile.CandidateShadowed}},
			RegistryError: "registry-error-marker",
		},
	}}}
	text := RenderHarnesses(report)
	for _, marker := range []string{"/connector-marker", "/agent-marker", "/command-marker", "program-marker", "install-marker", "/shadowed-marker", "registry-error-marker"} {
		if !strings.Contains(text, marker) {
			t.Errorf("render omits %q:\n%s", marker, text)
		}
	}
}

// With no recorded failure the output names the records root a second time, so
// an empty history is distinguishable from a root that was never read.
func TestRenderHarnessesNamesRecordsRootWhenNoFailureIsRecorded(t *testing.T) {
	empty := HarnessReport{Root: "/root-marker", Profiles: []HarnessProfileReport{{ID: "mine", Registered: true, Launchable: true}}}
	if got := strings.Count(RenderHarnesses(empty), "/root-marker"); got < 2 {
		t.Errorf("root named %d times with no records, want at least 2", got)
	}
	failed := empty
	failed.Profiles = []HarnessProfileReport{{ID: "mine", Registered: true, Launchable: true,
		LastFailure: &acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError}}}
	if got := strings.Count(RenderHarnesses(failed), "/root-marker"); got != 1 {
		t.Errorf("root named %d times with a record, want 1", got)
	}
}

func TestHarnessesPiFullModeVersionFloor(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin)

	writeExec := func(name, body string) {
		t.Helper()
		p := filepath.Join(bin, name)
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeExec("pi-acp", "#!/bin/sh\nexit 0\n")
	writeExec("node", "#!/bin/sh\nexit 0\n")
	writeExec("pi", "#!/bin/sh\necho 'pi 0.9.4'\n")
	writeFile(t, filepath.Join(root, "acp-harnesses.toml"), "[[harness]]\nid='pi'\n\n[mcp.pi]\nmode='full'\n")

	report, err := Harnesses(root, "pi")
	if err != nil {
		t.Fatal(err)
	}
	p := harnessByID(t, report, "pi")
	if p.MCPMode != acpprofile.MCPModeFull {
		t.Fatalf("MCPMode = %q, want %q", p.MCPMode, acpprofile.MCPModeFull)
	}
	if p.Launchable || report.AllLaunchable() {
		t.Fatalf("expected pi 0.9.4 in full mode to be unlaunchable: %+v", p)
	}
	if p.FullModeError == "" {
		t.Fatalf("expected non-empty FullModeError for pi 0.9.4 in full mode")
	}

	writeExec("pi", "#!/bin/sh\necho 'pi 1.10.0'\n")
	report, err = Harnesses(root, "pi")
	if err != nil {
		t.Fatal(err)
	}
	p = harnessByID(t, report, "pi")
	if !p.Launchable || !report.AllLaunchable() || p.FullModeError != "" {
		t.Fatalf("expected pi 1.10.0 in full mode to be launchable with no error, got %+v", p)
	}

	// Manual explicit-command pi profile with PI_ACP_PI_BIN honors PI_ACP_PI_BIN
	// just like piFullAdapter.prepareLaunch (even when PATH has a newer pi).
	oldOverride := filepath.Join(t.TempDir(), "pi-override")
	if err := os.WriteFile(oldOverride, []byte("#!/bin/sh\necho 'pi 0.9.2'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_ACP_PI_BIN", oldOverride)
	writeFile(t, filepath.Join(root, "acp-harnesses.toml"),
		"[[harness]]\nid='pi'\ncommand='"+filepath.Join(bin, "pi-acp")+"'\nenv=['PI_ACP_PI_BIN']\n\n[mcp.pi]\nmode='full'\n")
	report, err = Harnesses(root, "pi")
	if err != nil {
		t.Fatal(err)
	}
	p = harnessByID(t, report, "pi")
	if p.Launchable || report.AllLaunchable() || p.FullModeError == "" {
		t.Fatalf("expected manual pi with PI_ACP_PI_BIN=0.9.2 to be unlaunchable, got %+v", p)
	}
}
