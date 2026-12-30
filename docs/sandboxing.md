# Sandboxing

Limit what a session can read, write and reach on the network. Turn the sandbox on before an agent works on code you don't trust, or when you want a mistake to stay inside the project.

**It is off by default.** An ordinary session can do anything your account can. It also covers only Evener's own agent: [external harnesses](external-harnesses.md) such as Claude Code and Codex run outside it.

<a id="start-a-confined-task"></a>
<a id="modes"></a>

## Pick a mode

| Mode (CLI / browser) | Can read | Can write | Use it for |
| --- | --- | --- | --- |
| `off` / **Full access** | anything you can | anything you can | work you already trust |
| `read-only` / **Read-only** | anything except masked paths | its scratch and temp directories only | review and exploration |
| `workspace-write` / **Workspace write** | anything except masked paths | the project, its git data (not config or hooks), scratch, temp and build caches | everyday coding |
| `restricted` / **Restricted** | the project, plus what commands need to run | the project, its git data (not config or hooks), scratch and temp | code you trust less |

Network is a separate choice, and it's on by default in every mode. Turning it off cuts network access for commands and web tools, so a test that downloads dependencies or talks to a local server can fail. Fetch dependencies first, or leave the network on.

## Turn it on

In the browser, on **New session**:

1. Open **Access** and choose an **Access mode**.
2. To cut the network, open **Advanced** and set **Sandbox network egress** to off.
3. Select **Start**.

From a terminal, in the project directory, with your own `provider/model`. This makes real model requests, which can cost money.

```sh
evener --model provider/model --sandbox workspace-write --sandbox-net off "Fix the failing unit test and run its checks"
```

To make it the default for hub sessions, set **Sandbox** under **Settings → Agent setup → Session defaults**. A sandbox set there for the whole host is a floor: a single launch can match or tighten it, never weaken it. A direct `evener` command ignores that setting, so pass the flags.

Evener keeps a sandboxed session's scratch and temp directories outside everything else the session can write. If you start one in `/` or another directory that holds every temp directory on the machine, it doesn't start, and a session can't switch to a worktree that contains its own directories.

The mode is fixed for the life of the session, including when you resume it. If Evener can't enforce the mode you asked for, it refuses to start. Fix the cause; don't rerun with the sandbox off.

## Set up bubblewrap on Linux

Every mode except `off` needs [bubblewrap](https://github.com/containers/bubblewrap) 0.9.0 or later on the machine that runs the session. macOS needs nothing. On Debian or Ubuntu:

```sh
sudo apt install bubblewrap
```

Then check that it can do its job:

```sh
bwrap --unshare-user --unshare-pid --ro-bind / / --proc /proc --dev /dev --argv0 true -- true && echo works
```

If it reports an unknown option, your version is too old. Ubuntu 22.04 and Debian 12 package an older one, so use a newer release or [build bubblewrap](https://github.com/containers/bubblewrap#installation) yourself.

If it fails with a permission error on Ubuntu 24.04 or later, AppArmor is blocking the user namespaces bubblewrap needs. Ubuntu's [release notes](https://documentation.ubuntu.com/release-notes/24.04/) describe allowing one program with a profile. For bubblewrap, save this as `/etc/apparmor.d/bwrap`:

```text
abi <abi/4.0>,
include <tunables/global>

/usr/bin/bwrap flags=(unconfined) {
  userns,
  include if exists <local/bwrap>
}
```

Load it with `sudo systemctl reload apparmor`, run the check again, and restart the hub. The profile lets any program on the machine create user namespaces through bubblewrap, which Ubuntu restricts to reduce exposure to kernel bugs. On a shared machine, ask whoever runs it first.

If the check prints `works` but Evener says bubblewrap isn't usable, the machine may not let Evener inspect the processes it starts. Some containers block that. Evener checks each sandbox before its command runs, so it doesn't start a sandboxed session there.

<a id="the-fail-closed-floor"></a>

## Check what is in force

- **Browser:** before you start, the **Access** row on **New session** shows the mode you'll get. In a running session, open **About** and read **Sandbox** and **Network** when shown. In a native Evener session you can also open **About** by sending `/status` alone, without attachments or chips.
- **CLI:** a sandboxed session prints one line to stderr when it starts. No `sandbox:` line means no sandbox.

  ```
  sandbox: bwrap enforcing restricted (network on, secrets masked, cache private)
  ```

A line saying `bwrap unconfirmed` means the host check timed out. Nothing that needs the sandbox runs until a later check passes, which happens on its own.

<a id="the-denylist-secrets-and-pseudo-filesystems"></a>

## What every mode hides

- Credential files in your home directory: `~/.ssh`, `~/.aws`, `~/.config/gcloud`, `~/.netrc`, `~/.gnupg`, `~/.docker/config.json`, `~/.kube`, `~/.git-credentials`.
- Evener's config directory, and the hub token, sign-in records and secrets in its state directory. Installed plugins and your skills directory stay readable.
- `/proc`, `/sys`, parts of `/dev`, `/run/user`, and the Docker, Podman, containerd and D-Bus sockets.

These stay hidden when you move them with `hub_state_root`, `run_dir`, `EVENER_PROVIDERS_CONFIG` or `EVENER_CREDENTIALS_CONFIG`. Give `run_dir` a directory of its own. A session hides the provider files its own launch settings name. A session you start yourself, outside the hub, goes by its own environment, not `hub.toml`.

## What changes inside a sandbox

- Commands can't change git config or git hooks, so `git config --local` fails. Commits work.
- On Linux, commands commit only in the checkout the session is in. Committing in another worktree fails, and so do `git worktree add`, `remove` and `move`. File tools can't change another worktree's git state either. Ask Evener to create or switch worktrees, or run git outside the sandbox. If a command tried anyway, `git worktree prune` outside the sandbox clears a removed worktree, and `git worktree repair <new path>` fixes a moved one. Renaming a branch that another worktree has checked out also fails, but only after the branch has its new name, so that worktree says it has no commits yet. Nothing is lost: `git branch -m <new> <old>` outside the sandbox puts the old name back.
- On Linux, `git gc` works but keeps old reflog entries and the records of worktrees that are gone. The next `git gc` outside the sandbox clears them.
- SSH agent, GPG, Docker and cloud credential variables (`AWS_*`, `GOOGLE_*`, `GCLOUD_*`, `VAULT_*`) are removed, as are variables whose names contain `API_KEY`, `SECRET`, `TOKEN`, `PASSWORD` or `CREDENTIAL`. Other names, such as `DB_PASS` or `GATEWAY_KEY`, stay visible to commands.
- On Linux, commands get a private `/tmp`.
- The scratch and temp directories are the same as without a sandbox. Other users on the machine can read `TMPDIR`, so secrets belong in scratch. See [Environment variables](environment-variables.md).
- Some build caches start empty, so the first build can be slow.
- `restricted` hides global git ignore and attributes files outside the project.
- On Linux, empty git files or folders such as `config.worktree`, `hooks` or `worktrees` can be left behind.
- Commands can't remove or rename the project folder, or the folders that hold git config and hooks.
- If the project folder, or a folder above git config, becomes a link, the next command is refused. Put the real folder back to continue.
- `.git` can be a link to a folder. If the link changes during a session, the next command is refused, and the message says where the link should point. Put the same link back to continue.
- A git config file, a file it includes, or a `.git` pointer file can also be a link. On macOS sessions start and keep the link and its target as they are. On Linux a session that can write the project is refused, because the sandbox can't keep a link in place there: put a copy of the file where the link is, or use `read-only`.
- A git folder outside the project that doesn't point back to it gets no access. The startup line says so, and how to fix it. For a moved worktree, `git worktree repair` works. If the path in the worktree's `.git` file goes through a link, for example because you moved your projects folder and left a link in its place, some git versions leave that file as it is. Then make it say `gitdir:` followed by the path `git rev-parse --absolute-git-dir` prints there. For a `.git` link, point it straight at the git folder and run `git config core.worktree <project folder>` outside the sandbox.
- A session won't start sandboxed if a writable folder contains Evener's state directory. Pick a narrower folder, or turn the sandbox off for that session.
- A git repository at `~/.git`, such as a dotfiles repository, holds Evener's state directory, so it can't be writable as a whole. A session in a folder of that repository can write only that folder, and the startup line says so. In `workspace-write`, commits of files in the folder work; git can't change the repository's other files, so a checkout or pull that touches them leaves them as they were. In `restricted`, git isn't available there. Evener can't create worktrees of that repository from such a session. A session in your home folder itself still won't start sandboxed, nor will one inside the git folder, or in a folder that contains it, such as `~/dotfiles` when `~/.git` is a link into it.
- A subagent or worktree switch is refused if a link the session started with, such as `~/.gitconfig` or an extra folder, now points somewhere else.

<a id="denials"></a>

## When something is blocked

The agent gets an error naming what was refused. In an interactive session with the browser or app open, a `read_file`, `write_file` or `edit_file` call that reaches outside the sandbox can show you a card with **Allow** and **Deny**. Check the path on the card: allowing lets that one call use it. Everything else stays refused, including shell commands, patches and masked paths.

<a id="implicit-delegate-safety-floor"></a>

## Delegates

Delegates inherit the session's limits and can't relax them. A delegate, worktree switch or restore can't move into a different repository outside the session's folder; it is refused. A delegate with no file-editing tools, such as an explorer or reviewer, is read-only even when your session is off.

On a Linux host without working bubblewrap, that read-only delegate still can't write with its file tools, but **its shell is unconfined**. You and the parent session get a warning.

<a id="hooks-and-mcp-under-a-sandbox"></a>

## Hooks and MCP servers

Hooks and local MCP servers run inside the sandbox. Your configured hook and server programs stay readable so they can start.

MCP servers you launched with **keep network access when the network is off**. That includes the servers in the project's `.evener/mcp.json` that you approved.

<a id="network"></a>
<a id="known-residuals"></a>
<a id="cache-isolation-and-writable-root-exceptions"></a>

## What it does not protect against

- **Data going to your model provider.** Network off doesn't stop model requests, and anything the session reads can be in them.
- **Reading your other files.** `read-only` and `workspace-write` can read everything outside the masked paths.
- **Damage inside what it may write.** A command can still delete or rewrite your project.
- **Things that run later.** A custom `core.hooksPath` inside a writable folder stays writable, and those hooks can run in a later unsandboxed `git`. Build caches inside a writable folder stay writable too.
- **Hardlinks** already inside the project that point to a secret outside it.
- **Unlisted daemon sockets.** On Linux only the sockets listed above are masked under `/run`.
- **Sockets in other delegates' scratch.** On Linux, `read-only` and `workspace-write` commands can connect to a socket another delegate of the session left in its scratch directory.
- **Local sockets on macOS.** With the network on, only `restricted` narrows which ones a command can reach.
- **Other processes running as you.** The sandbox confines the session, not them.
- **Code Mode on a host with no sandbox support.** Its [JavaScript worker](code-mode.md) then runs unconfined.

Exact grants per mode, cache behavior and macOS differences are in the [sandbox reference](../internal/bundled/skills/operating-evener/references/sandboxing.md).
