# Browser and hub reads implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Keep conversations current and sends responsive while avoiding unnecessary disk, network and hub work.

**Architecture:** Reuse the existing history owner, committed outline, navigation resources and activity RPC. Keep the hub's page packer and bounded per-connection dispatcher. Each section can land independently except that cold open uses the read-only lookup.

**Tech Stack:** TypeScript, React, IndexedDB, Vitest, Go, AppWire, WebSocket and in-process transports.

**Spec:** [Browser reads](../specs/2026-12-13-browser-data-flows-design.md), [duplicate page work](https://github.com/prime-radiant-inc/evener/issues/8849) and [stalled dispatch](https://github.com/prime-radiant-inc/evener/issues/8840).

## Global constraints

- Keep offscreen Live conversations, text, intent and questions current. A preview cannot authorize sending. Preserve older pages, unsent work, independent watchers and subscriptions.
- No protocol or storage migration, larger queues, eager retries, new providers or dependencies. Never send an empty activity filter.
- Use focused behavior tests with actual stores, counts and responses. Never assert UI or error copy. Use existing controlled clocks rather than sleeps.
- Run `make web-preflight` at the root. Run the Vitest commands below from `cmd/evener-hub/frontend` with `npx vitest run --maxWorkers=2` followed by the listed files. Go commands run at the root.
- Update [browser ownership and recovery](../../product/browser-data-flows.md) and the relevant product guides with each behavior. Review staged diffs before each commit. No live deployment.

## Review focus

1. A delayed recency write races Clear or a newer commit: no resurrection or metadata rollback.
2. A pane claims an offscreen read during the disk wait: one deadline and one request, latest view on first read.
3. Route and reveal release while a mutation still needs placement: the mutation must converge.
4. The same row leaves and returns while an old host reply is outstanding: only the new lifetime may publish.
5. A refused subscribing read followed by unsubscribe or retry must leave no pending capture or phantom subscription.

---

### 1. Read foreground history without writer access

**Files and interface:** `cmd/evener-hub/frontend/src/stores/indexedDBTranscriptCache.ts`, existing `getSessionByRef(hubScope: string, ref: string, readerOpened?: boolean): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>` and `IDBConnection`'s optional blocked-open error in `idbConnection.ts`. Keep the same port API.

- [ ] Add `foreground lookup shares reads` in `src/stores/transcriptCachePort.test.ts`: `expect(sameHourWriters).toBe(0)`. Advance one hour, hold the touch, commit newer rows or clear, then check `expect(reopened.session).toEqual(latest)` or `expect(reopened.session).toBeUndefined()`. Check foreground eviction protection, a blocked upgrade and that a read deadline spares a healthy sibling transaction.
- [ ] Run `src/stores/{transcriptCachePort,idbConnection}.test.ts`. Expect a foreground writer on the base.
- [ ] Use a read-only transaction and immediate in-memory reader protection. Only across an hour boundary, re-read current metadata and check identity and fences in a separate best-effort write before advancing recency. Opt the cache into blocked-open failure. Abort a timed-out read locally where possible; preserve write recovery and shared connection failure handling.
- [ ] Rerun both suites. Verify zero same-hour writes, no extra sweep and no stale touch.
- [ ] Commit the adapter and tests as `web: keep cache recency writes off the foreground read path`.

### 2. Ask for changes from the committed conversation

**Files and interface:** `cmd/evener-hub/frontend/src/stores/{threads,outlineTranscriptSync}.ts`. `readThreadHydration(client: AppwireClientLike, ref: string, now: number, pending: PendingThreadHydration, read: HydrationRead): Promise<ThreadHydration>` consumes `openCachedOutline(...): Promise<OutlineOpen | undefined>` and the lookup from step 1. Keep public types unchanged.

- [ ] In `src/stores/threads.outlineCache.test.ts`, add `cold reopen holds the committed rows`: `expect(lookups).toBe(1)`, `expect(requests.map(r => r.heldSnapshot)).toEqual([committed])`. Verify actual sparse rows and older cursor after unchanged, missed write, delta and replacement. Verify zero new reads for healthy Live and no full lookup for a usable RAM base.
- [ ] In `src/stores/threads.backgroundScheduling.test.ts`, cover promotion at 49 ms with blocked storage: `expect(requests).toHaveLength(0)` then at 50 ms `expect(requests).toHaveLength(1)`. Resolve disk late, clear or delete in flight, reconnect from offline preview and replay newer text. Assert no second read, stale publication or premature outbox send. Preserve one unheld retry for an unusable delta.
- [ ] Run `src/stores/threads.{outlineCache,backgroundScheduling,backgroundOwners,backgroundRecovery,deliveryRecovery}.test.ts`. Expect an unheld request on a cold hit and an immediate request on slow storage.
- [ ] Prefer confirmed RAM and the existing repair cut. Otherwise join one validated lookup per owner, client and cache lifetime, including readiness and preview. Use its rows and cut together before the request. Bound only online waiting to 50 ms total; on definite miss or error proceed immediately. Recheck ownership, subscription need and deletion before sending. Ignore late bases; preserve alias fences, buffered events and asynchronous persistence. No full write without the original fence.
- [ ] Rerun the five suites. Check changed owner, pruned history, terminal failure and subscription-only controls.
- [ ] Commit as `web: reuse committed history on cold conversation opens`.

### 3. Retire navigation placement when its last owner leaves

**Files and interface:** `appwire-client/typescript/state/navigation/store.ts` adds `retainLocation(ref: string): () => void` beside `lookupLocation(ref: string): Promise<ResourceState<NavigationSessionLocation>>`. Consumers: `cmd/evener-hub/frontend/src/shell/{AppShell.tsx,rail/useRailReveal.ts}` and mutation convergence in the store.

- [ ] In `../../../appwire-client/typescript/state/navigation/{backgroundDemand,store}.test.ts`, exercise `only active placements refresh`: visit 24, keep one, invalidate, `expect(refreshedRefs).toEqual([active])`. Hold a mutation through route and reveal release. Test late reply, reopen after move, deletion, gap and reconnect. Verify visible pages and hidden Live sweep still advance.
- [ ] Run those two files and `src/shell/{AppShell.attentionNavigation,rail/Rail}.test.tsx`. Expect inactive placements to refresh on the base.
- [ ] Own demand by stable route ref, pending reveal or mutation until convergence. Release on supersession, resolution, unmount or mutation completion in `finally`. On last release use the revalidator's existing retirement fence, drop refresh demand and resolve afresh on reuse.
- [ ] Rerun all four suites plus `make test-api-package` from the root. Check shared ownership and re-entry.
- [ ] Commit as `navigation: refresh only placements with an active owner`.

### 4. Sample working sidebar rows together

**Files and interface:** `cmd/evener-hub/frontend/src/shell/rail/railActivity.ts`, `useSessionActivityRead(ref: string, active: boolean): RailActivityRead | null`. Keep row, card, seen marks and session/subtree contracts separate.

- [ ] In `src/shell/rail/railActivity.hook.test.tsx`, add `working rows share a sample`: mount 20 local rows plus a duplicate card, `expect(batches).toHaveLength(1)` and `expect(batches[0].refs).toHaveLength(20)`. Verify one more batch after 10 seconds, 501 refs split 500/1, no empty filter, independent remote failure, stale fallback at 20 seconds with a hung read, hide, return, idle and reconnect. Ignore replies for retired lifetimes.
- [ ] Run `src/shell/rail/{railActivity.hook.test.tsx,railActivity.test.ts,RailRow.test.tsx}`. Expect separate calls per consumer on the base.
- [ ] Share one ready-client sampler and cadence across visible working demand. Coalesce initial demand, group distinct pending-free refs by source and chunk at 500. Join a fresh sample, expire stale values even when pending and stop at zero owners. Keep seen evidence independent.
- [ ] Rerun the three suites. Verify rows map by source-qualified ref, not response order.
- [ ] Commit as `web: batch working sidebar activity by source`.

### 5. Avoid building a Live page to check whether it is empty

**Files and interface:** `cmd/evener-hub/session_tools.go`, `liveTurnsEmpty(turns []appwire.Turn) bool` called only by `sessionOperations.readCore` for eligible fallback. Preserve the existing candidate builder for packing.

- [ ] In `cmd/evener-hub/app_threadread_index_test.go`, pin `TestLiveReadEmptyCheck` against the existing decision for no turns, empty shells, a missing turn ID and populated items. With prebuilt inputs require `testing.AllocsPerRun(100, check) == 0` for the decision alone.
- [ ] Run `go test ./cmd/evener-hub -run 'Test(LiveRead|HubRPCItemWindowLiveEmpty|SessionOperations(RebuildsOlderRemoteLatestWindow|ContinuesCurrentRemoteHubWindow))' -count=1`. Expect the current candidate construction to allocate.
- [ ] Check only when `!params.LiveOnly && params.IncludeTurns && !resp.DeltaOnly`. Any missing turn ID or any item rules out empty fallback. Leave saved identity, canonical paging, compatibility and errors to their existing paths.
- [ ] Rerun the same command. Check fallback and remote pagination as well as allocations.
- [ ] Commit as `hub: check for empty live turns without cloning the page`.

### 6. Keep the ordered worker available under saturation (decision required)

**Files and interface:** `internal/appserver/{config,connection,dispatch,server}.go`, existing `(*Connection).acquireSlowReadSlot(ctx context.Context, method string) bool` and `executeOrdered(ctx context.Context, msg appwire.Message)`. Check `cmd/evener-hub/session_tools.go` for phase evidence. The existing transport test deliberately requires head-of-line blocking. Change this contract only with approval.

- [ ] In `internal/appserver/websocket_worker_cap_test.go` use real gated handlers. For immediate refusal, `TestServeWebSocketSlowReadCapKeepsSerialActionsMoving` requires `started == 16`, error ID equal to the excess request and `msg.Error.Code == appwire.CodeUnavailable`. A later serial action finishes exactly once before any release. Include subscribing read then unsubscribe, a schedule action, successful later retry, cancellation, close and in-process dispatch. Preserve coverage of limits, recovery, rate-limited diagnostics and cancellation races when changing old wait assertions.
- [ ] Run `go test ./internal/appserver -run 'SlowRead|Saturation|SubscriptionAdmission' -count=1`. Expect the later action to wait on the base.
- [ ] Proposed: at ordered dispatch try one of the existing 16 slots before subscription admission. When full, refuse the excess concurrent request by ID before execution. Never replay a mutation. Preserve the handshake, serial ordering, cancellation and response path. Audit client retry and failure handling for reads, installs and schedule commands.
- [ ] Keep a bounded, one-shot saturation diagnostic. At sustained saturation report method, age, phase counts, distinct known owners and outbound depth without payloads or identifiers. No periodic polling or per-read timers. Exercise release before threshold, stall and teardown. Do not infer the cause of an unobserved stall.
- [ ] Rerun the focused command and `go test -race ./internal/appserver`. Verify a new read succeeds after release and no stale subscription survives.
- [ ] Commit as `appserver: keep ordered actions moving when the slow pool fills`.

### Finish

- [ ] Check the integrated tree, focused tests, TypeScript, Biome from the frontend, real browser coverage, and documentation. Compare representative cold hits and misses by their actual requests, response sizes and displayed rows. Keep synthetic results separate from live observations.
- [ ] Run one competing two-reviewer pass over the finished change, reproduce real findings, then simplify and reverify. Remove this completed plan in the completing PR. Run repository lint once per publishing branch and shepherd through review, CI and the normal queue. Verify the merged trees. Do not install or restart the hub.
