# Claude Code, Codex and others

Run Claude Code, Codex, Pi, OpenCode, Antigravity or your own agent inside Evener, using the Agent Client Protocol (ACP). By default, the agent uses its own model and tools. You get Evener's browser and iPhone interface, history, **Stop**, queueing, steering and permission prompts.

**External harnesses run outside Evener's sandbox in both Traditional and Full mode.** If one shouldn't reach your files, network or credentials, isolate it yourself, for example with a separate OS account.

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
6. Select **Check connection** or, after a sign-in request,
   **Check again**. This opens and closes a disposable session
   without sending a prompt. You can still need to sign in or
   choose a model before the first turn.

| Agent | Install | Sign in |
| --- | --- | --- |
| Claude Code | [Anthropic setup](https://docs.claude.com/en/docs/claude-code/setup) | `claude auth login` |
| Codex | [Codex](https://github.com/openai/codex), plus [Node](https://nodejs.org/en/download) | `codex login` |
| Pi | [Pi](https://github.com/earendil-works/pi), Node 22.19 or newer | run `pi` and choose a provider; see **Sign-in instructions** in its details |
| OpenCode | [OpenCode](https://github.com/anomalyco/opencode) | `opencode auth login` |
| Antigravity | [Antigravity CLI](https://antigravity.google/docs/getting-started?tab=cli) | `agy acp --login` |

These are vendor sign-ins for the external harness. Evener's native connections offer account sign-in only for **OpenAI Codex** and **GitHub Copilot**, through **Connect provider** or `evener openai login` and `evener github-copilot login`; the **Codex** row here is the external Codex harness (`codex login`), separate from Evener's native **OpenAI Codex** connection. Claude Code works through this harness and `claude auth login`, and native Anthropic or Gemini connections use API keys. Antigravity needs an eligible Google account; it does not add a native Gemini connection or grant Gemini API access.

On Linux, the Claude connector needs glibc 2.26 or newer. Pi can pass the connection check with no provider set up and then fail on your first prompt.

If the host offers **Install and enable**, it runs an older release.
That action can download the vendor agent as well as the connector.
Review the package list before you decide.

### Hide a harness or repair a connector

Before changing the installation, save any [failure report](#diagnose-launch-failures)
you need. A successful connection check, **Stop offering**, or **Remove**
clears the latest failure. A failed check can replace it.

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

OpenCode and Antigravity can have leftovers from an older bundle.
If you remove them, verify that the hub can find `opencode` or
`agy` on its service `PATH`. Both run without a connector.

Before replacing a Claude, Codex, or Pi connector, check
that the host can reinstall it. Evener offers connectors for macOS
and Linux on Intel/AMD 64-bit and ARM64. Check the Linux requirement
for Claude above. **Remove** can appear even on an unsupported host.

1. Finish work in sessions that use the harness. In the browser,
   choose **Shut down** in each session menu. Closing a tab leaves
   the agent running. If the harness can't resume, shutdown ends
   the conversation permanently. You can still read the transcript.
2. Review the files, confirm **Remove**, and choose **Install connector**.
3. Restore any missing agent or Node installation. To keep the
   harness disabled, wait for file verification and check for
   repair warnings. To use the harness, select **Enable** if
   needed, then **Check connection** or **Check again**.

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
Codex and OpenCode use Traditional mode. In Full mode, Pi needs version 1.10.0 or newer.

- **Traditional** keeps the harness's own prompt, built-in tools
  and subagents. Use it when you want the vendor agent to work as
  it normally does. By default, it has no Evener tools. You can
  share your session notes, links, tasks, and memory as a group
  (`tools = true`). The harness can read your note, write its own,
  add or remove links, and change the task list.
- **Full (Evener tools)** replaces the harness's usual prompt and
  built-in tools with Evener's system prompt and tools served over
  a private MCP server. Use it for Evener's file, shell, web and memory
  tools, plugins, skills and hooks. The [Full mode tool list](product/acp-harnesses.md#give-the-harness-eveners-mcp-tools)
  excludes `manage_worktree` and native delegation. You can allow ACP
  child agents separately. Check the host's plugins first: their skills and
  hooks can load in Full mode, including hooks that run at startup. The
  **Plugins** selector on **New session** applies only to the Evener
  harness.

Full mode changes which tools the harness uses. It does not put the
vendor process inside Evener's sandbox: the harness still runs outside
it, so isolate the process yourself if it shouldn't reach your files,
network or credentials.

**Sharing memory gives the harness access across projects.** In
Traditional mode, `tools = true` includes reading, changing, and
deleting both personal and project [memory](memory.md); Full mode
includes that access in Evener's tool set. The harness can send what
it reads to its provider. Changes to personal guidance can affect
future sessions in other projects.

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

Start with the message where the launch failed. Check which host
and account ran it. Expand **Diagnostics** for details when available.
Inspect it before changing hosts or harnesses. On iPhone you can
select text in the report. Changing either selection clears it.
In the browser, you can see it again by restoring both choices
in the same open draft before another start.

In the browser, open **Settings → Agent setup → External harnesses**
on the same host. Look for **Latest failed launch** and expand
**Harness output**. Check the time and directory. A different
session can replace this report, and a failure before launch
can leave an older report in place. Save any evidence you need
before another connection check clears or replaces it.

**Copy diagnostics** copies the full report. Review it privately
before sharing. It can include your account, paths, and output
from the agent, including secrets Evener didn't recognize.

To compare the host service with your shell, run Doctor on the
host under the service account. Match its home directory and
`XDG_STATE_HOME`, even if the service leaves that variable unset.
Keep your shell's `PATH` for the comparison. To check Codex, run

```sh
evener doctor harnesses --harness codex
```

Verify that the printed state root matches the service's before
you compare agent and connector paths. If another copy of
the program appears earlier on the service's `PATH`, changing your
shell alone won't help. Omit `--harness codex` to inspect every
profile. For Pi in Full mode, Doctor can run `pi --version` in
a temporary directory. It leaves saved sessions alone.

If the failure followed a lost connection, check **New session**
and your session list before starting again. A timeout can leave
the outcome unknown. See also [Troubleshooting](troubleshooting.md).

Editing the registry yourself? See the [external harness reference](../internal/bundled/skills/operating-evener/references/external-harnesses.md).
