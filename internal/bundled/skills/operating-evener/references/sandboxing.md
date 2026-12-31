# Sandbox reference

Exact behavior of the session sandbox. [Sandboxing](https://evener.org/docs/sandboxing.html) is the guide for people, including setting up bubblewrap on Linux.

Turning a sandbox off, choosing a weaker mode, turning the network on, or widening what a session can reach is the user's decision. When the sandbox blocks a task, tell the user what was blocked and why, and let them choose.

The sandbox is off by default and covers Evener's own agent. External harnesses (Claude Code, Codex and others) run outside it.

## Settings

| CLI flag | `launch.toml` field | Values | Default |
| --- | --- | --- | --- |
| `--sandbox` | `sandbox` | `off`, `read-only`, `workspace-write`, `restricted` | `off` |
| `--sandbox-net` | `sandbox_net` | flag: `on`, `off`; TOML: `true`, `false` | on |

The flags work on `evener` and `evener serve`. The network setting has no effect with the mode off. A direct `evener` command does not read `launch.toml`.

The global `launch.toml` sandbox mode is a floor for hub sessions: a per-launch choice may be equal or tighter, and a weaker one is refused. For external harnesses, a sandbox requirement in the global file cannot be waived by a project. A session's mode is stored with it, and resume re-checks it against the current host; if the host can no longer enforce it, resume fails.

## Modes

Every session, sandboxed or not, has a private scratch directory (`EVENER_SCRATCH_DIR`) and a temp directory (`TMPDIR`). Nothing in scratch survives the end of session life: a permanently disposed delegate removes its own scratch immediately, a root's scratch is deleted when archived or deleted, and `TMPDIR` is removed when the session ends. Other local users can read the temp directory, so secrets belong in scratch. Both are writable in every mode. In a sandboxed session neither is inside another writable root; the session does not start, or a move to another directory is refused, when that cannot be met.

Every sandboxed mode has the masked paths below, read-only git config and hooks, and the environment scrubbing below.

| Mode | File-tool reads | File-tool writes | Command reads | Command writes |
| --- | --- | --- | --- | --- |
| `read-only` | anywhere except masked paths | scratch and temp only | anywhere except masked paths | scratch and temp only |
| `workspace-write` | anywhere except masked paths | worktree, scratch, temp, contained caches | anywhere except masked paths | worktree, scratch, temp, caches, git metadata |
| `restricted` | worktree, scratch, temp, plus installed plugins and the user skills directory | worktree, scratch, temp | worktree, scratch, temp, system roots, developer toolchain, global git config files, hook and MCP program paths, Evener content | worktree, scratch, temp, git metadata |

System roots are `/usr`, `/bin`, `/sbin`, `/lib`, `/lib64`, `/etc`, `/opt`, `/nix/store`, plus the Xcode developer directory and command line tools on macOS.

On Linux, commands get a private `/tmp`. They see the working directory, their grants, their own scratch and temp directories, and in `read-only` and `workspace-write` the root session's whole scratch tree read-only, including sockets another delegate left there.

In `restricted`:

- The user's global git config files (`$XDG_CONFIG_HOME/git/config`, `~/.gitconfig`, or the files named by `GIT_CONFIG_GLOBAL` and `GIT_CONFIG_SYSTEM`) are readable by commands, not writable.
- Files named by `core.excludesFile` or `core.attributesFile` are not granted. On Linux git silently skips those rules; on macOS it warns. Rules in the repository still work.

## Masked paths

- `~/.ssh`, `~/.aws`, `~/.config/gcloud`, `~/.netrc`, `~/.config/evener` (and `$XDG_CONFIG_HOME/evener`), `~/.gnupg`, `~/.docker/config.json`, `~/.kube`, `~/.git-credentials`, including through symlinks.
- `/proc`, `/sys`, `/dev/fd`, `/dev/mem`, `/run/user`, `/run/docker.sock`, `/var/run/docker.sock`, `/run/podman/podman.sock`, `/run/containerd/containerd.sock`, `/run/dbus/system_bus_socket`.
- Installed plugin directories and the user skills directory under `~/.config/evener` stay readable, read-only. With `EVENER_NO_USER_SKILLS=1` the skills directory stays masked.
- There is no user setting to add or remove masked paths.

## Evener credentials

Under the state root (`${XDG_STATE_HOME:-$HOME/.local/state}/evener`), every mode masks `auth-token`, `browser-sessions.json`, `endpoint-fingerprint.key`, `hub.sock`, `auth/`, `run/` and `mcp-oauth/`. The rest stays subject to normal grants, since delegate worktrees live there.

- A hub-spawned session also masks those paths under the hub's `hub_state_root`, and the hub's MCP OAuth store.
- A standalone session goes by its own environment (including `<state-dir>/mcp-oauth` with `--state-dir`), not `hub.toml`, so a `hub_state_root` or `run_dir` set only there is outside its mask.
- A separate run directory (`run_dir`, `--run-dir`, `EVENER_RUN_DIR`) is masked whole, unless it also holds the home directory, the worktree, a temp root or a state root.
- `providers.toml` and `credentials.toml` are masked where the session's own `EVENER_PROVIDERS_CONFIG` and `EVENER_CREDENTIALS_CONFIG` place them.
- Provider and MCP OAuth records follow the host's XDG state root, not `hub_state_root`.

When any of these paths has been moved, check the effective policy before relying on the mask.

## Git

Commits, adds, checkouts and ref packing work in the writable modes. `.git/config`, worktree and submodule configs, `.git/hooks`, `commondir` and, in a linked worktree, `gitdir` are read-only, so `git config --local` and `git config --global` fail. The workspace's own `.git` and its parent directories cannot be renamed or removed. An existing `core.hooksPath` that points into a writable root stays writable, and its hooks can run in a later unsandboxed git.

When the repository's root holds Evener's state directory, as with a repository at `~/.git`, only the folder the session started in is writable, and the startup line names it. In `workspace-write`, files under it can be committed; the repository's other files are read-only, so a checkout or pull cannot update them, and `manage_worktree` cannot create a worktree. In `restricted`, git does not work there. A session in a folder that itself holds the state directory, or that is in the repository's git directory or contains it, does not start sandboxed.

On Linux, commands can commit, stage and check out only in the session's own checkout. Outside `restricted`, other worktrees stay readable. Their files stay writable where a root covers them, but `git commit` there and `git worktree add`, `move` and `remove` fail with "Read-only file system". So does `git branch -m` on a branch another worktree has checked out, after renaming it: that worktree then reports no commits until `git branch -m <new> <old>` runs outside the sandbox. `manage_worktree` switches the session into another worktree, where it can commit.

On Linux, protecting a path that doesn't exist yet can leave an empty `config.worktree`, include file, `hooks` or `worktrees` behind, and a `commondir` naming the git dir's common dir. They are harmless to git.

## Environment

Commands never receive variables whose names contain `API_KEY`, `SECRET`, `TOKEN`, `PASSWORD` or `CREDENTIAL`, in any case (`TOKENIZ`, as in `TOKENIZERS_PARALLELISM`, does not count). Other names, such as `DB_PASS` or `GATEWAY_KEY`, stay visible. A sandbox also removes `SSH_AUTH_SOCK`, `GNUPGHOME`, `DOCKER_HOST`, `AWS_*`, `GOOGLE_*`, `GCLOUD_*`, `VAULT_*`, and a `KUBECONFIG` outside every granted root.

## Caches

- `workspace-write` on Linux with overlay support reads the real Go, npm and Cargo caches and discards writes at session end. A cache already inside a persistent writable root stays writable for npm and Cargo; Go caches in that position are redirected to `$TMPDIR/.evener-cache/`.
- On macOS, with bubblewrap without overlay support (including 0.9.0 builds without it), and in `restricted`, caches are private to the session and start empty. `GOCACHE`, `GOMODCACHE`, `npm_config_cache` and `CARGO_HOME` point into `$TMPDIR/.evener-cache/`, and a directory there leads `GOPATH`.

The startup line's `cache` field reads `shared-read/private-write`, `private` or `none`.

`go` commands may print `error acquiring upload token: ... operation not permitted` (Go telemetry). The exit code is unaffected, and setting `GOTELEMETRY` does nothing.

## Network

With the network off:

- Shell commands, `rg` and hooks lose all network access, including loopback.
- `web_fetch`, `web_search` and provider-side web search are disabled.
- Model requests still go to the provider.
- MCP servers from the global config, `--mcp-config`, `--mcp`, plugins, and approved project `.evener/mcp.json` entries read at launch keep network access.
- A project MCP entry that appeared or changed after launch gets no network on a delegate: remote entries are skipped, local ones run confined.

With the network on, macOS `restricted` limits commands to TCP, UDP, the DNS resolver socket and Unix sockets under readable roots. macOS `read-only` and `workspace-write` allow all outbound connections, including local sockets.

## Hooks and MCP programs

Configured hook and stdio MCP program directories are added to commands' read and execute access in every mode. Project `.evener/mcp.json` adds no roots. Paths at or above the home directory, worktree or a temp root, shallower than two components, or under a masked path are not granted. A hook or server the sandbox can't serve fails alone; the session continues. If the sandbox refuses to start a `PreToolUse` hook, the tool call it guards is refused.

## Delegates

Delegates inherit the parent's limits and cannot relax them. `restricted` bounds a delegate to its own worktree and grants; `read-only` and `workspace-write` can read sibling worktrees.

A delegate with none of `write_file`, `edit_file`, `apply_patch` or `manage_worktree` gets a `read-only` sandbox even under an unsandboxed parent. An explicit `sandbox` argument of `off` or `workspace-write` (or ordinary `restricted`) is refused for it. On a host with no usable bubblewrap, under an unsandboxed parent, its file tools stay confined but its shell is unconfined, and parent and delegate are warned. Sandboxed file tools refuse to traverse symlinked directories.

## When the host can't enforce a mode

Non-off modes need Linux with working bubblewrap (0.9.0 or later, unprivileged user namespaces usable) or macOS `/usr/bin/sandbox-exec`. Otherwise the session refuses to start.

If the Linux check times out, the session starts `unconfirmed`. Each command reruns the check; while it has no answer, the command is refused as retryable. A stdio MCP server that can't be confirmed within its connect time is absent for that session.

## Approval cards

A `read_file`, `write_file` or `edit_file` denial for reaching outside the roots can raise an **Allow** / **Deny** card, only in an interactive root session with a client attached. The user decides; Allow covers one run at the resolved location shown. Shell denials, `apply_patch`, browse tools, and masked, git-protected or symlinked targets stay refused.

## Other limits

- A hardlink already inside the worktree to a secret outside it is readable.
- Only the listed daemon sockets are masked under `/run`.
- Other processes running as the user are trusted and not confined.
- The Code Mode worker has its own no-filesystem, no-network sandbox, and runs unconfined apart from a scrubbed environment on a host with no sandbox backend.
