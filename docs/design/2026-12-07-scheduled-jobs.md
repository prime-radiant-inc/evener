# Scheduled jobs: design

Status: revised after adversarial review, 2026-12-07. Hub-global definitions settled by Jesse.

Supersedes the design sketch in §7 of
`docs/research/2026-12-05-scheduled-jobs-in-coding-agents.md`; the survey, the product citations,
and the rejected alternatives stay there. That report's §5 papers are the argument for the
durability rules here.

Evidence base: the report (22 harnesses, 24 papers) and a read of the hub code at `9b1f2a1369`.
Claims about current Evener behavior carry a path; claims about other products are quoted in the
report.

---

## 1. Shape

A schedule is a small TOML file. The hub owns it, watches it, and fires it. A fire produces a
session or a shell command, and the hub keeps a bounded run record for each fire: what slot it stood
for, whether it ran, what it started, how it ended. The session transcript is the narrative; the run
record is the index and the history.

```
<HubStateRoot>/schedules/sch_7f3k2m9q.toml       intent, source of truth, hand-editable
<HubStateRoot>/schedules/state.json              last slot, last completion, fail streak, run records
<HubStateRoot>/schedules/runs/<run_id>/output.*  shell output only
sessions                                         the narrative of a session run
```

The split is systemd's: a unit file is the schedule, a stamp on disk is the only state, the journal
is the history. Two failure modes force it. A stored next-run time rots after a tzdata update, a hand
edit, or a clock jump. A log that also holds intent has to be compacted, and compaction rewrites the
file readers are paging.

The one thing the draft got wrong: a run record is not the session. `skipped`, `missed`,
`skipped`, `missed`, `failed`, `interrupted`, and `cancelled` have no session at all, and a `reuse`
target puts many runs on one `SessionID`. So the run record is primary and the session is joined to it, not the other way
around.

## 2. Why the hub owns it

`job_watch` timers are process-local and are cancelled on restore (`agent/watch_expiry.go:105-158`).
A session's death ends its timers, so nothing process-local can fire while nobody is watching. The
hub is the only always-on process; the hub already holds a host lock (`cmd/evener-hub/internal/hostlock`)
and already owns a versioned, fsatomic store (`cmd/evener-hub/internal/hostops/store.go`). ACP
contributes `session/new` and `session/load` and no scheduling concept, so it cannot own this.

`job_watch` is not extended. Its `repeat_seconds` is a live loop, not a calendar: it has no timezone,
no catch-up, no run identity, and no history. A schedule that fires at 08:30 in
`America/Los_Angeles` across a DST change is a different object.

## 3. Decisions

| # | Decision | Choice |
| --- | --- | --- |
| S1 | Owner | The hub, under `cfg.HubStateRoot` |
| S2 | Scope | Hub-global; no per-project schedules in v1 |
| S3 | Definitions | One TOML file per job under `schedules/`; the filename stem is the job id |
| S4 | Runtime state | `schedules/state.json`: last slot, last completion, fail streak, bounded run records |
| S5 | Next fire | Derived from the definition and `last_slot` on every decision; never stored |
| S6 | Trigger | 5-field cron + descriptors, `every <duration>`, `at <instant>` |
| S7 | Timezone | IANA per job, written explicitly at creation; never inferred at fire time |
| S8 | Target | `session` (`fresh` default, `reuse:<ref>` opt-in) or `shell` |
| S9 | Overlap | `skip` (default), `queue` (one pending slot), `allow` |
| S10 | Missed runs | `one` catch-up inside `grace`; `none` runs only within 60s of the slot |
| S11 | Target busy | Any live run on the target makes it busy; wait `wait_for_idle`, then `target_busy` |
| S12 | Autonomy | Runs are non-interactive; `sandbox = "off" \| "read-only"` |
| S13 | Worktree | Phase 2: `ephemeral` per-run worktree, deleted when clean, kept when dirty, branch kept |
| S14 | History | Bounded run records per job; the session transcript is joined in |
| S15 | Authority | Manager-only `schedule` tool; user via UI/CLI/file; `if_revision` on every mutation |
| S16 | Provenance | `created_by` = `user:<id>`, `model:<session-ref>`, or `file` |
| S17 | Failure | Failure streak auto-pauses at 5; one repair turn goes to the creating session |
| S18 | Event triggers | Out of scope for v1 |

## 4. Definitions

### 4.1 File

```toml
# schedules/sch_7f3k2m9q.toml
id          = "sch_7f3k2m9q"             # optional; must equal the filename stem
name        = "Morning PR review"
enabled     = true

cron        = "30 8 * * MON-FRI"        # exactly one of cron | every | at
timezone    = "America/Los_Angeles"     # IANA, always written
# every     = "6h"
# at        = "2026-12-08T09:00:00-08:00"

target      = "session"                 # session | shell
session     = "fresh"                   # fresh | reuse:<ref>
model       = "anthropic/claude-sonnet-4.5"   # session target: required
# effort    = "high"                    # session target: optional
cwd         = "/home/jesse/git/repo"    # required for both targets
prompt      = "Review pull requests opened since the last run."
# command   = "make nightly"            # shell target
# sandbox   = "read-only"               # session target: off (default) | read-only
# worktree  = "ephemeral"               # none (default) | ephemeral
# declaration_key = "pr-review"         # optional; unique across jobs

overlap       = "skip"                  # skip | queue | allow
catch_up      = "one"                   # none | one
grace         = "6h"                    # catch-up bound for the latest missed slot
wait_for_idle = "10m"                   # reuse targets only
max_run       = "45m"
keep_runs     = 20

created_by  = "model:01J8Z4K7Q2"        # user:<id> | model:<session-ref> | file
created_at  = "2026-12-07T16:04:00Z"
```

The filename stem is the job id. The tool creates `sch_` + base32; a hand-written
`schedules/morning.toml` is the job `morning`. If `id` is present it must equal the stem, and a
mismatch is rejected. This is the only rule that keeps `list`, `get`, and `update` unambiguous
without a second lookup table.

`declaration_key` lives in the file so an upsert still finds its job across a restart or a lost
state file.

Unknown keys are errors. A file that fails to parse leaves the previous good definition in force:
the hub keeps the last parse, reports the failure in doctor, and never fires a half-parsed job.

### 4.2 Validation, at write and at load

- Exactly one of `cron`, `every`, `at`.
- `cron` is 5 fields from `*`, values, `*/n`, ranges, lists, and `mon`–`sun`/`jan`–`dec` names.
  `L`, `W`, `?`, and seconds are rejected with the field named. Day-of-month and day-of-week both
  constrained use Vixie OR semantics.
- `timezone` is required for `cron` and `every`, and must resolve with `time.LoadLocation`; `""`
  and `"Local"` are errors, so a job never silently follows the host. The hub and doctor binaries import `_ "time/tzdata"` so
  the zone table travels with the binary; the host table still wins when present.
- Durations accept `30s`, `15m`, `6h`, `2d`, `1w`. `every` has a floor of `1m`; `grace` is at least
  `1m`; `max_run` and `wait_for_idle` are at least `1m`. `grace` defaults to `min(2 × interval, 6h)`
  for `every`, and `6h` for `cron` and `at`.
- `cwd` is required for both targets and must be absolute. The hub otherwise falls back to the
  daemon's own working directory (`cmd/evener-hub/spawn.go:1012-1017`), which is never what a job
  means.
- `model` is required for `target = "session"`. Without a resolved model the hub rejects the start
  with `InvalidParams("model is required")` (`cmd/evener-hub/app_threadlifecycle.go:690-693`).
- `reuse:<ref>` uses the canonical session ref form accepted by `appwire.ParseRef`
  (`agent/session_tools_hub.go:957,1027`). Host-qualified refs are rejected in v1: a hub-global
  schedule fires on the hub's own host.
- `reuse` rejects `worktree = "ephemeral"` (a worktree belongs to a fresh lane) and rejects
  `overlap = "allow"` (two turns on one session is the thing `reuse` must never do). `ephemeral` is
  rejected for every target until phase 2 adds launch-time worktrees (§7.2); the key parses now so
  the file format does not change later.
- `target = "shell"` requires `command`; `model`, `effort`, `session`, `prompt`, `sandbox`,
  `wait_for_idle`, and `worktree` are errors on a shell job. `target = "session"` requires `prompt`;
  `command` is an error there. One target, one key set.
- `at` is either RFC3339 with an offset (then `timezone` is optional and ignored), or a local wall
  time (`YYYY-MM-DDTHH:MM[:SS]`), which requires `timezone`. The offset is authoritative when present.
- `keep_runs` defaults to 20, minimum 1.
- `declaration_key` is unique across jobs; a second file claiming the same key is an error on the
  later file.

### 4.3 Discovery and reload

The hub scans `schedules/` at start, every 10 seconds, and immediately before any dispatch decision.
There is no filesystem-watch dependency: the scan is one directory read, and the file count is small.
Every scan reads and hashes each file, so a same-size edit inside one mtime tick still reloads. The
hash is also what `if_revision` compares.

### 4.4 Revision

The revision of a job is the first 16 hex of sha256 over the file's bytes, not a stored counter: a
counter cannot see a hand edit. `list`/`get` return it. Every mutation carries `if_revision`; a
mismatch returns the current job and writes nothing.

`update` writes a temp file with `execsupport/fsatomic` and fsyncs before returning. `fsatomic.Write`
can return `ErrPublished` after the rename has already landed
(`execsupport/fsatomic/fsatomic.go:15-20,34-36,84-94`); that result means committed, so a job update
treats it as success rather than retrying.

The compare-and-swap is best effort. The window between the hash check and the rename is one
syscall, and the hub holds a per-job mutex for tool writes, but a hand edit that lands inside that
window loses. This is documented, not papered over with a promise of atomicity; the next scan reports
the file the hand edit intended, and the tool call reports the revision it wrote.

## 5. Runtime state

```json
{
  "version": 1,
  "seen_at": "2026-12-07T17:02:00Z",
  "jobs": {
    "sch_7f3k2m9q": {
      "last_slot": "2026-12-07T16:30:00Z",
      "last_completed": "2026-12-07T16:31:12Z",
      "fail_streak": 0,
      "paused_by": "",
      "repair_sent_at": "",
      "runs": [
        {
          "run_id": "run_5Q2N7C",
          "slot": "2026-12-07T16:30:00Z",
          "manual": false,
          "key": "sha256(sch_7f3k2m9q|2026-12-07T16:30:00Z|a1)",
          "attempt": 1,
          "status": "succeeded",
          "reason": "",
          "session_id": "01J8Z4...",
          "turn_id": "01J8Z4-t1",
          "started_at": "2026-12-07T16:30:01Z",
          "ended_at": "2026-12-07T16:31:12Z",
          "error": "",
          "worktree": "",
          "branch": "",
          "output_dir": ""
        }
      ]
    }
  }
}
```

- `last_slot` is the most recent slot the scheduler acted on, whether it ran, skipped, or missed. It
  is the deduplication marker: a restart, a second tick, or a duplicate timer sees `slot <= last_slot`
  and does nothing. It is written in the same atomic write as the run record that consumes the slot,
  before dispatch.
- `last_completed` is the end of the last run that started, and is what `every` measures from. It is
  separate from `last_slot` because `last_slot` advances at claim time and must stay a pure
  deduplication marker.
- `runs` is the history and the live-claim set at once. A record is live while its `status` is
  `claimed`, `running`, `queued`, or `waiting`; those are never trimmed. `keep_runs` bounds terminal
  records per job, oldest first, after each run ends.
- `paused_by` is `""`, `fail_streak`, or `user`. `enabled = false` in the file means paused by the
  user; `paused_by = "fail_streak"` means the scheduler stopped it.
- A job with no state entry starts at `max(created_at, file mtime)`, so a job created at 09:00 never
  backfills an 08:00 slot. Resuming a paused job sets `last_slot` to the resume instant, so slots
  that passed while it was paused are never caught up.
- Losing `state.json` loses where we are, not what should happen. Every job reloads, `last_slot`
  starts at the entry time, and the first pass applies one catch-up per job.

Writes use `execsupport/fsatomic` with owner-only mode and a versioned file.

An unknown `version` puts the scheduler in read-only mode: definitions still load and the UI still
lists them, nothing dispatches, nothing is written, and doctor reports the mismatch. A newer hub's
state is never overwritten by an older binary, and an unread `last_slot` never causes a fire.

## 6. Time

### 6.1 Occurrences

Compute in the job's zone, store UTC instants. The scheduler enumerates occurrences instead of
searching forward from a clamp:

- `cron`: every matching instant in `(last_slot, now]`, found by iterating matches forward from
  `last_slot` in the job's zone rather than scanning minutes. Up to 1,000 matches are counted; past
  that, `last_slot` jumps to `now - grace` and the collapsed record's count reads `1000+`.
- `every`: `last_completed + interval`, or `created_at + interval` when nothing has completed.
- `at`: the single instant, once.

The due slot is the latest occurrence in range. Any occurrences between `last_slot` and the due slot
are collapsed (§7.5). Nothing is ever dispatched for a slot at or below `last_slot`.

This replaces the draft's `max(last_slot, now - grace)` floor, which hid missed slots from the
decision entirely and backfilled pre-creation slots for a new or re-enabled job.

### 6.2 DST

- A nonexistent local time (spring forward) is skipped. The job does not shift onto the next slot,
  so `0 2,3 * * *` still fires at 03:00 and a 15-minute schedule is not swallowed.
- A duplicated local time (fall back) fires once, resolved to the earlier offset. Enumerating local
  wall times rather than UTC instants is what makes this hold: 01:30 appears once in the zone's local
  calendar even though it maps to two instants.
- Both rules are unit-tested against `America/New_York` and `Australia/Lord_Howe` (a 30-minute
  transition) with a fake clock.
- The zone is never frozen to a UTC offset, and the job's `timezone` is never inferred from the host
  at fire time.

Skipping rather than shifting is crontab and `robfig/cron` behaviour, which is what an operator
expects from a cron line; the research report's §4.7 and §7.5 are corrected to match.

### 6.3 Clock jumps

The loop wakes at least once a minute: it arms its timer for `min(next_due, now + 60s)` and
recomputes every occurrence from the definitions and `last_slot` on each wake.

This is not incidental. Go timers run on a monotonic clock, which stops while the host is suspended
and ignores forward wall-clock steps, so a timer armed for 08:30 set at 23:00 still has nine hours
left after a laptop sleeps through the night. The one-minute ceiling turns any forward jump, suspend,
or resume into a normal catch-up decision within a minute, and a backward jump cannot drift the
calendar because the next occurrence is always derived, never incremented.

## 7. Dispatch

Every decision is a state transition in one pass; nothing blocks the loop.

```mermaid
flowchart TD
  T[Tick: min next due, now + 60s] --> L[Load definitions + state]
  L --> D{Occurrence in last_slot..now?}
  D -- no --> T
  D -- yes --> G{Past grace, or past 60s with catch_up=none?}
  G -- yes --> M[Record missed, advance last_slot]
  G -- no --> O{Job has a live run?}
  O -- skip --> S[Record skipped: overlap_skip, advance last_slot]
  O -- queue --> Q[Record queued, advance last_slot]
  O -- allow --> B{Target busy?}
  O -- none --> B
  Q --> T
  B -- yes --> W[Record waiting, advance last_slot]
  W --> T
  B -- no --> A[Record claimed + last_slot, fsync]
  A --> X[Dispatch: session or shell]
  X --> T
  W -. target idle .-> A
```

- `claimed`, `queued`, and `waiting` are durable states, not stacks. Each tick re-evaluates them:
  a `queued` run dispatches when the job's own live run ends, a `waiting` run dispatches when the
  target is idle and records `target_busy` once `wait_for_idle` expires.
- `last_slot` advances on every branch that consumes a slot, including `skipped` and `waiting`.
  Otherwise the same slot re-evaluates on every tick until it falls out of range.
- A target with any live run from any job is busy. Two jobs sharing a `reuse` target serialize
  through the same rule, which is what keeps a human turn from racing a scheduled one.

### 7.1 Session target

The hub starts the run through the same internal path the Manager's `delegate` uses: a
`ThreadStartParams` to `hubThreadStart` (`cmd/evener-hub/session_tools.go:582-587`) →
`routeThreadStart`/`prepareLocalSpawn` (`cmd/evener-hub/app_threadlifecycle.go:79,536-725`). The
launch carries `Model`, `ReasoningEffort`, `CWD`, `Input`, `NonInteractive: true`,
`LaunchOverrides` with the job's `Sandbox`, and `ClientMutationID` set to the run's key,
`sha256(id|slot|a<attempt>)`. A retry is therefore a distinct creation request: the scheduler adopts
the previous attempt's session when its creation record has one, and spawns with a fresh key only
when it does not.

`sandbox` is a session-start property; a `reuse` target keeps the sandbox it started with.

`reuse:<ref>` sends the prompt as a new turn in that session. A cold or closed session is resumed
first; an archived session is woken normally, since archive is a population and attention state, and
resuming leaves it archived. A target removed entirely records `target_missing`, the job stays
enabled, and the Schedules page offers to re-point it.

Manager tool calls arrive from a session and reach the hub through
`appwire.SessionOperationRequest` (`appwire/session_tools.go:82-100`), whose union is closed. The
schedule operations extend that union with a `Schedule` field rather than opening a second transport.

### 7.2 Worktree

`worktree = "ephemeral"` creates one worktree per run through the session's worktree machinery,
under `<StateDir>/worktrees/<Project.ID>/<lane>` (`agent/session_worktree_state.go:590-602`), on
branch `schedule/<job-id>/<run-id>`. That machinery is a session tool today: neither
`ThreadStartParams` nor the hub's spawn path creates a worktree at launch, and
`agent/internal/worktree` is unimportable from `cmd/evener-hub`. Phase 2 therefore adds a
`Worktree` member to `ThreadStartParams`; until it exists, `ephemeral` is rejected at validation and
the field is present only so the file format does not change later.

At the end of the run the worktree is deleted if clean and kept if dirty or if deletion fails. The
branch always survives, and the run record keeps the lane and branch names rather than a path, since
the state dir moves. Nothing is auto-committed: a dirty tree is the state a reviewer needs to see,
and silently committing a failed run's half-written files is worse than leaving them.

`worktree = "none"` runs in `cwd` and is the default.

### 7.3 Shell target

The hub runs the command itself through `(*execenv.LocalExecutionEnvironment).StreamCommand`
(`agent/execenv/local_exec.go:447`) with `cwd`, `max_run`, and capped output. That method streams
combined stdout and stderr to one writer (`local_exec.go:441-447`), so a run writes one
`output.log`, not two: the shell tool's own behavior is the precedent, and a run's diagnosis does not
need the split. There is no job id and no transcript: `job_id`, `jobs.jsonl`, and output files belong
to a session's `agent.jobManager` and its `agent/internal/jobstore`, which `cmd/evener-hub` cannot
import.

Each run writes `<HubStateRoot>/schedules/runs/<run_id>/` with `cmd`, `output.log`, and `exit`,
all capped. Those directories are the shell run's history and are bounded by `keep_runs`.

A hub shell job runs as the hub's user, unsandboxed. `allow_shell` in `hub.toml` (default false) is
checked when a shell run dispatches, not when the job is written, so no sequence of `create`,
`update`, and `run_now` can reach the shell while it is off. A run that dispatches with
`allow_shell = false` records `skipped: shell_disabled`.

### 7.4 Autonomy and sandbox

Evener has no per-tool approval policy. The only two levers a launch has are `NonInteractive` and
`Sandbox`, and they interact: `NonInteractive: true` removes `ask_user` from the tool registry
(`agent/session_tool_registry.go:544-546`, `agent/session_tools_ask.go:79-81`) and disables sandbox
escalation (`agent/session_escalation.go:147`), which is the only human-approval path in the harness.

So scheduled runs are non-interactive by construction and the design does not invent a permission
model:

- `sandbox = "off"` (default) is a normal session with no human watching.
- `sandbox = "read-only"` blocks filesystem writes (`agent/sandbox/policy.go:35-38`). It does not
  block network and does not block shelling out, so it is a blast-radius reducer, not a cage.
- A run that wants a decision ends its turn with a question in its final message. The run record
  links the session; the Schedules page shows the run and its last message. The session carries
  attention normally unless it is archived; an archived target stays archived, and the run row is
  where the user sees it.

The draft's `approval = "auto" | "deny"`, its tool allowlist, and its "records the question and
ends" all described machinery that does not exist, and the last one is impossible under
`NonInteractive`.

### 7.5 Overlap and catch-up

- **Overlap** compares against live runs for the same job. `skip` records
  `skipped: overlap_skip` and advances `last_slot`. `queue` records a `queued` run for the new slot
  and, when a newer slot arrives while a run is queued, replaces the queued slot (the older one is
  recorded collapsed). `allow` starts immediately, and is rejected for `reuse` targets.
- **Catch-up**: occurrences strictly between `last_slot` and the due slot are recorded as one
  `skipped: catch_up_collapsed` run carrying the newest collapsed slot and a count. That keeps the
  history honest without writing a row per missed minute.
- **Lateness**: with `catch_up = "one"` the latest slot runs if it is within `grace`; otherwise it is
  recorded `missed`. With `catch_up = "none"` the latest slot runs only if the tick is within 60
  seconds of it, otherwise it is recorded `missed`. The 60-second tolerance is timer jitter, not
  downtime: without it a job can be "late" by the tick interval and silently never run.
- `every` jobs have no slots to collapse; a missed interval simply rebases on the last completion.

### 7.6 Failure and repair

A run that ends failed increments `fail_streak`; a successful run clears it. At 5 consecutive
failures the job is paused with `paused_by = "fail_streak"`.

The pause sends one **repair turn** into the session that created the job when `created_by =
model:<ref>`: a prompt carrying the job id, trigger, target, and last error, with the error marked as
untrusted data. Delivery adds a `hub` actor kind to `appwire.SessionActor`, which today carries only
`human` and `manager` (`appwire/session_tools.go:68-80`). The turn waits for the creator to be idle
and not awaiting an `ask_user`; if the creator is archived, gone, or still busy after `wait_for_idle`,
the repair falls back to the Schedules page row.

A repair turn never clears the streak. Only an explicit `resume` does, and `resume` clears
`paused_by`, `fail_streak`, and `repair_sent_at`. `repair_sent_at` caps repairs at one per pause event, and `repairs_total` caps a job's lifetime at
three, so fail-five → repair → resume → fail-five terminates even when the repair turn calls
`resume` itself.

## 8. Authority and provenance

- The `schedule` tool is offered to Manager sessions only, gated the way `session_control` is in
  `agent/session_tools_hub.go`. This is containment, not a security boundary: with `sandbox = "off"`
  a session can write `schedules/` directly, and a hand-written file is loaded as `created_by =
  "file"` by design. The gate stops a worker or a prompt-injected turn from casually scheduling its
  own re-entry; it does not stop a determined one. Saying so is cheaper than a claim that fails on
  first inspection.
- The user creates and edits through the UI, the CLI, or the file, and always wins: the file is the
  source of truth, and a hand edit changes the revision.
- `created_by` distinguishes `user:`, `model:<session-ref>`, and `file`. Model-created jobs are
  badged with their creating session.
- Every mutating tool action carries `if_revision`: `update`, `pause`, `resume`, `delete`. `run_now`
  does not, since it changes no definition. A Manager may edit any job, including a `user:` job; the
  revision check is what makes that safe.
- `create` with a `declaration_key` that already exists is an upsert: it preserves `enabled` and
  `fail_streak` unless the call sets them, and requires `if_revision` when the existing job was
  created by the user or by a file, so a redeclaration cannot silently overwrite a hand edit.
- `create` with no key returns any existing jobs with the same name under `similar`, so the model can
  choose instead of guessing. The draft's "return the matching job as if you had upserted" surprised
  the caller with a single field difference.
- Clearing a field: `clear: ["grace", "sandbox"]`. Omitted fields keep their value. `null` is not
  used, because Evener's argument repair deletes `null` from optional fields before the handler sees
  it (`agent/internal/tool/repair/repair.go:557-596,663-672`), which would turn a clear into a silent
  no-op.
- Delete stops future fires and cancels the active run: the run records `cancelled`. A `reuse` target
  is interrupted only while it is still on the run's `turn_id`. `TurnInterruptParams` carries no turn
  today (`appwire/types_turn.go:1144-1152`, "cancels whatever turn the session is running"), so the
  design adds `TurnID *string`; a mismatch is a no-op and the receipt names the turn actually
  cancelled. Deleting the `.toml` by hand does the same thing on the next scan, and its state entry
  is garbage-collected once the run is terminal.

## 9. Model-facing tool

One tool, action enum, flat job object. Shape follows Goose's `manage_schedule` (report §3.8).

```jsonc
{
  "name": "schedule",
  "description": "Create and manage scheduled runs on this hub. A schedule fires a prompt into a new or existing session, or runs a shell command, on a cron, interval, or one-shot trigger. Times are wall-clock in the job's IANA timezone.",
  "input_schema": {
    "type": "object",
    "required": ["action"],
    "properties": {
      "action": {"type": "string",
        "enum": ["list","get","create","update","pause","resume","delete","run_now","runs"]},
      "id": {"type": "string"},
      "if_revision": {"type": "string", "description": "Required on update, pause, resume, delete: the revision from get/list."},
      "job": {
        "type": "object",
        "properties": {
          "name":            {"type": "string"},
          "declaration_key": {"type": "string", "description": "Upsert key, unique across jobs."},
          "cron":            {"type": "string", "description": "5-field cron in the job timezone, e.g. '30 8 * * MON-FRI'. Descriptors @daily, @hourly, @weekly, @monthly accepted."},
          "every":           {"type": "string", "description": "Interval such as '15m', '6h', '2d'. Minimum 1m."},
          "at":              {"type": "string", "description": "One-shot: RFC3339 with offset, or a local wall time in timezone."},
          "timezone":        {"type": "string", "description": "Required IANA zone for cron and every; optional and ignored for an at with an offset."},
          "target":          {"type": "string", "enum": ["session","shell"]},
          "session":         {"type": "string", "description": "'fresh' (default) or 'reuse:<ref>'."},
          "model":           {"type": "string", "description": "Session target: required, e.g. 'anthropic/claude-sonnet-4.5'."},
          "effort":          {"type": "string", "description": "Session target: optional reasoning effort."},
          "prompt":          {"type": "string"},
          "command":         {"type": "string"},
          "cwd":             {"type": "string", "description": "Absolute working directory; required."},
          "worktree":        {"type": "string", "enum": ["none","ephemeral"]},
          "sandbox":         {"type": "string", "enum": ["off","read-only"], "description": "Session target only; read-only blocks filesystem writes, not network."},
          "overlap":         {"type": "string", "enum": ["skip","queue","allow"]},
          "catch_up":        {"type": "string", "enum": ["none","one"]},
          "grace":           {"type": "string"},
          "wait_for_idle":   {"type": "string"},
          "max_run":         {"type": "string"},
          "keep_runs":       {"type": "integer"},
          "enabled":         {"type": "boolean"}
        }
      },
      "clear":  {"type": "array", "items": {"type": "string"},
                 "description": "Optional job fields to unset on update."},
      "limit":  {"type": "integer", "default": 20},
      "offset": {"type": "integer"}
    }
  }
}
```

`create` returns the resolved next three occurrences so the model can show the user what it actually
scheduled. All optional scalars are non-nullable, matching Evener's schema tightening; `clear` is the
only removal path.

`run_now` starts a run with `manual = true`, slot set to the current instant truncated to a second,
key `sha256(id|slot|manual)`, and `last_slot` untouched, so a manual run never swallows a due slot.
It honors `overlap` against live runs and returns `target_busy` rather than queueing. It runs a
paused or disabled job, and does not re-enable it.

## 10. Surfaces

- **Shared package** `schedulespec` (outside `cmd/evener-hub`): TOML grammar, validation, occurrence
  enumeration, duration parsing, and the `state.json` types and reader. Importable by the hub, the
  doctor, and tests, so the doctor reads the same files without touching hub internals. This is where
  the DST and cron tables are proved.
- **Hub package** `cmd/evener-hub/internal/schedule`: state store, loop, dispatch adapters, shell
  runner.
- **AppWire methods** `evener/hub/schedule/list`, `/get`, `/create`, `/update`, `/pause`, `/resume`,
  `/delete`, `/run_now`, `/runs`, `/seen`, served beside the other hub endpoints for the UI and CLI.
  The Manager's tool reaches the same handlers through `SessionOperationRequest{ Schedule: ... }`
  (`appwire/session_tools.go:82-100`), whose union is closed. Two transports, one implementation;
  `/seen` exists because a `list` that advanced `seen_at` would wipe unreads on every poll.
- **CLI** `evener hub schedule list|get|create|update|pause|resume|delete|run|runs`. The binary is
  `evener`; `hub` is a subcommand (`cmd/evener/main.go:506`).
- **Web UI**: a Schedules page listing jobs, the next five runs, recent runs with status, duration,
  and a link to the run session; pause, run-now, edit, delete; an unread count of runs that ended
  since `seen_at`. The session Overview gains a Schedules section for sessions created by a schedule,
  naming the job and its next run.
- **Doctor**: `evener doctor schedules`, reading either `--hub-config` (to find `HubStateRoot`) or an
  explicit `--schedules-dir`. It reports enabled jobs whose next occurrence is older than `grace`,
  runs live past `max_run`, targets that no longer resolve, jobs paused by the failure streak, state
  in read-only mode after a version mismatch, definitions with parse errors, duplicate
  `declaration_key`s, and state entries with no file. Target resolution uses the doctor's own session
  index; a target that survives only in the hub's past index reads as `unresolved`, not missing.

## 11. History and retention

Every run has a record, including the ones with no session: `skipped` with reason `overlap_skip`,
`catch_up_collapsed`, `target_busy`, or `shell_disabled`; `missed`; `failed` with reason
`target_missing`; `interrupted`; `cancelled`. `runs` joins each record to its session and turn, so the
Schedules page and the session Overview both read from the record.

`keep_runs` bounds terminal records per job and, for shell jobs, their output directories. Live
records are never trimmed. Scheduled sessions are ordinary sessions and nothing in the hub prunes
them (`cmd/evener-hub/app_session_delete.go:21-25` is manual only), so a `fresh` job costs one
session per fire. The honest cost of isolation: the run records are bounded, the sessions are not,
and doctor reports the retained run count per job pointing at it.

## 12. State machine

A run record moves through these states; each transition is one atomic write of `state.json`.

| State | Entered when | Leaves to |
| --- | --- | --- |
| `claimed` | Run record and `last_slot` written, fsynced | `running`, `interrupted` |
| `queued` | Overlap policy is `queue` and the job has a live run | `claimed`, `skipped` |
| `waiting` | Target is busy and `wait_for_idle` has not expired | `claimed`, `skipped` (`target_busy`) |
| `running` | Session started, or shell command started | `succeeded`, `failed`, `cancelled`, `interrupted` |
| `succeeded` | Session turn ended cleanly; shell exit 0 | — |
| `failed` | Session turn ended in error; shell nonzero | — |
| `skipped` | `overlap_skip`, `catch_up_collapsed`, or `target_busy` | — |
| `missed` | Latest slot older than `grace`, or older than 60s with `catch_up = none` | — |
| `failed` (reason `target_missing`) | `reuse` target no longer resolves | — |
| `interrupted` | Restart found a live record with nothing to reattach to, or past `max_run` | `claimed` (retry), else `failed` (reason `retry_exhausted`) |
| `cancelled` | The job was deleted, or the user cancelled the run | — |

Restart reconciliation, per job:

1. `claimed` with no `session_id`, on the first pass after start regardless of age: `interrupted`.
   If `attempt` is 1, adopt the previous attempt's `CreatedSessionID` when its creation record has
   one; otherwise re-claim the slot with `attempt = 2` and key `sha256(id|slot|a2)`. A restart turns
   an in-flight creation into `Uncertain`, and `RollbackSpawning` refuses anything but `Spawning`
   (`cmd/evener-hub/internal/hubcore/creation_store.go:293-310,426-429`), so a fresh key is the only
   path that can spawn again; the run records reason `duplicate_risk` when the old record was
   `Uncertain` and carried no session id.
2. `claimed`/`running` with a `session_id` whose daemon is alive: reattach, keep running.
3. `running` whose session is gone: `interrupted`, `fail_streak` incremented.
4. `running` older than `max_run`: interrupt by `turn_id`, `interrupted`, `fail_streak` incremented.
5. Terminal records are untouched; `last_slot` stays where it was.

The draft's `max_run + 10m` threshold for undispatched claims is gone: 55 minutes of a phantom claim
blocking `skip` was the bug, and reconciling an undispatched claim on the first pass closes the
window the research report left at two minutes.

## 13. Failure modes

| Failure | Mechanism | Guard |
| --- | --- | --- |
| Silent stop | Timer in a session process (`job_watch`) | Hub owns the schedule |
| Double fire | Restart, clock jump, duplicate tick | `last_slot` advanced in the same atomic write as the run record |
| Lost fire | Hub dies between claim and dispatch | 2-minute reconcile, one retry with the same idempotency key |
| Overlap | Run outlives its interval | `skip` default, `queue` holds one slot |
| Missed-run storm | Catch-up replays a weekend | One catch-up collapsed to the latest slot, bounded by `grace` |
| Wrong-hour fire | Host-local cron, frozen UTC offset | Per-job IANA zone, derived every time |
| Suspend or jump | Monotonic timer ignores wall clock | Tick at least once a minute, recompute from the file |
| Double fire at DST | UTC comparison over a repeated hour | Enumerate local wall times; skip nonexistent ones |
| Stale intent | Next-run stored, tzdata or hand edit changes it | Next run derived; revision is the file's hash |
| Corrupt state | Truncated or unknown-version `state.json` | Read-only: definitions load, nothing dispatches, doctor reports |
| Corrupt definition | Hand edit with a syntax error | Previous good parse stays in force; doctor reports |
| Unsandboxed shell | Tool-created `target = "shell"` | `allow_shell = false` by default; runs as the hub user |
| Injected schedule | Agent schedules from untrusted content | Manager-only tool, `created_by` badge, revision check |
| Silent delivery loss | Run completes, nobody sees it | Unread count on the Schedules page; run row links the session |
| Busy session | Two runs target one session | Per-target serialization, `wait_for_idle`, then `target_busy` |
| Repair loop | Repair resumes without fixing | One repair per pause; only explicit `resume` clears the streak |

## 14. Tests

Behaviour tests with a fake clock and a real store directory; no sleeps. Hub integration tests use
the scripted provider at the LLM boundary.

| Test | Proves |
| --- | --- |
| Cron table: descriptors, names, `*/n`, ranges, lists, invalid fields, DOM/DOW OR | Grammar and synchronous errors |
| Occurrence enumeration from `created_at` at 09:00 for `0 8 * * *` | No pre-creation run |
| Three missed daily slots, `catch_up = one` | One run for the latest; one collapsed record with count 2 |
| Slot older than `grace` | `missed`, nothing dispatched |
| `catch_up = none`, tick 5s late / tick 90s late | Runs on jitter, missed on downtime |
| DST per zone: spring forward, fall back, 30-minute transition | Nonexistent skipped; repeated hour fires once |
| Forward clock jump of 9h, backward jump of 1h | Exactly one catch-up; no re-fire of handled slots |
| `every` measured from completion, and after state loss | Interval semantics; no burst |
| `at` fires once; a missed `at` records `missed`; `at` past `grace` | One-shot semantics without a file rewrite |
| `at` carrying both offset and timezone | Rejected with the field named |
| Restart between claim and dispatch | One `interrupted`, one retry with a fresh key |
| Second crash during retry | Second `interrupted`, terminal, no third attempt |
| Crash after spawn, before `session_id` is written | Creation store returns the same session |
| Restart after a completed run | `last_slot` stops the same slot firing again |
| Overlap: skip / queue / allow while a run is live | Stated behaviour, `last_slot` advances in all three |
| Two jobs on one `reuse` target | Serialized; never two turns |
| `reuse` target busy, then idle, then never idle | `waiting` → `running`, and `target_busy` |
| Archived `reuse` target | Fires; session stays archived; run row visible |
| Removed `reuse` target | `target_missing`, job stays enabled |
| `allow` with `reuse`, `ephemeral` with `reuse` | Rejected at validation |
| Hand edit before a tool update's hash check | mismatch returned; file not written |
| Hand edit landing inside the check-then-rename window | Documented race: the edit loses; the next scan reloads it |
| Hand edit of the same size within one mtime tick | Reloaded; new definition fires |
| `clear: ["grace"]` through the real tool pipeline | Field unset; not silently dropped |
| Corrupt TOML | Previous definition keeps firing; doctor names the file |
| State file deleted | Definitions load at entry time; one catch-up; no crash |
| State file with an unknown version | Read-only; no dispatch; no overwrite |
| Definition deleted while a run is live | Run cancelled; terminal record kept; no further fires |
| Shell run dispatching with `allow_shell = false` | `skipped: shell_disabled`; nothing executed |
| `seen` advances the unread count | Polling `list` does not |
| Two slots arrive while a run is queued | The newer slot is queued; the older is recorded collapsed |
| Delete cancels a live run on a `reuse` target | Interrupt by `turn_id`; a later human turn is untouched |
| Manager-only gating | Worker call refused; Manager call accepted |
| `declaration_key` twice, once over a hand edit | One job; second call needs `if_revision` |
| `run_now` while a scheduled slot is due | Manual record only; `last_slot` unchanged |
| Shell job: exit 0, nonzero, `max_run` timeout | Status, exit file, capped output |
| `worktree = "ephemeral"` clean and dirty | Deleted when clean, kept when dirty, branch kept |
| Failure streak reaches 5, repair delivered, no response | Paused, one repair, stays paused |
| Repair turn to an archived or busy creator | Falls back to the run row |
| `keep_runs` trim | Old terminal records dropped, live and sessions untouched |
| `evener doctor schedules` against a real state dir | Every reported condition reproducible from the files |

## 15. Phasing

**Phase 1.** `schedulespec` with cron/every/at, zones, DST, occurrence enumeration; state store with
run records; the loop and reconciliation; session target (`fresh`); `skip` and `queue`; one
catch-up; `list/get/create/update/pause/resume/delete/run_now/runs`; AppWire and CLI; doctor
subcommand; Schedules page. About 1,550–2,250 production lines including tests.

**Phase 2.** `reuse:<ref>` with `wait_for_idle` and per-target serialization; shell target with
`allow_shell`; `ephemeral` worktrees; failure auto-pause and repair turns; per-session Overview
section; badges.

**Phase 3.** Event triggers (forge webhooks, file changes), adaptive intervals.

## 16. Resolved and open

Resolved with Jesse on 2026-12-07:

1. **Scope**: hub-global.
2. **Creation**: Manager sessions and the user; workers cannot create.
3. **Default target**: a fresh session per run; `reuse` is opt-in.
4. **Name**: tool `schedule`; directory `schedules/`; UI "Scheduled jobs".

Open, and answerable without blocking phase 1:

1. Whether a `fresh` run should also be capped by a hub-wide concurrency limit. Not in v1; a
   schedule storm is bounded by `overlap = skip` per job, not across jobs.
2. Whether `reuse` into a stopped ACP thread needs a protocol-level precedent. It is `session/load`
   plus a prompt, which ACP allows; no surveyed scheduler does it, so it gets its own test rather
   than a citation.
