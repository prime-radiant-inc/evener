# Repeat a deferred tool schema only when the model needs it

Scope: automatic disclosure of deferred tool schemas.

The first successful delegate launch should teach an ordinary session how to call `delegate_send` if its latest known definition is missing or stale. Later launches with that definition still in context need no copy. In the reproduced case, a `tool_search` result for `doctor_evener` survived a fold; loading the doctor skill sent the same 25 properties again.

Remembering tool names alone cannot distinguish a [fold](../../../agent/session_compaction.go) that keeps the definition from one that drops it. The same distinction matters when [resume](../../../agent/transcript_read.go) restores a session's turns.

## Decision

At each existing automatic trigger, consider only permitted tools currently advertised as deferred stubs. Compare each current definition with the latest complete disclosure for that name, including pending delivery. A match suppresses that item in the notice. A missing or outdated definition gets one copy. After a fold, let the next matching trigger supply a lost definition.

```mermaid
flowchart LR
    A[Automatic trigger for a deferred tool] --> B{Latest visible or pending definition matches?}
    B -->|Yes| C[Omit this schema]
    B -->|No| D[Attach it once]
```

**Identify the definition.** Key it by canonical tool name and SHA-256 of the [existing `encodeLiveToolSchema`](../../../agent/session_tools_deferred.go) output for the wired definition. Render that same JSON item in both `tool_search` and notices. Remove the notice's `required`/`properties` projection: it omits top-level constraints such as `additionalProperties`. The key then describes exactly the provider-facing name, description, and parameters the model receives.

**Keep the evidence with its content.** Put an optional list of keys on the [message part](../../../llm/types.go) that carries the notice or tool result. At [result assembly](../../../agent/session_tools.go), mark only complete items from the renderer that survive output limits and projection. A completed result in a partly canceled batch still counts; a cancellation stub, clipped schema, artifact pointer, or user echo does not. Replacing content with a summary drops its keys; evicting a body from RAM for lossless rehydration preserves them.

**Use one gate.** Scan retained message parts backward for the candidate names. No extra transcript scan, body hydration, or second persistent ledger. Keys stay with retained turns through fold and resume. A [context-inheriting fork](../../../agent/delegate_fork_context.go) copies each inherited turn's keys with its content; an empty child starts with none. Older, unmarked turns may cost one fresh disclosure on the next trigger. No migration.

**Cover the delivery gap.** Count an accepted [steering queue entry](../../../agent/session_queue_persist.go) until its disclosure reaches history; an enqueue that returns `accepted=false` contributes nothing. Restart restores pending keys with the entry. Resolve automatic attachments once for the batch, including parallel siblings, and include each definition only once in a combined notice. If [a `communicate` inbox drains a notice](../../../agent/session_tools_communicate.go), count only complete items in the final JSON-string encoding, even if the outer result was clipped. Dropping a carrier cannot erase another copy.

Explicit `tool_search` always answers within its limits. Its recorded items satisfy [automatic triggers from the same round](../../../agent/session_tool_round.go). Use the gate for delegates, jobs, skills, transcript pointers, argument recovery, and the compaction nudge. A due pressure reminder still lands. A delegate or job lead introducing an empty schema list does not. Keep the keys internal and keep `req.Tools`, preloading, and permissions unchanged. Update [disclosure invariant 5](../../developing-evener/system-prompting.md) with the implementation.

## Acceptance

Replace the [manual seen-set reset](../../../agent/delegate_schema_diet_test.go) and exercise the [fold cases](../../../agent/deferred_tools_test.go) through real session operations and a recording, scripted provider. Count **new automatic schema items** in request messages, decoded structurally; keep retained and explicitly requested copies distinct.

| Case | Expected new automatic copies |
| --- | --- |
| First and second delegate launches; two invalid calls for the same tool in one batch | One total per needed definition; zero for preloaded or denied tools. |
| Lookup, then skill load after a retained-tail fold, unchanged checkpoint, resume, or context-inheriting fork | Zero while the result remains, even on disk; one in a clean child. Repeated explicit lookups still return it. |
| Two copies, then fold out one; fold out the last; resume without either | Zero while one remains; one on the next matching trigger when none remains. |
| Same canonical name, changed description, wire name, or top-level constraint; unrelated registry change | One for the changed definition, with a JSON item byte-identical to explicit lookup; zero for the unrelated change. |
| Definition A changes to B, then back to A, while all turns remain | One B, one new A to identify the current definition, then zero on the next A trigger. |
| Restart with a notice still queued; cancel or reject its delivery | Zero while pending; one on the next trigger if delivery failed and no copy remains. |
| Partly canceled batch with one complete schema and one cancellation stub | Zero for the completed schema; the call replaced by a stub remains eligible. |
| Multi-tool lookup or `communicate` inbox, with one item clipped or replaced by a pointer | The complete item suppresses its next automatic copy; the missing item remains eligible. |

Also compare serialized `req.Tools` before and after disclosure and verify that a due operational reminder still arrives without an already-visible schema.
