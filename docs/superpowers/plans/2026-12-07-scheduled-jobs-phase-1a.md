# Scheduled Jobs Phase 1a Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build the hub-owned Go facility for scheduled jobs: TOML definitions, a separate state store, a cron loop with sticky session targets, five hub RPCs plus a session-tools arm, the Manager `schedule` tool, and a doctor subcommand.

**Architecture:** A new `internal/schedule` package owns definitions, cron math, state, and the loop, behind a small `Adapter` interface the hub implements and unit tests fake. The loop is one goroutine started at hub boot. All writes go through `execsupport/fsatomic`. Two transports (hub RPCs, session-tools arm) call one `Service`.

**Tech Stack:** Go stdlib (no new module dependencies; the cron grammar is hand-rolled), `BurntSushi/toml` for reading, `execsupport/fsatomic` for atomic writes, existing appwire codegen for TS/Swift/docs.

**Spec:** `docs/design/2026-12-07-scheduled-jobs.md` — sections cited per task. Executors read the spec section named in their task before writing code.

## Global Constraints

- Tests are behavior tests with a fake clock (`type clock func() time.Time`); no sleeps, no wall-clock reads in `internal/schedule` outside `clock.Now()`.
- No test asserts on human-readable copy; assert on statuses, reasons, counts, and file/state contents.
- Hub and doctor binaries import `_ "time/tzdata"` (spec §5).
- Defaults: `grace` 6h, `max_run` 45m, `keep_runs` 20, `name` = id, `enabled` true, `session` sticky (spec §5).
- `fail_streak` pauses at 5; `repairs_total` caps at 3 and resets on success (spec §10).
- Tick ceiling 60s; `collapsed_count` cap 1000; job id regex `[a-z0-9][a-z0-9._-]{0,63}` with no `..` (spec §5, §7).
- `ClientMutationID = sha256(job id | slot | attempt)`; attempt increments only on definitive rejection (spec §9).
- State `version: 1`; unknown version → read-only mode, never overwritten (spec §6).
- One live run per job (`active_run`); `pending` holds the run, not the slot (spec §8).
- Create-with-`Input` starts turn 1 inside the create call; only existing targets take the Start path (spec §8).
- `ExpectedInstanceID` is required on every turn mutation; the fire reads the target first (spec §9).
- Busy = running turn, pending question, awaiting answer, or live escalation (spec §8).
- The store mutex is never held across a spawn or turn RPC (spec §11).
- Keep each task's diff inside its named files; report anything else rather than fixing it.
- Every task: red test first, then minimal code, then green, then commit with hooks enabled.

## Review Focus

1. DST spring-forward must skip a nonexistent 15-minute slot, and fall-back must fire the repeated hour once (spec §7.2). Tests: Task 2.
2. A target resting on `ask_user` must never receive the scheduled prompt as an answer (spec §8). Tests: Task 4 (fake) + Task 7 (adapter).
3. A crash between claim and dispatch must not double-fire or orphan a sticky session (spec §14). Tests: Task 4.
4. `run_now` during a live run must be refused, not clobber `active_run` (spec §11.1). Tests: Task 5.
5. A hand edit mid-run must win on the next scan without losing the live run's record (spec §11). Tests: Task 4.

---

### Task 1: Cron grammar and occurrence enumeration

**Files:**
- Create: `internal/schedule/cron.go`
- Test: `internal/schedule/cron_test.go`

**Interfaces:**
- Produces: `ParseCron(spec string) (CronSchedule, error)` — 5 fields plus `@daily`/`@hourly`/`@weekly`/`@monthly`; names `mon`–`sun`/`jan`–`dec`; `*`, values, `*/n`, ranges, lists; rejects `L`, `W`, `?`, a seconds field, and any bad field naming the field.
- Produces: `CronSchedule.Next(after time.Time, loc *time.Location) time.Time` — the smallest valid match strictly after `after`, evaluated in wall-clock space in `loc`, returned as a UTC instant; zero time when none exists before year 3000.
- Produces: `CronSchedule.Occurrences(after, until time.Time, loc *time.Location, cap int) (slots []time.Time, collapsed int)` — matches in `(after, until]`.

**Semantics the tests pin (spec §7):** a nonexistent local wall time is skipped (construct via `time.Date` in `loc`; a candidate is valid only when the constructed instant round-trips to the same wall clock); an ambiguous wall time resolves to the earlier offset and emits once because `Next` is strictly greater; DOM and DOW both constrained use Vixie OR.

- [ ] **Step 1: Write failing tests** in `cron_test.go`: grammar table (valid and invalid specs, each invalid naming its field), `TestNext_Descriptors`, `TestNext_VixieDOMDOWOr`, `TestNext_SpringForwardSkipped` (`0 2,3 * * *` in `America/New_York` on 2027-03-14 fires 03:00 and not 02:30), `TestNext_FallBackFiresOnce` (`*/15 * * * *` across 2027-11-07 01:00–02:00 emits 5 slots in wall clock, each once, `0 1 * * *`-style single slot at the earlier offset), `TestNext_LordHowe30Minute` (the same two checks in `Australia/Lord_Howe`), `TestOccurrences_WindowAndCollapse` (three missed daily slots → one slot + collapsed 2; cap 1000).
- [ ] **Step 2:** `go test ./internal/schedule -run Cron -count=1` → FAIL (undefined symbols).
- [ ] **Step 3: Implement** field parsing into bitsets, and `Next` as a field-advance over wall-clock minutes (second field zeroed, minute/hour/dom/month/dow advanced with resets; no full minute scan), then the DST validity/ambiguity resolution above.
- [ ] **Step 4:** Same command → PASS. Add `_ "time/tzdata"` to this package's test imports so DST cases pass without host zoneinfo.
- [ ] **Step 5: Commit** `feat(schedule): cron grammar with DST-correct occurrences`.

### Task 2: Definition loading and validation

**Files:**
- Create: `internal/schedule/definition.go`
- Test: `internal/schedule/definition_test.go`

**Interfaces:**
- Consumes: `ParseCron` (Task 1).
- Produces: `type Definition struct` with TOML keys `id, name, enabled, cron, timezone, session, model, effort, cwd, prompt, sandbox, grace, max_run, keep_runs, declaration_key, created_by, created_at` and the spec's defaults applied (Global Constraints).
- Produces: `LoadDefinition(path string) (Definition, error)` — unknown keys are errors; `id` must equal the filename stem; `created_by` defaults `file` when absent.
- Produces: `LoadDir(dir string) (defs []Definition, errs []FileError)` — one `FileError{Path, Err}` per bad file; good files still load; a duplicate `declaration_key` is an error on the later file (sorted by filename).

- [ ] **Step 1: Failing tests:** `TestLoadDefinition_UnknownKeyRejected`, `TestLoadDefinition_DefaultsApplied` (assert every Global-Constraint default), `TestLoadDefinition_SessionModes` (sticky/fresh/`local:01J8Z4K7Q2` accepted; `nonsense` rejected), `TestLoadDefinition_ModelCwdRequiredUnlessExplicitRef`, `TestLoadDefinition_CronAndTimezoneValidated` (`"Local"` rejected), `TestLoadDir_IsolatesBadFiles` (a corrupt file yields an error for itself and the other file still loads), `TestLoadDir_DeclarationKeyUnique`.
- [ ] **Step 2:** `go test ./internal/schedule -run Definition -count=1` → FAIL.
- [ ] **Step 3: Implement** with `BurntSushi/toml` strict decode into a raw struct; apply defaults; validate in one `validate(d) error` that the service will reuse (spec §11).
- [ ] **Step 4:** → PASS. `go vet ./internal/schedule` clean.
- [ ] **Step 5: Commit** `feat(schedule): TOML definitions with shared validation`.

### Task 3: State store

**Files:**
- Create: `internal/schedule/state.go`
- Test: `internal/schedule/state_test.go`

**Interfaces:**
- Consumes: `execsupport/fsatomic.Write` (treat `ErrPublished` as success, spec §6).
- Produces: `type JobState struct` (JSON: `last_slot, fail_streak, paused_by, paused_file_hash, repair_sent_at, repairs_total, repair_error, target_session, active_run *Run, runs []Run`), `type Run struct` (`run_id, slot, manual, collapsed_count, status, reason, session_id, instance_id, ref, turn_id, attempt, target_recreated, started_at, ended_at, error`) — `ref` is the dispatch ref the run pins so a later target edit cannot reroute it (spec §6), `type State struct{Version int; Jobs map[string]*JobState}`.
- Produces: `LoadState(path string) (State, ReadOnlyReason error)` — version != 1 → read-only with the reason; corrupt JSON → read-only with that reason.
- Produces: `Store.Save(state State) error` — atomic write, owner-only mode (0600), `keep_runs` trim keeps newest `keep_runs` terminal records and never trims `active_run`.
- Produces: `func NewRunID() string` (`run_` + base32) and `func NewJobID() string` (`sch_` + base32).

- [ ] **Step 1: Failing tests:** `TestLoadState_UnknownVersionReadOnly` (save a v2 file, load, assert read-only reason and that Save refuses), `TestLoadState_CorruptJSONReadOnly`, `TestSave_TrimKeepsActiveRun` (25 terminal records, `keep_runs` 20 → 20 newest kept; an `active_run` set survives every trim), `TestSave_ErrPublishedIsSuccess` (inject a writer stub? if not reachable, assert via a rename-succeeding path), `TestSave_AtomicOwnerOnly` (mode 0600, no partial file left by killing a stubbed write), `TestIDs` (prefix + charset).
- [ ] **Step 2:** → FAIL. **Step 3: Implement.** **Step 4:** → PASS, `go vet` clean. **Step 5: Commit** `feat(schedule): versioned run-state store`.

### Task 4: Loop core with a fake adapter

**Files:**
- Create: `internal/schedule/adapter.go` (interface), `internal/schedule/loop.go`
- Test: `internal/schedule/loop_test.go`

**Interfaces:**
- Consumes: Tasks 1–3.
- Produces: `type Adapter interface { Now() time.Time; ReadTarget(ctx, ref) (Target, error); CreateSession(ctx, in LaunchInput) (LaunchResult, error); StartTurn(ctx, in TurnInput) (TurnResult, error); PollTurn(ctx, ref, sessionID, turnID) (RunStatus, error) — session id because `thread/clear` replaces the session under the ref (spec §9); Interrupt(ctx, ref, instanceID, mutationID) error; LookupCreated(ctx, mutationID) (Created, bool, error); LookupTurn(ctx, ref, mutationID) (TurnResult, bool, error) — an uncertain start resolves through `evener/mutation/status` (spec §9): a receipt with a turn id makes the run `running`, and no receipt means the start never landed }` with `Target{InstanceID, Busy, Exists, Cwd, Model, ActiveTurnID}` — `ActiveTurnID` is the target's running turn id, empty when none, already carried by the thread read `ReadTarget` makes — typed errors `ErrTargetBusy`, `ErrTargetMissing`, `ErrMutationRejected` (definitive) vs transport errors (uncertain).
- Produces: `type Loop struct` with `Tick(ctx)` (one pass, spec §8 diagram), `Reconcile(ctx)` (spec §14), `RunNow(ctx, job) (Run, error)`, `Cancel(ctx, jobID) error` (spec §11 delete: interrupt only a `running` run whose recorded turn is still the target's `ActiveTurnID`, because the interrupt is session-scoped; a run whose turn ended records its outcome and never interrupts the session; `claimed`/`pending` cancel with no Adapter call), and `Stop()`.
- Produces: statuses `claimed, pending, running, succeeded, failed, skipped, missed, interrupted, cancelled` and reasons `overlap_skip, target_busy, target_missing, grace_expired`.

The pinning behaviors (spec §8, §14): settle the running run, then retry claimed/pending, then decide the occurrence — one order everywhere, and a target that frees on a tick that also has a due slot still gets its retry; claim writes `last_slot` + run before dispatch; a retry whose slot has passed `grace` records `missed: grace_expired` before any dispatch attempt; `max_run` via `PollTurn` each tick, polling by the run's recorded `ref` and session id so a mid-run target edit cannot reroute a live run; a root `enabled = false` in an otherwise-invalid file still disables the job; the pause applies before any pending retry; fail streak pauses at 5 and calls the repair path once; restart marks a dead run `interrupted` +1 streak, adopts a landed turn or `LookupCreated` session as `running` before any `interrupted`, adopts `LookupCreated` into `target_session`, never re-fires `last_slot`, and defers a reconciliation whose mutation-status lookup errors; busy covers running turn, pending question, awaiting answer, escalation, a queue parked by a Stop (resting with depth above zero), a not-yet-incorporated steering mutation parked by a Stop, and a cold target restoring a question or awaiting-answer round on resume — an uncertain start resolves via `LookupTurn` before the pause gate, grace, or busy checks, a scheduled start never releases a parked queue, and a cold target resumes without input, re-checks busy, and delivers only when the restored state is idle (spec §8).

- [ ] **Step 1: Failing tests** with a fake adapter and `t.TempDir()`: `TestTick_ClaimsAndCreatesStickyFirstFire` (then second fire calls `StartTurn` on the stored ref, never `CreateSession` twice), `TestTick_CreateSendsInputAsTurn1` (fake counts `LaunchInput.Input` dispatched once), `TestTick_OverlapRecordsSkipped`, `TestTick_MissedOutsideGrace`, `TestTick_CatchUpInsideGrace_CollapsedCount`, `TestTick_PendingThenRunning`, `TestTick_PendingQuestionNotAnswered` (Target busy via pending question → pending, and `StartTurn` never called), `TestTick_BusyExpiresToMissed`, `TestTick_AttemptIncrementsOnDefinitiveRejection` (busy → attempt 2; uncertain error → attempt unchanged, same mutation id), `TestTick_UncertainStartResolvesViaLookupTurn` (transport error on StartTurn, then `LookupTurn` returns a receipt with a turn id → run goes `running` on that turn with no resend; `LookupTurn` not found → the retry proceeds and resends with the same id), `TestCancel_InterruptsOnlyTheRunsTurn` (target's `ActiveTurnID` is the run's turn → interrupt sent; `ActiveTurnID` is a different turn → no interrupt and the run records its outcome), `TestTick_MaxRunInterrupts`, `TestTick_TurnStatusInterruptedMapsToInterrupted`, `TestTick_StickyTargetDeletedRecreates` (`target_recreated` true), `TestTick_ExplicitRefMissingFails`, `TestReconcile_ClaimedNoSessionAdoptsLookupCreated`, `TestReconcile_DeadDaemonReadsSavedHistory` (saved turn completed → `succeeded`, not `interrupted`), `TestReconcile_NoDoubleFire`, `TestRunNow_RefusedWhileActiveRun`, `TestRunNow_WhileSlotDueLeavesLastSlot`, `TestTick_NewJobAnchorsAtMaxCreatedAtMtime` (a job with no state entry created at 09:00 never claims an 08:00 slot; a file with no `created_at` anchors at mtime), `TestTick_StateFileDeletedReloadsOneCatchUp`, `TestFailStreak_PausesAtFiveAndSendsOneRepair` (idle creator: one repair sent; mid-turn creator: nothing sent and `repair_error` recorded — a repair is never queued, spec §10), `TestResume_ClearsPauseAndRebases`, `TestHandEditWhileRunning_PreservesActiveRun` (definition reload keeps the live run).
- [ ] **Step 2:** `go test ./internal/schedule -count=1` → FAIL.
- [ ] **Step 3: Implement** the §8 three-step tick order (settle the running run, then retry claimed/pending, then decide the occurrence — no branch may starve another, including a `* * * * *` job with a 45-minute run) and the §14 rules; the repair prompt carries job id, cron, cwd, last error with the error marked untrusted and is never queued; the store mutex is released around every Adapter call.
- [ ] **Step 4:** → PASS; `go test ./internal/schedule -count=1 -race` clean.
- [ ] **Step 5: Commit** `feat(schedule): dispatch loop, pending retry, reconciliation, repair`.

### Task 5: Service CRUD, set_enabled patcher, run_now

**Files:**
- Create: `internal/schedule/service.go`, `internal/schedule/enabled.go`
- Test: `internal/schedule/service_test.go`

**Interfaces:**
- Consumes: Tasks 1–4, including `Loop.RunNow` and `Loop.Cancel` for the run-now and delete semantics.
- Produces: `type Service struct` with `List(ctx) ([]JobView, error)`, `Get(ctx, id) (JobView, error)`, `Create(ctx, JobInput) (CreateResult, error)`, `Update(ctx, id, JobInput) error`, `Delete(ctx, id) error`, `RunNow(ctx, id) (Run, error)`, `SetEnabled(ctx, id, bool) error`, `Runs(ctx, id, limit, offset) ([]Run, error)`. `JobView` includes the content hash and next three occurrences. `CreateResult` says created or updated (`declaration_key` upsert preserving `enabled` and `fail_streak`, spec §11).
- Produces: `SetEnabledFile(path string, enabled bool) error` — a lexical patcher that rewrites the
  root `enabled` value when a line exists, and inserts a root `enabled = false` when disabling a file
  that omits the key; every other byte, including comments, is preserved (spec §17).
- `Service.Delete` delegates cancellation to `Loop.Cancel` and waits for an in-progress dispatch to
  settle before returning (spec §11).

- [ ] **Step 1: Failing tests:** `TestCreate_MintsJobIDAndWritesFile` (stem matches `sch_` regex, `created_by = user`... use the caller identity the transport passes), `TestCreate_DeclarationKeyUpserts` (second create updates, preserves enabled/streak, result says updated), `TestUpdate_ReplacesWholeJob_ValidationShared` (invalid cron rejected by the same `validate`), `TestDelete_InterruptsRunningOnly` (pending → cancelled without an Adapter interrupt call; running → interrupt called), `TestSetEnabled_OnlyTouchesEnabledLine` (hand-written file with comments: every byte outside the `enabled` value unchanged), `TestSetEnabled_InsertsKeyWhenAbsent` (a valid file omitting `enabled` can be disabled, and reloading the file keeps the job disabled), `TestSetEnabled_ClearsStreakPauseWhenEnabling`, `TestList_IncludesNextThreeOccurrences`, `TestCreate_CreatesAtNineNeverBackfills` (job created 09:00 does not claim an 08:00 slot — via the loop's next tick assertion or `last_slot` init).
- [ ] **Step 2:** → FAIL. **Step 3: Implement.** **Step 4:** → PASS. **Step 5: Commit** `feat(schedule): service with upsert, lexical enabled patch, delete semantics`.

### Task 6: AppWire request types and the session-tools arm

The five hub methods and their codegen land in Task 7 with their route registrations, catalog
entries, and proxy decisions, in one commit — `make lint-generated` diffs generated files against
HEAD, so it cannot pass before the commit exists, and the catalog refuses a method with no route
(`cmd/evener-hub/appwire_catalog_test.go:21-35`).

**Files:**
- Create: `appwire/types_schedule.go` (request/response types only; no `MethodEvenerHubSchedule*` constants yet)
- Modify: `appwire/session_tools.go:84-102,118-130` (add the `Schedule *ScheduleRequest` arm to the struct, the presence list, and `Validate`)
- Test: `appwire/session_tools_validate_test.go` (extend the existing table if one exists; otherwise new)

**Interfaces:**
- Produces: `ScheduleRequest{Action, ID, Job, Limit, Offset}` with actions `list,get,create,update,delete,run_now,runs` (spec §12), plus the response types that mirror `Service`'s methods, for Task 7's routes and Task 8's tool.

- [ ] **Step 1: Failing test:** `SessionOperationRequest` with only `Schedule` set passes `Validate`, and a request with `Schedule` plus any other arm fails (extend the existing one-operation test).
- [ ] **Step 2:** → FAIL. **Step 3: Implement** the types and the arm; no `MethodEvenerHubSchedule*` constants. The arm's field changes `SessionOperationRequest`, which the generated protocol already exposes (`appwire/protocol.go:169`, `appwire-client/typescript/types.gen.ts:4656`), so run `make generate` and stage the regenerated files with this task.
- [ ] **Step 4:** `go test ./appwire -count=1` → PASS; `go build ./cmd/evener-hub` → clean; after committing, `make lint-generated` → clean against the commit.
- [ ] **Step 5: Commit** the types, the arm, and the regenerated struct output as `feat(appwire): schedule request types and the session-tools arm`.

### Task 7: Hub adapter, routes, boot wiring, arm dispatch

**Files:**
- Create: `cmd/evener-hub/schedule_adapter.go`, `cmd/evener-hub/schedule_routes.go`, `cmd/evener-hub/schedule_wiring.go`
- Modify: `cmd/evener-hub/app_rpc.go` (register the five routes beside the other hub endpoints, ~line 1537 pattern), `cmd/evener-hub/session_tools.go` (dispatch the `Schedule` arm inside `sessionOperations.Invoke`, ~line 467 pattern), `cmd/evener-hub/main.go` or the hub start path (start/stop the loop goroutine)
- Modify: `appwire/protocol.go` (the five `MethodEvenerHubSchedule*` constants, `ScopeHub`), the method catalog with an explicit proxy decision per method (`cmd/evener-hub/app_host_admin_test.go:493-644`, `cmd/evener-hub/appwire_catalog_test.go:21-35`), and the generated outputs from `make generate` (`appwire-client/typescript/types.gen.ts`, `ios/Packages/EvenerKit/.../Generated`, `docs/appwire-protocol.md`)
- Test: `cmd/evener-hub/schedule_adapter_test.go`, `cmd/evener-hub/schedule_rpc_test.go`

**Interfaces:**
- Consumes: `internal/schedule` (Tasks 1–5), `appwire` (Task 6).
- Produces: an `Adapter` implementation over the hub's real paths: create via the hub's start function with `NonInteractive: true` and `LaunchOverrides` only when the job sets `sandbox` (spec §9); `StartTurn` via `sessionOperations.Start` after `ReadThread` supplies `ExpectedInstanceID`; busy detection reading `Thread.Evener` for a pending question, awaiting answer, or escalation; `PollTurn` mapping `TurnStatus*` to run statuses and reading the run's recorded session id, not the ref alone (spec §9: `thread/clear` replaces the session under the ref); `Interrupt` via `TurnInterruptParams` with `ExpectedInstanceID`; `LookupCreated` via `CreationStore.LookupExisting`; the repair path with `ManagerProof = nil`.

- [ ] **Step 1: Failing tests** (scripted provider, real store dir): `TestAdapter_CreateSendsInputOnce`, `TestAdapter_StartTurnRequiresInstanceID` (a nil/empty instance is never sent), `TestAdapter_TargetPendingQuestionIsBusy`, `TestAdapter_StaleInstanceRetriesReadOnce`, `TestRoutes_ListRunsSetEnabledRunNowDelete` (each RPC reflects the files and state), `TestArm_DispatchesToService`, `TestLoop_WiredAtBootAndStoppedAtShutdown` (hub start/stop leaves no goroutine), `TestRPC_StoreNotHeldAcrossSpawn` (a slow create does not block a concurrent `list`; use the scripted provider's delay).
- [ ] **Step 2:** → FAIL. **Step 3: Implement**; keep the adapter thin — policy stays in `internal/schedule`.
- [ ] **Step 4:** `go test ./cmd/evener-hub -run 'Schedule|Adapter' -count=1` → PASS; `go vet ./cmd/evener-hub` clean.
- [ ] **Step 5: Commit** the routes, catalog, proxy decisions, and generated files together as `feat(hub): scheduled-jobs adapter, routes, methods, boot wiring`; then run `make lint-generated` against that commit and confirm a clean diff. `lint-generated` compares generated files with HEAD, so it can only run after the commit lands.

### Task 8: Manager `schedule` tool

**Files:**
- Create: `agent/session_tools_schedule.go`
- Modify: `agent/session_tools_hub.go:170-200` (add `schedule` to the Manager-only sets and the hub-ordinary snapshot list)
- Test: `agent/session_tools_schedule_test.go`

**Interfaces:**
- Consumes: the `Schedule` arm (Task 6) reached through the session-tools client, exactly as `createHubDelegate` reaches `Create`/`Start`.
- Produces: `DefSchedule()` — one tool, action enum `list,get,create,update,delete,run_now,runs`, flat `job` object per spec §12, `additionalProperties: false` at every object level, registered with `Strict: &false`.

- [ ] **Step 1: Failing tests:** `TestDefSchedule_SchemaStrict` (walk the definition like `agent/internal/tool/definitions_test.go:70-72` and pin `Strict: false` like `agent/session_tools_hub_provider_schema_test.go:93-95`), `TestScheduleTool_ManagerOnly` (ordinary session: absent; Manager session: present — extend the existing gating test table), `TestScheduleTool_HandlerReachesArm` (a stub hub client records the `SessionOperationRequest` arm; assert one arm per call and the mutation id minted fresh per call).
- [ ] **Step 2:** → FAIL. **Step 3: Implement.** **Step 4:** `go test ./agent -run 'DefSchedule|ScheduleTool' -count=1` → PASS; the provider-schema manager list test updated in the same commit.
- [ ] **Step 5: Commit** `feat(agent): Manager schedule tool`.

### Task 9: Doctor subcommand

**Files:**
- Create: `internal/schedule/doctor.go`, `agent/doctor/schedules.go`
- Modify: `cmd/evener-doctor/main.go` (add `case "schedules"` beside the other subcommands), `cmd/evener-doctor/main_test.go`
- Test: `agent/doctor/schedules_test.go`

**Interfaces:**
- Consumes: `internal/schedule` (Tasks 1–5), `agent/doctor`'s existing locate/state-dir plumbing (`agent/doctor/locate.go:36-50`). Existence and setting comparisons apply only to targets resolving in local state; a target on another host reports as not checkable offline (spec §13).
- Produces: `Doctor(ctx, DoctorInput) ([]Finding, error)` — every condition in spec §13, each finding machine-checkable (job id, condition, detail), rendered by `agent/doctor/schedules.go` like the existing subcommands.

- [ ] **Step 1: Failing tests:** `TestDoctor_ReportsEverySpecCondition` (build one real directory per §13 bullet; assert one finding each, no copy matching), `TestDoctor_ReadOnlyNeverWrites` (directory bytes unchanged after a run).
- [ ] **Step 2:** → FAIL. **Step 3: Implement.** **Step 4:** `go test ./agent/doctor ./cmd/evener-doctor -run Schedule -count=1` → PASS.
- [ ] **Step 5: Commit** `feat(doctor): evener doctor schedules`.

### Task 10: Integration, gates, PR

**Files:**
- Create: `cmd/evener-hub/schedule_integration_test.go`
- No production edits expected; findings go back to the owning task's files.

**Interfaces:** Consumes everything above.

- [ ] **Step 1: Write the end-to-end test** with the scripted provider and a real hub state dir: a sticky job created by the service fires on a fake clock, the target session is created with the prompt as turn 1, a second fire starts a turn in the same session, a mid-turn third fire records `skipped`, and the state file shows the bounded `runs`.
- [ ] **Step 2:** Run it; fix in the owning file it indicts, not in the test.
- [ ] **Step 3: Gates, one at a time from the repo root:** `make lint`, `make vet`, `make test`. Fix failures at the root cause; report ambient failures separately.
- [ ] **Step 4: Self-review the whole diff** against the spec's §15 test table: every row is covered by some test in the branch, or the row is reported.
- [ ] **Step 5: Commit** the integration test; push and open the PR with the spec's §17 1a summary as the description.
