# Worktree Location Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** New managed worktrees go to `<state root>/worktrees/<project id>/<name>` (or `worktree_dir`), and evener recognizes its worktrees by the path in each record.

**Architecture:** Records stay at `<state dir>/worktrees/<project id>/.meta/<name>.json` and gain `path`. A per-operation index (`managedWorktrees`) built from those records answers every "is this evener's, and where is it" question that a directory-containment test answered. `worktree_dir` is one more launch setting carried into `SessionConfig`.

**Tech Stack:** Go; real git in tests.

**Spec:** `docs/superpowers/specs/2026-12-24-worktree-location-and-cleanup-design.md`, sections 4 and 5 only.

## Global Constraints

- Default: `<state root>/worktrees/<project id>/<name>`. A state dir outside `<home>/evener/projects/<name>` keeps worktrees under itself.
- `worktree_dir` absolute: `<worktree_dir>/<project id>/<name>`. Relative: `<main checkout>/<worktree_dir>/<name>`, plus a `.gitignore` containing `*` in that directory; never edit the project's `.gitignore`.
- A record with no `path` means the worktree sits beside the records. No other compatibility code.
- A worktree is evener's when a record's path matches an entry in git's worktree list. The creation directory only classifies record-less strays (the `unmanaged` list and `adopt`).
- Tests never assert on human-readable text. Production code: stop past 600 lines.

## Review Focus

- A relative `worktree_dir` of `.`, `..`, or `~/x`: refused, no `.gitignore` written over the checkout or outside it.
- A relative `worktree_dir` naming a directory that already holds files: no `.gitignore` dropped into the user's content.
- A record-less stray in the creation directory with the same name as a record elsewhere: stays unmanaged, never attributed to that record.
- A sandboxed session: create and remove work at a location outside the main checkout.
- A record whose worktree directory is gone and state dir reached through a symlink: prune still matches it.

---

### Task 1: Record path

**Files:** Modify `agent/internal/worktree/sidecar.go`, `agent/session_tools_worktree_create.go`, `agent/session_tools_worktree_switch.go` (adopt). Test: `agent/session_worktree_location_test.go` (new).

**Produces:** `Sidecar.Path string` (`json:"path,omitempty"`); `func (sc Sidecar) LanePath(recordsDir string) string` returning `Path`, else `recordsDir/<FromSlash(Name)>`.

- [ ] Failing test `TestCreateRecordsTheWorktreePath`: after `worktreeCreate`, `ReadSidecar(...).Path` equals the result path.
- [ ] Add the field and method; set `Path` in create and adopt. Run, commit.

### Task 2: Recognize by record path

**Files:** Create `agent/session_worktree_index.go`; modify `session_worktree_state.go`, `session_tools_worktree_{list,prune,remove,switch,dispose}.go`, `session_worktree_{close,sweep,resume}.go`, `job_delegate.go`.

**Produces:**
- `func (s *Session) managedWorktreesFor(stateDir string, project identifier.Project) (managedWorktrees, error)`
- methods `pathFor(name) string`, `lookup(path) (name string, record *worktree.Sidecar, ok bool)`, `contains(path) bool`, `entries(porcelain) []managedEntry` (entry carries `Record`)
- `func (s *Session) laneMetaDir(lanePath string) string` (replaces `metaDirForLane`)
- `worktreeRootForProject` → `worktreeRecordsRootForProject`, `worktreeState.worktreeRoot` → `recordsRoot`
- `canonicalOrClean` resolves the parents of a missing leaf

- [ ] Failing test `TestWorktreesAreRecognizedByRecordPath`: create a lane, `git worktree move` it outside every managed directory, rewrite the record's `path`; then list reports it managed, switch by name and by path enter it locked, a restored session re-enters it, remove deletes it. Second lane: prune collects it.
- [ ] Failing test `TestRecordWithoutPathIsBesideTheRecords`: hand-written record with no `path` for a worktree in the records dir is listed, switched and removed.
- [ ] Failing test `TestStraySharingARecordNameStaysUnmanaged`.
- [ ] Failing test `TestDisposeFindsTheRecordOfAMovedDelegateLane`.
- [ ] Implement; run the `Worktree|Lane|Dispose|Prune|Sweep` tests; commit.

### Task 3: Default location

**Files:** `session_worktree_index.go`, `session_tools_worktree_create.go`, `delegate_create.go`, `session_tools_find.go`.

**Produces:** `func (s *Session) worktreeCreationDir(stateDir string, project identifier.Project) (string, error)`.

- [ ] Failing test `TestDefaultLocationIsUnderTheStateRoot`: with state dir `<home>/evener/projects/<id>`, create and a delegate lane land at `<home>/evener/worktrees/<id>/<name>`; record stays in the state dir; list/switch/resume/prune work.
- [ ] Failing test in the `stateWorktreeOwner` area: a lane at the new location resolves to its project id.
- [ ] Implement with `userdirs.StateHomeForBucketDir`; commit.

### Task 4: `worktree_dir` setting

**Files:** `agent/session_config.go`, `agent/schema/config_snapshot.go`, `agent/session_init.go`, `cmd/evener/{launch_flags,run,serve,serve_acp,serve_acp_full,serve_wiring,main}.go`, `internal/launchconfig/{types,merge,args,schema,wire,runtime_defaults}.go`, `appwire/types_auth_commands.go` (+ `make` codegen), `cmd/evener-hub/app_host_provision_plan_items.go` (non-portable).

**Produces:** `SessionConfig.WorktreeDir`, flag `--worktree-dir`, TOML `worktree_dir`. A relative value is refused unless `filepath.IsLocal`, not `.`, not starting with `~`.

- [ ] Failing tests (agent): absolute setting; relative setting leaves main `git status` clean while the lane reports its own changes; refused values create nothing; non-empty directory gets no `.gitignore`; a changed setting leaves earlier lanes listable and removable; the setting survives the config snapshot.
- [ ] Implement in `worktreeCreationDir` + create; add `.evener/worktrees` to `inRepoWorktreeProject`; commit.
- [ ] Plumb the launch layer (existing `layer_fields_test.go` fails first); regenerate; commit.

### Task 5: Sandbox reach

**Files:** `agent/sandbox/reroot.go`, `agent/execenv/local.go`, `agent/session_tools_worktree.go`, `agent/job_delegate.go`.

**Produces:** `ControlPolicy(mainRepoRoot string, writable ...string)`, `UseControlPolicy(mainRepoRoot string, writable ...string)`.

- [ ] Failing test (linux, real bwrap, state dir outside `/tmp`): a workspace-write session creates and removes a worktree.
- [ ] Grant the creation dir and each record's parent in the control policy only; commit.

### Task 6: Docs

- [ ] `docs/developing-evener/worktrees.md`, `docs/product/subsystems.md` (S13), `internal/bundled/skills/operating-evener/references/configuration.md`, sandbox docs, then grep for the old location. Commit.
