# Delegate watch run lifetime implementation plan

**Goal:** End watches with the observed source run, preserve ordinary updates, and deliver one promised silence notice after any result owed to the same receiver. See the [approved design](../specs/2027-01-01-delegate-watch-run-lifetime-design.md).

**Architecture:** The delegate controller fences current work and owns the durable outcome. The source job journal owns registration, pending cursor and settlement. Use the existing stable attention channel. Reconcile a partial handoff from those records; do not add another journal, timer policy, sweep, or watch state.

**Tech stack:** Go, jobstore and delegatestore JSONL journals, existing controller reservations and stable receiver attention. Use public watch and controller fixtures on temporary storage.

## Global constraints

- Base e7986da29d30: `TestDelegateWatch_RunFinishEndsSilentRegistration` fails at `agent/delegate_watch_run_test.go:27`: a public registration is still active after one ordinary result plan. `agent/delegate_tree_finish.go:513-530` releases that lease and schedules delivery without ending its watches. `agent/jobs.go:1115` later treats every surviving registration as lost; `agent/delegate_tree_watch.go:315` rejects the old generation after advancement.
- Keep exact source journal, run, receiver, registration, delivery ID and update sequence. No retrospective notices, no generic cancellation, no new public API. No changes to unrelated watches or ACP drivers, no real sessions, no rollout.
- Read the product guide and subsystem map, testing rules, and the spec. Work test first, deterministic fixtures, no mocks of agent internals or assertions on copy. Verify normal and race behavior before submission. Run Go with the private review cache, at most two build workers per writer. Review the staged diff and commit only the assigned slice, with the session's provenance.
- Review risks: (1) stop vs admission, (2) last frame vs finish, (3) busy receiver vs ack, (4) partial append vs replay, (5) false retirement or a stranded cold source. Estimate about 800 production lines across existing producers, delivery, journal and controller, plus focused tests.

### Task 1: Registration metadata and exact cursor evidence

**Files:** `agent/internal/jobstore/{event,record,fold,store}.go`, its fold helpers and tests, `agent/watch_registry.go` and a focused agent test.

- [ ] Red: extend real journal tests for pending, delivered, ignored, settled, dropped, evicted, aliases, zero and a different registration. Show a bound registration lacks its promise. Check equal reinstall and unbound registrations.
- [ ] Add optional `NotifyOnRunEnd` to WatchEvent and WatchRecord outside the hashed config, set only on new stable run-bound registrations. Extend watchSendFold.apply. Expose `WatchSendRecord.RunEnd(w *WatchRecord) (silent, issued bool, high uint64)` for batch and live reads. Only exact ordinary delivered or pending prevents silence. Notice issuance survives settlement. Compute high from existing pending and settled cursors for ID and generation. Preserve snapshot ownership.
- [ ] Green: `go test -p 2 ./agent/internal/jobstore` and the focused agent test. Check no config hash change. Commit the journal slice.

### Task 2: Fence mutations and matching producers through finish

**Files:** `agent/watch_config.go`, `agent/watch_clear.go`, `agent/watch_fire.go`, relevant producer callers, `agent/delegate_tree_finish.go` (finish entry points only), new `agent/delegate_watch_admission.go`, and targeted tests. Add fields to `delegate_tree_controller.go` if necessary.

- [ ] Red: pause between lookup and install, in a replacement/clear, and after final matching but before persistence. Finish must reject a loser and wait for an admitted producer. Cover stop and stale or failed finish.
- [ ] Fence exact bound installs, idempotent replacement, clear including detached and durable fallback, and match selection through persistence under controller authority. Reuse stop accounting. Seal and drain before finishing without waiting under locks or on receiver consumption. Leave `generationFinishedPlansLocked` to Task 4. Failed/suppressed finishes must not close an open run. Preserve unbound behavior and no new public interface.
- [ ] Green: `go test -p 2 ./agent -run 'DelegateWatch|WatchClear|WatchReplace'` excluding the separate unintegrated end-to-end case. Commit the admission slice.

### Task 3: Publish only exact eligible pending heads

**Files:** `agent/delegate_tree_watch.go`, `agent/internal/supervision/watch/{tree,recovery}.go`, `agent/watch_send_rail.go` (delivery section only), new focused delivery helpers and tests.

- [ ] Red: release a receipt and advance the run with an ordinary head still pending. Check original receiver, exact cursor and identity, stale notice with and without matching durable attention, and busy same-receiver predecessor vs an unrelated result, live and bootstrap.
- [ ] Separate existing-delivery authority from enqueue. Fence both endpoints, check current durable head under receipt even if cached, and defer publication of an end notice behind its own pending ordinary packet without holding a receipt. Use controller aggregate, including for early bootstrap. Verify historical runtime_lost clear, historical registration, EndNotice and advancement before diagnostic drop; preserve and repair matching durable attention. No inference from prose. Task 4 owns wakeups and calling repair. Provide a blocked-by-result predicate usable from the drain if necessary. Keep existing tree receipts for unbound watches.
- [ ] Green: `go test -p 2 ./agent/internal/supervision/watch` and focused `go test -p 2 ./agent -run 'DelegateWatch|StableWatch'`. Commit the delivery slice.

### Task 4: End exact registrations and own the remaining work

**Files:** `agent/delegate_tree_finish.go` (generation release), `agent/delegate_tree_start.go`, `agent/delegate_tree_intents.go`, `agent/delegate_delivery.go`, `agent/delegate_bootstrap.go`, `agent/jobs.go`, `agent/watch_send_rail.go` (persistence, detach and close), `agent/delegate_watch_run*.go`, controller lifecycle and retirement as needed.

- [ ] Red: reproduce on the public fixture. Add cases for normal and pending deliveries, failed append, unpromised history, packetless finish and bootstrap, no-action, runtime loss and start failure. Exercise replay cuts twice.
- [ ] Capture lease and owner before release. Keep ownership across unlocked cleanup through durable handoff. Under the persistence lock read Task 1 evidence, reserve only promised silent sends, persist above high, verify, then clear exactly one registration. Preserve detached deliveries across replacement, release and later clear. Use the same reconciliation for cold sources and retry without replaying the result. Exclude bound watches from generic restart loss. Apply Task 3's publication checks; wake on packet disposition and handoff. Reconcile registration-only journals after outcome reconciliation and before later admission. Drain after ordinary replay. Never replay shared bootstrap in children.
- [ ] Green: `go test -p 2 ./agent -run 'DelegateWatch|StableWatch|RetirementAfterWatched|FinishNoAction|RestartEndsWatches'`. Commit integrated handoff and recovery in coherent slices.

### Task 5: Respect receiver stop and preserve source-only obligations

**Files:** `agent/delegate_tree_stop.go`, `agent/delegate_tree_restore.go`, `agent/delegate_watch_stop*.go`, relevant stop driver and tests.

- [ ] Red: hold active receipts and stop source alone, receiver alone and a whole subtree. Confirm no wake after discard and no blocking on consumption. Include interrupted stop and old source journal.
- [ ] Use existing fence and stop cleanup plan. Under the fence after admitted work drains, discard receiver-covered bound heads and clear its registrations. Source-only obligations survive stop and use Task 4's exact finish handoff after durable completion. Keep successor admission behind handoff. Coordinate field ownership with Task 2. No new stop policy for unbound watches.
- [ ] Green: `go test -p 2 ./agent -run 'DelegateWatch|Stop.*Watch|Watch.*Stop'`. Commit stop lifecycle and integration checks.

### Task 6: Prove the contract, update owning guides, review and submit

**Files:** targeted agent and ACP tests, `docs/internals/job-control.md`, `docs/product/subsystems.md` and owning lifecycle guides.

- [ ] Exercise all eight design proof groups against the integrated branch, including twelve historical registrations, seven prior deliveries and five silent, exact packet and attention order, suppressed and nested source, unbound root, active retirement, ACP negative control. Run affected packages and targeted race tests with no skips hidden.
- [ ] Document the two states, single-run ownership, end reasons, packet and notice order, historical recovery and stop. Retire this plan when complete. Run `make docs-check`, scoped vet, independent adversarial review and simplify, `make lint` before push. Inspect staged files and commit.
- [ ] Read repository shepherding rules. Push the reviewed branch, open a ready pull request, check per-commit and combined reviews, use the standard settle detector and ordinary merge queue, verify upstream contents. No deployment.
