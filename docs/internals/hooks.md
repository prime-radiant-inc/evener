# Hook internals

Runtime contracts behind hook execution. [Hooks](../hooks.md) describes the behaviour for users.

## Claude-compatibility contracts

All fourteen fired events are tier `claude-compatible-subset`. Each difference below is a deliberate runtime contract.

- **`PreCompact` cannot block compaction.** In Claude, exit 2 (or
  `decision: "block"`) blocks the compaction. In Evener the hook runs mid-fold,
  where aborting would mean unwinding an in-flight strategy, so Evener only
  parses and aggregates output and treats exit 2 as non-blocking.
  `UserPromptSubmit`'s exit-2 block is also not enforced; its failure text is
  delivered to the model instead.
- **A nonzero shell exit is success in Evener, so `PostToolUseFailure` does not
  fire for a failing `bash`.** Evener treats a nonzero shell exit as a normal
  tool result rather than a tool execution error, so the shell tool fires
  `PostToolUse` instead of `PostToolUseFailure` (whereas Claude fires
  `PostToolUseFailure`).
- **`Notification`'s only type is the Evener-native `warning`.** Evener emits one
  kind of notification, a model-facing diagnostic warning, so `notification_type`
  and the matcher target are `warning`. Claude's `permission_prompt`,
  `idle_prompt`, and other types never occur, and a matcher naming one never
  matches.
- **`SessionEnd` sends `clear`, `prompt_input_exit`, and `other`.** `clear` is a
  thread clear that replaced this identity; `prompt_input_exit` is a daemon
  shutdown that found the session provably idle (otherwise it downgrades to
  `other`); every other close sends `other`. `resume` and `logout` are in the
  vocabulary but never sent, because Evener has no boundary that proves them. A
  **retirement close runs no `SessionEnd` hook at all**.
- **The tool result fields are not all the same text.** `PostToolUse.tool_response`
  (and its `tool_result` alias) carries the untruncated full tool output from
  the event stream. Its two siblings send the truncated model-facing text:
  `PostToolUseFailure.error` carries the model-facing error output, and
  `PostToolBatch.tool_calls[].tool_response` carries the same truncated text.
  `PostToolUse`'s hook sees what actually happened, while the failure and batch
  hooks see what the model was told. A plugin that needs the two to agree should
  read `tool_response` from `PostToolUse` only for a successful call, where the
  truncation difference is the one to expect.
- **`terminalSequence` is parsed but has no delivery site.** A hook may return
  it; Evener carries it and never emits it.
- **`Stop` and `SubagentStop` omit `background_tasks`, `session_crons`, and
  `agent_transcript_path`.** Evener omits these fields rather than sending
  partial or fabricated values.
- **`SubagentStop`'s `stop_hook_active` is always `false`.** The field is present
  so a hook sees Claude's type rather than an absence.
- **Go RE2, not JavaScript, and the widened exact set applies to every event.**
  Matchers use Go RE2 (see [below](../../internal/bundled/skills/operating-evener/references/hooks.md#matchers)). The `,`/space/
  hyphen exact set has no per-event discriminator, so a `FileChanged` matcher
  (reserved) or a `StopFailure` matcher is exact in Evener where Claude uses its
  narrower set.
- **`PostCompact` fires only for a winning fold that actually compacted.** A
  request-time fold publishes on every model request whether or not a layer
  folded anything; the hook fires only when at least one staged compaction
  applied, and is skipped for a fold a newer one superseded.
- **`Stop`'s `stop_hook_active` is per turn.** A Stop hook that blocks sets the
  flag; the next tool call in the turn clears it; a new turn clears it. It never
  leaks across turns.
- **`continue: false` stops what each event guards.** The event-to-action map:
  `PreToolUse` stops the call — the tool never runs and `stopReason` becomes the
  call's error result, so it reaches the **model**; `PostToolUse` and
  `PostToolUseFailure` end the turn after the results are persisted; `Stop` ends
  the turn and its `stopReason` replaces the vetoed reply (note: a `communicate`
  call has already recorded and announced its reply by then, so a transcript
  served after reconnect still shows the vetoed text while the hook's reason
  becomes the turn's reply and user warning); `SubagentStop` ends the child run
  so no model turn follows for the hook's own reason (a delegate that owns
  managed jobs can still be driven by their finalization); `SubagentStart` keeps
  the child from launching; `UserPromptSubmit` and `SessionStart` end the turn
  before its first model request; `PostToolBatch` stops the round loop.
  `StopFailure`, `Notification`, `PreCompact`, `PostCompact`, and `SessionEnd`
  discard `continue: false`, as Claude discards it.
- **`SessionStart` model context survives a zero-turn restart.** A fresh
  native root with a writable transcript records startup reminders in order
  before the first prompt. Recording them starts no model turn. A hook that
  matches both `startup` and `resume` contributes once for each event: the
  first prompt after restore follows the saved startup context and then the
  new resume context. Without a successful write, the unrecorded reminders
  stay queued for the running session's first turn. A pending `continue: false`
  keeps the session resident and the reminders queued so a notification can
  consume them without taking the stop reserved for the first user prompt.
- **`SessionStart`'s `compact` matcher target has no production dispatch site.**
  `startup`, `resume`, and `clear` are dispatched; `compact` is recognized in
  the matcher vocabulary but nothing dispatches it, so a `compact`-matched
  `SessionStart` hook never fires.
- **`effort` is an object and is absent when unset.** Input JSON carries
  `{"level": "high"}`, not `"high"`, and omits the field entirely when no effort
  is configured. `CLAUDE_EFFORT` in the command environment stays the bare level
  string.

## Tool call order

```mermaid
flowchart LR
  Call[Tool call and raw arguments] --> Pre[PreToolUse hooks]
  Pre --> Merge[Merge updatedInput]
  Merge --> Schema[Validate final arguments]
  Schema --> Policy[Apply final execution policy]
  Policy --> Refused{Refused before execution}
  Refused -->|yes| Neither[Neither tool event fires]
  Refused -->|no| Tool[Execute tool]
  Tool --> Failed{Failed}
  Failed -->|no| Post[PostToolUse hooks]
  Failed -->|yes| PostFail[PostToolUseFailure hooks]
```

Evener decodes the call and best-effort parses its arguments for the pre-hook.
After applying any `updatedInput`, it validates the final arguments and checks
execution policy. Only an admitted call reaches the tool and a post-hook: a
success fires `PostToolUse`, a failure fires `PostToolUseFailure`, and a refusal
before execution (unknown tool, invalid arguments, policy, breaker park, a
`PreToolUse` deny) fires neither.

A `PreToolUse` hook can therefore rewrite arguments or deny the call, but it
**cannot** push an invalid or disallowed shape past validation and final policy —
those run on the post-hook input. `PostToolUse` runs after execution and cannot
undo a tool that already ran. A nonzero shell exit counts as success here, so a
`Bash` command that exits nonzero fires `PostToolUse` — see the
[caveats](#claude-compatibility-contracts).

## Ask boundaries and subagent stop

**`Stop` is not consulted at an ask-ending boundary.** When a round posts one or more
`ask_user` questions, the turn ends straight into the `awaiting` session state without
running `Stop` hooks — a pending, unanswered question is a stronger stop than a hook's
veto (a `Blocked` result would just force the model past its own unanswered questions).
`ask_user` is otherwise an ordinary tool: `PreToolUse` and `PostToolUse` still fire
around the call like any other.

`SubagentStop` runs once for a completed stable delegate generation before
terminal settlement. A blocking result starts one continuation; subtree stop
suppresses hook replay. A generation that a delegate's own job completion wakes
continues a delegate that already reported, so it dispatches the hook again only
when it produces an assistant turn, settles a report, or fails of its own; that
is why a completed job never reviews the same stop twice. Restart reconciliation
never replays this hook, the built-in communicate nudge, or final-round salvage.

## Tool name translation

Before matching, tool names are translated from Evener's canonical names to Claude names by `agent/internal/toolname`.

## Process handling and diagnostics

Each command hook runs in its own process group, and Evener reaps the entire
process group on exit, timeout, or cancellation so backgrounded descendants
cannot outlive the hook or hold its stdio pipes open.

Hook lifecycle event payloads carry metadata, not hook commands, environment
values, or stdout/stderr. Completed runs also record a sanitized error category
when relevant: `parse_error`,
`unsupported_event`, `unsupported_handler`, `invalid_matcher`, `timeout`,
`cancelled`, `command_error`, `prompt_error`, or `hook_blocked`.

