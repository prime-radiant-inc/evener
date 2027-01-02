# Subagent runtime contracts

Use this page to understand what survives a delegate run, how reports reach the
parent, and which runtime policies apply to child sessions. For tool parameters,
start with [Job control](job-control.md); for remote clients, use
[Integrations](../integrations.md). These contracts track main.

## Read a delegate result correctly

A delegate is a durable conversation identified by `dlg_...`, not a shell job.
It can run, report, become idle and run again when its owner sends new input.
Its internal generation is not another public handle. Keep the stable delegate
ID for control and the session transcript reference for evidence.

Completion of one generation does not prove that the requested work is correct.
Read the terminal message, structured output and cited artifacts, then perform
the task's acceptance check. A detailed terminal message can differ from its
structured summary; do not discard either. Failed, cancelled or exhausted runs
are not successful reports. The report-preservation section below defines the
accepted capture and recovery behavior.

An idle delegate is still available for follow-up. A stop request instead
cancels its subtree. Do not infer cancellation from a disconnected client or
confuse a metadata-only status read with consumption of a result packet.

This reference covers shipped runtime policy for delegates, plugins, hooks,
helpers, and lineage. See [job control](job-control.md) for tool parameters,
results, allowance, and availability; [architecture](architecture.md) for runtime
mechanics; and the [stable delegate model](../subagent-management/11-delegate-resource-model.md)
for the lifecycle contract. Earlier [design specs](../subagent-management/) are
historical proposals, not current behavior. Source citations use paths and
symbols so readers can locate the implementation after line numbers change.

Stable attention drives revalidate transcript-owned pending IDs after claiming
the retained child for a start (`Session.driveDelegateAttention`). A delayed
drive cannot reserve an ID an intervening generation already consumed and
finished. A start already accepted into the transcript retains its exact
reservation and generation across a failed delegate-journal commit; retry does
not create a second marker or generation. Parents continue to drive the child's
attention, and fresh owner work remains admissible after the attention settles.

The [manager](../../agent/subagent_manager.go) holds its traced lock while
the [child registry](../../agent/internal/supervision/children/registry.go)
selects and binds the winning runtime before publishing it. Callers release
the lock before [waiting for reconstruction](../../agent/internal/supervision/children/reconstruction.go)
or closing a child.

Under the [controller lock](../../agent/delegate_tree_start.go),
[`children.Generation`](../../agent/internal/supervision/children/generation.go)
checks the lease against the open run and consumes the exact input claim even
when a Stop prevents the runtime from becoming ready.
[Completion evidence](../../agent/internal/supervision/children/completion.go)
is independent of delivery. An existing terminal result takes precedence. In
its absence, an attention-only run can finish with a recorded no-action
decision; other runs need a prompt to report.

## Delegate report preservation

A successfully reported generation's terminal packet `message` is the accepted
terminal `communicate.content`, with communicate's existing trimming and
`output.message` fallback. Its structured result remains separate, including a
different summary, data, artifacts, or a custom-schema value. Both come from the
same accepted capture under the session lock
(`delegateTerminalRunInputs.captureCommunicateReport`, `agent/subagents.go`).
Competing terminal calls cannot replace that capture. Failed, cancelled,
exhausted, and unreported runs retain their diagnostic result semantics, and
root-session return values and `communicateOutput` keep their structured-output
semantics.

Settlement persists an immutable terminal packet. Owner notifications and
synchronous results consume that packet, and journal recovery reuses it across
both prepared-before-settlement and settled-but-undelivered windows. Recovery
does not ask the child to report again or allocate a new generation or delivery
identity (`delegateTreeController.Reconcile`, `agent/delegate_tree_restore.go`,
and `deliverDelegatePacket`, `agent/delegate_delivery.go`). Existing receipts,
storage limits, and preview bounds still apply. This contract neither changes
notification timing nor reconstructs detailed reports absent from historical
packets.

A failed generation with reason `ended_without_report` carries a
`silent_failure` object in its terminal packet metadata
(`delegateRunDiagnostics`, `agent/subagents.go`). It records the final accepted
provider attempt's normalized finish reason, whether that response had no text
and no tool calls, that attempt's own token usage snapshot (distinct from the
run's cumulative usage), whether the runtime delivered its one missing-report
reminder, and whether an earlier turn exhausted the in-turn empty-response
retry budget before the reminder masked that error. Reporting, exhausted,
cancelled, and `run_error` finishes, and packets written before the field
existed, omit it. Completed provider responses expose no HTTP status at this
layer, so the record carries none.

## Effective capability policy

The roster and delegate creation use the same
[`subagentToolGrant`](../../agent/subagents.go) to resolve a role's tools.
The roster shows what the current session grants by default: one fewer
delegation level than the parent, no isolation and no inline tool selection.
Creation uses the child's resolved allowance, isolation and inline selection.
Check three sources for what a child can call.

1. The [`agent_type` description](../../agent/session_tool_definitions.go)
   summarizes the role for a default grant in the current session.
   The frozen `<available_agents>` prompt lists roles and tasks.
   The [`delegate` schema](../../agent/internal/tool/definitions.go)
   exposes `delegation_allowance` only when the caller has at least
   two levels left. It accepts neither `grant_tools` nor `tools`.
   The internal inline delegate path can narrow tools.
2. [`delegateEffectiveToolNameCeiling`](../../agent/delegate_create.go)
   computes the names to record. The `tools` returned on creation
   come from that ceiling. [`baseSubagentToolPolicy`](../../agent/subagents.go)
   adds `task_list`, `compact_context`, `use_skill`, `job_list`,
   `job_status`, `job_stop`, and `job_watch` to a role's explicit list.
   The ceiling accounts for registrations, the result tool, output
   recovery, and the granted allowance. An inline caller's `tools`
   selection narrows the grant before the session records which tools
   are unreachable. The ceiling excludes manager-only tools. In a
   shared workspace it can exclude CLI-only MCP tools
   when fresh evidence shows the child cannot reach them.
3. The [child session](../../agent/session_init.go) builds its own
   registry. `effectiveChildToolCeiling` can readmit a tool excluded
   for reachability if the child registers it. Role and inline caller
   restrictions remain in force. [`Registry.Restrict`](../../agent/internal/tool/registry.go)
   preserves the result tool. A removed tool cannot run, even through
   a stale call. A tool with a deferred schema can still be callable.

`tools: all` follows these rules. A delegate cannot ask the user,
add or remove session URLs, or save memory. With zero allowance it
also loses `delegate`, `model_list`, and `manage_worktree`. It can
still watch its own jobs if `job_watch` is available. A positive
allowance permits delegation only within the role's tool policy.
See [delegation allowance](job-control.md#delegation-allowance-recursive-delegation).

[Tool preparation](../../agent/internal/toolexec/prepare.go) and the
[delegate registry check](../../agent/internal/supervision/delegatetree/delegate_tool.go) share the
[sandbox guard](../../agent/internal/supervision/delegatebox/request.go).
Preparation rejects unavailable controls before argument repair can drop them.
The [delegate sandbox policy](../../agent/internal/supervision/delegatebox/role.go)
checks each request against the parent's limits and the child's tool ceiling.
[Restore](../../agent/internal/supervision/delegatebox/restore.go) checks the
saved policy and derives any missing [read-only boundary](../sandboxing.md#delegates)
on the current host. The [session](../../agent/sandbox_delegate.go) owns the
execution environment, sandbox wrapper and scratch directory.

Once a session or subtree starts closing or stopping,
[`delegateTreeController`](../../agent/delegate_tree_controller.go)
and [`delegateRuntime`](../../agent/delegate_tree_controller.go) block new
child, model, and shell work beneath it.

Not yet centralized (these hold today via code ordering / per-feature resolution, not a
single enforced gate — see `subagent-management/10-runtime-contracts.md` Contract 1 for
the target): policy immutability after a tool execution starts is a property of the
sequential `PreToolUse → execute → PostToolUse` path, not a frozen-policy token; an
agent definition naming an **unknown MCP tool** yields a silently-absent tool (a forged
call later gets unknown-tool) rather than a deterministic spawn-time error; and an agent
definition naming an **unsupported provider feature** is resolved/overridden rather than
rejected with a policy error. A delegate starts with the healthy subset of its MCP
servers, even if that set is empty. A malformed explicit file or inline
spec can still stop session construction. The [MCP runtime](mcp.md#tool-names-failures-and-teardown)
describes config ownership, parallel startup, diagnostic delivery,
registration rollback, and the distinct retries for a first connection
and a dropped transport.

## Plugin and agent loading

### From manifest to role catalog

Start with the [role example](../plugins.md#add-a-delegate-role).
Check the following boundaries when changing the loader.

1. [`ParseManifest`](../../agent/plugin/plugin.go) decodes typed
   fields such as `version` and `keywords`, leaves `author` and
   component declarations as raw JSON, and ignores unknown keys.
   The plugin name must match `^[a-z0-9]+(-[a-z0-9]+)*$`. The loader
   tries `.claude-plugin/plugin.json` first. Only its absence permits
   `.codex-plugin/plugin.json`. In the session's `LoadAllFailSoft`
   pass, the first valid manifest reserves the name even if a later
   step, such as hook parsing, fails. Check which directories the
   launcher passed in before diagnosing a duplicate.
2. `resolveComponentDirs` supplements the default `agents/` directory
   with a string path or the string elements of an `agents` array.
   It joins paths to the plugin directory without enforcing containment.
   `componentMarkdownFilesWithReadSet` accepts individual `.md` files
   or immediate `.md` children, skips missing paths, and propagates
   directory read errors. [`discoverPluginAgents`](../../agent/plugin/agents.go)
   records individual read and parse failures in `SkippedComponents`.
   A session can use the other roles. Installation checks for skipped
   components.
3. The last successfully parsed definition of `plugin:role` wins
   within a plugin. `exposedAgentCatalogKey` gives `coordinator-workflow`
   roles bare names based on the manifest name. Inspect
   [the session tool definitions](../../agent/session_tool_definitions.go)
   for the `agent_type` choices. `selectSubagentModel` requires
   positive delegation allowance and looks up a nonempty, trimmed
   `agent_type` exactly. An unknown role stops the launch.
4. In normal session discovery, `discoverPluginMCPConfigsWith` merges
   `.mcp.json` and then inline `mcpServers`. A parse error in one
   layer produces `MCPConfigWarnings` and can leave the other layer
   usable. The loader prefixes server names with `plugin_<plugin>_`.
   Logout uses separate rules to avoid removing the wrong credentials.

### What a role file controls

[`ParseAgent`](../../agent/plugin/agents.go) requires nonempty strings
for `name` and `description`. It accepts whitespace, names outside
the plugin naming pattern, unknown fields, and empty bodies. Empty
or non-string `model` and `color` fields default to `inherit` and
`blue`. Discovery expands `${PLUGIN_ROOT}` and `${CLAUDE_PLUGIN_ROOT}`
in the body. For a blank role body, `delegateRole` falls back to the
`subagent` prompt. Check these fields when reviewing a plugin.
There is no `evener plugin validate` command.

- **Tools.** A string or string list can name tools. The scalar form
  also accepts comma-separated names or `all` (case-insensitive).
  `*` and list entries of `all` fail. Empty entries disappear.
  `ImportClaudeToolName` maps names such as `Skill` to `use_skill`.
  An empty set leaves defaults in effect. `all` still obeys the
  [child's capability policy](#effective-capability-policy).
- **Skills.** Supply strings in a list or a comma-separated string.
  The parser drops blank entries. [Delegate creation](../../agent/delegate_create.go)
  stops if it cannot persist a skill operation ID. It skips failed
  activations and empty content, and freezes the catalog names,
  rendered bodies, and metadata of the remaining preloads. The
  [child checks availability](skills.md#role-preloads-in-child-sessions)
  against its own tools at startup and on restore. Check the actual
  prompt. A valid saved prompt can retain instructions even after
  the preload record disappears.
- **Tasks.** Supply a list of objects. The parser copies string fields
  and validates string `reasoning_effort` values. It can accept a
  missing title or prompt. [`ExpandParentTasks`](../../agent/task/task_store.go)
  replaces every `insert: parent_tasks` marker with the caller's
  nonempty list, or appends that list if no marker exists. An empty
  list leaves all templates intact, including markers. When populating
  an empty store, `PopulateFromTemplates` defaults an empty type to
  `implement` and starts the first task. A shared store precludes
  supplying a nonempty `task_list`.

### Choosing a delegate model

A role can change the child's provider and billing account. The parent
keeps its own profile. [`selectSubagentModel`](../../agent/subagent_manager.go)
chooses before sandbox setup, worktree creation, and child startup.

1. Try the trimmed role preference unless empty or exactly `inherit`.
   If it succeeds, ignore even an invalid explicit `model` in the call.
2. Otherwise resolve the caller's nonblank `model` with
   `resolveProfileForRef` and [`resolveModelSwitchTarget`](../../agent/session_model_switch.go).
   Resolution or membership errors stop the launch. A listing failure
   alone can still allow this explicit choice.
3. With no explicit fallback, inherit the current profile.

For a role preference, [model selection](../../agent/internal/model/selection.go) passes a slash reference
with a known instance prefix to the session resolver. A slash can also
belong to a model ID the current instance serves. See
[profile resolution](../../agent/provider/profile.go) before assuming
that a prefix forces a switch.

For other references, [the registry](../../llm/registry/resolve.go)
checks `ServesModel` on the current instance first, even if the hub
excluded it from discovery. `FindModel` searches enabled instances
without a network request, in `default_order` and then by name.
Prefer the current instance if present, else take the first match.
A failed check on that candidate goes to fallback. Evener doesn't
try every instance in turn.

This rule keeps a foreign role hint such as `sonnet` out of a request
to a Kimi model when no instance serves the hint. The selector has no
fixed mapping from `sonnet`, `opus`, or `haiku` to Claude versions.
A configured instance can serve a matching ID, including a custom one.

| Check in `resolvePluginAgentModel` | Result |
| --- | --- |
| No registry match for an unqualified ID | `unavailable` before listing |
| Profile resolution fails | `unresolvable` |
| Same instance and model as the parent | Reuse the parent without listing |
| `client.Models` returns an error, even with fallback rows | `unverified` |
| A usable listing omits the model | `unavailable` |
| A usable listing includes the model, or an error-free listing has `Usable == false` | Accept the candidate and try `client.Resolve` for metadata |

The listing uses the caller's context with a two-second
[metadata timeout](../../agent/session_model_switch.go) and the
adapter's listing timeout policy. `liveModelFor` compares IDs,
allowing whitespace and case differences. A family name alone
cannot match a dated ID. Acceptance doesn't guarantee a successful
provider call.

### Evidence and recovery

`fork_context` requires the parent's instance and model. After that
check, a rejected role preference with a valid fallback produces
the diagnostic `plugin agent model unavailable`. Its message names
the plugin, role, request, reason, active instance, and chosen
`instance/model`. This warning bypasses notification hooks and can
precede a later launch failure. Check the delegate's startup status.
The [tool result](../../agent/internal/supervision/delegatetree/delegate_tool.go) can include
`model` and the warning text in `warnings`. Size limits can omit both.

The returned model identifies the primary. Delegate creation also
copies the parent's `model_fallbacks` into the child configuration.
[Session initialization](../../agent/session_init.go) checks these
against the child's profile. An incompatible prompt and tool surface
can prevent startup. Even with `fork_context`, an
[eligible provider error](../../agent/session_model_call.go) can send
a request and history to a different instance on the same surface.
Inspect the attempts before attributing a response or its cost.

The descriptor saves the winning request in `RequestedModel` (empty
for inheritance), plus `ResolvedProfileID` and `ResolvedModel`.
[Restoration](../../agent/delegate_create.go) uses the recorded
target. Editing a role file does not rerun preference selection or
replace the frozen prompt, preloads, tool ceiling, or task templates.

Run the [selection tests](../../agent/subagent_hooks_model_test.go)
for precedence, cross-instance resolution, upstream namespaces,
listing failures, and exact membership. Keep the Kimi regression
in [`TestSpawnAgent_PluginModelAvailability`](../../agent/plugin_integration_test.go)
when changing how the child receives the selected model.

## Lifecycle hooks (Claude-compatible subset)

Evener fires a tested subset of the Claude hook contract; the rest is recognized but
reserved. (`agent/plugin/hooks.go`, `agent/internal/hooks/`.)

- **Fourteen events fire:** `SessionStart`, `UserPromptSubmit`, `PreToolUse`,
  `PostToolUse`, `PostToolUseFailure`, `PostToolBatch`, `Stop`, `SubagentStart`,
  `SubagentStop`, `StopFailure`, `PreCompact`, `PostCompact`, `SessionEnd`,
  `Notification` (`validHookEvents`, `agent/plugin/hooks.go:64-79`). The full
  ~30-name Claude vocabulary is recognized as `reserved-placeholder` — parsed,
  diagnosed, never fired (`recognizedClaudeEvents`); unknown names are bucketed
  separately and warned loudly at load.
- **Discovery:** inline manifest object, manifest string path, else default
  `<dir>/hooks/hooks.json`; both wrapper (`{description?, hooks:{}}`) and direct
  (events-at-top) JSON shapes parse.
- **Matchers** (`agent/internal/hooks/matcher.go`): empty/`*` = all; the set
  `[A-Za-z0-9_|,\- ]` = exact name or a separator list (`|` or `,`, alternatives
  trimmed); otherwise Go RE2. `Bash` does not match `BashOutput`. Matchers run
  against the **Claude** tool name (`shell` → `Bash`); MCP tools are the exception —
  matchers see their registered `<server>__<tool>` name, with no `mcp__` prefix
  (see [MCP tool names](../mcp.md#tool-names-failures-and-teardown)). An invalid regex is skipped
  and diagnosed once at load, not per dispatch.
- **Matcher targets by event:** tool events (`PreToolUse`, `PostToolUse`,
  `PostToolUseFailure`) match the Claude tool name (MCP tools: their registered
  `<server>__<tool>` name); `SessionStart` matches
  `startup`/`resume`/`clear`/`compact`; `SubagentStart`/`SubagentStop` match the
  child agent type (the same value as the input's `agent_type`); `StopFailure`
  matches the Claude error name; `PreCompact`/`PostCompact` match `manual`/`auto`;
  `SessionEnd` matches `clear`/`prompt_input_exit`/`other`; `Notification` matches
  `notification_type` (always `warning`). `UserPromptSubmit`, `Stop`, and
  `PostToolBatch` have no matcher target; `Stop` and `PostToolBatch` ignore a
  configured matcher entirely.
- **Handlers:** only `command` and `prompt` execute; `http`/`mcp_tool`/`agent` are
  reserved and skipped-with-diagnostic. `command` supports shell-form (`bash -c`) and
  exec-form (`args`); `${CLAUDE_PLUGIN_ROOT}`/`${PLUGIN_ROOT}` expand in command/prompt/
  args; the runner starts the command in the session's working directory (the
  worktree root under a sandbox) and sets `CLAUDE_PLUGIN_ROOT`, `PLUGIN_ROOT`,
  `CLAUDE_PROJECT_DIR`, and `CLAUDE_EFFORT` (only when configured). It does not set `CLAUDE_CODE_REMOTE`
  or `CLAUDE_PLUGIN_DATA`. `prompt`
  is evener-native sugar that runs an LLM call with
  `$TOOL_INPUT/$TOOL_RESULT/$USER_PROMPT/$MESSAGE/$TOOL_NAME` substitution.
- **`PreToolUse` runs before registry schema validation**, can rewrite the tool input
  (`applyUpdatedToolInput`, applied before execution), and can deny (short-circuits the
  call). `allow`/`deny` with `permissionDecisionReason` are honored, including the
  deprecated `approve→allow`/`block→deny` mapping (preferred keys win); `ask`/`defer` are
  recognized but **not** honored (the tool proceeds with a diagnostic).
- **Exit-code 2 blocks only for `PreToolUse`, `Stop`, `SubagentStop`, `PostToolBatch`**
  (`agent/internal/hooks/exitcode.go` `exitBehavior`); every other event is non-blocking.
  JSON output is parsed only on exit 0; on exit 2 stdout is treated as stderr and JSON is
  ignored.
- **Output routing:** `additionalContext` goes to the model (wrapped as a system
  reminder); `systemMessage` goes to the user only — distinct channels (`routeOutput`).
- **Verification:** inspect startup warnings for load errors and use the
  [startup-hook example's explicit warning](../hooks.md#add-and-verify-a-startup-hook)
  to confirm execution. Browser `/status` opens Overview's About tab, not a hook
  tier/count display.

Known gaps (stated so you don't over-trust the compat surface): **`UserPromptSubmit` does
not enforce the exit-2 block** even though Claude's contract blocks it, and
**`PreCompact` cannot block compaction at all** (a deliberate non-goal); a nonzero shell exit is success in
evener, so `PostToolUseFailure` does not fire for a failing `Bash`; `SessionEnd` sends
only `clear`/`prompt_input_exit`/`other`, and a retirement close runs no `SessionEnd`
hook; `Notification`'s only type is `warning`; `Stop`/`SubagentStop` omit
`background_tasks`, `session_crons`, and `agent_transcript_path`; and
`suppressOutput`/`terminalSequence` are **parsed but have no consumer**.
`continue:false` stops the action each fired event guards — the call, the turn, the
child run, the prompt, or the round loop — and only `StopFailure`, `Notification`,
`PreCompact`, `PostCompact`, and `SessionEnd` discard it. Its `stopReason` reaches
the user as a warning except on `PreToolUse`, where it becomes the tool call's
error result and reaches the model. `if`/`async`/`statusMessage`
and the `http`/`mcp_tool`/`agent` handlers
are parsed-but-inert. See `hooks.md` for the full caveat list and
`subagent-management/07-lifecycle-hooks-claude-compat.md` for the reserved set.

## Events and diagnostics

- **Typed lifecycle payloads** (`agent/events/payloads.go`): `JOB_STARTED` and
  `JOB_FINISHED` carry only shell `job_id` / `job_type="shell"` state.
  `DELEGATE_UPDATED` carries the immutable stable delegate snapshot keyed by
  `delegate_id`, with its monotonic projection revision. The emitting session's
  ID rides on the envelope (`SessionEvent.SessionID`). Model-facing shell and
  delegate notifications remain separately typed; see
  [`job-control.md`](job-control.md).
- **Warnings are first-class and surfaced, never silent.** `WarningData`
  (`agent/events/payloads.go`), carried on the `EventWarning` event, flows on the session
  event stream that clients consume; emitting paths include plugin hook-config
  warnings (built in `agent/session_plugins.go`, emitted via `emitDiagnosticWarning`) and
  delegate task-seed failures (`agent/subagents.go`). A warning with no display surface
  is treated as a bug.
- **Policy denials.** Check the requested allowance and the caller's
  ownership of the target when the delegate controller refuses an
  operation. Check the role and child tool policy for a missing tool.
- **Compatibility gaps are reported, not half-accepted.** Recognized-but-unsupported and
  unknown hook events are recorded (`Instance.UnsupportedHooks`/`UnknownHooks`) and turned
  into load-time warnings; reserved handler fields are captured for diagnostics rather
  than treated as working.

**Do not assume warnings are secret-safe.** Hook lifecycle event payloads contain
metadata, not hook commands, environment values, or stdout/stderr. Free-form
warnings have a different contract: a failed `SessionStart` warning includes the
first non-empty line of stderr, or stdout when stderr is empty, truncated to 160
characters plus an ellipsis if longer (`agent/internal/hooks/hooks.go`,
`sessionStartFailureWarning`).
Hooks can also supply `systemMessage` warnings or model context. These messages
have no dedicated secret-redaction layer. Keep secrets out of hook output and
inspect warnings and transcripts before sharing them. See
[hook output routing](../hooks.md#what-your-hook-returns).

A shared redaction helper and grouped validation issues remain proposals in
`subagent-management/10-runtime-contracts.md` Contract 3.

## Lightweight helper isolation

Several operations make a one-shot LLM call that is **not** a delegate. These
helper calls route through `llm.Client.Complete`/`llm.GenerateObject` directly
and never register a stable delegate, create a child transcript, mutate the task
store, run tools, or appear as a delegate item in `job_list`. Verified call
sites:

- `web_fetch` cheap-model summarization (`agent/internal/webfetch/fetch.go` `fetch`),
- session auto-naming ([`naming.Infer`](../../agent/internal/naming/inference.go),
  an advisory call whose failure leaves the session usable),
- image description (`describeImage`, `agent/internal/model/vision/sidechannel.go` — side-channel call, no
  `Tools` set),
- prompt hooks (`agent/internal/hooks/hooks.go` `clientAdapter`/`executePromptHook`),
- context-manager strategies (fork-summarize, recursive distill, checkpoint prediction,
  memory crystals — `agent/internal/contextmgr/*`).

The isolation is structural: a delegate enters the stable controller only
through the registered create path (`agent/delegate_create.go` and
`agent/delegate_tree_controller.go`), which none of the helper sites reach.
Because helpers all route through `llm.Client.Complete`
(`llm/client.go`) — directly, or via `llm.GenerateObject`/`Generate` for the schema'd
ones like session naming — they still inherit request validation, provider resolution,
middleware/logging, and error stamping. The proposed shared helper API
(`GenerateHelperText`, `LoadLLMClient`, …) in
`subagent-management/08-standalone-llm-calls.md` is **not built** — these sites achieve
tool-freeness simply by never populating `Tools`.

## History and lineage

Fork and subagent are **distinct relations** sharing lineage fields, kept explicit:

- **Fork copies history; delegates start fresh by default.** [ForkSession](../../agent/session_restore.go)
  asks [branch](../../agent/internal/conversation/branch/fork.go) to replay the parent's first `divergenceTurn-1` entries into the
  child transcript. A delegate starts with a fresh conversation unless the caller
  sets `fork_context: true`, which copies the parent's recorded conversation,
  excluding the unfinished tool round. The delegate keeps its own role and
  permissions. See [forked context](job-control.md#delegate).
- **A fork may defer the diverging input.** [ForkSessionAtUserTurn](../../agent/session_restore.go)
  writes only the prefix (no replacement user turn) and returns the original message
  text, so the web UI's fork-from-message flow can stage it in the composer for
  editing before explicit submission — the forked session never auto-runs it. The
  divergence turn must still be a `USER_INPUT` entry; both variants record the same
  `ParentSessionID`/`DivergenceTurn` lineage.
  [AsideSession](../../agent/session_restore.go) forks at the tip: it copies the
  parent's full transcript with no divergent edit, records `DivergenceTurn` one past
  the tip, and inherits the parent's config — the machinery behind the `/aside`
  side-thread command. Both the deferred-input fork and the aside pass a nil
  replacement to [writeChildWithConfig](../../agent/internal/conversation/branch/fork.go).
- **Lineage lives in metadata and headers, discoverable without reading transcript
  bodies.** `SessionMeta` (`agent/schema/snapshot.go`) carries `ParentSessionID`,
  `DivergenceTurn`, `ForkLabel`, and `IsSubagent`; the transcript `Header`
  (`agent/transcript/transcript.go`) carries `ParentSessionID` (and `ParentToolCallID`).
  `writeChildWithConfig` writes the child header and meta from the same
  values; subagent spawn sets `ParentSessionID` at init (`agent/session_init.go`).
  `IsSubagent` is true when spawned with a parent and false for a fork.
- **Parent lineage is immutable and preserved** across meta rewrite and resume
  (`ParentSessionID`/`DivergenceTurn` are write-once; round-tripped by the meta save
  path; covered by `agent/session_quota_wait_test.go`
  `TestForkSession_ChildLineagePreservedAcrossMetaRewrite` /
  `TestForkSession_ParentForkLabelPreservedAcrossMetaRewrite`).
- **The `ForkLabel` lives on the parent**, not the child (the child's is empty), so the
  label marks which branch diverged.
- **`children_of` is a metadata-derived view, not a stored index.**
  `find_session_transcripts(children_of=…)` (`agent/internal/transcriptsearch/find.go`) scans
  `*.meta.json` at query time, returns both forks and subagents, and tags each with a
  `kind` discriminator; results are scoped to the parent's project and gated on a
  readable transcript. A missing parent reference is a diagnostic, not a crash.
- **Parents reference children, not inline their bodies** — delegate results carry a
  `transcript_ref` (`bucketref.RefFor`), and child transcripts are read explicitly and bounded
  via the transcript tools.

Not built (proposed/assessed, not committed): the session-**tree** API (`ListSessionTree`
etc.) is deferred in `subagent-management/09-session-tree-history-assessment.md` in favor
of the metadata + `children_of` baseline above. Two known characterization gaps: the
transcript header alone cannot distinguish fork from subagent parentage (use the
metadata `kind`), and a single parent forked more than once has only one `ForkLabel`
slot (later forks overwrite it).

## Where the design specs live

The proposals, target contracts, acceptance criteria, and test matrices behind these
shipped behaviors are in [`subagent-management/`](../subagent-management/):
`06-plugin-agent-validation`, `07-lifecycle-hooks-claude-compat`,
`08-standalone-llm-calls`, `09-session-tree-history-assessment`, and
`10-runtime-contracts`. Those are point-in-time design records. The shipped
stable-delegate model is `11-delegate-resource-model`; this doc remains the
current-reality reference for the cross-cutting runtime around it. When a
behavior described here changes, update both applicable evergreen authorities.
