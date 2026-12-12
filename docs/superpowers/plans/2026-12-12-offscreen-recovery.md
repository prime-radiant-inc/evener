# Offscreen History Recovery Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Pace offscreen canonical history recovery through the existing two-read scheduler without delaying visible reads, send authority, subscriptions, or explicit retry.

**Architecture:** Keep hydration intent as the authority signal and add a separate `paced` scheduling signal. Recovery fan-outs pace refs with no foreground hold; the scheduler's existing foreground ordering and two-slot cap do the rest. A per-ref `waitingRefs` answer from the outbox scan gives display-only pins background intent so they hydrate behind live work. Watched reads stay independent and immediate.

**Tech Stack:** TypeScript, Zustand, Vitest, IndexedDB.

**Spec:** [Offscreen history recovery on browser ready and reconnect](../specs/2026-12-12-offscreen-recovery-design.md)

## Global Constraints

- Do not change hub dispatch, queue limits, or timeouts.
- Production budget is 150 lines. No new persistence, wire fields, timers, cache format, or scheduler design.
- A ref with `foregroundHolds(ref) > 0` reads immediately. Explicit retry stays immediate.
- Watched reads stay independent and immediate; never join them into the canonical scheduler key.
- Run only focused tests locally. No broad gate or typecheck while the host is loaded.

## Review Focus

- A ready or reconnect fan-out over many offscreen pinned refs never exceeds two canonical reads in flight, and every ref still hydrates.
- A visible pane's read issues while both recovery slots are occupied.
- A paced pinned read still reconciles and arms dispatch, so its queued send leaves after the read settles.
- A ref whose only rows are canceled or superseded does not lead recovery, but still hydrates, subscribes, displays, and retries.
- A ref that is both canonical and watched keeps two distinct reads with their own `includeTurns` and publication rules.

---

### Task 1: Pace offscreen canonical recovery, keep authority

**Files:**
- Modify: `cmd/evener-hub/frontend/src/stores/threads.ts:7400-7439` (`TrackedRefreshOptions`, `refreshTrackedThread`)
- Modify: `cmd/evener-hub/frontend/src/stores/transcriptResidency.ts:20-46,126-152,191-218` (run callback carries the task's current intent)
- Modify: `cmd/evener-hub/frontend/src/stores/threads.ts:2212-2308,7585-7709` (recovery fan-outs)
- Test: `cmd/evener-hub/frontend/src/stores/threads.backgroundScheduling.test.ts`

**Interfaces:**
- Consumes: `transcriptResidency().scheduleHydration(ref, intent, run, demand)` already orders foreground tasks first and caps `networkHydrations` at two.
- Produces: `TrackedRefreshOptions.paced?: boolean` and `handleReady` option `paced?: boolean`. A missing value means `intent === "background"`; true schedules even a foreground-intent read. The scheduler run callback becomes `(signal, intent)` and receives the task's current intent.

- [ ] **Step 1: Write the failing test**

Add `test("ready recovery paces offscreen canonical reads while visible and watched reads stay independent")` to `threads.backgroundScheduling.test.ts`. Seed `turn/queue` outbox rows for `ref_a`, `ref_b`, and `ref_c`, then use the file's fake-client pattern (`connectFakeClient`, `flushIndexedDBUntil`). Add a local `deferThreadReads(fake)` helper that records `{ ref, includeTurns, settled, resolve }` for each `thread/read`, and an `answerNext()` helper that flushes until an unsettled read exists, marks it settled, and resolves it with `readResponse(ref)`. Assert:

```ts
fake.on("turn/queue", (params) => ({ receipt: mutationReceipt(params.clientMutationId) }));
fake.emitReady();
await flushIndexedDBUntil(() => reads.length >= 2);
expect(reads).toHaveLength(2);
expect(reads.map((read) => read.ref)).toEqual(["ref_a", "ref_b"]);

const visible = threadsStore.getState().ensureThread("ref_visible");
await flushIndexedDBUntil(() => reads.some((read) => read.ref === "ref_visible"));
const watched = threadsStore.getState().watchThread("ref_a", { includeTurns: false });
await flushIndexedDBUntil(() => reads.some((read) => read.ref === "ref_a" && !read.includeTurns));

await answerNext();
await answerNext();
await answerNext();
await answerNext((read) => read.ref === "ref_visible");
await answerNext((read) => read.ref === "ref_a" && !read.includeTurns);
await flushIndexedDBUntil(() => fake.calls.filter((call) => call.method === "turn/queue").length >= 3);
await Promise.all([visible, watched]);
expect([...threadsStore.getState().threads.keys()]).toEqual(
  expect.arrayContaining(["ref_a", "ref_b", "ref_c", "ref_visible"]),
);
expect(threadsStore.getState().watchedThreads.has("ref_a")).toBe(true);
```

- [ ] **Step 2: Run it and confirm the regression**

Run: `cd cmd/evener-hub/frontend && ./node_modules/.bin/vitest run src/stores/threads.backgroundScheduling.test.ts -t "ready recovery paces" --maxWorkers=2`

Expected on today's base: FAIL because the discovery fan-out issues three canonical reads before the first two settle.

- [ ] **Step 3: Add the scheduling signal and pass it through recovery**

In `TrackedRefreshOptions` add `paced?: boolean`. In `refreshTrackedThread`, keep `intent` unchanged for publication and authority, and branch only on scheduling:

```ts
const intent = options.intent ?? "foreground";
const paced = options.paced ?? intent === "background";
if (!paced) return refreshTrackedThreadNow(client, epoch, ref, targetedResync, options);
```

In `handleReady`, pass `paced: foregroundHolds(ref) === 0` for the full-set fan-out and for the recursive discovered-ref calls. In `handleDiscoveredMutations`, pass `paced: foregroundHolds(targetRef) === 0` to its targeted calls, including `hydrateDiscoveryRefForWork`; leave `refreshUncertainMutationAuthority` immediate because it resolves a send. Do not change `:7516`; a paced foreground read still reaches it and arms dispatch.

In `transcriptResidency.ts`, change the run callback to `(signal, intent)` and call it with `task.intent` from `startHydration`. Update the default `port.hydrate` run to use that current intent too. In `refreshTrackedThread`, pass the callback's intent into `refreshTrackedThreadNow` instead of the intent captured when the task was queued, so a background task promoted by a pinned recovery read keeps foreground authority.

- [ ] **Step 4: Run it again**

Run: `cd cmd/evener-hub/frontend && ./node_modules/.bin/vitest run src/stores/threads.backgroundScheduling.test.ts -t "ready recovery paces" --maxWorkers=2`

Expected: PASS with two canonical reads before either settles, the visible and watched reads issued while they are pending, and `turn/queue` sent for all three pinned refs.

- [ ] **Step 5: Run the existing regressions**

Run: `cd cmd/evener-hub/frontend && ./node_modules/.bin/vitest run src/stores/threads.backgroundScheduling.test.ts src/stores/transcriptResidency.test.ts src/stores/threads.test.ts -t "ready recovery paces|actual client read occupancy|limits background hydration to two slots|queued foreground hydration wins|hydrates a pinned outbox ref|onReady refire|replays an accepted pinned copy" --maxWorkers=2`

Expected: PASS. These are the closest existing regressions: the two-slot cap test, the scheduler ordering tests, the ready fan-out test, and the pinned hydration/replay tests.

- [ ] **Step 6: Commit**

```sh
git add cmd/evener-hub/frontend/src/stores/threads.ts cmd/evener-hub/frontend/src/stores/transcriptResidency.ts cmd/evener-hub/frontend/src/stores/threads.backgroundScheduling.test.ts
git commit -m "web: pace offscreen canonical hydration recovery"
```

### Task 2: Hydrate display-only pins behind live recovery

**Files:**
- Modify: `appwire-client/typescript/state/mutation/outbox.ts:61-64,253-257,557-575`
- Modify: `cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.ts:890-916`
- Modify: `cmd/evener-hub/frontend/src/stores/threads.ts:863-865,2212-2308,2458-2505,7585-7709`
- Test: `cmd/evener-hub/frontend/src/stores/threads.backgroundScheduling.test.ts`

**Interfaces:**
- Produces: optional `MutationTargetScan.waitingRefs?: readonly string[]`; `onDiscover(..., waitingRefs?: readonly string[])`; `hydrationIntentFor(ref, displayOnlyPin = false)`.
- Consumes: `hasUndeliveredMutation(ref)` and the existing reconciliation maps to keep a pin foreground when in-memory work is absent from the storage scan.

- [ ] **Step 1: Write the failing test**

Add `test("a display-only canceled pin hydrates behind live recovery without arming dispatch")` to the same file. Seed a `turn/queue` row for `ref_a` and `await storage.cancelUnattempted("ref_a")`; seed waiting rows for `ref_b` and `ref_c`. Then:

```ts
await flushIndexedDBUntil(() => reads.length >= 2);
expect(reads.map((read) => read.ref)).toEqual(["ref_b", "ref_c"]);
// Answer ref_b and ref_c, flush until ref_a starts, answer ref_a,
// then flush until threadsStore.getState().threads.has("ref_a").
expect(fake.calls.some((call) => call.method === "turn/queue" && call.params.ref === "ref_a")).toBe(false);
expect(await retryBlockedMutation(canceled.clientMutationId)).toBe(true);
await flushIndexedDBUntil(() =>
  fake.calls.some((call) => call.method === "turn/queue" && call.params.ref === "ref_a"),
);
```

- [ ] **Step 2: Run it and confirm the regression**

Run: `cd cmd/evener-hub/frontend && ./node_modules/.bin/vitest run src/stores/threads.backgroundScheduling.test.ts -t "display-only canceled pin" --maxWorkers=2`

Expected on Task 1's base: FAIL because the canceled ref is still foreground and can lead the queue.

- [ ] **Step 3: Carry the per-ref waiting answer from the scan**

Add optional `waitingRefs: readonly string[]` to `MutationTargetScan`. In `MutationOutboxIndexedDB.scanTargetRefs`, build it from outbox rows whose state is not `canceled` or `superseded`, plus optimistic rows. Leave it undefined in the outbox fallback and in mocks, which means "treat every target ref as waiting". Add an optional fourth `waitingRefs` argument to `onDiscover` and pass `scan.waitingRefs` from `#discover`.

- [ ] **Step 4: Use it in the store**

In `handleReady`, replace `listTargetRefs()` discovery with `scanTargetRefs()` and keep the same target list for pins and replay. Add `waitingRefs?: ReadonlySet<string>` to the `handleReady` options and compute per ref:

```ts
const displayOnlyPin =
  isMutationPinned(ref) &&
  waitingRefs !== undefined &&
  !waitingRefs.has(ref) &&
  !hasInMemoryMutationWork(ref);
```

`hasInMemoryMutationWork` checks `dispatchableMutationRefs`, `pendingMutationReconciliations`, `mutationReconciliationFailures`, `mutationReconciliationStorageBlocked`, and `hasUndeliveredMutation`. Pass `waitingRefs` into the recursive discovered-ref calls and into `handleDiscoveredMutations`. `hydrationIntentFor(ref, displayOnlyPin = false)` returns background only for a display-only pin; a visible hold or a live-work pin stays foreground. Sort the array used for each recovery fan-out so foreground refs are scheduled before display-only refs, before any of them are scheduled, because the scheduler starts a queued task immediately while a slot is free. Do not reorder the replay set.

- [ ] **Step 5: Run the test and the outbox/retry regressions**

Run: `cd cmd/evener-hub/frontend && ./node_modules/.bin/vitest run src/stores/threads.backgroundScheduling.test.ts src/stores/mutationOutbox.test.ts src/stores/mutationOutboxIndexedDB.cancel.test.ts -t "display-only canceled pin|discover|target refs|canceled" --maxWorkers=2`

Expected: PASS. The canceled ref hydrates after the two waiting refs, sends nothing until Retry mints a fresh row, and Retry still reaches `turn/queue`.

- [ ] **Step 6: Commit**

```sh
git add appwire-client/typescript/state/mutation/outbox.ts cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.ts cmd/evener-hub/frontend/src/stores/threads.ts cmd/evener-hub/frontend/src/stores/threads.backgroundScheduling.test.ts
git commit -m "web: hydrate display-only mutation pins behind live work"
```

### Task 3: Verify and hand off

- [ ] **Step 1: Typecheck and format when host load permits**

Run: `cd cmd/evener-hub/frontend && npm run typecheck` and `npm run lint`. Expected: both exit 0.

- [ ] **Step 2: Run the focused behavior set**

Run: `cd cmd/evener-hub/frontend && ./node_modules/.bin/vitest run src/stores/threads.backgroundScheduling.test.ts src/stores/transcriptResidency.test.ts src/stores/mutationOutbox.test.ts src/stores/mutationOutboxIndexedDB.cancel.test.ts src/stores/threads.test.ts -t "ready recovery paces|display-only canceled pin|paced|actual client read occupancy|hydrates a pinned outbox ref|onReady refire|replays an accepted pinned copy" --maxWorkers=2`

Expected: PASS, no skipped failure, no unhandled rejection output.

- [ ] **Step 3: Report**

Report the maximum canonical reads observed before settlement, the exact files changed, and the test output. Do not run a broad gate, a running hub, or a live browser.
