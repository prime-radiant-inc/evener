package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

// hubRelay owns the relay bookkeeping (mu guards the four maps; the *Locked
// helpers are in app_relay_state.go) and the values its background goroutines
// capture when the relay is built.
type hubRelay struct {
	server  *appserver.Server
	cfg     hubcore.WebConfig
	sources *appsource.Registry
	// idleInterval and targetState are read once here, never from the live
	// seam: the relay's background goroutines outlive the request that
	// started them and fence against the lookup captured at construction.
	idleInterval time.Duration
	targetState  deletionTargetLookup
	log          *slog.Logger
	retryClock   relayRetryClock

	mu          sync.Mutex
	relayed     map[string]*hubRelayHandle
	pending     map[string]map[*relayKeyState]*hubRelayHandle
	canonical   map[appwire.Ref]*hubRelayHandle
	generations map[string]uint64
}

func newHubRelay(server *appserver.Server, cfg hubcore.WebConfig, sources *appsource.Registry) *hubRelay {
	retryClock := newRelayRetryClock()
	if cfg.RelayHooks.RetryWait != nil {
		retryClock = relayRetryClockFunc(cfg.RelayHooks.RetryWait)
	}
	return &hubRelay{
		server:       server,
		cfg:          cfg,
		sources:      sources,
		idleInterval: hubRelayIdleInterval,
		targetState:  deletionTargetState,
		log:          hubLogFor(cfg),
		retryClock:   retryClock,
		relayed:      map[string]*hubRelayHandle{},
		pending:      map[string]map[*relayKeyState]*hubRelayHandle{},
		canonical:    map[appwire.Ref]*hubRelayHandle{},
		generations:  map[string]uint64{},
	}
}

func (r *hubRelay) registerSubscription(ctx context.Context, relayKey string, replace bool, expectedLifecycle ...string) error {
	if r.cfg.RelayHooks.RegisterSubscription != nil {
		if !r.cfg.RelayHooks.RegisterSubscription(ctx, relayKey, replace) {
			return context.Canceled
		}
		return nil
	}
	return appserver.SubscribeWithAdmission(ctx, relayKey, replace, expectedLifecycle...)
}

func (r *hubRelay) backgroundFenceError(ref, threadID string) error {
	return r.targetState.fenceError(r.cfg, ref, threadID, ref, "")
}

// Only the relay's delivery loop calls wakeNavigation. A status is a wake,
// never evidence that a question was answered. Keep at most one follow-up
// while the authoritative read runs, without holding up acknowledgments.
func (r *hubRelay) wakeNavigation(h *hubRelayHandle, thread appwire.Thread, source appsource.Source, n appwire.Notification) {
	if n.Method != appwire.NotifyThreadStatusChanged || thread.Evener.Kind == "subagent" {
		return
	}
	ref, err := appwire.ParseRef(thread.Evener.Ref)
	var status appwire.ThreadStatusChangedParams
	if err != nil || json.Unmarshal(n.Params, &status) != nil || status.ThreadID == "" || status.Ref != thread.Evener.Ref {
		return
	}
	local := ref.SourceID == appwire.LocalSourceID
	if local {
		if r.cfg.Roster == nil || status.ThreadID != thread.ID {
			return
		}
	} else if r.cfg.RemoteThreadCache == nil || source == nil || source.ID() != ref.SourceID {
		return
	}
	if h.navigationWake == nil {
		h.navigationWake = make(chan relayNavigationTarget, 1)
		go r.followNavigation(h, source, local)
	}
	// Clear can replace the session at a stable workspace ref. The sole
	// sender can always replace a pending wake with the latest identity.
	select {
	case <-h.navigationWake:
	default:
	}
	h.navigationWake <- relayNavigationTarget{ref: status.Ref, threadID: status.ThreadID, sessionID: thread.SessionID}
}

func (r *hubRelay) followNavigation(h *hubRelayHandle, source appsource.Source, local bool) {
	for {
		var target relayNavigationTarget
		select {
		case <-h.ctx.Done():
			return
		case target = <-h.navigationWake:
		}
		ctx, cancel := context.WithTimeout(h.ctx, 2*time.Second)
		if !local {
			r.cfg.RemoteThreadCache.RefreshStatus(ctx, r.sources, source, target.ref, target.threadID)
		} else if row, ok := r.cfg.Roster.Find(target.sessionID); ok && !row.Crashed && row.ThreadID == target.threadID {
			_ = r.cfg.Roster.RefreshEntry(ctx, row.Entry)
		}
		cancel()
	}
}

func (r *hubRelay) startTurn(ctx context.Context, source appsource.Source, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	readParams := appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID, IncludeTurns: false}
	var (
		prepared appwire.ThreadReadResponse
		err      error
	)
	if params.RequireIdle {
		// Scheduled RequireIdle starts must not create a daemon-side relay
		// subscription on an unwatched target, which escalation checks count
		// as a live viewer.
		prepared, err = source.ReadThread(ctx, readParams)
	} else {
		prepared, err = r.prepareRelay(ctx, source, readParams)
	}
	if err != nil {
		if isTargetDeletedError(err) {
			if fenceErr := deletionFenceError(r.cfg, params.Ref, params.ThreadID, params.ClientMutationID); fenceErr != nil {
				return appwire.TurnStartResponse{}, fenceErr
			}
		}
		if daemonOwnershipMayHaveChanged(err) {
			if restartErr := refreshDaemonRestartRequiredError(ctx, r.cfg, params.Ref, params.ThreadID, params.ClientMutationID); restartErr != nil {
				return appwire.TurnStartResponse{}, restartErr
			}
		}
		if params.RequireIdle {
			// A schedule judges a failed run by the failure itself.
			return appwire.TurnStartResponse{}, err
		}
		return appwire.TurnStartResponse{}, uncheckedError{err}
	}
	// The relay's read also supplies the input capability verdict, including
	// after a resume, without taking a second daemon snapshot.
	if err := prepareInputMode(ctx, source, params.Ref, params.ThreadID, params.Input, params.ExpectedAskRevision, params.ExpectedAskBootGeneration, &prepared.Thread); err != nil {
		if !params.RequireIdle {
			err = refusedBeforeSend(params.ClientMutationID, err)
		}
		return appwire.TurnStartResponse{}, err
	}
	return withDeletionTargetOwnership(ctx, r.cfg, params.Ref, params.ThreadID, params.ClientMutationID, func() (appwire.TurnStartResponse, error) {
		return source.StartTurn(ctx, params)
	})
}

// relayThreadRef normalizes the thread's delivery ref the relay attaches
// under: the evener ref when present, else the thread's source and id.
func relayThreadRef(thread appwire.Thread) (ref, threadID string) {
	if thread.ID == "" {
		thread.ID = thread.SessionID
	}
	if thread.Evener.Ref != "" {
		return thread.Evener.Ref, thread.ID
	}
	sourceID := strings.TrimSpace(thread.Source)
	if sourceID == "" {
		sourceID = "local"
	}
	return appwire.Ref{SourceID: sourceID, ThreadID: thread.ID}.String(), thread.ID
}

func (r *hubRelay) startRelayForThread(ctx context.Context, thread appwire.Thread) error {
	ref, threadID := relayThreadRef(thread)
	if threadID == "" {
		return nil
	}
	source, err := sourceForThreadWithDeletionFence(ctx, r.cfg, r.sources, ref, thread.ID)
	if err != nil {
		return nil //nolint:nilerr // best-effort relay: an unresolvable source means nothing to relay, not a caller error
	}
	var relayErr error
	if _, atomic := source.(appsource.RelaySessionSource); atomic {
		_, relayErr = r.prepareRelay(ctx, source, appwire.ThreadReadParams{Ref: ref, ThreadID: thread.ID, IncludeTurns: false})
	} else {
		relayErr = r.startRelay(ctx, source, appwire.ThreadReadParams{Ref: ref, IncludeTurns: false}, thread)
	}
	if relayErr != nil {
		if isSessionUnavailableError(relayErr) {
			return nil
		}
		return relayErr
	}
	return nil
}

// resyncResumedThread tells the clients subscribed to a session that a daemon
// serves it again. A client that opened the session while it was stopped holds
// a subscription to saved history, which no frame of the new daemon reaches;
// its re-read subscribes to the daemon. Sending the re-read signal rather than
// attaching the relay here keeps a session nobody has open free of a
// daemon-side subscription, which the daemon would count as a viewer. The
// signal is idempotent, and it takes no ownership: the re-read it asks for is
// the one that is fenced.
func (r *hubRelay) resyncResumedThread(thread appwire.Thread) {
	ref, threadID := relayThreadRef(thread)
	if threadID == "" {
		return
	}
	source, err := sourceForThread(r.sources, ref, threadID)
	if err != nil {
		return // best-effort: an unresolvable source means nothing to signal
	}
	// A client subscribed under the identity its own read named: the session,
	// or the ref of a conversation the session took over.
	sessionKey, _, err := relayDeliveryTarget(source, appwire.ThreadReadParams{Ref: ref, ThreadID: threadID})
	if err != nil {
		return
	}
	keys := []string{sessionKey}
	if refKey, _, err := threadRelayTarget(source, appwire.ThreadReadParams{Ref: ref}); err == nil && refKey != sessionKey {
		keys = append(keys, refKey)
	}
	for _, key := range keys {
		r.server.Broadcast(key, appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{
			ThreadID: threadID,
			Ref:      ref,
		})
	}
}

// resyncUnfencedSession tells the clients that have a session or one of its
// delegates open that no daemon of another protocol holds it any longer. They
// read it while it was fenced, and what they read withholds every action until
// they read again.
func (r *hubRelay) resyncUnfencedSession(was hubcore.LiveEntry) {
	resync := func(ref, threadID string) {
		broadcastLocalThread(r.server, ref, threadID, appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{ThreadID: threadID, Ref: ref})
	}
	resync(hubcore.LiveRowRef(was), was.SessionID)
	stateDir := was.StateDir
	if stateDir == "" && r.cfg.Past != nil {
		if saved, ok := r.cfg.Past.Find(was.SessionID); ok {
			stateDir = saved.StateDir
		}
	}
	if stateDir == "" {
		return
	}
	delegates, err := agent.SessionOwnedDelegateIDs(r.server.Lifetime(), stateDir, was.SessionID)
	if err != nil {
		r.log.Warn(fmt.Sprintf("readers of the delegates of %s are not told that its daemon is gone: %v", was.SessionID, err))
	}
	for _, id := range delegates {
		resync(localAppRef(id), id)
	}
}

// broadcastLocalThread tells every client that has a local session open. A
// client is subscribed under the identity its own read named: the session, or
// the ref of a conversation the session took over.
func broadcastLocalThread(server *appserver.Server, ref, threadID, method string, params any) {
	server.Broadcast(ref, method, params)
	if session := localAppRef(threadID); session != ref {
		server.Broadcast(session, method, params)
	}
}
