# Hook input and output reference

What a hook receives, what it may return, and where Evener differs from Claude. Declaring hooks is in `use_skill(skill_name="operating-evener", doc="references/hooks.md")`.

## Input

A command hook reads one JSON object on stdin. Parse it as JSON; never paste tool input into shell code.

```json
{
  "session_id": "01ABC...",
  "cwd": "/path/to/project",
  "hook_event_name": "PreToolUse",
  "tool_name": "Bash",
  "tool_input": { "command": "ls" },
  "tool_use_id": "call-123",
  "transcript_path": "/path/to/session.transcript.jsonl",
  "effort": { "level": "high" }
}
```

Empty fields are omitted. `permission_mode` is never sent. `agent_id` and `agent_type` appear only inside a subagent. `effort` is an object, while `CLAUDE_EFFORT` in the environment is the bare string. `tool_result` and `user_prompt` are old aliases for `tool_response` and `prompt`; use the latter.

| Event | Extra fields |
| --- | --- |
| `UserPromptSubmit` | `prompt` |
| `PostToolUse` | `tool_response`: the full, untruncated output |
| `PostToolUseFailure` | `error` (truncated model-facing text), `is_interrupt` (`false`), `duration_ms` |
| `PostToolBatch` | `tool_calls`: `tool_name`, `tool_input`, `tool_use_id`, `tool_response` (truncated), and `nested_calls` for tools run inside `run_code` (`tool_name`, `tool_use_id`, `args_preview`, `ok`, `duration_ms`, `error_code`, `launched_handle`) |
| `Stop` | `stop_hook_active`, `last_assistant_message` |
| `SubagentStart` | `agent_id`, `agent_type` |
| `SubagentStop` | `stop_hook_active` (always `false`), `last_assistant_message` (the child's last turn, not its report) |
| `StopFailure` | `error` (Claude error name), `error_details`, `last_assistant_message` |
| `PreCompact` | `trigger`, `custom_instructions` |
| `PostCompact` | `trigger`, `compact_summary` |
| `SessionEnd` | `reason` |
| `Notification` | `message`, `title`, `notification_type` |

A `prompt` handler gets the `$TOOL_INPUT`-style substitutions instead of this JSON.

## Output

- **Exit 0, no output:** success, no decision.
- **Exit 0, plain text:** reaches the model for `SessionStart` and `UserPromptSubmit`. Most other events show it to the user as a warning. `StopFailure`, `PostCompact`, and `SessionEnd` discard it.
- **Exit 0, JSON:** a decision, below.
- **Exit 2:** an event-specific block or error. JSON is ignored. The failure text is stderr, or stdout when stderr is blank.
- **Other non-zero:** a non-blocking error.

Evener keeps at most 1 MiB each of stdout and stderr. Larger output is cut in the middle, so a JSON decision that large is read as plain text.

```json
{
  "continue": true,
  "stopReason": "",
  "systemMessage": "shown to the user as a warning",
  "decision": "block",
  "reason": "why",
  "hookSpecificOutput": {
    "permissionDecision": "deny",
    "permissionDecisionReason": "why",
    "updatedInput": { "command": "ls -la" },
    "additionalContext": "extra context for the model"
  }
}
```

- `additionalContext` goes to the model inside a `<SYSTEM-REMINDER>`. `systemMessage` goes to the user, not the model.
- `decision: "block"` blocks where the event supports it, such as `Stop`, `SubagentStop`, and `PostToolBatch`.
- `PreToolUse` honors `permissionDecision` `allow` and `deny`. `ask` and `defer` are not honored: Evener has no permission prompt, so the tool runs and the user sees a warning. The older `decision: "approve"` or `"block"` with `reason` also works; `permissionDecision` wins.
- `updatedInput` rewrites the tool's arguments. The result is still validated and checked against policy.
- `suppressOutput` and `terminalSequence` do nothing.

To deny a tool call, print this and exit 0, or write the reason to stderr and exit 2:

```json
{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"Explain why"}}
```

## Exit 2 by event

| Event | Effect |
| --- | --- |
| `PreToolUse` | Blocks the call; the text becomes the tool's error result |
| `PostToolBatch` | Ends the turn before the next model call, with a user warning |
| `Stop`, `SubagentStop` | Prevents stopping |
| `UserPromptSubmit` | Does not block; the text goes to the model |
| `PreCompact`, `PostToolUse`, `PostToolUseFailure`, `Notification` | Does not block; the text goes to the model |
| `SessionStart`, `SubagentStart`, `PostCompact` | Does not block. Any non-zero exit becomes one warning to the user with the exit code and the first line of output (160 characters); the model sees nothing |
| `StopFailure` | Exit code and output ignored |
| `SessionEnd` | Output discarded |

For `SessionStart` text the model should read, exit 0.

## `continue: false`

It stops what the event guards, and `stopReason` shows to the user:

| Event | Effect |
| --- | --- |
| `PreToolUse` | The tool does not run; `stopReason` is its error result, seen by the model |
| `PostToolUse`, `PostToolUseFailure` | Ends the turn after results are saved |
| `Stop` | Ends the turn; `stopReason` replaces the reply |
| `SubagentStart` | The delegate does not launch |
| `SubagentStop` | Ends the delegate's run |
| `UserPromptSubmit`, `SessionStart` | Ends the turn before the first model request |
| `PostToolBatch` | Stops the loop |

`StopFailure`, `Notification`, `PreCompact`, `PostCompact`, and `SessionEnd` ignore it.

## Order around a tool call

`PreToolUse` runs first, on the raw arguments. Evener then applies `updatedInput`, validates the arguments, and checks policy. A call refused at that point (unknown tool, invalid arguments, policy, or a hook's deny) fires neither post event. Post hooks cannot undo a tool that ran. No hook can get past tool policy, a delegate's limits, or cancellation.

## Differences from Claude

- A non-zero shell exit is a successful tool call, so a failing `Bash` command fires `PostToolUse`, not `PostToolUseFailure`.
- `PreCompact` and `UserPromptSubmit` cannot block.
- `Notification` has one type, `warning`.
- `SessionStart` never fires with `compact`.
- `SessionEnd` sends `clear`, `prompt_input_exit` (a hub daemon shutting down an idle session), or `other`. `resume` and `logout` are never sent, and a session retired for idleness runs no `SessionEnd` hook.
- `Stop` and `SubagentStop` omit `background_tasks`, `session_crons`, and `agent_transcript_path`.
- `Stop`'s `stop_hook_active` is set after a hook blocks and cleared by the next tool call or turn.
- A blocking `SubagentStop` starts one continuation. It is not replayed after a restart.
- Matchers use Go RE2, and the comma, space, and hyphen exact-match rule applies to every event.
