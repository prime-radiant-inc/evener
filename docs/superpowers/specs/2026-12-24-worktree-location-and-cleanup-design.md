# Worktree location and agent-led cleanup

## Why

Managed worktrees fill the disk and share a directory tree with session logs.
Most of what stays behind is there because nobody was asked to remove it:
sessions are told to keep a worktree until its commits land upstream, subagents
are told to leave theirs alone, and `dispose` deletes the branch along with the
folder, so a parent has no way to keep unmerged work and drop the checkout.

The agent that did the work knows what matters. Evener gives it the tools and
the instruction; evener's own code only acts on facts git can report.

## Goals

- Agents clean up after themselves, whatever language or tools a project uses.
- New worktrees live in their own tree, away from session logs, at a location
  the user can change.
- Evener manages a worktree wherever it is, including existing ones.
- Scratch and temp files live under one per-user directory in the system temp
  directory, laid out the same for sandboxed and unsandboxed sessions.

## Non-goals

- Evener code that guesses which files are rebuildable.
- A cleanup turn at session close. It costs a model call and slows closing.
- Moving existing worktrees.
- Cleaning up after a session that crashed or was killed, beyond what the
  current close and prune passes do.
- Symlinking dependency directories between worktrees.

## Approaches considered

| Approach | Outcome |
|---|---|
| Remove idle folders and recreate them on demand | Rejected: much of evener assumes a worktree's folder exists |
| Delete directories declared rebuildable | Rejected: code making a judgment call the agent is better placed to make |
| Agents clean up, with small tool support | Chosen by Jesse |

## Design

### 1. Ignored files do not count as work

"No changes" means no commits past the base and no modified, staged or
untracked files. Files git ignores do not count. This is what evener's
close-time cleanup already does (`CleanTree` runs `git status`, which leaves
ignored files out), and it is what Claude Code does.

The rule has a cost: notes in an ignored directory go when the folder goes. So
agents are told plainly that ignored files are disposable, and to commit or hand
over anything worth keeping.

### 2. Who cleans up, and when

- **A subagent, before it reports done:** commits what matters, stops processes
  it started, and deletes temp files, installs and build output it created. It
  names in its report any ignored file its parent should keep.
- **A parent, once it needs no more follow-up from a subagent:** disposes the
  worktree. Unmerged work keeps its branch.
- **A session, for worktrees it created:** removes each one once everything
  worth keeping is committed. It no longer waits for the merge.

`dispose` gains `keep_branch`. With it, evener removes the folder, keeps the
branch, and does not require the commits to be merged. Uncommitted changes still
refuse unless `force_dirty` is set. The result names the branch. `remove`
already keeps the branch unless told otherwise.

Dispose permanently ends a subagent: it cannot be messaged again. That is why
evener does not remove an unchanged worktree the moment a subagent finishes. A
parent often sends a reviewer a follow-up. Evener instead tells the parent, in
the finish result, that the worktree is unchanged and can be disposed. Unchanged
worktrees still go at session close, as they do today.

### 3. Prompt and tool text

- Replace "remove owned worktrees only after verifying tip commits upstream"
  with the rule in section 2. Deleting an unmerged branch still requires
  upstream verification.
- Extend the subagent line about reporting worktrees ready with its cleanup.
- Describe `isolation="worktree"` as being for subagents that write files.
  Evener does not block it for read-only roles; a reviewer may need its own
  checkout to run tests.

### 4. Location

The default becomes `<state root>/worktrees/<project id>/<name>`, which is
`~/.local/state/evener/worktrees/...` on a default install. A session launched
with a state directory outside the standard layout keeps its worktrees under that
directory, so an isolated run stays isolated.

A new `launch.toml` setting, `worktree_dir`, changes the root:

- An absolute path is used as `<worktree_dir>/<project id>/<name>`.
- A relative path, such as `.evener/worktrees`, is resolved against the main
  checkout and used as `<main checkout>/<worktree_dir>/<name>`.

For a relative path evener writes a `.gitignore` containing `*` in the worktree
directory. That file ignores itself and everything beside it, so evener never
edits the project's own `.gitignore`. Checked against git: the main checkout
stays clean, files inside the worktree still show up in its own status, and
`git clean -fdx` skips the worktree. `git clean -ffdx` deletes it. This is a
separate step and can be dropped from the first version.

### 5. Managing worktrees wherever they are

Evener's record for each worktree stays in session state, where it is now
(`<state dir>/worktrees/<project id>/.meta/<name>.json`), and gains a `path`
field. A worktree is evener's when a record's path matches an entry in git's
worktree list. Being under a particular directory stops being the test.

A record without a `path` means the worktree sits beside the records, where
evener created it. That one rule lets existing worktrees keep working with no
move and no migration. It can be removed when no such records remain.

This replaces the location test in list, switch, remove, prune, the close and
sweep passes, and resume, and the sibling-directory lookup in `metaDirForLane`.
Transcript search also recognizes worktrees by path (`stateWorktreeOwner`) and
must recognize the new location.

### 6. Scratch and temp directories

Everything temporary lives under one directory per user in the system temp
directory (`<tmp>` below: what `os.TempDir()` reports, `/tmp` on most Linux
hosts):

| Path | Mode | Contents | Deleted |
|---|---|---|---|
| `<tmp>/evener-<uid>/` | `0711` | the trees below | never |
| `<tmp>/evener-<uid>/scratch/<root session>/<session>/` | `0700` | the agent's working files and uploads (`$EVENER_SCRATCH_DIR`) | when the root session is archived or deleted |
| `<tmp>/evener-<uid>/tmp/<session>/` | `1777` | `$TMPDIR` | when the session ends |
| `<tmp>/evener-<uid>/disposable/<random>/` | `0700` | scratch for an environment with no session name, or whose named scratch is in use | when that environment ends |

The user cache fallback goes away, and an unusable temp directory is an error.

**`$TMPDIR` needs a base other users can reach.** On macOS the system temp
directory is private to the user and about 49 characters long, so a command that
drops privileges could not use it and socket paths would run out of room. Evener
already handles this by using `/tmp`, then `/var/tmp`, for `$TMPDIR`. That stays
as the fallback when the system temp directory is private: scratch goes in the
system temp directory, and the `tmp/` tree goes under `/tmp/evener-<uid>/`.
`EVENER_HOST_TEMP_BASES` still replaces that fallback list.

**Sandboxed and unsandboxed sessions work the same.** Both get both directories.
Today a sandboxed command's `$TMPDIR` is its scratch folder, so its temp files
last until archive.

**The temp path leaves out the root session.** Programs create Unix sockets under
`$TMPDIR`, and a socket path is limited to about 103 characters on macOS and 107
on Linux. `/tmp/evener-<uid>/tempdirs/<root>/<session>` is 71 characters with
today's ids; this path is 43. Session ids are unique, and temp directories are
deleted per session, so nothing needs the root there. Scratch keeps it because
archiving deletes a whole session tree.

**Caches move from scratch to temp.** When the sandbox blocks a tool's normal
cache, evener points that tool's cache variable at a session directory. Today
that directory is inside scratch, which outlives the session, so evener deletes
seven cache directories by name at each end. Two of the names exist only because
of this repository's own lint script. With caches under `$TMPDIR` they go when
the temp directory goes. They sit in `$TMPDIR/.evener-cache`, mode `0700`, which
evener creates before it opens the temp directory to other users, so nobody else
can plant a build cache there. `SessionCacheDirNames` and `PruneCaches` are
deleted. The list of variables to redirect (Go, npm, cargo) stays: the sandbox
has to know which ones to set.

**Safety.** The per-user directory has a predictable name in a shared directory,
so evener refuses it if it is a symlink or another user owns it. Another local
user could therefore block evener by creating it first; the error names the
path. The lock that marks a temp directory as in use sits beside it as
`tmp/<session>.lock`, outside the world-writable directory. The temp directory
is world-writable so a command that drops privileges can still use it; secrets
belong in scratch, as now.

**One session can hold several temp directories.** Two environments of a session
can be live at once, and a detached command can outlive the session. A temp
directory is therefore always created new, never reopened: if `tmp/<session>`
exists, the next one is `tmp/<session>-2`, and so on.

**An unsandboxed workspace may contain the temp directory**, as when evener runs
in `/tmp`. Refusing would cost those sessions their scratch for little benefit.

**A sandboxed session's directories stay outside its writable roots.** It skips a
base that would put either directory inside one of them, and uses the next: the
system temp directory, `/tmp`, then `/var/tmp`. If none serves, it does not
start. Moving a session to a workspace that contains its directories is refused.

**Detached commands** keep the temp directory they were given after the session
ends. The startup sweep removes leftovers with no live lock after 24 hours.

**Existing directories** are not read or migrated. A session resumed after the
upgrade starts with an empty scratch folder. Old directories are removed once by
hand, after the sessions using them have ended.

**No prompt line about scratch yet.** The first wording had no measurable effect
(cleared in 1 of 19 trials, against 0 of 18 without it), so the prompt says
nothing about it until a wording shows a gain in paired trials.

## Checking it

- Behavior tests: create, list, switch, resume, dispose and prune with the
  default location, a custom one, and a record with no `path`; a changed setting
  leaves earlier worktrees manageable; `keep_branch` keeps an unmerged branch
  and still refuses uncommitted changes.
- Behavior tests: sandboxed and unsandboxed sessions get the same layout; temp and
  caches go at session end while scratch stays; a foreign or symlinked per-user
  directory is refused; a detached command keeps its temp directory.
- Live-model evals for the prompt change: how often subagents clean up and
  parents dispose, before and after, and whether any work is lost.

## Documentation

Each PR updates the evergreen docs for the behavior it changes, in present tense:

- `docs/developing-evener/worktrees.md`: location, `worktree_dir`, records, who
  cleans up and when, `keep_branch`.
- `docs/developing-evener/environment.md`: `EVENER_SCRATCH_DIR`, `TMPDIR`,
  `EVENER_HOST_TEMP_BASES` and the cache variables.
- `docs/sandboxing.md` and `docs/internals/sandbox-internals.md`: temp and cache
  locations.
- `docs/product/subsystems.md` (S13 Worktrees and scratch) and any resolved case
  in `docs/product/friction.md`.
- Wherever `launch.toml` settings are documented.

The plan searches for every other mention of the old paths and rules.

## Left to the plan

- Whether the sandbox lets a session reach the new location.
- Order: scratch and temp layout, then worktree location, then `keep_branch` with
  the prompts.

## Size

About 400 to 600 lines of production code, plus tests, in three PRs.
