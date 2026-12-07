# Silence-Gated Long-Running Shell Job Reminder

## Intent and why

Evener currently wakes an idle session every 30 minutes for any background shell job older than 30 minutes (`agent/job_long_running_reminder.go`), with no backoff, no cap, and no check for whether the job is still producing output. On a multi-hour active eval inside a large-context session (e.g. session `0355D2ibEN9EopnqAynHsM`, ~630k context), each unsolicited wake triggers 1-2 full-context model calls (~1.25M tokens per wake, 7.5M tokens over 6 wakes) even while the job streams fresh output every few minutes.

We want sessions waiting on healthy, active background jobs to stay asleep until the job exits or an explicit `job_watch` matches, while still catching a background shell process that silently wedges so a standalone session does not stay stuck until a person intervenes.

## Goals, non-goals, and anti-goals

- **Goals:**
  - Wake an idle session for a long-running shell job only when that job has produced zero output for at least 30 minutes.
  - Bound repeated wakes during a single silent stretch with backoff and a cap, and reset the cadence if new output arrives.
  - Keep existing daemon retirement protection (`len(jm.running) != 0` blocks idle retirement in `agent/session_retirement_evidence.go`).
  - Keep the wire frame (`event="watch"`, `reason="long_running_jobs"`, per-fire delivery ID) and client parsing (`appwire-client/typescript/steeringNotifications.ts`) unchanged.
- **Non-goals:**
  - Adding new tool parameters or job-scoped `job_watch(source="job_...", after_seconds=...)` timers (deferred unless real silent-legitimate or chatty-wedged workloads require it).
  - Adding Manager pulse-meter stuck-job indicators for idle sessions waiting on background shells.
  - Killing background shell jobs automatically on silence.
- **Anti-goals:**
  - Waking an LLM turn while a background shell job is actively emitting output.
  - Resetting OS timers on every output chunk of a chatty build.
  - Breaking durable attention identity/deduplication for stable delegates (`deferredWatchAttentionID`).

## Constraints

- Existing wire format (`<job-notification job_id="" event="watch" job_type="watch" status="watch" reason="long_running_jobs" ...>`) stays intact so web, iOS, and `appwire-client` keep rendering it as a reminder card without changes.
- Only shell jobs (`Type == jobstore.JobShell`) participate; delegates remain excluded.
- A newer reminder still replaces an undelivered reminder in `Session.pendingJobNotifs`.
- Evergreen product docs (`docs/job-control.md`, `docs/product/subsystems.md`) update in the same change.
- Size budget: small change (~60 production LOC).

## Approaches considered

1. **Silence-gated reminder with backoff and cap (picked):** Keep `agent/job_long_running_reminder.go`, gate eligibility on output silence (`now - lastOutput >= 30m`) using the `LastActivity` timestamp already stamped by `stampLastActivityLocked`, back off on a sustained silent stretch (`30m`, then `+2h`, cap of `2`), and reset on new output. Smallest diff (~60 prod LOC), zero tool-schema or prompt churn, zero wakes on active multi-hour jobs, and protects standalone sessions without a Manager. Trade-off: a wedged process that prints periodic heartbeat noise stays outside the silence check.
2. **Delete the built-in reminder and add job-scoped `job_watch(source="job_...", after_seconds=...)`:** Purely event-driven with opt-in one-shot check-ins that auto-clear on job exit. Trade-off: standalone sessions have no fallback when a job silently hangs and the model omitted a check-in watch.
3. **Silence-gated backed-off fallback plus job-scoped `after_seconds` override:** Approach 1 plus opt-in job-scoped `after_seconds` that suppresses the silence fallback for that job. Trade-off: adds timer interaction rules and schema changes (~140 prod LOC) before we have evidence that Approach 1 alone leaves a gap.

Jesse picked **Approach 1** for now as the smallest change that eliminates wasted wakes on active jobs while preserving a fallback for silently wedged processes.

## Design

### Silence and backoff rules (per running shell job)

For each live shell job (`run.rec.Type == jobstore.JobShell && run.terminal == nil`):

- **Last output time:** `run.rec.LastActivity` if non-nil, else `run.rec.StartedAt`. Every non-empty output chunk already calls `stampLastActivityLocked` in `agent/watch_fire.go` (`feedJobOutputWithProvenance`).
- **Reminder schedule per continuous silent stretch:**
  - Reminder 1 fires when `now >= lastOutput + 30m` (`longRunningJobSilenceThreshold = 30 * time.Minute`).
  - Reminder 2 fires when `now >= lastSilentReminderAt + 2h` (`longRunningJobReminderBackoff = 2 * time.Hour`) with no intervening output.
  - Cap: `2` reminders per silent stretch (`longRunningJobMaxRemindersPerStretch = 2`). Once a job hits the cap, it produces no further reminders during that stretch; its eventual exit still delivers the normal terminal completion notification.
- **Reset on new output:** When `stampLastActivityLocked` updates `LastActivity` on a job whose `silentRemindersSent > 0`, it resets `silentRemindersSent = 0` and `lastSilentReminderAt = time.Time{}` and reconciles the manager's timer so a later silent stretch starts fresh at 30 minutes. While `silentRemindersSent == 0`, `stampLastActivityLocked` does no timer work at all (zero timer churn on chatty jobs).

### Lazy-deadline timer scheduling (one timer per `jobManager`)

- `jobManager` keeps its single `longRunningTimer` on `reminderClock` plus `longRunningTimerAt time.Time` (guarded by `jm.mu`).
- `nextDue(run)` returns the next reminder instant for a live shell job, or `(zero, false)` once capped.
- On `armLongRunningReminder()` (when a shell starts in background or promotes from foreground) and on silence-reset in `stampLastActivityLocked`, `reconcileLongRunningTimerLocked(now)` computes the earliest `nextDue` across live shell jobs and arms (or pulls forward) `longRunningTimer` only when no timer is armed or the new deadline is earlier than `longRunningTimerAt`.
- When `fireLongRunningReminder()` runs at `now`:
  - Every live shell job whose `nextDue <= now` is added to `due`, increments `silentRemindersSent`, and records `lastSilentReminderAt = now`.
  - It recomputes the earliest remaining `nextDue` across all live shell jobs: if one exists, it re-arms `longRunningTimer` for `earliest.Sub(now)` (so a job whose `LastActivity` moved forward sleeps directly to `lastOutput + 30m` with no polling and no phase skew); if none exists (no running shells, or all remaining shells reached the cap), `longRunningTimer` becomes `nil`.
  - If `len(due) > 0`, it emits one `long_running_jobs` notification with a fresh per-fire delivery ID (`jobstore.NewWatchSendDeliveryID()`).

### Notification text and docs

- Reminder header reflects silence honestly: `"%d shell job(s) have had no output for over %d minutes and are still running. If one is stuck or unexpected, stop it with job_stop."` Each job line keeps `running Xm, last output Ym ago: <command>`.
- Update `docs/job-control.md` and the S12 row in `docs/product/subsystems.md` to match the silence-gated, backed-off, capped behavior.

### What is left to the builder

- Exact field and helper naming in `agent/jobs.go` and `agent/job_long_running_reminder.go`.
- Updating existing tests in `agent/job_long_running_reminder_test.go` and `agent/delegate_resource_supervision_test.go` plus adding focused TDD cases for: active output suppressing reminders, silence triggering at 30m, backoff at +2h, cap after 2 reminders, reset after new output arrives, and a second job pulling a `+2h` timer forward to its own `30m` deadline.
