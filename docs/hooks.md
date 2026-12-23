# Hooks

Use a hook to run your own code at a point in a session: add context at startup, check or block a tool call, or react when the agent stops. Hooks ship in [plugins](plugins.md), run on the session host under its sandbox policy and grant no extra permissions.

Every field and edge case is in the [hooks reference](hooks-reference.md).

## Add and verify a startup hook

You need Evener with a [working provider](getting-started.md), `bash` on the session host, and the [example checkout](getting-started.md#optional-disposable-exercise). From the `evener-docs` directory, replacing `provider/model` with a model you have:

```bash
evener --model provider/model --sandbox read-only --plugin-dir ./docs/examples/extensions/hello-plugin "Reply briefly."
```

On stderr you should see a `[hook] SessionStart startup` line and a warning that says `hello-plugin startup hook ran`. The warning shows the hook ran. The command makes a real provider call and may incur charges. The read-only sandbox blocks writes to the checkout, but reads outside it are still possible.

To write your own, make a directory with these two files and pass it to `--plugin-dir`.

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

Start a new session after you change a hook. To stop using it, leave off `--plugin-dir` or disable the installed plugin. End running sessions before deleting files their hooks may still use. Deleting a declaration does not stop a hook that is already running.

If nothing appears, read the startup warnings, check that the manifest loaded and check the matcher. For tool hooks, [match `Bash`, not `shell`](#the-1-mistake-shell--bash).

## Check or block a tool call

Change the event to `PreToolUse` and the matcher to `Bash|Edit`. Your program gets the call as JSON on stdin. To deny it, print this and exit 0:

```json
{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"Explain why"}}
```

Writing the reason to stderr and exiting 2 does the same. `PostToolUse` can only observe: the tool has already run. Parse stdin as JSON and never paste tool input into shell code.

Hooks cannot bypass policy. No rewrite or decision gets past the effective tool policy, a delegate's capability limits, provider and model feature policy, or session cancellation. Rewritten input is still validated and checked.

## Hook reference

The rest of this page covers discovery, events, matchers, handlers and the input and output formats.

## How Evener discovers your hooks

Load plugins with `--plugin-dir` (repeatable) or install them. For each plugin directory, Evener reads hooks from the **first** of these it finds:

1. **A manifest-referenced path.** If the plugin manifest
   (`.claude-plugin/plugin.json`, or `.codex-plugin/plugin.json` as a fallback) has a `hooks`
   field that is a **string**, it is a path (relative to the plugin dir,
   `${CLAUDE_PLUGIN_ROOT}` expanded) to a hooks file.
2. **Inline manifest hooks.** If the manifest `hooks` field is a JSON **object**,
   it is parsed inline as the hooks config.
3. **The default file** `<plugin-dir>/hooks/hooks.json`.

Most plugins use the default file.

### File shape

The usual shape is an optional `description` plus a `hooks` object keyed by event name:

```json
{
  "description": "What this plugin's hooks do",
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash|Edit",
        "hooks": [
          { "type": "command", "command": "${CLAUDE_PLUGIN_ROOT}/hooks/check.sh" }
        ]
      }
    ]
  }
}
```

Events can also sit at the top level, with no `hooks` wrapper:

```json
{
  "PreToolUse": [
    { "matcher": "*", "hooks": [ { "type": "command", "command": "echo ok" } ] }
  ]
}
```

Either way, each event maps to an array of **matcher groups**, and each group has a `matcher` and an array of **handlers**.

## Which events Evener fires

Evener fires fourteen events. A hook on any other name never runs, and Evener [warns at load](#misconfiguration-warnings-loud-not-silent).

| Event | When it fires | Matcher target |
|---|---|---|
| `SessionStart` | before the first model turn | `startup`, `resume`, `clear`, `compact` |
| `UserPromptSubmit` | after a user prompt is submitted | none (any matcher is ignored) |
| `PreToolUse` | before a tool runs | Claude tool name |
| `PostToolUse` | after a tool runs and succeeds | Claude tool name |
| `PostToolUseFailure` | after a tool runs and fails | Claude tool name |
| `PostToolBatch` | after a round that executed tools, before the next model request | none (any matcher is ignored) |
| `Stop` | before the assistant/session stops | none (any matcher is ignored) |
| `SubagentStart` | before a delegate child run's first model request | child agent type |
| `SubagentStop` | when a delegate run finishes | child agent type |
| `StopFailure` | when a turn ends on a provider/model failure | Claude error name (`rate_limit`, `server_error`, `unknown`, …) |
| `PreCompact` | before context compaction | `manual`/`auto` |
| `PostCompact` | after a compaction that changed something | `manual`/`auto` |
| `SessionEnd` | at session teardown | session end reason (`clear`, `prompt_input_exit`, `other`) |
| `Notification` | on a user-visible notification | `notification_type` (`warning`) |

These behave like a subset of Claude Code's hooks; see the [differences](#claude-compatibility-caveats). A turn that ends because the agent asked you a question (`ask_user`) does not run `Stop`.

Other Claude events, such as `PermissionRequest`, `Setup`, `FileChanged` and `TaskCreated`, parse but never fire. A name Claude does not have either, such as `PreToolUze`, is reported as a likely typo.

### Claude-compatibility caveats

- **`PreCompact` cannot block compaction**, and `UserPromptSubmit` cannot yet block a prompt. Exit 2 is delivered to the model instead.
- **A failing shell command counts as success.** A nonzero exit from `bash` fires `PostToolUse`, not `PostToolUseFailure`.
- **`PreToolUse` honors `allow` and `deny`.** `ask` and `defer` are not supported: the tool runs and you get a warning.
- **`Notification` only has the type `warning`.** Claude's `permission_prompt`, `idle_prompt` and others never occur.
- **`SessionEnd` reasons are `clear`, `prompt_input_exit` (the daemon shut down while idle) and `other`.** A retired idle session runs no `SessionEnd` hook.
- **A `SessionStart` matcher of `compact` never fires.** `startup`, `resume` and `clear` do.
- **Tool output differs by event.** `PostToolUse.tool_response` is the full output. `PostToolUseFailure.error` and `PostToolBatch.tool_calls[].tool_response` are the shortened text the model sees.
- **`Stop` and `SubagentStop` omit `background_tasks`, `session_crons` and `agent_transcript_path`.** `SubagentStop.stop_hook_active` is always `false`.
- **`stop_hook_active` on `Stop` resets** at the next tool call or new turn.
- **`effort` is an object** (`{"level": "high"}`) and is left out when unset. `CLAUDE_EFFORT` is the bare string.
- **`terminalSequence` is read and ignored.**
- **`PostCompact` fires only when a compaction actually applied.**
- **Matchers use Go regular expressions**, and the exact-name rules apply to every event. See [Matchers](#matchers).

`continue: false` stops what the event guards: the tool call (`PreToolUse`, where `stopReason` becomes the call's error result), the turn (`PostToolUse`, `PostToolUseFailure`, `Stop`, `UserPromptSubmit`, `SessionStart`, `PostToolBatch`), or the delegate (`SubagentStart`, `SubagentStop`). `StopFailure`, `Notification`, `PreCompact`, `PostCompact` and `SessionEnd` ignore it. A `communicate` reply that `Stop` vetoes has already been recorded, so a reloaded transcript can still show it.

### When `PreToolUse` runs (input rewriting)

`PreToolUse` runs before the arguments are validated, so a hook can inspect or rewrite them with `updatedInput`. Evener then validates the result and applies execution policy. A call refused at that point (unknown tool, invalid arguments, policy, a `PreToolUse` deny) fires neither `PostToolUse` nor `PostToolUseFailure`.

## The #1 mistake: `shell` → `Bash`

Matchers test the **Claude** tool name. Evener's shell tool is **`Bash`** to hooks, so a matcher of `"shell"` never fires and reports no error.

| You want to match… | Evener canonical name | matcher you must write |
|---|---|---|
| the shell tool | `shell` | `Bash` |
| file reads | `read_file` | `Read` |
| file writes | `write_file` | `Write` |
| file edits | `edit_file` | `Edit` |
| grep / glob | `grep` / `glob` | `Grep` / `Glob` |
| starting a delegate | `delegate` | `Task` |
| web fetch / search | `web_fetch` / `web_search` | `WebFetch` / `WebSearch` |
| notebook edits | `notebook_edit` | `NotebookEdit` |
| asking the user a question | `ask_user` | `AskUserQuestion` |
| activating a skill | `use_skill` | `Skill` |

MCP tools keep their `<server>__<tool>` name in both vocabularies.

## Matchers

A matcher decides which targets a group's hooks fire for. Evener trims surrounding space, then applies these rules in order:

1. **Empty, omitted, or `"*"` → matches everything.**
2. **Only letters, digits, `_`, `-`, `|`, `,`, and spaces → exact name or a
   separator list.** `,` and `|` both separate alternatives, and surrounding
   whitespace is trimmed from each. `"Bash"` matches only `Bash` (not
   `BashOutput`). `"Edit|Write|MultiEdit"` and `"Edit, Write, MultiEdit"` both
   match exactly `Edit`, `Write`, or `MultiEdit`. `"code-reviewer"` matches the
   hyphenated name exactly rather than as a regex.
3. **Anything else → a Go RE2 regular expression.** `"memory__.*"` matches
   `memory__search` by regex.

Worked examples:

| Matcher | Target | Result |
|---|---|---|
| `""` / `"*"` | anything | match |
| `"Bash"` | `Bash` | match |
| `"Bash"` | `BashOutput` | **no** match (exact mode, not substring) |
| `"Edit|Write"` | `Write` | match (pipe-list) |
| `"Edit|Write"` | `Read` | no match |
| `"Edit, Write"` | `Write` | match (comma-list) |
| `" Edit , Write "` | `Edit` | match (alternatives are trimmed) |
| `"code-reviewer"` | `code-reviewer` | match (exact, hyphen allowed) |
| `"memory__.*"` | `memory__search` | match (regex) |
| `"memory"` | `memory__search` | **no** match (exact mode, no substring) |

Exact mode never matches a substring: `"memory"` does not match `memory__search`. Use `"memory__.*"` for a prefix. Claude treats commas, spaces and hyphens in `FileChanged` and `StopFailure` matchers differently; Evener applies these rules everywhere.

### Matcher targets by event

For the events Evener fires, the matcher is tested against:

- **Tool events** (`PreToolUse`, `PostToolUse`, `PostToolUseFailure`): the Claude tool name, or `<server>__<tool>` for MCP.
- **`SessionStart`**: `startup`, `resume`, `clear` or `compact`.
- **`SubagentStart`**, **`SubagentStop`**: the delegate's agent type. A plugin agent is its full name (`toolsmith:toolsmith`); an unnamed delegate is `subagent`. There is no `general-purpose` alias.
- **`StopFailure`**: the Claude error name: `rate_limit`, `overloaded`, `authentication_failed`, `oauth_org_not_allowed`, `billing_error`, `model_not_found`, `invalid_request`, `server_error` or `unknown`.
- **`PreCompact`**, **`PostCompact`**: `manual` (for `/compact`) or `auto`.
- **`SessionEnd`**: `clear`, `prompt_input_exit` or `other`.
- **`Notification`**: `warning`.
- **`UserPromptSubmit`**, **`Stop`**, **`PostToolBatch`**: no target. Any matcher is ignored and the hook always runs.

### Go RE2, not JavaScript regex

Claude uses JavaScript regular expressions; Evener uses Go's RE2, which has no lookbehind (`(?<=...)`, `(?<!...)`) or backreferences (`\1`). A matcher that uses them is invalid: Evener skips the hook and warns, naming the plugin, event and matcher.

## Handlers

Evener runs two handler types: `command` (a program) and `prompt` (a model call). The `http`, `mcp_tool` and `agent` types are skipped with a warning at load.

### Common handler fields

| Field | Meaning |
|---|---|
| `type` | Required: `command` or `prompt`. |
| `timeout` | Seconds. Default 60 for `command`, 30 for `prompt`. |
| `if`, `statusMessage` | Accepted and ignored. |

Unknown keys, including `once`, are ignored.

### The `command` handler

Evener runs the program, sends the [input JSON](#the-input-your-hook-receives) to its stdin and reads its [output](#what-your-hook-returns).

```json
{ "type": "command", "command": "${CLAUDE_PLUGIN_ROOT}/hooks/check.sh", "timeout": 30 }
```

#### Shell form vs. exec form

- **Shell form** (no `args`, or an empty list): runs `bash -c "<command>"`, so variables, globs and pipes work.
- **Exec form** (`args` given): runs the program directly. Arguments pass through unchanged, so paths with spaces need no quoting and `$HOME` stays literal.

```json
{ "type": "command", "command": "/opt/my plugin/check", "args": ["--mode", "strict"] }
```

`async` and `asyncRewake` are accepted, but the hook still runs synchronously.

#### Selecting the shell

`shell` applies to shell form and accepts only `"bash"` (the default). `"powershell"` and any other value are errors. With `args`, `shell` is ignored.

#### Command environment variables

Inherited variables whose names match `*KEY*`, `*SECRET*`, `*TOKEN*`, `*PASSWORD*` or `*CREDENTIAL*` are removed from a hook's environment, with or without a sandbox. Evener sets:

| Variable | Value |
|---|---|
| `CLAUDE_PLUGIN_ROOT` | your plugin's directory (absolute) |
| `PLUGIN_ROOT` | Evener-native alias of `CLAUDE_PLUGIN_ROOT` |
| `CLAUDE_PROJECT_DIR` | the session's working directory |
| `CLAUDE_EFFORT` | the session's reasoning-effort level, **only when configured** |

`${CLAUDE_PLUGIN_ROOT}` and `${PLUGIN_ROOT}` are also expanded in `command` and `args`. An inherited `CLAUDE_EFFORT` is always removed. `CLAUDE_PLUGIN_DATA`, `CLAUDE_CODE_REMOTE` and `CLAUDE_ENV_FILE` are not set. When a hook exits, times out or is cancelled, Evener kills its whole process group, including background children.

### The `prompt` handler (Evener-native sugar)

A `prompt` handler sends a prompt to a model and reads the reply the same way as command output. It substitutes `$TOOL_INPUT`, `$TOOL_RESULT`, `$USER_PROMPT`, `$MESSAGE` and `$TOOL_NAME`. It costs a model call. `model` is optional; the session's model is the default. Claude's `$ARGUMENTS` and `{ok, reason}` forms are not supported.

```json
{ "type": "prompt", "prompt": "Is `$TOOL_INPUT` safe to run? Reply with JSON.", "model": "openai/gpt-5.4-mini" }
```

## The input your hook receives

A command hook reads a single JSON object on stdin. The fields Evener populates:

```json
{
  "session_id": "01ABC...",
  "cwd": "/path/to/project",
  "hook_event_name": "PreToolUse",
  "tool_name": "Bash",
  "tool_input": { "command": "ls" },
  "tool_use_id": "call-123",
  "tool_response": "…",
  "transcript_path": "/path/to/session.transcript.jsonl",
  "effort": { "level": "high" },
  "prompt": "…",
  "message": "…",
  "reason": "…",
  "agent_id": "01ABC…",
  "agent_type": "toolsmith:toolsmith",

  "tool_result": "…",
  "user_prompt": "…"
}
```

Empty fields are left out. `agent_id` and `agent_type` appear only inside a delegate. `tool_result` and `user_prompt` are older aliases; use `tool_response` and `prompt`. `permission_mode` is never sent.

Event-specific fields, all omitted when absent:

| Event | Fields |
|---|---|
| `PostToolUseFailure` | `tool_name`, `tool_input`, `tool_use_id`, `error` (the model-facing text), `is_interrupt` (`false`), `duration_ms` |
| `PostToolBatch` | `tool_calls`: `[{tool_name, tool_input, tool_use_id, tool_response, nested_calls?}]`, where each `nested_calls` entry summarizes a settled nested host tool call executed inside an outer `run_code` cell: `{tool_name, tool_use_id?, args_preview?, ok, duration_ms?, error_code?, launched_handle?}` |
| `StopFailure` | `error` (a Claude error name), `error_details` (status/code when known), `last_assistant_message` (the failure text the conversation shows) |
| `Stop` | `stop_hook_active`, `last_assistant_message` (the reply the turn is about to deliver) |
| `SubagentStop` | `stop_hook_active` (always `false`), `last_assistant_message` (the child's last assistant turn, not the delivered report) |
| `PreCompact` | `trigger`, `custom_instructions` (omitted when the fold carried none) |
| `PostCompact` | `trigger`, `compact_summary` |
| `SessionEnd` | `reason` |
| `Notification` | `message`, `title`, `notification_type` (`warning`) |
| `SubagentStart` | `agent_id`, `agent_type` |
| all | `effort` (`{"level": …}`) when configured |

## What your hook returns

Evener reads stdout, stderr and the exit code.

- **Exit 0, no output:** success, no decision.
- **Exit 0, plain text:** goes to the model for `SessionStart` and `UserPromptSubmit`, and to you as a warning for most other events. `StopFailure`, `PostCompact` and `SessionEnd` discard it.
- **Exit 0, JSON:** read as a decision (below). JSON is only read on exit 0.
- **Exit 2:** blocks or reports, depending on the event ([table](#exit-codes-per-event)). The message is stderr, or stdout if stderr is empty.
- **Other exit codes:** a non-blocking error.

Evener keeps at most 1 MiB each of stdout and stderr, dropping the middle. JSON that large is read as plain text. The exit code still counts.

The output JSON Evener reads (exit 0):

```json
{
  "continue": true,
  "suppressOutput": false,
  "systemMessage": "shown to the user as a warning message",
  "terminalSequence": "",
  "decision": "block",
  "reason": "why (with decision:block)",
  "hookSpecificOutput": {
    "permissionDecision": "allow|deny|ask|defer",
    "permissionDecisionReason": "why",
    "updatedInput": { "command": "ls -la" },
    "additionalContext": "extra context for the model"
  }
}
```

- `continue: false` stops the guarded action (see [caveats](#claude-compatibility-caveats)). `stopReason` is shown to you, or to the model for `PreToolUse`.
- `additionalContext` goes to the model inside a `<SYSTEM-REMINDER>`.
- `systemMessage` is shown to you as a warning and is not sent to the model.
- `decision: "block"` blocks where the event supports it, such as `Stop`, `SubagentStop` and `PostToolBatch`.
- For `PreToolUse`, `permissionDecision` takes `allow` or `deny`, with `permissionDecisionReason`. The older top-level `decision: "approve"` or `"block"` with `reason` also works. `updatedInput` replaces the tool arguments.
- `suppressOutput` and `terminalSequence` are accepted and do nothing.

### Failed `SessionStart` hooks

When a `SessionStart`, `SubagentStart` or `PostCompact` hook exits nonzero, including 2, the model sees none of its output. You get one warning line with the event, plugin, matcher, exit code and the first line of output:

```
SessionStart hook my-plugin failed (exit 2): /path/to/hook.sh: permission denied
```

A hook that could not start or timed out reads `failed to run` with the error. To tell the model something from `SessionStart`, exit 0 and print plain text or `additionalContext`.

### Exit codes per event

| Event | What exit 2 does |
|---|---|
| `PreToolUse` | Blocks the call. The message becomes the tool's error result. |
| `PostToolBatch` | Ends the turn before the next model call. The message (or JSON `reason`) is shown to you and recorded as a steering message. |
| `Stop` | Keeps the agent going. |
| `SubagentStop` | Keeps the delegate going. |
| `UserPromptSubmit`, `PreCompact` | No block. The message goes to the model. |
| `PostToolUse`, `PostToolUseFailure`, `Notification` | No block. The message goes to the model. |
| `SessionStart`, `SubagentStart`, `PostCompact` | No block. You get a [one-line warning](#failed-sessionstart-hooks). |
| `StopFailure`, `SessionEnd` | Ignored. |

## Misconfiguration warnings (loud, not silent)

Broken declarations show up as `[warning]` lines in the CLI and warnings in the web app:

- An unknown event name, or a Claude event Evener does not fire.
- An invalid regular expression. The hook is skipped.
- A matcher in Claude's `mcp__<server>__<tool>` form. The hook loads but should use [`<server>__<tool>`](mcp.md#tool-names-failures-and-teardown).
- An unsupported handler type (`http`, `mcp_tool`, `agent`). The handler is skipped.

A handler with no `type`, or a malformed `hooks` array, is a load error that names the file, event, matcher and handler position.

Warnings can contain hook output: a failed `SessionStart` warning includes its first line, and `systemMessage` text is free-form. Neither is redacted. Keep secrets out of hook output, and check warnings and transcripts before you share them.
