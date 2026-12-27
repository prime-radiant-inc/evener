# Claude Code, Codex and others

Run Claude Code, Codex, Pi, OpenCode, Antigravity or your own agent inside Evener, using the Agent Client Protocol (ACP). By default, the agent uses its own model and tools. You get Evener's browser and iPhone interface, history, **Stop**, queueing, steering and permission prompts.

**External harnesses run outside Evener's sandbox.** If one shouldn't reach your files, network or credentials, isolate it yourself, for example with a separate OS account.

## Set up a harness

Do this on the machine that holds your project.

1. Install the agent using the vendor's instructions below. Put it
   on the hub service's `PATH`, which can differ from your terminal's.
   Codex and Pi also need Node on that path.
2. In the browser, open **Settings → Agent setup → External harnesses**.
   Choose the host and open the harness. Check which copy of the
   agent Evener found. Update that copy with your usual tools.
3. If you see **Install connector**, review the host, account, package,
   version, and source. Confirm to download and verify the adapter.
   OpenCode and Antigravity speak ACP directly and skip this step.
4. Select **Enable** if the harness isn't already registered.
   Check **New session** on that host.
5. Sign in with the vendor on the host as the account running the
   hub. Evener leaves sign-in to you.
6. Select **Check connection**. It opens and closes a disposable
   session without sending a prompt. You can still need to sign in
   or choose a model before the first turn.

| Agent | Install | Sign in |
| --- | --- | --- |
| Claude Code | [Anthropic setup](https://docs.claude.com/en/docs/claude-code/setup) | `claude auth login` |
| Codex | [Codex](https://github.com/openai/codex), plus [Node](https://nodejs.org/en/download) | `codex login` |
| Pi | [Pi](https://github.com/earendil-works/pi), Node 22.19 or newer | run `pi` and choose a provider; see **Sign-in instructions** in its details |
| OpenCode | [OpenCode](https://github.com/anomalyco/opencode) | `opencode auth login` |
| Antigravity | [Antigravity CLI](https://antigravity.google/docs/getting-started?tab=cli) | `agy acp --login` |

On Linux, the Claude connector needs glibc 2.26 or newer. Pi can pass the connection check with no provider set up and then fail on your first prompt.

If the host offers **Install and enable**, it runs an older release.
That action can download the vendor agent as well as the connector.
Review the package list before you decide.

### Hide a harness or repair a connector

**Stop offering** hides a managed harness from **New session**.
Running sessions and saved history stay intact. Enable the harness
again if you need to resume a stopped session.

If you lose the connection during setup, reopen the same host's
settings and check the operation and installed files before retrying.
A missing agent or Node needs attention on the host. For damaged
connector files, check again after repair.

**Remove** deletes the harness's entire Evener-managed directory,
including files left by an older installation. It keeps the enabled
selection, saved sessions, and software you installed elsewhere.
To replace a damaged connector or an old Pi launcher, first check
that the host can reinstall it. Evener offers connectors for macOS
and Linux on Intel/AMD 64-bit and ARM64. Check the Linux requirement
for Claude above. **Remove** can appear even on an unsupported host.

1. Finish work in sessions that use the harness. In the browser,
   choose **Shut down** in each session menu. Closing a tab leaves
   the agent running. If the harness can't resume, shutdown ends
   the conversation permanently. You can still read the transcript.
2. Review the files, confirm **Remove**, and choose **Install connector**.
3. Restore any missing agent or Node installation. If you want to
   offer the harness and it's disabled, select **Enable**. Then
   choose **Check connection**.

## Start and use a session

On **New session**, choose the host and working directory, then pick the harness under **Harness** (inside **Advanced** in the browser).

- **Text only.** Remove attachments before you send. Slash commands go to the harness; use the session menu for Evener's actions.
- **Queue, steer and stop.** Queued messages start the next turn and steering applies between turns. **Stop** interrupts the work and holds queued messages until you start them again.
- **Approvals.** A harness asking permission shows up under **Needs you**. Pick one of its options. Closing the app never grants permission.
- **Resume.** Reading a saved session doesn't start the harness; choose **Resume harness** to continue. If the harness process has exited and it can't resume sessions, the history stays readable but you can't continue it. You can't rename or fork these sessions, and `evener --resume` skips them.

If your host or project settings require Evener's sandbox, the hub refuses to start or resume a harness. Saved history stays readable.

## Add your own agent

You can register any ACP program on the host. For example:

> Add an external harness called Office Claude that runs /opt/agents/bin/claude-agent-acp and passes ANTHROPIC_API_KEY through.

The registry names programs that Evener will run, so review the change. Never put secrets in it.

<a id="opt-a-harness-into-evener-mcp-tools-and-delegation"></a>

## Give a harness Evener's tools or child agents

Open **Settings → Agent setup → External harnesses** on the host.
Claude, Pi, and Antigravity offer a choice of tool mode.
Codex and OpenCode use Traditional mode.

- **Traditional** keeps the harness's own tools. By default, it has
  no Evener tools. You can share your session notes, links, tasks,
  and memory as a group. The harness can read your note, write its
  own, add or remove links, and change the task list.
- **Full (Evener tools)** replaces the harness's usual prompt and
  tools. Check the host's plugins first. Their skills and hooks can
  load, including hooks that run at startup. The **Plugins** selector
  on **New session** applies only to the Evener harness.

**Sharing memory gives the harness access across projects.** In
Traditional mode, the group includes reading, changing, and deleting
both personal and project [memory](memory.md). The harness can send
what it reads to its provider. Changes to personal guidance can
affect future sessions in other projects.

To share the group with an existing Pi profile in Traditional mode,
edit `evener/acp-harnesses.toml` under the hub account's state
home on the host. Use the service's `XDG_STATE_HOME` if it is an
absolute path. Otherwise use `~/.local/state`. Update an existing
table in place.

```toml
[mcp.pi]
tools = true
```

Granting permission to start child agents is a separate choice.
Children can spend money on their own accounts. Switching back
to Traditional leaves any `children` list in place. Remove that
grant separately to prevent new child work on resume. Review the
[harness settings](../internal/bundled/skills/operating-evener/references/external-harnesses.md)
with Evener before granting access.

Start a new session to gain tools. Removing access from the registry
leaves a running worker alone. On resume, the harness can lose access
even if the tools still appear in its list. Your saved notes, links,
and tasks stay visible.

## Let one harness ask another for help

For example, you can let Pi ask Codex for a second opinion. Check
that both agents work on the same host. Ask Evener to add `codex`
to the allowed children for `pi`, then start a new Pi session.
Ask Pi to have Codex review a specific change.

The child uses its own login and can spend money. It runs as the
host user in the same workspace. A request for a review gives it
no read-only guarantee. Avoid assigning two agents edits to the
same files.

Open **Agents** in the parent session to inspect the child's work.
For charges, check usage or billing for the provider account the
child used, if the provider offers it.

A parent can start four children over the session's lifetime and
run two at once. Each child can take one follow-up. If it needs
an interactive approval, you won't get a prompt on its behalf.

On iPhone, open **Session details → Agents**. Swipe or long-press
a running child. If **Stop** appears, choose it and confirm to
stop the child's current run. If a follow-up starts while you
confirm, the request can stop that follow-up. Check the result.

Stopping a parent turn interrupts the child runs it started.
Earlier runs can continue. If the parent harness exits unexpectedly,
check **Agents** before repeating work. The worker may still be
running children and incurring charges.

Choosing **Shut down** on the parent ends the
children's chance to take a follow-up. Saved transcripts remain
readable. Before deleting a session, check whether the confirmation
also names its child transcripts.

<a id="diagnose-launch-failures"></a>

## If a harness won't start

Evener shows a diagnostic where the start failed and under **Settings → Agent setup → External harnesses**. Expand it and use **Copy diagnostics**.

In a terminal on the host, as the account that runs the hub:

```sh
evener doctor harnesses
```

The report flags missing programs and compares your shell's `PATH` with
the one recorded at the last launch failure. For Pi in full MCP mode,
the check can run `pi --version` in a temporary directory that Evener
removes afterward. It leaves saved sessions alone. See also
[Troubleshooting](troubleshooting.md).

Editing the registry yourself? See the [external harness reference](../internal/bundled/skills/operating-evener/references/external-harnesses.md).
