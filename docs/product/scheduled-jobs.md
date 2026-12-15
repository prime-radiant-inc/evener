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
  created through `Service.Create` mint `sch_`-prefixed IDs. Disabling a job
  sets `enabled = false` in `<id>.toml` only (no shadow pause in `state.json`),
  so hand-editing `enabled = true` immediately resumes scheduling.
- **State (`state.json`)** is owned exclusively by [`internal/schedule.Store`](../../internal/schedule/state.go).
  It holds a schema `version` (`1`) and a per-job map of `last_slot`,
  `fail_streak`, `paused_by` (`""` or `"fail_streak"`), `target_session` (for
  sticky jobs), an optional `active_run` (`running`), and a bounded slice of
  terminal `runs` (newest first, trimmed to `keep_runs`).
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

```mermaid
flowchart LR
  S1["Step 1: Settle StatusRunning<br/>PollTurn / enforce max_run"] --> S2["Step 2: Evaluate LatestSlot(last_slot, now]<br/>miss past grace / skip busy or overlap / dispatch"]
```

Each job has at most one `active_run` (always `running` when present):

1. **Settle `running`:** Poll the recorded turn via `Adapter.PollTurn`. A
   terminal status (`succeeded`, `failed`, `interrupted`) archives the run and
   clears `active_run`. A live turn past `def.MaxRun` triggers
   `Adapter.Interrupt` only when `sameActiveTurn` confirms the job's recorded
   turn is still active.
2. **Evaluate due slot:** For enabled, unpaused jobs, compute
   `slot = LatestSlot(last_slot, now, loc)`:
   - If `now.Sub(slot) > def.Grace`, record `missed` (`grace_expired`) and
     advance `last_slot`.
   - If `active_run != nil`, record `skipped` (`overlap_skip`) and advance
     `last_slot`.
   - Otherwise dispatch via `CreateSession` or `StartTurn` using a deterministic
     `ClientMutationID` (`sha256(jobID | slot | prompt)`). If the target is
     busy (`target.Busy` or `ErrTargetBusy`), record `skipped` (`target_busy`)
     and advance `last_slot`. On accepted dispatch, persist `active_run`
     (`running`) and advance `last_slot`.

### Failure streaks, manual runs, and delete

- **Fail-streak pause:** Five consecutive `failed` or `interrupted` runs set
  `paused_by = "fail_streak"`. A `succeeded` run resets `fail_streak` to `0`.
  Re-enabling via `SetEnabled(true)` or `Update` with explicit `enabled = true`
  clears `paused_by` and `fail_streak` and rebases `last_slot` to `now` so
  disabled-window slots are not backfilled. Omitting `enabled` in `Update`
  preserves `existing.Enabled` without unpausing a streak pause.
- **Manual run (`RunNow`):** Shares the same dispatch helper, refuses with
  `active_run` while `active_run` is set or `target_busy` / `target_missing` /
  launch rejection when the target cannot accept a turn, and never modifies
  `last_slot` or re-enables a paused job.
- **Delete (`Service.Delete` / `Loop.Cancel`):** Removes `<id>.toml` (returning
  `ErrNotFound` when absent), then cancels any `active_run` (interrupting only
  when `sameActiveTurn` matches, and polling to preserve an already-terminal
  outcome on `ErrInterruptConflict` or turn mismatch). Any `active_run` whose
  `.toml` file was deleted externally is cancelled automatically on the next
  5-second tick.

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
    preserve those Stop holds.
  - In [`cmd/evener/serve_acp_worker.go`](../../cmd/evener/serve_acp_worker.go),
    ACP workers enforce `RequireIdle` against active runs and pending
    permissions and mark unavailable harnesses `.NotAccepted`.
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
| Manager tool | `schedule` (`list`, `get`, `create`, `update`, `delete`, `run_now`, `runs`) | Registered only on Manager sessions in [`agent/session_tools_schedule.go`](../../agent/session_tools_schedule.go), passing `appwire.ScheduleRequest` / `ScheduleResponse` directly through `SessionOperationRequest.Schedule`. |

### Web `/schedules` page

The `/schedules` route ([`cmd/evener-hub/frontend/src/panes/schedules/`](../../cmd/evener-hub/frontend/src/panes/schedules/),
placed as a primary pane in [`DockHost.tsx`](../../cmd/evener-hub/frontend/src/shell/DockHost.tsx))
provides read and control (never definition editing):

- Lists every loaded job with name, ID, cron/timezone, derived next fire,
  target mode with clickable session links (`SessionRefLink`), `cwd`,
  `model`/`effort`, prompt preview, last run summary, active run chip, fail
  streak, and fail-streak paused state.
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
  credential-bearing paths (`auth-token`, `auth/`, `run/`) under Evener's
  resolved state root (`$XDG_STATE_HOME/evener`, or
  `~/.local/state/evener`), which is the default `<hub_state_root>`. A
  standalone session does not cover a `hub_state_root` elsewhere; a
  hub-spawned session also masks the hub-selected root's credential paths.
  `run_dir` is independent of both and can place rendezvous credentials
  outside either mask; scheduled jobs do not change these boundaries.
- **Explicit non-goals in v1:** no shell-command targets, no standalone CLI
  CRUD subcommand, no global dispatch concurrency cap, no per-run spend cap, no
  forced killing of an already-executing run outside `max_run`/delete
  interruption, no ephemeral worktree target mode, no pending busy-retry queue,
  and no comment-preserving partial TOML rewriter.
