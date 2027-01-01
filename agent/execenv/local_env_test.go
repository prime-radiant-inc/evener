package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/sandbox"
)

// resetLoginShellPATHCache clears the process-wide login-shell PATH cache
// (see resolveOSVersion's identical osVersionOnce pattern) so a test can
// force a fresh probe instead of observing whatever an earlier test cached.
func resetLoginShellPATHCache(t *testing.T) {
	t.Helper()
	prevValue := loginShellPATHValue
	prevDone := loginShellPATHDone
	prevOutput := loginShellPATHOutput
	prevAfterFunc := loginShellPATHAfterFunc
	t.Cleanup(func() {
		loginShellPATHMu.Lock()
		loginShellPATHValue = prevValue
		loginShellPATHDone = prevDone
		loginShellPATHMu.Unlock()
		loginShellPATHOutput = prevOutput
		loginShellPATHAfterFunc = prevAfterFunc
	})
	loginShellPATHMu.Lock()
	loginShellPATHValue = ""
	loginShellPATHDone = false
	loginShellPATHMu.Unlock()
}

// LoginPATH overrides inherited PATH once, yields to explicit extra PATH, and
// leaves inherited PATH untouched when unset.
func TestCommandEnvironment_LoginPATH(t *testing.T) {
	for _, tc := range []struct {
		name      string
		inherited []string
		loginPATH string
		extra     map[string]string
		wantPATH  string
	}{
		{"login overrides inherited", []string{"PATH=/usr/bin:/bin", "HOME=/home/dev"}, "/opt/homebrew/bin:/usr/bin:/bin", nil, "/opt/homebrew/bin:/usr/bin:/bin"},
		{"extra wins over login", []string{"PATH=/usr/bin"}, "/opt/homebrew/bin:/usr/bin", map[string]string{"PATH": "/explicit/bin"}, "/explicit/bin"},
		{"empty login keeps inherited", []string{"PATH=/usr/bin:/bin"}, "", nil, "/usr/bin:/bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := &LocalExecutionEnvironment{
				RootDir:      t.TempDir(),
				inheritedEnv: func() []string { return tc.inherited },
				LoginPATH:    tc.loginPATH,
			}
			got := env.commandEnvironment(tc.extra)
			if m := envToMap(got); m["PATH"] != tc.wantPATH {
				t.Fatalf("PATH = %q, want %q", m["PATH"], tc.wantPATH)
			}
			if n := countKey(got, "PATH"); n != 1 {
				t.Fatalf("PATH appeared %d times, want 1", n)
			}
			if tc.name == "login overrides inherited" && envToMap(got)["HOME"] != "/home/dev" {
				t.Fatalf("unrelated HOME dropped: %v", got)
			}
		})
	}
}

func countKey(env []string, key string) int {
	n := 0
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && k == key {
			n++
		}
	}
	return n
}

// TestLoginShellPATH_ResolvesAndCaches: the probe runs $SHELL -lc 'echo $PATH'
// exactly once per process and caches the result, mirroring OSVersion's
// osVersionOnce pattern.
func TestLoginShellPATH_ResolvesAndCaches(t *testing.T) {
	resetLoginShellPATHCache(t)
	t.Setenv("SHELL", "/bin/zsh")
	calls := 0
	loginShellPATHOutput = func(timeout time.Duration, name string, args ...string) (probeCapture, error) {
		calls++
		if name != "/bin/zsh" || len(args) != 2 || args[0] != "-lc" || args[1] != "echo $PATH" {
			t.Fatalf("unexpected probe invocation: name=%q args=%v", name, args)
		}
		return probeCapture{view: []byte("/opt/homebrew/bin:/usr/bin:/bin\n")}, nil
	}
	if got := LoginShellPATH(); got != "/opt/homebrew/bin:/usr/bin:/bin" {
		t.Fatalf("LoginShellPATH() = %q", got)
	}
	if got := LoginShellPATH(); got != "/opt/homebrew/bin:/usr/bin:/bin" {
		t.Fatalf("LoginShellPATH() second call = %q", got)
	}
	if calls != 1 {
		t.Fatalf("probe ran %d times, want exactly 1 (cached)", calls)
	}
}

// TestLoginShellPATH_FallsBackOnProbeFailure: a failing probe (non-zero exit,
// timeout, or no $SHELL) never blocks or errors — it resolves to "", and
// commandEnvironment then leaves PATH untouched (see
// TestCommandEnvironment_NoLoginPATHLeavesInheritedUnchanged).
func TestLoginShellPATH_FallsBackOnProbeFailure(t *testing.T) {
	resetLoginShellPATHCache(t)
	t.Setenv("SHELL", "/bin/zsh")
	loginShellPATHOutput = func(timeout time.Duration, name string, args ...string) (probeCapture, error) {
		return probeCapture{}, errors.New("boom")
	}
	if got := LoginShellPATH(); got != "" {
		t.Fatalf("LoginShellPATH() = %q, want empty on probe failure", got)
	}
}

// TestLoginShellPATH_FailedProbeIsRetried pins #4495: a probe that times out or
// cannot start is not a definitive answer, so it must not be cached. The next
// caller retries, which is the retry path a loaded host needs — the alternative
// is silently keeping the inherited launchd/GUI PATH for the process's whole
// life.
func TestLoginShellPATH_FailedProbeIsRetried(t *testing.T) {
	resetLoginShellPATHCache(t)
	t.Setenv("SHELL", "/bin/zsh")
	calls := 0
	loginShellPATHOutput = func(timeout time.Duration, name string, args ...string) (probeCapture, error) {
		calls++
		if calls == 1 {
			return probeCapture{}, errors.New("fork: resource temporarily unavailable")
		}
		return probeCapture{view: []byte("/opt/homebrew/bin:/usr/bin:/bin\n")}, nil
	}
	if got := LoginShellPATH(); got != "" {
		t.Fatalf("LoginShellPATH() on a failed first probe = %q, want empty", got)
	}
	if got := LoginShellPATH(); got != "/opt/homebrew/bin:/usr/bin:/bin" {
		t.Fatalf("LoginShellPATH() after a failed first probe = %q, want the retried answer", got)
	}
	if calls != 2 {
		t.Fatalf("probe ran %d times, want 2: a failed probe must not be cached", calls)
	}
}

// TestLoginShellPATHProbe_ReportsTimeoutDistinctly pins the structured failure
// a caller can render: a probe killed at the rc-chain deadline is named as a
// timeout, not left as an unexplained empty PATH (#4495).
func TestLoginShellPATHProbe_ReportsTimeoutDistinctly(t *testing.T) {
	resetLoginShellPATHCache(t)
	t.Setenv("SHELL", "/bin/zsh")
	loginShellPATHOutput = func(timeout time.Duration, name string, args ...string) (probeCapture, error) {
		return probeCapture{}, errLoginShellPATHTimeout
	}
	path, failure := LoginShellPATHProbe()
	if path != "" {
		t.Fatalf("LoginShellPATHProbe() path = %q, want empty", path)
	}
	if failure == "" {
		t.Fatal("LoginShellPATHProbe() reported no failure reason for a timed-out probe")
	}
}

// TestLoginShellPATHFailureTextKeepsRunesWhole covers the 120-byte failure
// window rendered into the capability preamble: a multibyte error cut at that
// window stays valid UTF-8 and keeps its retained prefix and marker, while an
// exact-fit error is returned unchanged.
func TestLoginShellPATHFailureTextKeepsRunesWhole(t *testing.T) {
	t.Parallel()
	prefix := strings.Repeat("a", 119)
	want := prefix + "…"
	got := loginShellPATHFailureText(errors.New(prefix + "é"))
	if !utf8.ValidString(got) {
		t.Fatalf("failure text is not valid UTF-8: %q", got)
	}
	if got != want {
		t.Fatalf("failure text = %d bytes, want %d-byte retained prefix plus %d-byte marker", len(got), len(prefix), len("…"))
	}
	exact := strings.Repeat("a", 117) + "世"
	if got := loginShellPATHFailureText(errors.New(exact)); got != exact {
		t.Fatalf("exact-fit failure text = %d bytes, want %d bytes unchanged (valid=%v)", len(got), len(exact), utf8.ValidString(got))
	}
}

// TestLoginShellPATH_NoShellFallsBack: an unset $SHELL never invokes the probe.
func TestLoginShellPATH_NoShellFallsBack(t *testing.T) {
	resetLoginShellPATHCache(t)
	t.Setenv("SHELL", "")
	loginShellPATHOutput = func(timeout time.Duration, name string, args ...string) (probeCapture, error) {
		t.Fatal("probe must not run when $SHELL is unset")
		return probeCapture{}, nil
	}
	if got := LoginShellPATH(); got != "" {
		t.Fatalf("LoginShellPATH() = %q, want empty", got)
	}
}

// TestLoginShellPATH_TakesLastLineOverNoisyRCBanner: an rc file that prints a
// banner to stdout before running (nvm/conda version notices, a MOTD-style
// .zshrc echo) must not get prepended into the resolved PATH as a garbage
// ":"-separated segment — the probe's own "echo $PATH" output is always the
// LAST thing the login shell prints, so only the last non-empty line counts.
func TestLoginShellPATH_TakesLastLineOverNoisyRCBanner(t *testing.T) {
	resetLoginShellPATHCache(t)
	t.Setenv("SHELL", "/bin/zsh")
	loginShellPATHOutput = func(timeout time.Duration, name string, args ...string) (probeCapture, error) {
		return probeCapture{view: []byte("nvm is not compatible with the npm config \"prefix\" option\n\n/opt/homebrew/bin:/usr/bin:/bin\n")}, nil
	}
	if got := LoginShellPATH(); got != "/opt/homebrew/bin:/usr/bin:/bin" {
		t.Fatalf("LoginShellPATH() = %q, want the last line only (rc banner excluded)", got)
	}
}

// TestLoginPATH_SurvivesReRoot: the developer-PATH fix must reach the paths
// evener actually runs — a worktree-isolated delegate and a managed-worktree
// switch both re-root the session env through WithWorkingDirectory, so a
// child that dropped LoginPATH would silently revert to the launchd/GUI
// PATH the fix exists to replace.
func TestLoginPATH_SurvivesReRoot(t *testing.T) {
	env := &LocalExecutionEnvironment{
		RootDir:      t.TempDir(),
		inheritedEnv: func() []string { return []string{"PATH=/usr/bin:/bin"} },
		LoginPATH:    "/opt/homebrew/bin:/usr/bin:/bin",
	}
	child := env.WithWorkingDirectory(t.TempDir())
	if child.LoginPATH != env.LoginPATH {
		t.Fatalf("child LoginPATH = %q, want the parent's %q", child.LoginPATH, env.LoginPATH)
	}
	if got := envToMap(child.commandEnvironment(nil))["PATH"]; got != env.LoginPATH {
		t.Fatalf("re-rooted child PATH = %q, want the login-shell PATH", got)
	}
}

// TestLoginPATH_SurvivesSandboxInvocationGrant: the M7 escalation re-dispatch
// clone runs a real tool call, so it must spawn with the same PATH as the env
// it clones.
func TestLoginPATH_SurvivesSandboxInvocationGrant(t *testing.T) {
	worktree := t.TempDir()
	env := &LocalExecutionEnvironment{
		RootDir:      worktree,
		inheritedEnv: func() []string { return []string{"PATH=/usr/bin:/bin"} },
		LoginPATH:    "/opt/homebrew/bin:/usr/bin:/bin",
		Sandbox:      &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite, Backend: sandbox.BackendBwrap},
	}
	granted := filepath.Join(worktree, "granted")
	clone, ok := env.WithSandboxInvocationGrant(granted, granted).(*LocalExecutionEnvironment)
	if !ok {
		t.Fatal("WithSandboxInvocationGrant did not return a clone for an enforced policy")
	}
	if clone.LoginPATH != env.LoginPATH {
		t.Fatalf("grant clone LoginPATH = %q, want the parent's %q", clone.LoginPATH, env.LoginPATH)
	}
}

// --- always-on session scratch vars ---------------------------------------

// openTempBase makes dir a temp base any user can create in, like /tmp.
func openTempBase(tb testing.TB, dir string) string {
	tb.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		tb.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777|os.ModeSticky); err != nil {
		tb.Fatal(err)
	}
	return dir
}

// worldTempForTest points temp directory provisioning at a base this test owns, made
// world-usable (0777 + sticky) so the selection accepts it. It exists because the
// temp directory's shape assertions must not depend on the machine's /tmp —
// AGENTS.md: "Do not make make test or go test ./... depend on ... ambient
// developer machine state" — and because a host with no world-usable base would
// otherwise fail the test while production behaves correctly (it leaves TMPDIR
// inherited).
func worldTempForTest(t *testing.T) string {
	t.Helper()
	base := openTempBase(t, filepath.Join(t.TempDir(), "host-temp"))
	t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{base}))
	return base
}

// canonicalWorldTemp is worldTempForTest by the base's symlink-resolved path,
// the spelling temp directories are allocated under.
func canonicalWorldTemp(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(worldTempForTest(t))
	if err != nil {
		t.Fatal(err)
	}
	return base
}

// requireSessionTmpPlatform skips a test whose assertions are about the session
// temp directory. Where sandbox.SessionTmpSupported is false (Windows), TMPDIR is
// inherited, so there is no directory to assert about.
func requireSessionTmpPlatform(t *testing.T) {
	t.Helper()
	if !sandbox.SessionTmpSupported {
		t.Skip("the world-usable temp directory is POSIX-only; this platform keeps TMPDIR on the scratch")
	}
}

// TestCommandEnvironment_UnsandboxedSessionExportsScratchVars: docs/developing-evener/environment.md
// documents EVENER_SCRATCH_DIR with no sandbox-only caveat, so an unsandboxed
// session's spawned commands must see EVENER_SCRATCH_DIR and TMPDIR too, not
// only a sandboxed one.
//
// The two are no longer the same directory. EVENER_SCRATCH_DIR stays the private
// 0700 session scratch — the file tools' writable root — while TMPDIR names a
// world-usable session temp directory in a host temp, because an unsandboxed
// command can spawn a child that becomes another uid and no such child can write
// a 0700 directory (#495). The amended decision record
// (docs/superpowers/specs/2026-07-15-session-scratch-and-orchestration-posture-design.md,
// "Environment") states the rule; this test pins its observable shape.
func TestCommandEnvironment_UnsandboxedSessionExportsScratchVars(t *testing.T) {
	requireSessionTmpPlatform(t)
	base := worldTempForTest(t)
	home := t.TempDir()
	worktree := filepath.Join(home, "project")
	mkdirAll(t, worktree)
	env := NewLocalExecutionEnvironment(worktree)
	env.SetScratchIdentity("ROOT", "S1")
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})
	got := envToMap(env.commandEnvironment(nil))
	scratch, ok := got["EVENER_SCRATCH_DIR"]
	if !ok || strings.TrimSpace(scratch) == "" {
		t.Fatalf("EVENER_SCRATCH_DIR missing from an unsandboxed command env: %v", got)
	}
	info, err := os.Stat(scratch)
	if err != nil || !info.IsDir() {
		t.Fatalf("EVENER_SCRATCH_DIR %q must exist and be a directory: %v", scratch, err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("EVENER_SCRATCH_DIR %q mode = %04o, want the private 0700 scratch", scratch, perm)
	}

	// TMPDIR must NOT name the private scratch: the descendant this export exists
	// for — one that becomes another uid — could not write it.
	tmpDir := got["TMPDIR"]
	if strings.TrimSpace(tmpDir) == "" {
		t.Fatalf("TMPDIR missing from an unsandboxed command env: %v", got)
	}
	if tmpDir == scratch {
		t.Fatalf("TMPDIR = %q names the private scratch, which a privilege-dropping child cannot write (#495)", tmpDir)
	}
	tmpInfo, err := os.Stat(tmpDir)
	if err != nil || !tmpInfo.IsDir() {
		t.Fatalf("TMPDIR %q must exist and be a directory: %v", tmpDir, err)
	}
	if perm := tmpInfo.Mode().Perm(); perm != 0o777 {
		t.Fatalf("TMPDIR %q mode = %04o, want 0777 so an arbitrary uid can create temp files there", tmpDir, perm)
	}
	if tmpInfo.Mode()&os.ModeSticky == 0 {
		t.Fatalf("TMPDIR %q mode = %v, want the sticky bit set so no uid may remove another's entry", tmpDir, tmpInfo.Mode())
	}
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(sandbox.UserTempDir(canonicalBase), "tmp", "S1"); tmpDir != want {
		t.Fatalf("TMPDIR = %q, want the session's own temp directory %q", tmpDir, want)
	}

	// Provisioned once per env: a second spawn reuses the same directories rather
	// than allocating fresh ones per command.
	got2 := envToMap(env.commandEnvironment(nil))
	if got2["EVENER_SCRATCH_DIR"] != scratch {
		t.Fatalf("second commandEnvironment call allocated a different scratch dir: %q vs %q", got2["EVENER_SCRATCH_DIR"], scratch)
	}
	if got2["TMPDIR"] != tmpDir {
		t.Fatalf("second commandEnvironment call allocated a different temp directory: %q vs %q", got2["TMPDIR"], tmpDir)
	}
}

// TestCommandEnvironment_UnsandboxedTempDirRetainedAtClose: a close RETAINS
// the temp directory — releasing its lease, keeping the directory — exactly as it
// retains the private scratch, and for a reason that rules out removing it: a
// detached command leaves the session on purpose and keeps the TMPDIR it was
// spawned with, so removing the directory at close would strand it on a path that
// no longer exists. Retained means reclaimable, and the test proves the whole
// path: once the temp directory is old enough, the crashed-scratch sweep collects it.
func TestCommandEnvironment_UnsandboxedTempDirRetainedAtClose(t *testing.T) {
	requireSessionTmpPlatform(t)
	// Confine BOTH base sets the sweep walks — the temp dir comes from TMPDIR, the
	// world base from worldTempForTest — so this test neither reads nor deletes
	// the machine's real temp.
	t.Setenv("TMPDIR", t.TempDir())
	worldTempForTest(t)
	worktree := t.TempDir()
	env := NewLocalExecutionEnvironment(worktree)
	tmpDir := envToMap(env.commandEnvironment(nil))["TMPDIR"]
	if tmpDir == "" {
		t.Fatal("an unconfined unsandboxed env must export a TMPDIR directory")
	}
	if _, err := os.Stat(tmpDir); err != nil {
		t.Fatalf("temp directory %q must exist before close: %v", tmpDir, err)
	}

	env.Cleanup()

	if _, err := os.Stat(tmpDir); err != nil {
		t.Fatalf("Cleanup must RETAIN the session temp directory %q (a detached command may still be using it): %v", tmpDir, err)
	}
	if scratch := env.SessionScratchDir(); scratch == "" {
		t.Fatal("Cleanup must RETAIN the private scratch for the handoff, not remove it with the temp directory")
	}

	aged := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(tmpDir, aged, aged); err != nil {
		t.Fatal(err)
	}
	if err := sandbox.SweepCrashedSessionScratch(); err != nil {
		t.Fatalf("sweep over a released temp directory: %v", err)
	}
	if _, err := os.Stat(tmpDir); !os.IsNotExist(err) {
		t.Fatalf("a retained temp directory whose lease the close released must be reclaimed by the sweep: %v", err)
	}
}

// TestCommandEnvironment_TempDirFailureLeavesTmpDirInherited: a temp directory
// that cannot be provisioned must leave TMPDIR alone — inherited from the process
// env, which is the fail-closed direction — and never fall back to the private
// scratch, which is exactly the value #495 removes. The failure is sticky so a
// broken host temp is not re-probed on every spawn. Provisioning is driven here by
// an empty base set, so the test needs no ambient host temp and no production seam.
func TestCommandEnvironment_TempDirFailureLeavesTmpDirInherited(t *testing.T) {
	requireSessionTmpPlatform(t)
	t.Cleanup(sandbox.SetWorldTempBasesForTesting(nil))

	worktree := t.TempDir()
	env := NewLocalExecutionEnvironment(worktree)
	t.Cleanup(env.Cleanup)
	got := envToMap(env.commandEnvironment(nil))
	scratch := got["EVENER_SCRATCH_DIR"]
	if scratch == "" {
		t.Fatal("EVENER_SCRATCH_DIR must still be exported when the temp directory cannot be provisioned")
	}
	if got["TMPDIR"] == scratch {
		t.Fatalf("TMPDIR = %q must not fall back to the private scratch when temp directory provisioning fails", got["TMPDIR"])
	}

	// Sticky failure: even after a world-usable base becomes available, the env must
	// not re-attempt provisioning — the failure is recorded once, not re-probed per
	// spawn.
	canonicalBase := canonicalWorldTemp(t)
	again := envToMap(env.commandEnvironment(nil))
	if strings.HasPrefix(again["TMPDIR"], canonicalBase+string(filepath.Separator)) {
		t.Fatalf("a failed temp directory provisioning must be sticky, but a later spawn minted %q under the now-available base", again["TMPDIR"])
	}
}

// TestCommandEnvironment_TempDirExportedWhenScratchUnavailable: the two
// variables answer different needs, so an env whose private scratch cannot be
// provisioned must still hand its spawn a world-usable TMPDIR. Inheriting the
// ambient TMPDIR instead would leave a privilege-dropping child on a temp this
// process knows nothing about — possibly a private one — which is the failure #495
// is about.
func TestCommandEnvironment_TempDirExportedWhenScratchUnavailable(t *testing.T) {
	requireSessionTmpPlatform(t)
	base := worldTempForTest(t)
	env := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	// As if the first spawn's scratch provisioning had failed: the sticky failure
	// flag is what unsandboxedScratchDir consults.
	env.scratchMu.Lock()
	env.unsandboxedScratchFailed = true
	env.scratchMu.Unlock()

	if scratch := env.SessionScratchDir(); scratch != "" {
		t.Fatalf("SessionScratchDir = %q, want no scratch for this env", scratch)
	}
	tmpDir := envToMap(env.commandEnvironment(nil))["TMPDIR"]
	if tmpDir == "" {
		t.Fatal("TMPDIR must still be exported when only the scratch is unavailable")
	}
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Dir(filepath.Dir(filepath.Dir(tmpDir))); got != canonicalBase {
		t.Fatalf("TMPDIR = %q, want a temp directory under the world-usable base %q", tmpDir, canonicalBase)
	}
}

// TestCommandEnvironment_SandboxedSessionScratchUnchanged: a sandboxed env's
// scratch/TMPDIR vars come from sandbox.ApplyEnvFloor at the actual spawn
// site (command_runtime.go's wrapCommandForSandbox), not from
// commandEnvironment — this locks in that commandEnvironment itself must
// never inject scratch vars when a kernel Wrapper is attached, so the
// unsandboxed addition cannot regress sandboxed behavior.
func TestCommandEnvironment_SandboxedSessionScratchUnchanged(t *testing.T) {
	worktree := t.TempDir()
	env := NewLocalExecutionEnvironment(worktree)
	env.inheritedEnv = func() []string { return []string{"PATH=/usr/bin:/bin"} }
	w, err := sandbox.NewWrapper(
		sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite, Backend: sandbox.BackendBwrap},
		"/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	env.Wrapper = w

	got := envToMap(env.commandEnvironment(nil))
	if _, ok := got["EVENER_SCRATCH_DIR"]; ok {
		t.Fatalf("commandEnvironment must not itself inject EVENER_SCRATCH_DIR for a sandboxed env; ApplyEnvFloor owns that: %v", got)
	}
}

// TestUnsandboxedScratchDirConcurrentProvisioning: unsandboxedScratchDir is
// called from commandEnvironment, which concurrent ExecCommand/ExecArgv calls
// can reach at the same time — the mutex-guarded lazy provisioning must hand
// every caller the SAME directory, never race-allocate two. Run with -race.
func TestUnsandboxedScratchDirConcurrentProvisioning(t *testing.T) {
	worktree := t.TempDir()
	env := NewLocalExecutionEnvironment(worktree)

	const n = 16
	results := make([]string, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(i int) {
			defer wg.Done()
			results[i] = env.unsandboxedScratchDir()
		}(i)
	}
	wg.Wait()

	if results[0] == "" {
		t.Fatal("unsandboxedScratchDir() returned empty")
	}
	for i, got := range results {
		if got != results[0] {
			t.Fatalf("goroutine %d got scratch dir %q, want %q (every caller must share one dir)", i, got, results[0])
		}
	}
}

// TestUnsandboxedScratchDirGitProbeDoesNotSelfDeadlock pins the one
// working-directory shape that used to drive the lazy scratch mint through a
// `git rev-parse` subprocess, and through that into itself.
//
// structuralWorktreeRoot stops at the FIRST ".git" entry it finds walking up
// from cwd and reports a miss ("", false) when that entry is neither a
// directory nor a parseable "gitdir:" pointer; hasGitEntryAncestor, walking the
// same chain, only checks that the entry EXISTS. So a directory whose nearest
// ".git" is a regular file that is not a gitdir pointer — a checkout left
// half-written by an interrupted `git worktree add`/`git submodule` step, a
// ".git" file restored from an archive, a stray file with that name — misses
// structurally and still reaches the git-subprocess fallback. An INTACT linked
// worktree or submodule does not qualify: its "gitdir:" pointer parses, so the
// structural resolver answers without forking.
//
// Every spawn builds its environment through overlaySessionEnv, which mints the
// scratch dir, so a mint that forks git re-enters unsandboxedScratchDir and
// blocks forever on the non-reentrant mutex it is already holding (and, once
// that lock is reordered away, on gitRootCache.lookup's mutex, which is held
// across the same probe). The mint must therefore resolve its workspace anchor
// without spawning anything at all.
func TestUnsandboxedScratchDirGitProbeDoesNotSelfDeadlock(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	work := filepath.Join(repo, "work")
	mkdirAll(t, work)
	writeTestFile(t, filepath.Join(repo, ".git"), "not a gitdir pointer\n")
	if _, ok := structuralWorktreeRoot(work); ok {
		t.Fatal("layout no longer misses structuralWorktreeRoot; this test would not exercise the git fallback")
	}
	if present, known := hasGitEntryAncestor(work); !present || !known {
		t.Fatalf("layout has no observable .git ancestor (present=%v known=%v); this test would not exercise the git fallback", present, known)
	}

	env := NewLocalExecutionEnvironment(work)
	env.sandboxTmpBase = t.TempDir()
	env.inheritedEnv = func() []string { return []string{"PATH=/usr/bin:/bin"} }

	// Concurrent callers also pin the once-only invariant on this path: the
	// mint may not race-allocate a second scratch dir for the same env.
	const callers = 8
	results := make(chan string, callers)
	for range callers {
		go func() { results <- envToMap(env.commandEnvironment(nil))["EVENER_SCRATCH_DIR"] }()
	}

	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	got := make([]string, 0, callers)
	for range callers {
		select {
		case scratch := <-results:
			got = append(got, scratch)
		case <-deadline.C:
			t.Fatalf("scratch mint deadlocked: only %d of %d callers returned", len(got), callers)
		}
	}

	if strings.TrimSpace(got[0]) == "" {
		t.Fatalf("EVENER_SCRATCH_DIR missing from an unsandboxed command env in a repo with an unparseable .git file")
	}
	if info, err := os.Stat(got[0]); err != nil || !info.IsDir() {
		t.Fatalf("EVENER_SCRATCH_DIR %q must exist and be a directory: %v", got[0], err)
	}
	for i, scratch := range got {
		if scratch != got[0] {
			t.Fatalf("caller %d got scratch dir %q, want %q (every caller must share one dir)", i, scratch, got[0])
		}
	}
}

func TestWithSandboxInvocationGrant_NoGrantNeeded(t *testing.T) {
	tests := []struct {
		name   string
		env    *LocalExecutionEnvironment
		path   string
		target string
	}{
		{
			name:   "no sandbox",
			env:    NewLocalExecutionEnvironment(t.TempDir()),
			path:   "/some/path",
			target: "/some/path",
		},
		{
			name: "sandbox off",
			env: &LocalExecutionEnvironment{
				RootDir: t.TempDir(),
				Sandbox: &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff},
			},
			path:   "/some/path",
			target: "/some/path",
		},
		{
			name: "empty path",
			env: &LocalExecutionEnvironment{
				RootDir: t.TempDir(),
				Sandbox: &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite},
			},
			path:   "  ",
			target: "/some/path",
		},
		{
			name: "empty target",
			env: &LocalExecutionEnvironment{
				RootDir: t.TempDir(),
				Sandbox: &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite},
			},
			path:   "/some/path",
			target: "  ",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.env.WithSandboxInvocationGrant(tc.path, tc.target); got != tc.env {
				t.Fatalf("WithSandboxInvocationGrant(%q, %q) returned %T %p, want original env %p", tc.path, tc.target, got, got, tc.env)
			}
		})
	}
}

// cacheTestEnv is an unsandboxed environment whose scratch and world-usable
// temp directory are confined to the test's own temp dirs, so a test can
// derive and re-derive child environments without reading or littering the
// machine's real temp.
func cacheTestEnv(t *testing.T) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.sandboxTmpBase = t.TempDir()
	worldTempForTest(t)
	t.Cleanup(env.Cleanup)
	return env
}

// TestCommandEnvironment_ReusesDerivedBase pins the cache: after the first
// spawn derives this environment's base child environment, later spawns reuse
// it and pay only for the per-call parts — the inherited-environment snapshot,
// one output slice, and the caller's extra map. Rebuilding the filtered base
// (a secret-name scan of every inherited variable) allocates far more.
//
// Not parallel: AllocsPerRun pins GOMAXPROCS to 1.
func TestCommandEnvironment_ReusesDerivedBase(t *testing.T) {
	env := cacheTestEnv(t)
	extra := map[string]string{"EVENER_CALLER": "1"}
	_ = env.commandEnvironment(extra) // first derivation fills the cache

	const maxAllocs = 4
	if allocs := testing.AllocsPerRun(20, func() { _ = env.commandEnvironment(extra) }); allocs > maxAllocs {
		t.Fatalf("commandEnvironment allocates %.1f times per call once the base is cached, want <=%d: the filtered base is being rebuilt", allocs, maxAllocs)
	}
}

// TestCommandEnvironment_CacheInvalidatesOnEnvPolicyChange: EnvPolicy is an
// input to the filtered base, so changing it must reach the next spawn. A
// cache that ignored the policy would keep handing the child the variables the
// new policy excludes.
func TestCommandEnvironment_CacheInvalidatesOnEnvPolicyChange(t *testing.T) {
	t.Setenv("EVENER_CACHE_POLICY_MARKER", "present")
	env := cacheTestEnv(t)
	if got := envToMap(env.commandEnvironment(nil)); got["EVENER_CACHE_POLICY_MARKER"] != "present" {
		t.Fatalf("first command environment lacks the inherited marker: %v", got)
	}

	env.EnvPolicy = EnvPolicyNone
	got := envToMap(env.commandEnvironment(nil))
	if _, ok := got["EVENER_CACHE_POLICY_MARKER"]; ok {
		t.Fatalf("EnvPolicyNone still inherited EVENER_CACHE_POLICY_MARKER: the cached base ignored the policy change")
	}
	if _, ok := got["HOME"]; ok {
		t.Fatalf("EnvPolicyNone still inherited HOME: the cached base ignored the policy change")
	}
}

// TestCommandEnvironment_CacheInvalidatesOnLoginPATHChange: LoginPATH is an
// input to the derived base, so setting it (or clearing it) must reach the
// next spawn, and the override must still appear exactly once.
func TestCommandEnvironment_CacheInvalidatesOnLoginPATHChange(t *testing.T) {
	t.Setenv("PATH", "/inherited/bin")
	env := cacheTestEnv(t)
	if got := envToMap(env.commandEnvironment(nil))["PATH"]; got != "/inherited/bin" {
		t.Fatalf("PATH = %q, want the inherited value before any LoginPATH override", got)
	}

	env.LoginPATH = "/login/bin:/usr/bin"
	overridden := env.commandEnvironment(nil)
	if got := envToMap(overridden)["PATH"]; got != env.LoginPATH {
		t.Fatalf("PATH = %q, want the new LoginPATH %q: the cached base ignored the PATH change", got, env.LoginPATH)
	}
	if n := countKey(overridden, "PATH"); n != 1 {
		t.Fatalf("PATH appears %d times, want the override to replace the inherited value", n)
	}

	env.LoginPATH = ""
	if got := envToMap(env.commandEnvironment(nil))["PATH"]; got != "/inherited/bin" {
		t.Fatalf("PATH = %q after clearing LoginPATH, want the inherited value back", got)
	}
}

// TestCommandEnvironment_CacheSeesScratchReplacement: a scratch this env
// stops owning (DisposeUnsandboxedScratch removes it) must not come back from
// the cache; the next spawn mints a fresh one and exports that.
func TestCommandEnvironment_CacheSeesScratchReplacement(t *testing.T) {
	env := cacheTestEnv(t)
	first := envToMap(env.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]
	if first == "" {
		t.Fatal("unsandboxed command environment exported no EVENER_SCRATCH_DIR")
	}
	env.DisposeUnsandboxedScratch()
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("disposed scratch %q still exists: %v", first, err)
	}

	second := envToMap(env.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]
	if second == "" || second == first {
		t.Fatalf("EVENER_SCRATCH_DIR = %q after the scratch was disposed (was %q), want a freshly minted directory", second, first)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatalf("freshly exported scratch %q does not exist: %v", second, err)
	}
}

// TestCommandEnvironment_CacheSeesAdoptedScratch: a scratch moved onto this
// env (AdoptSessionScratch) must be exported by the next spawn even though a
// base was derived earlier. The env here starts with provisioning failed, so
// its cached base has no EVENER_SCRATCH_DIR to return.
func TestCommandEnvironment_CacheSeesAdoptedScratch(t *testing.T) {
	source := cacheTestEnv(t)
	source.inheritedEnv = cacheTestInherited
	want := envToMap(source.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]
	if want == "" {
		t.Fatal("source env exported no EVENER_SCRATCH_DIR")
	}

	target := cacheTestEnv(t)
	target.inheritedEnv = cacheTestInherited
	target.scratchMu.Lock()
	target.unsandboxedScratchFailed = true
	target.scratchMu.Unlock()
	if got := envToMap(target.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]; got != "" {
		t.Fatalf("target exported scratch %q although its provisioning had failed", got)
	}

	target.scratchMu.Lock()
	target.unsandboxedScratchFailed = false
	target.scratchMu.Unlock()
	target.AdoptSessionScratch(source)

	if got := envToMap(target.commandEnvironment(nil))["EVENER_SCRATCH_DIR"]; got != want {
		t.Fatalf("EVENER_SCRATCH_DIR = %q after adopting %q, want the adopted scratch: the cached base ignored the move", got, want)
	}
}

// TestCommandEnvironment_CacheSeesProcessEnvChange: the process environment is
// itself an input, so a variable added after the base was derived must reach
// the next spawn. This is what lets the cache be invisible in behavior rather
// than a snapshot the environment can never escape.
func TestCommandEnvironment_CacheSeesProcessEnvChange(t *testing.T) {
	env := cacheTestEnv(t)
	if _, ok := envToMap(env.commandEnvironment(nil))["EVENER_CACHE_LATE_MARKER"]; ok {
		t.Fatal("EVENER_CACHE_LATE_MARKER was inherited before it was set")
	}

	t.Setenv("EVENER_CACHE_LATE_MARKER", "late")
	if got := envToMap(env.commandEnvironment(nil))["EVENER_CACHE_LATE_MARKER"]; got != "late" {
		t.Fatalf("EVENER_CACHE_LATE_MARKER = %q after being set, want the new value from the next spawn", got)
	}
}

// TestCommandEnvironment_CacheSeesInheritedSourceChange: the test seam that
// stands in for the process environment is an input too, so a source whose
// answer changes between spawns must invalidate the base.
func TestCommandEnvironment_CacheSeesInheritedSourceChange(t *testing.T) {
	inherited := []string{"PATH=/usr/bin", "EVENER_CACHE_SOURCE=first"}
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.sandboxTmpBase = t.TempDir()
	worldTempForTest(t)
	env.inheritedEnv = func() []string { return inherited }
	t.Cleanup(env.Cleanup)

	if got := envToMap(env.commandEnvironment(nil))["EVENER_CACHE_SOURCE"]; got != "first" {
		t.Fatalf("EVENER_CACHE_SOURCE = %q, want first", got)
	}
	inherited = []string{"PATH=/usr/bin", "EVENER_CACHE_SOURCE=second"}
	if got := envToMap(env.commandEnvironment(nil))["EVENER_CACHE_SOURCE"]; got != "second" {
		t.Fatalf("EVENER_CACHE_SOURCE = %q after the source changed, want second: the cached base ignored the new source", got)
	}
}

// cacheTestInherited is a fixed inherited environment, so a test that reads
// EVENER_SCRATCH_DIR observes only what this env exports rather than the
// ambient session scratch the test process itself carries.
func cacheTestInherited() []string { return []string{"PATH=/usr/bin:/bin"} }

// TestCommandEnvironment_CallerExtraLayersOverCachedBase: the caller's extra
// map stays per-call. It overrides the cached base (login PATH, scratch vars,
// inherited vars), filters a secret-named key under the default policy, and
// leaves the cache untouched for the next spawn.
func TestCommandEnvironment_CallerExtraLayersOverCachedBase(t *testing.T) {
	t.Setenv("PATH", "/inherited/bin")
	env := cacheTestEnv(t)
	_ = env.commandEnvironment(nil) // fill the cache

	gotEnv := env.commandEnvironment(map[string]string{
		"PATH":                 "/explicit/bin",
		"EVENER_SCRATCH_DIR":   "/explicit/scratch",
		"EVENER_CALLER_ONLY":   "1",
		"EVENER_CALLER_SECRET": "secret",
	})
	got := envToMap(gotEnv)
	if got["PATH"] != "/explicit/bin" {
		t.Fatalf("PATH = %q, want the caller's override", got["PATH"])
	}
	paths := 0
	for _, kv := range gotEnv {
		if strings.HasPrefix(kv, "PATH=") {
			paths++
		}
	}
	if paths != 1 {
		t.Fatalf("child environment carries %d PATH entries, want one: an override must replace the base entry, not shadow it", paths)
	}
	if got["EVENER_SCRATCH_DIR"] != "/explicit/scratch" {
		t.Fatalf("EVENER_SCRATCH_DIR = %q, want the caller's override", got["EVENER_SCRATCH_DIR"])
	}
	if got["EVENER_CALLER_ONLY"] != "1" {
		t.Fatalf("EVENER_CALLER_ONLY = %q, want the caller's value", got["EVENER_CALLER_ONLY"])
	}
	if _, ok := got["EVENER_CALLER_SECRET"]; ok {
		t.Fatal("default policy passed a secret-named caller variable through")
	}

	again := envToMap(env.commandEnvironment(nil))
	if again["PATH"] != "/inherited/bin" {
		t.Fatalf("PATH = %q after a caller override, want the cached base unchanged", again["PATH"])
	}
	if _, ok := again["EVENER_CALLER_ONLY"]; ok {
		t.Fatal("a caller-only variable leaked into the cached base")
	}

	// CoreOnly restricts inherited entries to the core set but has always
	// passed explicitly supplied entries through, secret-named or not: the
	// caller named the variable, so the policy does not second-guess it.
	env.EnvPolicy = EnvPolicyCoreOnly
	t.Setenv("EVENER_INHERITED_ONLY", "1")
	core := envToMap(env.commandEnvironment(map[string]string{
		"EXTRA_SECRET": "explicit-is-allowed",
	}))
	if core["EXTRA_SECRET"] != "explicit-is-allowed" {
		t.Fatalf("EnvPolicyCoreOnly dropped an explicitly supplied secret-named variable: %q", core["EXTRA_SECRET"])
	}
	if _, ok := core["EVENER_INHERITED_ONLY"]; ok {
		t.Fatal("EnvPolicyCoreOnly passed a non-core inherited variable through")
	}
}

// TestEnsureSessionScratchOpensNamedScratchOnce pins the eager named-scratch
// contract: a session-named environment opens its directory in the root
// session's tree eagerly and reports it, a second call reuses it without
// minting another, and the path is the one spawned commands already receive.
func TestEnsureSessionScratchOpensNamedScratchOnce(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", base, err)
	}
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.sandboxTmpBase = base
	env.SetScratchIdentity("EAGERROOT", "EAGERSESS")
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})

	dir, created, err := env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("EnsureSessionScratch: %v", err)
	}
	if !created {
		t.Fatal("first EnsureSessionScratch did not report a newly provisioned scratch")
	}
	want := sandbox.SessionScratchDirPath(canonicalBase, "EAGERROOT", "EAGERSESS")
	if dir != want {
		t.Fatalf("EnsureSessionScratch = %q, want the named scratch %q", dir, want)
	}
	if info, err := os.Lstat(dir); err != nil {
		t.Fatalf("stat scratch: %v", err)
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("scratch %q is not a real directory: %v", dir, info.Mode())
	}
	if got := env.SessionScratchDir(); got != dir {
		t.Fatalf("SessionScratchDir = %q, want the provisioned %q", got, dir)
	}

	again, createdAgain, err := env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("second EnsureSessionScratch: %v", err)
	}
	if createdAgain {
		t.Error("second EnsureSessionScratch reported a newly provisioned scratch")
	}
	if again != dir {
		t.Errorf("second EnsureSessionScratch = %q, want the first %q", again, dir)
	}
}

// TestEnsureSessionScratchTransientFailureDoesNotLatchOrFallBack pins the
// failure contract: a contended named scratch returns the error without
// latching the unsandboxed failure flag and without minting a disposable
// disposable directory, so a retry once the contention clears succeeds
// in the session's own directory.
func TestEnsureSessionScratchTransientFailureDoesNotLatchOrFallBack(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", base, err)
	}
	worktree := t.TempDir()

	holder := NewLocalExecutionEnvironment(worktree)
	holder.sandboxTmpBase = base
	holder.SetScratchIdentity("CONTENDROOT", "CONTENDSESS")
	t.Cleanup(func() {
		holder.Cleanup()
		_ = holder.DisposeSessionScratch()
	})
	held, created, err := holder.EnsureSessionScratch()
	if err != nil || !created {
		t.Fatalf("holder EnsureSessionScratch: dir=%q created=%v err=%v", held, created, err)
	}
	_ = held

	env := NewLocalExecutionEnvironment(worktree)
	env.sandboxTmpBase = base
	env.SetScratchIdentity("CONTENDROOT", "CONTENDSESS")
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})

	dir, created, err := env.EnsureSessionScratch()
	if err == nil {
		t.Fatal("EnsureSessionScratch opened a scratch whose lease another owner holds")
	}
	if created || dir != "" {
		t.Fatalf("contended EnsureSessionScratch = (%q, %v), want (\"\", false)", dir, created)
	}
	if env.unsandboxedScratchFailed {
		t.Error("a transient named-scratch failure latched unsandboxedScratchFailed")
	}
	env.scratchMu.Lock()
	provisioned := env.unsandboxedScratch
	env.scratchMu.Unlock()
	if provisioned != nil {
		t.Errorf("a transient named-scratch failure left a provisioned scratch: %q", provisioned.Dir)
	}
	user := sandbox.UserTempDir(canonicalBase)
	entries, err := os.ReadDir(user)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", user, err)
	}
	if len(entries) != 1 || entries[0].Name() != "scratch" {
		t.Fatalf("per-user directory holds %v, want only named scratch and no disposable one", entries)
	}

	// Clearing the contention lets the retry land in the same session directory.
	holder.scratchMu.Lock()
	holderScratch := holder.unsandboxedScratch
	holder.scratchMu.Unlock()
	if err := holderScratch.Retain(); err != nil {
		t.Fatalf("release holder lease: %v", err)
	}
	dir, created, err = env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("retry after contention cleared: %v", err)
	}
	if !created {
		t.Error("retry after contention cleared did not report a newly provisioned scratch")
	}
	want := sandbox.SessionScratchDirPath(canonicalBase, "CONTENDROOT", "CONTENDSESS")
	if dir != want {
		t.Errorf("retry scratch = %q, want %q", dir, want)
	}
}

// TestEnsureSessionScratchUnnamedMintsDisposable pins the unnamed/test shape:
// an environment with no scratch identity still provisions a disposable
// directory eagerly, which is what stateless tests and
// library embeddings rely on.
func TestEnsureSessionScratchUnnamedMintsDisposable(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", base, err)
	}
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.sandboxTmpBase = base
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})

	dir, created, err := env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("EnsureSessionScratch: %v", err)
	}
	if !created {
		t.Fatal("unnamed EnsureSessionScratch did not report a newly provisioned scratch")
	}
	if filepath.Dir(dir) != filepath.Join(sandbox.UserTempDir(canonicalBase), "disposable") {
		t.Fatalf("unnamed scratch = %q, want a disposable directory in %q", dir, canonicalBase)
	}
	if _, createdAgain, err := env.EnsureSessionScratch(); err != nil || createdAgain {
		t.Fatalf("second unnamed EnsureSessionScratch: created=%v err=%v", createdAgain, err)
	}
}

// A workspace that contains the temp dir still gets its scratch there.
func TestScratchInsideWorkspace(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(base)
	env.sandboxTmpBase = base
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})

	dir, _, err := env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("EnsureSessionScratch: %v", err)
	}
	if !strings.HasPrefix(dir, base+string(filepath.Separator)) {
		t.Fatalf("scratch = %q, want a path under the workspace's temp base %q", dir, base)
	}
}

func TestEnsureUnderRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	sub := filepath.Join(root, "subdir")
	sibling := filepath.Join(parent, "root-sibling")
	for _, dir := range []string{sub, sibling} {
		mkdirAll(t, dir)
	}
	outside := t.TempDir()

	tests := []struct {
		name    string
		root    string
		path    string
		wantErr bool
	}{
		{name: "filesystem root contains itself", root: "/", path: "/"},
		{name: "filesystem root contains direct child", root: "/", path: "/etc"},
		{name: "filesystem root contains nested child", root: "/", path: "/etc/hosts"},
		{name: "workspace root contains itself", root: root, path: root},
		{name: "workspace root contains subdirectory", root: root, path: sub},
		{name: "workspace root rejects unrelated directory", root: root, path: outside, wantErr: true},
		{name: "workspace root rejects sibling with root prefix", root: root, path: sibling, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := NewLocalExecutionEnvironment(tc.root).EnsureUnderRoot(tc.path)
			if (err != nil) != tc.wantErr {
				t.Fatalf("EnsureUnderRoot(%q) under root %q error = %v, wantErr %v", tc.path, tc.root, err, tc.wantErr)
			}
		})
	}
}

// A path that does not exist yet resolves through its nearest existing
// ancestor. A path that exists but does not resolve has no known location, so
// it is not under the root.
func TestResolveUnderRoot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	linkedRoot := filepath.Join(base, "linked-root")
	for _, dir := range []string{filepath.Join(root, "docs"), outside} {
		mkdirAll(t, dir)
	}
	for _, file := range []string{filepath.Join(root, "docs", "plan.md"), filepath.Join(outside, "plan.md")} {
		writeTestFile(t, file, "plan")
	}
	for link, target := range map[string]string{
		linkedRoot:                         root,
		filepath.Join(root, "latest.md"):   filepath.Join("docs", "plan.md"),
		filepath.Join(root, "docs-link"):   "docs",
		filepath.Join(root, "broken"):      "missing.md",
		filepath.Join(root, "loop"):        "loop",
		filepath.Join(root, "elsewhere"):   outside,
		filepath.Join(root, "broken-away"): filepath.Join(outside, "missing"),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	for _, spelling := range []string{root, linkedRoot} {
		env := NewLocalExecutionEnvironment(spelling)
		for _, tc := range []struct{ path, want string }{
			{"", ""},
			{"docs/plan.md", "docs/plan.md"},
			{"latest.md", "docs/plan.md"},
			{"new.md", "new.md"},
			{"new/dir/file.md", "new/dir/file.md"},
			{"docs-link/new.md", "docs/new.md"},
		} {
			got, err := env.ResolveUnderRoot(filepath.Join(spelling, tc.path))
			if want := filepath.Join(root, tc.want); err != nil || got != want {
				t.Errorf("root %q: ResolveUnderRoot(%q) = %q, %v; want %q", spelling, tc.path, got, err, want)
			}
		}
		for _, path := range []string{"broken", "broken/new.md", "loop", "broken-away", "broken-away/new.md"} {
			if got, err := env.ResolveUnderRoot(filepath.Join(spelling, path)); !errors.Is(err, ErrUnresolvedPath) {
				t.Errorf("root %q: ResolveUnderRoot(%q) = %q, %v; want ErrUnresolvedPath", spelling, path, got, err)
			}
		}
		for _, path := range []string{"elsewhere", "elsewhere/plan.md", "elsewhere/new.md", "../outside/plan.md"} {
			if got, err := env.ResolveUnderRoot(filepath.Join(spelling, path)); err == nil || errors.Is(err, ErrUnresolvedPath) {
				t.Errorf("root %q: ResolveUnderRoot(%q) = %q, %v; want a refusal other than ErrUnresolvedPath", spelling, path, got, err)
			}
		}
	}

	missingRoot := NewLocalExecutionEnvironment(filepath.Join(linkedRoot, "later"))
	got, err := missingRoot.ResolveUnderRoot(filepath.Join(linkedRoot, "later", "new.md"))
	if want := filepath.Join(root, "later", "new.md"); err != nil || got != want {
		t.Errorf("root not created yet: got %q, %v; want %q", got, err, want)
	}
}
