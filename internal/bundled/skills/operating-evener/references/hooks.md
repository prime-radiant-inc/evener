# Hook reference

How to declare hooks: discovery, events, matchers, and handlers. Input, output, and exit codes are in `use_skill(skill_name="operating-evener", doc="references/hook-events.md")`. [Hooks](https://evener.org/docs/hooks.html) is the short guide for people.

A hook runs code on the user's machine without asking each time. It runs under the session's sandbox and grants no extra permissions.

## Where hooks live

Hooks ship only in plugins. A minimal one is two files:

`.claude-plugin/plugin.json`:

```json
{"name":"hello-plugin"}
```

`hooks/hooks.json`:

```json
{
  "hooks": {
    "SessionStart": [{
      "matcher": "startup",
      "hooks": [{
        "type": "command",
        "command": "printf",
        "args": ["%s\n", "{\"systemMessage\":\"hello-plugin startup hook ran\"}"]
      }]
    }]
  }
}
```

Load it with `--plugin-dir <dir>`, the `plugin_dirs` setting, or by installing the plugin. Evener reads hooks from the first of these:

1. A string `hooks` field in the manifest: a path to a hooks file, relative to the plugin directory.
2. An object `hooks` field in the manifest, read inline.
3. `hooks/hooks.json`.

The file holds `{"description": "...", "hooks": {<event>: [...]}}`, or the events at the top level with no wrapper. Each event maps to matcher groups; each group has a `matcher` and a `hooks` array of handlers.

Hook changes reach new sessions only. To stop a hook, leave the plugin out or disable it. Deleting a declaration does not stop a hook already running, and running sessions should end before its files are deleted.

## Events

| Event | When it fires | Matcher tests |
| --- | --- | --- |
| `SessionStart` | Before the first model turn | `startup`, `resume`, `clear` |
| `UserPromptSubmit` | After the user submits a prompt | Nothing |
| `PreToolUse` | Before a tool runs | Claude tool name |
| `PostToolUse` | After a tool succeeds | Claude tool name |
| `PostToolUseFailure` | After a tool fails | Claude tool name |
| `PostToolBatch` | After a round that ran tools, before the next model request | Nothing |
| `Stop` | Before a final reply settles | Nothing |
| `SubagentStart` | Before a delegate's first model request | Agent type |
| `SubagentStop` | After a delegate finishes, before it settles | Agent type |
| `StopFailure` | A turn ends on a provider or model failure | Claude error name |
| `PreCompact` | Before context compaction | `manual` or `auto` |
| `PostCompact` | After a compaction that changed something | `manual` or `auto` |
| `SessionEnd` | Terminal session close | `clear`, `prompt_input_exit`, `other` |
| `Notification` | A warning notification | `warning` |

Each is a subset of Claude's event; differences are in `hook-events.md`. Other Claude event names (such as `PermissionRequest`, `Setup`, `FileChanged`, `TaskCreated`) load with a warning and never fire.

The reply `Stop` hook can review a final result or an eligible
tool-free reply. A progress update offers no final result of its own.
Stop can still reconsider a previously blocked reply. A quiet wait
alone skips Stop, but a final reply in the same round can trigger
it. A newly posted `ask_user` question or an accepted
`send_and_await_answer` request bypasses it. Use `SessionEnd` for cleanup on terminal close. Evener skips that
hook on [idle retirement](hook-events.md).

## Matchers

Matchers test the **Claude** tool name. A matcher of `shell` or `read_file` is valid and silently never fires.

| Evener tool | Matcher |
| --- | --- |
| `shell` | `Bash` |
| `read_file` / `write_file` / `edit_file` | `Read` / `Write` / `Edit` |
| `grep` / `glob` | `Grep` / `Glob` |
| `delegate` | `Task` |
| `web_fetch` / `web_search` | `WebFetch` / `WebSearch` |
| `notebook_edit` | `NotebookEdit` |
| `ask_user` | `AskUserQuestion` |
| `use_skill` | `Skill` |

MCP tools keep their `<server>__<tool>` name, with no `mcp__` prefix.

Rules, in order:

1. Empty, omitted, or `*` matches everything.
2. Only letters, digits, `_`, `-`, `|`, `,`, and spaces: an exact name, or a list split on `|` or `,` with spaces trimmed. `Bash` does not match `BashOutput`; `Edit|Write` and `Edit, Write` match either.
3. Anything else is a Go RE2 regular expression, such as `memory__.*`. Lookbehind and backreferences are unsupported; such a matcher is skipped with a warning.

`UserPromptSubmit`, `Stop`, and `PostToolBatch` ignore any matcher. An agent type is a plugin agent's name such as `toolsmith:toolsmith`, or `subagent` for an unnamed delegate; there is no `general-purpose` alias. `StopFailure` error names are `rate_limit`, `overloaded`, `authentication_failed`, `oauth_org_not_allowed`, `billing_error`, `model_not_found`, `invalid_request`, `server_error`, and `unknown`.

## Handlers

| Field | Required | Meaning |
| --- | --- | --- |
| `type` | Yes | `command` or `prompt`. `http`, `mcp_tool`, and `agent` are skipped with a warning |
| `timeout` | No | Seconds. Default 60 for `command`, 30 for `prompt` |
| `if`, `statusMessage`, `async`, `asyncRewake` | No | Parsed but not acted on. An `async` hook runs synchronously |

Unknown fields are ignored.

### `command`

```json
{ "type": "command", "command": "${CLAUDE_PLUGIN_ROOT}/hooks/check.sh", "timeout": 30 }
```

The input JSON arrives on stdin. With no `args` (or an empty array), Evener runs `bash -c "<command>"`. With `args`, it runs `command` directly with those arguments and no shell, so `$HOME` stays literal and spaces need no quoting. `shell` may only be `bash`; any other value is an error.

A hook starts in the session's working directory, or at the root of its Git checkout when a sandbox is on. Inherited variables whose names contain `API_KEY`, `SECRET`, `TOKEN` (but not `TOKENIZ`), `PASSWORD`, or `CREDENTIAL` are removed from its environment. Evener sets `CLAUDE_PLUGIN_ROOT`, `PLUGIN_ROOT`, `CLAUDE_PROJECT_DIR` (the session's working directory), and `CLAUDE_EFFORT` when an effort level is configured. It does not set `CLAUDE_PLUGIN_DATA`, `CLAUDE_CODE_REMOTE`, or `CLAUDE_ENV_FILE`. `${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` also expand in `command` and `args`.

Background processes a hook starts are killed when it exits or times out.

### `prompt`

An LLM call, specific to Evener. It substitutes `$TOOL_INPUT`, `$TOOL_RESULT`, `$USER_PROMPT`, `$MESSAGE`, and `$TOOL_NAME` into the prompt and reads the reply like command output. `model` is optional; the session's model is the default. It costs a provider request each time it runs.

```json
{ "type": "prompt", "prompt": "Is `$TOOL_INPUT` safe to run? Reply with JSON.", "model": "openai/gpt-5.4-mini" }
```

## Checking a hook

Evener warns at load for an unknown event name, an event it does not fire, an invalid regex, a `mcp__server__tool` matcher, and an unsupported handler type. A handler with no `type`, or a malformed `hooks` array, is a load error.

A `[hook] <event>` line appears on stderr when hooks run. The quickest proof is a hook that returns a `systemMessage`, which shows as a warning. `/status` in the browser does not list hooks. If nothing appears, check the startup warnings, that the manifest loaded, and the matcher.

Warnings can include hook output and are not redacted, so hooks should not print secrets.
