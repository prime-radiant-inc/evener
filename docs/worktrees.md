# Worktrees

Worktrees let an agent edit on its own branch in its own checkout, so your current checkout and other agents' edits stay separate. Use one for risky changes, or when several agents write to the same repository at once.

## Work in a worktree

In a session inside a Git repository, ask for one:

```text
Create a worktree called parser-rename, do the rename there, run the tests,
and commit. Tell me the path and branch.
```

The agent uses its `manage_worktree` tool to create a branch and checkout and move into it. File, search and shell tools then work there. When it's done, review from your main checkout:

```bash
git worktree list
git log parser-rename
git diff main...parser-rename
```

Replace `main` with the branch you started from. Merge when you're satisfied, then ask the agent to remove the worktree and delete its branch.

Worktrees live under Evener's session state directory, outside your project, so they don't show in `git status` and `git clean` doesn't touch them.

A worktree separates checkouts. It does not stop writes elsewhere: with **Full access**, tools can still reach your main checkout and other worktrees. Use a [sandbox](sandboxing.md) to enforce a boundary.

## Parallel delegates

Ask for delegates to work in isolation (`isolation: "worktree"`) and each gets its own worktree for its whole life:

- Its active sandbox, if any, moves to that worktree. With **Full access**, it can still reach other checkouts.
- A `name` such as `parser-rename` becomes the branch name. A name that collides with an existing branch fails.
- Each result reports the path, branch, commits ahead and whether there are uncommitted changes. Review and merge from your main checkout.
- A delegate in a worktree cannot create or switch worktrees. One that has delegates of its own can only `dispose` of theirs.

## Cleanup

When the session that owns a delegate closes, what happens depends on the worktree:

| State | Result |
| --- | --- |
| No commits and no uncommitted files | Removed |
| Commits already merged into the base branch | Worktree removed and branch deleted; the commits remain on the target |
| Unmerged, uncommitted files, or squash or rebase merged | Kept and unlocked |

Git ancestry can't prove that a multi-commit squash merge landed. Once you've checked, retire the worktree with `dispose` (`force: true`) or `remove`.

If you check out one of these branches after Evener stops tracking it and add commits, Evener treats it as yours and never removes it automatically.

## Recover a locked worktree

Evener locks a worktree with `git worktree lock` while a session or delegate is using it. Another session can't switch into or remove it, even with `force`. Leaving or closing a session releases its locks. A crash leaves them in place so uncommitted work isn't removed.

1. Ask the session to run `manage_worktree prune` and read what it skipped. Locked delegate worktrees are reported as `owner-live`, `owner-dead-looking` or `owner-unverifiable`.
2. Make sure an `owner-dead-looking` owner is really finished. An [idle-retired](internals/daemon-idle-retirement.md) session that you plan to resume can look that way.
3. If the delegate's parent session is still open, use `unlock`; the delegate stays resumable and its files stay. For a crashed session you're abandoning, run `git worktree unlock <path>` from your main checkout.
4. Run `prune` again. Inspect whatever it still keeps, one at a time.

## Operations

| Operation | What it does |
| --- | --- |
| `create` | Creates a branch and worktree, optionally from `base_ref`, and enters it |
| `switch` | Enters a managed worktree by `name`, or any worktree of this repository by `path` |
| `adopt` | Brings an eligible existing checkout under management; `switch` to enter it |
| `exit` | Returns to the previous checkout and leaves the worktree as it is |
| `list` | Lists managed worktrees with branch, lock owner, age, uncommitted state, commits ahead and merge status |
| `remove` | Removes one worktree. Refuses uncommitted changes unless `force_dirty: true`. With `delete_branch: true`, keeps an unmerged branch unless `force: true` |
| `prune` | Removes every worktree that is unlocked, idle, clean, and either untouched or merged, and says why it kept the rest |
| `unlock` | Releases a delegate's lock so the parent can switch in and recover its work |
| `dispose` | Retires a finished delegate's worktree by delegate ID (`dlg_…`): unlocks, removes it, deletes its branch |
