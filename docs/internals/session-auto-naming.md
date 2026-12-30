# Session auto-naming

Evener gives a session a short human-readable title so a human can recognize it
in the sidebar, in history, and in search. A title is advisory decoration, not
part of the conversation: generating one never blocks, fails, or alters a turn.
Under the session lock, [`naming.State`](../../agent/internal/naming/state.go)
tracks pending attempts and decides which results can replace the title.
[`Session`](../../agent/session_namer.go) launches
[`naming.Infer`](../../agent/internal/naming/inference.go) outside that lock,
saves an accepted name and notifies subscribers.

## What generates a name

One structured-output LLM call, not an agent and not a subagent. The call is
handed a single source of text and returns JSON matching a small schema. First
naming, and compaction naming before any title exists, answers a required name:

```json
{ "name": "Fix Flaky Parser Test" }
```

When a compaction refresh already has a title, it answers whether the session's
goal changed instead:

```json
{ "changed": false, "name": "" }
```

The replacement title is only meaningful when `changed` is true; an unchanged
refresh replies with `changed: false` and an empty `name`.

The system prompt asks for the session's overarching goal in 2–6 words, at most
60 characters, Title Case, with no ending punctuation and no quotes or markdown.
Both schemas require a string `name` and forbid additional properties. A
compaction refresh also requires a boolean `changed`. Some providers reject
string length constraints, so
[`sanitizeSessionName`](../../agent/internal/naming/prompt.go) enforces the
60-character cap after collapsing whitespace and stripping wrapping quotes and
trailing punctuation. An empty result fails initial naming and leaves an
existing title unchanged on refresh.

## When naming runs

Two triggers, both asynchronous, both launched with `sendersWG` so a closing
session waits for them:

- **Initial prompt.** The first accepted user input launches the namer
  through [`launchInitialPromptNamerUnlessStopped`](../../agent/session_lifecycle.go).
  It runs only while the session has no name and no prompt attempt is in flight.
- **Compaction refresh.** A `SUMMARY` or `CHECKPOINT` turn launches a refresh
  (`launchCompactionNamerGated`, from the compaction-turn effect). The existing
  title is passed into the prompt, and the refresh keeps it unless the model
  reports a genuinely changed goal: `changed: false`, an empty replacement, or a
  case-insensitive repeat of the current title leaves the title untouched,
  emits no name-changed event, and triggers no autosave. A refresh launched
  before a newer fold published is dropped at completion, so a late async namer
  cannot overwrite a name derived from newer history.

Steering messages, system reminders, and tool output never trigger naming. A
subagent (`IsSubagent`) has its task brief as its original prompt and names from
that brief the same way a root session names from its first prompt.

## Model selection

The namer prefers the configured **fast/cheap model** and otherwise falls back to
the session's active model:

- `fast_cheap_model` in launch config, or `evener --fast-cheap-model` /
  `evener serve --fast-cheap-model <provider/model-or-model>`.
- With no cheap model configured, naming uses the active provider and model. That
  fallback is intentional: naming still happens, it just is not moved to a
  cheaper model.
- A provider-qualified cheap ref (for example `anthropic/claude-haiku-4-5`) routes
  the naming call to that provider rather than the session's provider.

## Request policy

Naming is small and deterministic, so the call is shaped to keep it that way and
to survive models that reason:

- **Reasoning is asked off.** The call carries `ReasoningEffort: "none"`. Request
  shaping sends an explicit off only for a model whose catalog row lists an off
  level and omits the control otherwise; it never turns reasoning on against the
  request. This matters because a reasoning model that spends a small
  output-token budget on chain-of-thought emits **no content at all**, which is
  indistinguishable from a provider failure.
- **No artificial output-token cap.** Models that cannot disable reasoning
  need enough tokens to finish thinking and return the title.
- **Temperature 0 when the catalog vouches for it**
  ([`sessionNamerTemperature`](../../agent/internal/naming/inference.go)).
  Temperature is omitted when the resolved row cannot confirm support, because a
  rejected parameter costs one dead request per session (issue #834). If a row
  vouches and the provider still rejects it, the call is retried once with the
  parameter dropped.
- **A short 15-second deadline**, and a retry policy that opts out of the
  turn-level rate-limit wall budget so naming never competes with a real turn for
  the same provider bucket.

## Precedence and user renames

Sources rank `user` > `compaction` > `prompt`:

- A user rename via `evener/thread/name/set` (hub RPC `ThreadNameSet`) sets
  `NameSource = "user"` and is never overwritten by either auto-namer path.
- A compaction refresh may replace a prompt-derived or earlier compaction-derived
  name; it may not replace a user name.
- Once a session has any name, the initial-prompt namer does not run again.

The session holds its lock across `naming.State.AcceptsGeneratedName` and
`ApplyGenerated`. A newer published fold supersedes an older compaction
attempt even if the newer title is still pending.

After unlocking, the session autosaves `name`, `name_source`, and
`name_updated_at` in session metadata. It notifies subscribers only if the
title still matches after the save.

## Display fallback

`schema.SessionDisplayName` resolves a session's display string in this order:

1. `name` (generated or user-chosen),
2. `original_prompt`,
3. session ID.

If the name arrives after the turn ends, the next hub roster probe refreshes
that session's sidebar row without waiting for a full history scan.

A delegate's `original_prompt` is its task brief, so an unnamed subagent row falls
back to that brief. UI code should use the helper rather than re-deriving the
fallback.

## Failure handling

Naming is best-effort and never fails a session. Each attempt is recorded in the
session log as an `advisory` entry with `action: "session_namer"` and an
`outcome` of `success` or `failure`; the full prompt is never written to the log.

On failure the session keeps its previous title. An untitled session can try
again on the next user input. If `naming.QuotaExhausted` identifies a spent
provider allowance, `naming.State` suppresses further attempts until a
[model switch](../../agent/session_model_switch.go) clears the latch.

## See also

- `agent/session_namer.go` — triggers, autosave and publication.
- `agent/schema/snapshot.go` — `SessionDisplayName` and the metadata fields.
- `llm/generate_object.go` — the structured-output call the namer uses.
- `llm/registry_shape.go` — request shaping (reasoning, sampling, token caps).
