# Browser reads: reuse the conversation, refresh only what has an owner

**Proposal.** The [browser data flows guide](../../product/browser-data-flows.md)
describes what ships. This design changes three places where the browser asks
the hub for work it can avoid. The hub stall is a separate investigation.

A user opening a Live session should see the conversation as it stands, including
incoming text, intent and pending questions. Keep receiving those updates off
screen. A local read on selection is fine. Making an already connected user wait
for the network to catch up on every switch is not. Keep older pages, unsent
work and the distinction between preview and confirmed state.

## Approaches

1. **Reuse the existing stores and protocol (recommended).** Give the existing
   history reader one decision about what it holds. Release unused navigation
   lookups and combine rail reads. This costs a short wait on a cold miss and
   works with the hub's current snapshot, navigation and activity APIs.
2. **Send a lighter Live feed.** Stream conversation and intent, fetch recorded
   tool detail on demand. This could also shrink continuous traffic. It needs a
   rule for unrecorded running output, ordered handoff to history and reconnect.
   Measure remaining traffic after removing duplicate work before adding a feed.

Turning off Live subscriptions cut incoming bytes by 96% in two 90-second Chrome
Settings trials, but loses current conversations. A universal disk cache would
also make permissions, delivery and fresh activity depend on unrelated storage.
Neither meets the goal. Leave independent tabs, the outbox and unrelated reads
in the guide alone.

## 1. Open a conversation once

Today `readThreadHydration` in [threads.ts](../../../cmd/evener-hub/frontend/src/stores/threads.ts)
starts disk and network together. A disk hit can paint yet miss the request's
`heldSnapshot`. On one live root the second unheld read returned 691 items in
1,154,407 bytes in 131 ms. With a current snapshot the second read returned
zero items in 106,411 bytes in 8 ms. These were separate single-flight loopback
runs, timed through receipt before browser parsing, not measurements of slot
ownership. [Cache finding](https://github.com/prime-radiant-inc/evener/issues/8846).

```mermaid
flowchart TD
    A[Reader or recovery needs history] --> B{Current Live model and no gap?}
    B -->|Yes| C[Use it and keep receiving events]
    B -->|No| D{Usable history in memory?}
    D -->|Yes| E[Ask once from the held version]
    D -->|No| F[Join one local outline lookup]
    F -->|Valid rows and version| E
    F -->|Miss, invalid or too slow| G[Ask once for the latest page]
    E --> H[Apply confirmation, changes or replacement]
    G --> H
    H --> I[Replay newer events, publish, then persist]
```

- **One owner of the decision.** Keep the canonical pending read per client
  generation and source-qualified ref. Join it on pane open, Live discovery,
  reconnect or promotion when they need the same history and authority. Promote
  queued work; join an issued read if it covers the need. A newer gap or a
  stronger requirement it cannot meet gets one follow-up, not one per waiter.
  Retain independent releases and existing pacing. Subscription membership
  alone proves neither history currency nor permission to send. A metadata-only
  watch, child projection or independent watched read keeps its own contract.
- **Warm.** On selection, use an intact, confirmed model with continuous live
  coverage immediately. No history RPC or full disk lookup. On reconnect or a
  gap, confirm from the history already in RAM. Preserve missed-write repair:
  replay from the last committed version still covered by the model. Use the
  current cache session or capture just the write fence if needed.
- **Cold.** Share the local open across offline preview, readiness and connected
  hydration for the same owner and cache lifetime. Install the validated rows
  **and** their incarnation and length as the pending merge base before sending
  that identity. A header alone would leave holes on an empty delta. Trust the
  atomically committed window and its older cursor. Keep the [write planner's
  predecessor check](../../../appwire-client/typescript/transcriptCachePlanners.ts):
  a missed write leaves the last committed version usable, never the skipped
  version. Reject pruned identity rows, invalidated generations and mismatched
  scope, session or incarnation. Item positions can skip and snapshot length
  counts bytes. Do not infer gaps from either or add a coverage index.
  Combine confirmation with subscription acquisition when needed. Keep receiving
  live events across the read. A cold offline preview never authorizes controls
  or outbox delivery. On reconnect confirm it even if a lean subscription exists.
- **Slow or missing storage.** Start with one 50 ms grace period for a connected
  cold lookup, including open and validation. This is a proposed tuning value,
  not a measured deadline. Start the network read immediately on a definite
  miss, blocked upgrade or storage error. On expiry proceed once without a
  snapshot. Never restart the wait on promotion. A late result cannot start a
  second request, change the chosen base or overwrite newer state. Offline,
  keep waiting for the existing bounded preview path. Check ownership and
  deletion again before issuing any request.
- **Finish.** Keep the [source's delta or replacement decision](../../../server/history_read.go).
  Retry a stale or unusable delta once without a snapshot. Preserve verified
  older pages on compatible reads; discard incompatible history on authoritative
  replacement. Saved fallback adds evidence. Replay buffered notifications
  across the response boundary before publishing. Commit asynchronously under
  the original clear/delete fence, including aliases. Without that fence skip
  the write. Retain existing terminal failure, retry and uncertain-send rules.

### Remove the avoidable disk wait first

[The adapter](../../../cmd/evener-hub/frontend/src/stores/indexedDBTranscriptCache.ts)
opens a six-store writer to record hourly recency. In Chromium, reading 64 bodies
for A delayed the first foreground lookup result for B until A finished (3.5
and 6.9 ms). Read-only controls got a result before A finished (0.1 and 0.2 ms).
All six same-hour lookups wrote zero records. This shows contention, not a Safari
hang. Earlier writers, another tab holding an upgrade open and the cost of
reading a large window can still delay a read. A blocked cache open currently
waits for the blocker or a deadline. If a lookup reaches its five-second limit
with a transaction in progress, the adapter retires that shared connection.

Make the lookup read-only. Keep immediate in-memory eviction protection. Only
when the hour changes, touch recency separately without delaying the reader.
Recheck the current metadata for that cache key and lifetime; never write back
a captured row, resurrect a deletion or move recency backwards. No sweep or new
timer. Keep the existing storage recovery deadlines separate from the grace
period. A slow read alone is no reason to reset shared storage.

## 2. Release navigation locations

[One ordinary manifest invalidation](https://github.com/prime-radiant-inc/evener/issues/8845)
triggered 1, 5 and 24 location refresh callbacks after loading 1, 5 and 24 refs.
The [navigation store](../../../appwire-client/typescript/state/navigation/store.ts)
keeps route and reveal lookups loaded. Invalidations lack per-location targets.

Keep demand only while a route or visible pane needs placement, a reveal is
resolving or a mutation needs convergence. Share by ref and release on completion,
supersession, hide or unmount. At last release stop refreshing the location; treat any
retained value as stale on reuse. Late replies cannot renew demand. Refresh all
**active** locations on an untargeted invalidation, sequence gap or reconnect
that advanced. Preserve moved/deleted routing, mutation waiters, visible pages
and the Live roster sweep even when the rail is hidden.

## 3. Combine rail activity samples

[Each working row and card](https://github.com/prime-radiant-inc/evener/issues/8434)
polls separately. Each request containing a local ref walks the local roster.
Let [rail activity](../../../cmd/evener-hub/frontend/src/shell/rail/railActivity.ts)
collect distinct refs on one ready client while both the rail and document
are visible. Working rows share one immediate sample on first demand and one
10-second cadence. Join a fresh row sample when its card opens. Send nonempty groups of
at most 500 refs per source so a slow remote cannot hold up local results.
An empty filter asks for **all** sessions. Never send it.

Skip ticks for refs still awaiting a sample. Keep the two-interval stale cutoff
and row fallback for missing answers. Release on hide, idle or unmount; stop
when empty. Resample on return or reconnect and ignore retired replies. Seen
marks need evidence sampled after the visibility event. Keep their one-shot
read separate. Preserve the [session and subtree activity](../../product/session-activity.md)
subscriptions, revision checks and page depth. A text fragment cannot prove
that the whole tree is quiet.

## Separate hub finding and limits

The [ordered dispatcher](../../../internal/appserver/dispatch.go) can wait for a
17th slow read while all 16 slots are busy. User actions behind it stop moving.
A browser timeout abandons the reply without cancelling the hub work. Browser
pacing limits waiting promises, not all outstanding RPCs. Do not raise the cap,
add eager retries or claim the three changes fix [the stall](https://github.com/prime-radiant-inc/evener/issues/8840).

On a synthetic 690-item Live page, repeat reads averaged 44.1 ms full versus
1.5 ms held. The full read spent 14.4 ms in daemon outline work, 11.6 ms in
the rest of that RPC, 4.2 ms packing and 13.9 ms elsewhere, including client
decode. The hub also [builds candidates twice](https://github.com/prime-radiant-inc/evener/issues/8849).
Neither measurement identifies the 30-second wait. A root and its children can
queue behind one unanswered daemon call. At the existing parked warning, capture
counts by phase, age, distinct owner count and outbound queue depth, without
content or polling. Review overload handling separately: pure reads can back off
before admission; subscription transitions and ordered mutations must stay safe.

## How to judge the changes

Take the three browser changes independently, in order. Use actual request and
storage counts plus the resulting view, rather than timing thresholds in CI.

| Exercise | Expected result |
| --- | --- |
| Switch to a healthy Live session during a reply | Latest text and questions on first read; zero new history reads. |
| Reopen a sparse window from disk, then repeat with a missed write | One lookup and one conditional request from the committed version. Unchanged returns zero items, a delta restores the missed update, older pages survive. |
| Overlap opens, reconnect, slow storage, Clear or delete | No avoidable second request or stale publication. A lost reply cannot release or duplicate a send. Same-hour selection needs no writer. |
| Visit 24 locations, leave one in use, invalidate | One location refresh. Reopening another resolves its current placement. |
| Display 20 working local rows and a duplicate card | One batch per tick and one local roster walk. No rail polls without demand. Other hosts, missing answers and seen marks stay independent. |

Leave exact helper boundaries and tuning to the builder. Compare cold hit and
miss latency, full pages and bytes on representative Safari and Chromium runs.
Recheck repeated delegate and provenance payloads separately before changing
wire fields. Equal text can accompany a new question, status or revision.
