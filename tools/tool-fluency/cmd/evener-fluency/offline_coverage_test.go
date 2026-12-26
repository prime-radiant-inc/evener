package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestRunRoutesLocalSubcommands(t *testing.T) {
	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}, {"bogus"}} {
		err := run(args)
		if len(args) == 0 && err == nil {
			t.Fatal("empty args returned nil")
		}
		if len(args) > 0 && args[0] != "bogus" && err != nil {
			t.Fatalf("run(%v): %v", args, err)
		}
		if len(args) > 0 && args[0] == "bogus" && err == nil {
			t.Fatal("unknown subcommand returned nil")
		}
	}
	if err := run([]string{"catalog", "--model", "bad"}); err == nil {
		t.Fatal("bad catalog model returned nil")
	}
	if err := run([]string{"run", "--repetitions", "0"}); err == nil {
		t.Fatal("bad run repetitions returned nil")
	}
}

func TestSplitModelRefAndNames(t *testing.T) {
	for _, bad := range []string{"", "provider", "/model", "provider/"} {
		if _, _, err := splitModelRef(bad); err == nil {
			t.Fatalf("splitModelRef(%q) returned nil", bad)
		}
	}
	p, m, err := splitModelRef(" openai/model/name ")
	if err != nil || p != "openai" || m != "model/name" {
		t.Fatalf("split = %q/%q, %v", p, m, err)
	}
	if got := safeName("  "); got != "unnamed" {
		t.Fatalf("safeName(blank) = %q, want unnamed", got)
	}
	if got := safeName(" a/b c! "); got != "a-b-c-" {
		t.Fatalf("safeName = %q", got)
	}
	if got := formatCounts(nil); got != "-" {
		t.Fatalf("empty counts = %q", got)
	}
	if got := formatCounts(map[string]int{"z": 2, "a": 1}); got != "a:1,z:2" {
		t.Fatalf("counts = %q", got)
	}
}

func TestLoadProbesAndFixtures(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "ignored.txt"), "x")
	mustWrite(t, filepath.Join(dir, "b.yml"), "schema: 1\nid: beta\nprompt: b\n")
	mustWrite(t, filepath.Join(dir, "a.yaml"), "schema: 1\nid: alpha\nprompt: a\n")
	probes, err := loadProbes(dir, "all")
	if err != nil || len(probes) != 2 || probes[0].ID != "alpha" {
		t.Fatalf("loadProbes = %#v, %v", probes, err)
	}
	probes, err = loadProbes(dir, "beta")
	if err != nil || len(probes) != 1 || probes[0].ID != "beta" {
		t.Fatalf("filtered probes = %#v, %v", probes, err)
	}

	bad := t.TempDir()
	mustWrite(t, filepath.Join(bad, "bad.yaml"), "schema: [\n")
	if _, err := loadProbes(bad, "all"); err == nil {
		t.Fatal("invalid YAML returned nil")
	}
	mustWrite(t, filepath.Join(bad, "bad.yaml"), "schema: 1\n")
	if _, err := loadProbes(bad, "all"); err == nil {
		t.Fatal("missing id returned nil")
	}
	if _, err := loadProbes(filepath.Join(dir, "missing"), "all"); err == nil {
		t.Fatal("missing dir returned nil")
	}

	work := filepath.Join(t.TempDir(), "work")
	if err := materializeFixture(work, fixtureSpec{Files: map[string]string{"nested/a.txt": "hello"}}); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(filepath.Join(work, "nested", "a.txt")); string(body) != "hello" {
		t.Fatalf("fixture body = %q", body)
	}
	if err := materializeFixture(work, fixtureSpec{Files: map[string]string{"../escape": "x"}}); err == nil {
		t.Fatal("escaping fixture returned nil")
	}
}

func TestParseEventsAndExpectations(t *testing.T) {
	data := strings.Join([]string{
		"noise", "", "{bad",
		`{"kind":"TOOL_CALL_START","data":{"tool_name":"shell"}}`,
		`{"kind":"TOOL_CALL_END","data":{"tool_name":"shell","error":"boom"}}`,
		`{"kind":"COMMUNICATE","data":{"message":"done now"}}`,
	}, "\n")
	counts, errs, messages := parseEvents([]byte(data))
	if counts["shell"] != 1 || errs["shell"] != 1 || len(messages) != 1 {
		t.Fatalf("parsed = %v %v %v", counts, errs, messages)
	}

	work := t.TempDir()
	mustWrite(t, filepath.Join(work, "artifact.txt"), "hello world")
	yes, no := true, false
	probe := probeFile{Expect: expectSpec{
		Calls:          []expectedCall{{Tool: "read", Min: 2}, {Tool: "write"}},
		ForbiddenCalls: []string{"shell"},
		Artifacts: []artifactExpect{
			{Path: "artifact.txt", Exists: &yes, Contains: "missing"},
			{Path: "missing.txt", Exists: &no},
		},
		FinalContains: []string{"absent", "done"},
	}}
	res := probeResult{
		FinalOutput:         "final",
		CommunicateMessages: []string{"done via message"},
		CanonicalToolCounts: map[string]int{"read": 1, "shell": 1},
		ModelToolCounts:     map[string]int{"read": 3},
		ToolErrors:          map[string]int{"read": 1, "zero": 0},
	}
	findings := evaluateExpectations(unsandboxedChecks, work, probe, res)
	if len(findings) != 5 {
		t.Fatalf("findings = %#v", findings)
	}
	if !resultContains(res, "done") || resultContains(res, "never") {
		t.Fatal("resultContains mismatch")
	}
}

func TestAvailabilityProfilesAndInfraClassification(t *testing.T) {
	probe := probeFile{Skip: map[string]string{"if_unavailable": "shell"}}
	if got := unavailableFinding(probe, map[string]bool{"shell": true}); got != nil {
		t.Fatalf("available finding = %#v", got)
	}
	if got := unavailableFinding(probe, nil); got == nil || got.Detail != "shell" {
		t.Fatalf("unavailable finding = %#v", got)
	}
	if got := unavailableFinding(probeFile{}, nil); got != nil {
		t.Fatalf("empty skip finding = %#v", got)
	}
	for _, text := range []string{"insufficient_quota", "RATE LIMIT", "429", "no provider", "unknown provider", "API KEY"} {
		if !looksInfraError(text) {
			t.Fatalf("looksInfraError(%q) = false", text)
		}
	}
	if looksInfraError("ordinary failure") {
		t.Fatal("ordinary failure classified as infra")
	}

	p := provider.NewOpenAIProfile("model")
	if got, err := cmdutil.ApplyFastCheapModel(nil, "x", nil); err != nil || got != nil {
		t.Fatalf("nil profile = %v, %v", got, err)
	}
	if got, err := cmdutil.ApplyFastCheapModel(p, " ", nil); err != nil || got != p {
		t.Fatalf("blank model = %v, %v", got, err)
	}
	if _, err := cmdutil.ApplyFastCheapModel(p, "other/cheap", llm.NewClient()); !errors.Is(err, cmdutil.ErrFastCheapProviderUnavailable) {
		t.Fatalf("missing cheap provider error = %v, want ErrFastCheapProviderUnavailable", err)
	}
}

func TestRootSessionAndResultPersistence(t *testing.T) {
	state := t.TempDir()
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := old.Add(time.Hour)
	const childID = "02wMz5Txv1C3Hut0M8GCeB"
	const newID = "02wMz5Txv2enqVTitaig6F"
	const oldID = "02wMz5Txv3fQm7JtYx4a8P"
	for _, meta := range []schema.SessionMeta{
		{ID: childID, IsSubagent: true, CreatedAt: old.Add(-time.Hour)},
		{ID: newID, CreatedAt: newer},
		{ID: oldID, CreatedAt: old},
	} {
		if err := schema.SaveSessionMeta(state, meta); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(state, "sessions", "invalid.meta.json"), "{")
	if id, err := rootSessionID(state); err != nil || id != oldID {
		t.Fatalf("rootSessionID = %q, %v", id, err)
	}
	if _, err := rootSessionID(t.TempDir()); err == nil {
		t.Fatal("empty root session returned nil")
	}

	out := t.TempDir()
	res := probeResult{Schema: 1, Probe: "a/b", Model: "m", Repetition: 2, Status: "passed"}
	if err := writeProbeResult(out, res); err != nil {
		t.Fatal(err)
	}
	if err := writeSummary(out, []probeResult{res}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(out, "a-b", "rep-02", "result.json"),
		filepath.Join(out, "results.jsonl"), filepath.Join(out, "summary.json"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("missing %s: %v", path, err)
		}
	}
}

func TestRunCLIProbe(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nprintf 'ok\\n'\nprintf '%s\\n' '{\"kind\":\""+string(events.EventCommunicate)+"\",\"data\":{\"message\":\"hi\"}}' >&2\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := runCLIProbe(context.Background(), runConfig{evenerBin: bin, model: "openai/m", reasoningEffort: "low"}, probeFile{Prompt: "p"}, probeResult{WorkDir: t.TempDir(), StateDir: t.TempDir()}, &stdout, &stderr)
	if err != nil || !strings.Contains(stdout.String(), "ok") || !strings.Contains(stderr.String(), "COMMUNICATE") {
		t.Fatalf("runCLIProbe = %q %q %v", stdout.String(), stderr.String(), err)
	}
}

func TestCatalogAndSuiteOffline(t *testing.T) {
	tools, err := catalogTools(provider.EmbeddedRegistry(), "openai/gpt-5.4-mini")
	if err != nil || len(tools) == 0 {
		t.Fatalf("catalogTools = %d, %v", len(tools), err)
	}
	if err := runCatalog([]string{"--model", "openai/gpt-5.4-mini"}); err != nil {
		t.Fatal(err)
	}
	if err := runCatalog([]string{"--model", "openai/gpt-5.4-mini", "--json"}); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	probes := filepath.Join(dir, "probes")
	mustWrite(t, filepath.Join(probes, "probe.yaml"), "schema: 1\nid: local\nprompt: hello\nexpect:\n  final_contains: [ok]\n")
	bin := filepath.Join(dir, "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nprintf 'ok\\n'\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	err = runSuite([]string{"--model", "openai/gpt-5.4-mini", "--probes-dir", probes, "--out", out, "--evener-bin", bin, "--repetitions", "2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runSuite([]string{"--model", "openai/gpt-5.4-mini", "--probes-dir", probes, "--probe", "missing", "--out", filepath.Join(dir, "none"), "--evener-bin", bin}); err == nil {
		t.Fatal("empty selection returned nil")
	}
}

// TestSuiteResolvesModelsOnConfiguredProviders: a run resolves its model on
// the registry evener itself uses, so a provider instance the user configured,
// such as a gateway, resolves the way evener resolves it. Not parallel: it
// replaces the registry loader TestMain installs.
func TestSuiteResolvesModelsOnConfiguredProviders(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "providers.toml")
	mustWrite(t, config, "[providers.gw]\nprotocol = \"openai-chat\"\nbase_url = \"https://gw.example.test/v1\"\nauth = \"none\"\n\n[providers.gw.models.\"flash-1\"]\n")
	loadTestDefault := runnerLoadRegistry
	t.Cleanup(func() { runnerLoadRegistry = loadTestDefault })
	runnerLoadRegistry = func() (*registry.Registry, error) {
		return registry.Load(registry.WithConfigPath(config), registry.WithStateRoot(filepath.Join(dir, "state")),
			registry.WithOffline(true), registry.WithoutCache(), registry.WithEnv(func(string) (string, bool) { return "", false }))
	}
	probes := filepath.Join(dir, "probes")
	mustWrite(t, filepath.Join(probes, "probe.yaml"), "schema: 1\nid: local\nprompt: hello\nexpect:\n  final_contains: [ok]\n")
	bin := filepath.Join(dir, "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nprintf 'ok\\n'\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runSuite([]string{"--model", "gw/flash-1", "--probes-dir", probes, "--out", filepath.Join(dir, "out"), "--evener-bin", bin}); err != nil {
		t.Fatalf("run on a configured instance: %v", err)
	}
}

func TestRunProbeOfflineStates(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nprintf 'ok final\\n'\nprintf '%s\\n' '{\"kind\":\"TOOL_CALL_START\",\"data\":{\"tool_name\":\"read\"}}' >&2\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// timeout 0: no per-probe deadline. This test is fully offline and
	// deterministic; go test's -timeout is the hang backstop, so a loaded
	// host can no longer kill a legitimately slow child mid-probe (kata
	// 73cb, superseding the 2026-07-13 five-second guard).
	cfg := runConfig{model: "openai/m", harness: "cli", outDir: filepath.Join(dir, "out"), evenerBin: bin, timeout: 0, reasoningEffort: "low"}
	probe := probeFile{ID: "pass", Prompt: "hello", Fixture: fixtureSpec{Files: map[string]string{"a.txt": "a"}}, Expect: expectSpec{Calls: []expectedCall{{Tool: "read"}}, FinalContains: []string{"ok"}}}
	if res := runProbe(cfg, probe, 1, map[string]bool{}, nil); res.Status != "passed" {
		t.Fatalf("pass result = %#v", res)
	}

	skip := probeFile{ID: "skip", Skip: map[string]string{"if_unavailable": "missing"}}
	if res := runProbe(cfg, skip, 1, nil, nil); res.Status != "skipped_unavailable" {
		t.Fatalf("skip result = %#v", res)
	}

	badFixture := probeFile{ID: "fixture", Fixture: fixtureSpec{Files: map[string]string{"../bad": "x"}}}
	if res := runProbe(cfg, badFixture, 1, nil, nil); res.Error == "" || len(res.Findings) != 1 {
		t.Fatalf("fixture result = %#v", res)
	}

	failBin := filepath.Join(dir, "fail-evener")
	mustWrite(t, failBin, "#!/bin/sh\nprintf 'rate limit' >&2\nexit 1\n")
	if err := os.Chmod(failBin, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.evenerBin = failBin
	if res := runProbe(cfg, probeFile{ID: "infra"}, 1, nil, nil); res.Status != "blocked_infra" {
		t.Fatalf("infra result = %#v", res)
	}
}

// TestRunProbeRecordsEnvMode pins that result.json names which environment
// mode a run used (#3227): a caller reading results after the fact must be
// able to tell a hermetic run from a debugging --inherit-operator-env run
// without re-deriving it from flags or logs.
func TestRunProbeRecordsEnvMode(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nprintf 'ok\\n'\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	probe := probeFile{ID: "pass", Prompt: "hello"}

	hermetic := runConfig{model: "openai/m", harness: "cli", outDir: filepath.Join(dir, "out-hermetic"), evenerBin: bin, timeout: 0, reasoningEffort: "low"}
	if res := runProbe(hermetic, probe, 1, map[string]bool{}, nil); res.EnvMode != "hermetic" {
		t.Fatalf("EnvMode = %q, want %q", res.EnvMode, "hermetic")
	}

	inherit := hermetic
	inherit.outDir = filepath.Join(dir, "out-inherit")
	inherit.inheritOperatorEnv = true
	if res := runProbe(inherit, probe, 1, map[string]bool{}, nil); res.EnvMode != "inherit_operator_env" {
		t.Fatalf("EnvMode = %q, want %q", res.EnvMode, "inherit_operator_env")
	}
}

// TestSelectionSummaryReportsActualSelectedSet covers kata 73cb(a): a
// scoped "--probe" request must never silently broaden without the caller
// seeing exactly what was selected. "all" still means every probe under
// --probes-dir, but the runner must name the resulting count and the exact
// probe ids before launching any live request, so a seven-probe request that
// somehow resolves against a directory holding twenty-seven probes is
// visible in the output rather than silently expanding.
func TestSelectionSummaryReportsActualSelectedSet(t *testing.T) {
	scoped := []probeFile{{ID: "shell.a"}, {ID: "shell.b"}}
	cfg := runConfig{model: "openai/m", probeFilter: "all", probesDir: "probes/shell-only", outDir: "/tmp/out"}
	summary := selectionSummary(cfg, scoped)
	if !strings.Contains(summary, "selected=2") {
		t.Fatalf("summary missing selected count: %q", summary)
	}
	if !strings.Contains(summary, "shell.a") || !strings.Contains(summary, "shell.b") {
		t.Fatalf("summary missing selected probe ids: %q", summary)
	}
	if !strings.Contains(summary, "probes-dir=probes/shell-only") {
		t.Fatalf("summary missing source probes-dir: %q", summary)
	}

	full := make([]probeFile, 0, 27)
	for i := range 27 {
		full = append(full, probeFile{ID: fmt.Sprintf("probe-%02d", i)})
	}
	fullCfg := runConfig{model: "openai/m", probeFilter: "all", probesDir: "probes", outDir: "/tmp/out"}
	fullSummary := selectionSummary(fullCfg, full)
	if !strings.Contains(fullSummary, "selected=27") {
		t.Fatalf("full summary missing selected=27: %q", fullSummary)
	}
	// The scoped call above reported selected=2 and the full call here
	// reports selected=27: the count tracks the actual selected set, not a
	// fixed/stale value, which is what distinguishes a scoped request from
	// a silently-broadened one.
}

// TestClassifyProbeErrorDistinguishesHarnessFromModel covers kata 73cb(b):
// a harness-side failure (the runner couldn't even spawn the probe
// subprocess) must be classified distinctly from a genuine model/tool
// runtime failure, so reporting never blames the model for plumbing.
func TestClassifyProbeErrorDistinguishesHarnessFromModel(t *testing.T) {
	// A spawn failure: the binary doesn't exist, so exec never started it.
	_, lookErr := exec.LookPath(filepath.Join(t.TempDir(), "definitely-not-a-binary"))
	if lookErr == nil {
		t.Fatal("expected LookPath to fail for a nonexistent binary")
	}
	category, status := classifyProbeError(lookErr, nil, "")
	if category != "harness" || status != "blocked_harness" {
		t.Fatalf("spawn failure classified as category=%q status=%q, want harness/blocked_harness", category, status)
	}

	// A genuine model/tool runtime failure: the process ran and exited
	// nonzero, or otherwise failed in a way that isn't a harness plumbing
	// issue and isn't an infra signal.
	modelErr := errors.New("exit status 1")
	category, status = classifyProbeError(modelErr, nil, "")
	if category != "runtime" || category == "harness" {
		t.Fatalf("model failure classified as category=%q status=%q, want runtime (not harness)", category, status)
	}

	// Infra classification still takes precedence over harness/runtime.
	category, status = classifyProbeError(modelErr, context.DeadlineExceeded, "")
	if category != "infra" || status != "blocked_infra" {
		t.Fatalf("timeout classified as category=%q status=%q, want infra/blocked_infra", category, status)
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := writeFixture(path, body, nil); err != nil {
		t.Fatal(err)
	}
}

// writeFixture writes body to path under the ForkLock read guard, returning the
// error so a caller can drive it off the test goroutine. When onAcquire is
// non-nil it is called with ForkLock held for reading, so a test can start
// probing only after the guard is actually held. The hook is per call, not
// package state, because sibling parallel tests write fixtures concurrently.
//
// A freshly written executable can fail execve with ETXTBSY ("text file busy"):
// os.WriteFile holds the file open for writing, and if a sibling parallel test
// forks for its own os/exec during that window, the forked child inherits the
// still-open write fd, so execve of this file is refused until that child execs.
// syscall.ForkLock is the standard guard (Go issue #22315): fork/exec takes it
// for writing, so holding it for reading across the whole write excludes any
// concurrent fork; once the fd is closed no child can inherit it. Every fixture
// write lands here, so taking the lock on every write forecloses the hazard by
// construction rather than leaning on test ordering.
func writeFixture(path, body string, onAcquire func()) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if onAcquire != nil {
		onAcquire()
	}
	return os.WriteFile(path, []byte(body), 0o644)
}

// TestWriteProbeResultFailsWhenAnOutputCannotBeWritten: a result that is not
// on disk must surface as an error, because a run that reports success
// without its result files is read as a pass by whoever collects them. Each
// case puts a file where a directory belongs, or the reverse.
func TestWriteProbeResultFailsWhenAnOutputCannotBeWritten(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, out string)
		res   probeResult
	}{
		{
			name: "output directory is a file",
			setup: func(t *testing.T, out string) {
				mustWrite(t, out, "x")
			},
			res: probeResult{Probe: "p", Repetition: 1},
		},
		{
			name: "result.json is a directory",
			setup: func(t *testing.T, out string) {
				if err := os.MkdirAll(filepath.Join(out, "p", "rep-01", "result.json"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			res: probeResult{Probe: "p", Repetition: 1},
		},
		{
			name: "results.jsonl is a directory",
			setup: func(t *testing.T, out string) {
				if err := os.MkdirAll(filepath.Join(out, "results.jsonl"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			res: probeResult{Probe: "p", Repetition: 1},
		},
		{
			name:  "result cannot be encoded",
			setup: func(t *testing.T, out string) {},
			res:   probeResult{Probe: "p", Repetition: 1, Metrics: map[string]any{"ratio": math.NaN()}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			tc.setup(t, out)
			if err := writeProbeResult(out, tc.res); err == nil {
				t.Fatal("writeProbeResult returned nil though a result file was not written")
			}
		})
	}
}

func TestWriteSummaryFailsWhenTheOutputDirectoryIsAFile(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	mustWrite(t, out, "x")
	if err := writeSummary(out, nil); err == nil {
		t.Fatal("writeSummary returned nil though summary.json cannot be written")
	}
}

// TestRunSuiteFailsWhenAResultCannotBeWritten: runSuite returns the write
// error rather than a nil that main would turn into a zero exit status. The
// fake worker puts a directory where the run's result.json belongs, since a
// non-empty --out is refused before the run starts.
func TestRunSuiteFailsWhenAResultCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	probes := filepath.Join(dir, "probes")
	mustWrite(t, filepath.Join(probes, "probe.yaml"), "schema: 1\nid: local\nprompt: hello\nexpect:\n  final_contains: [ok]\n")
	out := filepath.Join(dir, "out")
	bin := filepath.Join(dir, "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nmkdir -p '"+filepath.Join(out, "local", "rep-01", "result.json")+"'\nprintf 'ok\\n'\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	err := runSuite([]string{"--model", "openai/gpt-5.4-mini", "--probes-dir", probes, "--out", out, "--evener-bin", bin})
	if err == nil {
		t.Fatal("runSuite returned nil though a result.json could not be written")
	}
}

// TestMainExitStatus runs main in a child process: a failing command exits
// non-zero and a succeeding one exits zero.
func TestMainExitStatus(t *testing.T) {
	if args, ok := os.LookupEnv("FLUENCY_TEST_MAIN_ARGS"); ok {
		os.Args = append([]string{"evener-fluency"}, strings.Fields(args)...)
		main()
		return
	}
	cases := []struct {
		name     string
		args     string
		wantExit int
	}{
		{"help succeeds", "help", 0},
		{"unknown subcommand fails", "bogus", 1},
		{"rejected run flags fail", "run --harness bogus", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestMainExitStatus$")
			cmd.Env = append(os.Environ(), "FLUENCY_TEST_MAIN_ARGS="+tc.args)
			err := cmd.Run()
			got := 0
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				got = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if got != tc.wantExit {
				t.Fatalf("exit status = %d, want %d", got, tc.wantExit)
			}
		})
	}
}

func TestDefaultModelPrefersTheFluencyModelThenTheEvenerModel(t *testing.T) {
	t.Setenv(envvars.EVENERFluencyModel.Name, "x/fluency")
	t.Setenv(envvars.EVENERModel.Name, "a/evener")
	if got := defaultModel(); got != "x/fluency" {
		t.Fatalf("defaultModel = %q, want the fluency model", got)
	}
	t.Setenv(envvars.EVENERFluencyModel.Name, "")
	if got := defaultModel(); got != "a/evener" {
		t.Fatalf("defaultModel = %q, want the evener model", got)
	}
	t.Setenv(envvars.EVENERModel.Name, "")
	if got := defaultModel(); !strings.Contains(got, "/") {
		t.Fatalf("defaultModel = %q, want a provider/model fallback", got)
	}
}

func TestRunRejectsBadFlagsAndUnusableOutputDirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	mustWrite(t, file, "x")
	for name, args := range map[string][]string{
		"catalog flag":           {"catalog", "--bad-flag"},
		"run flag":               {"run", "--bad-flag"},
		"out directory is file":  {"run", "--out", filepath.Join(file, "child"), "--evener-bin", file},
		"no repetitions":         {"run", "--repetitions", "0"},
		"unknown catalog model":  {"catalog", "--model", "bad"},
		"unreadable probes path": {"run", "--probes-dir", filepath.Join(t.TempDir(), "missing"), "--out", t.TempDir(), "--evener-bin", file},
	} {
		t.Run(name, func(t *testing.T) {
			if err := run(args); err == nil {
				t.Fatalf("run(%v) returned nil", args)
			}
		})
	}
}

func TestBuildEvenerFailsWhenItCannotBuild(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	mustWrite(t, file, "x")
	if _, err := buildEvener(filepath.Join(file, "child")); err == nil {
		t.Fatal("buildEvener returned nil with a file where its output directory belongs")
	}
	t.Setenv("PATH", "")
	if _, err := buildEvener(t.TempDir()); err == nil {
		t.Fatal("buildEvener returned nil with no go toolchain on PATH")
	}
}

func TestCLIProbeCommandBlanksTheOpenAIKeyOnlyWhenAsked(t *testing.T) {
	res := probeResult{WorkDir: t.TempDir(), StateDir: t.TempDir()}
	blank := envvars.OpenAIAPIKey.Assignment("")
	for _, blanked := range []bool{false, true} {
		cmd, err := cliProbeCommand(context.Background(), runConfig{evenerBin: "evener", model: "openai/m", reasoningEffort: "low", clearOpenAIAPIKey: blanked}, probeFile{Prompt: "p"}, res)
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(cmd.Env, blank); got != blanked {
			t.Fatalf("clearOpenAIAPIKey=%v: child env blanks the key = %v", blanked, got)
		}
	}
}

func TestClassifyToolCallIgnoresUnknownTools(t *testing.T) {
	if inv, test, edit := classifyToolCall("not_a_tool", `{"command":"go test ./..."}`); inv || test || edit {
		t.Fatalf("classifyToolCall(unknown) = %v %v %v, want none", inv, test, edit)
	}
}

func TestLoadProbesFailsOnAnUnreadableProbeFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "missing-target"), filepath.Join(dir, "broken.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, err := loadProbes(dir, "all"); err == nil {
		t.Fatal("loadProbes returned nil for a probe file it cannot read")
	}
}

func TestMaterializeFixtureFailsWhenAFileIsInTheWay(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	mustWrite(t, file, "x")
	if err := materializeFixture(filepath.Join(file, "child"), fixtureSpec{}); err == nil {
		t.Fatal("materializeFixture returned nil with a file where the work directory belongs")
	}
	work := t.TempDir()
	mustWrite(t, filepath.Join(work, "blocked"), "x")
	if err := materializeFixture(work, fixtureSpec{Files: map[string]string{"blocked/child": "x"}}); err == nil {
		t.Fatal("materializeFixture returned nil with a file where a fixture directory belongs")
	}
	if err := os.Mkdir(filepath.Join(work, "as-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := materializeFixture(work, fixtureSpec{Files: map[string]string{"as-dir": "x"}}); err == nil {
		t.Fatal("materializeFixture returned nil with a directory where a fixture file belongs")
	}
}

func TestSessionStateReadersReportWhatTheyCannotRead(t *testing.T) {
	// "[" is a malformed glob pattern, so the session listing itself fails.
	if _, err := rootSessionID("["); err == nil {
		t.Fatal("rootSessionID returned nil for an unlistable state directory")
	}
	if _, err := allTranscriptToolCounts(t.Context(), "["); err == nil {
		t.Fatal("allTranscriptToolCounts returned nil for an unlistable state directory")
	}

	state := t.TempDir()
	const rootID = "02wMz5Txv1C3Hut0M8GCeB"
	if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: rootID, CreatedAt: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}); err != nil {
		t.Fatal(err)
	}
	// A directory named like a meta file cannot be read and is skipped.
	if err := os.Mkdir(filepath.Join(state, "sessions", "unreadable.meta.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if id, err := rootSessionID(state); err != nil || id != rootID {
		t.Fatalf("rootSessionID = %q, %v, want the readable root session", id, err)
	}

	writeFluencyTranscript(t, state, rootID, []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{fluencyToolCall("read_file", `{}`)}}),
	})
	// A transcript file with no session id in its name is not a session.
	mustWrite(t, filepath.Join(state, "sessions", ".transcript.jsonl"), "bad")
	counts, err := allTranscriptToolCounts(t.Context(), state)
	if err != nil {
		t.Fatalf("allTranscriptToolCounts = %v, want the nameless file ignored", err)
	}
	assertToolCount(t, counts, "read_file", 1)

	mustWrite(t, filepath.Join(state, "sessions", "bad.transcript.jsonl"), "bad")
	if _, err := allTranscriptToolCounts(t.Context(), state); err == nil {
		t.Fatal("allTranscriptToolCounts returned nil though a transcript is corrupt")
	}
}

func TestCatalogToolsFailsForAnUnknownModelAndAnUnusableTempDir(t *testing.T) {
	if _, err := catalogTools(provider.EmbeddedRegistry(), "unknown/model"); err == nil {
		t.Fatal("catalogTools returned nil for an unknown model")
	}
	file := filepath.Join(t.TempDir(), "file")
	mustWrite(t, file, "x")
	t.Setenv("TMPDIR", file)
	if _, err := catalogTools(provider.EmbeddedRegistry(), "openai/gpt-5.4-mini"); err == nil {
		t.Fatal("catalogTools returned nil with a file as TMPDIR")
	}
}

// TestRunSuiteFailsOnAnUnknownModelAndDefaultsItsOutputDirectory: with no
// --out, results go under tools/tool-fluency/results in the working
// directory, even when the run then selects no probes. Not parallel: it
// changes the working directory.
func TestRunSuiteFailsOnAnUnknownModelAndDefaultsItsOutputDirectory(t *testing.T) {
	dir := t.TempDir()
	probes := filepath.Join(dir, "probes")
	mustWrite(t, filepath.Join(probes, "probe.yaml"), "schema: 1\nid: local\nprompt: hello\n")
	bin := filepath.Join(dir, "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nprintf 'ok\\n'\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runSuite([]string{"--model", "unknown/model", "--probes-dir", probes, "--out", filepath.Join(dir, "out"), "--evener-bin", bin}); err == nil {
		t.Fatal("runSuite returned nil for a model the registry does not know")
	}

	t.Chdir(dir)
	if err := runSuite([]string{"--model", "openai/gpt-5.4-mini", "--probes-dir", probes, "--probe", "missing", "--evener-bin", bin}); err == nil {
		t.Fatal("runSuite returned nil for an empty probe selection")
	}
	runs, err := filepath.Glob(filepath.Join(dir, "tools", "tool-fluency", "results", "*"))
	if err != nil || len(runs) != 1 {
		t.Fatalf("default output directories = %v, %v, want one", runs, err)
	}
}

func TestRunSubcommands(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	mustWrite(t, file, "x")
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{"no arguments", nil, true},
		{"help subcommand", []string{"help"}, false},
		{"short help flag", []string{"-h"}, false},
		{"long help flag", []string{"--help"}, false},
		{"unknown subcommand", []string{"bogus"}, true},
		{"bad catalog model", []string{"catalog", "--model", "bad"}, true},
		{"zero repetitions", []string{"run", "--repetitions", "0"}, true},
		{"catalog flag", []string{"catalog", "--bad-flag"}, true},
		{"run flag", []string{"run", "--bad-flag"}, true},
		{"out directory is file", []string{"run", "--out", filepath.Join(file, "child"), "--evener-bin", file}, true},
		{"unreadable probes path", []string{"run", "--probes-dir", filepath.Join(t.TempDir(), "missing"), "--out", t.TempDir(), "--evener-bin", file}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := run(tc.args); (err != nil) != tc.wantErr {
				t.Fatalf("run(%v) error = %v, wantErr %v", tc.args, err, tc.wantErr)
			}
		})
	}
}

func TestRunProbeStatesAndEnvModes(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	mustWrite(t, bin, "#!/bin/sh\nprintf 'ok final\\n'\nprintf '%s\\n' '{\"kind\":\"TOOL_CALL_START\",\"data\":{\"tool_name\":\"read\"}}' >&2\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	failBin := filepath.Join(dir, "fail-evener")
	mustWrite(t, failBin, "#!/bin/sh\nprintf 'rate limit' >&2\nexit 1\n")
	if err := os.Chmod(failBin, 0o755); err != nil {
		t.Fatal(err)
	}
	envBin := filepath.Join(dir, "env-evener")
	mustWrite(t, envBin, "#!/bin/sh\nprintf 'ok\\n'\n")
	if err := os.Chmod(envBin, 0o755); err != nil {
		t.Fatal(err)
	}
	base := runConfig{model: "openai/m", harness: "cli", outDir: filepath.Join(dir, "out"), evenerBin: bin, timeout: 0, reasoningEffort: "low"}
	infraCfg := base
	infraCfg.evenerBin = failBin
	hermeticCfg := runConfig{model: "openai/m", harness: "cli", outDir: filepath.Join(dir, "out-hermetic"), evenerBin: envBin, timeout: 0, reasoningEffort: "low"}
	inheritCfg := hermeticCfg
	inheritCfg.outDir = filepath.Join(dir, "out-inherit")
	inheritCfg.inheritOperatorEnv = true
	passProbe := probeFile{ID: "pass", Prompt: "hello", Fixture: fixtureSpec{Files: map[string]string{"a.txt": "a"}}, Expect: expectSpec{Calls: []expectedCall{{Tool: "read"}}, FinalContains: []string{"ok"}}}
	envProbe := probeFile{ID: "pass", Prompt: "hello"}

	for _, tc := range []struct {
		name  string
		cfg   runConfig
		probe probeFile
		avail map[string]bool
		check func(t *testing.T, res probeResult)
	}{
		{
			name: "passing probe", cfg: base, probe: passProbe, avail: map[string]bool{},
			check: func(t *testing.T, res probeResult) {
				if res.Status != "passed" {
					t.Fatalf("pass result = %#v", res)
				}
			},
		},
		{
			name: "unavailable probe is skipped", cfg: base, avail: nil,
			probe: probeFile{ID: "skip", Skip: map[string]string{"if_unavailable": "missing"}},
			check: func(t *testing.T, res probeResult) {
				if res.Status != "skipped_unavailable" {
					t.Fatalf("skip result = %#v", res)
				}
			},
		},
		{
			name: "escaping fixture records one finding", cfg: base, avail: nil,
			probe: probeFile{ID: "fixture", Fixture: fixtureSpec{Files: map[string]string{"../bad": "x"}}},
			check: func(t *testing.T, res probeResult) {
				if res.Error == "" || len(res.Findings) != 1 {
					t.Fatalf("fixture result = %#v", res)
				}
			},
		},
		{
			name: "rate limited worker is blocked infra", cfg: infraCfg, probe: probeFile{ID: "infra"}, avail: nil,
			check: func(t *testing.T, res probeResult) {
				if res.Status != "blocked_infra" {
					t.Fatalf("infra result = %#v", res)
				}
			},
		},
		{
			name: "hermetic run records its env mode", cfg: hermeticCfg, probe: envProbe, avail: map[string]bool{},
			check: func(t *testing.T, res probeResult) {
				if res.EnvMode != "hermetic" {
					t.Fatalf("EnvMode = %q, want %q", res.EnvMode, "hermetic")
				}
			},
		},
		{
			name: "inherit operator env records its env mode", cfg: inheritCfg, probe: envProbe, avail: map[string]bool{},
			check: func(t *testing.T, res probeResult) {
				if res.EnvMode != "inherit_operator_env" {
					t.Fatalf("EnvMode = %q, want %q", res.EnvMode, "inherit_operator_env")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runProbe(tc.cfg, tc.probe, 1, tc.avail, nil)
			tc.check(t, res)
		})
	}
}

func TestOutputWritesFailWhenTheyCannotWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, out string)
		write func(out string) error
	}{
		{
			name: "output directory is a file",
			setup: func(t *testing.T, out string) {
				mustWrite(t, out, "x")
			},
			write: func(out string) error {
				return writeProbeResult(out, probeResult{Probe: "p", Repetition: 1})
			},
		},
		{
			name: "result.json is a directory",
			setup: func(t *testing.T, out string) {
				if err := os.MkdirAll(filepath.Join(out, "p", "rep-01", "result.json"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			write: func(out string) error {
				return writeProbeResult(out, probeResult{Probe: "p", Repetition: 1})
			},
		},
		{
			name: "results.jsonl is a directory",
			setup: func(t *testing.T, out string) {
				if err := os.MkdirAll(filepath.Join(out, "results.jsonl"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			write: func(out string) error {
				return writeProbeResult(out, probeResult{Probe: "p", Repetition: 1})
			},
		},
		{
			name:  "result cannot be encoded",
			setup: func(t *testing.T, out string) {},
			write: func(out string) error {
				return writeProbeResult(out, probeResult{Probe: "p", Repetition: 1, Metrics: map[string]any{"ratio": math.NaN()}})
			},
		},
		{
			name: "summary output directory is a file",
			setup: func(t *testing.T, out string) {
				mustWrite(t, out, "x")
			},
			write: func(out string) error {
				return writeSummary(out, nil)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out")
			tc.setup(t, out)
			if err := tc.write(out); err == nil {
				t.Fatal("output write returned nil though the file was not written")
			}
		})
	}
}
