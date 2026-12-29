# Sandbox internals

How the session sandbox is designed and built: threat model, mechanisms, known residuals and the reasoning behind them. [Sandboxing](../sandboxing.md) describes the behavior for users.

## How confinement works

`--sandbox <mode>` confines a session's file access, spawned processes, and
(optionally) network egress to a policy chosen once at session start. It is
**off by default**: an unsandboxed session keeps ordinary user access. A
sandboxed session's boundary is enforced by two cooperating layers: an
in-process, race-safe layer for the file tools (`read_file`, `write_file`,
`edit_file`, `apply_patch`, `glob`, `grep`, `list_dir`) and a kernel layer
(bubblewrap on Linux) for every spawned process (shell jobs, `rg`, stdio MCP
servers, hook commands) and its descendants. The kernel layer is bubblewrap on
Linux and Seatbelt (`sandbox-exec`) on macOS (see [macOS notes](#macos-notes)).

The policy is fixed for the life of the session. Nothing the model does mid-session
can relax it: the mode, the network decision, and the denylist are set from the
command line (or a resumed session's persisted config), never from a tool call.
When the host's global `launch.toml` sets a non-off `sandbox` mode, it also acts
as a hub floor: a per-launch choice (`launchOverrides.sandbox` in the
client protocol) cannot weaken it; only equal or tighter modes are accepted.

Sandboxing is opt-in on purpose. The default stays off so existing workflows are
unchanged; turn it on when you want a session's blast radius contained.

With sandbox off, built-in file writes, edits, patches, and the shell's `cwd`
may target paths outside the session working directory. Relative paths still
resolve against that working directory, and an omitted `cwd` defaults to it.
Operating-system permissions and user instructions still apply. Explicit
sandbox policies retain their boundaries, and allocated session scratch keeps
its separate access contract.

### Implicit delegate safety floor

There is one deliberate delegate safety floor: a delegate whose structured tool
scope contains no workspace-mutation tool (`write_file`, `edit_file`,
`apply_patch`, or `manage_worktree`) receives a private `read-only` sandbox even
when its parent session is off. This covers roles such as exploration and review
whose shell is intended for inspection; the kernel wrapper confines that shell
and every descendant, while the delegate's own scratch and temp directories remain writable.
A parent already running `restricted` keeps that narrower read scope and applies
the same write block without widening reads. A role with an explicit mutation
tool follows the normal delegate floor.

On a host where no backend can enforce that box (an ordinary unprivileged Linux
container without usable bubblewrap), the derived scope **degrades rather than
refusing the spawn**. The delegate runs with no kernel wrapper; its file tools
keep the identical write boundary (every `write_file`/`edit_file` outside its own
scratch and temp directories is denied) and mask the same credential denylist, and its shell is
unconfined. That keeps the capability instead of deleting it: coupling the scope
to an OS sandbox made every `explorer` delegate fail outright on such a host, and
the model usually abandoned delegation rather than retrying.

It is not a pure superset of the advisory scope this floor replaced. Routing the
file tools through the enforcement layer also means they refuse to traverse a
**symlinked directory**, which an unsandboxed delegate could. This is the same refusal
every enforced mode makes, now paid by a delegate that previously had no sandbox
at all. A workspace whose ROOT is reached through a symlink is unaffected: reads
anchor at the worktree, which tolerates a symlinked ancestor. Everything here is
disclosed in both directions: the delegate's own workspace section says which
half is enforced, which half is on its honour, and what its file tools will not
traverse, and the spawn result the parent reads carries the same warning.

An explicit delegate `sandbox` argument does **not** bypass the structured
read-only floor, and does **not** get the degrade either: a caller that states
the contract is refused rather than silently given a weaker box. `read-only` is
accepted when it is also compatible with the parent's boundary, while `off`,
`workspace-write`, and ordinary `restricted` are rejected because they permit
persistent workspace writes. A net-only request is applied to the mandatory
write-blocked policy and may only preserve or tighten the parent's network
boundary. The same structured scope and sandbox policy are revalidated before
a stable delegate is restored, and a write-blocked delegate cannot relax that
inherited floor for its own descendants.

## Threat model

The sandbox defends against the sandboxed session itself: a model, or anything
it runs, that misbehaves or runs amok. Only sandboxed sessions are treated as
even potentially hostile. Other local processes running as you are trusted:
they could read `~/.ssh` directly anyway, so the sandbox does not try to stop
them, and it does not treat a change they make to your files mid-session (a
directory renamed, a symlink retargeted, a mount moved) as an attack.

That bounds what the checks below defend. A sandboxed session cannot rearrange
your home or Evener's config directory, because they are read-only or masked
for it, so the re-checks at each open and spawn exist to keep the grants
correct (a carve-out that moved stops being granted; one restored is granted
again), not to win a race against another local process. A finding that needs
an outside process to rearrange those directories at the right moment is out
of scope.

The policy itself depends only on what the user chose:

- Every root is recorded by its canonical path when the policy is built (a root
  that does not exist yet by its longest existing prefix resolved), and
  bubblewrap binds that recorded path and nothing at the configured spelling. A
  root named through a link (an extra root, a global git config file, a hook or MCP
  program) is reached by that link: the host's own where the sandbox shows it,
  otherwise the same link made in the sandbox, so masks and read-only surfaces
  apply at both spellings. In `restricted`, a command is refused while such a link
  inside a writable root leads somewhere other than the recorded path. Before each command, Evener opens every
  chosen writable root and the session's scratch and temp with no symlink
  anywhere in the path, and refuses the command with a sandbox refusal if one is
  now a link. The Seatbelt profile names each of them by its recorded path, so a
  link put there later grants nothing where it leads. On macOS, git data kept
  elsewhere through a link, such as `.git/objects`, is granted where that link
  led when the policy was built. A derived policy keeps the places its parent recorded, and
  gets no other such place outside the parent's worktree root.
- The **protected names** of a command are every path that must not change under
  a writable root: each mask, each protected git surface, the per-user temp
  directory `<base>/evener-<uid>` of every temp base inside a writable root,
  and, in `restricted`, each read root reached through a link whose recorded
  place lies inside a writable root. A read root inside a writable root by its
  own path stays writable. Before each command Evener walks each protected name
  down from its writable root without following links, and refuses the command
  if a link sits anywhere on that walk. Links git reads the repository through
  are the exception: see the next two items.
- When the worktree root's `.git` is a link to a directory, the policy records
  the link's target as written and the canonical git dir. The config and hooks
  in that git dir are protected by canonical path, as for a real `.git`, and so
  are the directories above them. The file tools, and commands on macOS, cannot
  change the link. On both systems, before each command, Evener checks that
  `.git` is still a link with the recorded target and still leads to the
  recorded git dir with no link on that canonical path. Otherwise the command is
  refused, with the link and its recorded target in the refusal, and commands
  run again once the identical link is back. No grant or mount goes through the
  link.
- A linked `.git` pointer file, git config or included file is recorded the same
  way, with every link on the way to it. On macOS sessions start with them:
  commands and file tools cannot change a link, the file it leads to or the
  directories above either, also where that file lies in an extra writable root,
  and each command and derived policy needs the recorded link, as for `.git`. A
  policy whose commands write nothing derives others without that check. A link to
  a folder is held itself; files beneath it that git does not read stay writable,
  except that the folder a `.git/hooks` link leads to stays protected whole. A
  command checks the ones in its own git dir, not those in other linked worktrees'
  entries, which the profile denies by one rule, plus one for each file they lead
  to and each other link on the way. The file tools write none of those files, on both systems. Bubblewrap cannot mount on a link,
  so a command could replace it: on Linux a writable session is refused, and the
  refusal names the link, where it leads and what to do. Any other protected name
  that is a link, such as `.git/hooks`, refuses the command on both systems.
- On Linux, each directory strictly between the outermost writable root that
  holds a protected name and that name is a mountpoint covered by that root's
  own bind, and so is a writable root inside another. The read-only binds and
  masks go on top. The kernel refuses to rename or remove a mountpoint
  (`EBUSY`), so protected names keep their place, while files still move freely
  across those directories.
- On Linux, bubblewrap holds each command before it runs until Evener has
  checked the finished sandbox through the sandbox's own root. Before the spawn,
  Evener looks up the source of every bind and cache overlay without following
  links: each writable root, read root and cache root at the path recorded when
  the policy was built, where bubblewrap mounts it from. A source that is now a
  link refuses the command. Each bind that no later one covers must then show
  what Evener found (same device and inode), reached without following a link,
  as the root of its own mount, and read-only where the bind is read-only. Cache
  overlays are checked by that look. Every mask must be a mount at its path:
  `/dev/null` for a file, a tmpfs for a directory. A sandbox that fails the
  check is stopped, with bubblewrap's whole process group, before the command
  runs, and the command is refused with a sandbox refusal; the next command gets
  a new sandbox and a new check. A spawn whose context ends while its sandbox is
  still being set up is stopped the same way, and a host that does not let
  Evener inspect a sandbox's processes refuses sandboxed commands. Commands,
  hooks and stdio MCP servers all start this way. Sandboxes running at the same
  time together reach no more than the union of their grants.
- The file tools record the canonical path of each root when the policy is
  built, and open that recorded path with no symlink anywhere in it, so a root
  later replaced by a link, or a missing root later created as one, is refused.
  Masked and protected paths are judged against the path as requested, the same
  path below the root's recorded location, and the path the kernel reports for
  the opened file. Where the kernel reports none, macOS refuses and Linux goes by
  the first two.
  A listing, glob or grep judges each entry by its place below the folder the
  walk starts from, and a stat by its place in its parent folder, using the path
  the kernel reports for that folder. Where the kernel reports none, macOS
  refuses the walk or stat and Linux works the path out from the root's recorded
  location. A stat on macOS also judges the path reported for the entry itself.
  The plugin and skills carve-outs keep their follow-and-validate check.
- Only the roots the user chose are bound writable. The worktree registry that
  `manage_worktree` edits is writable under `ControlPolicy`, the policy Evener's
  own worktree operations run with, and so is the directory of a worktree being
  created outside the main checkout. On bubblewrap every other command sees the
  registry read-only (see [Other worktrees' entries](#other-worktrees-entries)). Lane lock
  claims, releases, restores and transfers open the lane's registry entry with no
  symlink at the registry or the entry and edit the lock through that descriptor;
  under a control policy the entry must belong to the policy's own common dir.
- A git dir or common dir outside the worktree is granted only when it proves it
  belongs to this worktree (see [Git config and hooks are
  read-only](#git-config-and-hooks-are-read-only)). One that does not is never
  bound writable, has no git surface created in it, and adds no registry to a
  control policy.
- A policy derived from an existing session (a worktree switch, a delegate's
  lane or own box, a restore) stays in the root session's repository and
  workspace (see [Subagents and worktrees](#subagents-and-worktrees)).
- A writable root that contains the session's state dir, Evener's state root or
  the hub state root refuses the session at start. Each is judged by where it
  lands, existing yet or not, and by the place of every link on the way to it, so
  Evener's own state stays out of every writable root. Choosing a narrower
  workspace, or turning the sandbox off for that session, restores operation.
- When the repository's worktree root is such a root, as with a repository at
  `~/.git`, a writable session's worktree root is the folder it started in instead,
  and the check above judges that folder. In `workspace-write` a main checkout's
  git dir stays granted under its usual protections, so commits of files under the
  folder work, while the repository's other files are read-only, also where Linux
  commands otherwise see a private `/tmp` or `/dev/shm`. In `restricted`,
  and for a linked worktree or submodule, the folder is treated as non-Git:
  `restricted` would hide the repository's other files, which git would record as
  deleted. The startup line names the writable folder. `manage_worktree` cannot
  create worktrees there, since that needs the main checkout writable. The session
  is refused as before when the folder is in the repository's git dir, or holds that
  git dir or a link on the way to it. So is one in a folder treated as non-Git that
  holds a file the repository's config includes, and a `workspace-write` one when the
  repository's root is `/tmp` itself, whose other files Linux commands cannot see.

## Independently confined memory

The five [memory tools](../tools/memory.md) use separate confined roots under the
owning host's state root, not a workspace policy with its permissions widened.
Their `personal`/`project` scope and relative paths cannot select arbitrary host
roots or another project. Shared confinement rejects escapes and symlink
indirection even when the session's workspace sandbox is off.

A root session's read-only role can write its authorized memory without
workspace writes. A delegate only reads and searches memory, whatever its role;
see [memory](../memory.md). Memory permissions do not grant shell or
network access. Fresh and restored delegates retain their parent's effective
memory tool/scope ceilings. Memory
tool names do not count as workspace-mutation tools for the delegate safety
floor described above.

`--disable-memory` removes the native capability, automatic guidance and index
I/O for that session, persistently through resume and compaction. It is not a
general filesystem ban: an unrestricted shell or file tool keeps whatever
access it already had. Stored files and earlier conversation remain. See
[memory](../memory.md) for what memory is and what it is not.

## Flags

| Flag | Values | Default | Meaning |
|---|---|---|---|
| `--sandbox` | `off`, `read-only`, `workspace-write`, `restricted` | `off` | The enforcement mode. |
| `--sandbox-net` | `on`, `off` | `on` | Network egress for the tool plane. Only applies with a non-off mode. |

Both flags are available on `evener` and `evener serve`. `--sandbox-net` is meaningful
only when a non-off `--sandbox` mode is set; with `--sandbox off` it is ignored.

When a session starts sandboxed, Evener prints one line to stderr stating exactly
what is enforced on this host: the backend, the mode, the network decision, that
credential/secret paths are masked, and how the language caches are served. For
example:

```
sandbox: bwrap enforcing restricted (network on, secrets masked, cache private)
sandbox: bwrap enforcing workspace-write (network on, secrets masked, cache shared-read/private-write)
```

This line is read from the *resolved* policy, so it never overstates. The `cache`
field is plain words for how the language caches (Go, npm, cargo) are served:
`shared-read/private-write` reads the real host caches but keeps writes in a
private overlay; `private` redirects the caches into a private cache directory in
the session's temp directory (the fallback when the host's bubblewrap lacks overlay support); `none`
when the mode never writes caches (read-only). A degraded resolution (e.g. overlay
unavailable → `private`) is reflected honestly in the line.

## What the session is told

The model gets the same facts in its system prompt's `<workspace>` block: the
sandbox mode and network decision, the writable roots, the masked-path count, the
scratch directory behind `$EVENER_SCRATCH_DIR` and the fact that `$TMPDIR` is a
separate writable directory, the cache strategy, the resolved `GOCACHE` and
`GOMODCACHE`, the toolchain residuals on this page that apply to the mode, the
exit status of `git config --list`, and which of `go`, `node` and `rg` are on
PATH. An unsandboxed session gets the same block without the sandbox lines.

Each line comes from the resolved policy or is measured at session start in the
session's own environment. A check that can't run or times out reads `unprobed`.
No environment variable values that could be credentials are included.

## Modes

Every session, sandboxed, write-blocked or unsandboxed, gets the same two
directories: a private scratch directory (`EVENER_SCRATCH_DIR`) and a temp
directory (`TMPDIR`). [The environment reference](../developing-evener/environment.md)
says where they are, when each is deleted, and who can read them.

All sandboxed modes share a common floor: those two directories writable,
the secrets + pseudo-filesystem denylist (masked in both layers), git
config/hook protection, the environment floor, and no inherited Evener file
descriptors or sockets beyond stdio.

In a sandboxed session neither directory lies strictly inside a root the session
can write, judged like Evener's state dirs: by where it lands and by the place
of every link on the way. Allocation skips a temp base that would place a
directory there and uses the next; if none serves, the session does not start.
The kernel wrapper checks again whenever it is built, so moving a session to a
workspace that contains its directories is refused and the session stays where
it was. A workspace that is the session's own scratch, or lies inside any
scratch, is allowed. Removal also refuses to follow a symlink on the way to
either directory.

Linux bubblewrap also creates a fresh PID namespace with its own `/proc` and a
minimal `/dev`. macOS uses Seatbelt policies through `sandbox-exec`; it does not
create Linux PID or mount namespaces.

On Linux, bubblewrap gives spawned processes a private `/tmp`, so "anywhere" in
the table below means anywhere except the rest of the host `/tmp`. The private
`/tmp` exists because bubblewrap cannot stop a process connecting to a Unix socket
it can see, and the host `/tmp` holds tmux and ssh-agent sockets that would let a
sandboxed command act outside the box. Inside it the shell sees the cwd, its grants,
its own scratch and temp directories (writable), and, in the read-anywhere modes,
the rest of the repository when only a folder of it is writable, and the root
session's whole scratch tree, both read-only. That tree holds the parent's and
sibling delegates' scratch, which the file tools of those modes already read, so a
delegate handed a file from its parent's scratch can open it from the shell too. A
socket a sibling's daemon puts in its scratch is therefore connectable from the
shell. That reaches only what that sibling's own sandbox already allows. No other
session's temp directory is bound in. Outside `/tmp`, the read-anywhere modes see
the rest of the host read-only.

Named scratch remains across session ends and resumes. A root whose own scratch is
in an older tree (`<base>/evener-scratch-<root>`) keeps it there, while its new
delegates get theirs in the current layout, so the shell sees both trees read-only
where it sees one. The hub reconciles a root's
trees after archive or daemon exit and at startup, removing eligible released
scratch only when no daemon or lease still protects it. Shutdown cancellation
stops between bounded directory reads and before further removals; an incomplete
listing does not authorize deletion, and a later pass can retry unfinished work.
An individual filesystem call already in progress may still block until it returns.

| Mode | File-tool reads | File-tool writes | Spawned-process reads | Spawned-process writes | Network (`net=on`, macOS) |
|---|---|---|---|---|---|
| `off` (default) | anywhere | anywhere | anywhere | anywhere | unrestricted |
| `read-only` | anywhere minus the denylist | scratch + temp only | anywhere minus the denylist | scratch + temp only | all outbound (permissive) |
| `workspace-write` | anywhere minus the denylist | worktree + scratch + temp + contained caches | anywhere minus the denylist | worktree + scratch + temp + caches + git metadata (not config/hooks) | all outbound (permissive) |
| `restricted` | worktree + scratch + temp + Evener content (read-only) | worktree + scratch + temp | worktree + scratch + temp + system read roots + developer toolchain + Go toolchain + global git config files + hook/MCP paths + Evener content | worktree + scratch + temp + git metadata (not config/hooks) | TCP/UDP + mDNSResponder socket, AF_UNIX only under granted read roots |

- **`off`** applies no sandbox confinement.
- **`read-only`** cannot commit or write project files; only scratch and temp are
  writable. Use it for review, exploration, and analysis.
- **`workspace-write`** grants writes to the worktree, scratch, temp, and
  contained caches. This is the natural mode for coding work that must not touch
  anything outside the project.
- **`restricted`** is the tightest mode: the model's file tools can only browse and
  write inside the worktree, plus read Evener's own content (installed plugins and
  your skills directory, below). Spawned processes additionally get read-only access to
  the system roots a process needs to run: `/usr`, `/bin`, `/sbin`, `/lib`,
  `/lib64`, `/etc`, `/opt`, `/nix/store`, on macOS the developer-toolchain
  directories below, and the Go toolchain the `go` on `PATH` runs from. They do
  not get
  `/proc`. The distinction is deliberate: the file tools expose what the *model*
  may browse; the kernel layer grants what a *process* needs to execute.

  On macOS the developer-toolchain directories are part of that set, **read-only**.
  They are the active developer directory reported by
  `xcode-select -p` (widened to its enclosing application bundle, typically
  `/Applications/Xcode.app`), plus `/Library/Developer/CommandLineTools`. Without
  them restricted mode could not run `git` at all: `/usr/bin/git` is an `xcrun`
  shim that execs the real binary out of one of those directories, and neither
  sits under the system roots above. A directory that is absent simply
  contributes nothing; a session never fails to start over one. The grant reaches
  the spawned layer only (the model's file tools cannot browse the toolchain),
  it adds nothing to any write surface, and the denylist still wins over it.

  The Go toolchain is part of that set too, **read-only**: the GOROOT of the
  `go` a spawned command runs, the directory it execs its compile and vet
  tools from. A toolchain under `/usr/local` or `/opt` already sits inside
  the system roots. One installed under your home directory (`~/.local/go`,
  `~/sdk/go1.x`) does not, and without the grant `restricted` mode could not
  run `go test` there at all. The probe resolves `go` where a spawned command
  does, on the login shell's `PATH` when the daemon was started outside one,
  and follows a link to the toolchain it ends in (Homebrew's, `~/.local/bin`).
  A directory counts as the toolchain only when it holds the toolchain's own
  tools, so a wrapper script named `go` elsewhere grants nothing beside itself.
  It runs nothing and follows no version manager's shim: the probe works before
  any sandbox exists, and `PATH` may name a program a project supplies.
  `PATH` often reaches `go` through a link, and the grant follows it to the
  toolchain the link ends in. A link inside an admitted directory (Homebrew's
  `/opt/homebrew/bin/go`, `/usr/local/go/bin/go`) runs as it does outside the
  sandbox. A link from a directory the sandbox does not admit, such as
  `~/.local/bin/go` or a Homebrew installation under the home directory, is not
  presented, and `go` then fails in `restricted` mode; putting the toolchain's
  own `bin` directory on `PATH` avoids it. The root passes through the same
  shared-tree guard as the developer-toolchain directories, the grant reaches
  the spawned layer only, and it adds nothing to any write surface. A toolchain
  kept inside a worktree of the session's repository is admitted with that
  worktree and with no other: a session in another worktree, however its policy
  was resolved (a delegate's lane, a switched worktree, a resumed session), gets
  no root for it, because the worktree it sits in is writable by the session
  working there. For the same reason a sandbox derived from a `restricted`
  session, such as a delegate's in a folder of its workspace, gets no root for a
  toolchain that session has none for. An exported `GOROOT` that reaches the admitted toolchain through
  a link (`GOROOT=$HOME/go-current`) is set to the toolchain's real path for the
  spawn, because the sandbox grants the toolchain only there and `go` would
  otherwise look for its tools under the link's path. Any other `GOROOT` stays as
  the user set it.

  The probed directories are treated as untrusted input, because `xcode-select -p`
  honours `$DEVELOPER_DIR`: each candidate passes through the **same shared-tree
  guard** the hook/MCP grant uses (["Never a shared, multi-tenant
  tree"](#hooks-and-mcp-under-a-sandbox)), so a directory at or above your home,
  the session's worktree, or a temp root, or fewer than two components deep, is
  refused. That is why a `$DEVELOPER_DIR` pointing at `/Users` cannot gut
  `restricted` mode: the denylist alone could not stop it, since it drops roots at
  or *beneath* a masked path and such a root sits above them.

  The toolchain grant alone was **necessary but not sufficient**. On a host with a
  global git config, `git` still died under `restricted` with
  `fatal: unable to access '<home>/.gitconfig': Operation not permitted`, because
  that config sits under `$HOME` and the mode grants no home read.

  **The user's global git config files are readable in `restricted`, read-only**.
  They are the two files `git-config(1)` names under FILES:
  `$XDG_CONFIG_HOME/git/config` (with `$HOME/.config` standing in for an unset
  `XDG_CONFIG_HOME`) and `~/.gitconfig`. Git reads both when both exist, so both
  are granted. With them, `git --version` and a full `git commit` succeed under
  `restricted` against the configuration the developer really has.

  `GIT_CONFIG_GLOBAL` and `GIT_CONFIG_SYSTEM` are followed, because they change
  which files git reads. When `GIT_CONFIG_GLOBAL` names an existing absolute
  file, git reads that file **instead of** both FILES, so the grant names it
  instead; a set-but-empty value replaces the FILES with nothing, so nothing is
  granted for it. `GIT_CONFIG_SYSTEM` is granted when it overrides the built-in
  `/etc/gitconfig` (the built-in already lies under the `/etc` system read root),
  unless `GIT_CONFIG_NOSYSTEM` turns the system config off. Both are subject to
  the same admission and denylist rules as the FILES.

  The grant is deliberately narrow, and what it does **not** change matters as
  much as what it does:

  - It is **file-exact**, and it adds no other read under the home directory. The
    two config FILES are granted, never `$HOME` and never the `~/.config` or
    `~/.config/git` directories. A file that does not exist contributes nothing and
    never fails session start; a path that names a directory is refused outright.
    File-exactness is enforced where the candidates are *probed* (a candidate is
    admitted only if it exists and is not a directory), not by the shared-tree
    guard, which admits directories by design because the toolchain and hook/MCP
    grants need it to. (This grant is not the only one that may name a path under
    your home directory: the [hook and MCP infrastructure
    grant](#hooks-and-mcp-under-a-sandbox) can too, deliberately: a plugin
    directory under `~/.claude` is the ordinary case. "Nothing else in `$HOME` is
    readable" would therefore be false; what is true is that *this* grant adds
    nothing else.)
  - It is **read-only**. Config and hook **write** protection is untouched: the
    global config cannot be written under `restricted`, `git config --global` and
    `git config --local` are still denied, and `.git/config` and `.git/hooks` are
    still write-denied. The anti-hook-planting argument below rests on config being
    unwritable, never on it being unreadable.
  - **The denylist still wins.** A `credential.helper` line in the global config
    becomes readable; the secret store it points at does not. `~/.git-credentials`
    stays masked, alongside `~/.ssh`, `~/.aws`, `~/.gnupg` and the rest.
  - The candidates pass through the **same shared-tree guard** as the toolchain
    directories, so a configured path at or above your home, the worktree, or a
    temp root is refused rather than granted.
  - **Environment overrides are followed, not ignored.** An empty, relative or
    nonexistent `GIT_CONFIG_GLOBAL`/`GIT_CONFIG_SYSTEM` contributes no grant:
    git resolves a relative value against its working directory, which is not a
    stable file to grant, and an empty or missing one names no config git reads.
    An override naming `/dev/null` contributes no grant either: every sandbox
    already provides `/dev/null`, and on Linux a read root there would be bound
    before `--dev` and shadowed.
    A value with a `..` component is refused too: after a symlink it resolves to
    a different object than the cleaned path the grant would carry.
  - It reaches the **spawned layer only**. The model's file tools stay confined to
    the worktree and cannot browse the config.

  Because the config becomes readable, settings in it now take effect inside the
  sandbox. For instance, `rerere.enabled=true` makes `git commit` create
  `<common>/rr-cache`. That is the intended behaviour: the mode runs the
  developer's git, not a blanked-out one.

  **Global Git excludes and attributes files need their own readable location.**
  `restricted` grants access to global Git configuration files, not automatically
  to files named by `core.excludesFile` or `core.attributesFile`. Those files must
  already lie under a readable root, such as the worktree or a system read root.
  If they do not, macOS/Seatbelt reports an access warning on commands that read
  them; Linux/bubblewrap hides the ungranted path, so Git silently omits the rules.

  The project's `.gitignore`, `.gitattributes`, and `.git/info/exclude` are
  unaffected. Move needed rules into the repository, or use `--sandbox off` only
  if you accept removing sandbox confinement. This is a known limitation, not a
  configuration mistake.

  **macOS Git uses the readable developer toolchain directly.** The environment
  floor inserts the active developer directory's `usr/bin` before the first
  system directory on `PATH` (`/usr/bin`, `/bin`, `/usr/sbin`, or `/sbin`), or
  appends it if none is present. This bypasses the `xcrun` shim without overriding
  a developer's preferred Git earlier on `PATH`.

  This adds no read or write grant. Evener inserts the directory only after it
  passes the shared-tree guard, is not masked, and is readable under the mode's
  existing spawned-process grants. It does not grant access to the per-user
  `xcrun` cache directory.

## The fail-closed floor

An explicitly requested sandbox mode is either fully enforced or refused.
There is no override flag that silently weakens that request. The
[implicit delegate safety floor](#implicit-delegate-safety-floor) is different:
when no OS backend is usable but file-tool confinement is available, it can
run with confined file tools and an unconfined shell. Both parent and delegate
receive a warning. The table below describes requested modes, not that fallback.

| Host capability | Modes that run | Otherwise |
|---|---|---|
| Linux with a working bubblewrap (unprivileged user namespaces usable) | all modes, `--sandbox-net` on or off | none |
| macOS with `/usr/bin/sandbox-exec` (present on every stock install) | all modes, `--sandbox-net` on or off | none |
| Linux without a usable bubblewrap, Windows, macOS without `sandbox-exec`, any other OS | `off` only | any non-off mode refuses to start |

On Linux, "bubblewrap usable" means more than the binary being present: Evener runs a
real unprivileged-user-namespace probe at startup, so a host that ships `bwrap` but
blocks unprivileged user namespaces (for example Ubuntu 24.04 with
`apparmor_restrict_unprivileged_userns=1`), or does not let Evener inspect the
probe's sandbox before its command runs, reports *not capable* and refuses a
sandboxed mode rather than half-enforcing it.

That probe can also end without an answer: it hits its time bound on a loaded
host, or the host cannot start it for lack of resources. Evener retries it once.
If it still has no answer, the session (fresh or resumed) starts with its sandbox
**unconfirmed**. The startup line reads
`sandbox: bwrap unconfirmed (check timed out); will recheck on first use`, and
nothing runs unconfirmed. Every spawn that needs the sandbox (the shell, `rg`,
hooks, stdio MCP servers) reruns the check first:

- **It passes.** The command runs confined, and every later command under the
  same probe runs without rechecking. A delegate's box comes from its parent
  session's own probe and settles that probe's check the same way.
- **It still has no answer.** Only that command is refused, with a retryable
  reason (`sandbox not yet confirmed: the host check timed out; retry the
  command`), and the next command checks again. The session recovers on its own
  once load drops. Spawns waiting on the check share one run of it, and a
  caller that is stopped stops waiting.
- **It answers no.** That command and every later one are refused, and the host
  is treated exactly as one that answered no at startup.

Two spawns get special handling. A `PreToolUse` hook that its sandbox refuses
to spawn, whether the check has not answered or answered no, refuses the tool
call it guards, so the call never proceeds without its guard. A stdio MCP server starts once, at session start, so its start keeps
rechecking within its connect time bound. If the check still has no answer
then, the server fails to start, like any server that cannot start, and is
absent for that session.

File tools are confined in process and keep working throughout. A delegate on
such a host keeps the sandbox modes on offer, and a derived read-only delegate
keeps its real read-only box, which waits for the same check. The weaker
fallback, confined file tools with an unconfined shell, is reserved for a host
that answered that it has no backend, and only for an unsandboxed parent: a
sandboxed parent's read-only delegate refuses rather than receive a shell wider
than the parent's own box.

On macOS the floor's check is whether `/usr/bin/sandbox-exec` exists, which
always answers, so a Mac never starts unconfirmed.

When the host cannot satisfy a requested mode, the refusal is a legible start-time
error naming the mode and the reason. The session never silently runs unconfined.
This holds on resume too: a session persisted with a sandbox mode re-resolves its
policy against the *current* host at resume time, so a host that can no longer
enforce the mode fails the resume closed instead of resuming unconfined. The
persisted mode is authoritative on resume (immutable across restart); the flag
governs only fresh sessions.

## The denylist: secrets and pseudo-filesystems

Every sandboxed mode masks a default set of paths in **both** layers, so neither a
file tool nor a spawned process can read them:

- **Credential directories and files** (resolved against `$HOME`): `~/.ssh`,
  `~/.aws`, `~/.config/gcloud`, `~/.netrc`, `~/.config/evener`, `~/.gnupg`,
  `~/.docker/config.json`, `~/.kube`, `~/.git-credentials`. When
  `$XDG_CONFIG_HOME` moves Evener's config root, `$XDG_CONFIG_HOME/evener` is
  masked as well, since hub configuration and credentials live wherever that root
  is; removing `~/.config/evener` from the denylist removes both, and removing the
  relocated root removes that one. `providers.toml` and `credentials.toml` stay
  masked either way (below). A masked path reached through a symlink is
  masked at its real location too, so neither spelling reads it.
- **Pseudo-filesystems and runtime sockets**: `/proc`, `/sys`, `/dev/fd`,
  `/dev/mem`, `/run/user`, and the well-known privileged daemon control sockets
  (`/run/docker.sock`, `/var/run/docker.sock`, `/run/podman/podman.sock`,
  `/run/containerd/containerd.sock`, `/run/dbus/system_bus_socket`).

**Evener's own credentials are masked wherever they live.** The packages that
write them name them through constants in
[`envvars/userdirs/credentials.go`](../../envvars/userdirs/credentials.go), and
the host probe collects `HostFacts.EvenerSecretPaths` from the same file for
every root the daemon resolves:

- Under each state root, `StateCredentialPaths`: the hub's `auth-token`,
  `browser-sessions.json`, `endpoint-fingerprint.key` and local socket `hub.sock`,
  provider OAuth records
  in `auth/`, daemon tokens and sockets in `run/` and MCP OAuth credentials in
  `mcp-oauth/`. A session covers its own root
  (`${XDG_STATE_HOME:-$HOME/.local/state}/evener`) and, when the hub spawned it,
  the hub's `hub_state_root`, which arrives as `EVENER_HUB_STATE_ROOT`.
- The MCP OAuth store roots in `EVENER_MCP_OAUTH_STORE_ROOT` and in the session's
  configuration (`<state-dir>/mcp-oauth` with `--state-dir`).
- `ProviderCredentialPaths`: `providers.toml` and `credentials.toml` as
  `EVENER_PROVIDERS_CONFIG` and `EVENER_CREDENTIALS_CONFIG` place them in the
  session's own environment, plus the private `retained-providers-*` copies the
  probe finds beside `providers.toml`.

A run directory of its own (`--run-dir`, `EVENER_RUN_DIR`) is masked whole too.
`Resolve` adds the whole list in one loop, in both layers, at each path as
named and where its symlinks lead. The rest of a state root, including managed
worktrees under `worktrees/` and `projects/`, stays subject to the session's normal
sandbox grants. A standalone CLI session builds its list from its own
environment, not from `hub.toml`.

On Linux, bubblewrap only masks paths that exist on disk at spawn time, so
Evener first creates the absent `auth/`, `run/` and `mcp-oauth/` directories and
the run directory with owner-only permissions, following a broken symlink to
where it leads. Then a later login does not create a directory readable inside
an already-running sandbox. Creation is best effort: a directory Evener cannot
create holds no credential, its path stays masked, and each spawn looks again.

`doctor_evener` reads state in the daemon process. Its default root is the
session's own. An explicit `state_dir` is resolved through its symlinks, and so
is each session file beneath it, including those of sibling buckets the command
would search. If the file tools could not read any one of those locations, the
call is refused with their denial.

Masking `/proc` is load-bearing: without it a `read_file("/proc/<evener-pid>/environ")`
would leak Evener's own environment, including the provider API key. On Linux, masking the
daemon sockets turns a `connect()` into `ECONNREFUSED`, so a session cannot drive a
container daemon straight to host root even with `--sandbox-net off` (a read-only
bind of `/` does not block a Unix-socket `connect()`, and `--unshare-net` does not
affect `AF_UNIX`). On macOS, `restricted` mode with networking on denies
`connect()` to masked sockets; `read-only` and `workspace-write` keep the
permissive outbound policy.

**One exception to "the mask wins", for the file tools: Evener's own content.**
Installed plugins (the plugin store's `cache` and `bundled` directories under
`~/.config/evener/plugins`) and your skills directory (`~/.config/evener/skills`)
sit inside the masked `~/.config/evener` by default. File tools and
spawned processes can read these directories even in `restricted` mode,
subject to the checks below. The read-only exception covers whole content
roots, including [retained revisions](plugin-store.md#account-for-disk-use)
and plugins the session did not select. The mask still protects credentials,
hub configuration, marketplace clones, and registry entries whose URLs
can carry tokens. [Publication and migration](plugin-store.md) keep Git
metadata out of new managed payloads and archive identifiable legacy
metadata without moving published directories.

These exceptions follow the config root, including an XDG relocation.
An `evener serve --plugin-root` override leaves the sandbox paths
alone. Check the session's access to the separate store. In
`workspace-write` and `read-only`, unmasked registry files and staging
can be readable even outside the workspace. An ordinary unsandboxed
session has no config mask.

At policy resolution, the probe samples the managed store's completed audit.
When it records clean content, both backends grant `cache` and `bundled`
without walking them at spawn. Publication is the authority for those roots.
File tools still refuse any `.git` component by name, in any letter case, and
Seatbelt keeps its path-free `.git` name rule. A managed root matches its
lexical, resolved, or recorded on-disk spelling, so an APFS case or Unicode
normalization does not restart the walk. All plugin-writing hubs and CLI
executables must be updated before migration. An unsupported writer or external
edit does not invalidate a clean marker automatically; existing policies do
not re-read it per command. Same-user edits to managed content are outside this
guarantee.

When the sampled state is absent or unverified, both backends keep the existing
walk. The user skills directory is always walked. For walked roots, bubblewrap
masks the `.git` entries it finds at any depth on each spawn. A carve-out it
cannot inspect fully (over 50,000 entries, or with a directory it cannot list)
stays masked for spawned processes. The
carve-out never writes and never touches the pseudo-filesystem floor. It is cut
only from Evener's own config mask, and a directory is left masked when it
contains a masked path or sits under another one (so your own denylist entries,
inside or above it, win, under any spelling of the same directory, letter case
included), when a write root overlaps it (it would not stay
read-only), or when it resolves anywhere but its own place under Evener's config
mask (a symlink into, or above, a masked directory). The file tools check that
resolution again when they open the directory, against the directory actually
opened, so one swapped for a symlink mid-session is refused, and one not
installed yet is held to where installing it would land. They also refuse a
carve-out that a mask has since been pointed into or above (say `~/.ssh` made a
link to the skills directory, or `~/.docker` to a directory inside it), on
every read, and read it again once the link is gone or the directory is
recreated in place; the backends re-check both at every spawn. In
`restricted`, whose namespace starts empty, bubblewrap recreates a carve-out's
symlinked spelling (a dotfile-managed `~/.config/evener`) as a link to the real
directory, and Seatbelt lets each link on that spelling be read as metadata (the
link, never its target), so the `base_directory` a skill advertises works in
the shell. With
`EVENER_NO_USER_SKILLS=1`, which loads no user skills, the skills directory stays
masked. The locations follow `$XDG_CONFIG_HOME` the way Evener does.

The shipped CLI and settings expose no denylist add/remove controls. Internal
sandbox policy supports additions and credential-path removals, but those fields
are not a user configuration surface. The pseudo-filesystem floor (`/proc`,
`/sys`, …) remains non-removable even through that internal policy.

## Git config and hooks are read-only

In the writable modes, git's object store works normally: objects, refs, the
index, logs, and packed-refs are writable, so `commit`, `add`, and `checkout`
succeed. `rr-cache` is writable too: it is git working state (recorded conflict
resolutions), it is what `git commit` creates for itself when `rerere.enabled=true`,
and it carries no directive git reads, so granting it costs nothing that config
and hook protection depends on. The packed-refs grant also covers the two fixed
sibling names git rewrites it through (`packed-refs.lock` and `packed-refs.new`,
renamed into place), so `git pack-refs` and the ref packing a commit triggers work
too. The worktree's own git dir, when it lies outside the worktree (a linked
worktree's, a submodule's, or the one a `.git` link leads to), is granted whole,
because git writes `index.lock`, `HEAD.lock` and `COMMIT_EDITMSG` directly in it.
The two backends reach a linked worktree's shared common dir differently: Seatbelt
names the granted entries, while bubblewrap (which grants by mounting, and cannot
express "may create exactly this filename in a read-only directory") binds that
shared common `.git` writable as a whole **directory** and re-binds the protected
surfaces read-only on top of it. Inside that shared common dir Linux therefore
also leaves the metadata nobody named (`HEAD`, `ORIG_HEAD`, `info`) writable,
where macOS denies it. `git gc` locks `gc.pid` there, so on macOS it works in a
linked worktree only when the main checkout is writable too. Everything below
stays denied on both.

But every git **config and hook** surface is read-only:

- `.git/config`, per-worktree config (`config.worktree`), submodule configs
  (`.git/modules/*/config`), any file one of them includes that a command could
  write, and `.git/hooks`.
- The redirect files are write-denied for the same reason: `commondir` in the
  git dirs the session works in (it names the common dir git reads config from,
  `core.hooksPath` included), and `gitdir` in the session's own linked worktree entry, the only
  kind of place git reads it.
- In a linked worktree, git's own writes land under
  `<main>/.git/worktrees/<id>/`; the main repo's `.git/config` is read-granted
  (git must read common config even from a linked worktree) but never writable.

The workspace's own `.git` also keeps its place, whether it is a directory or a
linked worktree's pointer file, and so does the linked worktree's git directory
under `<main>/.git/worktrees/<id>/`: a sandboxed command or file tool cannot
rename or remove them, nor their parent directories. When `.git` is a symlink,
both backends hold the git directory it resolves to and Seatbelt also holds the
link itself; bubblewrap cannot mount on one, so a linked pointer file refuses there.
What is inside stays writable as
described above, and other project directories and nested repositories move and
delete normally. So do other linked worktrees on macOS; under bubblewrap git
cannot move or remove them, and `manage_worktree` removes one from outside the
sandbox (see [Subagents and worktrees](#subagents-and-worktrees)). Seatbelt denies
the unlink on exactly those paths. Bubblewrap makes each one a mountpoint covered by
the writable root's own bind, and gives writable git metadata inside a writable root
no mount of its own, so git can still rename files within `.git` and between `.git`
and the worktree. The one exception is a linked worktree's own entry (see
[below](#other-worktrees-entries)).

Denying a surface that does not exist yet is what stops it being *planted*, and on
bubblewrap that denial is a mount, which needs the name to exist. So before each
command Evener creates every absent protected surface under a writable root with
inert content, beneath a descriptor opened with no symlink on the way, creating
missing parents the same way. `hooks` is an empty directory; `config`,
`config.worktree`, and include targets are empty files, which carry no
directive. `commondir` holds `.` in a git dir that is its own common dir and
`../..` in the session's own linked worktree entry (`<common>/worktrees/<id>`): an empty
`commondir` is fatal to git, and those are exactly what a git dir without the
file already means. A file surface is written under a temporary name and linked
into place, so a concurrent creator never sees a partial file.

Classification reads every `.git` pointer, config and include file through a
capped reader that refuses a FIFO, a device and an oversized file, so startup reads
only regular files of a bounded size. A link to one is followed, as git follows it:
a relative include starts from the folder that holds the link, and `~/` is the home
directory. A file read inside a writable root is protected by its spelling, where it
leads, and, for a config, any link between.

A git dir outside the worktree, whether a linked worktree's, a submodule's, or
one that a `.git` link leads to, is granted only when it proves it belongs to this
worktree:

- the `.git` pointer, or the link's target, taken as written and joined to the
  worktree root, reaches the git dir with no symlink on the way;
- the common dir holds `HEAD`, `objects` and `refs`;
- the git dir names this worktree: a linked worktree's `<gitdir>/gitdir` is this
  worktree's `.git`, also when that is a link to the pointer file, and the `core.worktree` (from `config.worktree`, else
  `config`) of a submodule or of a linked `.git`'s git dir is this worktree.

A git dir under both a `worktrees/` and a `.git/modules/` segment (a submodule
at `worktrees/foo`) is tried as both shapes, the narrower submodule first. A git
dir that fails every shape is not granted: the session still starts, nothing
outside the worktree is read- or write-granted for it, and the enforcement line
says so. For a moved linked worktree, `git worktree repair` restores the
back-pointer and the grant with it. Whether it also rewrites a `.git` pointer that
goes through a link, which git can follow, depends on the git version; where it
does not, the user writes `gitdir: <git dir>`
with the path `git rev-parse --absolute-git-dir` prints. The startup line and
the refusal to switch to such a worktree give that line. For a `.git` link, the
user points it directly at the git dir and runs `git config core.worktree
<worktree>` outside the sandbox. A git dir inside the worktree needs no proof,
however `.git` reaches it.

Protected Git configuration and default hook directories cannot be modified by
the sandboxed session, so `git config --local ...` fails. This does not protect
every custom hook location: an existing `core.hooksPath` pointing into a writable
root, such as a repository's `.githooks`, remains writable. Changes there can run
as hooks in a later unsandboxed Git invocation.

### Other worktrees' entries

Git keeps an entry for every linked worktree in the main repository's registry,
`<common>/worktrees/<id>`: its `HEAD`, index, lock, and the files that say where
its checkout and common dir are. In the writable modes on bubblewrap, a command
sees the whole registry read-only through one mount, with the session's own entry,
if it has one, bound writable on top, and that entry's config and pointer files
read-only on top of that. A command therefore changes git state only for the checkout
its session is in, and starting one costs the same however many worktrees the
repository has.

The file tools follow the same rule: `write_file`, `edit_file`, `apply_patch` and
Code Mode's file functions refuse to write, create, move or delete anything in a
registry that commands see read-only, except inside the session's own entry. The
refusal is the one for git config, so it raises no approval card.

In the session's own checkout, commits, rebases, branches, `git worktree list` and
`git gc` work. In another worktree, `git status`, `git log` and, where the folder
is writable, file edits work. These fail:

- Staging or committing in another worktree, and locking or unlocking it.
- `git worktree add`. It leaves no checkout and no entry, but the branch it created
  first stays.
- `git worktree remove`. Git deletes a writable checkout first, so the entry stays,
  marked prunable. `manage_worktree sweep`, or `git worktree prune` outside the sandbox,
  clears it.
- `git worktree move`. Git moves a writable folder first, so the entry still names the
  old place. `git worktree repair <new path>` outside the sandbox corrects it.
- `git branch -m` on a branch that another worktree has checked out. Git renames the
  branch first, so that worktree's `HEAD` still names the old one and `git status`
  there says there are no commits yet. The commits are safe under the new name.
  Outside the sandbox, `git branch -m <new> <old>` undoes the rename, or
  `git symbolic-ref HEAD refs/heads/<new>` in that worktree keeps it.
- `git reflog expire --all`. It expires every reflog but the `HEAD` ones of other
  worktrees, which stay as they were.
- `git submodule absorbgitdirs` in a linked worktree. The session's own entry is a
  separate mount, and git moves the submodule's git dir by a rename, which cannot
  cross mounts. The submodule keeps its git dir where it was and keeps working.

Evener's own worktree operations (`manage_worktree`, delegate worktrees, and the
locks a session takes and releases as it starts, resumes and closes) run their git
under `ControlPolicy`, where the registry is writable and the config files of each
entry that exists when a command starts are read-only. Bubblewrap mounts nothing for
an entry that is gone by then, so a removed worktree stays removed. A command in a
delegate's worktree commits there, because that entry is its session's own, and the
parent can merge the branch.

`git gc`, and the cleanup a commit starts by itself, first expires the reflogs of
every worktree, which needs a lock in every entry, and later prunes the entries of
worktrees gone for three months. Commands that see the registry read-only run with
both off (`gc.reflogExpire`, `gc.reflogExpireUnreachable` and
`gc.worktreePruneExpire` set to `never` through `GIT_CONFIG_COUNT`, after any
settings already there), so the rest of the cleanup works. Old reflog entries and
those worktree entries stay until the next `git gc` outside the sandbox.

A submodule costs a command a fixed number of mounts on Linux, one for each of its
git dir's place, `config`, `config.worktree`, `hooks` and `commondir`, and twice as
many profile parameters on macOS. Before the command, Evener opens the git dir once
to check those names and, on Linux, once more to record what the mounts must show.

Evener creates a missing registry, empty, before each command, since git removes
the directory with the last worktree. The registry is writable when the user names
it as a writable root, and so is an entry the user names. Each submodule's own
registry (`.git/modules/<name>/worktrees`) keeps per-entry protection when the
session is in the superproject: its entries' config files are read-only and the
rest is writable. On macOS the main registry works that way too.

## Cache isolation and writable-root exceptions

Evener isolates caches with overlays or session-private redirects, subject to
writable-root exceptions. Under the overlay strategy, npm and Cargo caches
already covered by a persistent write grant remain writable. Their changes can
affect later builds. Go caches receive stricter handling: locations that share
persistent write roots are redirected into the session cache,
`$TMPDIR/.evener-cache/`, as detailed below.

- `workspace-write` serves the language cache roots (`~/.cache` alongside a set
  `$XDG_CACHE_HOME`, `~/.npm` and `~/.cargo` alongside a set `$npm_config_cache`,
  an absolute `.npmrc` `cache=` (user, project, or a configured global file;
  a project value is served only where the directory already exists and never
  makes Evener create one), or
  `$CARGO_HOME`, the `pkg` directory of your first GOPATH entry and of Go's
  `$HOME/go` default, and a `GOMODCACHE` or `GOCACHE` you set elsewhere) as a
  **read-real, write-private overlay** where the
  host's bubblewrap supports it: builds read warm from the real cache, but writes
  land in a per-session tmpfs that is discarded at session end. The Go settings
  are the host's, resolved once at session start (see the GOPATH note below). A
  root at, above or inside the worktree, sharing storage with another
  persistent write root (an extra writable root or a linked worktree's git
  metadata inside it, or it inside one, by any spelling or link), at or above
  your home directory or a temp root, or one that is not a directory, is never
  overlaid, since the discarded upper layer would swallow writes there. Such a
  cache is left as it is: the granted root is writable, and other writes into
  it fail rather than vanish. The same holds for a cache holding the session's
  scratch or temp directory. A root that does not exist yet is created empty at session start
  (as the go command itself would) so it can be overlaid. Each spawn judges
  the roots again: one removed since is recreated, one that is not a directory
  (a file, a link to an unmounted drive) is overlaid only once it is, one
  whose real location has since moved into the workspace, onto a shared tree,
  or to share storage with a write root is not overlaid, and one inside
  another is served by the outer overlay. The overlay reads from where the root led
  when the policy was built, so a root is judged there too, and one whose recorded
  directory is gone is not overlaid. Whether an overlay can be mounted
  also depends on each root's filesystem: a root the host refuses as an
  unprivileged overlay lower (one on an overlayfs root, or a network mount; the
  kernel returns EINVAL) is probed once per root and left out of the overlay
  rather than aborting every spawn, and the cache variables naming it
  (including npm's and cargo's own defaults under it) go to the session cache.
  More generally, an npm or cargo cache the overlay does not serve and that no
  persistent write root covers is redirected into the session cache, so a
  child that resolves its own default (a clean environment with no `HOME`) is
  covered too.
  A Go cache the overlay does not
  serve (set in the spawn's environment, with `go env -w`, which is read again
  at each spawn as go itself does, or by Go's defaults under the spawn's own
  `HOME`), one at, inside or holding a persistent write root, one whose root
  no longer resolves outside the persistent roots, one that cannot be a
  directory, or one whose root has since been removed, is redirected into the
  session cache instead. So are all three Go settings when the spawn's go
  env file can't be judged: named by a relative path, or not the file read at
  session start, or hidden from the spawn (under a mask, or behind a link in
  bwrap's private /tmp or /dev, at any step of its link chain; the file is
  judged on the descriptor actually opened). A relative one is still left to
  the spawn, so its other settings (`GOPROXY`, `GOPRIVATE`) keep applying.
  When the spawn's go env file exists but cannot be read at that spawn (a
  FIFO, a device, an oversized file), the Go settings go to the session cache and
  that spawn gets `GOENV=off`, since reading it would block it too; once the
  file is readable again, spawns read it as usual.
- Where overlay is unavailable (macOS/Seatbelt, or a bubblewrap without overlay
  support, including bubblewrap 0.9.0), the cache **degrades to a session-private
  redirect**: `GOCACHE`, `npm_config_cache`, and `CARGO_HOME` point into the session
  cache (a cold cache), never to a persistent-writable location. GOMODCACHE is
  redirected alongside GOCACHE, because an ambient value can name any directory.
  `GOPATH` gets a session cache directory as its first entry too: Go records the checksum
  database's tree heads under the first entry's `pkg/sumdb` whatever `GOMODCACHE`
  says, so a cold module or toolchain download needs it writable. In
  `workspace-write` the ambient GOPATH stays after it, so GOPATH-mode builds still
  find the packages already there: the spawn's own `$GOPATH`, else the host's
  resolved once at session start the way the go command resolves it (`$GOPATH`,
  then a `go env -w` setting in the go env file `$GOENV` names,
  `<user config dir>/go/env` by default, then `$HOME/go`). Evener reads that file
  rather than running `go env`, which would run whichever go is first on PATH, and
  any toolchain it downloads, before the sandbox exists. A spawn whose environment
  gives go no way to find those settings (no `HOME`, `XDG_CONFIG_HOME` or `GOENV`)
  gets the session cache directory alone, as does `restricted`, which cannot read it.
- `restricted` always uses the session-private redirect.

Overlays preserve warm cache reads; session-private redirects start cold. The
persistent writable-root exceptions above still apply to the overlay strategy.

## The environment floor

Shell and exec commands and hooks always lose inherited credential-named
variables, and so do stdio MCP servers in a sandboxed session: a name that contains
`API_KEY`, `SECRET`, `TOKEN`, `PASSWORD` or `CREDENTIAL`, in any case. The
`TOKENIZ` stem (`TOKENIZER`, `TOKENIZE`, `TOKENIZATION`) does not count as `TOKEN`,
so `TOKENIZERS_PARALLELISM` stays. Other names stay too, including ones such as
`DB_PASS` or `AZURE_STORAGE_KEY` that a project's own commands may need. On top of
that scrub, a sandboxed session raises an additional floor on every spawned
process:

- Drops `SSH_AUTH_SOCK` (a live ssh-agent socket is sign-anything even with `~/.ssh`
  masked), `GNUPGHOME`, and `DOCKER_HOST`.
- Drops the cloud credential-agent variable families `AWS_*`, `GOOGLE_*`,
  `GCLOUD_*`, and `VAULT_*`.
- Drops a `KUBECONFIG` that points outside every granted root (an external cluster
  config the session should not reach).
- Points `EVENER_SCRATCH_DIR` at the session's scratch directory and `TMPDIR` at its
  temp directory, and redirects the language cache
  variables (`GOCACHE`/`GOMODCACHE`/`GOPATH`/`npm_config_cache`/`CARGO_HOME`)
  into `$TMPDIR/.evener-cache/`: all of them under the session-private cache strategy, and under the
  overlay the Go ones whose directory it does not serve.
- Turns off the parts of `git gc` that edit the worktree registry, by adding to
  `GIT_CONFIG_COUNT`, for a command that sees the registry read-only (see
  [Other worktrees' entries](#other-worktrees-entries)).

The floored environment belongs to the confined process alone. The sandbox
launcher (bwrap, or sandbox-exec and its child-env reader) runs with a fixed
`PATH=/usr/bin:/bin` and nothing else, so loader variables such as
`LD_PRELOAD` or `DYLD_INSERT_LIBRARIES` from a launch layer or an MCP server's
`env` take effect only inside the sandbox. The spawn's environment travels to
the confined side over a private file descriptor: bwrap's `--args`, or a reader
that applies it after sandbox-exec's `--`.

**Known residual: Go telemetry noise is not suppressed.** Go's telemetry
counter/token file lives under the user's Go config directory (outside every
sandbox root by design), so a `go` invocation inside a sandboxed session logs
one denied-write line to stderr (`error acquiring upload token: ... operation
not permitted`) and continues; the command's exit code is unaffected.
`GOTELEMETRY` was considered as an env-floor fix but is a **report-only** `go
env` value: the Go toolchain does not read it from the process environment
(`go env -w GOTELEMETRY=off` itself fails with "GOTELEMETRY cannot be
modified"), so setting it in the floor would have been a no-op. The only ways
to actually silence the line are a per-session `HOME` redirect or granting a
new writable root for Go's config directory; both were rejected as broader
than the problem warrants. Evener leaves the warning visible rather than set an
ineffective environment variable.

ssh-agent and gpg-agent Unix sockets are not bind-mounted into the sandbox, and
spawned commands inherit no Evener file descriptors beyond stdio: not Evener's live
LLM-API connection, not a credential fd.

## Network

`--sandbox-net` defaults to **on** when sandboxed: filesystem containment is the
load-bearing guarantee, and egress denial is opt-in. (This deliberately differs from
tools that default to deny.)

On macOS, `restricted` mode with `net=on` narrows outbound further: a spawned
process may use TCP and UDP, reach the mDNSResponder resolver socket
(`/private/var/run/mDNSResponder`), and connect to AF_UNIX sockets only under its
granted read roots, never every socket on the host. A socket under a masked
path (for example a gpg-agent socket in `~/.gnupg` inside the worktree) stays
unreachable even when its read root is granted. `read-only` and
`workspace-write` keep the permissive-with-warnings outbound policy.

`--sandbox-net off` governs the **tool plane**:

- **Model-authored** spawned processes (the shell, `rg`, hook commands) lose
  network access, including loopback. Linux uses bubblewrap's `--unshare-net`;
  macOS uses Seatbelt network restrictions. This can break tests that start or
  connect to a local server. MCP server subprocesses retain network access;
  see [Hooks and MCP under a sandbox](#hooks-and-mcp-under-a-sandbox).
- Evener-process tool egress (`web_fetch` and `web_search`) is disabled with a
  legible error. These are model-directed egress and stay refused under net=off
  regardless of the MCP network exception.
- Provider-native web egress (server-side web search or fetch the provider runs for
  the model) is disabled, and the provider-capability registry **fails closed** for
  unknown capabilities, so `net=off` can't be silently false through a path you
  cannot inspect.

What `--sandbox-net off` does **not** touch: the LLM inference traffic itself. The
agent still talks to its model; `net=off` never promised otherwise.

## Denials

A denied operation returns a **typed, legible error** the model can reason about
(the tool, the mode, and the offending path by basename), not a silent failure or a
retry loop. File-tool denials know the exact path; for spawned processes the path
is a best guess from the command and its output. A redacted denial keeps only the
basename, or `<denied>` for a secret path, so a log of it holds no file contents
or full secret path. There is no audit log of denials.

In a non-interactive session a denial is final. In an interactive root session with a
UI client attached (subscribed to the thread), a `read_file`, `write_file`, or
`edit_file` denial for being outside the sandbox's roots can be escalated to a
human-gated approval card ("Allow" / "Deny" in the web UI or the native app)
that blocks the tool call until answered
(see the [client protocol](../appwire-protocol.md)). Shell/kernel denials, `apply_patch`,
the browse tools, and a masked/git-protected/symlinked/escape denial all stay final,
exactly as a non-interactive session. The model can never trigger, approve, or
observe an approval: the escalation and its resolution never enter session history.

An approval targets the location the file actually occupies. When the denied path
crosses a symlinked directory, the card shows the resolved location (every symlink
in the parent directory resolved) and notes the path as the agent requested it;
Allow grants exactly that resolved location for the one re-run, and the file is
read or written there. On macOS this covers `/tmp` (a symlink to `/private/tmp`)
and `$TMPDIR` (under the `/var` → `/private/var` symlink). A symlink never redirects an approved
operation: the re-run opens the approved location with every symlink refused, and
if a symlink in the requested path was retargeted after the card appeared, so that
the path no longer resolves to the approved location, the re-run is refused and
returns the typed denial. The file tools never follow a symlinked final component,
inside or outside the roots, so resolution stops at the parent directory. No card
is offered when the grant would refuse at the resolved location: the parent
directory does not exist (a grant never creates directories), the final component
is a symlink, or the requested or resolved path is masked or, for a write,
git-protected. That denial stays final. The model sees the same containment
denial in every case, so the denial never tells it what lies outside the roots.

## Subagents and worktrees

`manage_worktree` runs its git commands under a control policy anchored at the
main checkout, with the worktree registry writable. Creating a worktree outside
the checkout also grants the new worktree's own directory, made empty
beforehand and refused if it is reached through a symlink, already holds files or
would contain Evener's own state.
Git runs no hooks here, but the repository's checkout filters do run. When the
create fails or is cancelled, Evener asks git whether it registered the worktree, and
its own process removes it again with write access to its parent directory. No
command runs with that access. When retiring a record-backed managed worktree
outside the checkout under a trusted project worktree directory, Evener likewise
borrows a scoped control policy over that holder directory solely for the
descriptor-safe host removal (and, in `restricted` mode or for lanes under
Bubblewrap's private `/tmp` or `/dev/shm` mounts, a read-only bind of that lane
alone for git inspection). `read-only` sandboxes, symlinks at the lane or holder,
and worktrees outside the main checkout and those trusted directories remain
refused.

In every session, sandboxed or not, evener finds a worktree's registry entry among
the main repository's `.git/worktrees/` by the `gitdir` that names the worktree, and
runs `git status` and the like with that entry as the git directory. The worktree's
own `.git` file is workspace content and does not choose it.

`git worktree remove` cannot finish inside the sandbox, not even under the control
policy: there it deletes the worktree and most of its registry entry, then stops at
the entry's read-only config files. So Evener's own process removes a sandboxed
session's worktrees:

- It runs only for a worktree a record names, after every check an unsandboxed
  removal makes, and only when the policy lets the session write both the worktree
  and the registry — or, for an Evener-managed worktree outside the main checkout
  under a trusted project worktree directory, under a temporary scoped control
  policy over that holder directory used solely for the descriptor-safe host
  removal (no shell or git subprocess runs with that grant). The one registry-only
  exception is sweep 3 clearing a prunable Git registration under the legacy
  records directory after both the lane folder and its sidecar are gone, and only
  after verifying the registration holds no detached-HEAD commits unreachable from
  any ref. `read-only` refuses, and paths outside the main checkout and those
  trusted project directories refuse.
- It deletes only the one registry entry that names the worktree, and only when the
  worktree's `.git` file names that entry in return.
- It opens every directory without following links and deletes relative to what it
  opened, so a link put or swapped in while it runs leads nowhere. It gives the
  owner write access to a directory it has opened that lacks it, through the same
  descriptor.
- It moves the worktree into its registry entry in one rename, deletes it there, and
  deletes the entry last. Git calls an entry left by an interruption prunable, and
  the next `remove`, `dispose` or `sweep` finishes it. A worktree on another
  filesystem than `.git` cannot be moved that way; it is deleted in place, and
  finishing after an interruption takes `force_dirty`.

A sandboxed session's delegates and subagents inherit its policy floor. Worktree
roots move to each delegate's own worktree, and git-metadata grants are resolved
again. This separates workspace writes; it does not make sibling worktrees private.

`read-only` and `workspace-write` allow reads anywhere except masked paths,
including sibling worktrees. `restricted` bounds reads to the delegate's worktree
and its other granted roots; spawned processes have additional read grants for
system files, git metadata, and configured infrastructure. See [Modes](#modes)
for those grants and the separate file-tool and process boundaries.

Delegates cannot relax their parent's policy floor. Resumed delegates re-resolve
their persisted policy against the current host.

A policy derived from an existing session tree (a worktree switch, the control
policy `manage_worktree` uses, a delegate's lane or own box, a delegate restore)
is accepted only when, on canonical paths:

- its common dir is the **root session's** common dir, and that git dir was
  accepted as belonging to its worktree. A folder that is writable in place of
  its repository must also be inside the current worktree root, or inside the
  folder the root session started in; or
- its worktree root is at or inside the current environment's worktree root, and
  its common dir is inside that root too or it grants nothing outside its own
  worktree root (a repository made during the session, a submodule, a
  subdirectory).

A derived policy also reuses where its parent recorded each read root and
extra root: one that now resolves elsewhere refuses the derived policy. At its
parent's own worktree root, `.git` must be the link its parent recorded, or no link
when it recorded none. A policy accepted by the second rule alone also keeps its
parent's protected git surfaces, so work in a directory inside the workspace never
makes the workspace's git config or hooks writable. A new session and a resumed
root session record the `.git` they find at start.

Anything else is a sandbox refusal. Comparing against the root session rather
than the immediate parent keeps every step in the root session's repository and
workspace. An environment whose re-root was refused keeps that refusal: it runs
no command, hook, MCP server or code worker, its file tools refuse every path
with that refusal, and enabling a sandbox on it later does not clear the
refusal. See
[docs/developing-evener/worktrees.md](../developing-evener/worktrees.md) for the
worktree model itself.

## Hooks and MCP under a sandbox

Hooks and MCP servers are session **infrastructure**, so they work in every mode.
The session's configured hook and MCP-server paths join the
spawned layer's **read/exec** surface in all modes, including `restricted`, whose
spawned processes otherwise read only the worktree. Without this, a hook script
installed in the plugin cache died with exit 126, "Operation not permitted", and
took the session's first steering input with it.

- **Hook commands** (SessionStart, PreToolUse, PostToolUse, …) run under the session
  sandbox, same as any model-authored spawned process, with their configured paths
  granted, including staying network-severed under `net=off`.
- **stdio MCP servers** are spawned under the session sandbox. Trusted
  configuration layers can add read/exec roots for their programs and scripts;
  project configuration cannot. Filesystem confinement, the exec floor, and file
  descriptor hygiene always apply.
- **Remote (HTTP/SSE) MCP servers** connect the same as under `net=on` when the
  launch authorized them.

The network exception is granted to **launch-authorized** MCP servers only. An
MCP server is trusted infrastructure, and so keeps egress under `net=off` when a
model-authored spawn would lose it, when its config comes from a layer the model
cannot write (the global config, `--mcp-config` files, `--mcp` inline specs, or a
plugin directory), **or** when it is a project server the launch read and
authorized:

- **Launch-authorized project MCP servers keep the network exception.** The
  launch is the trust decision: the user started a session against this
  repository's `.evener/mcp.json`, so the entries it read at startup, and only
  those, matched per server by their own bytes, are the ones the exception
  covers. A server whose entry is unchanged since that read keeps it, including
  when the same committed file resolves in a linked worktree of the same
  repository.
- **Newly discovered or modified project MCP servers on a sandboxed delegate
  without launch authorization do NOT get it.** A delegate is constructed by a
  running session in a shared workspace, possibly after a Git root and its
  `.evener/mcp.json` appeared around that session. An entry the launch never
  authorized is model-writable configuration, so it is treated like any other
  model-influenced spawn:
  - **Remote HTTP/SSE entries are skipped** under `net=off`, with a warning. They
    are dialled by Evener's own process, which no sandbox wraps, so nothing else
    could withhold the host network from them.
  - **stdio entries run under ordinary sandbox confinement.** They are still
    admitted (their local tools work), but with the ordinary confinement rather
    than the trusted-infrastructure carve-out, so `net=off` severs their egress
    (`--unshare-net` on Linux, the Seatbelt deny rule on macOS) while local
    tooling keeps working.

Model-directed egress (`web_fetch`/`web_search`) and model-spawned processes
remain network-blocked under `net=off`.

The grant is tightly bounded:

- **Config-derived, never a glob.** The roots come from the plugin directories this
  session actually loads (`--plugin-dir` plus the enabled plugin registry) and the
  stdio MCP servers this session actually configures, not from a
  `~/.claude/plugins/*`-shaped pattern, which would both grant caches the session
  never loads and miss anything configured elsewhere.
- **Only inputs the model cannot write.** MCP servers are read from the *trusted*
  layers only: the global config, `--mcp-config` files, and `--mcp` inline specs.
  The per-project layer (`<git root>/.evener/mcp.json`) is **excluded**, because it
  sits inside the model's own write surface: a grant derived from it would let a
  session widen its own box (plant the file, spawn a delegate with
  `sandbox=restricted`, read whatever you named), breaking the rule that the policy
  is fixed for the life of the session. This exclusion is only about filesystem
  roots: a project-declared MCP server hands itself no roots either way, and
  whether it connects at all is the [connection policy](#hooks-and-mcp-under-a-sandbox)
  above, which withholds the network exception from entries the launch did not
  authorize. A file that only an approved project launch file names in
  `mcp_configs` contributes roots only while its content is approved, so an edit
  withdraws them.
- **Adds read and exec access, not write access.** Existing write permissions
  remain: a hook directory already under a writable root, such as the worktree
  in `workspace-write`, stays writable.
- **Spawned layer only.** This grant gives the file tools no browse access to a hook
  or MCP path.
- **The denylist still wins.** A hook or MCP path at or under a masked path is not
  granted, and a denylisted subtree inside a granted path stays masked: the
  pseudo-filesystem floor and the credential denylist are authoritative over this
  grant as over every other, except for Evener's own content (see the denylist
  section), which is how an installed plugin's hooks run from the plugin store.
- **Never a shared, multi-tenant tree.** A candidate root is refused when it is at
  or *above* the user's home directory, the session's worktree, or a temp root, or
  when it is fewer than two path components deep. So `/`, `/Users`, `/home`,
  `/private`, `/var`, `/Volumes` and `/tmp` can never be granted. Paths are
  symlink-resolved *and* stripped of their `/System/Volumes/Data` firmlink alias
  before this check. A candidate that is the same directory as an entry directly
  under `/` is also refused, even when a symlink gives it a deeper canonical path,
  such as `/var` → `/private/var`. Note that the denylist alone cannot do this job:
  it drops roots at or *beneath* a masked path,
  and these are *above* them.

An MCP `command` or argument contributes only when it is a **regular file**, and it
contributes the directory holding it (an interpreter resolves a script's
neighbours). A directory named directly as an argument grants nothing.

A hook or server path the sandbox cannot safely serve fails that hook or server, not
the session, the same outcome as before this grant existed. A failed SessionStart
hook surfaces as one summarized warning line naming the hook and its exit code; its
raw stderr never becomes the model's opening context.

## Known residuals

Three boundary edges are deliberately documented as open rather than claimed closed:

- **A pre-existing hardlink** inside the worktree, or inside the read-only
  plugin and skills carve-out, to an out-of-tree secret is *readable* through it
  (path-based masking cannot see that two names share an inode). Nothing Evener
  installs creates one: plugin installs clone or copy file contents. A *write* through such a hardlink does not propagate to the original:
  the file tools write atomically via temp-plus-rename, which replaces the name with
  a fresh inode. This read residual is out of the [threat model](#threat-model).
- **On Linux, a protected surface pinned into existence stays on disk.** bubblewrap
  denies a not-yet-created config/hook surface by mounting over it, so Evener
  creates it first with inert content (an empty file, an empty `hooks`
  directory, a `commondir` naming the git dir's real common dir), and it survives
  the session. The tidy alternative, leaving the surface unpinned, is exactly
  what the write denial exists to prevent, so the litter is accepted rather than
  removed.
- **Daemon-socket masking is a targeted list** (docker, podman, containerd, dbus).
  An exotic or custom daemon socket under `/run` that is not on the list could still
  be reached; a broader `/run` mask is deferred because it would also hide
  legitimate runtime state and break DNS/daemons.

## Code Mode worker sandboxing

When Code Mode (`run_code`) runs JavaScript in the hidden `_code-worker`
subprocess, Evener wraps that worker in a dedicated zero-filesystem,
zero-network OS sandbox independent of the session's shell policy: bubblewrap
on Linux (an empty tmpfs root with only the worker binary read-only, plus
minimal loader library dirs for dynamically linked builds, and `--unshare-net`)
and Seatbelt (`sandbox-exec`) on macOS. Every filesystem or host action flows
through the parent session's mediated bridges under the session's own sandbox
floor. On hosts without an enforcing OS sandbox backend, `_code-worker` falls
back to running directly with a scrubbed environment. See
[Code Mode](../code-mode.md).

## macOS notes

The macOS backend is Seatbelt (`/usr/bin/sandbox-exec`), driven from the same policy
model as bubblewrap so all modes are expressible; caches are always served
session-private (there is no overlay on macOS), and the `sandbox-exec` path is
hard-coded as a PATH-injection defense. A host without `/usr/bin/sandbox-exec`
refuses an explicitly requested sandbox mode, the same
[fail-closed floor](#the-fail-closed-floor) as a Linux host without usable bubblewrap.

Seatbelt policies canonicalize every granted and denied root through symlink and
firmlink resolution (`/tmp` → `/private/tmp`). Seatbelt judges the
path a process *actually names*, so a read root reached through a symlink is granted
under **both** spellings (its canonical target and its literal name); otherwise a
dotfile-managed `~/.gitconfig` would be denied at the link even with its target
granted. The literal spelling is an alias, not extra reach: granting a symlink's own
name alone does not make an ungranted (or masked) target readable through it, which
is verified against the real kernel. Per-worktree Git config denies
(`<common-git-dir>/worktrees/<id>/config` and `config.worktree`) use O(1)
root-scoped Seatbelt rules seeded from the common Git directory's `worktrees/`
root rather than enumerating every worktree individually; this protects
worktrees created mid-session from session start. An entry or config file that
is a symlink gets its own deny on the file it leads to. Each command looks for
those again, one lookup per config name.

Because those denies match canonical paths, the profile also denies unlinking or
renaming (`file-write-unlink`) each chosen writable root, the session's scratch
and temp, every directory between the outermost writable root holding a
protected name and that name, up to the `worktrees/` root for per-worktree
config, and the workspace's `.git` with the directories that hold it, so
protected names keep their place.

## Related

- [docs/developing-evener/worktrees.md](../developing-evener/worktrees.md): the worktree model that backs delegate isolation.
- [Environment variables](../environment-variables.md): the environment variables Evener reads.
- [Subagent runtime contracts](subagent-runtime-contracts.md): the runtime contracts subagents, plugins, and hooks operate under.
