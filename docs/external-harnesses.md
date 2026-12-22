# External harnesses (ACP)

Evener can host other coding-agent harnesses on your workspace host over the Agent Client Protocol (ACP v1). Choose the **host** that owns the workspace, then pick an installed **harness** on that host. The vendor program runs the conversation and picks its own model and tools; Evener streams its output, tracks history, routes Stop, queueing, steering, and permission choices, and keeps the session reachable from the browser and iPhone.

```mermaid
flowchart LR
  Client[Web or iPhone] -->|AppWire| Hub[Workspace host hub]
  Client -->|AppWire| Controller[Connected hub]
  Controller -->|AppWire| Hub
  Hub -->|AppWire| Owner[Detached session owner]
  Owner <-->|ACP v1 over stdio| Agent[External harness]
```

## Install and enable from Settings

Open **Settings → Agent setup → External harnesses** and choose the host that owns the workspace. Each built-in harness has two parts:

- **Your agent installation.** Install `claude`, `codex`, `pi`, `opencode`, or `agy` using the vendor's own installer, plus [Node](https://nodejs.org/en/download) for connectors that require it. Make sure the executable is on the `PATH` seen by the hub service (not only an interactive login shell). Upgrading the vendor agent takes effect on the next session.
- **Evener's connector.** Settings installs and manages the pinned, hash-verified ACP adapter for harnesses that do not speak ACP natively. OpenCode and Antigravity speak ACP directly and need no connector.

| ID | Agent and vendor install | Connector |
| --- | --- | --- |
| `claude` | `curl -fsSL https://claude.ai/install.sh \| bash`, or `npm install -g @anthropic-ai/claude-code@latest` ([Anthropic setup](https://docs.claude.com/en/docs/claude-code/setup)) | `claude-agent-acp` (native binary; Linux requires glibc 2.26 or newer) |
| `codex` | `npm install -g @openai/codex` or `brew install --cask codex` ([Codex](https://github.com/openai/codex)), plus Node | `codex-acp` |
| `pi` | `curl -fsSL https://pi.dev/install.sh \| sh` ([Pi](https://github.com/earendil-works/pi)); requires Node 22.19 or newer | Atrium `pi-acp` |
| `opencode` | `curl -fsSL https://opencode.ai/v2/install \| bash` or `npm i -g @opencode/cli@latest` ([OpenCode](https://github.com/anomalyco/opencode)) | None (native ACP) |
| `antigravity` | `curl -fsSL https://antigravity.google/cli/install.sh \| bash` ([Antigravity CLI](https://antigravity.google/docs/getting-started?tab=cli)) | None (native ACP) |

Settings separates installation from availability:

1. **Install connector** downloads and verifies Evener's connector for that row without offering the harness in New session yet.
2. **Enable** checks that the connector, vendor agent, and required Node runtime all resolve, then offers the harness in **New session**.
3. **Check connection** opens and closes a disposable ACP session without sending a model prompt and probes the agent version. Passing proves the connector can open a session; it does not prove vendor sign-in or model access.
4. **Stop offering** hides a Settings-managed harness from New session while leaving installed files, running sessions, and saved history untouched.
5. **Remove** deletes Evener's managed connector files (and any leftover files from earlier bundled releases) without removing your vendor agent, saved threads, or enabled selection. Removal is refused while a live session is running that harness.

If the vendor requires authentication, sign in on the workspace host under the account that runs the hub (for example `claude auth login`, `codex login`, `opencode auth login`, `agy acp --login`, or running `pi` to choose a provider). Evener does not collect vendor credentials. For managed Pi, open **Sign-in instructions** in Settings even if **Check connection** passes, because Pi can open an ACP session before a provider is configured and fail on the first prompt.

## Register a custom harness manually

For a custom ACP harness or a self-managed installation, configure `acp-harnesses.toml` on the chosen host under its default state root (`${XDG_STATE_HOME:-$HOME/.local/state}/evener/acp-harnesses.toml`, independent of project settings and `EVENER_STATE_DIR`):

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

- `id` cannot be `evener` or `local`. A manual entry with a built-in ID replaces the built-in resolution completely (Evener's managed connector is not used for that row), even if the manual executable is missing.
- When specifying `command`, it **must be an absolute executable path** (bare executable names on `PATH` are rejected). For a built-in ID that should resolve from the host service's `PATH`, omit **both** `command` and `args` as in the `opencode` example above (retaining `args` without `command` is rejected, and a registry validation error drops all ACP entries from discovery). When overriding a built-in `command`, include its complete `args` (for example `args = ["acp"]` for OpenCode).
- `env` lists host environment variable **names** to forward (never store secrets in `acp-harnesses.toml`). `EVENER_*` variables are always stripped from the harness environment.
- For a manual Atrium `pi-acp` connector, set `PI_ACP_PI_BIN` to the absolute path of `pi` and `PI_ACP_SUBAGENTS=0` in the host service environment and list both in `env`. Managed Pi sets both automatically.

## Sandbox and security boundaries

External harnesses run their own vendor processes and tools outside Evener's sandbox. Protect `acp-harnesses.toml` as executable configuration, and use a dedicated OS account or external isolation if a harness should not access your normal workspace, home directory, network, or credentials.

When the host's global `launch.toml` or project configuration requires Evener's sandbox, the hub refuses to start a new external harness or restart a stopped one (`sandbox_refused`). Saved history remains readable, and a project file cannot relax the host's sandbox floor. See [Sandboxing](sandboxing.md) and [Configuration](configuration.md).

## Start, steer, and resume a harness session

In **New session** (web or iPhone), choose the workspace host, select the harness under **Harness** (inside **Advanced** on web), and pick the working directory. On the browser launch form, when a harness advertises `model` or `thought_level` select options (such as Claude and Codex), New session exposes them through the model and reasoning-effort controls.

You can also start a harness worker directly from a terminal on that host:

```sh
evener serve --acp-harness opencode --dir "$PWD" --addr 127.0.0.1:0
```

Pass `--acp-config-option <option-id>=<value>` (repeatable) to set initial advertised options from the terminal.

While a harness session runs:

- **Text-only composer:** Messages are plain text. Leading slash text (such as `/goal inspect this`) passes through directly to the harness; use the session menu for Evener actions. Staged attachments must be removed before sending.
- **Queue, Steer, and Stop:** Queued messages open the next turn after the current turn completes, and steering rides the turn boundary. **Stop** interrupts active work and parks any queued or steered messages until you explicitly start a fresh turn, queue, steer, promote, drain, or retry them.
- **Permission prompts:** When a vendor harness requests approval for an action, the session enters **Needs you** on both the owning hub and connected hubs. Open the conversation to choose from the options the harness offers. Closing a client never grants permission.
- **Resume:** A detached session owner stays alive across hub reconnects. Reading a saved thread does not start the harness; choose **Resume harness** when you want to continue. If the owner exited, Evener restores the vendor session only when the harness advertises and completes ACP `session/resume`; otherwise the thread stays read-only with its saved history intact. Rename and fork are refused on saved ACP threads, and one-shot CLI `--resume` skips ACP sessions.

## Opt a harness into Evener MCP tools and delegation

External harnesses start without Evener's tools, skills, hooks, or plugins. To opt a harness profile (either Settings-managed or manual) into Evener's session tools or child harness delegation, add an `[mcp.<id>]` table in `acp-harnesses.toml` and start a new session:

```toml
[mcp.pi]
tools = true
children = ["pi"]
```

- **`tools = true`** bridges ten Evener tools to the harness over a private local relay (`evener acp-mcp-helper`): `notes_read`, `notes_agent_set`, `urls_add`, `urls_remove`, `task_list`, `memory_read`, `memory_write`, `memory_edit`, `memory_search`, and `memory_delete`. They share the session's whiteboards, saved links, task list, and project/personal [memory](memory.md). All mutations require a live parent turn; memory mutations (`memory_write`, `memory_edit`, `memory_delete`) are audited in `<sessionDir>/mcp-memory-audit.jsonl`.
- **`children = [...]`** sets the allowlist of external harness IDs that the root session may launch via `delegate_start`, `delegate_read`, `delegate_send`, and `delegate_stop`. Native `evener` cannot be listed. Each parent session may start at most **4 children** over its lifetime, keep at most **2 concurrent** active runs, and send at most **1 follow-up** (2 generations total) per child. Delegated children receive no MCP servers.

`tools` and `children` are independent: enable either or both. Resuming a session that started without them never grants them retroactively; removing an overlay disables those tools on resume while keeping saved notes, links, tasks, and child reports readable.

## Diagnose launch failures

When a harness fails during an actual start or resume launch attempt, Evener records a per-profile structured diagnostic (without leaking secrets or raw vendor noise into wire errors) and surfaces it in **Settings → Agent setup → External harnesses**, on **New session** / **Resume harness**, and inside a thread whose harness exited unexpectedly. Pre-launch refusals (such as sandbox admission refusing to spawn the worker) appear on the **New session** or **Resume harness** action without writing a new per-profile failure record in Settings. Expand any diagnostic and use **Copy diagnostics** to copy the full report.

On the workspace host, run these read-only checks under the account that runs the hub:

```sh
evener doctor harnesses
evener doctor harnesses --harness claude
evener harness check claude
```

- `evener doctor harnesses [--harness <id>] [--json]` inspects every registered profile, flags missing programs or shadowed `PATH` copies, compares your shell's resolved `PATH` against what the hub saw, and prints the latest failure record from `<state-root>/harness-diagnostics/<id>.json`. It exits `1` if any registered profile cannot launch or the registry cannot be parsed.
- `evener harness check <id> [--json]` opens and closes one disposable ACP session using your current shell environment (bypassing hub sandbox admission) and writes no diagnostic record. It exits `0` on success, `1` on failure, and `2` on usage error.

See [Troubleshooting](troubleshooting.md) and [CLI reference](cli.md) for more diagnostic commands.
