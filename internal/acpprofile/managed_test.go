package acpprofile

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func installAdapter(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("not run during discovery"), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func enableManaged(t *testing.T, root, id string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, managedFile), []byte("enabled=['"+id+"']\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestManagedConnectorResolvesPrivatelyWhileAgentUsesPath(t *testing.T) {
	root, pathDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir)
	managed := filepath.Join(root, "harnesses", "pi", "bin")
	connector := installAdapter(t, managed, "pi-acp")
	agent := installAdapter(t, pathDir, "pi")
	installAdapter(t, pathDir, "node")
	// Neither an operator copy of the connector nor an agent inside the
	// managed directory may win over the split authority.
	installAdapter(t, pathDir, "pi-acp")
	installAdapter(t, managed, "pi")
	enableManaged(t, root, "pi")

	p, err := Lookup(root, "pi")
	if err != nil || p.Command != connector || p.Agent != "pi" || p.agentPath != agent {
		t.Fatalf("lookup: %+v, %v", p, err)
	}
	if env := p.Environment([]string{"PATH=" + pathDir}); !slices.Contains(env, "PATH="+pathDir) || slices.Contains(env, "PATH="+managed+":"+pathDir) {
		t.Fatalf("managed directory leaked into the child PATH: %v", env)
	}
	if env := p.Environment(nil); !slices.Contains(env, "PATH=/usr/bin:/bin") {
		t.Fatalf("missing operator PATH fallback: %v", env)
	}
	t.Setenv("PI_ACP_PI_BIN", filepath.Join(managed, "pi"))
	t.Setenv("PI_ACP_SUBAGENTS", "1")
	if err := os.WriteFile(connector, []byte("#!/bin/sh\nexec \"$PI_ACP_PI_BIN\" \"$PI_ACP_SUBAGENTS\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agent, []byte("#!/bin/sh\nprintf '%s:%s' \"$0\" \"$1\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := p.NewCommand(t.Context(), t.TempDir()).CombinedOutput(); err != nil || string(out) != agent+":0" {
		t.Fatalf("managed Pi launched %q, err = %v", out, err)
	}

	row := inventoryByID(t, root, "pi")
	if !row.BuiltIn || !row.Registered || !row.Installed || !row.ManagedConnector || row.LaunchBlocked || row.Leftover {
		t.Fatalf("managed pi row = %+v", row)
	}
	if row.Connector != connector || row.ConnectorVersion != "0.1.23" || row.Agent != "pi" || row.AgentPath != agent || row.AgentSource != "path" || row.Missing != nil {
		t.Fatalf("managed pi facts = %+v", row)
	}

	writeRegistry(t, root, "[[harness]]\nid='pi'\ncommand='/absent/executable'\n")
	if _, err := Lookup(root, "pi"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing manual entry did not win over the managed row: %v", err)
	}
	row = inventoryByID(t, root, "pi")
	if !row.Manual || row.Installed || row.AgentSource != "manual" || row.LoginCommand != "" {
		t.Fatalf("manual precedence row = %+v", row)
	}
}

func TestManualPiKeepsConfiguredEnvironment(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	for _, name := range []string{"pi-acp", "pi", "node"} {
		installAdapter(t, bin, name)
	}
	parent := []string{"PATH=" + bin, "PI_ACP_PI_BIN=/operator/pi", "PI_ACP_SUBAGENTS=1"}
	for _, command := range []string{"", "command='/bin/sh'\n"} {
		writeRegistry(t, root, "[[harness]]\nid='pi'\n"+command+"env=['PI_ACP_PI_BIN','PI_ACP_SUBAGENTS']\n")
		p, err := Lookup(root, "pi")
		if err != nil {
			t.Fatal(err)
		}
		if env := p.Environment(parent); !slices.Equal(env, parent) {
			t.Fatalf("manual Pi environment = %v, want %v", env, parent)
		}
	}
}

func TestAdapterWithoutOperatorAgentIsNotInstalled(t *testing.T) {
	root, pathDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir)
	installAdapter(t, filepath.Join(root, "harnesses", "codex", "bin"), "codex-acp")

	if err := Enable(root, "codex"); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "codex") {
		t.Fatalf("enable without the operator agent = %v", err)
	}
	row := inventoryByID(t, root, "codex")
	if row.Installed || row.Missing == nil || row.Missing.Program != "codex" || !strings.Contains(row.Missing.Install, "@openai/codex") {
		t.Fatalf("missing agent facts = %+v", row)
	}
	if _, err := Lookup(root, "codex"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lookup admitted a connector without its agent: %v", err)
	}
}

func TestAdapterWithoutConnectorIsNotAMissingOperatorProgram(t *testing.T) {
	root, pathDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir)
	installAdapter(t, pathDir, "codex")
	installAdapter(t, pathDir, "node")

	// The connector is Evener's to install, so an absent connector is the row's
	// installable state and never a missing operator program. Enable still
	// refuses because the row cannot launch, and the refusal names the
	// connector rather than an installed agent.
	if err := Enable(root, "codex"); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "codex-acp") {
		t.Fatalf("enable without the connector = %v", err)
	}
	row := inventoryByID(t, root, "codex")
	if row.Installed || row.ManagedConnector || row.Missing != nil {
		t.Fatalf("missing connector facts = %+v", row)
	}
}

// TestAdapterWithoutConnectorStillReportsTheMissingAgent pins that the absent
// connector never ends the missing-program search: a fresh host reports the
// agent, and a registered row keeps the typed fact through Lookup.
func TestAdapterWithoutConnectorStillReportsTheMissingAgent(t *testing.T) {
	root, pathDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir)

	row := inventoryByID(t, root, "codex")
	if row.Installed || row.Missing == nil || row.Missing.Program != "codex" || !strings.Contains(row.Missing.Install, "@openai/codex") {
		t.Fatalf("fresh host missing facts = %+v", row)
	}
	enableManaged(t, root, "codex")
	_, err := Lookup(root, "codex")
	missing, ok := errors.AsType[*MissingError](err)
	if !ok || missing.Missing.Program != "codex" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("registered row without a connector lost its typed fact: %v", err)
	}
}

func TestLookupReportsTheMissingProgramForARegisteredHarness(t *testing.T) {
	root, pathDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir)
	installAdapter(t, filepath.Join(root, "harnesses", "pi", "bin"), "pi-acp")
	enableManaged(t, root, "pi")

	wantMissing := func(program string) {
		t.Helper()
		_, err := Lookup(root, "pi")
		missing, ok := errors.AsType[*MissingError](err)
		if !ok || missing.Missing.Program != program || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing %s lookup = %v", program, err)
		}
	}
	wantMissing("pi")
	if row := inventoryByID(t, root, "pi"); row.LoginCommand != "" {
		t.Fatalf("login without operator pi = %q", row.LoginCommand)
	}
	installAdapter(t, pathDir, "pi")
	wantMissing("node")
	installAdapter(t, pathDir, "node")
	if _, err := Lookup(root, "pi"); err != nil {
		t.Fatalf("launchable lookup: %v", err)
	}
}

// TestLookupNamesTheMissingProgramBehindABlockedLaunch pins the resume
// ordering on a stale managed publication: the typed missing-program fact
// still reaches the caller because installing the program is the one action
// the operator can take, while the stale launcher keeps the launch blocked
// until the connector is repaired or removed.
func TestLookupNamesTheMissingProgramBehindABlockedLaunch(t *testing.T) {
	root, pathDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir)
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	installAdapter(t, bin, "pi-acp")
	// The recorded bytes match the file, but the release pin is stale.
	receipt, err := json.Marshal(map[string]string{
		"@pi-acp": "pin",
		"pi-acp":  fmt.Sprintf("%x", sha256.Sum256([]byte("not run during discovery"))),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", "pi", "receipt.json"), receipt, 0o600); err != nil {
		t.Fatal(err)
	}
	enableManaged(t, root, "pi")
	if row := inventoryByID(t, root, "pi"); !row.LaunchBlocked {
		t.Fatalf("fixture row is not launch blocked: %+v", row)
	}
	missing := func(program string) {
		t.Helper()
		_, err := Lookup(root, "pi")
		fact, ok := errors.AsType[*MissingError](err)
		if !ok || fact.Missing.Program != program || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("blocked row missing %s lookup = %v", program, err)
		}
	}
	missing("pi")
	installAdapter(t, pathDir, "pi")
	missing("node")
	installAdapter(t, pathDir, "node")
	// Every program is present, so nothing is missing to report: the stale
	// launcher keeps the row unavailable until the connector is repaired.
	_, err = Lookup(root, "pi")
	if _, ok := errors.AsType[*MissingError](err); ok || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("installed programs unblocked a stale launcher: %v", err)
	}
}

func TestBuiltInNativeResolvesOnlyOperatorPath(t *testing.T) {
	root, pathDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir)
	managed := filepath.Join(root, "harnesses", "opencode", "bin")
	installAdapter(t, managed, "opencode")
	operator := installAdapter(t, pathDir, "opencode")
	enableManaged(t, root, "opencode")

	p, err := Lookup(root, "opencode")
	if err != nil || p.Command != operator || p.binDir != "" {
		t.Fatalf("native lookup consulted the managed directory: %+v, %v", p, err)
	}
	row := inventoryByID(t, root, "opencode")
	if !row.Installed || row.ManagedConnector || row.LaunchBlocked || row.Connector != "" || row.ConnectorVersion != "" {
		t.Fatalf("native facts = %+v", row)
	}
	if row.Agent != "opencode" || row.AgentPath != operator || row.AgentSource != "path" || !row.Leftover || row.Missing != nil {
		t.Fatalf("native agent facts = %+v", row)
	}
}

func TestNativeWithoutOperatorAgentIsNotInstalled(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	if err := Enable(root, "antigravity"); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "agy") {
		t.Fatalf("enable without the native agent = %v", err)
	}
	row := inventoryByID(t, root, "antigravity")
	if row.Installed || row.Missing == nil || row.Missing.Program != "agy" || !strings.Contains(row.Missing.Install, "antigravity.google/docs/cli/acp") {
		t.Fatalf("missing native agent facts = %+v", row)
	}
}

func TestNodeConnectorReportsMissingNode(t *testing.T) {
	root, pathDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir)
	installAdapter(t, filepath.Join(root, "harnesses", "pi", "bin"), "pi-acp")
	installAdapter(t, pathDir, "pi")

	if err := Enable(root, "pi"); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "node") {
		t.Fatalf("enable without node = %v", err)
	}
	row := inventoryByID(t, root, "pi")
	if row.Installed || row.Missing == nil || row.Missing.Program != "node" || !strings.Contains(row.Missing.Install, "nodejs.org") {
		t.Fatalf("missing node facts = %+v", row)
	}
	installAdapter(t, pathDir, "node")
	if row := inventoryByID(t, root, "pi"); !row.Installed || row.Missing != nil {
		t.Fatalf("node present still not launchable: %+v", row)
	}
}

func TestLoginCommandResolvesAgentsFromPath(t *testing.T) {
	root, pathDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", pathDir)
	managedRoot := filepath.Join(root, "harnesses", "pi", "bin")
	piConnector := installAdapter(t, managedRoot, "pi-acp")
	pi := installAdapter(t, pathDir, "pi")
	codexConnector := installAdapter(t, filepath.Join(root, "harnesses", "codex", "bin"), "codex-acp")
	codex := installAdapter(t, pathDir, "codex")
	opencode := installAdapter(t, pathDir, "opencode")

	got := (Profile{ID: "pi", Command: piConnector, binDir: managedRoot}).loginCommand(absolutePathEntries(os.Getenv("PATH")))
	if !strings.Contains(got, pi) || strings.Contains(got, piConnector) || !strings.HasPrefix(got, "PATH=") {
		t.Fatalf("pi login = %q", got)
	}
	if got := (Profile{ID: "codex", Command: codexConnector, binDir: filepath.Dir(codexConnector)}).loginCommand(absolutePathEntries(os.Getenv("PATH"))); !strings.Contains(got, codex) || strings.Contains(got, filepath.Dir(codexConnector)) {
		t.Fatalf("codex login resolved outside PATH: %q", got)
	}
	if got := (Profile{ID: "opencode", Command: opencode}).loginCommand(absolutePathEntries(os.Getenv("PATH"))); !strings.Contains(got, opencode) {
		t.Fatalf("opencode login = %q", got)
	}
	if got := (Profile{ID: "codex", Command: codexConnector, binDir: filepath.Dir(codexConnector)}).loginCommand(absolutePathEntries(os.Getenv("PATH"))); got == "" {
		t.Fatal("installed codex has no login command")
	}
	t.Setenv("PATH", t.TempDir())
	if got := (Profile{ID: "codex", Command: codexConnector, binDir: filepath.Dir(codexConnector)}).loginCommand(absolutePathEntries(os.Getenv("PATH"))); got != "" {
		t.Fatalf("login resolved an agent absent from PATH: %q", got)
	}
}

func TestInventoryReportsManualAndBuiltInState(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	installAdapter(t, bin, "pi-acp")
	installAdapter(t, bin, "opencode")
	writeRegistry(t, root, "[[harness]]\nid='pi'\ncommand='/absent/executable'\n[[harness]]\nid='mine'\ncommand='/bin/sh'\n")
	rows, err := Inventory(root)
	if err != nil || len(rows) != 6 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		manual := row.ID == "pi" || row.ID == "mine"
		installed := row.ID == "mine" || row.ID == "opencode"
		if seen[row.ID] || row.Registered != manual || row.Manual != manual || row.Installed != installed || row.BuiltIn != (row.ID != "mine") || row.Label == "" {
			t.Fatal(row)
		}
		seen[row.ID] = true
		if manual && row.ConfigPath != filepath.Join(root, "acp-harnesses.toml") || !manual && row.ConfigPath != "" {
			t.Fatal(row)
		}
	}
	for _, id := range []string{"pi", "mine", "opencode", "codex", "claude", "antigravity"} {
		if !seen[id] {
			t.Fatal(id)
		}
	}
}

func TestRegistryEditsAffectOnlyManagedSelections(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	managed := filepath.Join(root, "harnesses", "pi", "bin")
	if err := Enable(root, "pi"); err == nil {
		t.Fatal("enabled missing connector")
	}
	installAdapter(t, managed, "pi-acp")
	installAdapter(t, bin, "pi")
	installAdapter(t, bin, "node")
	if err := Enable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	if _, err := Lookup(root, "pi"); err != nil {
		t.Fatal(err)
	}
	body := "# preserve formatting\n[[harness]]\nid='pi'\ncommand='/absent/executable'\n"
	writeRegistry(t, root, body)
	for _, edit := range []func(string, string) error{Enable, Disable} {
		if err := edit(root, "pi"); err == nil {
			t.Fatal("edited manual row")
		}
		if err := edit(root, "bogus"); err == nil {
			t.Fatal("edited unknown row")
		}
	}
	manual := filepath.Join(root, "acp-harnesses.toml")
	got, err := os.ReadFile(manual)
	if err != nil || string(got) != body {
		t.Fatalf("manual=%q err=%v", got, err)
	}
	writeRegistry(t, root, "[[invalid")
	if err := Disable(root, "pi"); err == nil {
		t.Fatal("ignored malformed manual data")
	}
	if _, err := Inventory(root); err == nil {
		t.Fatal("inventoried malformed registry")
	}
	if err := os.Remove(manual); err != nil {
		t.Fatal(err)
	}
	if _, err := Lookup(root, "pi"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(managed, "pi-acp")); err != nil {
		t.Fatal(err)
	}
	rows, err := Inventory(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == "pi" && (!row.Registered || row.Installed) {
			t.Fatal(row)
		}
	}
	if err := Disable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	installAdapter(t, managed, "pi-acp")
	if _, err := Lookup(root, "pi"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(manual); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestConcurrentEnableRetainsEverySelection(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	start := make(chan struct{})
	errs := make(chan error, len(recipes))
	installAdapter(t, bin, "node")
	for id, recipe := range recipes {
		if connectorRecipe(id) {
			installAdapter(t, filepath.Join(root, "harnesses", id, "bin"), recipe.Command)
		}
		installAdapter(t, bin, recipe.Agent)
		go func() { <-start; errs <- Enable(root, id) }()
	}
	close(start)
	for range recipes {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	listed, err := Load(root)
	if err != nil || len(listed) != len(recipes) {
		t.Fatalf("listed=%v err=%v", listed, err)
	}
}

func TestCodexEnvironmentTargetsTheOperatorRuntime(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	dir := filepath.Join(root, "harnesses", "codex", "bin")
	installAdapter(t, dir, "codex-acp")
	codex := installAdapter(t, bin, "codex")
	installAdapter(t, bin, "node")
	if err := Enable(root, "codex"); err != nil {
		t.Fatal(err)
	}
	parent := []string{"PATH=" + bin, "CODEX_PATH=/some/other/codex"}
	p, err := Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	env := p.Environment(parent)
	if !slices.Contains(env, "CODEX_PATH="+codex) || slices.Contains(env, parent[1]) || slices.Contains(env, "PATH="+dir+":"+bin) {
		t.Fatalf("codex environment = %v", env)
	}
	writeRegistry(t, root, "[[harness]]\nid='codex'\ncommand='/bin/sh'\nenv=['CODEX_PATH']\n")
	p, err = Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if env := p.Environment(parent); !slices.Equal(env, parent) {
		t.Fatalf("manual override environment = %v", env)
	}
}

func TestInventoryNamesTheCommandOfAManualEntryThatDoesNotResolve(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	writeRegistry(t, root, "[[harness]]\nid='mine'\ncommand='/absent/executable'\n")
	row := inventoryByID(t, root, "mine")
	if row.Installed || row.AgentPath != "" || row.ConfiguredCommand != "/absent/executable" {
		t.Fatalf("row = %+v", row)
	}
}

func TestInventoryCommandlessManualCodexReportsTheRecipeAgent(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	connector := installAdapter(t, bin, "codex-acp")
	agent := installAdapter(t, bin, "codex")
	installAdapter(t, bin, "node")
	writeRegistry(t, root, "[[harness]]\nid='codex'\n")

	entry := inventoryByID(t, root, "codex")
	if entry.Agent != "codex" || entry.AgentPath != agent || entry.AgentSource != "manual" {
		t.Fatalf("agent = %q path = %q source = %q, want agent \"codex\" at %q", entry.Agent, entry.AgentPath, entry.AgentSource, agent)
	}
	if entry.ConfiguredCommand != connector {
		t.Fatalf("manual command = %q, want resolved connector %q", entry.ConfiguredCommand, connector)
	}
}

func TestInventoryExplicitManualCommandReportsNoAgent(t *testing.T) {
	for _, tc := range []struct{ id, exe string }{{"office", "office"}, {"codex", "codex-acp"}} {
		t.Run(tc.id, func(t *testing.T) {
			root := t.TempDir()
			command := installAdapter(t, t.TempDir(), tc.exe)
			writeRegistry(t, root, "[[harness]]\nid='"+tc.id+"'\ncommand='"+command+"'\n")

			entry := inventoryByID(t, root, tc.id)
			if entry.Agent != "" || entry.AgentPath != "" || entry.AgentSource != "manual" {
				t.Fatalf("explicit manual row agent = %q path = %q source = %q, want no agent", entry.Agent, entry.AgentPath, entry.AgentSource)
			}
			if !entry.Installed || entry.ConfiguredCommand != command {
				t.Fatalf("explicit manual command = %q installed = %v, want %q", entry.ConfiguredCommand, entry.Installed, command)
			}
		})
	}
}

func TestInventoryExplicitNativeRecipeOverrideKeepsTheAgent(t *testing.T) {
	root := t.TempDir()
	command := installAdapter(t, t.TempDir(), "opencode")
	writeRegistry(t, root, "[[harness]]\nid='opencode'\ncommand='"+command+"'\n")

	entry := inventoryByID(t, root, "opencode")
	if entry.Agent != "opencode" || entry.AgentPath != command || entry.AgentSource != "manual" {
		t.Fatalf("agent = %q path = %q source = %q, want agent \"opencode\" at %q", entry.Agent, entry.AgentPath, entry.AgentSource, command)
	}
	if !entry.Installed || entry.ConfiguredCommand != command {
		t.Fatalf("manual command = %q installed = %v, want %q", entry.ConfiguredCommand, entry.Installed, command)
	}

	missing := filepath.Join(t.TempDir(), "absent")
	writeRegistry(t, root, "[[harness]]\nid='opencode'\ncommand='"+missing+"'\n")
	unresolved := inventoryByID(t, root, "opencode")
	if unresolved.Agent != "opencode" || unresolved.AgentPath != "" || unresolved.AgentSource != "manual" {
		t.Fatalf("unresolved native override agent = %q path = %q source = %q", unresolved.Agent, unresolved.AgentPath, unresolved.AgentSource)
	}
	if unresolved.Installed || unresolved.ConfiguredCommand != missing {
		t.Fatalf("unresolved native override command = %q installed = %v, want %q", unresolved.ConfiguredCommand, unresolved.Installed, missing)
	}
}

func TestCommandlessManualCodexKeepsLaunchCommandAndEnvironment(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	connector := installAdapter(t, bin, "codex-acp")
	installAdapter(t, bin, "codex")
	writeRegistry(t, root, "[[harness]]\nid='codex'\nenv=['CODEX_PATH']\n")

	p, err := Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if p.Command != connector {
		t.Fatalf("launch command = %q, want %q", p.Command, connector)
	}
	parent := []string{"PATH=" + bin, "CODEX_PATH=/some/other/codex"}
	if env := p.Environment(parent); !slices.Equal(env, parent) {
		t.Fatalf("manual codex environment = %v, want unchanged %v", env, parent)
	}
}

func TestCommandlessManualCodexResolvesEffectiveCodexPathOverride(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	connector := installAdapter(t, bin, "codex-acp")
	pathAgent := filepath.Join(bin, "codex")
	if err := os.Symlink(versionProbe(t, "#!/bin/sh\necho path-1.0\n"), pathAgent); err != nil {
		t.Fatal(err)
	}
	override := versionProbe(t, "#!/bin/sh\necho override-2.0\n")
	t.Setenv("CODEX_PATH", override)

	// A CODEX_PATH the connector does not receive leaves PATH in charge.
	writeRegistry(t, root, "[[harness]]\nid='codex'\n")
	entry := inventoryByID(t, root, "codex")
	if entry.ConfiguredCommand != connector || entry.AgentPath != pathAgent {
		t.Fatalf("without allowlist command = %q agent path = %q, want %q and %q", entry.ConfiguredCommand, entry.AgentPath, connector, pathAgent)
	}
	p, err := Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Version(t.Context()); got != "path-1.0" {
		t.Fatalf("without allowlist version = %q, want path-1.0", got)
	}

	// An allowlisted override is what the connector receives, so it selects the agent.
	writeRegistry(t, root, "[[harness]]\nid='codex'\nenv=['CODEX_PATH']\n")
	entry = inventoryByID(t, root, "codex")
	if entry.ConfiguredCommand != connector || entry.AgentPath != override {
		t.Fatalf("with allowlist command = %q agent path = %q, want %q and %q", entry.ConfiguredCommand, entry.AgentPath, connector, override)
	}
	p, err = Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Version(t.Context()); got != "override-2.0" {
		t.Fatalf("with allowlist version = %q, want override-2.0", got)
	}

	// An active override that cannot resolve leaves the agent path and version unknown.
	t.Setenv("CODEX_PATH", filepath.Join(t.TempDir(), "absent"))
	entry = inventoryByID(t, root, "codex")
	if entry.AgentPath != "" || entry.Agent != "codex" {
		t.Fatalf("unresolved override agent = %q path = %q, want codex with no path", entry.Agent, entry.AgentPath)
	}
	p, err = Lookup(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Version(t.Context()); got != "" {
		t.Fatalf("unresolved override version = %q, want none", got)
	}
}

func TestRegistryReadErrorNamesTheFileOnce(t *testing.T) {
	for _, file := range []string{"acp-harnesses.toml", managedFile} {
		root := t.TempDir()
		path := filepath.Join(root, file)
		// A directory at the file path fails to read regardless of privilege.
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		_, _, err := registry(root)
		if err == nil {
			t.Fatalf("%s: unreadable registry file did not fail", file)
		}
		if got := strings.Count(err.Error(), path); got != 1 {
			t.Errorf("%s: error names the path %d times: %v", file, got, err)
		}
	}
}
