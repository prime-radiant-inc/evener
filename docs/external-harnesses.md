# External harnesses (ACP)

Run Claude Code, Codex, Pi, OpenCode, Antigravity or your own agent through Evener, using the Agent Client Protocol (ACP v1). The vendor program picks its own model and tools and runs the conversation; you get Evener's browser and iPhone interface, history, **Stop**, queueing, steering and permission prompts.

External harnesses run their own processes and tools outside Evener's sandbox. If one should not reach your workspace, home directory, network or credentials, use a separate OS account or other external isolation.

## Set up a harness

1. On the host that owns the workspace, install the agent with the vendor's installer (see the table), plus [Node](https://nodejs.org/en/download) where needed. The program must be on the `PATH` of the hub service, which may differ from your login shell's.
2. In the browser, open **Settings → Agent setup → External harnesses** and choose that host.
3. Select **Install connector** if the row offers it. Evener downloads and verifies a pinned adapter for agents that don't speak ACP themselves.
4. Select **Enable**. It checks that the connector, the agent and any required Node runtime resolve, then offers the harness in **New session**.
5. Sign in to the vendor on that host, as the account that runs the hub (for example `claude auth login`, `codex login`, `opencode auth login`, `agy acp --login`, or run `pi` and choose a provider). Evener does not collect vendor credentials.
6. Select **Check connection**. It opens and closes a throwaway session without sending a prompt and reads the agent version. A pass does not prove that you're signed in or have model access.

For managed Pi, open **Sign-in instructions** even after a passing check: Pi can open a session before any provider is configured and then fail on the first prompt.

| ID | Install the agent | Connector |
| --- | --- | --- |
| `claude` | `curl -fsSL https://claude.ai/install.sh \| bash`, or `npm install -g @anthropic-ai/claude-code@latest` ([Anthropic setup](https://docs.claude.com/en/docs/claude-code/setup)) | `claude-agent-acp` (Linux needs glibc 2.26 or newer) |
| `codex` | `npm install -g @openai/codex` or `brew install --cask codex` ([Codex](https://github.com/openai/codex)), plus Node | `codex-acp` |
| `pi` | `curl -fsSL https://pi.dev/install.sh \| sh` ([Pi](https://github.com/earendil-works/pi)), Node 22.19 or newer | Atrium `pi-acp` |
| `opencode` | `curl -fsSL https://opencode.ai/v2/install \| bash` or `npm i -g @opencode/cli@latest` ([OpenCode](https://github.com/anomalyco/opencode)) | none (speaks ACP) |
| `antigravity` | `curl -fsSL https://antigravity.google/cli/install.sh \| bash` ([Antigravity CLI](https://antigravity.google/docs/getting-started?tab=cli)) | none (speaks ACP) |

Upgrading the vendor agent takes effect on the next session. To take a harness away:

- **Stop offering** hides it from **New session**. Installed files, running sessions and history stay.
- **Remove** deletes Evener's connector files. Your agent, saved threads and enabled selection stay. It is refused while a live session is using the harness.

## Start and use a session

In **New session** (browser or iPhone), choose the host, pick the harness under **Harness** (inside **Advanced** in the browser) and set the working directory. In the browser, harnesses such as Claude and Codex that offer model and thinking options show them in the model and reasoning effort controls.

From a terminal on the host:

```sh
evener serve --acp-harness opencode --dir "$PWD" --addr 127.0.0.1:0
```

Add `--acp-config-option <option-id>=<value>` (repeatable) to set the harness's initial options.

- **Text only.** Attachments must be removed before you send. Slash text such as `/goal inspect this` goes to the harness; use the session menu for Evener's actions.
- **Queue, steer and stop.** Queued messages start the next turn, and steering applies at the turn boundary. **Stop** interrupts the work and parks queued and steered messages until you start a turn, queue, steer, promote, drain or retry.
- **Permission prompts.** A harness asking for approval puts the session in **Needs you**, on its own hub and connected hubs. Open it and pick one of the harness's options. Closing a client never grants permission.
- **Resume.** The session keeps running if the hub reconnects. Reading a saved thread does not start the harness; choose **Resume harness** to continue. If the harness process has exited, resume works only when the harness supports ACP `session/resume`; otherwise the thread is read-only with its history intact. Saved harness threads can't be renamed or forked, and `evener --resume` skips them.

## Sandbox and security

Protect `acp-harnesses.toml` as you would any executable configuration: it names programs that Evener runs.

When the host's global `launch.toml` or the project configuration requires Evener's sandbox, the hub refuses to start or restart an external harness (`sandbox_refused`). Saved history stays readable, and a project file cannot relax the host's sandbox floor. See [Sandboxing](sandboxing.md) and [Configuration](configuration.md).

## Register a custom harness

For your own ACP program or a self-managed install, edit `acp-harnesses.toml` on the host, in the default state root: `${XDG_STATE_HOME:-$HOME/.local/state}/evener/acp-harnesses.toml`. Project settings and `EVENER_STATE_DIR` do not move it.

```toml
[[harness]]
id = "opencode"

[[harness]]
id = "office-claude"
label = "Office Claude"
command = "/opt/agents/bin/claude-agent-acp"
args = []
env = ["ANTHROPIC_API_KEY"]
```

- `id` cannot be `evener` or `local`. A manual entry with a built-in ID replaces the built-in completely, including Evener's connector, even if your program is missing.
- `command` must be an absolute path to an executable. For a built-in ID that should be found on the hub's `PATH`, leave out both `command` and `args`, as in the `opencode` entry. `args` without `command` is an error, and any registry validation error removes all external harnesses from the list. If you override a built-in `command`, give its full `args` (for OpenCode, `args = ["acp"]`).
- `env` lists the names of host environment variables to pass through. Never put secrets in this file. `EVENER_*` variables are always stripped.
- For a manual Atrium `pi-acp`, set `PI_ACP_PI_BIN` to the absolute path of `pi` and `PI_ACP_SUBAGENTS=0` in the hub service environment, and list both in `env`. Managed Pi does this for you.

<a id="opt-a-harness-into-evener-mcp-tools-and-delegation"></a>

## Give a harness Evener's tools or child agents

Harnesses start with none of Evener's tools, skills, hooks or plugins. To opt one in, add a table to `acp-harnesses.toml` and start a new session:

```toml
[mcp.pi]
tools = true
children = ["pi"]
```

`tools` and `children` are independent.

- `tools = true` gives the harness ten Evener tools over a private local relay: `notes_read`, `notes_agent_set`, `urls_add`, `urls_remove`, `task_list`, `memory_read`, `memory_write`, `memory_edit`, `memory_search` and `memory_delete`. It shares the session's notes, saved links, task list and project and personal [memory](memory.md). Changes need a live parent turn, and memory changes are recorded in `mcp-memory-audit.jsonl` in the session directory.
- `children` lists the external harnesses the root session may start with `delegate_start`, `delegate_read`, `delegate_send` and `delegate_stop`. `evener` cannot be listed. A session may start at most 4 children in total, run at most 2 at once, and send each at most 1 follow-up. Children get no MCP servers.

Resuming a session that started without these never adds them. Removing the table turns the tools off on resume; saved notes, links, tasks and child reports stay readable.

## Diagnose launch failures

A failed start or resume shows a diagnostic in **Settings → Agent setup → External harnesses**, on **New session** or **Resume harness**, and in the thread if the harness exited unexpectedly. Expand it and use **Copy diagnostics**. A refusal before launch, such as the sandbox one, appears on the action only and leaves no record in Settings.

On the host, as the account that runs the hub:

```sh
evener doctor harnesses
evener doctor harnesses --harness claude
evener harness check claude
```

- `evener doctor harnesses [--harness <id>] [--json]` checks every registered harness, flags missing or shadowed programs, compares your shell's `PATH` with the one the hub saw and prints the latest failure from `<state-root>/harness-diagnostics/<id>.json`. It exits `1` if any harness can't launch or the registry can't be parsed.
- `evener harness check <id> [--json]` opens and closes a throwaway session using your shell's environment, bypassing the hub's sandbox check, and records nothing. It exits `0` on success, `1` on failure and `2` on a usage error.

See [Troubleshooting](troubleshooting.md) and the [CLI reference](cli.md) for more.
