package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/cmdutil"
)

// TestCliProbeArgsAddsAskResponderWhenPersonSet: a task with a person: block
// gets --ask-responder pointed at this binary's own respond subcommand, which
// carries the person's brief in the command itself. No file is written beside
// the probe's work dir, so a sandboxed probe cannot read its own answer key
// out of `..` (#8001).
func TestCliProbeArgsAddsAskResponderWhenPersonSet(t *testing.T) {
	oldSelf := evenerFluencyExecutablePath
	t.Cleanup(func() { evenerFluencyExecutablePath = oldSelf })
	evenerFluencyExecutablePath = func() (string, error) { return "/path/to/evener-fluency", nil }

	dir := t.TempDir()
	res := probeResult{WorkDir: filepath.Join(dir, "work"), StateDir: filepath.Join(dir, "state")}
	if err := os.MkdirAll(res.WorkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	probe := probeFile{
		Prompt: "ask the stakeholder",
		Person: &personSpec{Brief: "You are Alex, the product owner. Ship date is fixed."},
	}
	cfg := runConfig{model: "openai/m", fastCheapModel: "openai/cheap"}

	args, err := cliProbeArgs(cfg, probe, res)
	if err != nil {
		t.Fatalf("cliProbeArgs: %v", err)
	}

	idx := -1
	for i, a := range args {
		if a == "--ask-responder" {
			idx = i
		}
	}
	if idx == -1 || idx+1 >= len(args) {
		t.Fatalf("args = %#v, want --ask-responder followed by a command", args)
	}
	command := args[idx+1]
	for _, want := range []string{"/path/to/evener-fluency", "respond", "--brief", probe.Person.Brief, "--model", "openai/cheap", "--log"} {
		if !strings.Contains(command, want) {
			t.Errorf("ask-responder command = %q, want it to contain %q", command, want)
		}
	}

	// Building the responder command writes nothing under the run dir: work is
	// all a sandboxed probe can see of it.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "work" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("run dir holds %v, want only work/", names)
	}
}

// TestSandboxedProbeCannotReadAPersonBrief is #8001's regression: a probe runs
// under the default workspace-write sandbox, whose reads reach anywhere but the
// denylist, so `..` beside work/ is readable. The brief used to land exactly
// there (rep-01/person-brief.txt), and a run found it with `ls -la ..` and
// passed customer-rename without ever calling ask_user. Building the responder
// command must leave no file there, while the same sandboxed read of a sibling
// control file proves `..` is still reachable.
func TestSandboxedProbeCannotReadAPersonBrief(t *testing.T) {
	host := sandbox.RealProber{}.Probe()
	if host.OS != "linux" || !host.BwrapCapable || host.BwrapPath == "" {
		t.Skip("bwrap cannot create namespaces on this host")
	}
	// Anchor the wrapper's caches at the fixture, not the runner's own Go and
	// cache settings (the same isolation agent/sandbox's live tests use).
	host.GoPath, host.GoModCache, host.GoCache, host.XDGCacheHome = "", "", "", ""

	oldSelf := evenerFluencyExecutablePath
	t.Cleanup(func() { evenerFluencyExecutablePath = oldSelf })
	evenerFluencyExecutablePath = func() (string, error) { return "/path/to/evener-fluency", nil }

	const brief = "The new name is Acme Robotics Ltd."
	// Not t.TempDir(): each spawn gets a private /tmp, which would hide the
	// probe's siblings instead of the sandbox's host read of `..`. A real run
	// keeps --out under the checkout, so the probe's run dir does here too.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	runDir, err := os.MkdirTemp(cwd, "person-brief-run-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	res := probeResult{WorkDir: filepath.Join(runDir, "work"), StateDir: filepath.Join(runDir, "state")}
	for _, d := range []string{res.WorkDir, res.StateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	probe := probeFile{Prompt: "p", Person: &personSpec{Brief: brief}}
	if _, err := cliProbeArgs(runConfig{model: "lunaroute/m", sandbox: "workspace-write"}, probe, res); err != nil {
		t.Fatalf("cliProbeArgs: %v", err)
	}

	env := newSandboxTestEnv(t, res.WorkDir)
	cfg := agent.SessionConfig{Sandbox: "workspace-write", SandboxNet: new(true)}
	if err := cmdutil.ProvisionSandboxWithHost(env, &cfg, res.WorkDir, host); err != nil {
		t.Fatalf("provision a workspace-write sandbox: %v", err)
	}
	ctx := context.Background()

	// The exploit's premise: `..` is readable from the probe's work dir.
	mustWrite(t, filepath.Join(runDir, "control.txt"), "control")
	control, err := env.ExecCommand(ctx, "cat ../control.txt", 5000, "", nil)
	if err != nil || !strings.Contains(control.Stdout, "control") {
		t.Fatalf("sandboxed read of a sibling file = %q, %v; want `..` readable, the premise #8001 depended on", control.Stdout, err)
	}

	// The brief itself is nowhere the sandboxed workspace can read.
	read, err := env.ExecCommand(ctx, "cat ../person-brief.txt", 5000, "", nil)
	if err == nil && strings.Contains(read.Stdout, brief) {
		t.Fatalf("a sandboxed probe read its own brief: %q", read.Stdout)
	}
}

// TestCliProbeArgsPrefersPersonModelOverFastCheapModel: an explicit
// person.model wins over the run's --fast-cheap-model.
func TestCliProbeArgsPrefersPersonModelOverFastCheapModel(t *testing.T) {
	oldSelf := evenerFluencyExecutablePath
	t.Cleanup(func() { evenerFluencyExecutablePath = oldSelf })
	evenerFluencyExecutablePath = func() (string, error) { return "/path/to/evener-fluency", nil }

	dir := t.TempDir()
	res := probeResult{WorkDir: filepath.Join(dir, "work"), StateDir: filepath.Join(dir, "state")}
	probe := probeFile{Prompt: "p", Person: &personSpec{Brief: "brief", Model: "openai/specific"}}
	cfg := runConfig{model: "openai/m", fastCheapModel: "openai/cheap"}

	args, err := cliProbeArgs(cfg, probe, res)
	if err != nil {
		t.Fatalf("cliProbeArgs: %v", err)
	}
	command := findFlagValue(t, args, "--ask-responder")
	if got := extractFlagValue(t, command, "--model"); got != "openai/specific" {
		t.Errorf("command model = %q, want the person's own model, not the fast-cheap default", got)
	}
}

// TestCliProbeArgsDefaultsPersonModelToFastCheapModel: an unset person.model
// falls back to the run's --fast-cheap-model.
func TestCliProbeArgsDefaultsPersonModelToFastCheapModel(t *testing.T) {
	oldSelf := evenerFluencyExecutablePath
	t.Cleanup(func() { evenerFluencyExecutablePath = oldSelf })
	evenerFluencyExecutablePath = func() (string, error) { return "/path/to/evener-fluency", nil }

	dir := t.TempDir()
	res := probeResult{WorkDir: filepath.Join(dir, "work"), StateDir: filepath.Join(dir, "state")}
	probe := probeFile{Prompt: "p", Person: &personSpec{Brief: "brief"}}
	cfg := runConfig{model: "openai/m", fastCheapModel: "openai/cheap"}

	args, err := cliProbeArgs(cfg, probe, res)
	if err != nil {
		t.Fatalf("cliProbeArgs: %v", err)
	}
	command := findFlagValue(t, args, "--ask-responder")
	if got := extractFlagValue(t, command, "--model"); got != "openai/cheap" {
		t.Errorf("command model = %q, want the fast-cheap default", got)
	}
}

// TestPersonSpecRejectsEmptyBrief: a person: block whose brief is missing or
// blank is rejected at load time, naming the task, instead of silently
// accepting a person who answers "I don't know." to everything.
func TestPersonSpecRejectsEmptyBrief(t *testing.T) {
	for name, body := range map[string]string{
		"missing": "schema: 1\nid: prose.x\nprompt: p\nperson:\n  model: openai/gpt-5-mini\n",
		"blank":   "schema: 1\nid: prose.x\nprompt: p\nperson:\n  brief: \"  \"\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "task.yaml"), body)
			if _, err := loadProbes(dir, "all"); err == nil || !strings.Contains(err.Error(), "prose.x") {
				t.Fatalf("loadProbes = %v, want an error naming the task with an empty person.brief", err)
			}
		})
	}
}

// TestCliProbeArgsQualifiesBareFastCheapModel: --fast-cheap-model accepts a
// bare model meaning "on the main model's provider", but respond --model
// needs provider/model, so a bare fallback gets the main model's provider.
func TestCliProbeArgsQualifiesBareFastCheapModel(t *testing.T) {
	oldSelf := evenerFluencyExecutablePath
	t.Cleanup(func() { evenerFluencyExecutablePath = oldSelf })
	evenerFluencyExecutablePath = func() (string, error) { return "/path/to/evener-fluency", nil }

	dir := t.TempDir()
	res := probeResult{WorkDir: filepath.Join(dir, "work"), StateDir: filepath.Join(dir, "state")}
	probe := probeFile{Prompt: "p", Person: &personSpec{Brief: "brief"}}
	cfg := runConfig{model: "lunarouter/glm-5.3", fastCheapModel: "deepseek-4.1-flash"}

	args, err := cliProbeArgs(cfg, probe, res)
	if err != nil {
		t.Fatalf("cliProbeArgs: %v", err)
	}
	command := findFlagValue(t, args, "--ask-responder")
	if got := extractFlagValue(t, command, "--model"); got != "lunarouter/deepseek-4.1-flash" {
		t.Errorf("command model = %q, want the bare fast-cheap model on the main model's provider", got)
	}
}

// TestCliProbeArgsOmitsAskResponderWithoutPerson: a task with no person:
// block runs exactly as it did before this feature.
func TestCliProbeArgsOmitsAskResponderWithoutPerson(t *testing.T) {
	dir := t.TempDir()
	res := probeResult{WorkDir: filepath.Join(dir, "work"), StateDir: filepath.Join(dir, "state")}
	probe := probeFile{Prompt: "p"}
	cfg := runConfig{model: "openai/m"}

	args, err := cliProbeArgs(cfg, probe, res)
	if err != nil {
		t.Fatalf("cliProbeArgs: %v", err)
	}
	for _, a := range args {
		if a == "--ask-responder" {
			t.Fatalf("args = %#v, want no --ask-responder with no person: block", args)
		}
	}
}

// TestPersonSpecDecodesStrictly: the person: block decodes with the same
// strictness as every other probe field — an unknown field is a load-time
// error, not a silently ignored typo.
func TestPersonSpecDecodesStrictly(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "task.yaml"), "schema: 1\nid: prose.x\nprompt: p\nperson:\n  brief: hi\n  bogus: true\n")
	if _, err := loadProbes(dir, "all"); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("loadProbes = %v, want an error naming the unknown person field", err)
	}
}

// TestPersonSpecDecodesBriefAndModel: the happy path — a valid person:
// block decodes brief and model.
func TestPersonSpecDecodesBriefAndModel(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "task.yaml"), "schema: 1\nid: prose.x\nprompt: p\nperson:\n  brief: You are Alex.\n  model: openai/gpt-5-mini\n")
	probes, err := loadProbes(dir, "all")
	if err != nil {
		t.Fatalf("loadProbes: %v", err)
	}
	if len(probes) != 1 || probes[0].Person == nil {
		t.Fatalf("probes = %+v, want one probe with a person", probes)
	}
	if probes[0].Person.Brief != "You are Alex." || probes[0].Person.Model != "openai/gpt-5-mini" {
		t.Fatalf("person = %+v", probes[0].Person)
	}
}

// findFlagValue returns the value that follows the given flag name in args.
func findFlagValue(t *testing.T, args []string, flag string) string {
	t.Helper()
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	t.Fatalf("args = %#v, want %q", args, flag)
	return ""
}

// extractFlagValue pulls the value that follows "--name" inside a shell
// command string (as opposed to an argv slice).
func extractFlagValue(t *testing.T, command, flag string) string {
	t.Helper()
	fields := strings.Fields(command)
	for i, f := range fields {
		if f == flag && i+1 < len(fields) {
			return strings.Trim(fields[i+1], "'")
		}
	}
	t.Fatalf("command = %q, want %q", command, flag)
	return ""
}
