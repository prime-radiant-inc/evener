# Scratch and Temp Layout Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Put every session's scratch and temp files under one per-user directory in the system temp directory, laid out the same with the sandbox on or off.

**Architecture:** `agent/sandbox` owns the layout and hands out two directories per session: scratch, which lasts until archive, and temp, which lasts until the session ends. The kernel wrapper and the environment floor carry both paths instead of one. Redirected tool caches live under temp, so ending a session deletes them without a list of names.

**Tech Stack:** Go; bubblewrap on Linux; Seatbelt on macOS.

**Spec:** `docs/superpowers/specs/2026-12-24-worktree-location-and-cleanup-design.md`, section 6. This is the first of three PRs. Worktree location, and agent-led cleanup with `keep_branch`, each get their own plan.

## Global Constraints

- Layout, where `<tmp>` is `os.TempDir()`:
  - `<tmp>/evener-<uid>/` mode `0711`
  - `<tmp>/evener-<uid>/scratch/<root session>/<session>/` mode `0700`
  - `<tmp>/evener-<uid>/disposable/<random>/` mode `0700`
  - `<tmp>/evener-<uid>/tmp/<session>/` mode `1777`, lock at `tmp/<session>.lock`
- `EVENER_SCRATCH_DIR` names scratch. `TMPDIR` names temp. Both hold sandboxed and unsandboxed.
- No fallback to the user cache directory for scratch.
- The old `evener-scratch-*` and `evener-sandbox-*` directories are recognized as session directories. Nothing in them is read, migrated or removed.
- Refuse a per-user directory that is a symlink or owned by someone else.
- Linux and macOS only. Windows must still compile.
- Tests must not touch the machine's real `/tmp`; use `sandboxtest` and the package's test seams.
- Comments state the invariant. History belongs in the commit message.
- Run targeted tests locally. CI runs the full suites.

## Review Focus

- A session resumes while a detached command from its last run still uses `tmp/<session>`: the resumed session gets `tmp/<session>-2`, and ending it leaves the first directory alone. (Tasks 2 and 3)
- Evener runs in `/tmp`, or anywhere that contains the temp directory: the session gets scratch and temp as usual. (Task 1)
- `TMPDIR` is world-writable and sticky but sits under a private parent such as a `0700` home: temp goes to the next base. (Task 2)
- `<tmp>/evener-<uid>` belongs to another user: startup warns and names the path, unsandboxed sessions still run, and nothing is written there. (Tasks 1 and 2)
- A temp cleaner deletes `<tmp>/evener-<uid>` while the hub is running: the next session recreates it. (Task 1)

## File Structure

| File | Responsibility |
|---|---|
| `agent/sandbox/user_temp.go` (new) | Per-user directory: name, creation, ownership checks, path recognition |
| `agent/sandbox/session_scratch.go` | Disposable scratch, leases, crashed-directory sweep |
| `agent/sandbox/session_scratch_tree.go` | Named scratch, tree listing and removal |
| `agent/sandbox/session_tmp.go` | Temp directory: base choice, creation, removal |
| `agent/sandbox/backend.go`, `bwrap.go`, `seatbelt.go`, `seatbelt_darwin.go`, `reroot.go`, `env_floor.go` | Carry scratch and temp separately |
| `agent/execenv/local.go`, `local_scratch.go`, `local_exec.go`, `local_paths.go`, `securepath.go` | Provision, move and settle both directories |

---

### Task 1: Per-user directory and scratch

**Files:**
- Create: `agent/sandbox/user_temp.go`, `agent/sandbox/user_temp_unix_test.go`
- Modify: `agent/sandbox/session_scratch.go`, `agent/sandbox/session_scratch_tree.go`, `agent/execenv/local_scratch.go:401-470,542-552`, `cmd/evener/sandbox.go:30-57`, `cmd/evener/main.go:174,444-455`, `cmd/evener-hub/scratch_serve.go`, `tools/tool-fluency/cmd/evener-fluency/main.go`
- Test: the existing scratch tests in those packages

**Interfaces:**
- Produces:
  - `func UserTempDir(base string) string` returns `<base>/evener-<uid>`
  - `func ensureUserTempTree(base, tree string, mode os.FileMode) (string, error)`; `tree` is `"scratch"`, `"disposable"` or `"tmp"`
  - `func OpenSessionScratch(base, rootID, sessionID string) (*SessionScratch, error)`
  - `func NewSessionScratch(base string) (*SessionScratch, error)`
  - `func SweepCrashedSessionScratch() error`
  - `SessionScratchDirPath`, `SessionScratchBaseOf`, `SessionScratchOwnerOf`, `SessionScratchTreeRootOf`, `SessionScratchDirOwned`, `RemoveSessionScratchTree`, `SessionScratchTreeRootIDs`, `SessionScratchTreeBases` and `IsSessionScopedPath` keep their signatures and take on the new layout

- [ ] **Step 1: Write the failing tests** in `user_temp_unix_test.go`

```go
func TestOpenSessionScratchUsesPerUserLayout(t *testing.T) {
	base := t.TempDir()
	s, err := OpenSessionScratch(base, "ROOT", "CHILD")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cleanup()
	user := filepath.Join(base, fmt.Sprintf("evener-%d", os.Getuid()))
	if want := filepath.Join(user, "scratch", "ROOT", "CHILD"); s.Dir != want {
		t.Fatalf("Dir = %q, want %q", s.Dir, want)
	}
	assertMode(t, user, 0o711)
	assertMode(t, s.Dir, 0o700)
	if got := SessionScratchDirPath(base, "ROOT", "CHILD"); got != s.Dir {
		t.Fatalf("SessionScratchDirPath = %q, want %q", got, s.Dir)
	}
	if got := SessionScratchBaseOf(s.Dir); got != base {
		t.Fatalf("SessionScratchBaseOf = %q, want %q", got, base)
	}
}

func TestOpenSessionScratchRefusesSymlinkedUserDir(t *testing.T) {
	base, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, UserTempDir(base)); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSessionScratch(base, "ROOT", "ROOT"); err == nil {
		t.Fatal("accepted a symlinked per-user directory")
	}
	assertEmptyDir(t, elsewhere)
}

func TestOpenSessionScratchRecreatesDeletedUserDir(t *testing.T) {
	base := t.TempDir()
	for range 2 {
		s, err := OpenSessionScratch(base, "ROOT", "ROOT")
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(s.Retain(), os.RemoveAll(UserTempDir(base))); err != nil {
			t.Fatal(err)
		}
	}
}
```

  Resolve symlinks in `base` first, since macOS temp paths are symlinked. Also add:
  - `TestUserTempDirOwnedByAnotherUserIsRefused`: swap the ownership check through a package variable; the error contains the directory's path and nothing is created in it.
  - `TestIsSessionScopedPath`: true inside each of the three trees and inside `/tmp/evener-scratch-R` and `/tmp/evener-sandbox-x`; false for `<tmp>/evener-<uid>` itself and `/tmp/evener-abc/tmp/x`.
  - In `agent/execenv/local_scratch_test.go`, `TestScratchInsideWorkspace`: `RootDir` is the temp base itself; `EnsureSessionScratch` succeeds and returns a path under it.

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./agent/sandbox -run 'PerUserLayout|UserDir|UserTempDir|IsSessionScopedPath'`
Expected: build failure, `undefined: UserTempDir`.

- [ ] **Step 3: Implement `user_temp.go`**

  `ensureUserTempTree` runs on every open, so a deleted directory comes back. It creates each level with `os.Mkdir`, checks it with `Lstat` and the existing `scratchEntryOwnedByProcess`, then sets the mode with `Chmod`. Modes: per-user `0711`, `scratch` and `disposable` `0700`, `tmp` `0711`.

- [ ] **Step 4: Move scratch onto it**

  - `OpenSessionScratch` and `NewSessionScratch` use the `scratch` and `disposable` trees. Remove the `workspaceRoot` parameter, `canonicalScratchRoot`, `validSessionScratchBase`'s workspace checks, `sessionScratchUserCacheDir`, `noSessionScratchBaseError` and `execenv.SessionScratchWorkspaceRoot`.
  - `scratchTreeOf` and its callers recognize `evener-<digits>/scratch/<root>/<session>`. `SessionScratchDirOwned` also checks the per-user and `scratch` directories.
  - `SessionScratchTreeRootIDs` lists `<base>/evener-<uid>/scratch`.
  - The sweep walks `<base>/evener-<uid>/disposable`, with the same age, ownership, lease and tombstone rules as now. It returns an error naming a per-user directory that is refused; `reclaimCrashedSessionScratch` already prints that at startup.

- [ ] **Step 5: Update the existing tests** to the new paths and signatures. Delete only tests of removed behavior: the cache fallback and the workspace refusal.

- [ ] **Step 6: Run the tests**

Run: `go test ./agent/sandbox ./agent/execenv && go test ./cmd/evener ./cmd/evener-hub -run 'Scratch|TmpDir|Tmpdir' && go vet ./agent/... ./cmd/... ./tools/tool-fluency/...`
Expected: PASS.

- [ ] **Step 7: Commit** as `refactor(sandbox): keep session scratch in one per-user directory`

---

### Task 2: Temp directory

**Files:**
- Modify: `agent/sandbox/session_tmp.go`, `agent/sandbox/session_scratch.go` (sweep), `agent/execenv/local_scratch.go:338-356`
- Test: `agent/sandbox/session_tmp_test.go`, `agent/sandbox/host_temp_bases_test.go`

**Interfaces:**
- Consumes: `ensureUserTempTree` from Task 1
- Produces: `func NewSessionTmp(sessionID string) (*SessionTmp, error)`. `SessionTmp.Dir` is the directory exported as `TMPDIR`. `Retain`, `Remove` and `HasLease` keep their signatures.

- [ ] **Step 1: Write the failing tests**

```go
func TestNewSessionTmpLayout(t *testing.T) {
	base := worldBase(t) // an owned 1777 directory set through SetWorldTempBasesForTesting
	first, err := NewSessionTmp("S1")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(UserTempDir(base), "tmp", "S1")
	if first.Dir != dir {
		t.Fatalf("Dir = %q, want %q", first.Dir, dir)
	}
	assertMode(t, dir, 0o777|os.ModeSticky)
	assertExists(t, dir+".lock")

	second, err := NewSessionTmp("S1")
	if err != nil {
		t.Fatal(err)
	}
	if second.Dir != dir+"-2" {
		t.Fatalf("second Dir = %q, want %q", second.Dir, dir+"-2")
	}
	if err := second.Remove(); err != nil {
		t.Fatal(err)
	}
	assertExists(t, dir)
	assertMissing(t, dir+"-2")
	assertMissing(t, dir+"-2.lock")
}
```

  Also add:
  - `TestNewSessionTmpNeverReopens`: after `Retain`, `NewSessionTmp("S1")` returns `S1-2` and a file in `S1` survives.
  - `TestNewSessionTmpUnnamed`: an empty id gives a unique directory in the same tree.
  - `TestWorldTempBaseNeedsReachableParents`: a `1777` directory under a `0700` parent is skipped and the next base serves.
  - `TestDefaultWorldTempBases`: the order is `os.TempDir()`, `/tmp`, `/var/tmp`; `EVENER_HOST_TEMP_BASES` replaces the whole list.
  - `TestSweepSessionTmp`: a directory older than 24 hours with a free lock goes, along with its lock; one with a held lock, one that is newer, and a lock with no directory that is newer all stay.

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./agent/sandbox -run 'SessionTmp|WorldTemp'`
Expected: build failure, too many arguments to `NewSessionTmp`.

- [ ] **Step 3: Implement**

  Take the lock at `<name>.lock` first, then `os.Mkdir` the directory. If the lock is held or the directory exists, release and try the next number. Taking the lock first means the sweep never sees a new directory without one. `Remove` deletes the directory and then its lock; if the directory can't be fully removed, keep both for the sweep. Remove the container and leaf split, `sessionTmpLeafName` and `sessionTmpContainerMode`.

  `unsandboxedTmpContainer` passes the environment's `scratchSession`.

- [ ] **Step 4: Run the tests**

Run: `go test ./agent/sandbox ./agent/execenv`
Expected: PASS.

- [ ] **Step 5: Commit** as `refactor(sandbox): name session temp directories after their session`

---

### Task 3: Same two directories in the sandbox

**Files:**
- Modify: `agent/sandbox/backend.go`, `bwrap.go`, `seatbelt.go`, `seatbelt_darwin.go`, `reroot.go`, `env_floor.go`, `session_scratch_tree.go`, `agent/execenv/local.go`, `local_scratch.go`, `local_paths.go`, `securepath.go`, `command_runtime.go:259,643`, `local_exec.go:625-640`, `agent/internal/hooks/command_runtime.go:138`, `agent/internal/mcp/manager.go:688`, `scripts/lib/lint-gocache.sh` (comment only)
- Test: `agent/sandbox/env_floor_test.go`, `bwrap_test.go`, `bwrap_integration_test.go`, `seatbelt_live_test.go`, `agent/execenv/sandbox_lifecycle_test.go`, `sandbox_tools_test.go`, `detach_test.go`, `dispose_scratch_unix_test.go`

**Interfaces:**
- Consumes: `NewSessionTmp(sessionID)` from Task 2
- Produces:
  - `func NewWrapper(policy ResolvedPolicy, binaryPath, scratchDir, tmpDir string) (*Wrapper, error)`
  - `func (w *Wrapper) ScratchDir() string`, replacing `SessionTmp()`, and `func (w *Wrapper) TmpDir() string`
  - `func ApplyEnvFloor(env []string, policy ResolvedPolicy, scratchDir, tmpDir, workingDir string) []string`
  - `func ApplySessionScratchEnv(env []string, scratchDir, tmpDir string) []string`
  - `func newSandboxFS(p *sandbox.ResolvedPolicy, sessionDirs ...string) *sandboxFS`

- [ ] **Step 1: Write the failing tests**

```go
func TestEnvFloorSeparatesScratchAndTemp(t *testing.T) {
	policy := ResolvedPolicy{Mode: ModeWorkspaceWrite, CacheStrategy: CacheSessionPrivate}
	env := envVars(ApplyEnvFloor(nil, policy, "/s", "/t", "/w"))
	for name, want := range map[string]string{
		"EVENER_SCRATCH_DIR": "/s",
		"TMPDIR":             "/t",
		"GOCACHE":            "/t/.evener-cache/gocache",
		"GOMODCACHE":         "/t/.evener-cache/gomodcache",
		"npm_config_cache":   "/t/.evener-cache/npm",
		"CARGO_HOME":         "/t/.evener-cache/cargo",
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
}
```

  Also add, for sandboxed and unsandboxed environments in one table where the shape allows:
  - `TestSessionDirsMatchAcrossSandboxModes`: scratch is `.../scratch/ROOT/S1` and temp is `.../tmp/S1` either way.
  - `TestEndSessionScratchKeepsScratchDropsTemp`: write a file in scratch, a file in temp, and `.evener-cache/gocache/x` in temp; after `EndSessionScratch` only the scratch file is left.
  - `TestConfinedFileToolsCanWriteTemp`: a write-blocked environment and a sandboxed one can both `WriteFile` under temp and under scratch, and still not in the workspace when write-blocked.
  - `TestResumeKeepsDetachedTemp` in `detach_test.go`: end a session whose detached command is running, open an environment with the same identity, run a command, end it; the detached command's directory and file survive.
  - In `bwrap_integration_test.go`: a sandboxed shell in read-only mode can write to `$TMPDIR` and `$EVENER_SCRATCH_DIR`, and cannot write elsewhere in `/tmp`.

- [ ] **Step 2: Run them and see them fail**

Run: `go test ./agent/sandbox ./agent/execenv -run 'SeparatesScratch|SessionDirsMatch|KeepsScratchDropsTemp|CanWriteTemp|ResumeKeepsDetached'`
Expected: build failure on the new signatures.

- [ ] **Step 3: Carry both paths through `agent/sandbox`**

  Everywhere the wrapper binds or grants `sessionTmp`, do the same for each of the two directories. Only scratch re-exposes its root's tree read-only (`bwrap.go:112`). Point all five redirected cache variables into `<tmpDir>/.evener-cache`. `NewSessionTmp` creates that directory `0700` before it makes the temp directory `1777`. Test the mode and that it exists when `NewSessionTmp` returns.

- [ ] **Step 4: Provision both in `agent/execenv`**

  - `EnableSandbox` opens scratch and temp for an enforced policy and for a write-blocked one. A failure to open either fails an enforced sandbox, as a scratch failure does now.
  - Rename `unsandboxedTmps` to `tmps`: every environment that owns temp directories holds them there, so `AdoptSessionScratch`, `RetainSessionScratch` and `settleSessionScratch` cover sandboxed ones without new branches. `DisposeSandboxScratch` settles temp as well.
  - Remove `tmpDirNamesScratch`.
  - File tools grant both directories. The cached layers record both paths, so a change to either one rebuilds the layer.

- [ ] **Step 5: Delete the cache list**

  Remove `SessionCacheDirNames`, `PruneCaches`, `goCacheLintDirName` and `lintGoCacheDirName`. `SessionScratch.End` on a named scratch becomes `Retain`. Move the remaining five directory names to `env_floor.go`.

- [ ] **Step 6: Run the tests**

Run: `go test ./agent/sandbox/... ./agent/execenv ./agent/internal/hooks ./agent/internal/mcp && go test ./agent -run 'Scratch|Sandbox|Worktree|Teardown|Detach' && go vet ./...`
Expected: PASS.

- [ ] **Step 7: Commit** as `feat(sandbox): give sandboxed and unsandboxed sessions the same scratch and temp`

---

### Task 4: Docs, tooling and the PR

**Files:**
- Modify:
  - `docs/developing-evener/environment.md`: `EVENER_HOST_TEMP_BASES`, `EVENER_SCRATCH_DIR`, `TMPDIR`, `GOCACHE`, `GOMODCACHE`, `GOPATH`
  - `docs/environment-variables.md:22,119`
  - `docs/developing-evener/testing.md:715-745`, `linting.md:242`, `conventions/agent-fleets.md:165,329`
  - `docs/sandboxing.md`, `docs/internals/sandbox-internals.md`, `docs/internals/daemon-idle-retirement.md:13`, `docs/internals/evener-hub-web-routing.md:213-215`, `docs/internals/job-control.md:96`
  - `docs/product/subsystems.md` (S13), and `docs/product/friction.md` for any case this resolves
  - `internal/bundled/skills/operating-evener/references/sandboxing.md`; read `docs/developing-evener/system-prompting.md` first
  - `scripts/ops/report-tmp-debris.sh`
  - Fixture paths in `appwire-client/typescript/fileReferences.test.ts`, `transcriptHistory.test.ts` and `cmd/evener-hub/frontend/src/panes/doc/DocPane.test.tsx`

- [ ] **Step 1: Find every remaining mention**

Run: `git grep -n -i -E 'evener-scratch-|evener-sandbox-|user cache dir|temp container|caches pruned' -- ':!docs/superpowers' ':!docs/research'`

  Ignore `.evener-sandbox-*` in `agent/sandbox/gitsurface.go`, which is an unrelated staging file.

- [ ] **Step 2: Rewrite those passages** in present tense: the two directories, when each is deleted, that sandboxed sessions work the same, and that temp is readable by other users so secrets belong in scratch.

- [ ] **Step 3: Run the Step 1 search again.** Expected: only the `gitsurface.go` staging file.

- [ ] **Step 4: Check it for real.** Build evener, then run one unsandboxed and one `--sandbox workspace-write` session that prints both variables and writes a file to each. Confirm the paths, then end both sessions and confirm that only scratch is left.

- [ ] **Step 5: Run the pre-PR steps** from `docs/developing-evener/pr-shepherding.md`: `/simplify-code`, one `par`, and `make lint` once. Commit as `docs: describe the per-user scratch and temp layout`, push and open the PR. The description says that existing scratch is not carried over.

After Jesse deploys it, and once the sessions using the old directories have ended, ask Jesse before deleting `/tmp/evener-scratch-*`, `/tmp/evener-sandbox-*` and the leftovers in `~/.cache`.
