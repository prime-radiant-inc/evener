# Scheduled jobs: design

Status: phase-1 design, simplified 2026-12-07 after three review rounds and a simplification
pass. Hub-global definitions settled by Jesse; the state root stays unmasked by Jesse's decision.

Supersedes the design sketch in §7 of
`docs/research/2026-12-05-scheduled-jobs-in-coding-agents.md`; the survey, the product citations,
the rejected alternatives, and the phase-2 features stay there.

Evidence base: the report (22 harnesses, 24 papers) and a read of the hub code at `9b1f2a1369`.

---

## 1. Shape

A schedule is a small TOML file. The hub owns it, watches it, and fires it. A fire starts a fresh
session and writes one run record. The session transcript is the narrative; the run record is the
index.

```
<HubStateRoot>/schedules/morning.toml   intent, source of truth, hand-editable
<HubStateRoot>/schedules/state.json     last slot, fail streak, the live run, recent run records
sessions                                what actually happened
```

Three stores, each with one job. A stored next-run time rots after a tzdata update, a hand edit, or
a clock jump, so the next fire is always derived. A log that also held intent would have to be
compacted, and compaction rewrites the file readers are paging.

Phase 1 is deliberately one trigger, one target, one overlap rule. Everything else is listed as
additive in §16, and none of it changes the file format.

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
| S4 | Runtime state | `schedules/state.json`: last slot, streak, live run, bounded run records |
| S5 | Next fire | Derived from the file and `last_slot` on every decision; never stored |
| S6 | Trigger | 5-field cron plus `@daily`/`@hourly`/`@weekly`/`@monthly` |
| S7 | Timezone | IANA per job, required, never inferred at fire time |
| S8 | Target | A fresh session per fire |
| S9 | Overlap | `skip`: a slot with a live run is recorded skipped |
| S10 | Missed runs | One catch-up if the latest slot is within `grace`; otherwise `missed` |
| S11 | Autonomy | `NonInteractive`; `sandbox` optional and inherited from `launch.toml` when absent |
| S12 | History | Bounded run records per job; the session transcript is joined in |
| S13 | Authority | Manager-only `schedule` tool; user via the file; containment, not access control |
| S14 | Failure | Streak auto-pauses at 5; one repair turn goes to the creating session |

## 4. Definition

```toml
# schedules/morning.toml
id         = "morning"                    # optional; must equal the filename stem
name       = "Morning PR review"
enabled    = true

cron       = "30 8 * * MON-FRI"           # 5-field, or @daily / @hourly / @weekly / @monthly
timezone   = "America/Los_Angeles"        # required IANA zone

model      = "anthropic/claude-sonnet-4.5"  # required
# effort   = "high"                        # optional
cwd        = "/home/jesse/git/repo"       # required, absolute
prompt     = "Review pull requests opened since the last run."
# sandbox  = "read-only"                   # optional; off | read-only; absent means launch.toml decides

grace      = "6h"                         # catch-up bound; minimum 1m
max_run    = "45m"                        # minimum 1m
keep_runs  = 20                           # minimum 1

# declaration_key = "pr-review"           # optional, unique across jobs; makes create an upsert
created_by = "model:local:01J8Z4K7Q2"     # user | model:<canonical ref> | file
created_at = "2026-12-07T16:04:00Z"
```

The filename stem is the job id: the tool mints `sch_` plus base32, and a hand-written
`schedules/morning.toml` is the job `morning`. `id`, when present, must equal the stem.

Unknown keys are errors. A file that fails to parse leaves the previous good definition in force: the
hub keeps the last parse, reports the failure in doctor, and never fires a half-parsed job.

## 5. Validation

- `cron` is 5 fields over `*`, values, `*/n`, ranges, lists, and `mon`–`sun` / `jan`–`dec`. `L`, `W`,
  `?`, and a seconds field are rejected with the field named. Day-of-month and day-of-week both
  constrained use Vixie OR.
- `timezone` must resolve with `time.LoadLocation`; `""` and `"Local"` are errors, so a job never
  silently follows the host. The hub and doctor binaries import `_ "time/tzdata"` so the table
  travels with them; host zoneinfo still wins when present.
- `cwd` is required and absolute. The hub otherwise falls back to its own working directory
  (`cmd/evener-hub/spawn.go:1012-1017`), which is never what a job means.
- `model` is required. Without one the hub rejects the start with `InvalidParams("model is
  required")` (`cmd/evener-hub/app_threadlifecycle.go:690-693`).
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
      "active_run": null,
      "runs": [
        {
          "run_id": "run_5Q2N7C",
          "slot": "2026-12-07T16:30:00Z",
          "manual": false,
          "collapsed_count": 0,
          "status": "succeeded",
          "reason": "",
          "session_id": "01J8Z4...",
          "instance_id": "01J8Z4-i1",
          "turn_id": "01J8Z4-t1",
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
- `active_run` is the one live run, or null. It carries its own status (`claimed` or `running`), so
  overlap and restart reconciliation are a null check plus a status read.
- `runs` holds terminal records only, newest first, bounded by `keep_runs`. `active_run` never counts
  against it and is never trimmed.
- `paused_by` is `""`, `fail_streak`, or `user`. `enabled = false` in the file means paused by the
  user. `paused_file_hash` is the file's sha256 at the moment the streak paused it, so fixing the file
  by hand resumes the job (§10).
- A job with no state entry starts at `max(created_at, file mtime)`, so a job created at 09:00 never
  backfills an 08:00 slot. A resume sets `last_slot` to the resume instant.
- Losing `state.json` loses where we are, not what should happen: every job reloads at
  `max(created_at, file mtime)` and the first pass applies at most one catch-up. A loss can re-fire a
  recent slot and un-pause a fail-streak job; that is the cost of one state file, and why it is
  fsynced.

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
  L --> P{active_run set and past max_run?}
  P -- yes --> X[Interrupt, record interrupted]
  P -- no --> R{Poll live run turn status}
  R -- ended --> E[Record terminal, clear active_run]
  E --> T
  R -- running --> T
  R -- none --> D{Occurrence in last_slot..now?}
  D -- no --> T
  D -- yes --> G{Within grace?}
  G -- no --> M[Record missed, advance last_slot]
  G -- yes --> B{active_run set?}
  B -- yes --> S[Record skipped: overlap_skip, advance last_slot]
  B -- no --> A[Record claimed + last_slot, fsync]
  A --> W[Start session]
  W --> T
```

- `claimed` is durable: the run is written and fsynced before the session starts, so a crash leaves a
  record to reconcile rather than a silent double fire.
- The due slot is consumed on every branch, including `skipped`, or it re-evaluates every tick until
  it falls out of range.

## 9. Launch

The hub starts the run through the same path `thread/start` uses: `ThreadStartParams` through the hub's
start function (`cmd/evener-hub/session_tools.go:582-587`) →
`routeThreadStart`/`prepareLocalSpawn` (`cmd/evener-hub/app_threadlifecycle.go:79,536-725`),
including `relays.startRelayForThread`, which `hubThreadStart` does not do on its own
(`cmd/evener-hub/app_rpc.go:1741-1754`).

The launch carries `Model`, `ReasoningEffort`, `CWD`, `Input`, `NonInteractive: true`,
`ClientMutationID = sha256(id|slot)`, and `LaunchOverrides` only with `Sandbox` when the job sets it.
A job that omits `sandbox` inherits the user's `launch.toml` layers instead of silently stripping a
workspace-write floor.

The start returns when the turn is accepted, not when it ends. Each tick polls the live run's `turn_id`
and writes `succeeded` or `failed` when it ends; the same tick enforces `max_run` by interrupting a
session past its limit.

## 10. Failure and repair

A run that ends failed or interrupted increments `fail_streak`; a successful run clears it. At 5
consecutive failures the job is paused with `paused_by = "fail_streak"` and `paused_file_hash` set to
the file's current hash.

The pause sends one repair turn into the session that created the job when `created_by = model:<ref>`:
a prompt carrying the job id, cron, cwd, and last error, with the error marked as untrusted data.
Delivery uses `sessionOperations.Start` with `ManagerProof = nil` (`cmd/evener-hub/session_input.go`),
which sends it as hub-originated input and cold-resumes a closed, retiring, or archived creator
without unarchiving it. A creator mid-turn gets it through `sessionOperations.Queue`; a deleted creator
or one awaiting an answer records `repair_error`, which doctor and `list` show.

A repair turn never clears the streak. Resuming is a property of the file: `update` with `enabled =
true`, or a hand edit that changes the file's hash while `enabled = true`, clears `paused_by`,
`fail_streak`, and `repair_sent_at` and sets `last_slot` to now. `repairs_total` caps a job's lifetime
repairs at three and resets only after a run succeeds, so fail-five → repair → resume cannot loop.

## 11. Authority

- The `schedule` tool is offered to Manager sessions only, gated the way `session_control` is
  (`agent/session_tools_hub.go`). This is containment, not access control: with `sandbox = "off"` a
  session can write `schedules/` directly (and it loads as `created_by = "file"`), and a read-only
  session can read `<HubStateRoot>/auth-token` and call the hub as the user, because the state root
  stays unmasked (`agent/sandbox/policy.go:169-179` masks `~/.config/evener`, not `~/.local/state/evener`).
  The gate stops a worker or prompt-injected turn from casually scheduling its own re-entry; it does
  not stop a determined one.
- The user creates and edits through the file and always wins on the next scan.
- `declaration_key` makes `create` an upsert: an existing key updates that job, preserving `enabled`
  and `fail_streak` unless the call sets them, and the response says created or updated. It is the
  duplicate suppression Jesse asked for; there is no natural-key matching on name or target.
- `update` replaces the whole job: the tool sends every field, validation is shared with `create`, and
  there is no partial patch and no `clear` list. `null` is not used, because Evener's argument repair
  deletes it from optional fields before the handler sees it
  (`agent/internal/tool/repair/repair.go:557-596,663-672`).
- `list` and `get` return a content hash. Phase 1 does not check it on write: a Manager update racing a
  simultaneous hand edit is last-writer-wins, and the next scan reports the file that won.
- Delete removes the file, stops future fires, and cancels the live run by interrupting the session
  (`TurnInterruptParams` with `ExpectedInstanceID`; fresh runs own their session, so the existing
  session-scoped interrupt is enough).

## 12. Model-facing tool

One tool, action enum, flat job object. Shape follows Goose's `manage_schedule` (report §3.8).

```jsonc
{
  "name": "schedule",
  "description": "Create and manage scheduled runs on this hub. A schedule fires a prompt into a fresh session on a cron trigger in the job's IANA timezone.",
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
          "model":           {"type": "string"},
          "effort":          {"type": "string"},
          "cwd":             {"type": "string", "description": "Absolute working directory; required."},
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
the current second, `last_slot` untouched, and returns `target_busy` when a run is live; it runs a
paused job without re-enabling it.

## 13. Doctor

`evener doctor schedules [--hub-config PATH | --schedules-dir PATH] [--json]`, read-only, wired into
`cmd/evener-doctor` and backed by `internal/schedule.Doctor()`. It reports:

- every job with its next fire and last run summary;
- enabled jobs whose next fire is older than `grace`;
- live runs past `max_run`;
- jobs paused by the failure streak, with `repair_error` when delivery failed;
- state or definitions in read-only mode after a version mismatch;
- TOML parse errors, and duplicate `declaration_key`s;
- state entries with no file.

## 14. State machine

One live run at a time, plus terminal records.

| State | Entered when | Leaves to |
| --- | --- | --- |
| `claimed` | Run record and `last_slot` written, fsynced | `running`, `interrupted`, `cancelled` |
| `running` | Session turn accepted | `succeeded`, `failed`, `cancelled`, `interrupted` |
| `succeeded` | Turn ended cleanly | — |
| `failed` | Turn ended in error | — |
| `skipped` | A slot arrived while `active_run` was set | — |
| `missed` | Latest slot older than `grace` | — |
| `interrupted` | Restart found a `claimed`/`running` run whose session was gone, or `max_run` expired | — |
| `cancelled` | The job was deleted, or its file was | — |

Restart reconciliation, per job:

1. `active_run` null: nothing to do.
2. `active_run` with a `session_id` whose daemon is alive: reattach and keep polling.
3. `active_run` whose session is gone, or a `claimed` run with no `session_id`: `interrupted`,
   `fail_streak` incremented, `active_run` cleared. There is no retry: one crash can drop one slot,
   and `last_slot` guarantees it is not re-fired. This is the trade that removes the creation-store
   key dance, the attempt counter, and the duplicate-spawn risk.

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
| Restart between claim and dispatch | `interrupted`, one `fail_streak`, no retry, no double fire |
| Restart with a live session | Reattach; the run finishes and records |
| Restart after a completed run | `last_slot` stops the same slot firing again |
| Overlap while a run is live | `skipped: overlap_skip`; `last_slot` advances |
| Hand edit of the same size within one mtime tick | Reloaded; new definition fires |
| Corrupt TOML | Previous definition keeps firing; doctor names the file |
| State file deleted | Reloads at `max(created_at, mtime)`; one catch-up; no crash |
| State file with an unknown version | Read-only; no dispatch; no overwrite |
| Delete with a run live | File removed, run cancelled, terminal record kept |
| `run_now` while a scheduled slot is due | Manual record only; `last_slot` unchanged |
| Failure streak reaches 5 | Paused, one repair turn, `paused_file_hash` recorded |
| Hand edit after an auto-pause | `paused_by` and `fail_streak` cleared, `last_slot` rebased |
| Repair turn to a cold or archived creator | Delivered; the session is not unarchived |
| Repair turn to a deleted creator | `repair_error` recorded; doctor reports it |
| `declaration_key` twice | One job; second call reports update |
| `keep_runs` trim | Old terminal records dropped; `active_run` untouched |
| Manager-only gating | Worker call refused; Manager call accepted |
| `evener doctor schedules` against a real state dir | Every reported condition reproducible from the files |

## 16. Deferred, and how it lands

Every item is additive to the TOML and to `state.json`, so no phase-1 file needs rewriting.

| Deferred | Why it can wait | Lands as |
| --- | --- | --- |
| `target = "shell"` | A phase-1 user schedules a prompt; a command can be a prompt that runs it | `target` key plus a hub-side runner and an output directory |
| `reuse:<ref>` | Fresh runs are the settled default and own their session | `session` key, per-target serialization, a waiting state |
| `every`, `at` | Cron expresses fixed cadences; one-shots can wait for a second trigger type | trigger keys; `at` completes in state, never rewrites the file |
| `overlap = queue | allow` | `skip` is crontab's own answer | a queued slot and a second live run |
| `worktree = "ephemeral"` | A session-side tool today; the launch path has no `Worktree` field | `Worktree` on `ThreadStartParams`, delete-clean/keep-dirty |
| Schedules page, Overview section, badges | Fired sessions are ordinary sessions in the sidebar, and doctor lists jobs | frontend, reading `state.json` through a new RPC |
| AppWire RPCs and `evener hub schedule` CLI | The Manager tool and doctor cover read and write for phase 1 | methods beside the other hub endpoints |
| `if_revision` on write | A hand edit still wins on the next scan | optional `if_revision`, using the hash `list` already returns |
| `pause` / `resume` / `seen` verbs | `enabled = false` pauses; a hand edit or `enabled = true` resumes | two actions, or just better copy |
| Retry after a crash | One dropped slot is cheaper than duplicate-spawn machinery | an attempt counter and a creation-store key policy |

## 17. Size

Phase 1: about 2,400–3,300 lines including tests, all Go.

- definitions, cron, zone/DST enumeration, reload: ~700
- state store and run records: ~360
- loop, catch-up, skip, reconcile, `max_run`, `run_now`, pause and repair: ~750
- hub adapter, turn polling, `SessionOperationRequest` arm: ~450
- appwire types and the Manager tool: ~320
- doctor: ~290

The full three-trigger design this replaced was roughly 7,500 lines once the Schedules page, ten
RPCs, and nine CLI subcommands were counted; its own estimate had undercounted them.

## 18. Open

1. Whether a fresh run should also be capped by a hub-wide concurrency limit. Not in phase 1: the
   cost is bounded by `skip` per job, not across jobs.
2. Whether a phase-1 user needs a one-shot (`at`) badly enough to pull it forward. It is the first
   deferred feature to revisit.
