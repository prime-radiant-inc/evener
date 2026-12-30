# Hub relay routing and recovery

A browser can receive fresh events while its session still looks closed.
The browser's socket to the hub stayed open, but the hub lost its connection
to the daemon. New events alone may never replace the stale status or restore
Send. The hub tells readers which session to read again.

Start with [the routing guide](evener-hub-web-routing.md#session-snapshot-and-live-delivery)
for discovery and saved history. The local relay below serves all AppWire
clients, including browser tabs, the phone, and the terminal.

## One listener, several routes

Suppose two tabs read a root and a delegate. Both threads use the root's
daemon. If each route listened to that feed and forwarded every event by
its payload, both listeners could forward the same delegate update.
If both used only the root's identity, the delegate would lose its updates.
The hub shares a listener and sends a matched, targeted frame through
one route. A client subscribed to two routes can receive an untargeted
frame twice.

Keep three identities separate when changing a read.

| Identity | Owner and purpose |
| --- | --- |
| Canonical ref | [LocalDaemonSource](../../cmd/evener-hub/internal/appsource/local_daemon.go) resolves the daemon owner from the roster. The hub uses this ref to share the upstream handle. |
| Admission key | `ResolveRelaySessionWithAdmission` derives this key from the same entry. Root aliases share admission. A read-only descendant retains its own admission even on the root's connection. |
| Delivery key | [threadRelayTarget](../../cmd/evener-hub/app_relay_types.go) qualifies a local request's thread ID with the source, using the ref suffix if the ID is absent. Subscribers receive broadcasts under this key. The returned thread can supply additional names for the route. |

[Read admission](../../cmd/evener-hub/app_relay_read.go) propagates resolution
errors. A new owner of an old alias cannot take over the old canonical
connection. The local discovery retry may resolve the request afresh.
A snapshot with no downstream feed must leave `Subscribe` false upstream.
A phantom subscriber can leave an approval waiting for someone who cannot
see the card.

[acquireRelaySession](../../cmd/evener-hub/app_relay_session.go) reserves the
canonical handle under `hubRelay.mu`. The winner acquires the source lease
and calls `Listen` outside the lock. Other readers wait on `ready` or their
own cancellation. Failure removes the reservation and wakes waiters. A
canceled start can give way to another attempt. A missing lease or stream
fails the read.

### Change a route safely

Each delivery key has a `relayKeyState`. Concurrent commands can share it.
Keep a replacement pending while the old owner still serves. On publication,
check that the pending generation still owns the key. Let broadcasts that
already entered the old state drain before changing owners. Bind the
requested key, the returned source-qualified ID, and the returned
`evener.ref` in the same critical section as downstream ownership. The
canonical source supplies a missing source ID.

[Route removal](../../cmd/evener-hub/app_relay_state.go) checks the exact
state. Moving a name to another state removes it from the old state's
reverse index. A late return or cleanup must leave the new binding intact.
Keep waits for draining, broadcasts, source calls, and lease closure outside
the registry lock.

[The listener](../../cmd/evener-hub/app_relay_fanout.go) checks for idle
routes on departures and on a timer. It rechecks ownership, command count,
and subscriber count before removal. Closing a delegate pane can retire
that route while the shared upstream lease still holds its subscription.
Stopping one key leaves siblings alone. Retiring the handle stops all its
keys, including pending ones. Commands and publications release their
claims before final removal. The server lifetime bounds the listener.

## Which reader gets an event

[relayNotificationRoutingKey](../../cmd/evener-hub/app_relay_types.go) applies
these rules in order.

1. A string `ref` wins even when empty, invalid, or inconsistent with
   `threadId`. Match it as supplied.
2. With no `ref`, qualify a string `threadId` with the canonical source.
3. A present field of the wrong type makes the frame malformed. It cannot
   fall through to the other field. Malformed and untargeted ordinary
   frames go to all current routes on this handle.
4. A targeted frame waits if the target is unknown and a read could still
   bind it. If discovery ends without a match, acknowledge it without
   forwarding it to a sibling.

For each selected local route, enrich output images with that thread's
session ID, working directory, and tool arguments. Compute status capabilities
for the same thread. Recheck the binding before entering publication. When
the bounded deletion guard fails to acquire ownership, send a targeted
`evener/thread/resync` so readers can repair the gap.

## From a snapshot to live updates

The [source session](../../cmd/evener-hub/internal/appsource/relay_session.go)
serializes reads. Its response divides the stream into notifications that
precede the answer and those that follow it. Keep route discovery shorter
than the command that hands the result to the subscriber.

1. Only the command admitted through the source gate begins route discovery.
   A queued read owns no pending route count.
2. The ordered transport observes the response before waking the caller.
   It queues the captured earlier frames in order, even queuing an empty
   batch to drain earlier work. It holds later frames for handoff.
3. The read publishes the authoritative routes and wakes waiting deliveries
   **before** it waits for acknowledgements. Existing subscribers receive
   eligible updates in order. A retired child's update can now clear
   without waiting for a root read that needs its acknowledgement.
4. Prepare the handoff and capture the downstream subscription. The hub's
   capture uses a cut of zero because the source has already separated
   the snapshot from later updates. Commit or abort exactly once. Release
   the command even on cancellation. A revoked connection cannot supply
   a fresh continuation.

The listener keeps order for each pending target. Parking an ordinary
delivery calls `Proceed` so the producer can send the next frame. A known
route can advance while another waits. The snapshot barrier still needs
`Acknowledge` for the parked frame. Capture the route-change channel before
looking up targets, and keep the wakeup for deliveries already waiting.
At 64 pending deliveries the listener disables its input until room opens.
This bounds the listener's pending slice. It says nothing about how many
frames the transport has buffered.

### A daemon leaves during a read

The roster can report a permanent departure even when the daemon's final
close frame never reached the hub. The source marks its own departure
notification explicitly. The listener gives each route a resync naming
that route's ref and thread ID. A malformed daemon frame cannot create
this signal.

When a read is joining an already subscribed route, wait for that route's
commands to finish before marking it served. Both subscribers can then
receive the same broadcast. Acknowledge the source after the initial
pass and keep a hub-owned copy for deferred routes without the callback.
Waiting to acknowledge until subscription would block the read itself.
The served set prevents repeat broadcasts to routes already reached.

## Recover a broken connection

The source fences the lost connection by epoch. It plans metadata reads
for the last target and each distinct target still requested by a lease.
It checks demand again under the command gate before subscribing. A
released target can still get a metadata read. A refusal without demand
needs no further attempt.

The first read on the replacement connection can belong to a caller or
the recovery loop. It queues the pending resync **before** asking the
daemon for a snapshot. This hint can precede a refusal. The recovery loop
announces a successful read if that attempt didn't already issue the hint.
A refused ref can therefore get a second hint when its retry succeeds.
Recovery retries only outstanding, wanted refs on that connection. One refusal leaves other successful refs
alone. Retry delays start at 100 ms and double up to five seconds. A new
connection renews the plan and starts its own backoff.

Use a qualified `ref` when subscribing to a descendant. The source
keeps that selector for recovery. With only `threadId`, a descendant
can retain an empty ref. [ThreadResyncParams](../../appwire/types_models_nav.go)
serializes `ref: ""`, which wins over the ID and matches no route. With a
matching ref, the hub can fill a missing thread ID from the route. A daemon can also request a resync and
supply its own boot generation. A hint contains no replacement history,
and a navigation refresh alone cannot repair a session model.

- **Browser clients** follow [targeted refresh](../product/browser-data-flows.md#targeted-refresh).
  Check the response and the events that follow it before treating a
  message as delivered.
- **Remote sessions** use a [separate subscription](../../cmd/evener-hub/internal/appsource/remote_hub_subscription.go).
  The forwarding hub renews its own subscribed read for a host resync
  without a boot generation. A client snapshot cannot renew that feed.
  A resync from a daemon with a boot generation passes straight through.

## Reproduce a stalled read

Compare the same metadata and small history reads through the hub and
directly against a test daemon. Check [slot and phase diagnostics](evener-hub-web-routing.md#stalled-reads).
A fast daemon and a slow hub narrow the search. A timeout alone cannot
identify the blocked goroutine. Keep the daemon and its history intact.

Run the source and hub tests from the repository root.

```sh
go test ./cmd/evener-hub/internal/appsource ./cmd/evener-hub \
  -run '^Test(Relay|HubRelay|HubSlowRead)' -count=1
```

Use [the progress fixture](../../cmd/evener-hub/app_relay_read_progress_test.go)
to test the actual acknowledgement barrier. A scripted lease can miss
the dependency. Subscribe to root and child, release the child, wait for
`AfterIdleDelete`, and confirm the daemon still counts its subscription.
Hold the next root read at the daemon gate and publish distinct child
notes through `RecordDescendantAppEvent`. Release that gate before waiting
for any pending deliveries. The source queues them at the response.

`TestHubRelayPendingTargetBurstAtCapacity` holds route publication after
that response. Its serial observers measure each change in occupancy,
accepted child deliveries, and the point where input stops. Of 65 child
events, exactly 64 must enter before release. After release, both the
current and next root read must finish. The test checks the ordered root
sentinel and fence, rejects foreign notes or status, and requires all 65
child deliveries and an empty pending slice. Keep the expected limit
independent of the implementation. Removing the input guard should fail
at 65. Release the gates and join the read before restoring observers.

Also exercise a queued read, a newly bound alias, cancellation, a second
subscriber on the same route, and reconnection. For a browser check, use
two tabs and a scripted provider. Compare message IDs with the producer
as a background session opens, streams, pages back, reopens, and reconnects.
Repeat without the background reader to separate overlap from cause.
