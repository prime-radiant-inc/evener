# Silence-Gated Long-Running Shell Job Reminder Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Gate Evener's automatic long-running shell job reminder on 55 minutes of output silence, cap it at two reminders (`55m`, then `+55m`, then stop, resetting on new output), and append a `<system-notification>` on the second wake telling the model no further automatic silence reminders will fire unless new output arrives or it registers a watch.

**Architecture:** Track per-job silence reminder count and last-reminded timestamp on `runningJob` (guarded by `jm.mu`) and replace the fixed 30-minute ticker in `agent/job_long_running_reminder.go` with lazy earliest-deadline scheduling (`longRunningTimer` + `longRunningTimerAt`) over `run.rec.LastActivity`. Carry capped job IDs structurally on `jobNotification.finalSilenceReminderJobs` and render the trailing `<system-notification>` in `agent/job_notify.go` using `systemNotificationf`, capability-gating the `job_watch` mention through `Session.canInstructTool("job_watch")`.

**Tech Stack:** Go (`agent` package, `agenttest.FakeClock`), Markdown evergreen product docs (`docs/job-control.md`, `docs/product/subsystems.md`).

**Spec:** `docs/superpowers/specs/2026-12-07-silent-job-reminder-design.md`

## Global Constraints

- Silence cadence: first reminder after `55m` of zero output (`longRunningJobSilenceInterval = 55 * time.Minute`), second reminder `55m` later (`longRunningJobMaxRemindersPerStretch = 2`), then stop for that continuous silent stretch.
- Reset: any non-empty output chunk (`stampLastActivityLocked`) resets `silentRemindersSent` and `lastSilentReminderAt` to zero when `silentRemindersSent > 0`, doing zero timer work while `silentRemindersSent == 0`.
- Wire compatibility: preserve `<job-notification job_id="" event="watch" job_type="watch" status="watch" reason="long_running_jobs" ...>`, per-fire `deliveryID` provenance, queue replacement (`Session.pendingJobNotifs`), delegate durable-attention deferral, and daemon retirement blockers.
- Capability gating (`docs/developing-evener/system-prompting.md`): omit `job_watch` from the final-wake `<system-notification>` when `canWatch` is false.
- Testing (`docs/developing-evener/testing.md`): follow strict TDD, start every new top-level `agent` test with `t.Parallel()`, use `agenttest.FakeClock` (zero sleeps), and assert structure/behavior rather than human-readable copy.
- Production size budget: small change (~60-75 production LOC).

## Review Focus

1. **Active output across multi-hour runs:** A job emitting output every 20m for 3h fires zero reminders, then still triggers Reminder #1 exactly 55m after output stops.
2. **Pull-forward and re-arm across multiple jobs:** A newly started background shell with an earlier deadline pulls a later armed timer forward, and starting a new background shell after all earlier jobs hit the cap re-arms a `nil` timer.
3. **Output resuming after hitting the cap:** A job that hits the 2-reminder cap (`longRunningTimer == nil`), later emits output, and then goes silent again resets cleanly and fires a fresh Reminder #1 (with empty `finalSilenceReminderJobs`) after 55m.
4. **Mixed batch on one tick:** When Job A hits Reminder #2 and Job B hits Reminder #1 on the same tick, the single `<job-notification>` lists both jobs while `finalSilenceReminderJobs` and the trailing `<system-notification>` name only Job A.
5. **Restricted session without `job_watch` + backdated-start restore rig:** Rendering with `canWatch=false` still emits `<system-notification>` naming the capped job ID while omitting the `job_watch` tool token; a job whose `StartedAt` is already past 55m when `armLongRunningReminder` runs still fires cleanly once on advance (keeping `TestLongRunningReminderAfterRestoreAppendsBesideThePreRestoreRow` green).

---

### Task 1: Silence-gated 55m/55m/cap scheduler and lazy deadline timer

**Files:**
- Modify: `agent/jobs.go` (`jobManager.longRunningTimerAt`, `runningJob.silentRemindersSent`, `runningJob.lastSilentReminderAt`, `stampLastActivityLocked`)
- Modify: `agent/job_long_running_reminder.go`
- Test: `agent/job_long_running_reminder_test.go`
- Test: `agent/delegate_resource_supervision_test.go` (`TestLongRunningRemindersCarryDistinctDeliveryIDs`, `TestLongRunningReminderAfterRestoreAppendsBesideThePreRestoreRow`)

**Interfaces:**
- Consumes: `jobManager.stampLastActivityLocked`, `jobManager.now`, `jobManager.reminderClock`, `jobstore.NewWatchSendDeliveryID`
- Produces:
  - `const longRunningJobSilenceInterval = 55 * time.Minute`
  - `const longRunningJobMaxRemindersPerStretch = 2`
  - `jobNotification.finalSilenceReminderJobs []string` (sorted job IDs that reached `longRunningJobMaxRemindersPerStretch` on this fire)
  - `func (jm *jobManager) reconcileLongRunningTimerLocked(now time.Time)` (arms or pulls `jm.longRunningTimer` forward to the earliest `nextDue`, or clears it when none exists)
  - `func longRunningJobNextDue(run *runningJob) (time.Time, bool)`
  - `func longRunningJobsNotification(jobs []*jobstore.JobRecord, finalJobIDs []string, now time.Time, deliveryID string) jobNotification`

- [ ] **Step 1: Write failing tests in `agent/job_long_running_reminder_test.go` and update existing interval references**

Add focused `t.Parallel()` tests covering:
- `TestActiveShellOutputSuppressesLongRunningReminder`: start a shell, advance `20m` and call `feedJobOutput(jobID, []byte("tick\n"), offset)` nine times (3h total) -> `len(r.woken) == 0` and `len(r.reminders()) == 0`; stop feeding output, advance `55m` -> 1 wake, 1 reminder listing `jobID`.
- `TestLongRunningReminderCapsAtTwoAndResetsOnNewOutput`: start a silent shell -> advance `55m` (Reminder #1: `len(finalSilenceReminderJobs) == 0`), advance `55m` (Reminder #2: `slices.Equal(finalSilenceReminderJobs, []string{jobID})`), advance `55m` and `2h` (0 wakes, 0 reminders, `r.clock.PendingCallbacks()` drops timer); then `feedJobOutput` -> advance `55m` -> fresh Reminder #1 (`len(finalSilenceReminderJobs) == 0`, 1 wake).
- `TestLongRunningReminderPullsTimerForwardAndRearmsAfterCap`:
  - Subcase A (pull-forward): start Job A in background at `T=1m` (timer armed for `T=56m`), while Job B has `StartedAt` / `LastActivity` at `T=0` and calls `armLongRunningReminder()` at `T=2m` (simulating a foreground job promoted after 2m). Advance `53m` (to `T=55m`) -> Job B fires at `T=55m` (1 wake, lists `jobB` only, proving the timer pulled forward from `56m` to `55m`); advance `1m` (to `T=56m`) -> Job A fires.
  - Subcase B (re-arm after cap): let Job A hit its 2-reminder cap so `longRunningTimer == nil`; then start Job B in background, advance `55m` -> Job B wakes once with a reminder naming only `jobB`.
- Update existing `agent/job_long_running_reminder_test.go` and `agent/delegate_resource_supervision_test.go` references from `longRunningJobReminderInterval` to `longRunningJobSilenceInterval`.

- [ ] **Step 2: Run targeted tests to verify RED**

Run: `go test -v ./agent -run 'Test.*LongRunning.*|TestActiveShellOutputSuppressesLongRunningReminder|TestNoReminderAfterLongJobsFinish|TestForegroundShellThatCompletesNeverArmsTheReminder' -count=1`
Expected: FAIL (compile error on new constants/fields/tests).

- [ ] **Step 3: Implement silence-gated 55m/55m/cap tracking and lazy deadline timer**

- In `agent/jobs.go`:
  - Add `longRunningTimerAt time.Time` beside `longRunningTimer` on `jobManager`.
  - Add `silentRemindersSent int` and `lastSilentReminderAt time.Time` on `runningJob`.
  - In `stampLastActivityLocked(jobID string)`: after setting `run.rec.LastActivity = &now`, if `run.silentRemindersSent > 0`, reset `run.silentRemindersSent = 0`, `run.lastSilentReminderAt = time.Time{}`, and call `jm.reconcileLongRunningTimerLocked(now)`.
- In `agent/job_long_running_reminder.go`:
  - Define `longRunningJobSilenceInterval = 55 * time.Minute` and `longRunningJobMaxRemindersPerStretch = 2`.
  - Implement `longRunningJobLastOutput(rec *jobstore.JobRecord) time.Time` and `longRunningJobNextDue(run *runningJob) (time.Time, bool)`.
  - Implement `reconcileLongRunningTimerLocked(now time.Time)` (clears timer if `jm.closing` or no eligible shell jobs; arms or pulls forward when `jm.longRunningTimer == nil || earliest.Before(jm.longRunningTimerAt)`; clamps negative delay to `0`).
  - Update `armLongRunningReminder()` to call `jm.reconcileLongRunningTimerLocked(jm.now())`.
  - Update `stopLongRunningReminderLocked()` to also zero `jm.longRunningTimerAt`.
  - Update `fireLongRunningReminder()` to:
    - Collect live shell jobs where `nextDue <= now`, increment `run.silentRemindersSent`, set `run.lastSilentReminderAt = now`, and append `run.rec.JobID` to `finalJobIDs` when `run.silentRemindersSent >= longRunningJobMaxRemindersPerStretch`.
    - Clear `jm.longRunningTimer = nil` and `jm.longRunningTimerAt = time.Time{}`, then call `jm.reconcileLongRunningTimerLocked(now)` to sleep directly to the earliest remaining deadline (or stay `nil` if none).
    - Sort `finalJobIDs` and pass them into `longRunningJobsNotification(due, finalJobIDs, now, jobstore.NewWatchSendDeliveryID())`.
  - Update `longRunningJobsNotification` header to say `"%d shell job(s) have had no output for over %d minutes and are still running. If one is stuck or unexpected, stop it with job_stop."` and set `n.finalSilenceReminderJobs = finalJobIDs`.
- In `agent/jobs.go`: add `finalSilenceReminderJobs []string` field on `jobNotification`.

- [ ] **Step 4: Run targeted tests to verify GREEN**

Run: `go test -race -v ./agent -run 'Test.*LongRunning.*|TestActiveShellOutputSuppressesLongRunningReminder|TestNoReminderAfterLongJobsFinish|TestForegroundShellThatCompletesNeverArmsTheReminder' -count=1`
Expected: PASS (0 failures, 0 races).

- [ ] **Step 5: Commit Task 1**

```bash
git add agent/jobs.go agent/job_long_running_reminder.go agent/job_long_running_reminder_test.go agent/delegate_resource_supervision_test.go
git commit -m "fix(jobs): gate long-running shell reminders on 55m silence with 2-wake cap"
```

---

### Task 2: Final-wake `<system-notification>` (capability-gated) and evergreen docs

**Files:**
- Modify: `agent/job_long_running_reminder.go` (`longRunningJobsFinalNotice`)
- Modify: `agent/job_notify.go` (`formatJobNotificationBlockWithCaps`, `formatJobNotificationBlock`)
- Modify: `agent/session_notifications.go` (`formatJobNotificationReminder`)
- Test: `agent/job_long_running_reminder_test.go`
- Modify: `docs/job-control.md`
- Modify: `docs/product/subsystems.md`

**Interfaces:**
- Consumes: `jobNotification.finalSilenceReminderJobs`, `systemNotificationf`, `Session.canInstructTool`
- Produces:
  - `func longRunningJobsFinalNotice(jobIDs []string, canWatch bool) string`
  - `func formatJobNotificationBlockWithCaps(n jobNotification, excerpt notificationExcerpt, canReadTranscript, canWatch bool) string`

- [ ] **Step 1: Write failing tests in `agent/job_long_running_reminder_test.go`**

Add focused `t.Parallel()` tests (structural assertions only, zero copy oracles):
- `TestFinalLongRunningReminderEmitsSystemNotificationForCappedJobsOnly`:
  - Start Job A at `T=0`, advance `55m` -> Reminder #1 for Job A: rendered block via `formatJobNotificationBlockWithCaps(..., false, true)` has NO `llm.SystemNotificationOpenTag`.
  - Start Job B at `T=55m`, advance `55m` (now `T=110m`: Job A hits Reminder #2/cap, Job B hits Reminder #1) -> single reminder lists both `jobA` and `jobB`, `slices.Equal(n.finalSilenceReminderJobs, []string{jobA})`, rendered block with `canWatch=true` contains `llm.SystemNotificationOpenTag`, the `<system-notification>` tail names `jobA` and `job_watch` and omits `jobB`.
  - Rendered block with `canWatch=false` still contains `llm.SystemNotificationOpenTag` naming `jobA` and omits `job_watch`.
- Also verify via a live `Session` (`formatJobNotificationReminder`) when `job_watch` is unregistered that `job_watch` does not appear in the rendered reminder.

- [ ] **Step 2: Run targeted tests to verify RED**

Run: `go test -v ./agent -run 'TestFinalLongRunningReminderEmitsSystemNotificationForCappedJobsOnly' -count=1`
Expected: FAIL (compile error / missing `<system-notification>`).

- [ ] **Step 3: Implement `longRunningJobsFinalNotice`, wire `formatJobNotificationBlockWithCaps`, and update evergreen docs**

- In `agent/job_long_running_reminder.go`:
  - Add `func longRunningJobsFinalNotice(jobIDs []string, canWatch bool) string`:
    - When `canWatch`: `systemNotificationf("This is the final automatic silence reminder for %s unless new output arrives. Exit still wakes you automatically; set a watch or timer with job_watch if you want another check-in.", strings.Join(jobIDs, ", "))`
    - When `!canWatch`: `systemNotificationf("This is the final automatic silence reminder for %s unless new output arrives. Exit still wakes you automatically.", strings.Join(jobIDs, ", "))`
- In `agent/job_notify.go`:
  - Factor `formatJobNotificationBlock` to delegate to `formatJobNotificationBlockWithCaps(n, excerpt, canReadTranscript, true)`.
  - In `formatJobNotificationBlockWithCaps`: if `len(n.finalSilenceReminderJobs) > 0`, append `"\n" + longRunningJobsFinalNotice(n.finalSilenceReminderJobs, canWatch)`.
- In `agent/session_notifications.go`:
  - Update `formatJobNotificationReminder` to call `formatJobNotificationBlockWithCaps(n.notification, s.terminalNotificationExcerpt(n.notification), s.canInstructTool("read_transcript"), s.canInstructTool("job_watch"))`.
- Update `docs/job-control.md` (around line 537) and `docs/product/subsystems.md` (S12 row, line 350) in present tense to document the silence-gated `55m -> +55m -> stop` cadence, output-activity reset, and final-wake `<system-notification>` notice.

- [ ] **Step 4: Run targeted tests + prompt/lint checks to verify GREEN**

Run:
- `go test -race -v ./agent -run 'Test.*LongRunning.*|TestActiveShellOutputSuppressesLongRunningReminder|TestNoReminderAfterLongJobsFinish|TestForegroundShellThatCompletesNeverArmsTheReminder|TestFinalLongRunningReminder|TestFormatJobNotification|TestShippedPromptsOnlyNameToolsTheSessionHas' -count=1`
- `make vet`
- `make lint`
Expected: all PASS with zero warnings or errors.

- [ ] **Step 5: Commit Task 2**

```bash
git add agent/job_long_running_reminder.go agent/job_notify.go agent/session_notifications.go agent/job_long_running_reminder_test.go docs/job-control.md docs/product/subsystems.md
git commit -m "feat(jobs): emit capability-gated system notification on final silence reminder"
```
