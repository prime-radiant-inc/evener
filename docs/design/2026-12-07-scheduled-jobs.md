# Scheduled jobs: design

Status: for Jesse's sign-off, 2026-12-07. Hub-global definitions settled by Jesse.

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
session or a shell job, and that session is the run's history. The hub keeps one marker per job for
"which slot was last handled" and the live claims, and derives the next fire from the file every
time.

```
<HubStateRoot>/schedules/sch_7f3k2m9q.toml   intent, source of truth, hand-editable
<HubStateRoot>/schedules/state.json          last slot, live claims, failure streak
sessions + jobs                              what happened
```

The split is the same one systemd timers use: a unit file is the schedule, a timestamp on disk is
the only state, the journal is the history. It exists because two failure modes are otherwise
unavoidable: a stored next-run time rots after a tzdata update, a hand edit, or a clock jump; and a
run log that also holds intent has to be compacted, which rewrites the file readers are paging.

## 2. Why the hub owns it

`job_watch` timers are process-local and are cancelled on restore
(`agent/watch_timers.go`, `agent/watch_config.go`). A session's death ends its timers, so nothing
process-local can fire while nobody is watching. The hub is the only always-on process; the hub
already holds a host lock (`cmd/evener-hub/internal/hostlock`) and already owns a versioned,
fsatomic store (`cmd/evener-hub/internal/hostops/store.go`). ACP contributes `session/new` and
`session/load` and no scheduling concept, so it cannot own this.

`job_watch` is not extended. Its `repeat_seconds` is a live loop, not a calendar: it has no timezone,
no catch-up, no run identity, and no history. A schedule that needs to fire at 08:30 in
`America/Los_Angeles` across a DST change is a different object.

## 3. Decisions

| # | Decision | Choice |
| --- | --- | --- |
| S1 | Owner | The hub, under `cfg.HubStateRoot` |
| S2 | Scope | Hub-global; no per-project schedules in v1 |
| S3 | Definitions | One TOML file per job under `schedules/`; the job id names the file |
| S4 | Runtime state | `schedules/state.json`: last slot, claims, failure streak |
| S5 | Next fire | Derived on load and after every dispatch; never stored |
| S6 | Trigger | 5-field cron + `@daily`/`@hourly`/`@weekly`/`@monthly`, `every <duration>`, `at <instant>` |
| S7 | Timezone | IANA per job, written explicitly at creation; default = hub host zone |
| S8 | Target | `session` (`fresh` default, `reuse:<ref>` opt-in) or `shell` |
| S9 | Overlap | `skip` (default), `queue` (one), `allow` |
| S10 | Missed runs | `one` catch-up inside `grace`; `none` skips |
| S11 | Target busy (`reuse`) | Wait up to `wait_for_idle`, then record `target_busy` |
| S12 | Approval | `auto` (job's profile allows) or `deny` (all mutating tools); `ask` becomes deny |
| S13 | Worktree | `ephemeral`: per-run worktree, deleted when clean, branch kept |
| S14 | History | The run's session; `keep_runs` bounds retained claims |
| S15 | Authority | Manager-only `schedule` tool; user via UI/CLI; `if_revision` on update |
| S16 | Provenance | `created_by` = `user:<id>`, `model:<session-ref>`, or `file` |
| S17 | Failure | Failure streak auto-pauses at 5; a repair turn goes to the creating session |
| S18 | Event triggers | Out of scope for v1 |

## 4. Definitions

### 4.1 File

```toml
# schedules/sch_7f3k2m9q.toml
id        = "sch_7f3k2m9q"
name      = "Morning PR review"
enabled   = true

trigger   = "cron"                      # cron | every | at
cron      = "30 8 * * MON-FRI"          # 5-field; descriptors accepted
timezone  = "America/Los_Angeles"       # IANA, always written
# every   = "6h"                        # mutually exclusive with cron/at
# at      = "2026-12-08T09:00:00-08:00" # one-shot

target    = "session"                   # session | shell
session   = "fresh"                     # fresh | reuse:<ref>
prompt    = "Review pull requests opened since the last run."
# command = "make nightly"              # shell target
# cwd     = "/home/jesse/git/repo"      # shell target

overlap       = "skip"                  # skip | queue | allow
catch_up      = "one"                   # none | one
grace         = "6h"                    # lateness bound for catch-up
wait_for_idle = "10m"                   # reuse targets only
notify        = "digest"                # none | digest | each
approval      = "auto"                  # auto | deny
max_run       = "45m"
keep_runs     = 20

created_by = "model:01J8Z3K4Q5"         # user:<id> | model:<session-ref> | file
created_at = "2026-12-07T16:04:00Z"
```

`id` is `sch_` plus base32; the filename must match it. A file whose `id` disagrees with its name is
rejected and reported. A file with no `id` gets one derived from its name, so a hand-written
`schedules/morning.toml` works.

Unknown keys are errors. A file that fails to parse leaves the previous definition in force: the hub
keeps the last good parse, reports the failure in doctor, and never fires a half-parsed job.

### 4.2 Validation, at write and at load

- Exactly one of `cron`, `every`, `at`.
- `cron` is 5 fields from `*`, values, `*/n`, ranges, lists, and `mon`–`sun`/`jan`–`dec` names.
  `L`, `W`, `?`, and seconds are rejected with the field named. Day-of-month and day-of-week both
  constrained use Vixie OR semantics.
- `timezone` must load from the tzdata embedded in the binary; a missing zone is an error at write.
- `grace`, `wait_for_idle`, `max_run` parse as durations; `grace` defaults to
  `min(2 × interval, 6h)` for cron with no interval, `6h`.
- `reuse:<ref>` must name a session that exists at write; a missing ref is a warning, not an error,
  because the session may be cold.
- `target = "shell"` requires `command`; `target = "session"` requires `prompt`.
- `keep_runs` defaults to 20, minimum 1, no maximum.

### 4.3 Discovery and reload

The hub scans `schedules/` at start, every 10 seconds, and immediately before any dispatch decision.
There is no filesystem-watch dependency: the scan is one directory read and the file count is small.
A changed mtime or size reloads that file and revalidates it. `state.json` is ignored by name; other
non-`.toml` entries are ignored.

### 4.4 Revision

The revision of a job is a content hash of its file (first 16 hex of sha256), not a stored counter:
a counter cannot see a hand edit. `list`/`get` return it. `update` carries `if_revision`; a mismatch
returns the current job and does not write. The tool writes the file with `fsatomic` and fsyncs
before returning.

## 5. Runtime state

```json
{
  "version": 1,
  "jobs": {
    "sch_7f3k2m9q": {
      "last_slot": "2026-12-07T16:30:00Z",
      "fail_streak": 0,
      "paused_by": "",
      "claims": [
        {
          "run_id": "run_5Q2N",
          "slot": "2026-12-07T16:30:00Z",
          "key": "sha256(sch_7f3k2m9q|2026-12-07T16:30:00Z)",
          "session_id": "01J8Z4...",
          "job_id": "",
          "started_at": "2026-12-07T16:30:01Z"
        }
      ]
    }
  }
}
```

- `last_slot` is the most recent slot the scheduler acted on, whether it ran, skipped, or missed.
  It is the deduplication marker: a restart, a second tick, or a duplicate timer sees
  `slot <= last_slot` and does nothing.
- A claim is inserted in the same atomic write that advances `last_slot`. The write is the mutex;
  the hub's existing host lock makes a second hub instance impossible anyway.
- `paused_by` is `""`, `fail_streak`, or `user`. `enabled = false` in the file means paused by the
  user; `paused_by = fail_streak` means the scheduler stopped it and a repair or `resume` clears it.
- Losing `state.json` loses where we are, not what should happen: every job loads, `last_slot` is
  zero, and the first pass applies the catch-up rule once per job.

Writes use `execsupport/fsatomic` (the same writer `hostops` uses), owner-only mode, versioned file.
A version this binary does not know is an error, never a guess.

## 6. Time

### 6.1 Next occurrence

Compute in the job's zone, store UTC instants. For `cron`, the next occurrence is the first matching
wall-clock instant strictly after `max(last_slot, now - grace)`. For `every`, the next run is
`last completion + interval`, measured from completion, not from the previous start. For `at`, one
occurrence; the job stays in the file after firing, disabled, so its history and its prompt remain
visible.

### 6.2 DST

- A nonexistent local time (spring forward) fires at the first valid instant after it.
- A duplicated local time (fall back) fires once, on the first occurrence.
- Both rules are unit-tested against `America/New_York` and `Australia/Lord_Howe` (30-minute
  transition), with a fake clock.
- The zone is never frozen to a UTC offset, and the job's `timezone` is never inferred from the host
  at fire time.

### 6.3 Clock jumps

The timer is a min-heap over the next due instant, recomputed from the definitions whenever the
clock moves backward by more than a minute or the store reloads. Recomputing (rather than
incrementing a stored next time) means a forward or backward jump cannot drift the calendar.

## 7. Dispatch

```mermaid
flowchart TD
  T[Heap: earliest due] --> L[Load definitions + state]
  L --> D{Due slot > last_slot?}
  D -- no --> T
  D -- yes --> C[Catch-up: collapse to latest slot]
  C --> G{Within grace?}
  G -- no --> M[Record missed, advance last_slot]
  G -- yes --> O{Previous run live?}
  O -- skip --> S[Record skipped: overlap_skip]
  O -- queue --> Q[Wait for terminal run]
  O -- allow --> I
  Q --> I{reuse target busy?}
  I -- yes --> W[Wait up to wait_for_idle]
  W -- expired --> B[Record target_busy]
  W -- idle --> A
  I -- no --> A[Write claim + last_slot, fsync]
  A --> X[Dispatch: session or shell]
  X --> R[Record outcome, clear claim]
```

### 7.1 Session target

Reuse the hub's existing start-session path, the one `session_control` uses
(`agent/session_tools_hub.go`, the `session_control` case). The claim records the run's `SessionID`,
and the Schedules and Overview views resolve the originating job from that run, so no new session
field is needed. A fresh session gets the prompt as its first turn.

`reuse:<ref>` sends the prompt to that session. If the session is active with a live turn, the run
waits `wait_for_idle` and then records `target_busy`; it never interleaves a turn. A closed or
crashed session is cold-resumed first. An archived session is woken normally: archive is a
population and attention state, not the end of the session's life, and resuming leaves it archived.
A run that ends needing the user therefore surfaces through the run notification, not by pulling
the session back into Live.

If the target session has been removed entirely, the run records `target_missing`, the job stays
enabled, and the Schedules page offers to re-point it.

### 7.2 Worktree

`worktree = "ephemeral"` creates a worktree per run under the hub's worktree root, commits any
uncommitted change to the run's branch, then deletes the worktree. If the tree cannot be cleaned,
the worktree is kept and the run record names it. The branch always survives: the branch is what a
reviewer reads, the worktree is scratch. `worktree = "none"` runs in `cwd`; the default is `none`.

### 7.3 Shell target

Run through `execenv` with `cwd`, `max_run`, and capped captured output, the same path a delegated
shell job uses. The run record holds the job id and the transcript ref.

### 7.4 Unattended approval

`approval = "auto"` grants exactly the tools the job's launch profile allows and treats any `ask` as
`deny` with `reason: approval_required`. `approval = "deny"` refuses all mutating tools. A scheduled
run never answers an `ask_user` question: it records the question and ends, and the question
surfaces through the ordinary attention rail.

### 7.5 Overlap and catch-up

- **Overlap** compares against live claims for the same job only. `skip` records
  `skipped: overlap_skip`; `queue` starts the new run when the previous reaches a terminal state;
  `allow` starts immediately. Separate jobs always run independently.
- **Catch-up**: if several slots passed while the hub was down, one run stands for the latest missed
  slot and the rest are recorded `skipped: catch_up_collapsed`. If the latest missed slot is older
  than `grace`, the run records `missed` and nothing fires. This is systemd's `Persistent=true`
  behaviour with an explicit bound.
- A one-shot (`at`) that is missed while the hub is down follows the same rule; with
  `catch_up = "none"` it records `missed` and stays disabled.

### 7.6 Failure and repair

A run that ends failed increments `fail_streak`; a successful run clears it. At 5 consecutive
failures the job is paused with `paused_by = "fail_streak"` and one notification is sent.

The pause sends a **repair turn** into the session that created the job (`created_by =
model:<ref>`): a hub-originated turn carrying the job id, trigger, prompt, target, and last error,
with the error marked as untrusted data. That turn can `update` (revision-checked), `resume`, or
disable the job. A job created by the user or by a hand-written file, a creator session that no
longer exists, and a repair turn that finds nothing to say all fall back to the ordinary failure
notification.

## 8. Authority and provenance

- The `schedule` tool is available to Manager sessions only, gated exactly as `session_control` is
  in `agent/session_tools_hub.go`. A worker that can create a durable job can schedule its own
  re-entry, which turns one runaway turn into a self-sustaining loop.
- The user creates and edits through the UI and CLI, and always wins: the file is the source of
  truth, and a hand edit changes the revision, so a stale tool update fails instead of overwriting.
- `created_by` distinguishes `user:`, `model:<session-ref>`, and `file`. Model-created jobs are
  badged in the UI with their creating session.
- `declaration_key` makes `create` an upsert: an existing key updates that job, preserving `enabled`
  and `fail_streak` unless the call sets them, and the response says created-vs-updated. A `create`
  with no key that matches an existing job on name, target, and trigger returns that job with a hint.
- Update rules: omitted fields keep their value; `null` clears an optional field. `if_revision` is
  required on update.
- Delete stops future fires and asks the active run to cancel; the run records `cancelled`.

## 9. Model-facing tool

One tool, action enum, flat job object. Shape follows Goose's `manage_schedule` (report §3.8), the
most compact CRUD surface in the survey.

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
      "if_revision": {"type": "string", "description": "Required on update: the revision returned by get/list."},
      "job": {
        "type": "object",
        "properties": {
          "name":            {"type": "string"},
          "declaration_key": {"type": "string", "description": "Upsert key: create with an existing key updates that job."},
          "cron":            {"type": "string", "description": "5-field cron in the job timezone, e.g. '30 8 * * MON-FRI'. Descriptors @daily, @hourly, @weekly, @monthly accepted."},
          "every":           {"type": "string", "description": "Interval such as '15m', '6h', '1d'. Mutually exclusive with cron and at."},
          "at":              {"type": "string", "description": "One-shot ISO-8601 timestamp with offset, or a local wall time in timezone."},
          "timezone":        {"type": "string", "description": "IANA zone. Written explicitly; defaults to the hub host zone."},
          "target":          {"type": "string", "enum": ["session","shell"]},
          "session":         {"type": "string", "description": "'fresh' (default) or 'reuse:<ref>'."},
          "prompt":          {"type": "string"},
          "command":         {"type": "string"},
          "cwd":             {"type": "string"},
          "worktree":        {"type": "string", "enum": ["none","ephemeral"]},
          "overlap":         {"type": "string", "enum": ["skip","queue","allow"]},
          "catch_up":        {"type": "string", "enum": ["none","one"]},
          "grace":           {"type": "string"},
          "wait_for_idle":   {"type": "string"},
          "notify":          {"type": "string", "enum": ["none","digest","each"]},
          "approval":        {"type": "string", "enum": ["auto","deny"]},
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

`create` returns the resolved next three runs so the model can show the user what it actually
scheduled. That is the OpenHands/Cline "preview upcoming" idea, and the fix for the natural-language
zone drift Factory documents.

## 10. Surfaces

- **Hub package** `cmd/evener-hub/internal/schedule`: definition loader/reconciler, state store,
  parser and next-occurrence, loop, dispatch adapters, doctor probe. Under
  `<HubStateRoot>/schedules/`.
- **AppWire methods** `evener/hub/schedule/list`, `/get`, `/create`, `/update`, `/delete`,
  `/run_now`, `/runs`, served beside the existing hub endpoints.
- **CLI** `evener-hub schedule list|get|create|update|pause|resume|delete|run|runs`
  (`cmd/evener-hub/main.go` already dispatches subcommands such as `attach`).
- **Web UI**: a Schedules page listing jobs, the next five runs, and recent runs with status,
  duration, and a link to the run session; pause, run-now, edit, delete. The session Overview gains
  a Schedules section for sessions created by a schedule, naming the job and its next run.
- **Doctor**: a read-only Schedules section listing enabled jobs with `next_run_at` older than
  `grace`; claims stuck past `max_run`; jobs whose target session no longer exists; jobs paused by
  the failure streak with the count; and the number of definitions with parse errors. Doctor
  reports; the Schedules page or the tool repairs.

## 11. History and retention

A run is a session, so the transcript is the history and the existing attention rails carry its
result. `runs` joins claims to `SessionID`; the scheduler writes no narrative. `keep_runs` bounds
retained claims per job. Scheduled sessions obey the hub's ordinary session retention; the
scheduler never deletes a session.

`notify = "digest"` adds one hub notification per run that produced a finding (files changed, a
question pending, or a failure); `each` notifies per run; `none` is silent.

## 12. State machine

| State | Entered when | Leaves to |
| --- | --- | --- |
| `scheduled` | Next occurrence computed | `claimed` |
| `claimed` | Claim written and fsynced, before dispatch | `running`, `skipped`, `missed` |
| `running` | Session or shell job started | `completed`, `failed`, `cancelled`, `interrupted` |
| `completed` | Session turn ended; shell exit 0 | — |
| `failed` | Session turn ended in error; shell nonzero | — |
| `skipped` | Overlap, collapsed catch-up, or disabled | — |
| `missed` | Slot older than `grace` with `catch_up = none` | — |
| `target_busy` | `reuse` target never went idle inside `wait_for_idle` | — |
| `target_missing` | `reuse` target was removed | — |
| `interrupted` | Hub restart found a claim with no terminal record | — |
| `cancelled` | User deleted the job or cancelled the run | — |

Claims are cleared when a run reaches a terminal state; `last_slot` stays. Restart reconciliation
drops claims whose session/job is terminal, marks claims older than `max_run + 10m` as
`interrupted`, and never re-fires a slot at or below `last_slot`.

## 13. Failure modes

| Failure | Mechanism | Guard |
| --- | --- | --- |
| Silent stop | Timer in a session process (`job_watch`) | Hub owns the schedule |
| Double fire | Restart, clock jump, duplicate tick | `last_slot` advanced in the same atomic write as the claim |
| Lost fire | Hub dies between claim and dispatch | Claim reconciles to `interrupted`, one bounded retry |
| Overlap | Run outlives its interval | `skip` default, `queue` opt-in |
| Missed-run storm | Catch-up replays a weekend | One catch-up, collapsed to the latest slot, bounded by `grace` |
| Wrong-hour fire | Host-local cron, frozen UTC offset | Per-job IANA zone, computed every time |
| Stale intent | Next-run stored, tzdata or hand edit changes it | Next run derived; revision is the file's hash |
| Corrupt state | Truncated or unknown-version `state.json` | Definitions still load; next run derived; doctor reports |
| Corrupt definition | Hand edit with a syntax error | Previous good parse stays in force; doctor reports |
| Unattended privilege | Run auto-approves a destructive tool | `approval` mode; `ask` becomes deny |
| Injected schedule | Agent schedules from untrusted content | `created_by` badge; Manager-only tool; revision check |
| Silent delivery loss | Run completes, nobody sees it | Digest notification, unread indicator |
| Busy session | Two runs target one session | `wait_for_idle`, then `target_busy` |

## 14. Tests

Behaviour tests with a fake clock and a real store directory; no sleeps.

| Test | Proves |
| --- | --- |
| Cron table: descriptors, names, `*/n`, ranges, lists, invalid fields, DOM/DOW OR | Grammar and synchronous errors |
| DST per zone: spring forward, fall back, 30-minute transition | No missed or doubled fire |
| `every` measured from completion | Interval semantics |
| Restart between claim and dispatch | Exactly one `interrupted`, at most one retry |
| Restart after a completed run | `last_slot` stops the same slot firing again |
| Three missed daily slots | One catch-up, standing for the latest; earlier ones `catch_up_collapsed` |
| Slot older than `grace` | `missed`, nothing dispatched |
| Overlap while a run is live | `skip` / `queue` / `allow` behave as stated |
| `reuse` target busy | Waits, then `target_busy`; never two turns at once |
| Archived `reuse` target | Fires; session stays archived |
| Removed `reuse` target | `target_missing`, job stays enabled |
| Hand edit while a tool update is in flight | `if_revision` mismatch; file not overwritten |
| Corrupt TOML | Previous definition keeps firing; doctor names the file |
| State file deleted | Definitions load; next run derived; no crash |
| Definition deleted while a run is live | Run finishes; claim cleaned; no further fires |
| Unattended tool that would ask | Denied with a reason; run ends cleanly |
| Repair turn | Failure reaches the creator; an edit from that turn is revision-checked |
| `keep_runs` trim | Old claims dropped, session untouched |
| `declaration_key` twice | One job, second call reports update |

## 15. Phasing

**Phase 1.** Definitions, state, cron/every/at with zones and DST, session target (`fresh`),
`skip` overlap, one catch-up, `list/get/create/update/pause/resume/delete/run_now/runs`,
`declaration_key`, hub RPC, CLI, doctor section. ~1,060–1,640 production lines including tests,
if the cron parser is a small in-repo package over `robfig/cron`'s parser or a hand-written 5-field
parser.

**Phase 2.** Shell target, `ephemeral` worktrees, `reuse:<ref>` with `wait_for_idle`, digest
delivery, hub UI page, badges, failure auto-pause, repair turns.

**Phase 3.** Event triggers (forge webhooks, file changes), adaptive intervals, compiled runs for
stable jobs.

## 16. Resolved and open

Resolved with Jesse on 2026-12-07:

1. **Scope**: hub-global.
2. **Creation**: Manager sessions and the user; workers cannot create.
3. **Default target**: a fresh session per run; `reuse` is opt-in.
4. **Name**: tool `schedule`; directory `schedules/`; UI "Scheduled jobs".

No open design questions remain for phase 1.
