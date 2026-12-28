# Worktrees

A Git worktree is a second checkout of your repository on its own branch. Have an agent work in one when a change is risky, or when several agents edit the same repository at once.

## Work in a worktree

In a session inside a Git repository, ask for one:

```text
Create a worktree called parser-rename, do the rename there, run the tests,
and commit. Tell me the path and branch.
```

The agent creates the branch and checkout and works there. Review it from your main checkout, replacing `main` with the branch you started from:

```bash
git worktree list
git log parser-rename
git diff main...parser-rename
```

To [inspect a file](daily-work.md#inspect-and-download-a-file) before
cleanup, ask the agent to stay in the worktree and link the file
in its reply. After a switch, the same relative path can lead to
another checkout. Use the branch or commit to review a particular
revision.

Evener asks the agent to remove its worktree once the work is
committed and nobody needs the checkout. It can keep the branch
for you to merge later. After merging, ask Evener to delete the
branch.

Worktrees live outside your project folder by default, so they don't show in `git status` and `git clean` doesn't touch them. If you set `worktree_dir` to a folder inside your project, they still stay out of `git status`, but `git clean -ffdx` deletes them along with any uncommitted work in them.

A worktree separates checkouts. It doesn't stop writes elsewhere: with **Full access**, tools can still reach your main checkout and other worktrees. A [sandbox](sandboxing.md) enforces that boundary.

## Parallel delegates

To run several [delegates](concepts.md#delegates-jobs-and-watches) without collisions, ask for each to work in its own worktree:

> Have two delegates fix these two bugs, each in an isolated worktree. Don't merge; report their branches.

Each result reports its path, branch, commits ahead and whether anything is uncommitted. Review and merge the branches yourself, or ask the agent to. Once the agent needs no more from a delegate, it removes that delegate's worktree; unmerged commits stay on the branch.

## What gets cleaned up

Agents are asked to clean up as they go. Files Git ignores are treated as disposable and go with a worktree.

When the session that owns a delegate closes, Evener removes that delegate's worktree if it has nothing in it or its commits are already merged. It keeps anything unmerged or uncommitted.

It also keeps squash-merged and rebase-merged work, because Git can't prove it landed. Check that it did, then ask Evener to discard those worktrees. Discarding throws away unmerged commits, so check first.

## A locked worktree

Evener locks a worktree while a session is using it. A crash leaves the lock in place so uncommitted work isn't removed. Ask Evener:

> Which worktrees are locked, and is each owner still alive? Don't remove anything yet.

A session that went idle can look dead. If you still plan to resume it, leave its lock. Once you're sure the owner is finished, ask Evener to unlock it, or run `git worktree unlock <path>` yourself.

For the operations and cleanup rules, see the [worktree reference](../internal/bundled/skills/operating-evener/references/worktrees.md).
