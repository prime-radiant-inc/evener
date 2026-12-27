package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// saveMeta writes a session meta into stateDir. UpdatedAt orders the implicit
// --resume-last pick.
func saveMeta(t *testing.T, stateDir string, meta schema.SessionMeta) {
	t.Helper()
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta(%s): %v", meta.ID, err)
	}
}

// errRestoreReached is the error a stub restore returns so an UNGUARDED resume
// returns promptly instead of provisioning a session around a delegate.
var errRestoreReached = errors.New("restore reached: the guard did not refuse the delegate resume")

func failRestore(t *testing.T) func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
	t.Helper()
	return func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, meta schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
		t.Errorf("restore ran for delegate %s: the guard must refuse before any restore", meta.ID)
		return nil, errRestoreReached
	}
}

// TestResumeOfDelegateIsRefused pins #4442's ruling at the operations the user
// types: `evener serve --resume <delegate-id>` and `evener --resume
// <delegate-id>` must fail loudly instead of restoring the delegate as a root
// runtime with a root delegation allowance and the delegate tool. The restore is
// stubbed to fail, so the test also proves the refusal fires before the restore
// is reached. A delegate whose parent is itself a delegate is refused the same
// way, and the refusal names the root of the owner chain rather than the parent
// (roborev, PR #4589).
func TestResumeOfDelegateIsRefused(t *testing.T) {
	serve := func(t *testing.T, stateDir, id string) error {
		deps := defaultServeDeps()
		deps.ensureConfigDirs = func() error { return nil }
		deps.seedMarketplaces = func(context.Context) error { return nil }
		deps.restoreSession = failRestore(t)
		return runServeWithDeps([]string{
			"--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(),
			"--resume", id,
		}, deps)
	}
	runEntry := func(t *testing.T, stateDir, id string) error {
		t.Setenv("TMPDIR", testfs.CanonicalTempDir(t))
		installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
		oldEnsure, oldRestore := runEnsureUserConfigDirs, runRestoreSession
		t.Cleanup(func() { runEnsureUserConfigDirs, runRestoreSession = oldEnsure, oldRestore })
		runEnsureUserConfigDirs = func() error { return nil }
		runRestoreSession = failRestore(t)
		return run(context.Background(), runConfig{
			workDir: stateDir, stateDir: stateDir, noDefaultMarketplaces: true, resume: id,
			stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
		})
	}
	for _, tc := range []struct {
		name   string
		nested bool
		start  func(t *testing.T, stateDir, id string) error
	}{
		{name: "serve", start: serve},
		{name: "run", start: runEntry},
		{name: "serve nested delegate", nested: true, start: serve},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := testfs.CanonicalTempDir(t)
			var id string
			if tc.nested {
				root, mid, leaf := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
				saveMeta(t, stateDir, schema.SessionMeta{ID: root, ProfileID: "openai", Model: "gpt-test"})
				saveMeta(t, stateDir, schema.SessionMeta{ID: mid, ProfileID: "openai", Model: "gpt-test", IsSubagent: true, ParentSessionID: root})
				saveMeta(t, stateDir, schema.SessionMeta{ID: leaf, ProfileID: "openai", Model: "gpt-test", IsSubagent: true, ParentSessionID: mid})
				id = leaf
			} else {
				id = identifier.MustNewSessionID()
				saveMeta(t, stateDir, schema.SessionMeta{
					ID: id, ProfileID: "openai", Model: "gpt-test",
					IsSubagent: true, ParentSessionID: identifier.MustNewSessionID(),
				})
			}
			err := tc.start(t, stateDir, id)
			if !errors.Is(err, errBareDelegateResume) {
				t.Fatalf("%s --resume of a delegate = %v, want errBareDelegateResume", tc.name, err)
			}
		})
	}
}

// TestServeResumeOfDelegateIsRefused pins #4442's ruling at the operation the
// user types: `evener serve --resume <delegate-id>` must fail loudly instead of
// restoring the delegate as a root runtime with a root delegation allowance and
// the delegate tool. The restore is stubbed to fail, so the test also proves
// the refusal fires before the restore is reached.
func TestServeResumeOfDelegateIsRefused(t *testing.T) {
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	deps.restoreSession = failRestore(t)

	stateDir := testfs.CanonicalTempDir(t)
	id := identifier.MustNewSessionID()
	saveMeta(t, stateDir, schema.SessionMeta{
		ID: id, ProfileID: "openai", Model: "gpt-test",
		IsSubagent: true, ParentSessionID: identifier.MustNewSessionID(),
	})

	err := runServeWithDeps([]string{
		"--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(),
		"--resume", id,
	}, deps)
	if !errors.Is(err, errBareDelegateResume) {
		t.Fatalf("serve --resume of a delegate = %v, want errBareDelegateResume", err)
	}
}

// TestServeResumeOfNestedDelegateIsRefused covers a delegate whose parent is
// itself a delegate: an explicit id is refused the same way, and the refusal
// names the root of the owner chain rather than the parent (roborev, PR #4589).
func TestServeResumeOfNestedDelegateIsRefused(t *testing.T) {
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	deps.restoreSession = failRestore(t)

	stateDir := testfs.CanonicalTempDir(t)
	root, mid, leaf := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
	saveMeta(t, stateDir, schema.SessionMeta{ID: root, ProfileID: "openai", Model: "gpt-test"})
	saveMeta(t, stateDir, schema.SessionMeta{ID: mid, ProfileID: "openai", Model: "gpt-test", IsSubagent: true, ParentSessionID: root})
	saveMeta(t, stateDir, schema.SessionMeta{ID: leaf, ProfileID: "openai", Model: "gpt-test", IsSubagent: true, ParentSessionID: mid})

	err := runServeWithDeps([]string{
		"--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(),
		"--resume", leaf,
	}, deps)
	if !errors.Is(err, errBareDelegateResume) {
		t.Fatalf("serve --resume of a nested delegate = %v, want errBareDelegateResume", err)
	}
}

// TestRunResumeOfDelegateIsRefused pins the same ruling on the default command:
// `evener --resume <delegate-id>` restores through the same path and must fail
// the same way, before the restore is reached.
func TestRunResumeOfDelegateIsRefused(t *testing.T) {
	t.Setenv("TMPDIR", testfs.CanonicalTempDir(t))
	installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
	oldEnsure, oldRestore := runEnsureUserConfigDirs, runRestoreSession
	t.Cleanup(func() { runEnsureUserConfigDirs, runRestoreSession = oldEnsure, oldRestore })
	runEnsureUserConfigDirs = func() error { return nil }
	runRestoreSession = failRestore(t)

	stateDir := testfs.CanonicalTempDir(t)
	id := identifier.MustNewSessionID()
	saveMeta(t, stateDir, schema.SessionMeta{
		ID: id, ProfileID: "openai", Model: "gpt-test",
		IsSubagent: true, ParentSessionID: identifier.MustNewSessionID(),
	})

	err := run(context.Background(), runConfig{
		workDir: stateDir, stateDir: stateDir, noDefaultMarketplaces: true, resume: id,
		stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
	})
	if !errors.Is(err, errBareDelegateResume) {
		t.Fatalf("run --resume of a delegate = %v, want errBareDelegateResume", err)
	}
}

func checkSavedSessionCLI(t *testing.T, dir, id, flag string, wantExit int) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	adapter := &scriptedProvider{name: "openai"}
	installRunScriptedProvider(t, adapter)
	deps := defaultMainDeps()
	deps.args = []string{"--dir", dir, "--state-dir", dir, "--no-default-marketplaces", "--model", "openai/gpt-test", flag}
	if flag != "--resume-last" {
		deps.args = append(deps.args, id)
	}
	deps.args = append(deps.args, "input")
	var stderr bytes.Buffer
	var exit int
	deps.stdout, deps.stderr, deps.run = io.Discard, &stderr, run
	deps.exit = func(code int) { exit = code }
	mainWithDeps(deps)
	if calls := len(adapter.Requests()); exit != wantExit || (calls > 0) != (wantExit == 0) {
		t.Errorf("%s: exit=%d (want %d), native requests=%d; stderr: %s", flag, exit, wantExit, calls, &stderr)
	}
}

func TestRunRefusesACPSavedSession(t *testing.T) {
	const profile, vendorID = "pi", "vendor-session"
	for _, tc := range []struct{ flag, damage string }{
		{"--resume", "intact"}, {"--resume-with", "intact"}, {"--resume-last", "intact"},
		{"--resume-with", "missing-marker"}, {"--resume", "missing-journal"},
	} {
		t.Run(tc.flag+"/"+tc.damage, func(t *testing.T) {
			dir, id := testfs.CanonicalTempDir(t), identifier.MustNewSessionID()
			store, err := acpbridge.Open(dir, id, profile, dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(store.SetVendorID(vendorID), store.Close()); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(schema.SessionWorkDir(dir, id), "acp.json")
			journal, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			meta, err := schema.LoadSessionMeta(dir, id)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.damage {
			case "missing-marker":
				meta.ACPHarness = ""
				saveMeta(t, dir, meta)
			case "missing-journal":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			before, err := schema.ListSessionMetas(dir)
			if err != nil {
				t.Fatal(err)
			}
			checkSavedSessionCLI(t, dir, id, tc.flag, 1)
			after, err := schema.ListSessionMetas(dir)
			if err != nil || !reflect.DeepEqual(before, after) {
				source, loadErr := schema.LoadSessionMeta(dir, id)
				t.Errorf("saved sessions changed: rows %d -> %d; source ACPHarness %q -> %q; %v", len(before), len(after), meta.ACPHarness, source.ACPHarness, errors.Join(err, loadErr))
			}
			got, err := os.ReadFile(path)
			if tc.damage == "missing-journal" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("missing journal was replaced: %v", err)
				}
			} else if err != nil || !bytes.Equal(got, journal) {
				t.Errorf("owner journal changed: %v", err)
			}
			if tc.damage == "intact" {
				reopened, err := acpbridge.Open(dir, id, profile, dir)
				if err != nil {
					t.Fatalf("reopen ACP owner: %v", err)
				}
				if got := reopened.VendorID(); got != vendorID {
					t.Errorf("vendor session = %q, want %q", got, vendorID)
				}
				if err := reopened.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestRunResumeLastResolvesPastForeignHarness pins the native command's
// implicit --resume-last against records this process cannot own: whether the
// newest record belongs to a foreign harness directly or is a delegate whose
// fallback would otherwise land on one, the answer is the newest root a
// native resume can own — never a refusal while a resumable native session
// exists (roborev).
func TestRunResumeLastResolvesPastForeignHarness(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delegate bool
	}{
		{"newest foreign harness", false},
		{"delegate over foreign harness", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", testfs.CanonicalTempDir(t))
			installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
			oldEnsure, oldRestore := runEnsureUserConfigDirs, runRestoreSession
			t.Cleanup(func() { runEnsureUserConfigDirs, runRestoreSession = oldEnsure, oldRestore })
			runEnsureUserConfigDirs = func() error { return nil }
			var gotID string
			runRestoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, meta schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
				gotID = meta.ID
				return nil, errRestoreReached
			}

			stateDir := testfs.CanonicalTempDir(t)
			root := identifier.MustNewSessionID()
			saveMeta(t, stateDir, schema.SessionMeta{ID: root, ProfileID: "openai", Model: "gpt-test", UpdatedAt: time.Unix(100, 0).UTC()})
			foreign := identifier.MustNewSessionID()
			store, err := acpbridge.Open(stateDir, foreign, "pi", stateDir)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			foreignMeta, err := schema.LoadSessionMeta(stateDir, foreign)
			if err != nil {
				t.Fatal(err)
			}
			foreignMeta.UpdatedAt = time.Unix(200, 0).UTC()
			saveMeta(t, stateDir, foreignMeta)
			if tc.delegate {
				saveMeta(t, stateDir, schema.SessionMeta{ID: identifier.MustNewSessionID(), ProfileID: "openai", Model: "gpt-test", IsSubagent: true, ParentSessionID: root, UpdatedAt: time.Unix(300, 0).UTC()})
			}

			err = run(context.Background(), runConfig{
				workDir: stateDir, stateDir: stateDir, noDefaultMarketplaces: true, resumeLast: true,
				stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
			})
			if err == nil || !errors.Is(err, errRestoreReached) {
				t.Fatalf("run --resume-last = %v, want the native root resumed", err)
			}
			if gotID != root {
				t.Fatalf("run --resume-last resumed %q, want the newest native root %q", gotID, root)
			}
		})
	}
}

func TestRunUsesNativeSavedSession(t *testing.T) {
	for _, flag := range []string{"--resume", "--resume-with", "--resume-last"} {
		t.Run(flag, func(t *testing.T) {
			dir, id := testfs.CanonicalTempDir(t), identifier.MustNewSessionID()
			seedResumableSession(t, dir, id, id)
			checkSavedSessionCLI(t, dir, id, flag, 0)
			rows, err := schema.ListSessionMetas(dir)
			if err != nil || len(rows) == 0 {
				t.Fatalf("read saved sessions: rows=%d err=%v", len(rows), err)
			}
			if flag == "--resume-with" {
				if len(rows) != 2 || rows[0].ID == id || rows[0].ParentSessionID != id {
					t.Errorf("fork: rows=%d latest=%s parent=%s, source=%s", len(rows), rows[0].ID, rows[0].ParentSessionID, id)
				}
			} else if len(rows) != 1 || rows[0].ID != id {
				t.Errorf("resume: rows=%d latest=%s, source=%s", len(rows), rows[0].ID, id)
			}
		})
	}
}

// seedNewerDelegateAndOlderRoot writes an older resumable root and a newer
// delegate, and asserts the implicit --resume-last pick really is the delegate,
// so the fixture exercises the case roborev flagged.
func seedNewerDelegateAndOlderRoot(t *testing.T, stateDir string) (root, delegate string) {
	t.Helper()
	root, delegate = identifier.MustNewSessionID(), identifier.MustNewSessionID()
	saveMeta(t, stateDir, schema.SessionMeta{
		ID: root, ProfileID: "openai", Model: "gpt-test", UpdatedAt: time.Unix(100, 0).UTC(),
	})
	saveMeta(t, stateDir, schema.SessionMeta{
		ID: delegate, ProfileID: "openai", Model: "gpt-test", IsSubagent: true,
		ParentSessionID: root, UpdatedAt: time.Unix(200, 0).UTC(),
	})
	newest, err := cmdutil.ResolveSessionMeta(stateDir, "", true)
	if err != nil {
		t.Fatalf("ResolveSessionMeta(resume-last): %v", err)
	}
	if newest.ID != delegate {
		t.Fatalf("test setup: implicit pick = %s, want the newer delegate %s", newest.ID, delegate)
	}
	return root, delegate
}

// TestResumeLastResolvesToResumableRoot pins that an implicit --resume-last
// whose newest session is a delegate resumes the newest session that CAN be
// resumed, rather than refusing (roborev, PR #4589), through both entry points.
func TestResumeLastResolvesToResumableRoot(t *testing.T) {
	captureID := func(gotID *string) func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
		return func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, meta schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
			*gotID = meta.ID
			return nil, errRestoreReached
		}
	}
	serve := func(t *testing.T, stateDir string, gotID *string) error {
		deps := defaultServeDeps()
		deps.ensureConfigDirs = func() error { return nil }
		deps.seedMarketplaces = func(context.Context) error { return nil }
		deps.restoreSession = captureID(gotID)
		return runServeWithDeps([]string{
			"--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(),
			"--resume-last",
		}, deps)
	}
	runEntry := func(t *testing.T, stateDir string, gotID *string) error {
		t.Setenv("TMPDIR", testfs.CanonicalTempDir(t))
		installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
		oldEnsure, oldRestore := runEnsureUserConfigDirs, runRestoreSession
		t.Cleanup(func() { runEnsureUserConfigDirs, runRestoreSession = oldEnsure, oldRestore })
		runEnsureUserConfigDirs = func() error { return nil }
		runRestoreSession = captureID(gotID)
		return run(context.Background(), runConfig{
			workDir: stateDir, stateDir: stateDir, noDefaultMarketplaces: true, resumeLast: true,
			stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
		})
	}
	for _, tc := range []struct {
		name  string
		start func(t *testing.T, stateDir string, gotID *string) error
	}{
		{name: "serve", start: serve},
		{name: "run", start: runEntry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := testfs.CanonicalTempDir(t)
			root, _ := seedNewerDelegateAndOlderRoot(t, stateDir)
			var gotID string
			err := tc.start(t, stateDir, &gotID)
			if errors.Is(err, errBareDelegateResume) {
				t.Fatalf("%s --resume-last refused although root %s can be resumed", tc.name, root)
			}
			if gotID != root {
				t.Fatalf("%s --resume-last resumed %q, want the newest resumable root %q", tc.name, gotID, root)
			}
		})
	}
}

// TestServeResumeLastResolvesToResumableRoot pins that an implicit
// `serve --resume-last` whose newest session is a delegate resumes the newest
// session that CAN be resumed, rather than refusing (roborev, PR #4589).
func TestServeResumeLastResolvesToResumableRoot(t *testing.T) {
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	var gotID string
	deps.restoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, meta schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
		gotID = meta.ID
		return nil, errRestoreReached
	}

	stateDir := testfs.CanonicalTempDir(t)
	root, _ := seedNewerDelegateAndOlderRoot(t, stateDir)

	err := runServeWithDeps([]string{
		"--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(),
		"--resume-last",
	}, deps)
	if errors.Is(err, errBareDelegateResume) {
		t.Fatalf("serve --resume-last refused although root %s can be resumed", root)
	}
	if gotID != root {
		t.Fatalf("serve --resume-last resumed %q, want the newest resumable root %q", gotID, root)
	}
}

// TestRunResumeLastResolvesToResumableRoot is the same pin on the default
// command.
func TestRunResumeLastResolvesToResumableRoot(t *testing.T) {
	t.Setenv("TMPDIR", testfs.CanonicalTempDir(t))
	installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
	oldEnsure, oldRestore := runEnsureUserConfigDirs, runRestoreSession
	t.Cleanup(func() { runEnsureUserConfigDirs, runRestoreSession = oldEnsure, oldRestore })
	runEnsureUserConfigDirs = func() error { return nil }
	var gotID string
	runRestoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, meta schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
		gotID = meta.ID
		return nil, errRestoreReached
	}

	stateDir := testfs.CanonicalTempDir(t)
	root, _ := seedNewerDelegateAndOlderRoot(t, stateDir)

	err := run(context.Background(), runConfig{
		workDir: stateDir, stateDir: stateDir, noDefaultMarketplaces: true, resumeLast: true,
		stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
	})
	if errors.Is(err, errBareDelegateResume) {
		t.Fatalf("run --resume-last refused although root %s can be resumed", root)
	}
	if gotID != root {
		t.Fatalf("run --resume-last resumed %q, want the newest resumable root %q", gotID, root)
	}
}

// TestRefuseBareDelegateResumeAllowsRootAndFork pins the paths the refusal must
// NOT touch: a root session never carries the flag, and a fork carries
// ParentSessionID with IsSubagent false (fork lineage is a different concept
// from is_subagent, agent/session_tools_ask.go).
func TestRefuseBareDelegateResumeAllowsRootAndFork(t *testing.T) {
	root := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	if err := refuseBareDelegateResume(root, ""); err != nil {
		t.Errorf("root resume refused: %v", err)
	}
	fork := schema.SessionMeta{ID: identifier.MustNewSessionID(), ParentSessionID: root.ID}
	if err := refuseBareDelegateResume(fork, ""); err != nil {
		t.Errorf("fork resume refused: %v", err)
	}
}

// TestDelegateRootOwner pins the structured walk: it returns the session id a
// reader should resume, one hop or many, and "" when it cannot vouch for one.
func TestDelegateRootOwner(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	root, mid, leaf := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
	saveMeta(t, stateDir, schema.SessionMeta{ID: root})
	saveMeta(t, stateDir, schema.SessionMeta{ID: mid, IsSubagent: true, ParentSessionID: root})
	saveMeta(t, stateDir, schema.SessionMeta{ID: leaf, IsSubagent: true, ParentSessionID: mid})

	cases := []struct {
		name string
		meta schema.SessionMeta
		want string
	}{
		{"three hops", schema.SessionMeta{ID: leaf, IsSubagent: true, ParentSessionID: mid}, root},
		{"one hop", schema.SessionMeta{ID: mid, IsSubagent: true, ParentSessionID: root}, root},
		{"missing ancestor", schema.SessionMeta{ID: leaf, IsSubagent: true, ParentSessionID: identifier.MustNewSessionID()}, ""},
		{"no parent id", schema.SessionMeta{ID: leaf, IsSubagent: true}, ""},
		{"no state dir", schema.SessionMeta{ID: leaf, IsSubagent: true, ParentSessionID: mid}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := stateDir
			if tc.name == "no state dir" {
				dir = ""
			}
			if got := delegateRootOwner(tc.meta, dir); got != tc.want {
				t.Fatalf("delegateRootOwner = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDelegateRootOwnerStopsAtFork pins that a fork stops the walk: its
// ParentSessionID is lineage, not ownership, so the fork itself is the session
// to resume and walking past it would name the fork's source.
func TestDelegateRootOwnerStopsAtFork(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	source, fork, child := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
	saveMeta(t, stateDir, schema.SessionMeta{ID: source})
	saveMeta(t, stateDir, schema.SessionMeta{ID: fork, ParentSessionID: source}) // a fork: ParentSessionID set, IsSubagent false
	saveMeta(t, stateDir, schema.SessionMeta{ID: child, IsSubagent: true, ParentSessionID: fork})

	if got := delegateRootOwner(schema.SessionMeta{ID: child, IsSubagent: true, ParentSessionID: fork}, stateDir); got != fork {
		t.Fatalf("delegateRootOwner = %q, want the fork %q (lineage must not be walked past)", got, fork)
	}
}
