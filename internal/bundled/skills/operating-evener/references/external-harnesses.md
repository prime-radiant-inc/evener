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
4. Before checking, disabling, or removing a harness, ask the user
   to keep any needed evidence privately. A check can clear or
   replace the profile record. **Check again** after a repair can
   inspect files even when the profile is disabled.
   Distinguish a failed check from a sign-in request during a turn.
   A successful check can leave that request visible. Have the user
   sign in with the vendor on the host. A real turn can cost money.
5. **Stop offering** keeps the files and running sessions.
   **Remove** deletes the managed directory including leftovers,
   preserves registration, and can interrupt future launches.
   Before removal, get explicit permission, verify that the host
   supports reinstallation, and check for running sessions and
   children. Shutting down a harness without resume support ends
   that conversation. Reinstall connectors only for Claude, Codex,
   and Pi. Check the service `PATH` for OpenCode and Antigravity.
   Restore missing programs and check verification results.
   Enable a disabled harness only on request.

## Registry file

Use `evener/acp-harnesses.toml` under the hub account's state home
on the host. Use the service's `XDG_STATE_HOME` when absolute and
`~/.local/state` otherwise. Project settings and `EVENER_STATE_DIR`
do not move it.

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
- `command` is an absolute path to an executable. For a built-in ID found on the hub's `PATH`, omit both `command` and `args`. `args` without `command` is an error. A syntax error or invalid harness entry can break the registry. Check it after editing.
- Overriding a built-in `command` needs its full `args` (OpenCode: `args = ["acp"]`).
- `env` lists names of host environment variables to pass through. Never put values or secrets in the file. `EVENER_*` variables are always stripped.
- A manual Atrium `pi-acp` needs `PI_ACP_PI_BIN` (absolute path of `pi`) and `PI_ACP_SUBAGENTS=0` in the hub service environment, both listed in `env`. Managed Pi does this itself.

## Evener tools and child agents

Use `[mcp.<id>]` for a registered profile, including one managed in
Settings. Adding a competing `[[harness]]` entry can replace its
connector setup. Edit the existing table if present.

```toml
[mcp.pi]
mode = "traditional"
tools = true
children = ["pi"]
```

Ask which grants the user wants. This example grants both.

- In `traditional` mode, `tools = true` adds the ten tools below to
  the vendor's tools. They include personal and project memory.
  The provider can see what the harness reads. A change to personal
  memory can guide future sessions in other projects.
- `children` allows delegation to listed external profiles. Omit it
  to withhold that grant. Use `delegate_start`, `delegate_read`,
  `delegate_send`, and `delegate_stop` for ACP children. The parent
  can start four children in all, two running at once, with one
  follow-up each.
- `mode = "full"` on Claude, Pi, or Antigravity replaces the vendor
  prompt and tools with Evener's. It implies tool access even with
  `tools = false`. Where supported, children of Full roots run with
  a restricted Evener tool set. Traditional children get no Evener
  MCP server.

An unknown key disables this profile's entire MCP table. A bad value
for a known key loses that setting alone. An invalid mode falls back
to Traditional. Check `tools` and `children` after a mode change.

New grants need a fresh root session. Resume keeps the original mode
and can narrow access. After removing the table, expect calls to the
ten tools to fail on resume. Read saved notes, links, and tasks in
Evener. For a previously admitted child, `delegate_read` and
`delegate_stop` remain available. Leave other profiles intact.

### Delegate to a harness

Confirm that the user wants the other harness to work on this host.
It uses its own login and shares the workspace. A review brief
cannot restrict file access. Children receive no interactive
approval cards. Plan for the child to work without human input.

1. During a live parent turn, call `delegate_start`. Keep the
   returned `child_id`, `run`, and `thread_ref`. Admission spends
   one child slot even if the harness fails to start.
2. Call `delegate_read` with `run` and optionally `wait_ms` up to
   5000. Read again if there's no `outcome`. Append pages by sending
   `next_cursor` back as `cursor` with the **same** run. If
   `truncated` is true, inspect the transcript for missing detail.
3. For a lost reply, repeat the original operation only if you
   still want it to run. Keep **all** original arguments, including
   `request_id` and, for a follow-up, `child_id` and `after_run`.
   If already admitted, it replays the receipt when access permits.
   A new ID can start more work.
4. Inspect children with `delegate_read` and `{}`. Each `latest_run`
   can change. The list omits the brief and request ID. To cancel
   a specific run, call `delegate_stop` with `child_id`, the intended
   receipt as `after_run`, and a new `request_id`. If the receipt
   is stale, check what changed before acting. Read the outcome
   even after `cancel_requested`.
5. For one follow-up on a live parent turn, verify that the latest
   run has an outcome and `resumable` is true. Call `delegate_send`
   with `child_id`, `after_run`, `brief`, and a new `request_id`.
   Keep peer or Manager fields such as `to` and `input_mode` out
   of the call. Use the new run receipt to read the reply.

For example, a Pi parent authorized to use Codex could start a review
with these arguments.

```json
{"harness":"codex","name":"Reviewer","brief":"Review the pending diff. Report defects with file and line. Leave the files unchanged.","request_id":"review-17"}
```

### Recover from a lost reply in Traditional mode

The private relay sends a call once. A lost reply can hide a change.
Read the current state before retrying. Changes need a live parent turn.

| Call | What to check |
| --- | --- |
| `notes_read` | Read both notes and the links with IDs. Only the human can set the human note through Evener. |
| `notes_agent_set` | Compare the agent note. Setting it replaces the text. |
| `urls_add`, `urls_remove` | Reusing a URL can change its label. Remove by ID. A second removal fails. |
| `task_list` | Pass `{}` to read. Repeating an addition or a note update can create duplicates. A reminder failure after commit leaves the change in place. |
| `memory_read`, `memory_search` | Specify `scope` as `personal` or `project`. Read `MEMORY.md` for the index. Search checks pages. Reads are text only. |
| `memory_write`, `memory_edit`, `memory_delete` | Read the page first. A write replaces it, an edit can apply twice, and deleting a missing page succeeds. Leave the generated index alone. |

For a disputed memory change, inspect `mcp-memory-audit.jsonl` in
the session directory on the host. An `attempt` without a `result`
leaves the outcome open. Verify the page.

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
