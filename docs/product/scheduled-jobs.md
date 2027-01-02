# Scheduled jobs

Scheduled jobs run recurring coding-agent sessions on a wall-clock schedule.
The hub owns definitions, state, and dispatch so schedules survive individual
session exits and host sleeps.

## Ownership and on-disk layout

Each hub owns one global schedules directory under its state root
(`<hub_state_root>/schedules/`):

```
<hub_state_root>/schedules/
  <id>.toml     # human-editable job definition (intent)
  state.json    # hub-owned runtime state and bounded run history
```

Definitions and runtime state stay strictly separated:

- **Intent (`<id>.toml`)** is owned by the operator and the Manager `schedule`
  tool. One file per job; the filename stem (`[a-z0-9][a-z0-9._-]{0,63}`)
  is the job's canonical ID. Hand-created files use any valid stem; jobs
  created through `Service.Create` mint `sch_`-prefixed IDs. Disabling a job
  sets `enabled = false` in `<id>.toml` only (no shadow pause in `state.json`),
  so hand-editing `enabled = true` immediately resumes scheduling.
- **State (`state.json`)** is owned exclusively by [`internal/schedule.Store`](../../internal/schedule/state.go).
  It holds a schema `version` (`1`) and a per-job map of `last_slot`,
  `fail_streak`, `paused_by` (`""` or `"fail_streak"`), `target_session` (for
  sticky jobs), an optional `active_run` (`running`), an optional `pending`
  attempt awaiting dispatch or a start receipt, and newest-first lists of
  terminal `runs` and outcome `notices` (trimmed to `keep_runs`).
- **Next fire is derived, never stored.** On every read and tick, the hub
  derives due and upcoming occurrences from `<id>.toml`, `last_slot`, and the
  current wall clock. Deleting `state.json` loses run history and sticky
  bindings; jobs keep their definitions and anchor `last_slot` at file
  `created_at` / mtime or `now`.

If `state.json` is corrupt, unreadable, or carries a newer schema version than
this hub understands, `Store` latches read-only, surfaces a warning in
`evener/hub/schedule/list` and `evener doctor schedules`, returns
`CodeUnavailable` on `evener/hub/schedule/runs`, and refuses mutations until
repaired.

## Definitions, cron, and target modes

[`internal/schedule/definition.go`](../../internal/schedule/definition.go)
decodes and strictly validates each `<id>.toml` file (unknown keys and `id`
mismatches against the filename stem are rejected; invalid files are surfaced
as warnings and skipped by the dispatch loop until fixed).

| Field | Required | Default | Meaning |
| --- | --- | --- | --- |
| `id` | No | filename stem | Must match the filename stem when set. |
| `name` | No | `id` | Human-readable label shown on `/schedules`. |
| `enabled` | No | `true` | Whether scheduled slots fire. |
| `cron` | Yes | — | Standard 5-field cron or `@hourly`, `@daily`, `@weekly`, `@monthly`. |
| `timezone` | Yes | — | Explicit IANA timezone (for example `America/Los_Angeles` or `UTC`). |
| `session` | No | `"sticky"` | Target mode: `"sticky"`, `"fresh"`, or an explicit session ref (`local:<id>` or `<host>:<id>`). |
| `cwd` | For `sticky`/`fresh` | — | Working directory for newly created sessions. |
| `model` | For `sticky`/`fresh` | — | Provider-qualified model ID (for example `anthropic/claude-sonnet-4-5`). |
| `effort` | No | — | Optional reasoning effort for newly created sessions. |
| `sandbox` | No (operator TOML only; forbidden on explicit refs) | launch default | Optional sandbox override for newly created sessions in operator-authored TOML files; omitted inherits `launch.toml`. Not writable through the Manager `schedule` tool (Manager updates preserve applicable operator-authored `sandbox`). |
| `prompt` | Yes | — | Prompt sent as a user turn on each fire. |
| `grace` | No | `6h` | Maximum lateness (minimum `1m`) before a due slot records `missed` instead of firing. |
| `max_run` | No | `45m` | Maximum run duration (minimum `1m`) before the hub interrupts the active turn. |
| `keep_runs` | No | `20` | Terminal run records retained in `state.json` per job (`>= 1`). |
| `created_by` | No | `"file"` / `"user"` / `"model:<ref>"` | Provenance marker set at creation and preserved across updates. |
| `created_at` | No | creation time / mtime | RFC3339 UTC timestamp preserved across updates. |
| `[project]` | No | Unrestricted | Project saved by the hub when a Project Manager creates or replaces the job: a normalized repository or a host and canonical project directory. |

### Cron and DST rules

[`internal/schedule/cron.go`](../../internal/schedule/cron.go) evaluates 5-field
Vixie cron (when both day-of-month and day-of-week are restricted, a date
matching either fires):

- **Spring-forward gap:** wall times that do not exist on a spring-forward
  transition are skipped rather than shifted.
- **Fall-back repeat:** ambiguous wall times fire once, at the earlier offset.
- **Latest slot across downtime:** `LatestSlot(after, until, loc)` returns the
  single latest cron match in `(after, until]` (or zero if none), collapsing
  any missed sleep period to one catch-up check against `grace`.

### Session target modes

Schedules target sessions only (never bare shell commands). Archived sessions
remain valid wake targets and auto-resume when a scheduled turn arrives:

- **`sticky` (default):** First fire creates a new non-interactive session and
  records its ref in `state.json` (`target_session`). Later fires send turns to
  that same session so conversation context persists across runs. If the sticky
  session is deleted, the next fire creates a replacement session and updates
  `target_session`.
- **`fresh`:** Every fire creates a new non-interactive session.
- **Explicit ref (`local:<id>` or `<host>:<id>`):** Every fire targets an
  existing local or remote session. If the target is deleted, fires record
  `interrupted` (`target_missing`) rather than spawning a replacement. Setting
  `sandbox` on an explicit ref is refused because the target session already
  owns its execution boundary.

### Project Managers

Both [Manager scopes](../internals/managers.md#project-admission) use the same
service on the Manager's hub. A remote session ref selects a target on that
host, not a different schedule directory. `created_by` records provenance.
The [project checks](../../internal/schedule/project.go) use the job's targets,
including for jobs written by an operator or another Manager:

- An explicit ref must name an ordinary session in the Manager's current
  project. A `cwd` cannot override the ref.
- A fresh launch checks the project of the canonical directory the hub will
  use to start the session. A sticky job checks that directory and its saved
  target. Only confirmed deletion permits replacement of an existing binding.
  The scheduler checks with the owning hub when a target disappears from
  the roster or a read cannot find a listed session. Until the owner confirms
  deletion, scheduled fires retry within grace and sticky targets stay bound.
  Losing `state.json` resets the binding; an unreadable file does not.
- `list`, `get` and `runs` omit unconfirmed jobs. The service checks active
  and pending work, runs and notices against their own targets before
  including them in summaries or pages. `runs` pages omit notices. Reusing
  a job ID cannot expose earlier runs in a different project. A job's
  current pause stays visible even
  when filtering or `keep_runs` hides the history behind its failure count.
- `create` checks the proposed definition. `update` checks both the existing
  and proposed definitions. `update`, `delete` and `run_now` also require all
  affected pending and active work to qualify. If a launch reply is missing,
  the service checks the session named in the hub's creation record as well as
  the launch directory. An unavailable record hides the pending work and blocks
  the change. Manager edits still respect operator-only sandbox settings.

The hub writes `[project]` on a Project Manager's `create` or `update`.
The restriction survives the creator's exit, hub restart and loss of
`state.json`. For example, if the creator's checkout loses its association
with a repository, the Manager loses access to the job, but a target in a
matching remote clone still qualifies. A Global Manager can replace the
definition without the restriction. Toggling **Enabled** keeps it.

`run_now` by a Project Manager restricts that attempt even on an unrestricted
job. It leaves the file and next cron slot alone. Pending and active attempts
keep their own restriction across definition edits. The scheduler checks it
before launching, sending input or interrupting a turn, including cancellation.
When recovering a new session, it checks the actual session as well as the
launch directory before using the session's receipt.

```mermaid
flowchart LR
  A[Restricted attempt] --> B{Target still matches?}
  B -->|Yes| C[Apply normal dispatch rules]
  B -->|Unknown| D[Retry within cron grace or refuse manual run]
  B -->|No| E[Skip with project_mismatch]
```

A confirmed mismatch blocks that attempt without redirecting work. Later
slots can run when the target matches again. Replacing the job never grants
permission to interrupt an earlier attempt outside its own project.

## Dispatch loop and lifecycle

[`internal/schedule/loop.go`](../../internal/schedule/loop.go) and
[`internal/schedule/dispatch.go`](../../internal/schedule/dispatch.go) run one
background goroutine per hub (`Loop.Start` / `Loop.Stop`, wired at boot and
shutdown in [`cmd/evener-hub/schedule_wiring.go`](../../cmd/evener-hub/schedule_wiring.go)).
`Loop.Start` runs one immediate `Tick` to settle any surviving `running` runs
or cancel orphaned runs whose `.toml` files were removed, then ticks every 5
seconds. A capacity-1 semaphore (`passSem`) serializes `Tick`, `RunNow`,
`Cancel`, `Update`, and `SetEnabled` without holding `Store` locks across
adapter RPCs.

Before sending a scheduled or manual prompt, the hub saves the attempt's
project restriction, destination, start time and mutation ID. If a reply is
lost, the next tick can identify the turn even after a hub restart:

- For an existing session, the hub checks the original instance and mutation
  receipt. If Clear replaced the instance, a scheduled retry ends as
  `interrupted` instead of sending to or interrupting the replacement.
- For a fresh session or sticky replacement, the hub reads the creation
  record by mutation ID. It uses the recorded turn or looks up the initial
  input's separate mutation ID on the created session. A creation still in
  progress is unresolved, not proof that the turn never started.
- An accepted turn becomes `active_run`. Recovery counts `max_run` from the
  saved dispatch time. A direct success counts from the start reply.
- A manual sticky launch records the job file's fingerprint. Recovery binds
  the new session if the file still matches, even when creation and `run_now`
  share a timestamp. If the file changed, the hub tracks the accepted turn
  without binding it to the edited job.

```mermaid
flowchart LR
  S1["Step 1: Settle StatusRunning<br/>PollTurn / enforce max_run"] --> S2["Step 2: Retry pending or evaluate LatestSlot<br/>interrupt active / queue behind ask / miss past grace"]
```

Each job has at most one `active_run` (always `running` when present):

1. **Settle `running`:** Poll the recorded turn via `Adapter.PollTurn`. A
   terminal status (`succeeded`, `failed`, `interrupted`) archives the run and
   clears `active_run`. A live turn past `def.MaxRun` triggers
   `Adapter.Interrupt` only when `sameActiveTurn` confirms the job's recorded
   turn is still active.
2. **Evaluate due slot:** For enabled, unpaused jobs, compute
   `slot = LatestSlot(last_slot, now, loc)`:
   - A pending scheduled slot retries on each tick inside `grace` while its
     definition stays enabled and unchanged. Before abandoning a dispatched
     slot, the hub checks for an accepted turn. If the definition's mtime or
     creation time has reached or passed that slot, the hub tracks an accepted
     turn without changing the edited job's sticky binding. An unstarted
     superseded slot ends as `cancelled` (`superseded`).
     If grace expires without a confirmed start, the slot ends as `missed`
     (`grace_expired`). Its `blocked` notice carries the pending reason, or
     `target_unavailable` for an unreadable receipt. Both outcomes clear
     `pending`, advance `last_slot` and allow the same tick to evaluate a newer
     due slot. [Disable and manual starts](#failure-streaks-manual-runs-and-delete)
     have separate recovery rules.
     While a pending attempt retries, each new cron occurrence after the
     pending slot is recorded as a `skipped` (`overlap_skip`) run and
     `blocked` notice, advancing the `last_slot` watermark without canceling
     the pending attempt. Settling the older pending slot never rewinds
     `last_slot` behind later recorded occurrences. The interrupt re-reads
     the target immediately before calling `Interrupt` and skips the
     interrupt if the target or its active turn changed after dispatch
     classification.
   - If `active_run != nil`, record `skipped` (`overlap_skip`) and advance
     `last_slot`, emitting a `blocked` notice.
   - If `now.Sub(slot) > def.Grace`, record `missed` (`grace_expired`), emit a
     `blocked` notice, and advance `last_slot`.
   - Otherwise dispatch via `CreateSession` or `StartTurn` using a deterministic
     `ClientMutationID` (`sha256(jobID | slot | prompt)`):
     - **Pending ask or awaiting answer:** leave the human's question open and
       queue the scheduled prompt behind it by persisting `pending`
       (`queued_behind_ask`), emitting a `queued_behind_ask` notice only when
       the attempt first enters that state, and retrying each tick without
       re-emitting the queued notice (so a newer blocked overlap stays the
       latest notice even with `keep_runs = 1`). The hub does not interrupt,
       answer, or clear the
       pending ask. After the human answers, a `queued_behind_ask` attempt
       stays queued through the answer-processing turn, busy reads, and
       transient unavailable reads; delivery waits for the target to become
       idle, preserves `queued_behind_ask` as the delivered notice reason, or
       blocks at grace expiry.
     - **Interrupt eligibility is classified once from the thread
       projection:** a target is interruptible only when it has an active
       turn and no pending ask decision, sandbox escalation or ACP permission,
       queued or claimed input, or unincorporated pending mutation. That one
       classification covers pending `turn/start` (whose journal payload may
       be the only durable copy of the prompt), `turn/queue`, steering,
       `notes/human/set`, and claimed queue entries; a raw active turn ID does
       not bypass it. Every other busy state shares one grace-bounded wait
       path (`pending`, `target_busy` or `queued_behind_ask`) so waiting input
       and human decisions drain without an interrupt fence.
     - **Active turn:** interrupt the active turn with a deterministic
       interrupt mutation ID, emit an `interrupted_active_turn` notice, then
       start the scheduled turn once the interrupt fence clears. If the start
       is still refused as busy (for example a draining interrupt fence),
       persist `pending` (`interrupt_pending`) and retry each tick inside
       grace; the delivered notice carries `interrupted_active_turn` as its
       reason. On a pending retry that would interrupt, the scheduler first
       checks `evener/mutation/status` for the scheduled start IDs: an
       already-accepted journaled turn is adopted without interrupting it.
       Otherwise it interrupts the active turn and submits the start under an
       unused deterministic retry ID derived from the interrupted turn, so a
       durable busy rejection journaled by a pre-upgrade daemon under the
       slot's original ID cannot poison the post-interrupt start.
     - **Other transient busy/unavailable target states:** persist `pending`
       (`target_busy` or `target_unavailable`) and retry each tick inside
       grace rather than recording a silent skip.
     - **Stopped session with unfinished input:** input that a stopped session
       still holds does not hold the fire. The start resumes the session, its
       daemon runs that input first and refuses the start as busy, and the
       fire persists `pending` (`target_busy`) and follows on a later tick.
     - **Permanent blockers:** an explicit target that is missing
       (`interrupted`, `target_missing`), a target requiring explicit resume
       (`failed`, `resume_required`), and launch rejection finish immediately
       with a `blocked` notice carrying the terminal reason and no retry; only
       grace expiry carries the pending wait reason on the notice. A sticky
       target that is missing
       still creates its replacement session. If a target disappears between
       the target read and the interrupt call, an explicit target finalizes
       once as `target_missing` (no second start attempt or duplicate failure
       streak), while a sticky target creates its replacement session.
     - On accepted dispatch, persist `active_run` (`running`), clear
       `pending`, advance `last_slot`, and emit a `delivered` notice whose
       `reason` preserves `queued_behind_ask` or `interrupted_active_turn` when
       delivery followed one of those waits.

### Outcome notifications

Every scheduled slot finishes with a `delivered` or `blocked` outcome notice;
waiting fires also emit `queued_behind_ask` or `interrupted_active_turn` when
those happen, and expose their pending attempt on the job view. Notices are
persisted per job alongside runs, projected through the hub schedule wire
surface (`pending` and `lastNotice` on `ScheduleJobView`), and rendered in the
existing `/schedules` outcome surface with the same
`evener/hub/schedule/updated` live refresh. Notices do not change roster
Needs-you or attention focus.

### Failure streaks, manual runs, and delete

- **Fail-streak pause:** Five consecutive `failed` or `interrupted` runs set
  `paused_by = "fail_streak"`. A `succeeded` run resets `fail_streak` to `0`.
  Re-enabling via `SetEnabled(true)` or `Update` with explicit `enabled = true`
  clears `paused_by` and `fail_streak` and rebases `last_slot` to `now` so
  disabled-window slots are not backfilled. Omitting `enabled` in `Update`
  preserves `existing.Enabled` without unpausing a streak pause.
- **Disable:** A scheduled slot that never started ends as `cancelled`
  (`disabled`), advances `last_slot` and emits a `blocked` notice. For a
  dispatched attempt the hub waits for receipt evidence, even while disabled.
  It tracks an accepted turn through completion or `max_run` without sending
  the prompt again. A hand edit takes effect on the next tick.
- **Manual run (`RunNow`):** The hub refuses a busy, missing or rejected
  target immediately. A stopped session with unfinished input resumes and
  refuses with `target_busy` while that input runs. After an uncertain reply,
  the hub checks for a receipt without resending. Another `RunNow` is blocked
  until the hub rules out acceptance or the accepted run ends. Manual runs
  emit no scheduled notice, leave `last_slot` alone and never re-enable a
  paused job. Cron slots due while the job is occupied still record
  `overlap_skip`.
- **Delete (`Service.Delete` / `Loop.Cancel`):** A Project Manager's delete
  resolves pending starts and cancels accepted work before removing the file,
  including operator jobs and launches without a saved session ref. An
  unconfirmed cancellation leaves the definition in place. An unrestricted
  delete removes the file first. If cancellation fails or an operator removes
  the file directly, the scheduler retries on subsequent ticks. It interrupts
  only the matching active turn and checks for a terminal outcome on an
  interrupt conflict or turn mismatch.

## Hub adapter, atomic `RequireIdle`, and remote targets

[`cmd/evener-hub/schedule_adapter.go`](../../cmd/evener-hub/schedule_adapter.go)
bridges `internal/schedule.Adapter` to the hub's real session creation,
turn-start, history-read, and interrupt paths:

- **Atomic `RequireIdle` admission:** Scheduled `StartTurn` calls set
  `TurnStartParams.RequireIdle = true` ([`appwire/types_turn.go`](../../appwire/types_turn.go)).
  - In [`agent/session_client_mutation.go`](../../agent/session_client_mutation.go),
    `AcceptClientMutationStartAs` atomically rejects with `ErrorTargetBusy` if
    a turn is active, an interrupt fence is pending, the input queue is
    non-empty, any un-incorporated start/queue/steer/whiteboard mutation is
    pending (`hasPendingClientExecution`), or the lock-free `idleBlocked`
    mirror ([`agent/session.go`](../../agent/session.go)) indicates a pending
    `ask_user`, `awaitingAnswer`, or sandbox escalation. Empty-queue
    `QueueHeld`/`SteeringHeld` flags from a prior Stop or `max_run` interrupt
    do not wedge later scheduled fires, and accepted `RequireIdle` turns
    preserve those Stop holds. Transient `RequireIdle` refusals return the
    typed busy error before journaling a new mutation, so a retry with the
    same client mutation ID can succeed once the fence or busy state clears;
    existing journal entries still replay before these checks so an uncertain
    response retry cannot duplicate a turn.
  - In [`cmd/evener/serve_acp_worker.go`](../../cmd/evener/serve_acp_worker.go),
    ACP workers enforce `RequireIdle` against active runs and pending
    permissions and mark unavailable harnesses `.NotAccepted`.
  - In [`cmd/evener-hub/session_input.go`](../../cmd/evener-hub/session_input.go),
    `RequireIdle` auto-resumes cold local/remote sessions without clearing
    Force-Stop or disconnected-ACP explicit-resume fences, and follows
    `ResumeLocks` post-`thread/clear` aliases (`resolveMutationStatusTarget`)
    before declaring a local target missing.
  - Scheduled dispatch classifies the target before starting: a pending
    `ask_user`/awaiting-answer hold queues behind the question without
    clearing it; all other waiting states (approval decisions, queued or
    claimed input, unincorporated starts, steering, and notes mutations) block
    transiently inside grace without interrupting, and a running turn with no
    waiting input is interrupted and started after its fence clears. Waiting
    input counts only while a daemon runs the session; a `notLoaded` or `closed`
    target is started, because only that start runs its input. Other
    `RequireIdle` refusals become retried pending attempts inside grace rather
    than terminal `target_busy` skips. The hub refreshes the queue projection
    when a notes mutation event commits so pending `notes/human/set` reaches
    this classification.
- **Connection detachment:** `CreateSession` and `StartTurn` strip any caller
  WebSocket via `appserver.WithoutConnection(ctx)` ([`internal/appserver/connection.go`](../../internal/appserver/connection.go))
  so browser or Manager `run_now` calls never subscribe the caller's socket to
  the target session (preserving zero-subscriber escalation behavior and
  preventing relay leaks).
- **Remote targets and history polling:**
  - `ReadTarget` probes local targets `LiveOnly: true` first (falling back to
    saved history through post-clear aliases), and probes remote targets via
    `source.ReadThread` with `WithHistoryServingFacts(ctx)` so transient
    live-read fallbacks (`ServingFacts.FallbackReason != ""`) and
    `ThreadStatusRestartRequired` defer cleanly while roster-confirmed archived
    sessions remain wakeable.
  - `PollTurn` performs one outline `ReadThread` (with `IsOutlineUnsupported`
    fallback), settles mid-run `/clear` (`liveSessionID != sessionID`) directly
    as `DaemonDead: true`, checks active/pending turn state and returned turns,
    and issues at most one targeted `ThreadTurnWindow{Turn: turnID}` lookup
    when `OlderCursor != ""`. On dead local daemons, `pollSavedTurn` reads
    saved history with the same single `TurnWindow` fallback.
  - `Interrupt` requires `ExpectedInstanceID`, maps `ErrorTargetDeleted` and
    unsaved local dead sessions to `ErrTargetMissing`, and maps any
    `CodeConflict` or known-saved/remote dead session to `ErrInterruptConflict`.

## Control surfaces (two doors, one service)

[`cmd/evener-hub/schedule_routes.go`](../../cmd/evener-hub/schedule_routes.go)
exposes one shared `internal/schedule.Service` over both hub AppWire RPCs and
the Manager `schedule` tool arm:

| Surface | Methods / Actions | Notes |
| --- | --- | --- |
| Hub RPCs (`ScopeHub`) | `evener/hub/schedule/list`, `runs`, `set_enabled`, `run_now`, `delete` | Guarded by `refuseRemoteOrigin` (hub-local only); admitted to `concurrentDispatchMethod` in [`internal/appserver/dispatch.go`](../../internal/appserver/dispatch.go) so slow spawns do not block unrelated tab RPCs. |
| Hub broadcast | `evener/hub/schedule/updated` (`EmptyParams`) | Broadcast on definition and run-state mutations so open `/schedules` views refresh immediately. |
| Manager tool | `schedule` (`list`, `get`, `create`, `update`, `delete`, `run_now`, `runs`) | The [tool adapter](../../agent/internal/hubtool/schedule.go) returns `max_run` and `keep_runs` in `list`, `get` and `create` so Managers can reuse those fields in a full `update`. AppWire uses `maxRun` and `keepRuns`. |

### Web `/schedules` page

The `/schedules` route ([`cmd/evener-hub/frontend/src/panes/schedules/`](../../cmd/evener-hub/frontend/src/panes/schedules/),
placed as a primary pane in [`DockHost.tsx`](../../cmd/evener-hub/frontend/src/shell/DockHost.tsx))
provides read and control (never definition editing):

- Lists every loaded job with name, ID, cron/timezone, derived next fire,
  target mode with clickable session links (`SessionRefLink`), `cwd`,
  `model`/`effort`, prompt preview, last run summary, active run chip, fail
  streak, fail-streak paused state, pending-attempt chip (`queued_behind_ask`,
  `interrupt_pending`, `target_busy`, `target_unavailable`), and latest outcome
  notice (`delivered`, `queued_behind_ask`, `interrupted_active_turn`,
  `blocked`).
- Expands per-job run history (`RunsDisclosure`, single-shot fetch up to
  `min(keepRuns || 20, 100)` rows) that refreshes on new runs, `keep_runs`
  changes, or WebSocket reconnect.
- Provides per-row `Run now`, `Enable`/`Disable`, and tailored confirmed
  `Delete` controls, plus a manual `Refresh` button alongside live
  `evener/hub/schedule/updated` push updates.

## Diagnostics (`evener doctor schedules`)

`evener doctor schedules` ([`cmd/evener-doctor/main.go`](../../cmd/evener-doctor/main.go),
[`agent/doctor/schedules.go`](../../agent/doctor/schedules.go),
[`internal/schedule/doctor.go`](../../internal/schedule/doctor.go)) inspects
`<hub_state_root>/schedules/` and persisted local sessions read-only without
launching any daemon:

- Resolves the default session state home via `userdirs.DefaultStateHome()`
  (matching `evener-hub`'s `DefaultStateGlob()` and ignoring per-session
  `EVENER_STATE_DIR`), with `--hub-config`, `--schedules-dir`, `--state-dir`,
  and `--json` flags.
- Emits machine-checkable findings covering `job_summary`, `toml_parse_error`,
  `state_corrupt`, `state_version_mismatch`, `state_unreadable`,
  `paused_by_fail_streak`, `explicit_session_missing`, `sticky_session_gone`,
  `session_check_unavailable`, and `target_not_checkable_offline`.

## Security boundary and explicit scope limits

- **Hub state root visibility:** every sandboxed mode masks the
  credential-bearing paths under Evener's resolved state root
  (`$XDG_STATE_HOME/evener`, or `~/.local/state/evener`), which is the default
  `<hub_state_root>`. A hub-spawned session also masks the hub-selected root's
  credential paths and its `run_dir`; a standalone session goes by its own
  environment, not `hub.toml`. [Sandbox internals](../internals/sandbox-internals.md)
  lists the paths. Scheduled jobs do not change these boundaries.
- **Explicit non-goals in v1:** no shell-command targets, no standalone CLI
  CRUD subcommand, no global dispatch concurrency cap, no per-run spend cap, no
  forced killing of an already-executing run outside `max_run`/delete
  interruption, no ephemeral worktree target mode, no retry queue beyond the
  due slot's grace window or multiple simultaneous pending slots per job, and
  no comment-preserving partial TOML rewriter.
