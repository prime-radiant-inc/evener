# Offscreen history recovery on browser ready and reconnect

Approved scope for one defect: on browser ready or reconnect, the frontend sends a fresh canonical history read for every mutation-pinned session, including sessions nobody is looking at. Those reads bypass the two-slot network hydration scheduler, so a hub with many pinned sessions can fill all 16 slow dispatch slots with history reads. The next request parks the hub's serial dispatcher, and inbound sends and archives are refused. Hub dispatch, queue limits, and timeouts are untouched.

## Mechanism

`hydrationIntentFor` (`threads.ts:863-864`) returns foreground for any mutation pin. `refreshTrackedThread` (`:7424`) sends every non-background read immediately, bypassing the two-slot scheduler. `handleReady` (`:7615-7678`) fans those reads out over pending, background-held, pinned, live-displayed, and storage-discovered refs. `handleDiscoveredMutations` (`:2259`, `:2307`) pins every discovered ref and calls the same targeted path. Pins include refs whose only durable rows are canceled or superseded, retained for display.

Background intent is the wrong pacing lever. `publishAndReconcileThreadHydration` returns before reconciliation for background reads (`:6445`), and `refreshTrackedThreadNow` arms a pinned ref for dispatch only after a foreground read (`:7516`). Changing intent to background would pace the reads and lose send authority.

## Approaches

**Chosen: pace recovery separately from authority.** Add a `paced` scheduling option to `refreshTrackedThread` that routes a read through the existing `transcriptResidency` scheduler even while its intent stays foreground. Recovery fan-outs pace refs with no foreground hold; a ref held by an open pane stays immediate. The scheduler already orders foreground tasks first and caps concurrent network hydrations at two, so visible work and send authority keep their priority while offscreen history waits. A task promoted from background to foreground publishes with the task's current intent, so a joined read keeps authority. No scheduler redesign.

**Chosen: deprioritize display-only pins.** The outbox scan already distinguishes rows with waiting work from canceled and superseded rows. Carry the optional per-ref answer into discovery and give a display-only pin background intent, so it hydrates and establishes its subscription only after live work, and does not arm dispatch. Discovery also schedules live-work refs before display-only ones, because the scheduler starts any queued task while a slot is free. The pin, display, and explicit Retry path remain.

**Rejected: skip display-only refs entirely.** The read that would be skipped is also the read that establishes the ref's shared subscription. Pacing keeps discoverability, display, and subscriptions without inventing a subscription-only path.

**Rejected in this change: pace watched reads.** A watched read can share a ref with a canonical read but carries different `includeTurns` and publication rules. Routing both through the ref-keyed scheduler would join them. Watched refs belong to expanded subagent cards and their timing is visible, so they stay independent and immediate. If watch fan-out later proves material, a separate scheduler key is the follow-up.

## Boundaries

No hub changes. No new persistence, wire fields, timers, cache format, or retry policy. Visible panes, explicit Retry, outbox replay, and watched reads keep their existing paths.
