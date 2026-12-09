# Scheduled jobs: design

Status: phase-1 design. Three review rounds and a simplification pass, then scope set by Jesse:
sticky session reuse by default, a Schedules page for reading and control, no shell target, no CLI.
The state root stays unmasked by Jesse's decision.

Supersedes the design sketch in §7 of
`docs/research/2026-12-05-scheduled-jobs-in-coding-agents.md`; the survey, the product citations,
the rejected alternatives, and the phase-2 features stay there.

Evidence base: the report (22 harnesses, 24 papers) and a read of the hub code at `9b1f2a1369`.

---

## 1. Shape

A schedule is a small TOML file. The hub owns it, watches it, and fires it. A fire sends a prompt
into the job's session, or into a new one, and writes one run record. The session transcript is the
narrative; the run record is the index.

```
<HubStateRoot>/schedules/morning.toml   intent, source of truth, hand-editable
<HubStateRoot>/schedules/state.json     last slot, fail streak, the live run, recent run records
sessions                                what actually happened
```

Three stores, each with one job. A stored next-run time rots after a tzdata update, a hand edit, or
a clock jump, so the next fire is always derived. The derivation includes the due past: an enabled,
unpaused job with an unhandled slot inside `grace` reports that slot as its next fire, so the page
can see a due job and poll it until the slot is handled (§11.1). A log that also held intent would
have to be compacted, and compaction rewrites the file readers are paging.

Everything a fire does is a session. There is no shell mode: a command is a prompt that runs one.

## 2. Why the hub owns it

`job_watch` timers are process-local and are cancelled on restore (`agent/watch_expiry.go:105-158`).
A session's death ends its timers, so nothing process-local can fire while nobody is watching. The
hub is the only always-on process; it already holds a host lock (`cmd/evener-hub/internal/hostlock`)
and a versioned, fsatomic store (`cmd/evener-hub/internal/hostops/store.go`). The ACP protocol
contributes `session/new` and `session/load` and no scheduling concept, so a harness-side owner is
not available either.

`job_watch` is not extended: `repeat_seconds` is a live loop with no calendar, zone, catch-up, or
run identity.

## 3. Decisions

| # | Decision | Choice |
| --- | --- | --- |
| S1 | Owner | The hub, under `cfg.HubStateRoot` |
| S2 | Scope | Hub-global; no per-project schedules |
| S3 | Definitions | One TOML file per job; the filename stem is the job id |
| S4 | Runtime state | `schedules/state.json`: last slot, streak, target session, live run, bounded run records |
| S5 | Next fire | Derived from the file and `last_slot` on every decision; never stored |
| S6 | Trigger | 5-field cron plus `@daily`/`@hourly`/`@weekly`/`@monthly` |
| S7 | Timezone | IANA per job, required, never inferred at fire time |
| S8 | Target | `session = "sticky"` (default): one session per job, created on the first fire. `"fresh"` starts a new one. An explicit ref reuses that session |
| S9 | Overlap | `skip`: a slot with a live run is recorded skipped |
| S10 | Missed runs | One catch-up if the latest slot is within `grace`; otherwise `missed` |
| S11 | Busy target | A run whose target is mid-turn waits, retrying each tick, and turns into `missed` when the slot leaves `grace` |
| S12 | Autonomy | `NonInteractive`; `sandbox` optional and inherited from `launch.toml` when absent |
| S13 | History | Bounded run records per job; the session transcript is joined in |
| S14 | Authority | Manager-only `schedule` tool; the page and the file for the user; containment, not access control |
| S15 | Failure | Streak auto-pauses at 5; one repair turn goes to the creating session |
| S16 | Surfaces | Manager tool, Schedules page (read and control), `evener doctor schedules`. No CLI |

## 4. Definition

```toml
# schedules/morning.toml
id         = "morning"                    # optional; must equal the filename stem
name       = "Morning PR review"
enabled    = true

cron       = "30 8 * * MON-FRI"           # 5-field, or @daily / @hourly / @weekly / @monthly
timezone   = "America/Los_Angeles"        # required IANA zone

session    = "sticky"                     # sticky | fresh | local:01J8Z4K7Q2
model      = "anthropic/claude-sonnet-4.5"  # used when the target session is created
# effort   = "high"                        # optional
cwd        = "/home/jesse/git/repo"       # used when the target session is created
prompt     = "Review pull requests opened since the last run."
# sandbox  = "read-only"                   # optional; off | read-only; absent means launch.toml decides

grace      = "6h"                         # catch-up and busy-target bound; minimum 1m
max_run    = "45m"                        # minimum 1m
keep_runs  = 20                           # minimum 1

# declaration_key = "pr-review"           # optional, unique across jobs; makes create an upsert
created_by = "model:local:01J8Z4K7Q2"     # user | model:<canonical ref> | file
created_at = "2026-12-07T16:04:00Z"
```

The filename stem is the job id: the tool mints `sch_` plus base32, and a hand-written
`schedules/morning.toml` is the job `morning`. `id`, when present, must equal the stem.

Unknown keys are errors. A file that fails to parse leaves the previous good definition in force: the
hub keeps the last parse, reports the failure in doctor, and never fires a half-parsed job. One key
still wins: an explicit root `enabled = false` disables its job even when another field fails
validation, because the loader reads the root `enabled` from the broken file too. A user who breaks a
cron line and then clicks Disable gets a stopped job, an intact broken edit, and the validation error
in doctor; the cached definition keeps serving the other fields. A malformed root `enabled`
value is replaced in place: Disable never appends a second `enabled` key that would leave the
file unparseable as a duplicate. `set_enabled` confirms Disable only once the job can no longer
dispatch.

`session` decides what a fire targets:

- `sticky`, the default, gives the job a persistent session. The first fire creates it from `model`,
  `effort`, `cwd`, and `sandbox`; the hub stores the resulting ref in state and every later fire
  sends a turn into it. Continuity is the point: a job that says "since the last run" means it.
- `fresh` starts a new session per fire, as the earlier design did. Bounded context per run, and the
  run's session is the durable record of that fire.
- An explicit ref (`local:01J8Z4K7Q2`) points the job at a session the user already owns. `model`,
  `cwd`, and `sandbox` are then unused and `sandbox` is an error (§5); the session keeps its own
  working directory, model, and policy.

For `sticky`, `model` and `cwd` apply at creation and are not re-applied afterwards: changing them
edits what the next *new* target would be, not the live one. Doctor warns when the file's `cwd`
differs from the target session's, so the mismatch is visible instead of silent.

## 5. Validation

- `cron` is 5 fields over `*`, values, `*/n`, ranges, lists, and `mon`–`sun` / `jan`–`dec`. `L`, `W`,
  `?`, and a seconds field are rejected with the field named. Day-of-month and day-of-week both
  constrained use Vixie OR.
- `timezone` must resolve with `time.LoadLocation`; `""` and `"Local"` are errors, so a job never
  silently follows the host. The hub and doctor binaries import `_ "time/tzdata"` so the table
  travels with them; host zoneinfo still wins when present.
- `cwd` is required and absolute unless `session` is an explicit ref. The hub otherwise falls back to
  its own working directory (`cmd/evener-hub/spawn.go:1012-1017`), which is never what a job means.
- `model` is required unless `session` is an explicit ref. Without one the hub rejects the start with
  `InvalidParams("model is required")` (`cmd/evener-hub/app_threadlifecycle.go:690-693`).
- `session` is `sticky`, `fresh`, or a ref containing `:` that parses as a canonical session ref with
  `appwire.ParseRef`.
- `prompt` is required and non-empty. `name` defaults to the job id, and `enabled` defaults to true.
- `sandbox` is `off` or `read-only`, and is refused when `session` is an explicit ref: the target
  runs with the session's existing policy, and a setting that silently does nothing is an error, not a
  default.
- `grace`, `max_run`, and `keep_runs` are optional, defaulting to `6h`, `45m`, and `20`.
- `created_at` is RFC3339 when present; a file without it anchors at the file's mtime.
- `grace`, `max_run` parse as Go durations with a `1m` floor; `keep_runs` is at least 1.
- The job id matches `[a-z0-9][a-z0-9._-]{0,63}` with no `..`, so it is a legal worktree and branch
  component later.
- `declaration_key` is unique across jobs; a second file claiming one is an error on the later file.
- `created_by` is `user`, `model:<canonical ref>`, or `file`. A file without it loads as `file`.

## 6. Runtime state

```json
{
  "version": 1,
  "jobs": {
    "morning": {
      "last_slot": "2026-12-07T16:30:00Z",
      "fail_streak": 0,
      "paused_by": "",
      "paused_file_hash": "",
      "repair_sent_at": "",
      "repairs_total": 0,
      "repair_error": "",
      "target_session": "local:01J8Z4K7Q2",
      "active_run": null,
      "runs": [
        {
          "run_id": "run_5Q2N7C",
          "slot": "2026-12-07T16:30:00Z",
          "manual": false,
          "collapsed_count": 0,
          "status": "succeeded",
          "reason": "",
          "session_id": "01J8Z4K7Q2",
          "instance_id": "01J8Z4K7Q2-i3",
          "ref": "local:01J8Z4K7Q2",
          "turn_id": "01J8Z4K7Q2-t9",
          "attempt": 1,
          "target_recreated": false,
          "started_at": "2026-12-07T16:30:01Z",
          "ended_at": "2026-12-07T16:31:12Z",
          "error": ""
        }
      ]
    }
  }
}
```

- `last_slot` is the most recent slot the scheduler acted on, whether it ran, skipped, or missed. It is
  the deduplication marker: a restart, a second tick, or a duplicate timer sees `slot <= last_slot` and
  does nothing. It is written in the same atomic write as the run record that consumes the slot,
  before dispatch.
- `target_session` is the sticky job's session ref, empty until the first fire creates it. For an
  explicit ref it is unused, and for `fresh` it stays empty. The instance id is not stored: a
  `thread/clear` replaces the instance while keeping the ref, so each fire reads the thread and takes
  the live instance (§9).
- `active_run` is the one live run, or null. It carries its own status (`claimed`, `pending`, or
  `running`), so overlap and restart reconciliation are a null check plus a status read.
- `runs` holds terminal records only, newest first, bounded by `keep_runs`. `active_run` never counts
  against it and is never trimmed.
- `ref` on a run is the target ref at dispatch time. A poll, a `max_run` interrupt, and a delete use
  the run's `ref` with its recorded session and turn ids, so editing a job's target mid-run — even to
  a session on another hub — cannot reroute a live run's polling (`cmd/evener-hub/app_sources.go:17-37`
  selects the source by ref). An edited target applies to later runs only.
- `attempt` counts dispatch attempts for one slot. It increments only on a definitive rejection, so a
  retry after a lost response reuses the mutation id and the daemon replays instead of starting a
  second turn (§9).
- `paused_by` is `""`, `fail_streak`, or `user`. `enabled = false` in the file means paused by the
  user. `paused_file_hash` is the file's sha256 at the moment the streak paused it, so fixing the file
  by hand resumes the job (§10).
- A job with no state entry starts at `max(created_at, file mtime)`, so a job created at 09:00 never
  backfills an 08:00 slot. A resume sets `last_slot` to the resume instant.
- Losing `state.json` loses where we are, not what should happen: every job reloads at
  `max(created_at, file mtime)` and the first pass applies at most one catch-up. A loss can re-fire a
  recent slot and un-pause a fail-streak job; that is the cost of one state file, and why it is
  fsynced. A sticky job that loses its state creates one new session and carries on with an empty
  context, which is the same recovery a user gets from a new chat.

Writes use `execsupport/fsatomic` with owner-only mode. `fsatomic.Write` can return `ErrPublished`
after the rename has landed (`execsupport/fsatomic/fsatomic.go:15-20,34-36,84-94`); that means
committed, so it is treated as success.

An unknown `version` puts the scheduler in read-only mode: definitions load, nothing dispatches,
nothing is written, doctor reports. A newer hub's state is never overwritten by an older binary.

## 7. Time

### 7.1 Occurrences

Compute in the job's zone, store UTC instants. Enumerate matching instants in `(last_slot, now]` by
iterating matches forward from `last_slot`, not by scanning minutes. The due slot is the latest match;
earlier matches are counted into `collapsed_count`, capped at 1,000.

Nothing is dispatched for a slot at or below `last_slot`.

### 7.2 DST

- A nonexistent local time (spring forward) is skipped. The job does not shift onto a later slot, so
  `0 2,3 * * *` still fires at 03:00 and a 15-minute schedule is not swallowed.
- A duplicated local time (fall back) fires once, resolved to the earlier offset. Enumerating local
  wall times rather than UTC instants is what makes this hold.
- Both are unit-tested against `America/New_York` and `Australia/Lord_Howe` (a 30-minute transition)
  with a fake clock.

Skipping rather than shifting matches crontab and `robfig/cron`; the research report's §4.7 and §7.5
are corrected to match.

### 7.3 Clock jumps

The loop wakes at least once a minute: it arms its timer for `min(next_due, now + 60s)` and recomputes
from the file on each wake.

This is not incidental. Go timers run on a monotonic clock, which stops while the host is suspended
and ignores forward wall-clock steps, so a timer armed for 08:30 at 23:00 still has nine hours left
after a laptop sleeps through the night. The minute ceiling turns any forward jump, suspend, or resume
into a normal catch-up decision within a minute; a backward jump cannot drift the calendar because
the next occurrence is derived, never incremented.

## 8. Dispatch

Every decision is a state transition in one pass; nothing blocks the loop.

```mermaid
flowchart TD
  T[Tick: min next due, now + 60s] --> L[Load definitions + state]
  L --> S1{active_run running?}
  S1 -- yes --> E{Turn ended or max_run passed?}
  E -- ended --> RT[Record terminal, clear active_run]
  E -- max_run --> I[Interrupt, record interrupted]
  E -- no --> O
  S1 -- no --> S2{active_run claimed or pending?}
  S2 -- yes --> AD{LookupTurn: receipt for the original mutation id?}
  AD -- yes --> R2[Adopt the turn, record running]
  AD -- no --> PA{Job paused or disabled?}
  PA -- yes --> WD[Paused: expires to missed at grace; no dispatch]
  PA -- no --> GC{Slot past grace?}
  GC -- yes --> MX[Record missed: grace_expired]
  GC -- no --> B{Target free?}
  B -- yes --> ST[Create or start turn, record running]
  B -- no --> P[Keep waiting]
  S2 -- no --> Q[Nothing to settle or retry]
  RT --> O{Occurrence in last_slot..now?}
  I --> O
  ST --> O
  P --> O
  MX --> O
  WD --> O
  R2 --> O
  Q --> O
  O -- no --> T
  O -- yes --> G{Within grace?}
  G -- no --> MS[Record missed, advance last_slot]
  G -- yes --> A{active_run set?}
  A -- yes --> SK[Record skipped: overlap, advance last_slot]
  A -- no --> EN{Enabled and not paused?}
  EN -- no --> T
  EN -- yes --> CL[Claim, advance last_slot, fsync]
  CL --> W{Mode is fresh, or sticky with no target session?}
  W -- yes --> C[Create with Input; turn 1 starts, record running]
  W -- no --> S[Read target, start turn, record running]
```

Every tick runs the same three steps in the same order, so no branch starves another:

1. **Settle** a `running` run: poll, record terminal, or enforce `max_run`.
2. **Retry** a `claimed` or `pending` run — but never a paused one: the effective pause applies
   before any retry, so a run that was pending when the user disabled the job expires to `missed`
   instead of firing after Disable. Tracking a turn already accepted continues regardless of the
   pause, and `run_now` still runs a paused job (§12). For an unpaused run: check the slot's `grace`
   deadline first — an expired slot records `missed: grace_expired` even if the target is idle now —
   then attempt dispatch against the target, and keep waiting when it is busy. A target that frees up
   on a tick that also has a due slot still gets its retry here.
3. **Then** decide the occurrence in `(last_slot, now]`: a slot with `active_run` still set is
   `skipped`, a free job claims.

A `* * * * *` job with a 45-minute run is the case that forces this order: every tick has a due slot,
so any ordering that reaches the occurrence first would never poll the run, never clear it, and skip
every later slot forever.

- `claimed` is durable: the run is written and fsynced before the session starts, so a crash leaves a
  record to reconcile rather than a silent double fire.
- A created session starts its turn inside the create call: `hubThreadStart` sends `params.Input` as
  turn 1 in `finishLocalThreadStart` (`cmd/evener-hub/app_threadlifecycle.go:513-517`). That run goes
  straight to `running`, and only an existing target takes the separate `Start` path. Sending `Input`
  and then also calling `Start` would dispatch the prompt twice.
- The due slot is consumed on every branch, including `skipped`, or it re-evaluates every tick until
  it falls out of range. `pending` holds the run, not the slot: `last_slot` advanced at claim, and a
  later slot is still `skipped` because `active_run` is set, so a pending run blocks the job until it
  starts or expires.
- The loop is one goroutine the hub starts at boot and stops on shutdown. The host lock the hub
  already takes (`cmd/evener-hub/internal/hostlock`) means one hub, so one loop; a second tick from a
  timer race is harmless because `last_slot` is the dedupe marker.
- A busy target is ordinary, not exceptional: the job's sticky session is also the user's chat, and
  the user may be mid-turn at 08:30. Busy means a running turn, a pending question, an awaiting
  answer, or a live escalation. A session resting on `ask_user` has no active turn, so an unfenced
  start would be recorded as its answer (`agent/session_client_mutation_ask.go:88-90`,
  `agent/session_tools_ask.go:304-311`). Waiting inside `grace` is what makes sticky default usable,
  and a second slot that arrives meanwhile is `skipped: overlap`.

  Two more states read idle but are not. A queue parked by a Stop reads as resting
  (`agent/session_state.go:72-76`), and a start releases the hold
  (`agent/session_client_mutation.go:742-749`), so an unfenced scheduled fire would both consume
  its slot and run the user's parked follow-up; only the user's own message may release a parked
  queue. A cold target is worse: the saved read leaves `AskPending` false by design
  (`cmd/evener-hub/app_threadread.go:1918-1925`), the daemon restores the unanswered question on
  resume (`agent/session_init.go:1708-1730`), and a start carrying input retries after the resume
  (`cmd/evener-hub/session_input.go:94-104`), so the scheduled prompt becomes the question's answer.
  Busy therefore also means a resting queue with depth above zero, and a cold target whose saved
  history shows an unanswered ask or awaiting-answer round. A steer parked by a Stop reads as resting
  too: it lives in `pendingMutations` as a not-yet-incorporated steering mutation
  (`agent/session_client_mutation_queue.go:1637-1653`), and a start would release the hold
  (`agent/session_client_mutation.go:749`), so a pending steering mutation counts as busy the same
  way a parked queue does. A whiteboard note parked by a Stop (`notes/human/set`) rests in
  `pendingMutations` the same way and is busy while it waits. The start path resumes a cold target
  without input, re-checks busy against the restored state, and delivers the prompt only when it is
  idle; a restored question keeps an automatic fire `pending` inside `grace`, `run_now` returns
  `target_busy`, and a repair records `repair_error`.

## 9. Launch

Two paths, both already in the hub.

**A new session** (`fresh`, or a sticky job's first fire) goes through `ThreadStartParams` and the
hub's start function (`cmd/evener-hub/session_tools.go:582-587`) → `routeThreadStart` /
`prepareLocalSpawn` (`cmd/evener-hub/app_threadlifecycle.go:79,536-725`), including
`relays.startRelayForThread`, which `hubThreadStart` does not do on its own
(`cmd/evener-hub/app_rpc.go:1741-1754`). It carries `Model`, `ReasoningEffort`, `CWD`, `Input`,
`NonInteractive: true`, `ClientMutationID`, and `LaunchOverrides` only with `Sandbox` when the job
sets it. A job that omits `sandbox` inherits the user's `launch.toml` layers instead of silently
stripping a workspace-write floor.

**A turn in an existing session** goes through `sessionOperations.Start` with
`TurnStartParams{Ref, ExpectedInstanceID, ClientMutationID, Input, RequireIdle: true}`
(`cmd/evener-hub/session_input.go:11`), the same call `createHubDelegate` uses
(`agent/session_tools_hub.go:832-836`) and the repair turn uses (§10). It returns
`TurnStartResponse{Turn{ID, Status}}`, so the run records a `turn_id` and can be polled and bounded.
`RequireIdle: true` moves the busy and fence invariants onto the owning hub and daemon atomically,
local and remote alike: the owning hub cold-resumes a closed, retiring, or archived target without
unarchiving it via automatic resume (never clearing a Force-Stop or disconnected-ACP explicit-resume
fence), and the target daemon atomically rejects the turn with typed `ErrorTargetBusy` if any active
turn, draining interrupt, pending ask, awaiting answer, escalation, ACP permission, resting queue, or
parked steering/whiteboard mutation exists — preserving `QueueHeld` and `SteeringHeld`. A target
carrying a resume fence (Force-Stop or disconnected ACP harness) is refused as a launch rejection,
local and remote alike: the fence is the user's, and a scheduled, repair, or manual run never clears
it. Permanent `max_turns` budget exhaustion stamps typed `ErrorBudgetExhausted` and records one
failed run rather than retrying until `grace`.

Polling is by session id and turn id, never by ref alone: `thread/clear` keeps the workspace ref and
replaces the session (`docs/product/session-input.md:35-45`), so a poll that follows the ref into the
replacement can miss the completed turn and leave the run active. The run records its session at
dispatch, and a poll whose ref now resolves to a replacement reads the original session's saved
history for the old turn. On a remote hub that read addresses the original by its bare thread id,
without the workspace ref, so the remote resolves the original session directly instead of dialing
the replacement. Later fires keep using the workspace ref.

`ExpectedInstanceID` is required: the daemon refuses a start without one with
`InvalidParams("expectedInstanceId is required")` (`server/appwire_thread_settings.go:174-185`, through
`server/appwire_turn_handlers.go:384-398`). Each fire reads the target first (`ReadThread`, no turns)
and passes its current instance, which is also how a `thread/clear` replacement is picked up: the read
returns the new instance, and a stale-instance rejection between read and start is answered by
reading once more and retrying.

`NonInteractive` and `sandbox` are creation-time properties; `TurnStartParams` carries neither
(`appwire/types_turn.go:1006-1019`). They apply when the schedule creates its sticky session. An
existing target runs with its own autonomy and sandbox, which is why §5 refuses a `sandbox` override
on an explicit ref and why a user who wants a restricted target creates one by launching a session
with that policy first.

The busy case is explicit: the daemon refuses a start while a turn is active with
`Conflict("turn is already active")` (`agent/session_client_mutation.go:717-735`). The run becomes
`pending` and the next tick retries. `Queue` is never used for a run: it returns only a receipt and
no turn id (`appwire/types_turn.go:1246-1248`), which would leave completion and `max_run`
unobservable.

`ClientMutationID` is `sha256(job id | slot | attempt)`. A retry after a definitive rejection
increments `attempt`, because the daemon replays a settled rejection for a repeated id. A retry after
an uncertain outcome reuses the same id, so acceptance replays instead of starting a second turn. A
manual `run_now` run keys its id on `run.RunID` instead of the slot, and a manual run never
re-dispatches after an uncertain outcome: the loop adopts a turn that already landed and otherwise
clears the run, so a `run_now` that reported failure never fires later on its own.

An uncertain start (a lost response) resolves before the retry's grace or busy check: the loop asks
`evener/mutation/status` (`appwire/types_turn.go:1204-1217`) for the original mutation id. A receipt
with a turn id makes the run `running` with it; no receipt means the start never landed, and the
retry proceeds to the grace and busy checks and resends with the original id. This is
`LookupCreated`'s counterpart on the Start path: a lost start response no longer sits `pending`
until `missed` while its turn runs untracked.

The start returns when the turn is accepted, not when it ends. Each tick polls the live run's
`turn_id` and writes `succeeded`, `failed`, or `interrupted` when it ends. A user pressing Stop ends
the turn as `TurnStatusInterrupted` (`appwire/types_protocol.go:406-409`), which is the run's
`interrupted`, not its `failed`. The same tick enforces `max_run` by interrupting the session past its
limit.

## 10. Failure and repair

A run that ends failed or interrupted increments `fail_streak`; a successful run clears it. At 5
consecutive failures the job is paused with `paused_by = "fail_streak"` and `paused_file_hash` set to
the file's current hash. A job the user disabled, or a pause the user already set, is never
overwritten by the streak pause, and a disabled job sends no repair turn at the streak.

The pause sends one repair turn into the session that created the job when `created_by = model:<ref>`:
a prompt carrying the job id, cron, cwd, and last error, with the error marked as untrusted data.
Delivery uses the same `sessionOperations.Start` path, with `ManagerProof = nil`
(`cmd/evener-hub/session_input.go`), reading the creator's instance first (§9). A creator that is
mid-turn is not a repair target either: the current turn can end with a question, and the daemon
drains queued user input as a reply at that boundary (`agent/session_lifecycle.go:427-455`), so a
queued repair would answer the question on the user's behalf. No repair is ever queued. A busy
creator — mid-turn, resting on a question, awaiting an answer, holding a live escalation, or holding
a parked queue, steer, or whiteboard note — records
`repair_error` without sending, and a deleted creator records `repair_error` too, which doctor and
`list` show.

A repair turn never clears the streak. Resuming is a property of the file: `set_enabled` to `true` on
the page, `update` with `enabled = true` from the tool, or a hand edit that changes the file's hash
while `enabled = true`, clears `paused_by`, `fail_streak`, and `repair_sent_at` and sets `last_slot`
to now. `repairs_total` caps a job's lifetime repairs at three and resets only after a run succeeds,
so fail-five → repair → resume cannot loop.

## 11. Authority and surfaces

- The `schedule` tool is offered to Manager sessions only, gated the way `session_control` is
  (`agent/session_tools_hub.go`). This is containment, not access control: with `sandbox = "off"` a
  session can write `schedules/` directly (and it loads as `created_by = "file"`), and a read-only
  session can read `<HubStateRoot>/auth-token` and call the hub as the user, because the state root
  stays unmasked (`agent/sandbox/policy.go:169-179` masks `~/.config/evener`, not `~/.local/state/evener`).
  The gate stops a worker or prompt-injected turn from casually scheduling its own re-entry; it does
  not stop a determined one.
- The user creates and edits through the page, the file, and the tool, and always wins on the next
  scan.
- `declaration_key` makes `create` an upsert: an existing key updates that job, preserving `enabled`
  and `fail_streak` unless the call sets them, and the response says created or updated. It is the
  duplicate suppression Jesse asked for; there is no natural-key matching on name or target. An
  upsert that preserves a failure pause also rewrites `paused_file_hash` to the committed file's
  hash: the §10 resume rule reads a changed hash as a hand edit, and without this the upsert itself
  would silently resume a job the operator left paused. Explicit enables and later hand edits resume
  the job as before.
- `update` replaces the whole job: the tool sends every field, validation is shared with `create`, and
  there is no partial patch and no `clear` list. `null` is not used, because Evener's argument repair
  deletes it from optional fields before the handler sees it
  (`agent/internal/tool/repair/repair.go:557-596,663-672`).
- `list` and `get` return a content hash. Phase 1 does not check it on write: a Manager update racing a
  simultaneous hand edit is last-writer-wins, and the next scan reports the file that won.
- Delete marks the job deleted in the loop before removing the file, so even a tick already in flight
  cannot start a dispatch after the barrier, and then cancels the live run; future fires stop on the
  next scan. A dispatch already in progress is not abandoned mid-RPC: the loop finishes its pass, and
  delete waits for that settle before it reports, because `thread/start` detaches from caller
  cancellation once admitted (`cmd/evener-hub/app_threadlifecycle.go:173-183`) and a create that
  already returned would otherwise start turn one after delete claims success. A `running` run is
  interrupted (`TurnInterruptParams` with `ExpectedInstanceID`) only when the recorded turn is still
  the target's active turn: the interrupt is session-scoped, not turn-scoped. It cancels whatever
  turn the session is running, and only the receipt names which one
  (`appwire/types_turn.go:1144-1152`), so a run whose turn already ended records its outcome and
  never stops a later turn a user may have started. An interrupt that conflicts with a Stop already
  pending, or a session no longer processing, does not fail the delete: the turn is left to settle,
  and deleted-job cleanup records its outcome on the next scan. `claimed` and `pending` first
  resolve whether a turn landed (a lost start response may have started one); a found turn is
  interrupted and recorded like a `running` run. They cancel without an interrupt only once the
  lookup proves no turn landed, and a transient lookup error fails the delete for a retry rather
  than succeeding over a live turn. The target ref persists on `active_run` before `StartTurn` and
  at the delete barrier, so cleanup — after a failed delete, a retry, or a pass that slips in before
  the cancel — still finds the turn once the definition is gone; retrying `delete` after the file is
  removed retries cancelling the remaining `active_run`. A sticky run's session is shared with the
  user, so delete confirms before interrupting the job's recorded active turn (and never interrupts a
  different user turn).
- The store mutex is not held across a spawn or a turn RPC. `SpawnTimeout` is 30 seconds
  (`cmd/evener-hub/config.go:214-216`), so holding it across a create would stall `list` and
  `set_enabled` for that long; the tick writes the claim, releases, dispatches, and writes again.

### 11.1 Schedules page

A hub route at `/schedules` (also reachable from the command palette) that reads and controls; it
does not edit definitions. Creating and editing a job stays with the Manager tool and the TOML
file, so there is one validator and one grammar.

- A list of jobs: name, id, cron in the job's zone, next fire, target mode (linking active, sticky,
  and explicit session refs directly to `/s/<ref>`), cwd, model/effort, prompt, last run status and
  time, fail streak, paused reason. The next fire is the first unhandled occurrence, not the first
  future one: a due slot inside `grace` shows as due, and the page refreshes immediately on
  `evener/hub/schedule/updated` broadcasts (with a fallback poll while a run is live or a slot is
  due).
- A row expands to run history from `runs`: slot, status, reason, duration, and a link to the run's
  session.
- Per row: run now, enable/disable, delete.
- An empty state that names the TOML directory and shows a copyable example file.
- Rail badges and an Overview section wait for phase 2: they need a per-user `seen` marker, and the
  page already answers "did it run".

Five AppWire methods and one hub notification serve it, beside the other hub endpoints:

| Method / Notification | Behavior |
| --- | --- |
| `evener/hub/schedule/list` | Jobs with definition, derived next fire, last run, load warnings, and warnings for any orphaned uncancelled `active_run` |
| `evener/hub/schedule/runs` | One job's run records, paged; a `state.json` no reader can decode answers `CodeUnavailable`, not an empty page |
| `evener/hub/schedule/set_enabled` | Writes `enabled` in the TOML, clears a streak pause when enabling, and confirms Disable only once the job can no longer dispatch |
| `evener/hub/schedule/run_now` | Starts a manual run; refuses with `active_run` while `active_run` is set, and `target_busy` when the target is busy |
| `evener/hub/schedule/delete` | Removes the file and cancels a live run (retrying cancellation if the file was already removed while `active_run` remains) |
| `evener/hub/schedule/updated` | Hub broadcast after definition or run-state mutations so open `/schedules` views refresh immediately |

`set_enabled` is the page's only definition write, and it rewrites one key, so it cannot clobber a
concurrent edit to the rest of the file the way a whole-job `update` could.

### 11.2 Two doors, one handler

The page is not the only caller that lives outside the hub. The `schedule` tool runs in a session
daemon, and every session tool reaches the hub through one multiplexed request:
`SessionOperationRequest` (`appwire/session_tools.go:84-102`) sent over the reverse-RPC method
`evener/runtime/session/invoke` (`appwire/session_tools.go:26`), which lands in
`sessionOperations.Invoke` (`cmd/evener-hub/session_tools.go:467`). `evener/hub/session-tools/input`
takes the same request but is the peer-bridge endpoint: it requires a bridge origin, so it is not the
local daemon's route (`cmd/evener-hub/session_tools.go:303-315`). The tool needs an arm beside
`Create` and `Start`:

```go
Schedule *ScheduleRequest `json:"schedule,omitempty"`
```

with `action`, `id`, `job`, `limit`, and `offset`, validated by the same code as the page methods, and
added to the one-operation count and the presence switch in `SessionOperationRequest.Validate()`
(`appwire/session_tools.go:118-130`).

The five hub methods and the arm are two transports over one `internal/schedule` service, not two
implementations: the arm validates, then calls the service method the page's route calls. That keeps
one validator, one store writer, and one set of errors, and it is why `create` from the tool and from
the page cannot diverge.

## 12. Model-facing tool

One tool, action enum, flat job object. Shape follows Goose's `manage_schedule` (report §3.8).

```jsonc
{
  "name": "schedule",
  "description": "Create and manage scheduled runs on this hub. A schedule fires a prompt into a session on a cron trigger in the job's IANA timezone.",
  "input_schema": {
    "type": "object",
    "required": ["action"],
    "properties": {
      "action": {"type": "string",
        "enum": ["list","get","create","update","delete","run_now","runs"]},
      "id": {"type": "string"},
      "job": {
        "type": "object",
        "properties": {
          "name":            {"type": "string"},
          "declaration_key": {"type": "string", "description": "Upsert key, unique across jobs."},
          "cron":            {"type": "string", "description": "5-field cron, e.g. '30 8 * * MON-FRI'. Descriptors @daily, @hourly, @weekly, @monthly accepted."},
          "timezone":        {"type": "string", "description": "Required IANA zone."},
          "session":         {"type": "string",
                              "description": "'sticky' (default) reuses one session per job, 'fresh' starts a new one each fire, or an existing session ref. model and cwd apply only when a session is created."},
          "model":           {"type": "string"},
          "effort":          {"type": "string"},
          "cwd":             {"type": "string", "description": "Absolute working directory; required unless session names an existing ref."},
          "prompt":          {"type": "string"},
          "sandbox":         {"type": "string", "enum": ["off","read-only"],
                              "description": "Optional; absent inherits launch.toml."},
          "grace":           {"type": "string"},
          "max_run":         {"type": "string"},
          "keep_runs":       {"type": "integer"},
          "enabled":         {"type": "boolean"}
        }
      },
      "limit":  {"type": "integer", "default": 20},
      "offset": {"type": "integer"}
    }
  }
}
```

`create` returns the resolved next three occurrences so the model can show the user what it actually
scheduled. `update` requires the whole job. `run_now` starts a run with `manual = true`, slot set to
the current second, `last_slot` untouched, and returns `target_busy` when the session is mid-turn; it
refuses while `active_run` is set, and it runs a paused job without re-enabling it. The tool reaches
the handler through the `Schedule` arm on `SessionOperationRequest` (§11.2), so a Manager session and
the page share one code path.

The schema sets `additionalProperties: false` at every object level and is registered with
`Strict: &false`: the definition test walks every registered tool for the first
(`agent/internal/tool/definitions_test.go:70-72`), and the provider-schema test pins the second
(`agent/session_tools_hub_provider_schema_test.go:93-95`).

## 13. Doctor

`evener doctor schedules [--hub-config PATH | --schedules-dir PATH] [--state-dir PATH] [--json]`,
read-only, wired into `cmd/evener-doctor` and backed by `internal/schedule.Doctor()`. It reports:

- every job with its next fire, target mode, and last run summary;
- enabled jobs whose next fire is older than `grace`;
- live runs past `max_run`, and pending runs whose slot has left `grace`;
- sticky jobs whose stored session is gone, and explicit-ref jobs whose session is missing;
- a job whose file `cwd`, `model`, or `sandbox` differs from its target session's. Both checks read
  the target session, so they run only for targets that resolve in local state
  (`agent/doctor/selector.go:18-55`); a target on another host reports as not checkable offline;
- jobs paused by the failure streak, with `repair_error` when delivery failed;
- state or definitions in read-only mode after a version mismatch;
- TOML parse errors, and duplicate `declaration_key`s;
- state entries with no file; unreadable or corrupt `state.json`.

`internal/schedule` cannot import `cmd/evener-hub` (package main), so the hub config loader moves to a
package both can use, or `cmd/evener-doctor` resolves `hub.toml` itself and passes values in. Which one
depends on whether `LoadConfig` (`cmd/evener-hub/config.go:269`) can move without dragging the hub's
dependencies into the doctor binary; the narrower option is for `cmd/evener-doctor` to resolve the
file and pass `stateRoot` and `schedulesDir`.

`--state-dir` is required alongside `--schedules-dir` for the session checks: a session id resolves
through the project buckets under the state root (`agent/doctor/locate.go:36-50`), and without it the
doctor can list jobs but not tell whether their sessions exist.

## 14. State machine

One live run at a time, plus terminal records.

| State | Entered when | Leaves to |
| --- | --- | --- |
| `claimed` | Run record and `last_slot` written, fsynced | `pending`, `running`, `failed`, `missed`, `cancelled`, `interrupted` |
| `pending` | The target was busy: a running turn, a pending question, an awaiting answer, a live escalation, an ACP permission, a parked queue, steer, or whiteboard note | `running`, `missed`, `cancelled`, `interrupted` |
| `running` | The turn was accepted | `succeeded`, `failed`, `cancelled`, `interrupted` |
| `succeeded` | Turn ended cleanly | — |
| `failed` | Turn ended in error, or the explicit target was missing | — |
| `skipped` | A slot arrived while `active_run` was set | — |
| `missed` | Latest slot older than `grace`, or a pending run's slot expired | — |
| `interrupted` | Restart found a run whose session was gone, `max_run` expired, or the user pressed Stop | — |
| `cancelled` | The job was deleted, or its file was | — |

Restart reconciliation, per job:

1. `active_run` null: nothing to do.
2. `active_run` with a `session_id` whose daemon is alive: reattach and keep polling. Read the saved
   turn history before concluding anything: a turn that completed while the hub was down ends the run,
   and the turn's saved status decides `succeeded` or `failed`
   (`cmd/evener-hub/session_tools.go:1373`, saved-history fallback for a dead daemon). A live read
   that errors concludes nothing on its own, whatever the target shape: only terminal saved
   evidence, or a roster-confirmed absence — a saved session or a sessionless target alike —
   settles a run, and everything else — a transient error, a cancelled context, a configured remote
   peer that cannot currently be reached, an incomplete roster scan — defers to the next tick. The
   deferral is bounded by `max_run`: a peer that cannot attest liveness at all (an older peer without
   the history-serving methods) never wedges a run past its `max_run` bound, which settles it.
3. A `pending` run has no `turn_id`, so it is retried like any other pending run and bounded by its
   slot's `grace`, never polled.
4. `active_run` whose session is gone, or a `claimed` run: first ask for the landed-turn receipt of
   the run's mutation id — a receipt means the turn was accepted, and the run becomes `running` with
   the receipt's turn. Otherwise, for a run with no `session_id`, consult
   `CreationStore.LookupExisting` (`cmd/evener-hub/app_threadlifecycle.go:144`) for what the crash
   created. A found session carrying a turn is adopted into `target_session` and the run becomes
   `running`; a found session whose snapshot shows no turn is not yet turnless — the creation record
   carries the initial turn's mutation id, and a turn-lookup on it adopts a turn that landed unseen,
   so only a record whose initial turn never landed, or a not-found record, is `interrupted`
   outright, and only then does `fail_streak` increment and `active_run` clear. A manual run in
   `claimed` — a `run_now` that crashed mid-launch — is never recorded `interrupted`: it adopts a
   landed turn into `running` or clears `active_run` outright, with no `fail_streak` increment. A
   transient lookup error defers the whole reconciliation to the next tick. There is no retry: one
   crash can drop one slot, and `last_slot` guarantees it is not re-fired.
5. A deleted target ends a live run immediately: `pending` becomes `missed` and `running` becomes
   `interrupted`, without waiting for `max_run`.

## 15. Tests

Behaviour tests with a fake clock and a real store directory; no sleeps. Hub integration tests use
the scripted provider at the LLM boundary.

| Test | Proves |
| --- | --- |
| Cron table: descriptors, names, `*/n`, ranges, lists, invalid fields, DOM/DOW OR | Grammar and synchronous errors |
| Enumeration from `created_at` at 09:00 for `0 8 * * *` | No pre-creation run |
| Three missed daily slots | One run for the latest; `collapsed_count` 2 |
| Slot older than `grace`, and `grace = "1m"` with a 5s / 90s tick | Catch-up inside the bound; `missed` outside |
| DST per zone: spring forward, fall back, 30-minute transition | Nonexistent skipped; repeated hour fires once |
| Forward clock jump of 9h, backward jump of 1h | Exactly one catch-up; no re-fire of handled slots |
| Sticky first fire, second fire | One session created; the second fire starts a turn in it |
| Sticky target mid-turn at fire time | `pending`, then `running` when the turn ends |
| Sticky target resting on a question | `pending`, not a silent answer |
| Queue parked by a Stop (resting, depth > 0) | Busy for scheduled and repair starts; the hold is never released by a fire |
| Cold target restoring a question on resume | Resumed without input, re-checked busy, never answered by the prompt |
| Turn instance replaced by `thread/clear` | The fire reads the new instance and starts |
| Busy target until the slot leaves `grace` | `missed: grace_expired`; `last_slot` advanced. `target_busy` is `run_now`'s refusal reason, never a missed-record reason (§8) |
| Sticky target deleted, then a fire | One new session created; `target_recreated` recorded |
| Sticky target archived | Turn delivered; the session is not unarchived |
| Explicit ref to a missing session | `failed: target_missing`; doctor reports it |
| `session = "fresh"` over three fires | Three sessions; no target stored |
| Retry after `turn is already active` | New attempt id; exactly one turn starts |
| Restart between claim and dispatch | `interrupted`, one `fail_streak`, no retry, no double fire |
| Restart with a live session | Reattach; the run finishes and records |
| Restart after a completed run | `last_slot` stops the same slot firing again |
| Overlap while a run is live | `skipped: overlap_skip`; `last_slot` advances |
| Hand edit of the same size within one mtime tick | Reloaded; new definition fires |
| Corrupt TOML | Previous definition keeps firing; doctor names the file |
| State file deleted | Reloads at `max(created_at, mtime)`; one catch-up; sticky creates one new session |
| State file with an unknown version | Read-only; no dispatch; no overwrite |
| Delete with a run live | File removed, `running` interrupted, `pending` cancelled, records kept |
| `run_now` while a scheduled slot is due | Manual record only; `last_slot` unchanged |
| `run_now` while `active_run` is set | Refused with `active_run`; no second live run |
| Failure streak reaches 5 | Paused, one repair turn, `paused_file_hash` recorded |
| Hand edit after an auto-pause | `paused_by` and `fail_streak` cleared, `last_slot` rebased |
| Repair turn to a cold or archived creator | Delivered; the session is not unarchived |
| Repair turn to a deleted creator | `repair_error` recorded; doctor reports it |
| `declaration_key` twice | One job; second call reports update |
| `keep_runs` trim | Old terminal records dropped; `active_run` untouched |
| Manager tool gating | Worker call refused; Manager call accepted |
| Page: list, runs, set_enabled, run_now, delete | Each RPC reflects the files and the state store |
| Page: `set_enabled` against a hand-edited file | Only `enabled` changes; other keys survive |
| `evener doctor schedules` against a real state dir | Every reported condition reproducible from the files |

## 16. Deferred, and how it lands

Every item is additive to the TOML and to `state.json`, so no phase-1 file needs rewriting.

| Deferred | Why it can wait | Lands as |
| --- | --- | --- |
| `overlap = queue | allow` | `skip` is crontab's own answer, and a busy sticky target already waits | a queued slot and a second live run |
| `every`, `at` | Cron expresses fixed cadences; one-shots can wait for a second trigger type | trigger keys; `at` completes in state, never rewrites the file |
| `evener hub schedule` CLI | The page and the Manager tool cover read and write | subcommands over the same five methods |
| Rail badges, Overview section | They need a per-user `seen` marker; the page answers "did it run" | frontend plus a `seen` field |
| `if_revision` on write | A hand edit still wins on the next scan | optional `if_revision`, using the hash `list` already returns |
| Retry after a crash | One dropped slot is cheaper than duplicate-spawn machinery | an attempt counter for creates and a creation-store key policy |

Two features left this design entirely:

- **Shell targets** (`target = "shell"`, `command`, `allow_shell`, a hub-side output store). A schedule
  is a session, and a command is a prompt. Dropped by Jesse's decision.
- **`worktree = "ephemeral"`**. The blocker is not the scheduler: `ThreadStartParams` has no `Worktree`
  field, so the launch path cannot create one for any session. It belongs in its own spec, and a
  schedule then passes the field through. See that spec when it exists.

`pause` and `resume` as separate verbs are also gone: `enabled` in the file is the state, and
`set_enabled` is the one writer.

## 17. Size

Two PRs. Phase 1a is the Go facility; 1b is the page, on the RPC boundary 1a establishes.

Phase 1a: about 3,000–4,100 lines including tests, all Go.

- definitions, cron, zone/DST enumeration, reload: ~700
- state store, run records, target session, pending: ~420
- loop, catch-up, skip, pending retry, reconcile, `max_run`, `run_now`, pause and repair: ~880
- hub adapter, create path, turn-in-session path, target read, turn polling: ~540
- appwire types, five page methods, and the `SessionOperationRequest` arm: ~390
- Manager tool: ~330
- doctor: ~340
- the lexical `enabled` patcher: ~60. `BurntSushi/toml` cannot preserve comments on a single-key
  rewrite (`cmd/evener-hub/internal/launchconfig/io.go:46`), and `set_enabled` must not strip a
  hand-written file, so it edits the one line and leaves the rest of the bytes alone.
- generated surfaces: an AppWire method added with `ScopeHub` regenerates TypeScript, Swift, and
  `docs/appwire-protocol.md`, all of which `make lint-generated` diffs against HEAD
  (`make/linting.mk:240`), and the host-admin proxy and bridge guards need their entries too
  (`cmd/evener-hub/app_host_admin_test.go:493-644`). Roughly 150 lines of generated churn plus the
  guard entries.

Phase 1b: about 700–1,000 lines, mostly frontend.

- the schedule table, row expansion, run history, and actions: ~550 plus tests
- RPC client types and the page's data hooks: ~250

The earlier three-trigger design this replaced was roughly 7,500 lines once its page, ten RPCs, nine
CLI subcommands, and the shell target were counted.

## 18. Open

1. Whether a fresh run should also be capped by a hub-wide concurrency limit. Not in phase 1: the
   cost is bounded by `skip` per job, not across jobs.
2. Whether a sticky job should reset its context on a schedule (a "new session every N runs" or an
   age bound). Deferred; compaction covers the mechanical case, and `session = "fresh"` covers the
   user who wants no continuity.
