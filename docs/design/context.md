# Context Management

How evener manages conversation history as it grows toward the context window limit.

## Overview

The context manager (`contextmgr.Manager`, in `agent/internal/contextmgr`) tracks token
usage and applies compaction to conversation history when context pressure gets too
high. It runs before each LLM request via a pluggable `contextmgr.Strategy`.

## Where it lives — the Session seam

The subsystem lives in `agent/internal/contextmgr` (the `Manager` plus the strategies
and recall), with the shared session-action log in `agent/internal/sessionlog`.
`Session` selects and drives a `contextmgr.Strategy`; the strategy calls *back* into the
session — to emit events, read the profile/client, persist a snapshot for the recall
tool — through the narrow `contextmgr.Host` interface, which an unexported `ctxHost`
adapter inside `package agent` satisfies. That keeps the engine in a sub-package without
adding any exported forwarding methods to `Session`. The session namer (also in `package
agent`) appends to that same `SessionLog`, which is why the log is its own shared
substrate rather than living inside `contextmgr`.

Inside `contextmgr`, the `Manager` is split by concern. Only `manager.go`,
`pressure.go`, `compact.go` and `summary_failure.go` hold `cm.mu`.

| File | Owns |
|---|---|
| `manager.go` | `Manager`, `NewManager`, `CompactionMeta`, usage accessors |
| `fold_context.go` | the `With*` context keys and their readers |
| `pressure.go` | profile swap, token measurement, window and pressure math, `ApplyThresholdScale` |
| `compact.go` | `MaybeCompact`, `ForceCompact`, assumed-window disclosure |
| `checkpoint.go`, `checkpoint_format.go` | deterministic checkpoint: collect history data, render markdown |
| `partner_carry.go` | partner-message fitting, condensing and carry |
| `summarize_fold.go` | `summarizeFold`, `foldCutoff`, `safeCutoff` |
| `summarize_route.go`, `summary_prompt.go` | summarizer model routing, prompt text and reply validation |
| `summary_failure.go` | summary-failure repeat latch |
| `elicit.go` | `ElicitNote` |
| `tool_output.go` | tool-output parsing helpers |

```mermaid
flowchart LR
    subgraph agentpkg["package agent"]
      Session["Session"]
      ctxHost["ctxHost adapter<br/>(unexported)"]
      namer["session namer"]
      Session --> ctxHost
    end
    subgraph cm["agent/internal/contextmgr"]
      Strategy["Strategy<br/>compact · recall · session-log · ooda"]
      Manager["Manager<br/>pressure + compaction"]
      Host["Host — seam interface"]
      Strategy -->|builds on| Manager
    end
    sessionlog["agent/internal/sessionlog<br/>shared SessionLog"]

    Session -->|selects + drives| Strategy
    Strategy -.->|calls back via| Host
    ctxHost -->|implements| Host
    Strategy --> sessionlog
    namer --> sessionlog
```

## Pressure Estimation

Context pressure is estimated used tokens divided by the context window. It is
deliberately unclamped, so it can exceed 1.0 when the estimate overflows the window;
`ContextMetrics.Remaining` is floored at 0, and consumers must tolerate pressure above
1.0.

**Primary signal: API-reported input tokens.** After each LLM response, the session
records `InputTokens + CacheReadTokens + CacheWriteTokens` as the exact token count.
Subsequent pressure estimates use this as a baseline, adding `char/4` estimates only
for turns added since the measurement.

**Fallback: char/4 heuristic.** When no API measurement is available (first turn, or
after compaction resets the measurement), all turns are estimated at 4 characters per
token.

**Reset after compaction.** Any compaction modifies history in place, invalidating the
token measurement. `lastInputTokens` is zeroed so the next estimate uses char/4 until
the next API response establishes a new baseline.

### Web search token inflation

Anthropic's server-side web search (`web_search_20250305`) makes multiple forward
passes internally, reporting combined usage in the response. This inflates
`InputTokens` by roughly 2x. When a response contains `ContentWebSearch` parts, we
skip `RecordInputTokens` entirely. The previous measurement remains valid; the next
non-web-search response will establish a fresh baseline.

## Self-Compaction (agent-invoked)

Agents can compact their own context at a clean stopping point using the `compact_context`
tool, rather than waiting for the automatic pressure-triggered layers.

### The `compact_context` tool

| Parameter | Required | Description |
|-----------|----------|-------------|
| `note_to_self` | no | Note handed back to the agent verbatim right after the compaction, then cleared. An omitted or `null` argument, or an empty string, clears a pending note. |
| `compaction_instructions` | no | Steers what the summary keeps vs. drops. Empty, absent, or `null` means no steering. |
| `reload_skills` | no | Optional array of strings naming skills to reload after a compaction that publishes. Absent or `null` makes no selection; an explicit empty array reloads none; any present selection requests the compaction. Order, duplicates, and unknown names: see [Reload selection at compaction](../skills.md#reload-selection-at-compaction). |

`compact_context` schedules no compaction only when `note_to_self` is empty, absent,
or `null`, `compaction_instructions` is empty, absent, or `null`, and
`reload_skills` is absent or `null`; that call clears the note. Any other call that
passes argument validation requests a compaction. An accepted request queues a
force-compaction at the tool-round tail and the tool returns a prediction (not
past-tense confirmation, since the compaction hasn't happened yet). A request
rejected because a forced compaction is already pending or any compaction operation
is still being delivered changes nothing.

### The note: a one-shot handoff across the compaction boundary

The note is a message from the agent's *pre-compaction* self to its *post-compaction*
self — not a sticky pin re-stamped forever. It is stored on the `Session` (`pinnedNoteText`
field), persisted in `SessionMeta.PinnedNote` (`"pinned_note"` JSON key) so an
un-consumed note survives resume, and restored on resume.

At the next compaction `runPreCompactHook` injects the note **once** into the fresh
post-compaction context as a visible `TurnSteering` turn:

```
Here's your note to yourself from before compaction:
<note text>
```

and then **clears** the slot (`claimPinnedNoteLocked`) only when the captured note
generation still matches, so a note set since the capture belongs to the next cycle and
survives this fold. The claim runs inside the winning publish's critical section, so a
fold that loses the publication race does not consume the note. It is not re-stamped at
future compactions: after injection it is ordinary context that folds naturally on the
next cycle, like everything else. The slot reopening is what lets the next cycle
capture a *fresh* note (see *Forced-note elicitation* below).

The handoff turn is inserted after plugin `PreCompact` output and **before** the goal
objective, so the goal objective remains the trailing (strongest-recency) steering turn
that `safeCutoff` protects past the compaction boundary.

This handoff model (rather than a forever-pin) is deliberate: it means the harness and
the agent never fight over a sticky field, the agent's note is never silently
overwritten, and the agent *sees* its own prior note as a message it can act on or
re-issue. The trade-off: a fact is protected through the *next* summary, and persists
across many compactions only if it keeps being re-noted or re-elicited each cycle —
facts that drop out of the recent window are allowed to fade.

### Agent-force path

The `compact_context` tool parses `note_to_self`, `compaction_instructions`, and
`reload_skills` (into a `schema.SkillReloadSelection`) and calls
`deps.requestSkillCompaction(ctx, note, instructions, selection)`
(`agent/internal/skillstate/compact_tool.go`). `requestSkillCompaction`
(`agent/session_skills.go`, delegating to `agent/internal/skillstate/compaction.go`) records the intent as a generation-owned
`SkillCompactionOperation` with origin `forced`, carrying the note, instructions,
and reload selection; it arms the transient round-tail trigger (`forceRequested`
and `pendingInstructions`) and persists. A pending automatic operation is
superseded; a non-clear-only request over a forced or in-delivery operation is
rejected without mutating note, selection, or operation. A failed metadata save
retires the operation and its trigger and returns a typed
`*skillCompactionSaveError`, so the caller can retry.

A clear-only call clears the pinned note, cancels only the pending automatic
operation associated with the cleared note, returns generation 0, and arms no
compaction; a forced operation and its round trigger survive, so a compaction
already requested by an earlier call still runs.

`requestForceCompact` (`agent/session_self_compact.go`) is not on this path: it
remains a transient round-trigger primitive that only tests call.

After the tool round drains, `applyPendingForceCompact` consumes the trigger. It
reads the instructions from the pending forced operation's owner snapshot when one
exists — never from the transient copy — so a crash between the tool call and the
tail cannot lose the steering. It captures that forced operation and calls
`foldWithForceCompact`, which runs
`Manager.ForceCompact(ctx, history, instructions, emitFn)` and publishes the
folded history. The winning publication claims the captured operation when the
fold staged a compaction and the captured operation still matches the live pending
operation; a supersede or cancellation claims nothing. Losing the publication race
on every retry retires a captured forced operation so the cycle does not wedge. A
transcript refusal is not retried and does not cancel: the operation stays pending,
and a restart re-arms its round trigger from the persisted record. This is the
`Manager.ForceCompact` seam documented under *ForceCompact* below.

`ForceCompact` returns a `bool` indicating whether a summary turn was actually
produced (false when there is no LLM client or the history is too short to summarize).

### Warn nudge

When pressure crosses `WarnThreshold` (0.75, or 0.05 below a lower trigger), `maybeNudgeSelfCompact` injects a
one-shot steering nudge asking the agent to call `compact_context` at its next clean seam.
The nudge is best-effort: a single large tool result can jump past `CheckpointThreshold`
before the nudge fires. The automatic checkpoint and summary layers remain the
guarantee. The latch resets on any compaction (force or automatic) so the nudge can
fire again after the next compaction cycle.

The nudge also lists the session's loaded skills, so the agent knows what a
compaction would drop. It lists canonical names only: descriptions are large, the
nudge arrives when headroom is already scarce, and the selection it asks for names
skills by canonical name. Automatic note elicitation carries names and
descriptions, because there the model chooses reloads by content. A session
without `compact_context` gets the same list worded for awareness, without a
structured selection it cannot submit.

### Forced-note elicitation (on by default)

The warn nudge only steers the agent — it can decline, or jump past the seam before
acting. The forced-note mechanism is the harness's own guarantee that the
hardest-to-recover details survive a compaction even when the agent never calls
`compact`. It is **always on** (there is no opt-out flag — it is cheap and gated tightly).

When a compaction is imminent — pressure at or above `CheckpointThreshold` — and **no
note is already set**, `maybeElicitNoteBeforeCompaction` (in
`agent/session_self_compact.go`) runs *before* `ManageContext` folds the history. It
asks the model, via `Manager.ElicitNote`, to enumerate everything that must survive
verbatim, with the prompt explicitly targeting the classes a lossy summary erodes:
opaque tokens, IDs, hashes, version tags, exact numbers and thresholds,
file/column/endpoint names. The reply is accepted through
`acceptAutomaticSkillCompaction`, which pins the note and records the pending automatic
operation, so the same compaction's `runPreCompactHook` hands it off (and then clears
it).

**Scope — only what is about to be lost.** The elicitor renders just the prefix the
compaction will fold (`history[:len-PreserveRecentTurns]`); the most-recent preserved
turns survive verbatim and need no rescuing. The rendering (`renderHistoryForElicit`)
includes tool-call arguments and **full tool-result content** — in a coding agent the
exact values worth keeping (tokens, IDs, paths, command output) live in tool output,
so a `Message.Text()`-only flatten would be blind to them. When the foldable prefix
exceeds the 80K-char budget it is **tail-truncated** (the turns nearest the boundary,
i.e. the freshest about-to-be-lost facts, are kept). The call uses the summarization
model with the same fallback loop as the summarizer.

**Skip-when-set is the latch.** Because elicitation skips whenever a note is already
present, the agent's own `compact_context`-tool note is never overwritten, and a turn stuck
above the checkpoint does not re-fire the side LLM call every round. The slot reopens
only when the compaction consumes the note, so the *next* cycle elicits a fresh note —
this is what keeps exact strings from decaying across *successive* summaries (the
erosion case the manual note alone doesn't cover, since the agent rarely re-issues it).

It is best-effort and never blocks compaction:

- No context manager → skip silently.
- A note is already set (agent- or elicitor-authored) → skip; the existing note wins.
- Pressure below `CheckpointThreshold`, or history ≤ `PreserveRecentTurns` (nothing
  foldable yet) → nothing to capture, skip.
- No LLM client available (`HasClient()` false) and no injected `elicitNoteFn` → skip.
- Elicitation call errors → emit an `EventWarning` and let the normal compaction proceed.
- Empty reply → leave the slot empty.

Wiring: `prepareModelRequest` (in `agent/session_model_call.go`) calls
`maybeElicitNoteBeforeCompaction` inside the `s.strategy != nil` block, immediately
before the compaction hooks run, so the freshly set note is in place when the handoff
happens. A test seam, `Session.elicitNoteFn`, overrides the elicitor for deterministic
unit tests; production leaves it nil and falls back to `Manager.ElicitNote`.

**Limit — secrets.** A value framed as a credential (e.g. `DEPLOY_TOKEN=…` in a `.env`
dump) is **redacted by the model** during elicitation: it sees the tool output but
refuses to echo the secret verbatim. The mechanism rescues non-secret opaque
identifiers (build/artifact ids, commit hashes, version tags, request ids, exact
numbers), which is where erosion actually bites; secrets should not be relied on to
survive compaction this way.

Validation: a deterministic unit test (`renderHistoryForElicit` captures tool content
and keeps the recent tail), an eval that the **real model** captures an opaque id which
lives only in a tool result (`contextmgr.TestElicitNoteCapturesToolResult`), and a live
full-loop test against a real OAuth `gpt-5.5` session — two turns, a real compaction
folding ~130K→40 tokens, with no `compact_context` call by the agent — that the harness elicits
a note the compaction hands back carrying the folded id verbatim
(`agent/forced_note_live_test.go`, `//go:build eval`).

## Compaction Layers

Two layers, applied progressively as pressure rises. The checkpoint trigger is the
user setting `compact_at_percent` (CLI `--compact-at-percent`, launch.toml
`compact_at_percent`; default 90, accepted range 20-100) or the active model's
`compaction_threshold` token count in `providers.toml` (`>= 4096` and below the
model's input ceiling):

| Layer | Threshold | Method | Destructiveness |
|-------|-----------|--------|-----------------|
| **Checkpoint** | >= explicit session `compact_at_percent` when set, otherwise `compaction_threshold / window` (90% default) | Deterministic state snapshot | Replaces old history with structured summary |
| **LLM Summarize** | >= 95% by default, or scaled proportionally above a custom `compaction_threshold` | LLM-generated narrative summary | Replaces old history with LLM prose |

An explicit session `compact_at_percent` sets the complete layer triple through
`SetCompactAt` (warn at 75% or five points below a lower trigger; summarize at 95% or
at a higher trigger) and wins over a model `compaction_threshold` in either direction.
When the session percentage is unset, a model `compaction_threshold` in
`providers.toml` derives the per-profile `checkpoint` fraction as
`compaction_threshold / EffectiveWindow(prof)` and scales `warn` below `checkpoint`
(`lead = min(0.05, fraction * 0.20)`) and `summarize` proportionally
(`fraction * 0.95 / 0.90`, capped at `max(fraction, 0.95)`); with neither set, the
90% default applies. Context status projects the smallest token count whose pressure
reaches the active `checkpoint` fraction as `compactionThreshold` whenever the session
percentage or model threshold is set, including a session-only percentage, while
`window` remains the physical or assumed context window. Meanwhile, wire token
admission in `llm.ApplyTokenBudget` continues reading the physical
`context_window`, `max_input_tokens`, and `max_output_tokens`. When
`context_window` is unknown (`0`) and `compaction_threshold` is set,
`EffectiveWindow` derives an assumed window of
`max(128000, ceil(compaction_threshold / 0.90))` and suppresses the
unknown-window tripwire. The assumed-window warning stays quiet while that model
threshold alone governs, and remains on when a session `compact_at_percent`
overrides it, naming the effective assumed window.

Both layers preserve the most recent `PreserveRecentTurns` turns (default 6) to
maintain conversation coherence.

### Why only two layers

No strategy rewrites a turn before the fold point at any pressure below the trigger, because
in-place rewrites **bust the prompt cache for all providers**.

All major LLM providers use prefix-based prompt caching:

- **Anthropic**: Automatic prompt caching (cache reads at 0.1x cost)
- **OpenAI**: Automatic prefix caching on Responses API (50% discount)
- **Gemini**: Context caching

An in-place rewrite of an old turn (masking a tool result, clearing thinking) changes the
content at that position and breaks the cache prefix match for everything after it, which
costs more than the few hundred tokens it saves. Checkpoint already captures the tool names,
file paths and exit codes, so nothing is lost by going straight to it.

Both layers avoid this problem: checkpoint replaces the entire old
prefix, and summarize replaces the checkpoint. The old cached prefix is gone regardless.

### Checkpoint (Layer 1)

Deterministic, no LLM call required. Extracts structured state from old history:

- Original task (propagated through repeated checkpoints)
- Files modified (from `edit_file`, `write_file`, `apply_patch` tool calls whose
  paired result confirmed success; failed or result-missing attempts render
  under a distinct `Files attempted but not applied:` line, never as modified)
- Tool call counts (sorted deterministically)
- Last 3 shell command results with exit codes

Output format:
```
[CONTEXT CHECKPOINT]
Original task: Fix the auth bug in login.go
Files modified: auth.go, login.go
Actions taken: 5 tool calls (2 edit_file, 2 read_file, 1 shell)
Last shell results:
  "go test ./..." -> exit 0
[END CHECKPOINT]
```

The checkpoint turn uses `TurnCheckpoint` kind and `llm.RoleUser` role.

### LLM Summarize (Layer 2)

Uses the configured fast/cheap model when present; otherwise it uses the active
provider and model. Eligible failures on a configured auxiliary route fall back
to the active model. Summarization runs only when the checkpoint does not free
enough space (>= 95% after checkpoint). The prompt is capped at ~80K chars to
bound summarization input across model context windows.

The summary turn uses `TurnSummary` kind and `llm.RoleUser` role.

A reply that is not a summary counts as a summarizer failure. A configured
cheap model's rejected reply falls through to the active model, as a failed
cheap call does. If that reply is rejected too, the layer emits the "LLM
summarization failed" warning and the checkpoint stands. Not a summary means
empty, or, under the default prompt, holding no section with content: a
heading (`#` markup or `**bold**`) naming one of the prompt's `##` sections,
with text after the name on its line (`## Progress: fixed it`) or on a later
line other than another section heading. The framing markers a model echoes
back (`[CONTEXT SUMMARY]`, `[END SUMMARY]`) never count as content, whether on
the heading's line or below it: validation reads *through* a run of markers at a
line's edges and treats a line, or a heading's text, that is nothing but markers
as framing. The reply itself is stored as the model wrote it — this check edits
nothing — so a summary that names the markers, or quotes the framing inside a
fenced or indented block, keeps its text, and an echoed marker run stays in the
stored turn.
Subheadings and bold labels inside a section are content. Weak models sometimes
answer in character ("I'll read the plan, then...") instead of summarizing.
Under caller instructions, which replace the sections, only an empty reply is
rejected.

## ForceCompact

`Manager.ForceCompact(ctx, history, instructions, emitFn) bool` runs both compaction
layers unconditionally, regardless of current pressure. It returns `true` if an LLM
summary turn was actually produced, `false` when there is no client or the history
is too short.

The `instructions` parameter (empty string for default behavior) is forwarded to
`summarizeFold`, which replaces the default mandatory-sections prompt with
the caller's directive. This is how agent-invoked self-compaction steers the summary.

Two production paths call `ForceCompact` through `foldWithForceCompact`:
- **`/compact` user command** (`Session.Compact`): passes `instructions = ""`.
- **`compact_context` tool** (`applyPendingForceCompact`): passes the agent's
  `compaction_instructions` string (may be empty).

The **model-recovery fold** (`forceCompactForModelRecovery`) shares
`foldWithForceCompact` but calls `ForceCompactAutomatic`, which also suppresses an
identical consecutive summary failure. It passes `instructions = ""`.

**Transcript callbacks**: Both `MaybeCompact` and `ForceCompact` fire
`OnCompactionTurn` for checkpoint and summary turns. The session wires this to
`handleCompactionTurn`, which records the turn through `transcript.Writer.Record`
(behind `writeTranscriptLocked`), so compaction turns are persisted. Without this,
resumed sessions would load the entire pre-compaction history from the transcript
because the compaction boundary wouldn't be recorded.

## safeCutoff

When splitting history into "old" (compacted) and "recent" (preserved), the cut point
must not leave a `TurnTool` or `TurnSteering` as the first preserved turn:

- **TurnTool** without a preceding assistant tool call is invalid for all provider APIs
- **TurnSteering** after a checkpoint (both `RoleUser`) produces consecutive user
  messages that some APIs reject

`safeCutoff` walks the cut point backward until it lands on a safe turn kind. Returns
-1 if no safe position exists, in which case compaction is skipped entirely.

## Context Strategy Interface

The `contextmgr.Strategy` interface wraps `MaybeCompact` with additional behaviors:

- `compact` (default): Calls `MaybeCompact` directly
- `recall`, `session-log`, `ooda`, etc.: Experimental strategies with additional hooks

Strategies can register custom tools (e.g., memory management) and respond to
`AfterAction` events after tool rounds complete.

## Profile Synchronization

The `Manager` holds a `*provider.Profile` reference for `ContextWindowSize()`. When
`Session.SetModel` changes the model (e.g., from 200K to 1M context), it must also
call `cm.SetProfile()` to update the context manager's profile. Without this, pressure
estimation uses the stale window size.

## Token Measurement Lifecycle

```
1. Session starts (or resumes with seeded lastInputTokens)
2. LLM request sent
3. Response received:
   - AddUsage() for billing totals (always)
   - RecordInputTokens() for pressure baseline (skip if web search response)
4. Before next LLM request:
   - estimatePressure() = lastInputTokens + char/4(new turns since measurement)
   - If >= threshold: compact, then reset lastInputTokens to 0
5. Next response establishes new baseline
```

## Configuration

| Field | Default | Description |
|-------|---------|-------------|
| `WarnThreshold` | 0.75 | Pressure (0.05 below the trigger when the trigger is at or below 0.75) at which the agent is nudged to self-compact (best-effort, one-shot per compaction cycle) |
| `CheckpointThreshold` | 0.90 | Pressure threshold for deterministic checkpoint; an explicit `compact_at_percent` setting (`Manager.SetCompactAt` / `SetExplicitCompactAt`) wins over `Profile.CompactionThreshold()` in either direction when set |
| `SummarizeThreshold` | 0.95 | Pressure threshold for LLM summarization; raised to the trigger when the trigger is above 0.95 |
| `PreserveRecentTurns` | 6 | Turns kept intact during compaction |
| `CompactionThresholdScale` | 1.0 | Multiplier for all thresholds (test-only; clamped to a 0.20 floor) |

The note-elicitation guarantee is always on; it is gated tightly enough (skip unless a
compaction is imminent *and* no note is already set) that no opt-out flag is warranted.
