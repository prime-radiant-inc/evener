# Data model — what is on disk, and the Go type that owns it

Consult this reference before inspecting a session. Use `doctor_evener` to
read the saved records. Files can change between calls. A live event may
reach the hub before you see its effect on disk.

| Question | Source | Command |
| --- | --- | --- |
| What did the agent say or call? | Transcript | `transcript` |
| What did the provider return? | Private API log, if enabled | `apilog` |
| Which records belong to this session? | Metadata and session paths | `locate` |
| What ran or fired? | Session job journal | `jobs` and `watches` |
| Who owns a delegate? | Root delegate journal | `tree` |
| What did the daemon record about a request? | Client mutation store | `mutations` |

## State-dir layout

The base resolves with evener's precedence. For `doctor_evener` (the primary
path): an explicit `state_dir` argument › the session's own state root › the
doctor default chain `EVENER_STATE_DIR` env › `$XDG_STATE_HOME` ›
`~/.local/state`. For the CLI: `--state-dir` flag › `EVENER_STATE_DIR` env ›
`$XDG_STATE_HOME` › `~/.local/state` (there is **no** `EVENER_STATE_HOME` —
it was never read). Under an XDG home the layout is:

```
<stateHome>/evener/projects/<bucket>/sessions/
    <SID>.transcript.jsonl      ← transcript   (flat, SID-prefixed)
    <SID>.api.jsonl             ← API log      (flat, SID-prefixed, private)
    <SID>.meta.json             ← meta         (flat, SID-prefixed)
    <SID>/jobs.jsonl            ← jobs         (per-session SUBDIR)
    <ROOT-SID>/delegates.jsonl  ← stable delegate tree (root session SUBDIR)
<stateHome>/evener/projects/<bucket>/mutations/
    <SID>.json                  ← client mutations (SIBLING of sessions/)
```

- The **bucket** directory is named by the project identity `Project.ID` — a
  readable path-derived name with a fixed 10-character base62 suffix (for
  example `home-jesse-fSbf9SeZqM`), resolved from the project's canonical
  path (`identifier.ResolveProject` / `ProjectFromCanonicalPath`;
  `agent.RuntimeDir` lays the bucket at
  `<stateHome>/evener/projects/<Project.ID>`). `hexHash` (`nonProjectHash`)
  is deliberately unrelated to project identity — cache/test signatures
  only.
- **transcript, API log, and meta are flat files** named
  `<SID>.transcript.jsonl` / `<SID>.api.jsonl` / `<SID>.meta.json` directly
  under `sessions/` (`transcriptPath`, `APILogPath`).
- **jobs.jsonl is in a per-session SUBDIR**: `<bucket>/sessions/<SID>/jobs.jsonl`
  (`jobsDir` → `filepath.Join(dir, "jobs.jsonl")`). It is **not** a flat
  `<SID>.jobs.jsonl` beside the transcript — a recurring mistake.
- **delegates.jsonl is in the root session's SUBDIR**:
  `<bucket>/sessions/<ROOT-SID>/delegates.jsonl`. Descendant sessions do not own
  competing delegate journals; their stable rows fold from this root journal.
- **the client-mutation store is a third shape again**: a flat `<SID>.json` in a
  bucket-level `mutations/` dir that is a **sibling** of `sessions/`, not a file
  under it (`clientMutationFilePath`).
- Doctor can search a state home or a project directory. A project directory
  under `evener/projects/` still brings sibling projects into scope. A separate
  scratch directory with its own `sessions/` works as one project.
- Bucket discovery follows directory symlinks. An explicit override remains
  subject to the session's file access rules. Do not infer access through
  `read_transcript` from a successful doctor lookup.

Parent, observer, and delegate sub-sessions are different SIDs and frequently
live in **different buckets**. Don't assume one bucket.

Use `locate` for the bucket and candidate paths. A path can name a file
that does not exist. In particular, `delegates_path` uses the selected ID.
For a child, use the `delegates_path` in `jobs` to find the journal owner.
`tree` descends from the selected session. Doctor resolves
`JobTreeRootSessionID` from metadata when reading the shared journal.

## The transcript (`transcript.Entry` + `schema.Turn`)

JSONL, one record per line, discriminated by `"kind"`:

- `"header"` (`transcript.Header`) — first line: `SessionID`, `ParentSessionID`,
  `ParentToolCallID`, `Model`, `Depth`, etc.
- `"entry"` (`transcript.Entry{Kind, Seq, Turn}`) — one conversation turn.

No other record kind is accepted. Provider request and response records are not
part of the transcript.

A turn is `schema.Turn{Kind, Message, Timestamp, Usage}`. Examples of
`schema.TurnKind` include the following.

- `USER_INPUT` (`TurnUserInput`) — note: not `USER`.
- `STEERING` — mid-turn user input.
- `ASSISTANT`, `TOOL_RESULTS` (`TurnToolResults`, the current aggregated-results
  kind), `SYSTEM`, `CHECKPOINT`, `SUMMARY`.
- `TURN_FAILURE`, `TURN_COMPLETION`, `HOOK_COMPLETED`, `COMMUNICATE`, and `NOTICE`.
- `TOOL` (`TurnTool`) is **deprecated** — do not key on it for new logic.

A **tool call** is a content part: `Turn.Message.Content[]` is `[]llm.ContentPart`;
a call is a part with `Kind == llm.ContentToolCall` and the name at
`ToolCall.Name` (`llm.ToolCallData.Name`). In the raw record, match
`ToolResult.ToolCallID` to `ToolCall.ID`. Doctor's `tool_calls` and
`tool_results` summaries omit those IDs. Adjacency alone cannot
establish a match.

The session's **result tool** (how the agent "speaks" its answer) follows
`effectiveResultToolName`: `meta.Config.ResultToolName` if set, else
`"communicate"`. A `communicate` call is the result-tool call, not an ordinary
tool — resolve the effective name from meta rather than hard-coding it.

Use `transcript` with `count` to distinguish direct requests (`calls`),
retained requests inside `run_code` (`nested_code_calls`), and occurrences in assistant prose
(`mentions_assistant_text`). Doctor prefers the exact resolved name to an
alias when both could match. It handles the result tool separately.
For a direct request, check the corresponding result. A hook can block
a request after the model issued it. For a nested request, read the
turn summaries without `count`. In `code_calls`, check `tool_names` and
`omitted_calls` for retained names and gaps. Each `status` and the
`run_code` result describe the cell. Doctor omits individual nested
outcomes. Seek saved output or a verifiable effect before reporting
that a nested tool ran.

## The API log (`apilog.APILogRecord`)

Recording defaults to off. The process still locks `<SID>.api.jsonl`,
which may be empty or hold earlier runs. Check `api_log` or `--api-log`
for the run in question. A new recording cannot recover earlier calls.

Use `doctor_evener` with `command: "apilog"` for attempt metadata and
totals. Each recorded attempt has an `attempt_id` and a one-based
`attempt_index` within its group.

Doctor's `transcript` report omits group IDs, even with full text.
If you need to trace a turn, ask the caller for `turn.attempt_group_id`
from that transcript entry. Match the supplied ID to `attempt_group_id`
in the API report for the same session. If either side is missing,
report the available metadata and leave the turn unassigned. Timing
alone cannot identify the request.

An `attempt_group_settlement` gives the final count and, for a nonempty
group, the final attempt ID. Check `forensic_incomplete` for a failed
append. Doctor marks a missing settlement `unsettled` at clean EOF and
`unknown_outside_range` at an incomplete tail. Neither proves a crash or
tells you whether the provider billed the call.

Doctor exposes no provider bodies and cannot certify complete capture.
A request can fail without a response. The log may contain partial bytes
or omit a body to protect credentials. Treat the file as private.

## jobs.jsonl — a folded event log (`jobstore`)

Each line is a `jobstore.Event` (a flat union; the present fields apply to the
record). You never read raw events for answers — you read the **folds**:

| Fold | Produces | Reads events |
|---|---|---|
| `Fold` / `FoldOrdered` | shell `JobRecord`s | job_started/output/finished/notification… |
| `FoldWatches` | `WatchRecord`s (the watch registry) | `watch_registered` / `watch_cleared` |
| `FoldWatchSends` | **pending** `WatchSendState`s only | `watch_send_*` |

### Jobs

A `JobRecord` is the folded state of one job: `Status` (running / completed /
failed / cancelled / stopped / exhausted / command_exited_nonzero /
command_killed), the `Reason` that produced it (e.g. `run_timeout`; the
command-outcome statuses carry `exit_nonzero` or `killed_by_signal`, the
latter with the reaper's signal name appended), `ExitCode`, `OutputBytes`, `StartedAt` / `EndedAt`, the
`NotifyState` (`terminal_notification_state` on disk — a terminal job still
`pending` never told its caller; `delivered` was rendered into the caller's own
notification turn, and `consumed` means the caller read the terminal
`job_status` itself, or got a kept foreground shell's terminal reply, settling
the notification without a turn), and the links to
pivot on (`TranscriptRef`, shell-to-shell `ParentJobID`, and typed
`ParentDelegateID` for a delegate-owned shell). A JobRecord never represents a
delegate. Note what the durable log does **not** carry: `Background` and `Phase`
live only on the shell runtime's in-memory record, so no folded record can say
whether a shell job ran in the background.

**Read it via:** `doctor_evener` `jobs <selector>` (every job in durable append
order), or `jobs <selector>` with `job_id` for one job's state.

### Pending frames and settled deliveries

Updates for the same `WatchSendKey` coalesce. `UpdateSeq` determines which
frame survives. `FoldWatchSends` keeps pending state. Doctor also reads the
terminal events and groups them by delivery ID. A settled delivery has one
of three outcomes — delivered, dropped, or evicted. Inspect the reason on a
drop. Check `still_pending` separately. Rows with `end_notice: true` in
`deliveries` report that a watch ended. Even a delivered notice can mean
the watch never matched. Doctor counts these rows in `end_notices` and
excludes them from `distinct_deliveries`, `delivered`, `dropped`, and `evicted`.

A watch has a typed public source: `self`, a granted `parent`, a concrete shell
`job_...`, or a stable delegate `dlg_...`. The watch journal remains the sole
registration/pending/delivery authority. Its stable source/receiver bindings are
derived from the delegate controller and do not create a second delegate
lifecycle fold. For a shell source, the watch row is only half the story: join
the target shell's folded state before diagnosing a missing match.

**Read it via:** `doctor_evener` `watches <selector>` (distinct deliveries vs pending
lines, per-delivery terminal + reason + provenance, self-influence/breaker
telemetry, and the joined `target job:` state — the `target_job` /
`target_job_missing` fields).

### delegates.jsonl → the stable session tree

`delegatestore.Fold` produces one `Aggregate` per `dlg_...`, rooted in the
selected root session. Its immutable `Descriptor` carries child session and
transcript identity, parent delegate, task/agent/model configuration,
`ParentWatchGranted`, allowance, sandbox/worktree, and resumability. Run events
carry private generations, phases, terminal packets/outcomes, subtree-stop
state, and delivery acknowledgements; they never mint an activation `job_...`.
Observer links remain stamped on the worker's `SessionMeta.ObservedBy[]`.

For `jobs`, doctor calls `jobstore.ScanEventsWithDiagnostics` and
`FoldCheckedOrdered`. For `watches`, it uses `jobstore.ScanEvents` and
processes events in order. The delegate reader uses
`delegatestore.ReadEventsWithDiagnostics`. These paths neither open a
writer nor repair the journal. Doctor flags retired delegate jobs with
`legacy_delegate_state` and their watches with `legacy_delegate_watch_state`.
A session may reopen without restoring that work. Keep the original records.

**Read it via:** `doctor_evener` `tree <selector>` (with `observers: true` for observer edges).

---

## Watch provenance and runaway drops

The runtime measures how often a watch has already delivered in the chain
that caused a new send. `provenance.SelfInfluenceDepth` counts distinct
delivered IDs from `FireKeys` and `Chain`. A pending frame that another
update replaced never delivered independently. The reminder uses the
current generation. The runaway check counts across generations and drops
a send at depth 8 with reason `runaway`. A separate hourly warning after
60 deliveries lets delivery continue.

Use `watches` with `self_loops: true` for watches with `runaway_drops`.
Read `max_self_influence_depth` for context. The watch stamps its own key
on delivery, so finding it in `WatchKeys` cannot establish a loop. The
diagnostic `Chain` can lose middle entries after 16 hops. Use the runtime's
recorded depth and reasons.

## Client requests and queued input

Use `mutations` to inspect `<bucket>/mutations/<SID>.json`. Match
requests to `journal` by their operation. The AppWire envelope `id`
only pairs a request with its reply.

For local `thread/start`, the hub uses the caller's `clientMutationId`
for session creation. It assigns a separate mutation ID to the initial
input. In `journal`, select entries with `method` equal to `turn/start`.
Match the returned `result.turn.id` to `stable_turn_id` if present.
A `turn/interrupt` receipt can name the same turn. An empty input
starts no turn.

For `turn/start` and other direct turn requests, match the sent
`params.clientMutationId` to `client_mutation_id`. For a browser
outbox row, use `payload.clientMutationId` if it holds a nonempty string.
Otherwise use the row's `clientMutationId`. Retrying an unchanged message
after uncertain delivery can create a new row that still sends the old
ID. The daemon can replay the original receipt under that ID.

Older ACP turn receipts can live only in `sessions/<SID>/acp.json`.
Doctor's `mutations` reader cannot see them. An AppWire client can ask
the hub for `evener/mutation/status` with the session `ref` and the
original `clientMutationIds`. Unknown IDs are omitted. A missing receipt
leaves delivery unresolved.

Doctor sorts the journal by ID. Check each request's stored state.

- Check `method`, `operation_state`, `execution_state`, `projection_state`,
  and any `stable_turn_id`. A refusal can include `rejection_code` and
  `rejection_message`.
- `input_queue` preserves drain order and lists item counts. Check
  `pending_executions` as well. After a stop, `queue_held` or `steering_held`
  can keep work parked. Compare `accepted_turns` and `queue_revision` with
  the client's view.
- `present: false` means the store is missing. A decoding error names the
  unreadable file. A missing ID means this journal has no receipt for it.
  The request may have failed before the first write, never reached the
  daemon, or aged out under an older release. Check effects before retrying.

## Meta (`schema.SessionMeta`)

`schema.LoadSessionMeta(bucketDir, sid)` / `schema.ListSessionMetas(bucketDir)`.
Key fields: `ID`, `Model`, `Config` (incl. `ResultToolName`), `ParentSessionID`
(fork lineage), `IsSubagent`, and `ObservedBy[]` (the observer sessions watching
this worker — the durable basis for the session tree's observer edges).

**Read it via:** `doctor_evener` `locate` (path), `tree` with `observers: true`
(observer edges), `transcript` (result-tool resolution).
