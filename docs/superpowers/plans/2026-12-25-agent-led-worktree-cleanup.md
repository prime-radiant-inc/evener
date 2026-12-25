# Agent-Led Worktree Cleanup Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Let parents drop a subagent's checkout while keeping its branch, tell them when a worktree is unchanged, and tell agents to clean up after themselves.

**Architecture:** `dispose` grows a `keep_branch` flag that reuses `remove`'s "kept branch" sidecar record (`recordRemovedLane`), so `prune` treats both the same way. The finish-result worktree report grows an `unchanged` boolean. Everything else is prompt, tool, skill and doc text.

**Tech Stack:** Go, real git in tests.

**Spec:** docs/superpowers/specs/2026-12-24-worktree-location-and-cleanup-design.md, sections 1-3 (plus the scratch prompt line from section 6).

## Global Constraints

- "No changes" = no commits past the base and no modified, staged or untracked files. Ignored files do not count.
- `keep_branch` removes the folder, keeps the branch, does not require merged commits; uncommitted changes refuse unless `force_dirty`; the result names the branch.
- An unchanged worktree is never removed at finish.
- Production code: estimate 100-200 lines, stop past 400.
- Tests never assert human-readable text. Focused `go test -run` only; `GOPROXY=off`.
- Out of scope: worktree location and scratch/temp layout.

## Review Focus

1. Subagent commits, then leaves HEAD detached (or mid-rebase) off its branch: `keep_branch` must refuse, since removing the folder would orphan those commits.
2. Subagent commits on its branch, then checks out the base: the report must not say `unchanged`.
3. Dispose repeated after `keep_branch`: the kept branch must survive, even once merged.
4. Lane folder already gone, branch unmerged, `keep_branch`: succeeds and keeps the branch.
5. Ignored files only: `unchanged` is true.

---

### Task 1: `keep_branch` on dispose

**Files:**
- Modify: `agent/session_tools_worktree_dispose.go`, `agent/session_worktree_close.go` (`isolationLane`, `disposeUnchangedLaneMechanics`), `agent/session_tools_worktree.go` (handler), `agent/internal/tool/definitions.go` (both definitions)
- Test: `agent/delegate_dispose_keep_branch_test.go`

**Interfaces:**
- Produces: `worktreeDispose(ctx, id string, force, forceDirty, keepBranch bool)`; `WorktreeDisposeResult.BranchKept bool`; tool arg `keep_branch`; tool output field `branch_kept`; `isolationLane.keepBranch bool`.

- [ ] Write failing tests: unmerged lane disposed with keepBranch (folder gone, branch at same tip, `BranchKept`, `Branch` set, delegate not resumable); dirty lane refuses and stays; dirty + forceDirty succeeds; Review Focus 1 (refused, lane stays), 3, 4; tool handler passes `keep_branch` through.
- [ ] Run `go test ./agent -run 'DisposeKeepBranch'`: fails to compile (no parameter).
- [ ] Implement. `disposeEvaluateLane` with keepBranch: branch ref must exist; unless force, `merge-base --is-ancestor HEAD refs/heads/<branch>`. Skip the merge check. After removal, `recordRemovedLane(..., hasSidecar=true, branchDeleted=false)` in place of `branch -D` + sidecar delete (also on the half-removed arm). `disposeAlreadyDisposedRemnants` leaves a sidecar with `WorktreeRemoved` and its branch alone.
- [ ] Run tests, plus `-run 'Dispose|Worktree|Lane'` and `./agent/internal/tool`; pass.
- [ ] Commit.

### Task 2: `unchanged` in the finish result

**Files:**
- Modify: `agent/job_delegate.go`, `agent/subagents.go` (terminal metadata), `agent/delegate_send.go`, `agent/session_tools_delegate_send.go`, `agent/session_tools_job_status_stop.go`
- Test: `agent/delegate_disposal_hint_test.go`

**Interfaces:**
- Produces: `Unchanged bool` (`json:"unchanged,omitempty"`) on `delegateWorktreeReport` and `delegateTerminalWorktreeReport`; `delegateDisposalHint(desc, delegateID string, dirty, unchanged bool)`.

- [ ] Failing tests: a real finished delegate's report has `Unchanged` true for no work and for ignored files only; false for untracked file, commit, and Review Focus 2; the lane still exists afterwards; terminal metadata round-trips into `sendMessageResult`.
- [ ] Implement: `Unchanged = clean && rev-list --count HEAD refs/heads/<branch> ^base == 0` (any git error means false). Three hint variants: dirty, unchanged, has commits (mentions `keep_branch`).
- [ ] Replace the existing full-sentence hint oracle with behavior assertions.
- [ ] Run `-run 'DisposalHint|DelegateWorktree'`; commit.

### Task 3: Prompt, tool and skill text

**Files:** `agent/prompts/system.md.tmpl`, `agent/internal/tool/definitions.go` (`isolation`), `internal/bundled/skills/using-worktrees/SKILL.md`, `internal/bundled/skills/operating-evener/references/worktrees.md`

- [ ] Replace the "only after verifying tip commits upstream" rule with section 2; keep upstream verification for deleting unmerged branches.
- [ ] Extend the subagent line with its cleanup and "ignored files are disposable".
- [ ] `isolation`: for subagents that write files.
- [ ] Scratch line gated on `shell`: delete your own unneeded scratch, keep uploads and anything pointed to.
- [ ] No new tests (copy is not an oracle). Run `-run 'Prompt|Skill|Def'`; commit.

### Task 4: Live eval (prepared, not run)

**Files:** Create `agent/worktree_cleanup_live_test.go` (`//go:build eval`), using only APIs present on origin/main so the same file measures "before".

- [ ] Scenarios: integrate, leave-on-branch, read-only check. Per trial log one `RESULT` line: lane disposed before close, lane dirty, scratch files left, work preserved. Fail only on lost work or a broken harness.
- [ ] Verify it compiles (`go vet -tags eval ./agent`) and skips without `EVENER_LIVE_TESTS`. Commit.

### Task 5: Docs

**Files:** `docs/developing-evener/worktrees.md`, `docs/product/subsystems.md` (S13), `docs/product/friction.md` if a case is resolved.

- [ ] Present tense: who cleans up and when, `keep_branch`, `unchanged`. Commit.
