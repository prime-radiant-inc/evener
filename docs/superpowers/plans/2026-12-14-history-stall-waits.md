# History stall waits implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Tell a shared subscription wait from local recovery in one stall warning.

**Architecture:** Record the requested address and current phase start on the existing slot. Aggregate only when the dispatcher logs a stalled acquire.

**Tech Stack:** Go 1.27.4, `testing/synctest`, in-process AppWire.

**Spec:** [Locate stalled history reads](../specs/2026-12-14-history-stall-waits-design.md)

## Global Constraints

- Keep the 16-slot limit, the wait for the next slot, and request ordering unchanged.
- Warn once after a slot wait reaches 30 seconds. No request IDs, session refs or message content in logs.
- No extra timers, per-read logging, profiling or live deployment.

## Review Focus

- Slot age can exceed time in the current phase.
- Several reads of one session can wait behind one subscription.
- The same thread ID on two sources names two targets.
- A failed lookup can wait for the roster or enter saved fallback without a relay owner.
- Release and cancellation must clear all observations without logging private inputs.

---

### Task 1: Identify the current waits

**Interfaces:** Keep `MarkSlowRead(ctx context.Context, phase string, owner appwire.Ref)` and `(*Connection).inflightSlowReads() string`. Add `MarkSlowReadTarget(ctx context.Context, target string)` in `internal/appserver/dispatch.go`.

- [ ] In `internal/appserver/websocket_worker_cap_test.go`, use fake time for `TestSlowReadPhaseAge`: admit two reads at 0s, enter `relay` at 5s and 6s, sample at 7s. Assert `oldest_ms == 7000`, `relay == 2`, `relay_max_ms == 2000`, `targets == 0` without a known address. Retain the privacy, drain, cancellation and one-shot controls.
- [ ] In `cmd/evener-hub/app_relay_read_progress_test.go`, reuse the in-process setup for `TestHubSlowReadWaits`. Block eight reads on each of two `scriptedRelaySource` instances sharing a thread ID before sending a 17th read for another target. Assert `targets == 2`, `subscribe == 2`, `relay_ready == 14`, `owners == 0`. Reject private input sentinels.
- [ ] In that test, hold local recovery at `hubRosterRefresh` and `afterSavedSubscriptionCapture` in separate cases. Check `roster == 16` or `fallback == 16` respectively, `targets == 1`, `owners == 0`, and the active phase's maximum age. Assert numeric fields only, never log prose.
- [ ] Run `go test -count=1 -run SlowRead ./internal/appserver ./cmd/evener-hub ./cmd/evener-hub/internal/appsource`. Confirm the absent timing, target and wait fields fail before production edits.
- [ ] In `dispatch.go`, initialize `phaseSince` at admission. Update it only on a phase change under `slowReadMu`. Use one clock reading and `formatTally` for `<phase>_max_ms` at the warning. Count distinct nonempty `targets` separately from `owners`.
- [ ] In `cmd/evener-hub/session_tools.go`, record `normalizedAdmissionRef(params)` in `sessionOperations.Read` and bracket read-side roster refreshes. Mark fallback in `cmd/evener-hub/app_threadread.go` before lookup, retaining `saved` for projection. In `cmd/evener-hub/app_relay_start.go`, mark the `existing.ready` wait and `source.SubscribeThread` call on the request context. Leave each phase promptly on success or error.
- [ ] Update [Stalled reads](../../evener-hub-web-routing.md#stalled-reads) with the fields and their limits. Repeat the test command above, then with `-race`; require all three packages to pass. Check the staged diff, retire this plan and commit the tested changes.
