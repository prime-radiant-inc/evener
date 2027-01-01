# Worktrees

Status: Evergreen guide to the shipped `manage_worktree` tool and delegate worktree isolation.

## Summary

A worktree is a second checkout of the same repository, on its own branch, sharing
history with the main checkout but with its own working files. Evener gives agents a
single tool, `manage_worktree`, to create, enter, leave, inspect, and clean up
worktrees — instead of the agent hand-rolling `git worktree add` and `cd`. The same
mechanism backs **delegate worktree isolation**: a delegate spawned with
`isolation: "worktree"` gets its own lane automatically, so parallel delegate fan-outs
can no longer write to the wrong checkout.

Worktrees are for isolated, parallel, or risky work — a delegate lane, a spike you
might throw away, a branch you want to build in without disturbing the session's
current checkout. They are not a replacement for ordinary `git checkout`/`git branch`;
plain git commands are the right tool for routine branch switching.

## Who decides whether a worktree can go

[`agent/internal/worktree`](../../agent/internal/worktree) matches recorded paths
to Git's worktree list, interprets lock markers, and checks the checkout and its
branch separately. They can point to different commits, and a branch can outlive
its checkout. Automatic cleanup accepts an unchanged tip or local ancestry.
An explicit request can also use patch equivalence or a remote-tracking ref.

The [registry lock owner](../../agent/internal/worktree/registry_lock.go)
claims and rewrites markers through an open registry entry. The session decides
whether to collect the lane. If the live check or collection fails, restoring
the marker leaves any newer lock in place.

The [managed Git runner](../../agent/internal/worktree/git.go) resolves a linked
checkout through Git's registry. It disables hooks and fsmonitor for these
commands. Truncated stdout invalidates a listing, but a completed mutation
still counts as successful if Git's progress output was cut short.
For a delegate, [lane preparation](../../agent/internal/worktree/lane.go) uses
the recorded main checkout when present and otherwise probes the lane.

[Session](../../agent/session_worktree_state.go) checks for live work, controls
when a delegate can resume, and supplies the sandbox policy and execution
environment. For a new checkout outside the repository,
[creation](../../agent/internal/worktree/creation.go) scopes any extra write
access to that lane. The session runs the locked add and switches environments.
Git evidence alone never authorizes removal. A listing belongs to one operation;
a command that can change it invalidates the cached result.

## Where worktrees live

By default a managed worktree is created at
`<state root>/worktrees/<project id>/<name>` (`~/.local/state/evener/worktrees/...`
on a default install), keyed by the repository's identity. It never shows up in
`git status` in the main checkout, needs no `.gitignore` entry, and survives a
`git clean -dxf` run there. A session launched with a state directory outside the
`<state root>/projects/<name>` layout keeps its worktrees under that directory, so
an isolated run stays isolated.

The `worktree_dir` setting in [`launch.toml`](../../internal/bundled/skills/operating-evener/references/configuration.md)
(flag `--worktree-dir`) changes where new worktrees go. A saved session keeps the
value it was launched with.

- An absolute path is used as `<worktree_dir>/<project id>/<name>`. One that leads
  into the main checkout through a link counts as inside it.
- A relative path such as `.evener/worktrees` names a directory inside the main
  checkout, used as `<main checkout>/<worktree_dir>/<name>`.

Any other value (`.`, a path leaving the checkout, one starting with `~`) makes
`create` refuse.

Either form can put worktrees inside the main checkout. There, `create` writes a
`.gitignore` containing `*` beside them whenever it is missing and the directory
holds nothing but recorded worktrees. It ignores itself and every worktree beside
it, so the main checkout stays clean and the project's own `.gitignore` is
untouched. A directory that holds anything else gets none. `git clean -fdx` keeps
these worktrees but deletes the `.gitignore`, so they show in `git status` until
the next `create` writes it again; `git clean -ffdx` deletes the worktrees too.
`create` refuses a symlink anywhere below the main checkout on the way to the new
worktree.

Evener keeps one record per worktree in session state, at
`<state dir>/worktrees/<project id>/.meta/<name>.json`, and the record carries the
worktree's `path`. A worktree is managed when a record's path matches an entry in
git's worktree list, wherever that is, so changing `worktree_dir` leaves earlier
worktrees listable and removable. A record without a `path` belongs to a worktree
beside the records, at `<state dir>/worktrees/<project id>/<name>`.

When the directory that holds the worktrees moves, for example with the state
directory, `git worktree repair <new path>...` tells git. A record whose path is gone
then stands for the worktree of its name in the creation directory, whatever that has
checked out. A worktree moved anywhere else is not followed: `switch`, `remove` and
`dispose` refuse and name the path git has for it, and `sweep` skips it. They know it by
its branch, or by git's log of the worktree when something else is checked out there.

Records decide, directories do not. No operation locks, unlocks, removes or
sweeps a worktree no record names, even one in the creation directory, and
`remove force` does not either. A path belongs to the nearest worktree around it,
as it does for git: a session in a lane's subdirectory occupies that lane, and stays
in that subdirectory across a resume or `/clear`, while a worktree someone nests
inside a lane is not part of it. The record that `remove`, or `dispose` with
`keep_branch`, leaves for a kept branch claims neither the name nor the path.

What takes back a worktree with no record, such as a lane whose record is lost,
depends on where it is:

- In the creation directory, `list` reports it as unmanaged, and `adopt` manages it
  when it is unlocked and its directory is named after the branch checked out in it.
  An unreadable record holds the name until its file is deleted.
- Anywhere else, such as under an earlier `worktree_dir`, `list` leaves it out and
  `adopt` refuses it. `git worktree list` shows it, `switch` enters it by `path`, and
  `git worktree remove` deletes it.

In a sandboxed session, `create` grants git the new worktree's own directory when
it lies outside the main checkout, never the directory other worktrees share, and
a create that fails or is cancelled takes its own worktree back. When `remove`,
`dispose`, `sweep`, or close-time disposal retires a record-backed managed worktree
outside the main checkout under a trusted project worktree directory (the default
state-root location, the configured `worktree_dir`, or the legacy records
directory), evener borrows a scoped control policy over that holder directory
solely for descriptor-safe host-side removal; no shell or git subprocess runs with
that grant. `read-only` sandboxes, symlinks at the lane or holder directory, and
worktrees outside those trusted project directories still refuse.

Evener deletes a sandboxed session's worktrees itself, because `git worktree remove`
cannot finish inside the sandbox
(see [sandbox internals](../internals/sandbox-internals.md#subagents-and-worktrees)).
It refuses what git refuses, follows no symlink, and deletes only the worktree and
the registry entry that names it. Read-only directories, such as those of a Go module
cache, go too when the user owns them. An interrupted removal finishes when `remove`,
`dispose` or `sweep` runs again.

Git itself does not delete the contents of a read-only directory, but it drops the
worktree from its list all the same. In an unsandboxed session such a worktree counts
as removed: evener deletes the record, and the branch if it was to go, and reports the
folder that is left to delete by hand.

Evener reads a managed worktree's state from the main repository's registry
(`.git/worktrees/`), not through the worktree's own `.git` file. A worktree whose
`.git` file is damaged or names another repository still lists correctly, but `remove`,
`dispose`, `sweep` and close-time disposal keep it, because git removes no such
worktree. `git worktree repair`, run in the main checkout, restores the file. Give it no
path: with one, git also changes the registry of the repository the file names.

## The `manage_worktree` tool

One tool, selected by `operation`:

| Operation | What it does | Key arguments |
| --- | --- | --- |
| `create` | Creates a new worktree on a new branch and enters it — subsequent shell/file/grep calls operate inside it. | `name` (required — doubles as the branch name and the worktree's directory name), `base_ref` (optional; defaults to the current branch tip) |
| `switch` | Enters an existing worktree without creating one. | `name` (a worktree this tool manages) or `path` (any worktree git already knows about, including hand-made ones) |
| `exit` | Leaves the current worktree and returns to where the session was before, without touching the worktree itself. | none |
| `list` | Reports the managed lanes wherever they are (path, branch, lock/occupant state, and how stale it is — age, dirty, commits ahead, merged), plus any unmanaged worktree found in the creation directory, in a separate id-less section. Returns one page at a time. | `limit` (page size, 1 through 15; default 15 — outside that range the call is rejected before it runs), `offset` (0-based start index, default 0; negative is rejected) |
| `remove` | Deletes a worktree (and, optionally, its branch). | `name` (required), `force` (retire this session's own retained-idle children under the lane and allow unverified branch deletion), `force_dirty` (skip the dirty-tree safety check), `delete_branch` (also delete the branch, if it's safe to) |
| `sweep` | Removes every managed worktree in this project that has no unmerged work (unlocked, idle, clean, and either untouched or merged), and says why it kept the rest. Refuses the `name`, `id`, and `path` arguments; to clear one lane, use `remove` with `name` and `delete_branch=true`. | `orphaned_delegate_days` (optional; also release delegate-lane locks whose parent session provably cannot act — default 0 keeps the locked-lane rule absolute) |
| `unlock` | Releases a direct worktree-isolated delegate's lane lock without retiring it, so the parent can switch in and recover its work when the delegate can no longer be reached or revived. The delegate stays resumable and its worktree, branch and uncommitted work stay in place; a later send re-locks the lane. | `id` (required — the `dlg_…` delegate id) |
| `dispose` | Retires one finished delegate isolation lane by its delegate id — unlocks it, removes the worktree, deletes its branch (or keeps it), and marks the delegate disposed. | `id` (required — the `dlg_…` delegate id), `keep_branch` (keep the branch, merged or not), `force` (discard unmerged commits), `force_dirty` (discard uncommitted changes) |

`list` pages over both sections as one list, not each separately: `limit` and
`offset` window the managed and unmanaged worktrees
together, in git's path order, and the page is split into the two sections
afterwards. A page can therefore hold managed lanes, unmanaged strays, or both,
and the managed count on a page can be smaller than `limit`. When the result is
paged — the listing was truncated, or the call passed `limit` or `offset` — it
carries `total_entries` (managed lanes anywhere in the listing, not just this
page) and `total_unmanaged` (likewise for the strays), and `truncated`. When
more worktrees remain, `truncated` is true and the result also carries
`next_offset`; pass that value as `offset` to read the next page. An `offset`
past the end returns an empty page with the totals still filled in. A listing
that fits in one page and is requested with neither argument carries no paging
fields at all.

Because entering or leaving a worktree changes where every later tool call runs,
`create`/`switch`/`exit`/`remove` are ordered against other tool calls in the same
turn: a read-only call that appears *before* `manage_worktree` in that turn still sees
the old location; everything after it, and every later turn, sees the new one.

`exit` is what makes a "peek at the main checkout, then come back" workflow possible.
Without it, a session that entered a worktree would have no way to read anything
outside it — worktree file access is confined to the worktree itself. The typical
loop is: `create` → work → commit → `exit` → review/merge from the main checkout →
`remove`.

## Who cleans up, and when

"No changes" means no commits past the base and no modified, staged or untracked
files. Files git ignores do not count, and they go when the folder goes: they are
disposable, so anything worth keeping is committed or handed over first.

The [default system prompt](../../agent/prompts/system.md.tmpl) asks for this:

- **A delegate, before it reports done,** commits what matters, stops processes it
  started, and names any ignored file its parent should keep. It leaves its own lane
  in place for the parent to remove.
- **A parent, once no further work or follow-up needs a delegate,** disposes the
  delegate's lane, with `keep_branch` when the commits are unmerged, after copying
  out any ignored file worth keeping.
- **A session, for worktrees it created,** retires each one once no further work or
  follow-up needs it and everything worth keeping is committed. `remove` keeps the
  branch unless its commits are already upstream and the call passes
  `delete_branch=true`. `sweep` deletes a kept branch once it merges.

Deleting an unmerged branch requires upstream verification (`force=true`).
Squash/rebase merge evidence may justify it; cleanup keeps `force_dirty=false` and
honors live-work protections. Shared branches, remote branches and other sessions'
work are outside this cleanup.

These are model instructions. The automatic collectors (see *Delegate worktree
isolation* below) are separate.

## Lock semantics

While a session (or an isolated delegate) is sitting inside a managed worktree, it
holds a lock on it. The lock is git's own `git worktree lock`, not a bespoke evener
registry, so it's enforced everywhere — another session's `switch` or `remove`
against a locked worktree is refused, and a bare `git worktree remove` run by a human
would refuse too. `list` shows who's locked into what.

What this means day to day:

- You can't accidentally `switch` into (or `remove`) a worktree someone else — another
  session, or a live delegate lane — is actively working in. The tool tells you the
  lock reason (which session or delegate holds it) so you know who to ask.
- Leaving a worktree (`exit`, switching away, or ending the session cleanly) releases
  the lock automatically. A clean close releases every managed worktree that still
  carries that session's own lock, not just the one it was sitting in — so a lock an
  earlier crash left behind on a worktree the session never got back into is gone once
  the session closes cleanly.
- `force` never overrides a lock. Locks and dirty-tree safety are different
  protections: `force_dirty` skips the "are there uncommitted changes here" check on
  `remove`; unlocking someone else's worktree is a deliberate act, never a tool
  flag. A parent releases its own unreachable delegate's lane with `unlock` (the
  delegate stays resumable); a human or agent clears a dead owner's lock with
  `git worktree unlock` after verifying the owner is gone — with one
  operator-directed exception: `sweep`'s `orphaned_delegate_days`, below.
- If a session or delegate dies without a clean shutdown — a crash, a kill — its lock
  is left behind. This is intentional fail-safe behavior: a stale lock just means
  nobody has confirmed the work is abandoned yet. The lock names its former owner, so
  a human (or an agent that has verified the owner is really gone) can clear it with
  `git worktree unlock` and let `sweep` collect it afterward — and for a delegate
  marker, `sweep`'s skip reason carries the owner-liveness verdict that makes the
  "verified the owner is really gone" step evidence-based (see the recovery recipe in
  the limitations below). If the same session
  resumes later, it recognizes its own lock and picks the worktree back up rather than
  erroring. A session's *own* marker on a lane it is not occupying is the one piece of
  that residue evener can attribute with certainty: it does not block a `sweep`
  candidate, so `sweep` reclaims that lane and releases the marker as it does.
  Another session's marker is never taken on the sweeper's guess. The one
  foreign lock `sweep` will release is a delegate lane whose parent provably
  cannot act, and only when the caller passes `orphaned_delegate_days`: the
  parent's store records the delegate's isolation disposal, or the parent
  session is gone or has been inactive at least that many days with no live
  process proven to host its tree — and none that cannot be ruled out. A
  held livelock proves the owner live; where no livelock answers (a daemon
  from before livelock support), so does a live owner the liveness oracle
  proves through its rendezvous entry — and where that identity cannot be
  verified, the unresolved doubt of one. A proven-live owner, or one that
  cannot be ruled out, outranks the transcript clock: a daemon from before
  the activity refresh leaves a live tree's evidence stale for a whole long
  command's run, so a live owner never loses its lane to the inactivity
  clock. The released
  lane still has to pass the ordinary removal gates, and a lane holding
  unmerged work is unlocked but kept.

## Disposal and recovery: `remove`, `sweep`, `unlock`, and `dispose`

`remove` deletes one named worktree. Before it does, it checks that removal is safe:
uncommitted changes block it unless you pass `force_dirty`; commits checked out on a
detached `HEAD` that no branch, tag or remote ref holds block it unless you pass `force`,
because the worktree's record is the only thing holding them, even once the folder is gone (with
`force`, the result's warning gives the `HEAD` to recover them from); commits that were never merged
anywhere block *branch* deletion even with `delete_branch: true`, unless you also pass
`force` (deleting the worktree and abandoning the branch — orphaned but not gone — are
different levels of destructive). If you ask it to delete the branch too, it only does
so once it can show the branch's work is actually captured elsewhere (merged, or
never diverged) — it does not trust git's own "already merged" check, because that
check is relative to whatever the main checkout happens to have checked out right now,
which can be misleading (e.g. a detached-HEAD review).

`remove --force` also retires the caller's own retained-idle **shared-workspace**
children whose recorded working directory is under the lane — the default-isolation
delegates that have no lane of their own, which used to dead-end a clean lane's
removal. It closes their durable resumability (`workspace_lane_removed`) before
tearing the resident runtime down, refuses while an armed or pending watch targets
one, and refuses a child that starts a notification drive or finalizer at the moment
of effect. Every other live-work blocker still fails closed.

`sweep` is the "clean up everything that's safe to clean up" call — the one-shot
alternative to remembering to `remove` every finished lane by hand. It covers every
managed worktree in this project, never a single lane: it refuses a `name`, `id`, or `path` argument,
and to clear one lane, use `remove` with `name` and `delete_branch=true`. It removes
the lanes that are simultaneously: unlocked, not currently in use by any live shell
job or delegate under this session, clean (no uncommitted changes), and either
untouched since creation or already merged into the branch it was created from.
One that cannot be removed does not stop the others.
Everything else is reported with a reason instead of being touched —
locked, dirty, unmerged, checked out somewhere else, or too new to judge yet; a locked
*delegate* lane's reason also carries the owner-liveness verdict (`owner-live`,
`owner-dead-looking`, `owner-unverifiable`) — the evidence for the manual unlock
recipe in the limitations below, never a collection trigger. `sweep`
never takes `force`; anything it declines to remove is `remove`'s job, or a deliberate
  unlock. With `orphaned_delegate_days` it also releases the lock of a delegate
  lane whose parent provably cannot act — the parent's isolation disposal
  already ran, or the parent session is gone or long-inactive with no live
  process proven to host its tree, and none that cannot be ruled out — and
  then judges
  the lane by these same gates; a work-holding orphan is unlocked and reported
  kept.

`sweep` ends with `git worktree prune`, which drops the records of worktrees whose
folders are gone. It skips that step, and says why, while such a record is the only
thing holding commits from a detached `HEAD`. Put them on a branch and sweep again.
It skips it too while such a worktree is still on disk without a working `.git` file,
so that `git worktree repair` can restore it, staged changes included.
It also skips it for a deleted worktree that no evener record names, unless that one
was beside the records, where deleting `<state dir>/worktrees/<project id>` takes both.

`dispose` retires one finished **delegate isolation lane** by its delegate id — the
synchronous move a live session makes the moment it finishes a lane's work, rather
than waiting for a close or a `sweep`. It unlocks the lane, removes its worktree,
deletes its branch, and marks the delegate disposed, so a later `delegate_send` to
that delegate gets a clear refusal instead of reviving into a deleted checkout. Like
`remove`, it refuses a lane whose commits aren't merged (pass `force` to discard them)
or whose tree is dirty (pass `force_dirty`) — but unlike the automatic collectors
below, `dispose` *will* retire a rebase- or squash-merged lane, on the model's
judgment that the work actually landed.

`unlock` is the non-destructive counterpart a parent uses when a delegate can no
longer be reached or revived. It releases that direct delegate's `evener:dlg:` lane
lock and leaves the delegate resumable, with its worktree, branch and uncommitted
work untouched, so the parent can `switch` in and recover the work. It clears the
same quiescence ladder dispose does (no running or unfinished work, watch sends,
outstanding subtree work, or live shells in the lane), holds the same subtree
handoff fence, and releases a resident runtime non-terminally before the lock
drops; a later `delegate_send` cold-restores the delegate and re-locks the lane.
It is parent-only: a session that does not own the delegate cannot unlock its lane.
`unlock` is on the full `manage_worktree` surface; a worktree-isolated
coordinator's narrowed surface still exposes only `dispose`.

`dispose` fences the whole delegate subtree for the lane handoff, not only the
named delegate. While the lane is being unlocked and removed, a descendant
delegate — including a non-isolated child sharing its parent's lane — cannot be
created, started, cold-restored, or have its runtime installed. A descendant
start or attention restore already in flight makes `dispose` refuse with the
retryable "became active" path and leaves the lane intact. A mid-tree delegate
session's own close applies the same fence before collecting its child lanes; a
root session's close already refuses new delegate admission before lane
disposal. If a close-time fence is refused, the lane is retained rather than
destroyed under the install. It keeps its lock, because the refusal means an
install may still be in flight into that lane; resume the owning session or
dispose of the lane explicitly once the work settles.

Disposing a resident delegate also tears its child session down, and that
session's own close collects its delegate lanes. Those nested lanes are disposed
under the parent's already-held subtree fence rather than acquiring a second
fence that the parent's handoff would refuse; only an admission in flight in a
nested lane's own subtree retains that lane, and it stays locked.

The same rule applies when the close pass runs out of budget: the budget-exempt
tail still refuses to unlock a lane whose subtree has an admission in flight,
and reports the retained lock instead. Once the work settles, a later resume or
explicit disposal releases it.

**Behavior change: a session's own merged delegate lanes no longer survive its
close.** A session now disposes the isolation lanes it created whose commits are
reachable from the branch they were cut from — collecting them at its own close
instead of leaving them for a later `sweep`. Every such commit stays reachable from
the merge target, so nothing is lost; but a merged lane's worktree and branch ref are
gone once its owner closes, rather than lingering for post-close inspection. Lanes
that are unmerged, only rebase/squash-merged, or dirty are still kept (see *Delegate
worktree isolation* below).

With `keep_branch`, `dispose` removes the folder and keeps the branch, merged or
not. Uncommitted changes still refuse without `force_dirty`, and commits on a
detached `HEAD` that no branch, tag or remote ref holds refuse without `force`, as
they do for `remove`. The result names the branch. The lane's removal record
stays, so `sweep` deletes the branch once it merges, as it does for a branch
`remove` keeps. If the folder is already gone, `keep_branch` also removes git's
record of it, unless someone else holds its lock, so the branch can be checked
out again.

Disposal permanently ends the delegate, so a lane is never disposed just because
the delegate finished: a parent often sends a follow-up.

Safety rules worth knowing:

- **The lane branch is judged along with `HEAD`.** A lane can have another commit
  or branch checked out, so `dispose`, `sweep`, close-time collection and the
  residue sweeps delete a lane branch only when its own tip passes the same test.
- **Dirty or unmerged worktrees are never silently destroyed.** Both `remove` (without
  `force`) and `sweep` leave them alone and tell you why.
- **A lane with another worktree inside it is kept.** Git would delete the inner
  worktree along with the lane, uncommitted work included, and `git status` does not
  mention one in an ignored directory. `remove` and `dispose` refuse such a lane
  whatever is forced, and `sweep`, close-time collection and the residue sweeps leave
  it. Remove the inner worktree first; one deleted by hand no longer counts.
- **A worktree out of reach is not a deleted one.** A missing worktree counts as
  deleted only while the directory that holds the worktrees is there
  (`<worktree_dir>/<project id>`, for one). When that is missing too, because its disk
  is not mounted or the state directory moved, `sweep` skips the worktree and its own
  `git worktree prune` step, `remove` and `dispose` need `force_dirty`, and `create`
  refuses to make an absolute `worktree_dir` anew while records name worktrees in it.
  Mount the disk, or create the directory if the worktrees really were deleted. Inside
  a main checkout that is there, a missing directory counts as deleted, as after
  `git clean -ffdx`: `remove`, `dispose` and `sweep` clear what is left of its worktrees.
- **A branch someone kept building on is never collected**, even if evener once tracked
  it as "removed, pending merge." If you (or another agent) later check that branch
  out again and add commits, evener treats it as adopted and drops its own claim on it —
  `sweep` will never delete a branch out from under work that continued after evener
  stopped tracking it.

One honest gap: if a lane's work lands via a **multi-commit squash merge**, evener can't
prove the merge happened (the squash commit is the sum of several lane commits, so
there's no single commit to match against). Such lanes are reported `unmerged` even
though the work is safely merged, and the automatic collectors leave them alone. Once
you've verified the squash landed, retire such a lane with `dispose` and `force` — the
merge check refuses it without `force`, and the `force` is your attestation that the
work is safely captured — informed by `list`'s staleness report.

## Delegate worktree isolation

Passing `isolation: "worktree"` to `delegate` gives that delegate its own worktree,
automatically, for its entire lifetime — not just its first job. The lane is named
after the delegate's own id, so it never collides with a sibling delegate or with the
main checkout, and the delegate's file/shell tools are confined to it: there is no way
for the delegate to wander back into the main checkout or into another delegate's
lane. A leaf delegate does not get `manage_worktree` itself — it can look around with
read-only git commands via its shell tool, but it can't create, switch, or remove
worktrees.

The lane's *branch* can carry a mnemonic instead: `delegate`'s optional `name`
argument (e.g. `name="parser-rename"`) is validated at decode and cut as the
lane's git branch, so `git branch` and merges read clearly, while the lane
directory, the metadata sidecar, the lock marker, and `dispose` addressing all
stay keyed to the delegate id. Without a `name`, the branch is the delegate id,
as before. Collisions refuse loudly: an existing branch by that name fails the
spawn with a legible error, never a silent suffix.

`name` is accepted for every delegate, not just worktree-isolated ones: without
`isolation:"worktree"` it is a display-only label, carried on the durable
descriptor and surfaced in `job_list` rows, `job_status`, the delegate create
result, the completion notification frame, and `evener doctor tree` output. It
never addresses anything — `delegate_send` and every other surface stay keyed to
the `dlg_…` id — and nothing enforces uniqueness across siblings.

A delegate that is itself a **worktree-isolated** coordinator — spawned with both a
delegation allowance and `isolation:"worktree"` so it can fan out its *own*
isolated sub-delegates — gets a **dispose-only** `manage_worktree`: the single
`dispose` operation, nothing else. That lets it retire its sub-delegates' lanes as
their work merges (the same automatic disposal a top-level session does at close,
but reachable mid-life), while it still can't create, switch, or remove
worktrees — including its own lane, which its parent owns and disposes. A
non-isolated coordinator keeps the full tool.

A lane a non-isolated coordinator creates with `create` is the child's own. Its
`SessionMeta` records the path, and a later `delegate_send` restores the child
into that lane with an environment the child owns, so its files and work survive
the pause; the parent's delegate-lane disposal does not own that lane. A lane
locked by the child's own session marker also cannot be entered by the parent's
`switch` while the child is live.

Every job result from an isolated delegate reports the lane's path, its branch, how
many commits it's ahead of where it started, whether it's dirty, and whether it is
`unchanged` (nothing past the base on `HEAD` or the branch, and a clean tree), in
which case disposal loses no commits or uncommitted work. Ignored files still go
with the folder. That's enough for
the parent to merge a lane's work from the main checkout at any point between jobs,
without switching into the lane itself — in fact it can't: the delegate holds the
lock on its own lane for as long as the delegate exists, so `switch` into a live
delegate's worktree is refused.

What happens to the lane depends on whether the delegate did anything:

- **Unchanged** (no commits, no uncommitted files) — the lane is deleted automatically
  when the parent session closes.
- **Merged** (its commits are reachable from the branch it was cut from) — collected
  automatically at the parent's close: worktree removed, branch deleted, delegate
  marked disposed. This is the behavior change noted under *Disposal* above — a merged
  lane no longer lingers past close for inspection, though every commit remains
  reachable from the merge target.
- **Kept** (unmerged, only rebase/squash-merged, or dirty) — the lane is kept and
  unlocked, so it survives the parent closing and is inspectable/mergeable/`switch`-able
  afterward. Merged residue a session leaves behind — an owner that crashed, or a lane
  whose branch merged only after its owner closed — is swept automatically by later
  top-level sessions: once about ten minutes after such a session opens, and once at
  its close, collecting only lanes that are unlocked and ancestry-merged and only after
  a thirty-minute grace. Unmerged, dirty, and squash-only lanes are never swept
  automatically — retire them with `dispose` (or `remove`) once their work lands.
- If the delegate is later revived (a follow-up `delegate_send` on a kept lane), it
  re-locks its lane before resuming work in it — so a revived delegate is protected
  the same way a fresh one is. A resumed session likewise re-locks its own still-kept
  lanes at startup, so they aren't swept out from under it as foreign residue.

## Limitations

These are documented trade-offs, not bugs:

- **Multi-commit squash merges aren't auto-detected** (see above) — neither close-time
  collection nor the automatic sweeps touch such a lane; the agent disposes of it with
  an explicit `dispose force` (or `remove`) at merge time.
- **The live-work guard is best-effort.** `remove`/`sweep` check for shell jobs and
  delegates whose *recorded* working directory is under the target worktree. A shell
  command that `cd`s elsewhere after it launches is invisible to that check — don't
  rely on it as a hard guarantee against removing a worktree a background process is
  still touching.
- **On Linux, a sandboxed command works on git state only in its session's checkout.**
  Staging or committing in another worktree, `git worktree add`, `remove`, `move`,
  `lock` and `unlock` fail in the shell, because bubblewrap shows commands the
  worktree registry read-only. The file tools refuse to write there too.
  `manage_worktree` operations and delegate worktrees use the sandbox's control
  policy, which may write the registry. What each refused command leaves behind, and
  how to put it right, is in
  [Other worktrees' entries](../internals/sandbox-internals.md#other-worktrees-entries).
- **Two processes resuming the same session id can't be told apart.** The occupancy
  lock is keyed by session id; if the same session is somehow resumed by two processes
  at once, both look like the legitimate owner, and either one exiting will release
  the lock out from under the other. `sweep` inherits the same ambiguity: each process
  reads the other's lane as this session's own stale marker, so a `sweep` from one can
  reclaim the lane the other is standing in. This is an existing "don't do that" case
  for evener sessions generally, not something specific to worktrees.
- **A hard crash leaves the lane locked.** There's no automatic recovery from a
  session or delegate dying without a clean shutdown — the lock stays until a human
  or agent verifies the owner is really gone and runs `git worktree unlock`, after
  which `sweep` can collect it if it's otherwise safe to. There are two
  exceptions. A parent whose *delegate* can no longer be reached or revived can run
  `manage_worktree unlock`: it releases that delegate's lane lock without retiring
  the delegate, so the parent can switch in and recover the work while the delegate
  stays resumable. And a session's *own* marker on a lane it is not occupying does
  not block a
  `sweep` candidate, so `sweep` reclaims the lane and releases it — the session itself
  is the one thing whose non-occupancy it can attest without guessing. A lane `sweep`
  skips keeps its lock. For a *delegate* marker — a lane owned by another session's
  tree — the skip reason reports the owner-liveness verdict `sweep` can prove:
  `owner-live` (the tree's root process holds its process livelock, or a
  rendezvous entry of one of the tree's sessions — the root's own, or an
  independently resumed coordinator's — names a pid verified to still be the
  daemon that registered it), `owner-dead-looking` (the root's livelock file
  exists but the flock is free — the OS released it at process death — and no
  verified rendezvous pid is live), or `owner-unverifiable` (the root cannot
  be resolved, predates livelocks, or a rendezvous entry's daemon identity
  cannot be established). The verdict never collects anything by itself.
  The one-time bulk recovery recipe for a dead-owner pile:
  1. Run `manage_worktree sweep` and read the skipped list: every
     `owner-dead-looking` lane is a candidate; every `owner-live` lane is not.
  2. Before unlocking, confirm each dead-looking root is really finished and not
     merely *idle*: an idle-retired, resumable root also releases its livelock and
     looks dead-looking, and unlocking its delegates' lanes would expose preserved,
     resumable work to collection. A root is safe to unlock for when you know its
     session will not be resumed — a one-shot tree long finished, or a session you
     have decided to abandon.
  3. Unlock the confirmed lanes' markers: `git worktree unlock <lane-path>` from the
     main checkout, once per lane (the skip reason's marker names the delegate id and
     the owner session id for the audit trail).
  4. Run `manage_worktree sweep` again: the now-unlocked, clean, merged-or-unchanged
     lanes are collected like any other residue; anything still not disposable is
     reported with its reason and stays for `remove` or a human.
- **A session whose working directory is deleted out from under it refuses honestly.**
  If the lane a session is standing in is removed from the main checkout while the
  session keeps running, the session's working directory no longer exists, and every
  relative path resolves against a path that is gone. `list` still enumerates the
  managed lanes, resolving project identity from the session's recorded restore root;
  `create`, `switch`, `exit`, `adopt`, `remove`, `sweep`, and a worktree-isolated
  delegate spawn all refuse with an error naming the deleted path rather than failing
  with a raw `lstat`, and the file tools (`write_file`, `edit_file`, `apply_patch`)
  refuse a relative-path edit rather than recreating the deleted directory and writing
  outside any checkout, on the unrestricted edit path and on a file-tool-confined
  session's captured sandbox root alike (the confined arm judges the root's captured
  descriptor: an unlinked directory refuses rather than resolving beneath it). The
  recovery is to re-anchor the session at an existing
  directory (the main checkout) or run `git worktree` from the main checkout. When the
  session has no live restore root either — it was launched directly inside the
  deleted lane and never entered it through the tool — `list` cannot resolve a
  repository to ask, so it refuses the same named error as the rest.
