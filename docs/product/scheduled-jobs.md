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
  tool. One file per job; the filename stem (`[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}`)
  is the job's canonical ID. Hand-created files use any valid stem; jobs
  created through `Service.Create` mint `sch_`-prefixed IDs.
- **State (`state.json`)** is owned exclusively by [`internal/schedule.Store`](../../internal/schedule/state.go).
  It holds a schema `version` (`1`) and a per-job map of `last_slot`,
  `fail_streak`, `paused_by`, `target_session` (for sticky jobs), an optional
  `active_run`, and a bounded slice of terminal `runs` (newest first).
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
| `sandbox` | No (forbidden on explicit refs) | launch default | Optional sandbox override for newly created sessions; omitted inherits `launch.toml`. |
| `prompt` | Yes | — | Prompt sent as a user turn on each fire. |
| `grace` | No | `6h` | Maximum lateness (minimum `1m`) before a due slot records `missed` instead of firing. |
| `max_run` | No | `45m` | Maximum run duration (minimum `1m`) before the hub interrupts the active turn. |
| `keep_runs` | No | `20` | Terminal run records retained in `state.json` per job (`>= 1`). |
| `created_by` | No | `"file"` / `"user"` / `"model:<ref>"` | Provenance marker set at creation and preserved across updates. |
| `created_at` | No | creation time / mtime | RFC3339 UTC timestamp preserved across updates. |

### Cron and DST rules

[`internal/schedule/cron.go`](../../internal/schedule/cron.go) evaluates 5-field
Vixie cron (when both day-of-month and day-of-week are restricted, a date
matching either fires):

- **Spring-forward gap:** wall times that do not exist on a spring-forward
  transition are skipped rather than shifted.
- **Fall-back repeat:** ambiguous wall times fire once, at the earlier offset.
- **Collapse across downtime:** `Occurrences(after, now, loc, cap)` evaluates
  `(after, now]` and collapses missed periods to the single latest match,
  recording the number of skipped earlier slots in `collapsed_count`.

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

## Dispatch loop, recovery, and lifecycle

[`internal/schedule/loop.go`](../../internal/schedule/loop.go) runs one
background goroutine per hub (`Loop.Start` / `Loop.Stop`, wired at boot and
shutdown in [`cmd/evener-hub/schedule_wiring.go`](../../cmd/evener-hub/schedule_wiring.go)).
A capacity-1 semaphore (`passSem`) serializes `Tick`, `Reconcile`, `RunNow`,
`Cancel`, `Update`, and `SetEnabled` without holding `Store` locks across
adapter RPCs. Between ticks, `nextWakeDelay` sleeps until the next due slot or
active-run poll interval (`5s`) and wakes immediately on `wakeCh` after CRUD
mutations.

```mermaid
flowchart LR
  S1["Step 1: Settle StatusRunning<br/>PollTurn / enforce max_run"] --> S2["Step 2: Retry StatusPending<br/>LookupTurn/Created -> grace -> dispatch"]
  S2 --> S3["Step 3: Evaluate (last_slot, now]<br/>miss past grace / overlap skip / claim+dispatch"]
```

Each job has at most one `active_run` (`pending` or `running`):

1. **Step 1 (`running`):** Poll the recorded turn via `Adapter.PollTurn`. A
   terminal status (`succeeded`, `failed`, `interrupted`) archives the run and
   clears `active_run`. A live turn past `max_run` triggers `Adapter.Interrupt`
   only when `sameActiveTurn` confirms the job's recorded turn is still active.
2. **Step 2 (`pending`):** First check `LookupTurn` / `LookupCreated` using the
   deterministic `ClientMutationID` so an already-landed turn or session is
   adopted instead of duplicated. Otherwise expire to `missed` (`grace_expired`)
   once past `grace`, or attempt dispatch. A busy target keeps the run
   `pending` and retries on later ticks until `grace` expires.
3. **Step 3 (new occurrences):** For enabled, unpaused jobs, enumerate
   `(last_slot, now]`. Slots older than `grace` record `missed`
   (`grace_expired`); due slots while `active_run` is non-nil record `skipped`
   (`overlap_skip`); otherwise the hub persists `active_run` (`pending`) and
   advances `last_slot` before calling the adapter.

### Failure streaks, restart reconciliation, manual runs, and delete

- **Fail-streak pause:** Five consecutive `failed` or `interrupted` runs set
  `paused_by = "fail_streak"`. A `succeeded` run resets `fail_streak` to `0`.
  Re-enabling via `SetEnabled(true)` or `Update` with explicit `enabled = true`
  clears `paused_by` and `fail_streak` and rebases `last_slot` to `now` so
  disabled-window slots are not backfilled. Omitting `enabled` in `Update`
  preserves `existing.Enabled` without unpausing a streak pause.
- **Boot reconciliation (`Loop.Reconcile`):** Runs once at hub startup before
  entering the tick loop. `running` runs are polled (settled if terminal, kept
  if still live); `pending` runs check `LookupTurn` / `LookupCreated` to adopt
  landed work (preserving sticky `target_session` even if Turn 1 failed after
  spawn) and otherwise settle `interrupted` (or clear if manual).
- **Manual run (`RunNow`):** Refuses with `active_run` while `active_run` is
  set, or `target_busy` / `target_missing` / launch rejection when the target
  cannot accept a turn. Never modifies `last_slot` and never re-enables a
  paused job.
- **Delete (`Service.Delete` / `Loop.Cancel`):** Removes `<id>.toml` first so
  no new slot can fire, then cancels any `active_run` (interrupting only if
  `sameActiveTurn` matches, and polling to preserve an already-terminal
  outcome on `ErrInterruptConflict` or turn mismatch). Retrying `delete` after
  the file is removed retries cancellation of any remaining `active_run`.

## Hub adapter, atomic `RequireIdle`, and remote targets

[`cmd/evener-hub/schedule_adapter.go`](../../cmd/evener-hub/schedule_adapter.go)
bridges `internal/schedule.Adapter` to the hub's real session creation,
turn-start, history-read, interrupt, and `CreationStore` paths:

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
    preserve those Stop holds.
  - In [`cmd/evener/serve_acp_worker.go`](../../cmd/evener/serve_acp_worker.go),
    ACP workers enforce `RequireIdle` against active runs and pending
    permissions, mark unavailable harnesses `.NotAccepted`, and map idle
    interrupts to `session is not processing`.
  - In [`cmd/evener-hub/session_input.go`](../../cmd/evener-hub/session_input.go),
    `RequireIdle` auto-resumes cold local/remote sessions without clearing
    Force-Stop or disconnected-ACP explicit-resume fences, and follows
    `ResumeLocks` post-`thread/clear` aliases (`resolveMutationStatusTarget`)
    before declaring a local target missing.
- **Connection detachment:** `CreateSession` and `StartTurn` strip any caller
  WebSocket via `appserver.WithoutConnection(ctx)` ([`internal/appserver/connection.go`](../../internal/appserver/connection.go))
  so browser or Manager `run_now` calls never subscribe the caller's socket to
  the target session (preserving zero-subscriber escalation behavior and
  preventing relay leaks).
- **Remote targets and post-`thread/clear` reads:**
  - `ReadTarget` probes local targets `LiveOnly: true` first (falling back to
    saved history through post-clear aliases), and probes remote targets via
    `source.ReadThread` with `WithHistoryServingFacts(ctx)` so transient
    live-read fallbacks (`ServingFacts.FallbackReason != ""`) and
    `ThreadStatusRestartRequired` defer cleanly while roster-confirmed archived
    sessions remain wakeable.
  - `PollTurn` uses `ItemsViewOutline` (with legacy fallback), bounded
    `OlderCursor` pagination, and a targeted `ThreadTurnWindow{Turn: turnID}`
    lookup (for both live/remote and archived local `pollSavedTurn`), plus
    post-`thread/clear` bare-`ThreadID` reads across
    [`RemoteHubSource`](../../cmd/evener-hub/internal/appsource/remote_hub_source.go).
  - `LookupTurn` routes through `hubMutationStatus`
    ([`cmd/evener-hub/app_mutation_status.go`](../../cmd/evener-hub/app_mutation_status.go)),
    which enforces `deletionFenceError` and follows post-clear aliases.

## Control surfaces (two doors, one service)

[`cmd/evener-hub/schedule_routes.go`](../../cmd/evener-hub/schedule_routes.go)
exposes one shared `internal/schedule.Service` over both hub AppWire RPCs and
the Manager `schedule` tool arm:

| Surface | Methods / Actions | Notes |
| --- | --- | --- |
| Hub RPCs (`ScopeHub`) | `evener/hub/schedule/list`, `runs`, `set_enabled`, `run_now`, `delete` | Guarded by `refuseRemoteOrigin` (hub-local only); admitted to `concurrentDispatchMethod` in [`internal/appserver/dispatch.go`](../../internal/appserver/dispatch.go) so slow spawns do not block unrelated tab RPCs. |
| Hub broadcast | `evener/hub/schedule/updated` | Broadcast on definition and run-state mutations so open `/schedules` views refresh immediately. |
| Manager tool | `schedule` (`list`, `get`, `create`, `update`, `delete`, `run_now`) | Registered only on Manager sessions in [`agent/session_tools_schedule.go`](../../agent/session_tools_schedule.go), routed through `SessionOperationRequest.Schedule`. |

### Web `/schedules` page

The `/schedules` route ([`cmd/evener-hub/frontend/src/panes/schedules/`](../../cmd/evener-hub/frontend/src/panes/schedules/),
placed as a primary pane in [`DockHost.tsx`](../../cmd/evener-hub/frontend/src/shell/DockHost.tsx))
provides read and control (never definition editing):

- Lists every loaded job with name, ID, cron/timezone, derived next fire,
  target mode with clickable session links (`SessionRefLink`), `cwd`,
  `model`/`effort`, prompt preview, last run summary, active run chip, fail
  streak, and paused state.
- Expands per-job paged run history (`RunsDisclosure`, 20 per page) that
  invalidates on new runs or `keep_runs` changes and self-heals on WebSocket
  reconnect.
- Provides per-row `Run now`, `Enable`/`Disable`, and confirmed `Delete`
  controls, plus a `Retry cancel` action on orphaned active-run warnings when a
  file was removed while an active run remained.
- Subscribes to `evener/hub/schedule/updated` with a 5-second visible fallback
  poll while a run is active or a slot is due.

## Diagnostics (`evener doctor schedules`)

`evener doctor schedules` ([`cmd/evener-doctor/main.go`](../../cmd/evener-doctor/main.go),
[`agent/doctor/schedules.go`](../../agent/doctor/schedules.go),
[`internal/schedule/doctor.go`](../../internal/schedule/doctor.go)) inspects
`<hub_state_root>/schedules/` and persisted session metadata read-only without
launching any daemon:

- Resolves the default session state home via `userdirs.DefaultStateHome()`
  (matching `evener-hub`'s `DefaultStateGlob()` and ignoring per-session
  `EVENER_STATE_DIR`), and evaluates explicit `hub.toml` `state_glob` patterns
  directly via `DoctorInput.StateGlob`.
- Emits machine-checkable findings (`--json` or rendered text) covering
  `job_summary` (with latest-match `next_fire`), `toml_parse_error`,
  `state_corrupt`, `state_version_mismatch`, `state_unreadable`,
  `next_fire_past_grace`, `run_past_max_run`, `pending_past_grace` (including
  stuck pending/claimed runs), `paused_by_fail_streak`,
  `explicit_session_missing`, `sticky_session_gone`,
  `session_check_unavailable`, `target_not_checkable_offline`, `target_drift`
  (CWD, provider-aware model, and sandbox comparison), and
  `orphan_state_entry`.

## Security boundary and explicit scope limits

- **Hub state root visibility:** `<hub_state_root>` is not masked inside
  sandboxed sessions (by explicit product decision); sandboxed sessions'
  ability to read files under `<hub_state_root>` is unchanged by scheduled
  jobs.
- **Explicit non-goals in v1:** no shell-command targets, no standalone CLI
  CRUD subcommand, no global dispatch concurrency cap, no per-run spend cap, no
  forced killing of an already-executing run outside `max_run`/delete
  interruption, no ephemeral worktree target mode, and no comment-preserving
  partial TOML rewriter.
