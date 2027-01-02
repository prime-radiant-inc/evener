package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/internal/appserver"
)

// relayStartTarget is the identity one startRelayOnce call subscribes under:
// the thread the read named, the key its downstream registry entry uses, and
// the two address forms (initial subscribe, recovery re-attach).
type relayStartTarget struct {
	source          appsource.Source
	thread          appwire.Thread
	threadID        string
	relayKey        string
	subscribeParams appwire.ThreadReadParams
	recoveryParams  appwire.ThreadReadParams
	// readStart is set when the relay serves a client's read that began
	// before the client was registered.
	readStart *relayReadStart
}

// relayClaim is the placeholder handle one startRelayOnce call owns while it
// establishes the relay. relayCtx outlives the starting request; cancelRelay
// ends it; stopInitialCancellation detaches the request-cancellation hook once
// the relay is established.
type relayClaim struct {
	relayCtx                context.Context
	relayHandle             *hubRelayHandle
	cancelRelay             context.CancelFunc
	stopInitialCancellation func() bool
	// departed is the registry's "a thread may have gone idle" signal, taken
	// before this claim registers its subscription. Taking it here rather than
	// in the supervisor's run goroutine is what makes a departure reliable: a
	// departure closes the channel that exists at that moment and installs a
	// replacement, so a supervisor that read the channel after a departure had
	// already closed it would wait on the replacement and never learn the
	// thread went idle.
	departed <-chan struct{}
}

func (r *hubRelay) startRelayOnce(ctx context.Context, source appsource.Source, params appwire.ThreadReadParams, thread appwire.Thread, readStart *relayReadStart) error {
	if thread.ID == "" {
		return nil
	}
	target, err := resolveRelayStartTarget(source, params, thread)
	if err != nil {
		return err
	}
	target.readStart = readStart
	claim, registered, err := r.claimRelayHandle(ctx, target)
	if err != nil || registered {
		return err
	}
	defer claim.stopInitialCancellation()
	notifications, err := r.publishRelay(ctx, target, claim)
	if err != nil {
		return err
	}
	return r.launchRelaySupervisor(target, claim, notifications)
}

// resolveRelayStartTarget names the thread a relay start subscribes and the
// key it registers under.
func resolveRelayStartTarget(source appsource.Source, params appwire.ThreadReadParams, thread appwire.Thread) (relayStartTarget, error) {
	threadID := thread.ID

	subscribeParams := params
	if subscribeParams.Ref == "" {
		subscribeParams.Ref = thread.Evener.Ref
	}
	if subscribeParams.Ref == "" {
		subscribeParams.Ref = appwire.Ref{SourceID: source.ID(), ThreadID: threadID}.String()
	}
	// Key the downstream registry entry by the same identity thread/unsubscribe
	// resolves (relayDeliveryTarget), not by thread.ID. A remote source's
	// stable ref survives an identity replacement while its current Thread.ID
	// moves, so keying by Thread.ID registers under "host:<currentID>" while a
	// ref-only unsubscribe resolves "host:<stableRef>": the downstream entry
	// (and, through it, the remote-side subscription) would never be dropped,
	// and a replacement could leave a second relay behind. The request's own
	// address decides the key, so this agrees with the subscription admission
	// thread/read itself resolved and with the source's own SubscribeThread
	// routing, which is keyed from the ref.
	keyParams := params
	if strings.TrimSpace(keyParams.Ref) == "" && strings.TrimSpace(keyParams.ThreadID) == "" {
		// An internal caller (turn/start's relay, a recovery that named no
		// address) has no request identity of its own, so key by the ref
		// derived from the thread this relay read.
		keyParams = appwire.ThreadReadParams{Ref: subscribeParams.Ref}
	}
	relayKey, _, keyErr := relayDeliveryTarget(source, keyParams)
	if keyErr != nil {
		return relayStartTarget{}, keyErr
	}

	// Recovery re-addresses the thread by the authoritative ref the read
	// named, not by the caller's bare threadId. A source may resolve a bare
	// threadId in preference to the ref beside it (the remote hub's daemon
	// edge does), and that ID is the volatile current identity: once an
	// identity replacement moves it, re-sending it names no thread while the
	// stable ref still resolves, so every recovery attempt in the stale state
	// fails. Only the initial request keeps the caller's own addressing; the
	// first read already named the subscription's authoritative identity.
	recoveryParams := subscribeParams
	if thread.Evener.Ref != "" {
		recoveryParams.Ref = thread.Evener.Ref
		recoveryParams.ThreadID = ""
	}
	return relayStartTarget{
		source:          source,
		thread:          thread,
		threadID:        threadID,
		relayKey:        relayKey,
		subscribeParams: subscribeParams,
		recoveryParams:  recoveryParams,
	}, nil
}

// claimRelayHandle installs the placeholder handle for the target's relay key,
// or, when a relay for the key already exists, waits for it and registers this
// subscriber on it (registered reports that case). The placeholder belongs to
// the request that installed it. When that request leaves, its cancellation is
// no answer for the requests that waited: the first of them starts the relay
// itself.
func (r *hubRelay) claimRelayHandle(ctx context.Context, target relayStartTarget) (claim relayClaim, registered bool, err error) {
	relayKey, threadID, subscribeParams := target.relayKey, target.threadID, target.subscribeParams

	var relayCtx context.Context
	var relayHandle *hubRelayHandle
	var cancelRelay context.CancelFunc
	var stopInitialCancellation func() bool
	var departed <-chan struct{}
	for {
		r.mu.Lock()
		existing := r.relayed[relayKey]
		if existing == nil {
			relayCtx, cancelRelay = context.WithCancel(context.WithoutCancel(ctx))
			// relayCtx keeps the starting request's values but not its
			// cancellation, since the relay outlives that request. The
			// server that serves the relay owns it instead, from the first
			// subscribe on: its Shutdown ends the relay rather than leaving
			// it to an idle tick, which never comes while a subscriber stays
			// registered. The hook is released once the relay itself ends.
			stopOnServerShutdown := context.AfterFunc(r.server.Lifetime(), cancelRelay)
			context.AfterFunc(relayCtx, func() { stopOnServerShutdown() })
			// Label every attach this relay issues with its own key. A source
			// that keys its subscriptions by remote thread identity uses it to
			// tell this relay re-attaching from a second relay that reached the
			// same thread by another address (appsource.WithRelayIdentity).
			relayCtx = appsource.WithRelayIdentity(relayCtx, relayKey)
			relayHandle = &hubRelayHandle{ready: make(chan struct{}), ctx: relayCtx, cancel: cancelRelay}
			r.relayed[relayKey] = relayHandle
			// Read the departure signal before the subscription below can take
			// the thread's live interest from zero to one: any departure after
			// this read closes this channel, and any departure before it is
			// already reflected in the subscriber count the supervisor checks
			// first.
			departed = r.server.SubscriberDeparted()
			stopInitialCancellation = context.AfterFunc(ctx, func() {
				var cancel context.CancelFunc
				r.mu.Lock()
				if r.relayed[relayKey] == relayHandle && !relayHandle.established {
					delete(r.relayed, relayKey)
					r.finishHandleLocked(relayHandle, nil)
					cancel = relayHandle.cancel
				}
				r.mu.Unlock()
				if cancel != nil {
					cancel()
				}
			})
			r.mu.Unlock()
			if r.cfg.RelayHooks.AfterPlaceholder != nil {
				r.cfg.RelayHooks.AfterPlaceholder(threadID)
			}
			break
		}
		ready := existing.ready
		r.mu.Unlock()
		fireObserveHubRelayWait()

		if err := waitForRelayReady(ctx, ready); err != nil {
			return relayClaim{}, false, err
		}

		registerExisting := func() (bool, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			active := r.relayed[relayKey] == existing
			err := existing.err
			if !active || err != nil {
				return false, err
			}
			if r.cfg.RelayHooks.BeforeExistingRegistration != nil {
				r.cfg.RelayHooks.BeforeExistingRegistration(threadID)
			}
			if err := r.registerSubscription(ctx, relayKey, subscribeParams.ReplaceSubscription); err != nil {
				return false, err
			}
			// The answer in hand is older than what this key's subscribers
			// already have, and no later frame says so. The re-read this asks
			// for runs on the registered connection, which misses nothing.
			if target.readStart.missedFrames(existing) {
				appserver.LeadSubscription(ctx, relayKey, appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{
					ThreadID: threadID,
					Ref:      subscribeParams.Ref,
				})
			}
			return true, nil
		}
		registered, err := withDeletionTargetOwnershipLookup(ctx, r.cfg, r.targetState, subscribeParams.Ref, threadID, "", registerExisting)
		if err != nil {
			return relayClaim{}, false, err
		}
		if registered {
			return relayClaim{}, true, nil
		}
	}
	return relayClaim{relayCtx: relayCtx, relayHandle: relayHandle, cancelRelay: cancelRelay, stopInitialCancellation: stopInitialCancellation, departed: departed}, false, nil
}

func waitForRelayReady(ctx context.Context, ready <-chan struct{}) error {
	appserver.MarkSlowRead(ctx, "relay_ready", appwire.Ref{})
	defer appserver.MarkSlowRead(ctx, "hub", appwire.Ref{})
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// publishRelay subscribes the source, registers the subscriber and publishes
// the handle as established, returning the source's notification stream. The
// requests that wait for the handle share a refusal of the relay itself. A
// failure that is this request's alone sends them to start the relay.
func (r *hubRelay) publishRelay(ctx context.Context, target relayStartTarget, claim relayClaim) (<-chan appwire.Notification, error) {
	source, relayKey, threadID, subscribeParams := target.source, target.relayKey, target.threadID, target.subscribeParams
	relayCtx, relayHandle, cancelRelay, stopInitialCancellation := claim.relayCtx, claim.relayHandle, claim.cancelRelay, claim.stopInitialCancellation

	fail := func(err, shared error) error {
		r.mu.Lock()
		if r.relayed[relayKey] == relayHandle {
			delete(r.relayed, relayKey)
		}
		r.finishHandleLocked(relayHandle, shared)
		r.mu.Unlock()
		cancelRelay()
		return err
	}
	// endedLocked reports what ended the relay before it was established: this
	// request left, somebody stopped the relay, or the server shuts down.
	endedLocked := func() error {
		if r.relayed[relayKey] == relayHandle && relayCtx.Err() == nil && ctx.Err() == nil {
			return nil
		}
		return cmp.Or(relayHandle.err, ctx.Err(), context.Canceled)
	}

	r.mu.Lock()
	err := endedLocked()
	r.mu.Unlock()
	if err != nil {
		return nil, fail(err, nil)
	}
	if err := r.deletionFenceError(subscribeParams.Ref, threadID, ""); err != nil {
		return nil, fail(err, nil)
	}
	appserver.MarkSlowRead(ctx, "subscribe", appwire.Ref{})
	notifications, subscribeErr := source.SubscribeThread(relayCtx, subscribeParams)
	appserver.MarkSlowRead(ctx, "hub", appwire.Ref{})
	if fenceErr := r.deletionFenceError(subscribeParams.Ref, threadID, ""); fenceErr != nil {
		subscribeErr = fenceErr
	}
	r.mu.Lock()
	if err := endedLocked(); err != nil {
		r.mu.Unlock()
		return nil, fail(err, nil)
	}
	if subscribeErr != nil {
		r.mu.Unlock()
		return nil, fail(subscribeErr, subscribeErr)
	}
	if err := r.registerSubscription(ctx, relayKey, subscribeParams.ReplaceSubscription); err != nil {
		r.mu.Unlock()
		return nil, fail(err, nil)
	}
	relayHandle.established = true
	stopInitialCancellation()
	r.finishHandleLocked(relayHandle, nil)
	r.mu.Unlock()
	if r.cfg.RelayHooks.AfterReady != nil {
		r.cfg.RelayHooks.AfterReady(threadID)
	}
	return notifications, nil
}

// launchRelaySupervisor starts the goroutine that forwards the stream to the
// relay key's subscribers and re-attaches it when the source drops. It
// returns with the supervisor running, or with the relay canceled when the
// handle went stale first.
func (r *hubRelay) launchRelaySupervisor(target relayStartTarget, claim relayClaim, notifications <-chan appwire.Notification) error {
	relayKey, threadID := target.relayKey, target.threadID
	relayCtx, relayHandle, cancelRelay := claim.relayCtx, claim.relayHandle, claim.cancelRelay

	r.mu.Lock()
	active := r.relayed[relayKey] == relayHandle && relayCtx.Err() == nil
	err := relayHandle.err
	r.mu.Unlock()
	if !active {
		if err == nil {
			err = context.Canceled
		}
		cancelRelay()
		return err
	}
	if r.cfg.RelayHooks.BeforeLaunchCommit != nil {
		r.cfg.RelayHooks.BeforeLaunchCommit(threadID)
	}
	r.mu.Lock()
	active = r.relayed[relayKey] == relayHandle && relayCtx.Err() == nil
	err = relayHandle.err
	if !active {
		r.mu.Unlock()
		if err == nil {
			err = context.Canceled
		}
		cancelRelay()
		return err
	}
	if r.cfg.RelayHooks.BeforeSupervisor != nil {
		r.cfg.RelayHooks.BeforeSupervisor(threadID)
	}
	supervisor := &relaySupervisor{r: r, relayStartTarget: target, relayClaim: claim, notifications: notifications}
	go supervisor.run()
	r.mu.Unlock()
	return nil
}

// relaySupervisor forwards a relay's notification stream to the subscribers of
// its relay key and re-attaches the stream when the source drops. Its run
// goroutine is the only reader and writer of the fields below the embedded
// target and claim.
type relaySupervisor struct {
	r *hubRelay
	relayStartTarget
	relayClaim
	notifications <-chan appwire.Notification
	ticker        *time.Ticker
	argsByCallID  map[string]string
	backoff       relayRetryBackoff
	// turnRunning mirrors whether the thread is running a turn, tracked
	// from the thread/status/changed frames this loop already forwards,
	// so giveUpOnRunningTurn knows whether a re-dial failure is happening
	// mid-turn (spinner visibly stalled) or between turns (nothing on
	// screen is waiting, so nothing needs to be told).
	turnRunning   bool
	runningTurnID string
	// noticeAnchorEntry is the last relayed entry's ordinal + 1, 0
	// before any (the spec's notice-anchor rule, appoverlay.go's
	// anchorEntry): the entry a give-up notice anchors after.
	noticeAnchorEntry   uint64
	consecutiveFailures int
}

func (s *relaySupervisor) run() {
	s.ticker = time.NewTicker(s.r.idleInterval)
	defer s.ticker.Stop()
	defer s.cleanupRelay()
	s.argsByCallID = map[string]string{}
	for {
		if s.relayCtx.Err() != nil {
			return
		}
		if s.notifications == nil {
			result, stopped := s.subscribeForRecovery()
			if stopped {
				return
			}
			if result.err != nil {
				if isTargetDeletedError(result.err) {
					return
				}
				s.recordFailure(result.err)
				if s.waitForRetry(s.backoff.Next()) {
					return
				}
				continue
			}
			if result.notifications == nil {
				s.recordFailure(errors.New("the source returned no notification stream"))
				if s.waitForRetry(s.backoff.Next()) {
					return
				}
				continue
			}
			var firstNotification appwire.Notification
			hasFirstNotification := false
			select {
			case notification, ok := <-result.notifications:
				if !ok {
					s.recordFailure(errors.New("the source closed its notification stream"))
					if s.waitForRetry(s.backoff.Next()) {
						return
					}
					continue
				}
				firstNotification = notification
				hasFirstNotification = true
			default:
			}
			// The relay owns the recovery resync, but a source may
			// generate one itself as the first frame of a new
			// subscription (the remote hub source hands the relay the
			// subscribed read's atomic snapshot this way). Emitting the
			// relay's own resync as well would deliver two resyncs to the
			// client and force two redundant thread reads. Give the
			// source's frame precedence: it carries the subscription's
			// own authoritative identity, which survives a stable-ref
			// identity replacement that the original subscribeParams may
			// not name anymore.
			sourceResynced := hasFirstNotification && firstNotification.Method == appwire.NotifyEvenerThreadResync
			if !sourceResynced {
				s.broadcast(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{
					ThreadID: s.threadID,
					Ref:      s.subscribeParams.Ref,
				})
			}
			if hasFirstNotification {
				s.broadcastNotification(firstNotification)
			} else {
				s.backoff.Reset()
				s.consecutiveFailures = 0
			}
			s.notifications = result.notifications
		}
		select {
		case <-s.relayCtx.Done():
			return
		case <-s.departed:
			// The subscriber count can have reached zero, so check now rather
			// than at the next backstop poll.
			s.departed = s.r.server.SubscriberDeparted()
			if s.retireIfIdle() {
				return
			}
		case <-s.ticker.C:
			if s.retireIfIdle() {
				return
			}
		case notification, ok := <-s.notifications:
			if !ok {
				s.notifications = nil
				continue
			}
			s.broadcastNotification(notification)
		}
	}
}

func (s *relaySupervisor) cleanupRelay() {
	s.cancelRelay()
	s.r.mu.Lock()
	if s.r.relayed[s.relayKey] == s.relayHandle {
		delete(s.r.relayed, s.relayKey)
	}
	s.r.mu.Unlock()
}

func (s *relaySupervisor) trackRelayedThread(notification appwire.Notification) {
	switch notification.Method {
	case appwire.NotifyThreadStatusChanged:
		var params appwire.ThreadStatusChangedParams
		if json.Unmarshal(notification.Params, &params) == nil {
			s.turnRunning = params.Status.Type == appwire.ThreadStatusActive
			s.runningTurnID = params.ActiveTurnID
		}
	case appwire.NotifyHistoryUpdated:
		var params struct {
			Items []struct {
				Position *appwire.ThreadItemPosition `json:"position"`
			} `json:"items"`
		}
		if json.Unmarshal(notification.Params, &params) != nil {
			return
		}
		for _, item := range params.Items {
			if item.Position != nil {
				s.noticeAnchorEntry = max(s.noticeAnchorEntry, item.Position.Entry+1)
			}
		}
	}
}

// giveUpOnRunningTurn tells the reader what the unreachable source can
// no longer say: nothing runs the turn any more, and why. It publishes
// the idle status, which owns the session status; an error notice in
// the running turn naming the last re-dial failure; and a resync, so
// the client re-reads: the turn never completed reads as an open turn
// with nothing running it. It fires at most once per stall: clearing
// turnRunning makes every later call in the same stall a no-op, so
// continued backoff never re-broadcasts them.
//
// The notice is published live and nowhere else. This loop serves
// only sources without an atomic relay session (remote hubs and other
// federated sources; a local daemon's death takes the relay session's
// DaemonGoneResync path instead), and the client's re-read goes to the
// same unreachable source and fails, which leaves its history and
// overlay, the notice included, as they were. The notice anchors after
// the latest history this relay forwarded, and at the start of history
// only when it forwarded none.
//
// Both frames name the relay's target. The synthesized failure is the
// turn's; the session STATUS is thread/status/changed's, never
// turn/completed's — the daemon's real failure exit emits the same
// pair (agent/session_lifecycle.go's endInputAtTurnFailure announces
// EventSessionEnd{Reason:"turn_failed"} as
// thread/status/changed(systemError)). The synthesized frame keeps
// idle: a lost connection is not a recorded turn failure, and the
// roster marks a dead daemon errored. Without the status frame the
// client would keep the session active with Stop and Steer still
// showing and Send withheld — the exact stall this exists to end. The
// capabilities are the hub's own answer for a session whose daemon is
// gone (relayGaveUpCapabilities, the set a past read returns), because
// the departing daemon's set describes the turn that is over.
func (s *relaySupervisor) giveUpOnRunningTurn(cause error) {
	if !s.turnRunning {
		return
	}
	s.turnRunning = false
	s.r.log.Info(fmt.Sprintf("relay for %s gave up on its running turn after %d failed re-dials: %v", s.relayKey, s.consecutiveFailures, cause))
	s.broadcast(appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
		ThreadID:     s.threadID,
		Ref:          s.subscribeParams.Ref,
		Status:       appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
		Capabilities: relayGaveUpCapabilities(s.r.cfg, s.relayKey, s.thread),
	})
	s.broadcast(appwire.NotifyOverlayUpserted, appwire.OverlayUpsertedParams{
		ThreadID: s.threadID,
		Ref:      s.subscribeParams.Ref,
		Item:     relayGaveUpNotice(s.runningTurnID, s.noticeAnchorEntry, cause),
	})
	s.broadcast(appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{
		ThreadID: s.threadID,
		Ref:      s.subscribeParams.Ref,
	})
}

func (s *relaySupervisor) recordFailure(cause error) {
	s.consecutiveFailures++
	if s.consecutiveFailures >= relayGiveUpAfterFailures {
		s.giveUpOnRunningTurn(cause)
	}
}

// broadcast counts the frame before sending it: a reader registering under
// r.mu either sees it counted or is registered when it is sent.
func (s *relaySupervisor) broadcast(method string, params any) {
	s.r.mu.Lock()
	s.relayHandle.frames++
	s.r.mu.Unlock()
	s.r.server.Broadcast(s.relayKey, method, params)
}

func (s *relaySupervisor) broadcastNotification(notification appwire.Notification) {
	s.backoff.Reset()
	s.consecutiveFailures = 0
	s.trackRelayedThread(notification)
	if s.source.ID() == appwire.LocalSourceID {
		notification = enrichOutputImageNotification(s.thread.SessionID, s.thread.CWD, s.argsByCallID, notification)
	}
	s.broadcast(notification.Method, notification.Params)
	s.r.wakeNavigation(s.relayHandle, s.thread, s.source, notification)
}

func (s *relaySupervisor) retireIfIdle() bool {
	if s.r.server.SubscriberCount(s.relayKey) != 0 {
		return false
	}
	if s.r.cfg.RelayHooks.IdleExit != nil {
		s.r.cfg.RelayHooks.IdleExit(s.threadID)
	}
	s.r.mu.Lock()
	if s.r.server.SubscriberCount(s.relayKey) != 0 {
		s.r.mu.Unlock()
		return false
	}
	if s.r.relayed[s.relayKey] == s.relayHandle {
		delete(s.r.relayed, s.relayKey)
	}
	s.r.mu.Unlock()
	if s.r.cfg.RelayHooks.AfterIdleDelete != nil {
		s.r.cfg.RelayHooks.AfterIdleDelete(s.threadID)
	}
	s.cancelRelay()
	return true
}

func (s *relaySupervisor) waitForRetry(delay time.Duration) bool {
	waitCtx, cancelWait := context.WithCancel(s.relayCtx)
	// waitErr is written before waitDone closes, so it is readable after any
	// receive from waitDone.
	var waitErr error
	waitDone := make(chan struct{})
	go func() {
		waitErr = s.r.retryClock.Wait(waitCtx, delay)
		close(waitDone)
	}()
	for {
		select {
		case <-waitDone:
			cancelWait()
			return waitErr != nil
		case <-s.relayCtx.Done():
			cancelWait()
			<-waitDone
			return true
		case <-s.departed:
			s.departed = s.r.server.SubscriberDeparted()
			if s.retireIfIdle() {
				cancelWait()
				<-waitDone
				return true
			}
		case <-s.ticker.C:
			if s.retireIfIdle() {
				cancelWait()
				<-waitDone
				return true
			}
		}
	}
}

func (s *relaySupervisor) subscribeForRecovery() (hubRelaySubscriptionResult, bool) {
	result := make(chan hubRelaySubscriptionResult, 1)
	go func() {
		if err := s.r.backgroundFenceError(s.subscribeParams.Ref, s.threadID); err != nil {
			result <- hubRelaySubscriptionResult{err: err}
			return
		}
		notifications, err := subscribeRelayRecovery(s.relayCtx, s.source, s.recoveryParams)
		if fenceErr := s.r.backgroundFenceError(s.subscribeParams.Ref, s.threadID); fenceErr != nil {
			err = fenceErr
		}
		result <- hubRelaySubscriptionResult{notifications: notifications, err: err}
	}()
	for {
		select {
		case got := <-result:
			return got, false
		case <-s.relayCtx.Done():
			return <-result, true
		case <-s.departed:
			s.departed = s.r.server.SubscriberDeparted()
			if s.retireIfIdle() {
				return <-result, true
			}
		case <-s.ticker.C:
			if s.retireIfIdle() {
				return <-result, true
			}
		}
	}
}

func (r *hubRelay) startRelay(ctx context.Context, source appsource.Source, params appwire.ThreadReadParams, thread appwire.Thread) error {
	return r.startRelayAfterRead(ctx, source, params, thread, nil)
}

// beginRead notes, before a non-atomic source is read for a client, what the
// thread's relay has sent so far, for startRelayAfterRead. It returns nil when
// the client's connection already receives the relay's frames.
func (r *hubRelay) beginRead(ctx context.Context, source appsource.Source, params appwire.ThreadReadParams) *relayReadStart {
	if _, atomic := source.(appsource.RelaySessionSource); atomic {
		return nil
	}
	relayKey, _, err := relayDeliveryTarget(source, params)
	if err != nil || appserver.Subscribed(ctx, relayKey) {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	start := &relayReadStart{handle: r.relayed[relayKey]}
	if start.handle != nil {
		start.frames = start.handle.frames
	}
	return start
}

// startRelayAfterRead registers the caller for the frames that follow the
// answer it just read. When frames went by between the start of that read and
// the registration, the caller's first frame is a resync.
func (r *hubRelay) startRelayAfterRead(ctx context.Context, source appsource.Source, params appwire.ThreadReadParams, thread appwire.Thread, readStart *relayReadStart) error {
	_, err := appserver.RetrySubscription(ctx, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, r.startRelayOnce(ctx, source, params, thread, readStart)
	})
	return err
}
