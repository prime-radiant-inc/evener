# Split the browser threads store by responsibility

Keep `cmd/evener-hub/frontend/src/stores/threads.ts` as the public module and sole place that assembles the store. Move private code into five sibling modules. Opening, reading, displaying, sending to and reconnecting a conversation must produce the same results in the same order.

This is a move only. Keep every import path, signature, action, notification, request, storage key, transaction, fallback, retry and visible state transition. No AppWire, schema, dependency, UX, widget or behavior changes. No edits to consumers or other stores. If the split exposes a bug, separate its reproduction and fix from this work.

## Evidence and inventory

All lines below refer to `89b7482d48`, the requested baseline. `origin/main` had advanced to `1795987544` at inspection; both the store and the flow guide differ there. Before applying this design to a newer tree, recheck the symbols, side effects, tests and contract against that tree. Never replace newer code with a copy from this baseline.

The [browser data flows](../../product/browser-data-flows.md) distinguish ownership (lines 131–172), history and display (173–264), and sending and recovery (265–317). Resync crosses all three: it restores ownership on the wire, reads fresh state and only then resumes eligible work. The boundaries below follow those lifetimes rather than consecutive blocks of text.

`threads.ts` has 10,140 lines, 273 top-level function declarations including overloads, and 35 store methods. `rg -n '^export ' threads.ts` finds 68 lines: **66 distinct names** (8 types, 2 constants, 56 functions). `useThreadsStore` has two overload signatures and one implementation at 9902–9904. The following is the public checklist, grouped by the behavior it exposes. All names stay in `threads.ts`, including test hooks and the existing `InputAttachment` type re-export.

| Concern | Named exports at the baseline |
| --- | --- |
| Claims and residency (597, 802–841, 9750–9788) | `BackgroundThreadLease`, `previewCachedThread`, `releaseCachedThreadPreview`, `acquireBackgroundThread`, `settleBackgroundTranscriptsForTests`, `settleEntryTranscriptForTests`, `backgroundTranscriptSnapshotForTests` |
| Hydration (1449, 5903, 9780–9784) | `installHydrationRetrySchedulerForTests`, `observePendingHydrationRetirementsForTests`, `pendingThreadHydrationUpdatesForTests`, `pendingThreadHydrationBaseModelsForTests` |
| Publication and cache (1247, 9613–9724, 9951) | `putThreadModel`, `markCacheSessionsDeleted`, `clearCachedSessions`, `countCachedSessions`, `subscribeCacheWrites`, `useOutlineHydrator` |
| Send and admission (253–290, 5024–5160, 5638–5645) | `InputAttachment`, `ComposerMutationRoute`, `PromoteDisplayInput`, `DirectSendAdmission`, `subscribeDirectSendAdmission`, `installResumeOnlyProjection`, `setPendingProjectionLoaded`, `hasBlockedUnknown`, `hasQueuedNonSend`, `resumeOnlyModel`, `sendResumesModel`, `sendDrivenModel`, `resumeOnlyDispatchable` |
| Outbox, Stop and dispatch (1471–1492, 2237–2252, 2587–2836, 3990, 5916, 8141) | `installBackpressureRetrySchedulerForTests`, `installResumeRetrySchedulerForTests`, `notifyReadyForMutationDispatch`, `transientRefusalRetryPending`, `MutationPersistenceSnapshot`, `subscribeMutationPersistence`, `readMutationPersistence`, `resumeStopFence`, `resumeStopBaseline`, `setMutationStorageForTests`, `installMutationBroadcastChannelForTests`, `consumedQueueEntriesFor` |
| Retry, edit and recovery (3508–3920) | `retryBlockedBySnapshot`, `retryBlockedForTarget`, `useRetryBlockedForTarget`, `retryBlockedMutation`, `editQueuedMutation`, `removeQueuedMutation`, `installQueuedMutationProjection`, `useEditableQueuedMutationEntries`, `captureRecoveryStopBarrier`, `readRecoveryWithStopEpoch`, `updateRecoveryMutation`, `preserveRecoveryMutation`, `discardRecoveryMutation`, `resendRecoveryMutation` |
| Resync and routing (4000, 6983) | `modelCatalogUpdatedHost`, `changedThreadRefs` |
| Store, controls and presentation (272–302, 8399, 9892–9966) | `ForkFromTurnOptions`, `ThreadsStoreState`, `threadsStore`, `subscribeThreadPresentation`, `useThreadsStore`, `useConversationModel`, `useComposerModel`, `resetThreadsStoreForTests` |

The methods on `threadsStore.getState()` are also public. Keep the action object at `threads.ts:8399–9576` intact: identity, claim/release, watch, refresh, resume, reconnect and paging through `loadOlderTurns` (8916); submission and queue controls from `send` through `cancelQueued` (9031–9292); model, session, task, job and escalation controls through `resolveEscalation` (9293–9576). Do not migrate callers such as `backgroundTranscripts.ts:19` or `useThreadModel.ts:11–15`.

## Choice and dependency direction

1. **Keep the public declarations here and move private functions (recommended).** This preserves one store, its initial action identities, React hooks, test seams and evaluation order. Some long public methods and coordination code stay together. Reducing the file to an arbitrary size is secondary to keeping these contracts local.
2. **Move the public implementations too and re-export them through a named barrel.** This keeps import spellings and could produce a smaller file, but moves evaluation of code that reads the store, wires clients or installs listeners into the import graph. It would require more indirection or a new shared runtime to avoid cycles. That cost buys no additional behavior for this split.

```mermaid
flowchart TD
    callers[Existing consumers] --> root[threads.ts: store, public API and wiring]
    root --> claims[threadsClaims.ts]
    root --> reads[threadsHydration.ts]
    root --> publish[threadsPublication.ts]
    root --> send[threadsSend.ts]
    root --> sync[threadsResync.ts]
```

Arrows show runtime imports, not the order of events. The five peers can import existing lower-level owners, such as `threadOwners.ts:1–5`. No runtime import back to `threads.ts`, directly or through another module. Use `import type` for existing public types. Keep the peers independent: the parent passes a pending object or model by reference and supplies a narrow callback when an operation needs another concern. Follow the direction already used in `entryTranscriptRoutes.ts:1–6`. Read mutable state at the original call site or through a getter at the original time, never through a snapshot taken before an `await`.

Move leaf functions first, then their private callers. Move private state only with all its users and preserve its reset point. Cross-cutting maps, the current client, pending reads, retry schedulers, mutation runtime and listener sets keep their existing single owners. Leave a coordinator in `threads.ts` if moving it would require passing most of the store as arguments. No shared context object, new singleton, dependency registry, extra promise boundary or import-time installation in a peer.

**Initialization is part of the API.** Keep `connectionStore.subscribe` (8253), store creation (8399), entry route installation (9578), cache channel attachment (9605), presentation subscription (9883) and outline hook installation (10140) in their current order. Retain the immediate store and batched presentation paths, including the delta window. `resetThreadsStoreForTests` (9966–10075) still invalidates prior work, releases resources, replaces from the original initial state and restores hooks. `threads.moduleLoad.test.ts:24` checks the fresh-import channel behavior.

## Slices, ownership and invariants

Each numbered section is a separate, independently checkable move. Line ranges identify related code, **not** cut-and-paste boundaries. The example function names below identify the private groups; retain public entry points and mixed coordinators as described above.

### 1. `threadsClaims.ts`: who still needs a ref?

Move the ownership and preview predicates, history holds and retirement helpers (`beginCanonicalThreadClaim` through `endHistoryHold`, 754–885), shared subscription and pin helpers (`syncThreadSubscription` through `unpinMutationRef`, 1842–1879), and cache lease operations (`ensureCacheLease` through `releaseCacheShell`, 6047–6150). Keep counters in `threadOwners.ts`. Leave `ensureThread` (8434), release (8663–8720), watch (8721–8859) and background lease orchestration (9788) in the store.

- Preserve the first-foreground generation transition, pinned-only supersession, and the cold ensure yield. A release during that yield must still prevent stale work. Keep canonical ownership, a pending final release, watches and a cache preview distinct.
- Share one subscription lease for an owned ref on the current client; release the old lease on swap or loss of the last relevant owner. Releasing foreground must respect watches, pins and remaining holders. A richer watch stays upgraded until its current release boundary. Background release remains idempotent and rechecks ownership and sequence after yielding.

### 2. `threadsHydration.ts`: read and fence a snapshot

Move read parameters, held-snapshot selection and retry classification (`threadReadParams`, `heldSnapshotFor`, 4031–4608). Group the read cut and pending bookkeeping (`applyHydrationResponseCut`, `retirePendingHydration`, 5876–5948; `bufferPendingNotification`, 6151–6251). Keep `beginThreadHydration`, `beginWatchedHydration` and `readThreadHydration` in the store. Share the existing tracked and watched pending objects (920–1111); retain their distinct lifetimes. Keep the calls into publication and cache work at their current execution points.

- Preserve warm reads without a disk wait. On cold open, keep the shared 50 ms budget for lookup and validation of the newest 40 outline items. Only a validated range with a matching tail supplies a held snapshot. A late preview may fill an eligible blank display but never authorizes mutations. Preserve retry without a stale held snapshot and the per-ref fallback to full reads when needed.
- Keep abort and additional lease cleanup, failure classification, deletion fencing, byte accounting and exactly-once retirement. A superseded read must not retire its successor. Preserve the response cut: the gated asynchronous `commitOutlineRead` call at 4545–4566 precedes applying the cut. Do not await it, move it to UI publication or reorder notifications across the cut.

### 3. `threadsPublication.ts`: publish the accepted outline

Move held-history merge and pruning helpers (645–748), model index operations around `putThreadModels` (1145–1406) and notification replay (`replayHydrationNotifications`, 6252–6384). The store keeps `publishThreadHydration`, `publishWatchedHydration`, the join with mutation reconciliation (`publishAndReconcileThreadHydration`, 6481), Clear and deletion (9613–9717), and the call that installs outline callbacks (10079–10140).

- Recheck pending identity, owner, client, ready epoch, source generation, invalidation, deletion and applicable display/write suppression before publishing. Keep watched and tracked publication distinct. Preserve boot-generation adoption, ordered replay of eligible post-cut updates and capture of authoritative IDs before pruning. Preserve the invalidated-display repair path.
- A repository commit may trim only what it covers. Retain the visible prefix and live tail, model/index consistency, and separate display and storage fences. Clear must still suppress writes until the same reconciliation point, with the same abort and reseed semantics. Keep display publication separate from permission to dispatch.

### 4. `threadsSend.ts`: admit and enqueue a mutation

Move attachment conversion, composer intent construction and Stop capture (4721–4993), direct eligibility, in-flight tracking, durable writes and direct dispatch (`directSendEligible`, `enqueueDurableMutation`, `dispatchMutationDirectly`, 5193–5784). The store coordinates sending and enqueueing (`sendMutationIntent`, `enqueueMutationIntent`, `enqueueCommittedMutation`, `enqueueMutation`). Keep a single `getMutationRuntime` (2398), existing Stop and recovery operations (2640–3997), projections, and public actions (9031–9292). They must use the same admission and persistence path as before.

- Capture the Stop barrier before asynchronous composition, preserve IDs and attachment references, and retain the atomic `interruptAndCancel` path. Preserve two durable write attempts with the 50 ms retry delay where used. Never split a transaction, add a second dispatcher or move an acknowledgement ahead of persistence.
- Preserve per-target FIFO in the outbox, in-flight and known undelivered guards, pinning, generation changes and notification order. Direct fallback remains limited to eligible send, queue, steer and drain requests under the existing storage conditions. On quota failure a direct send can still pass a row that reconciliation has yet to discover. A direct send without a durable row has no cross-tab Stop epoch (5499–5528). No new direct path for Stop or recovery.

### 5. `threadsResync.ts`: route updates and recover readiness

Move notification classification and folding (`applyThreadUpdates`, `handleNotification`, 6862–7398), owned retry and refresh helpers (`refreshTrackedThread`, `refreshWatchedThread`, 7413–7782) and ready-pass logic (`handleReady`, 7783–7917). Keep `teardownWiring`, `rewireClient`, `detachClient`, reconnect invalidation (7941–8067) and subscription registration in the parent. Pass the same refresh and dispatch operations to the ready pass; never install a second listener.

- Preserve routing to pending as well as displayed refs. `evener/thread/resync` takes the targeted path once and returns. Respect `suppressTargetDispatch`; one target's refresh must not flush unrelated pending work.
- On full ready, keep discovery, pinning, refresh and `outbox.connectionReady` in their original order, with the same foreground exceptions, status-only reads, replay and consumed-row settlement. A ready-to-ready swap must still detach old listeners and invalidate old work. No new reads, retries or scheduled ticks.

## Verification for every slice

Use **move-first TDD**: the existing contracts are the tests. Establish green on the unmodified slice base, move one group, and run the same checks again before proceeding. A verified green result for the exact preceding commit can serve as the next baseline. No new behavior tests, mocks, snapshots or relaxed assertions for a pure move. If a needed contract changes, stop and scope it separately with a failing behavior test first.

From the repo root run `make web-preflight`. In `cmd/evener-hub/frontend`, use `npx vitest run` with the files below: each suffix means `src/stores/threads.<suffix>.test.ts`. Include `src/stores/threads.moduleLoad.test.ts` and `src/stores/threads.test.ts` every time. For example, the first slice runs:

```sh
npx vitest run src/stores/threads.test.ts src/stores/threads.{moduleLoad,backgroundOwners,backgroundScheduling,backgroundSettle,foregroundRelease,sessionCache}.test.ts
```

| Slice | Additional targeted suffixes | Required root gates, in order |
| --- | --- | --- |
| Claims | `backgroundOwners`, `backgroundScheduling`, `backgroundSettle`, `foregroundRelease`, `sessionCache` | `make test-web`, `make lint-changed` |
| Hydration | `entryAuthority`, `entryPendingBudget`, `entryReadCut`, `history`, `readOnlyRequests` | `make test-web`, `make lint-changed` |
| Publication | `entryPostCut`, `bootGenerationAdoption`, `outlineCache`, `sessionCache`, `frameTimes` | `make test-web`, `make lint-changed` |
| Send | `deliveryRecovery`, `resumeFences`, `sendResumes`, `stopCancellation`, `stopDurability`, `stopRetry`, `backpressure`, `sessionActions` | `make test-web`, `make lint-changed` |
| Resync | `backgroundRecovery`, `clientSwap`, `connection`, `notificationRouting`, `escalations`, `entryPostCut`, `backpressure` | `make test-web`, `make lint-changed` |

After each move, run `npx biome check --write` on the touched source paths from the frontend directory before the gates. Run `npm run typecheck` there to check the public types; Vitest strips them. Run Make gates serially from the root. At the end also run `npx vitest run src/stores/threads.test.ts src/stores/threads.*.test.ts` from the frontend and verify all 29 baseline files ran. Check output for unexpected logs, not just exit codes. See [frontend gates](../../developing-evener/frontend-gates.md) and [web testing](../../developing-evener/web-testing.md).

## DeepSeek implementer check: prove this was a move

- Report `git diff --stat` against the slice base, including the added modules, and inspect `git diff --color-moved --color-moved-ws=ignore-all-space` on the same range. Expect deletions in `threads.ts` paired with the same bodies in the named peer, plus imports, internal exports, parameter plumbing and call-site changes. Across the split, expect roughly **3,000–4,000 lines and 70–100 private functions** to relocate. These are estimates from the groups above, not quotas. Compare `wc -l` and `rg -c '^(export )?(async )?function '` across the original and all six resulting files. Account for any material net growth, duplicate bodies or missing declarations.
- Compare `rg -n '^export ' threads.ts` before and after ignoring line numbers. Verify all 66 names, overloads, types, signatures, action keys and public paths. Inspect the runtime import graph and module initialization order. A smaller file achieved by shifting public imports, duplicating state or hiding the file behind a general-purpose context fails this check.
- Reject a slice on any changed guard, `await`, retry, event order, wire request, persistence operation, unexpected console output or failing gate. A duplicate channel, leaked lease, stale preview overwriting live work, dropped post-cut update, reordered send or unrelated dispatch on resync disproves equivalence even if the suites pass. Isolate the move that introduced it and narrow that boundary before proceeding.
