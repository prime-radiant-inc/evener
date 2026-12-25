package hub

import (
	"context"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
)

func (r *hubRelay) startAcknowledgedFanout(
	handle *hubRelayHandle,
	deliveries <-chan appsource.RelayDelivery,
) {
	// Read the departure channel before the goroutine can be scheduled. A
	// subscriber that joins and leaves before the goroutine starts closes this
	// channel; reading a fresh channel inside the goroutine would miss that
	// close and wait for the backstop tick.
	departed := r.server.SubscriberDeparted()
	go func() {
		ticker := time.NewTicker(r.idleInterval)
		defer ticker.Stop()
		defer r.retireRelayHandle(handle)
		// departed is the signal that some thread's subscriber count can have
		// reached zero, so the idle check runs when that happens instead of on
		// the backstop tick. It says only "look again": retireIdle re-reads the
		// count, so a close for another thread costs one check and no
		// retirement, and a missed close costs the tick's delay rather than a
		// leaked relay.
		type relayTargetState struct {
			handle       *hubRelayHandle
			state        *relayKeyState
			routingKey   string
			relayKey     string
			threadID     string
			ref          string
			thread       appwire.Thread
			argsByCallID map[string]string
		}
		type pendingRelayDelivery struct {
			delivery   appsource.RelayDelivery
			routingKey string
			routing    relayNotificationRouting
			// served names the routes a retained daemon-gone delivery has
			// already reached; the replay after a pending route binds
			// serves only the rest.
			served map[string]bool
		}
		pendingDeliveries := make([]pendingRelayDelivery, 0, hubRelayPendingDeliveryLimit)
		// Test-only: report the retained count after every mutation.
		recordPending := func() {
			if observe := observeHubRelayPending.Load(); observe != nil {
				(*observe)(len(pendingDeliveries))
			}
		}
		// routeChangeWait is the wake-up a parked frame waits on.
		// r.signalRouteChangeLocked closes handle.routeChanged and installs a
		// fresh one, so this must be taken before the routes are read that
		// decide to park: a capture taken afterwards can be the replacement
		// channel, and the frame then sleeps through the very publication it
		// is waiting for until unrelated traffic on the same key wakes it.
		// A capture that is already closed by the time the loop selects on
		// it just costs one extra resolution pass.
		var routeChangeWait <-chan struct{}
		captureRouteChange := func() {
			r.mu.Lock()
			routeChangeWait = handle.routeChanged
			r.mu.Unlock()
		}
		acknowledge := func(delivery appsource.RelayDelivery) {
			if delivery.Acknowledge != nil {
				delivery.Acknowledge()
			}
		}
		defer func() {
			for _, pending := range pendingDeliveries {
				acknowledge(pending.delivery)
			}
		}()
		targetState := func(routingKey string, state *relayKeyState) relayTargetState {
			parsedRef, _ := appwire.ParseRef(state.relayKey)
			target := relayTargetState{
				handle:       handle,
				state:        state,
				routingKey:   routingKey,
				relayKey:     state.relayKey,
				threadID:     parsedRef.ThreadID,
				ref:          state.relayKey,
				thread:       state.thread,
				argsByCallID: state.argsByCallID,
			}
			if state.thread.ID != "" {
				target.threadID = state.thread.ID
			}
			if state.thread.Evener.Ref != "" {
				target.ref = state.thread.Evener.Ref
			}
			return target
		}
		lookupTargets := func(routingKey string, routing relayNotificationRouting) ([]relayTargetState, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			var targets []relayTargetState
			if routing == relayNotificationTargeted {
				state := handle.routes[routingKey]
				if state != nil && !state.retiring && handle.relayKeys[state.relayKey] == state && r.relayed[state.relayKey] == handle {
					targets = append(targets, targetState(routingKey, state))
				}
			} else {
				targets = make([]relayTargetState, 0, len(handle.relayKeys))
				for currentKey, state := range handle.relayKeys {
					if !state.retiring && r.relayed[currentKey] == handle {
						targets = append(targets, targetState("", state))
					}
				}
			}
			pending := routing == relayNotificationTargeted && len(targets) == 0 && handle.pendingRoutes != 0 && !handle.stopping
			return targets, pending
		}
		publishTarget := func(delivery appsource.RelayDelivery, target relayTargetState) {
			notification := delivery.Notification
			// The relay's own daemon-gone resync is addressed to every
			// route; the copy each route gets names that route. Keyed on
			// the delivery's mark, never on an absent target, which a
			// malformed daemon frame could share.
			if delivery.DaemonGone {
				notification = stampResyncTarget(notification, target.threadID, target.ref)
			} else if notification.Method == appwire.NotifyEvenerThreadResync {
				// The relay's recovery resync names only the canonical ref it
				// re-read. Consumers match the route's thread id too, so fill
				// it from this route; a daemon's own resync already names its
				// target and keeps its epoch.
				notification = fillResyncThreadID(notification, target.threadID)
			}
			// The edits only this hub can make to a local daemon's
			// notification on its way to a browser: the images it can
			// resolve off disk, and the answer to what a thread can still
			// be asked to do once the daemon announcing its own close is
			// gone.
			if strings.HasPrefix(target.relayKey, "local:") {
				notification = enrichOutputImageNotification(target.thread.SessionID, target.thread.CWD, target.argsByCallID, notification)
				// The stamp and the three resolvers behind it answer only a status
				// frame, so the method is checked before the answers are
				// computed rather than after. This is the hottest path the
				// projection sits on — every frame of every subscribed
				// session — and the projection is not free: it scans the
				// roster, resolves the target session and reads the
				// deletion store. enrichOutputImageNotification above
				// guards itself the same way.
				if notification.Method == appwire.NotifyThreadStatusChanged {
					// The three answers are the route's: they depend on the
					// thread it names, so they are resolved here rather than
					// shared across the fan-out. One stamp applies all of them
					// in one decode and one encode of the params, where the
					// four single-answer stampers this replaces cost six to
					// eight JSON passes each way.
					answers := relayCapabilityAnswers{
						foreignOwner: target.thread.Evener.Harness != "",
						forkFromTurn: applyHubForkCapability(r.cfg, target.thread).Evener.Capabilities.ForkFromTurn,
						pageBefore:   hubPagesBefore(r.cfg, target.thread.Evener.Ref),
						voiceArm:     hubVoiceArm(r.cfg, target.thread),
					}
					notification = stampStatusCapabilities(notification, answers)
				}
			}
			if r.cfg.RelayHooks.BeforeCanonicalPublish != nil {
				r.cfg.RelayHooks.BeforeCanonicalPublish(target.relayKey, notification)
			}
			r.mu.Lock()
			current := !handle.stopping && !target.state.retiring &&
				handle.relayKeys[target.relayKey] == target.state &&
				r.relayed[target.relayKey] == handle
			if current && target.routingKey != "" {
				current = handle.routes[target.routingKey] == target.state
			}
			if current {
				if target.state.publications == 0 {
					target.state.publicationDone = make(chan struct{})
				}
				target.state.publications++
			}
			r.mu.Unlock()
			if !current {
				return
			}
			if r.cfg.RelayHooks.AfterCanonicalPublishEntry != nil {
				r.cfg.RelayHooks.AfterCanonicalPublishEntry(target.relayKey, notification)
			}
			// The guard is best-effort: it only keeps a frame from being
			// published while the target is being deleted, and its error is
			// already discarded. Wait for the alias with a bounded timeout so
			// transient deletion or Resume ownership does not drop an
			// acknowledged frame, while the fan-out and its publicationDone
			// drain still cannot be parked indefinitely. On expiry the frame
			// is skipped as before — an explicit Resume can hold the alias
			// longer than the guard — but the delivery is acknowledged
			// afterwards, so the skipped frame would be a silent gap in the
			// subscriber's projection: broadcast a resync naming the target
			// first, and the subscriber re-reads instead of missing an
			// acknowledged notification.
			// Fast path: an immediately free alias needs no guard context or
			// timer. A contended or unresolved target falls through to the
			// bounded wait unchanged.
			var release func()
			var lockErr error
			if fastRelease, ok := tryLockDeletionTarget(r.cfg, target.ref, target.threadID); ok {
				release = fastRelease
			} else {
				guardCtx, cancelGuard := context.WithTimeout(context.Background(), relayPublicationGuardTimeout)
				release, lockErr = lockDeletionTarget(guardCtx, r.cfg, target.ref, target.threadID)
				cancelGuard()
			}
			if lockErr == nil {
				if r.backgroundFenceError(target.ref, target.threadID) == nil {
					r.server.Broadcast(target.relayKey, notification.Method, notification.Params)
					r.wakeNavigation(handle, target.thread, nil, notification)
				}
				release()
			} else {
				r.server.Broadcast(target.relayKey, appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{
					ThreadID: target.threadID,
					Ref:      target.ref,
				})
			}
			var closeHandle bool
			r.mu.Lock()
			target.state.publications--
			if target.state.publications == 0 {
				close(target.state.publicationDone)
				target.state.publicationDone = nil
				if (target.state.removeOnDrain && target.state.retireOwner == nil) ||
					(target.state.stopRequested && target.state.commands == 0) {
					r.removeRelayKeyStateLocked(target.handle, target.state)
				}
			}
			closeHandle = r.maybeFinishHandleLocked(target.handle)
			r.mu.Unlock()
			if closeHandle {
				r.closeRelayHandle(target.handle)
			}
		}
		publishDelivery := func(delivery appsource.RelayDelivery, targets []relayTargetState) {
			for _, target := range targets {
				publishTarget(delivery, target)
			}
			acknowledge(delivery)
		}
		// retainDelivery reports whether the retained departure still has a
		// route that needs it. A route that bound during this pass is absent
		// from the snapshot the pass served, and its read can bind and
		// release before this decision, leaving no command owner and nothing
		// deferred. Every binding replaces the wait channel, so a replaced
		// channel proves the snapshot is stale and hands the departure to the
		// pass that change already woke.
		retainDelivery := func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return (handle.commandOwners != 0 && !handle.stopping) ||
				handle.routeChanged != routeChangeWait
		}
		// serveDaemonGone publishes a daemon-gone delivery to every current
		// route it has not reached yet. It reports whether a route still
		// needs it - one being bound, or one this pass deferred so a
		// joining subscriber can finish binding - in which case the
		// delivery stays retained and a later pass serves it. The
		// announcement is addressed to every subscriber of the daemon,
		// including one whose subscription is mid-flight.
		serveDaemonGone := func(pending *pendingRelayDelivery) bool {
			targets, _ := lookupTargets("", relayNotificationUntargeted)
			deferred := false
			for _, target := range targets {
				if pending.served[target.relayKey] {
					continue
				}
				// A route published but not yet subscribed to has nobody to
				// hear this yet. With no read in flight it is closed or was
				// only touched by snapshot reads and nobody is coming, so
				// skipping it must not defer: the delivery would otherwise sit
				// pending until an unrelated route change handed a later first
				// subscriber a stale resync. A read in flight still reaches the
				// ready check below, which defers until its subscription lands.
				if r.server.SubscriberCount(target.relayKey) == 0 {
					r.mu.Lock()
					commands := target.state.commands
					r.mu.Unlock()
					// release() drops the command count only after the
					// subscription is installed, so once it is 0 a positive
					// SubscriberCount re-read means the first subscriber
					// landed while this pass was deciding.
					if commands == 0 && r.server.SubscriberCount(target.relayKey) == 0 {
						continue
					}
				}
				// A read in flight on this route is about to install its
				// downstream subscription. Counting the route served now
				// would announce the departure to the subscribers already
				// present and lose it for the one joining, so the route is
				// served once that read releases. Read the count and mark
				// the route under the lock command owners change it under,
				// so a release racing this pass cannot both miss the
				// deferral and leave the route served to nobody.
				r.mu.Lock()
				ready := !target.handle.stopping && !target.state.retiring &&
					target.handle.relayKeys[target.relayKey] == target.state &&
					r.relayed[target.relayKey] == target.handle &&
					target.state.commands == 0
				if ready {
					pending.served[target.relayKey] = true
				}
				r.mu.Unlock()
				if !ready {
					deferred = true
					continue
				}
				publishTarget(pending.delivery, target)
			}
			// Test-only: the target pass is done and retention is decided
			// below. Production never installs an observation.
			if observe := observeHubRelayDaemonGoneRetention.Load(); observe != nil {
				(*observe)()
			}
			return retainDelivery() || deferred
		}
		processPending := func() {
			captureRouteChange()
			kept := pendingDeliveries[:0]
			// A route can bind while this pass runs. Once one frame waits for
			// a route, every later frame for that route waits with it, so
			// none overtakes it. The binding wakes the next pass.
			waiting := map[string]bool{}
			for _, pending := range pendingDeliveries {
				if pending.delivery.DaemonGone {
					if serveDaemonGone(&pending) {
						kept = append(kept, pending)
					}
					continue
				}
				if waiting[pending.routingKey] {
					kept = append(kept, pending)
					continue
				}
				targets, wait := lookupTargets(pending.routingKey, pending.routing)
				if wait {
					waiting[pending.routingKey] = true
					kept = append(kept, pending)
					if observe := observeHubRelayPendingKept.Load(); observe != nil {
						(*observe)()
					}
					continue
				}
				publishDelivery(pending.delivery, targets)
			}
			pendingDeliveries = kept
			recordPending()
		}
		hasPendingTarget := func(routingKey string) bool {
			for _, pending := range pendingDeliveries {
				if pending.routingKey == routingKey {
					return true
				}
			}
			return false
		}
		acceptDelivery := func(delivery appsource.RelayDelivery) {
			// Test-only: observe the entry before the wake is refreshed.
			if observe := observeHubRelayAcceptEntry.Load(); observe != nil {
				(*observe)()
			}
			// A capture taken while a delivery is pending would replace the
			// closed channel that proves its snapshot is stale, and the loop
			// would park on the fresh channel with nothing left to wake it.
			// The pass such a change already woke serves the retained delivery.
			if len(pendingDeliveries) == 0 {
				captureRouteChange()
			}
			if delivery.DaemonGone {
				// Acknowledged as soon as every subscribed route has it: the
				// relay session needs the acknowledgement only to release the
				// capture barrier of a read in flight - and a route still
				// being bound IS such a read, so holding the acknowledgement
				// for it would wait on itself. The copy kept for that route
				// is the hub's own.
				pending := pendingRelayDelivery{delivery: delivery, routing: relayNotificationUntargeted, served: map[string]bool{}}
				stillPending := serveDaemonGone(&pending)
				acknowledge(delivery)
				if stillPending {
					// The acknowledgement already fired; the retained copy
					// is the hub's own, and the shutdown defer must not
					// deliver the source's callback a second time.
					pending.delivery.Acknowledge = nil
					pendingDeliveries = append(pendingDeliveries, pending)
					recordPending()
				}
				return
			}
			routingKey, routing := relayNotificationRoutingKey(delivery.Notification, handle.canonical.SourceID)
			// Test-only: observe each delivery the fan-out reads, before
			// routing. Daemon-gone deliveries return above and are not seen.
			if observe := observeHubRelayDeliveryRead.Load(); observe != nil {
				(*observe)(routingKey)
			}
			if routing == relayNotificationTargeted && hasPendingTarget(routingKey) {
				pendingDeliveries = append(pendingDeliveries, pendingRelayDelivery{delivery: delivery, routingKey: routingKey, routing: routing})
				recordPending()
				if delivery.Proceed != nil {
					delivery.Proceed()
				}
				processPending()
				return
			}
			targets, pending := lookupTargets(routingKey, routing)
			if pending {
				pendingDeliveries = append(pendingDeliveries, pendingRelayDelivery{delivery: delivery, routingKey: routingKey, routing: routing})
				recordPending()
				fireObserveHubRelayWait()
				if delivery.Proceed != nil {
					delivery.Proceed()
				}
				return
			}
			publishDelivery(delivery, targets)
		}
		retireIdle := func() bool {
			type idleCandidate struct {
				relayKey string
				state    *relayKeyState
				commands int
			}
			r.mu.Lock()
			active := r.canonical[handle.canonical] == handle && !handle.stopping
			candidates := make([]idleCandidate, 0, len(handle.relayKeys))
			if active {
				for relayKey, state := range handle.relayKeys {
					if r.relayed[relayKey] == handle && state.commands == 0 && !state.retiring {
						candidates = append(candidates, idleCandidate{relayKey: relayKey, state: state, commands: state.commands})
					}
				}
				if len(handle.relayKeys) == 0 && handle.commandOwners == 0 {
					handle.stopping = true
					active = false
				}
			}
			r.mu.Unlock()
			if !active {
				return true
			}
			idleCandidates := candidates[:0]
			for _, candidate := range candidates {
				if r.server.SubscriberCount(candidate.relayKey) == 0 {
					idleCandidates = append(idleCandidates, candidate)
				}
			}
			if len(idleCandidates) == 0 {
				return false
			}
			if r.cfg.RelayHooks.IdleExit != nil {
				r.cfg.RelayHooks.IdleExit(handle.canonical.ThreadID)
			}
			revalidated := idleCandidates[:0]
			for _, candidate := range idleCandidates {
				if r.server.SubscriberCount(candidate.relayKey) == 0 {
					revalidated = append(revalidated, candidate)
				}
			}
			if len(revalidated) == 0 {
				return false
			}
			r.mu.Lock()
			removed := 0
			if r.canonical[handle.canonical] == handle && !handle.stopping {
				for _, candidate := range revalidated {
					if r.relayed[candidate.relayKey] == handle &&
						handle.relayKeys[candidate.relayKey] == candidate.state &&
						candidate.state.commands == candidate.commands {
						candidate.state.removeOnDrain = true
						if r.removeRelayKeyStateLocked(handle, candidate.state) {
							removed++
						}
					}
				}
			}
			retired := r.canonical[handle.canonical] == handle && len(handle.relayKeys) == 0 && handle.commandOwners == 0
			if retired {
				handle.stopping = true
			}
			r.mu.Unlock()
			for range removed {
				if r.cfg.RelayHooks.AfterIdleDelete != nil {
					r.cfg.RelayHooks.AfterIdleDelete(handle.canonical.ThreadID)
				}
			}
			return retired
		}
		for {
			var deliveryInput <-chan appsource.RelayDelivery
			if len(pendingDeliveries) < hubRelayPendingDeliveryLimit {
				deliveryInput = deliveries
			} else if observe := observeHubRelayPendingBackpressure.Load(); observe != nil {
				// Test-only: the bound has stopped the delivery input.
				(*observe)()
			}
			var routeChanged <-chan struct{}
			if len(pendingDeliveries) != 0 {
				routeChanged = routeChangeWait
			}
			select {
			case <-handle.ctx.Done():
				return
			case <-routeChanged:
				processPending()
			case <-departed:
				// Re-read before checking: a departure that lands while another
				// case of this iteration runs closes the channel just read, and
				// selecting on that closed channel again would spin.
				departed = r.server.SubscriberDeparted()
				if retireIdle() {
					return
				}
			case <-ticker.C:
				if retireIdle() {
					return
				}
			case delivery, ok := <-deliveryInput:
				if !ok {
					return
				}
				acceptDelivery(delivery)
			}
		}
	}()
}
