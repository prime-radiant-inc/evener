# Worktrees

A Git worktree is a second checkout of the same repository on its own branch, sharing Git object history while keeping its working tree isolated. Evener manages worktrees through the `manage_worktree` tool for root sessions and automatic **worktree isolation** for parallel delegates, so concurrent edits stay on separate branches instead of colliding in one checkout.

Managed worktrees live outside your project directory under Evener's session runtime state directory (keyed by repository identity). They do not appear in `git status` in your main checkout and survive `git clean` there.

## Root-session worktrees (`manage_worktree`)

A session working in a Git repository can create, enter, inspect, leave, and clean up managed worktrees using `manage_worktree`:

| Operation | What it does |
| --- | --- |
| `create` | Creates a new worktree and branch (optionally from `base_ref`) and enters it so subsequent file, search, and shell tools operate there. |
| `switch` | Enters an existing managed worktree (by `name`) or any managed or unmanaged Git worktree registered to the session's current repository (by `path`). |
| `adopt` | Registers an eligible existing checkout under the managed root without switching into it; run `switch` afterward to enter it. |
| `exit` | Leaves the current worktree and returns to the prior checkout without modifying or deleting the worktree. |
| `list` | Lists managed worktrees (path, branch, lock/owner state, age, dirty state, commits ahead, merge status) and any unmanaged worktrees under the managed root, paged via `limit` (1–15) and `offset`. |
| `remove` | Removes one named worktree checkout, refusing a dirty tree unless `force_dirty: true`. When `delete_branch: true` is also set, checks merge status after removing the checkout and keeps an unmerged branch unless `force: true` (reporting whether the branch was deleted). |
| `prune` | Sweeps all managed worktrees and removes every lane that is unlocked, idle, clean, and either untouched or already merged into its base branch. Everything else is kept and reported with its skip reason. |
| `unlock` | Releases a direct worktree-isolated delegate's lock without retiring the delegate, so the parent can `switch` in and recover uncommitted work when the delegate cannot be reached. |
| `dispose` | Retires one finished delegate isolation lane by delegate ID (`dlg_…`): unlocks it, removes the worktree, deletes its branch, and marks the delegate disposed. |

While a session is inside a managed worktree, its working directory changes to that checkout and any active sandbox re-roots to it. Worktrees separate checkouts and relative paths, while enforced write boundaries come from the session's [sandbox policy](sandboxing.md) (with **Full access**, file and shell tools can still reach the main checkout or sibling checkouts). The typical workflow is `create` → edit and test → commit → `exit` → review or merge from the main checkout → `remove` (with `delete_branch: true`).

## Delegate worktree isolation

When an agent spawns parallel writers with `delegate` and `isolation: "worktree"`, each delegate receives its own worktree for its entire lifetime:

- The delegate starts in its own lane and any active sandbox re-roots to that lane, separating its relative paths and edits from siblings and the main checkout (enforced write confinement comes from the delegate's [sandbox policy](sandboxing.md); with **Full access**, absolute paths or shell commands can still reach other checkouts).
- Passing an optional `name` (for example `name: "parser-rename"`) names the Git branch cleanly while keeping internal directory, lock, and disposal identity keyed to the `dlg_…` ID. Branch name collisions fail loudly rather than appending a silent suffix.
- Every delegate result reports the lane's path, branch, commits ahead, and dirty status so the parent can review and merge from the main checkout.
- A leaf isolated delegate cannot create or switch worktrees; a worktree-isolated coordinator with its own delegation allowance gets a `dispose`-only `manage_worktree` surface to retire its sub-delegates' lanes.

### Automatic cleanup vs. preserved work

What happens to a delegate's isolation lane when its owning session closes depends on its Git state:

- **Unchanged** (no commits, no uncommitted files): removed automatically at session close.
- **Merged** (commits are reachable by Git ancestry from the base branch): collected automatically at session close — worktree removed, branch deleted, delegate marked disposed. Every commit remains reachable on the merge target.
- **Unmerged, dirty, or squash/rebase-merged:** kept and unlocked so you can inspect, merge, or `switch` into it later. Multi-commit squash merges cannot be proven by Git ancestry alone; once you confirm the squash landed upstream, retire the lane explicitly with `dispose` (`force: true`) or `remove`.

A branch that someone checks out and adds commits to after Evener stops tracking it is treated as adopted and is never swept automatically.

## Locks and crash recovery

Evener uses Git's native `git worktree lock` while a session or live delegate occupies a lane:

- Another session cannot `switch` into or `remove` a locked lane; `force` never overrides another owner's lock.
- Leaving a lane (`exit`, switching away, or closing cleanly) releases that session's locks automatically.
- A hard crash leaves the lock behind as a safety guard so uncommitted work is never swept prematurely.

To recover locked lanes left behind by a crashed session or finished delegate tree:

1. Ask the session to run `manage_worktree prune` and read the skipped list. Locked delegate lanes report an owner-liveness verdict (`owner-live`, `owner-dead-looking`, or `owner-unverifiable`).
2. Confirm that any `owner-dead-looking` root is genuinely finished rather than an [idle-retired](daemon-idle-retirement.md) session you plan to resume.
3. For a direct delegate whose parent session is still open, use `manage_worktree unlock` (the delegate remains resumable and its uncommitted files stay intact). For an abandoned crashed session, unlock from the main checkout with `git worktree unlock <lane-path>`.
4. Run `manage_worktree prune` again to collect clean, merged, or unchanged lanes; inspect or remove dirty or unmerged lanes individually.

See [Concepts](concepts.md#workspaces-and-worktrees) and [Daily work](daily-work.md#review-before-accepting) for reviewing worktree deliverables before accepting changes.
