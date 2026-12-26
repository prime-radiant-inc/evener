---
name: using-worktrees
description: Use when creating or retiring git worktrees, isolating parallel writers, or merging a branch locally.
user-invocable: false
---
# Using worktrees

- Use `manage_worktree` for isolated or parallel work in a local Git checkout (outside Git, run colliding writers sequentially).
- `manage_worktree` has no merge operation: run `exit` to return to the main checkout, fetch only the target ref (`--no-tags`), confirm neither branch moved and no uncommitted edits collide, and merge with `git merge --no-ff --no-edit`.
- Retire each worktree you created once no further work or follow-up needs it and everything worth keeping is committed; the merge can come later if the branch stays. Confirm no dirty or live work remains, run `exit`, then `remove` (add `delete_branch=true` if its commits are already upstream; otherwise the branch stays, and `sweep` deletes it once it merges). `sweep` covers every managed worktree in the project that has no unmerged work and refuses `name`, `id`, and `path`, which each pick one lane. Ignored files go with the folder.
- Once a subagent needs no more follow-up, `dispose` its worktree (this ends the subagent), with `keep_branch=true` when its commits are unmerged. Use `force=true` only after verifying upstream commits or explicit discard consent, and keep `force_dirty=false`.
