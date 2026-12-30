# Worktree reference

Where managed worktrees live, what each `manage_worktree` operation refuses, when they are removed automatically, and how to recover a locked one. [Worktrees](https://evener.org/docs/worktrees.html) is the short guide for people. The `using-worktrees` skill covers merging.

## Where they live

By default, managed worktrees sit under Evener's state directory, outside the project. They do not show in `git status`, and `git clean` does not touch them.

The `worktree_dir` setting puts new ones somewhere else. A relative value such as `.evener/worktrees`, or an absolute path into the main checkout, puts them inside it, where all sessions on the project share the directory:

- They stay out of `git status`, because Evener keeps a `.gitignore` of its own in that directory.
- `git clean -ffdx` in the main checkout deletes all of them, with the uncommitted work of every session and delegate in them.
- `git clean -fdx` deletes the `.gitignore`, and then a plain `git clean -ffd` deletes the worktrees too.
- Exclude the directory to clean such a checkout safely: `git clean -fdx -e .evener/worktrees`. `git worktree list` shows whether any worktree is inside the checkout.

A worktree separates checkouts and does not restrict writes: with full access, tools can still reach the main checkout and other worktrees. Only a sandbox enforces that boundary, and the choice of sandbox is the user's.

## Link a file for review

Give the path from the session's current directory. Include the
branch or commit if the reader needs a particular version. Keep
the checkout available until the reader finishes.

- In prose, use a path such as `docs/skills.md`. In inline code,
  a filename such as `README.md` also works. Append `:42` or
  `:42:5` for the reader. The link opens the file.
- For a name without an extension or with spaces, write an
  explicit Markdown link such as `[build rules](./Makefile)` or
  `[notes](docs/first%20pass.md)`. In plain text, `%20` stays
  part of the name.
- A relative link follows the session to a new checkout. An
  absolute path to the old one can stop working. For a delegate's
  file, open the delegate conversation or bring the work into
  the parent's checkout before linking it there.

## Operations

| Operation | Arguments | Behavior |
| --- | --- | --- |
| `create` | `name` (also the branch), `base_ref` | Creates a branch and worktree and enters it. A name that collides with an existing branch fails. |
| `switch` | `name` or `path` | `name` enters a managed worktree; `path` enters any worktree of this repository. |
| `adopt` | `path` | Brings an eligible existing checkout under management. `switch` to enter it. |
| `exit` | | Returns to the previous checkout and leaves the worktree as it is. |
| `list` | `limit` (1 to 15), `offset` | Branch, lock owner, age, uncommitted state, commits ahead, merge status. Follow `next_offset` for more. |
| `remove` | `name`, `delete_branch`, `force`, `force_dirty` | Refuses uncommitted changes unless `force_dirty`, and commits on a detached `HEAD` that no branch holds unless `force`. With `delete_branch`, keeps an unmerged branch unless `force`. |
| `sweep` | `orphaned_delegate_days` | Removes every managed worktree in this project that is unlocked, idle, clean, and either untouched or merged, and says why it kept the rest. Refuses `name`, `id`, and `path`; to clear one lane, use `remove` with `name` and `delete_branch=true`. |
| `unlock` | `id` (`dlg_...`) | Releases your own delegate's lock. The delegate stays resumable and its files stay. |
| `dispose` | `id`, `force`, `force_dirty`, `keep_branch` | Permanently ends a finished delegate and removes its worktree. Deletes the branch, refusing unmerged commits unless `force`; with `keep_branch`, keeps it, merged or not. Refuses uncommitted changes unless `force_dirty`. |

`force` discards unmerged commits and `force_dirty` discards uncommitted changes, so both need the user's consent or proof that the work landed. Neither overrides a lock, or removes a worktree that has another worktree inside it: remove the inner one first.

If the directory that holds the worktrees is missing, for example because the disk behind an absolute `worktree_dir` is not mounted, they count as out of reach and not as deleted: `create`, `remove` and `dispose` refuse, and `sweep` skips them. Mount the disk. `force_dirty` gives up whatever they hold. A directory inside the main checkout is never out of reach: when it is missing, as after `git clean -ffdx`, its worktrees are deleted, and `remove`, `dispose` and `sweep` clear the records of them.

## Delegate worktrees

`isolation: "worktree"` gives a delegate its own worktree for its whole life. An active sandbox moves to that worktree. A delegate in a worktree cannot create or switch worktrees; one with delegates of its own can only `dispose` of theirs. Each result reports the path, branch, commits ahead, whether there are uncommitted changes, and whether the worktree is unchanged (no new commits or uncommitted changes). Disposal still deletes ignored files.

## When the owning session closes

| Worktree state | Result |
| --- | --- |
| No commits and no uncommitted files | Removed |
| Commits already merged into the base branch | Worktree removed and branch deleted |
| Unmerged commits or uncommitted files | Kept and unlocked |
| Squash or rebase merged | Kept and unlocked, because Git ancestry cannot prove it landed |

After checking that squash or rebase merged work is on the target, use `dispose` with `force: true`, or `remove`. A branch that the user checks out and commits to after Evener stops tracking it is theirs, and Evener does not remove it automatically.

## Locked worktrees

A session or delegate holds a `git worktree lock` while it uses a worktree. Leaving or closing the session releases its locks. A crash leaves them, so uncommitted work is not removed.

To clear one lane, remove that lane alone with `remove` and its `name`. The lane of a worktree-isolated delegate (`isolation: "worktree"`) that this session owns clears with `dispose` and the delegate's `id`: `remove` refuses it while the delegate stays resumable, and `unlock` releases the lock and keeps the delegate resumable. A shared-workspace delegate has no lane of its own and `dispose` refuses its `id`: remove the lane it worked in by `name`, and pass `force` when `remove` reports that delegate as retained and idle; that retires the delegate. With `delete_branch` set, that `force` also deletes a branch that still holds unmerged commits, so keep `delete_branch` off unless those commits landed or the user chose to discard them. For a lane that a crashed session left locked and the user is abandoning, run `git worktree unlock <path>` from the main checkout, then remove it by name.

To clean up many lanes left locked by a crashed session at once, use `sweep`, which removes every managed worktree in this project that has no unmerged work and reports each one it kept:

1. Run `sweep` and read what it skipped. A locked delegate worktree is reported as `owner-live`, `owner-dead-looking`, or `owner-unverifiable`.
2. Confirm that an `owner-dead-looking` owner is finished. An idle-retired session that the user plans to resume can look the same.
3. Release each finished owner's locks, as described above.
4. Run `sweep` again and look at anything it still keeps one at a time.

`orphaned_delegate_days` also releases locks on delegate worktrees whose parent session is gone, has disposed them, or has been inactive that long with no live process. It is off by default. Use it only when the user asks.
