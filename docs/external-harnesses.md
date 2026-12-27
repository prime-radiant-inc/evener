# Claude Code, Codex and others

Run Claude Code, Codex, Pi, OpenCode, Antigravity or your own agent inside Evener, using the Agent Client Protocol (ACP). The agent picks its own model and tools. You get Evener's browser and iPhone interface, history, **Stop**, queueing, steering and permission prompts.

**External harnesses run outside Evener's sandbox.** If one shouldn't reach your files, network or credentials, isolate it yourself, for example with a separate OS account.

## Set up a harness

Do this on the machine that holds your project.

1. Install the agent with its vendor's installer (see below). It must be on the hub service's `PATH`, which can differ from your terminal's.
2. In the browser, open **Settings → Agent setup → External harnesses** and choose the host.
3. Select the harness to open its details. If it offers **Install connector**, select it. Evener downloads and verifies the adapter.
4. Select **Enable**. The harness now appears in **New session**.
5. Sign in to the vendor on that host, as the account that runs the hub. Evener doesn't collect vendor credentials.
6. Select **Check connection**. It opens a throwaway session without sending a prompt. **A pass doesn't prove you're signed in** or have model access.

| Agent | Install | Sign in |
| --- | --- | --- |
| Claude Code | [Anthropic setup](https://docs.claude.com/en/docs/claude-code/setup) | `claude auth login` |
| Codex | [Codex](https://github.com/openai/codex), plus [Node](https://nodejs.org/en/download) | `codex login` |
| Pi | [Pi](https://github.com/earendil-works/pi), Node 22.19 or newer | run `pi` and choose a provider; see **Sign-in instructions** in its details |
| OpenCode | [OpenCode](https://github.com/anomalyco/opencode) | `opencode auth login` |
| Antigravity | [Antigravity CLI](https://antigravity.google/docs/getting-started?tab=cli) | `agy acp --login` |

On Linux, the Claude connector needs glibc 2.26 or newer. Pi can pass the connection check with no provider set up and then fail on your first prompt.

**Stop offering** hides a harness from **New session** and keeps everything else. **Remove** deletes Evener's connector files only, and is refused while a session is using the harness.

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

Check the harness's tool mode under **Settings → Agent setup →
External harnesses**. If the harness offers **Full (Evener tools)**,
choosing it replaces the harness's usual prompt and tools. Evener
runs its tools for the harness. Check the host's enabled plugins
before you start. Their skills and hooks can load, including hooks
that run when a session starts. The **Plugins** selector on **New
session** applies only to the Evener harness.

In **Traditional** mode, you can share a smaller set of Evener tools.
The harness can read your note, set the agent note, add or update
tasks, add or remove links, and read, write, or delete
[memory](memory.md). Letting it start other harnesses as child
agents can spend money on those agents' accounts. Ask Evener to
review the settings with you, then start a new session.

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
