# External harness reference

The harness registry, tool opt-in and checks. [External harnesses](https://evener.org/docs/external-harnesses.html) is the guide for people, including install and sign-in.

Harnesses run their own processes outside Evener's sandbox. Registering a program, passing environment variables to it and opting it into tools or children are the user's decisions; make those changes only when asked.

## Built-in harnesses

| ID | Install | Connector |
| --- | --- | --- |
| `claude` | `curl -fsSL https://claude.ai/install.sh \| bash` or `npm install -g @anthropic-ai/claude-code@latest` | `claude-agent-acp` (Linux needs glibc 2.26 or newer) |
| `codex` | `npm install -g @openai/codex` or `brew install --cask codex`, plus Node | `codex-acp` |
| `pi` | `curl -fsSL https://pi.dev/install.sh \| sh`, Node 22.19 or newer | Atrium `pi-acp` |
| `opencode` | `curl -fsSL https://opencode.ai/v2/install \| bash` or `npm i -g @opencode/cli@latest` | none (speaks ACP) |
| `antigravity` | `curl -fsSL https://antigravity.google/cli/install.sh \| bash` | none (speaks ACP) |

The hub resolves agents and Node from absolute entries on its
service `PATH`. Upgrades apply when the next process starts.
For managed Claude, Codex, and Pi, Settings installs only the
connector. The host can have the connector and still lack the
agent or Node.

### Recover a setup request

1. Match the host, account, and harness ID. In AppWire,
   `evener/harness/list` returns the Settings inventory.
   `evener/harnesses/list` lists choices for a new session.
   Resolve a missing manual command in the registry. A managed
   installation cannot take its place.
2. Before confirming installation, verify the package, version,
   and source. An older host offering **Install and enable** can
   install the whole bundle. Obtain approval for that scope.
3. After a disconnect, read the inventory again on the same host.
   Check the operation, connector path, missing programs, repair
   status, and registration. Wait for verification. If installation
   finished, proceed to **Enable** when requested. Never infer
   failure from a missing reply.
4. Distinguish a failed check from a sign-in request during a turn.
   A successful check can leave that request visible. Have the user
   sign in with the vendor on the host. A real turn can cost money.
5. **Stop offering** keeps the files and running sessions.
   **Remove** deletes the managed directory including leftovers,
   preserves registration, and can interrupt future launches.
   Before removal, get explicit permission, verify that the host
   supports reinstallation, and check for running sessions and
   children. Shutting down a harness without resume support ends
   that conversation. After reinstalling, restore missing programs.
   Enable a disabled harness only on request.

## Registry file

`${XDG_STATE_HOME:-$HOME/.local/state}/evener/acp-harnesses.toml` on the host. Project settings and `EVENER_STATE_DIR` do not move it.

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

- Removing a manual override can expose an enabled built-in with the same `[mcp.<id>]` grants. Review the grants before removal and recheck the host's inventory afterward.
- `id` cannot be `evener` or `local`. A manual entry with a built-in ID replaces the built-in completely, including Evener's connector, even if the program is missing.
- `command` is an absolute path to an executable. For a built-in ID found on the hub's `PATH`, omit both `command` and `args`. `args` without `command` is an error. **Any validation error removes all external harnesses from the list**, so check after editing.
- Overriding a built-in `command` needs its full `args` (OpenCode: `args = ["acp"]`).
- `env` lists names of host environment variables to pass through. Never put values or secrets in the file. `EVENER_*` variables are always stripped.
- A manual Atrium `pi-acp` needs `PI_ACP_PI_BIN` (absolute path of `pi`) and `PI_ACP_SUBAGENTS=0` in the hub service environment, both listed in `env`. Managed Pi does this itself.

## Evener tools and child agents

```toml
[mcp.pi]
tools = true
children = ["pi"]
```

The two settings are independent. They apply to new sessions.

- `tools = true` provides `notes_read`, `notes_agent_set`, `urls_add`, `urls_remove`, `task_list`, `memory_read`, `memory_write`, `memory_edit`, `memory_search`, `memory_delete` over a private local relay. Changes need a live parent turn. Memory changes are recorded in `mcp-memory-audit.jsonl` in the session directory.
- `children` lists external harnesses the root session may start with `delegate_start`, `delegate_read`, `delegate_send`, `delegate_stop`. `evener` cannot be listed. Limits per session: 4 children in total, 2 running at once, 1 follow-up each. Children get no MCP servers.

A session started without these never gains them on resume. Removing the table turns them off on resume; saved notes, links, tasks and child reports stay readable.

## Running from a terminal

```sh
evener serve --acp-harness opencode --dir "$PWD" --addr 127.0.0.1:0
```

`--acp-config-option <option-id>=<value>` (repeatable) sets the harness's initial options. Native provider and model flags are refused. Sandbox and plugin flags are accepted only when the harness has `mode = "full"` under `[mcp.<id>]` (`claude`, `pi` and `antigravity`), where they apply to the tools Evener provides, not to the harness process.

## Sandbox refusal

When the user's global `launch.toml` or a project launch file in effect (an untrusted one is not) requires a sandbox mode other than off, the hub refuses to start or resume a harness. This is a boundary the user chose; tell them rather than changing it.

## Checks

```sh
evener doctor harnesses [--harness <id>] [--json]
evener harness check <id> [--json]
```

`doctor harnesses` reports missing and shadowed programs. It compares
the current resolution with the latest recorded launch failure, including
the `PATH` at failure time. It exits 1 if a registered profile cannot
launch or the registry cannot be read.

For a launchable Pi profile in full MCP mode, the check can run
`pi --version` in a temporary directory that Evener removes afterward.
A parsed version below 1.10.0 blocks full mode. An unknown version
does not establish compatibility. The check leaves saved sessions alone.

`harness check` opens and closes a live session in a disposable directory
with your shell's environment, **bypassing the hub's sandbox check**.
It exits 0 on success, 1 on failure, and 2 for a usage error. Check sign-in
and model access separately.

A refusal before launch, such as the sandbox one, shows on the action only and leaves no record in Settings.
