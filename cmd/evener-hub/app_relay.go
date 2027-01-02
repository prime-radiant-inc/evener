package hub

import (
	"context"
	"encoding/json"
	"errors"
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

	mu              sync.Mutex
	relayed         map[string]*hubRelayHandle
	pending         map[string]map[*relayKeyState]*hubRelayHandle
	canonical       map[appwire.Ref]*hubRelayHandle
	generations     map[string]uint64
	startRecovering map[string]struct{}
}

// startRelayRecoveryMaxAttempts bounds hub-owned relay attach retries after a
// failed thread/start attach. With relayRetryBackoff (100ms doubling to 5s),
// six attempts cover roughly 6.3s of transient startup trouble without
// retrying indefinitely on a permanently broken target.
const startRelayRecoveryMaxAttempts = 6

func newHubRelay(server *appserver.Server, cfg hubcore.WebConfig, sources *appsource.Registry) *hubRelay {
	retryClock := newRelayRetryClock()
	if cfg.RelayHooks.RetryWait != nil {
		retryClock = relayRetryClockFunc(cfg.RelayHooks.RetryWait)
	}
	return &hubRelay{
		server:          server,
		cfg:             cfg,
		sources:         sources,
		idleInterval:    hubRelayIdleInterval,
		targetState:     deletionTargetState,
		log:             hubLogFor(cfg),
		retryClock:      retryClock,
		relayed:         map[string]*hubRelayHandle{},
		pending:         map[string]map[*relayKeyState]*hubRelayHandle{},
		canonical:       map[appwire.Ref]*hubRelayHandle{},
		generations:     map[string]uint64{},
		startRecovering: map[string]struct{}{},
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

func (r *hubRelay) deletionFenceError(ref, threadID, clientMutationID string) error {
	return r.targetState.fenceError(r.cfg, ref, threadID, ref, clientMutationID)
}

func (r *hubRelay) sourceForThreadWithDeletionFence(ctx context.Context, ref, threadID string) (appsource.Source, error) {
	return withDeletionTargetOwnershipLookup(ctx, r.cfg, r.targetState, ref, threadID, "", func() (appsource.Source, error) {
		return sourceForThread(r.sources, ref, threadID)
	})
}

func (r *hubRelay) backgroundFenceError(ref, threadID string) error {
	return r.deletionFenceError(ref, threadID, "")
}

// Only the relay's delivery loop calls wakeNavigation. A status is a wake,
// never evidence that a question was answered. So is a delegate that works
// although its daemon has not listed it yet, if somebody has it open: its
// readers wait for that listing.
// Keep at most one follow-up while the authoritative read runs, without holding
// up acknowledgments.
func (r *hubRelay) wakeNavigation(h *hubRelayHandle, thread appwire.Thread, source appsource.Source, n appwire.Notification) {
	if (n.Method != appwire.NotifyThreadStatusChanged && n.Method != appwire.NotifyEvenerDelegateUpdated) || thread.Evener.Kind == "subagent" {
		return
	}
	ref, err := appwire.ParseRef(thread.Evener.Ref)
	var status appwire.ThreadStatusChangedParams
	if err != nil || json.Unmarshal(n.Params, &status) != nil || status.ThreadID == "" || status.Ref != thread.Evener.Ref {
		return
	}
	local := ref.SourceID == appwire.LocalSourceID
	if n.Method == appwire.NotifyEvenerDelegateUpdated {
		var update appwire.EvenerDelegateParams
		if !local || r.cfg.Roster == nil || json.Unmarshal(n.Params, &update) != nil || update.Delegate.Lifecycle != string(appwire.DelegatePhaseRunning) ||
			r.server.SubscriberCount(localAppRef(update.Delegate.ChildSessionID)) == 0 ||
			r.cfg.Roster.ServesSubagent(thread.SessionID, update.Delegate.ChildSessionID) {
			return
		}
	}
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
			if fenceErr := r.deletionFenceError(params.Ref, params.ThreadID, params.ClientMutationID); fenceErr != nil {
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
	return withDeletionTargetOwnershipLookup(ctx, r.cfg, r.targetState, params.Ref, params.ThreadID, params.ClientMutationID, func() (appwire.TurnStartResponse, error) {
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

func (r *hubRelay) attachRelayForThread(ctx context.Context, source appsource.Source, ref string, thread appwire.Thread) error {
	if _, atomic := source.(appsource.RelaySessionSource); atomic {
		_, err := r.prepareRelay(ctx, source, appwire.ThreadReadParams{Ref: ref, ThreadID: thread.ID, IncludeTurns: false})
		return err
	}
	return r.startRelay(ctx, source, appwire.ThreadReadParams{Ref: ref, IncludeTurns: false}, thread)
}

func (r *hubRelay) startRelayForThread(ctx context.Context, thread appwire.Thread) error {
	ref, threadID := relayThreadRef(thread)
	if threadID == "" {
		return nil
	}
	source, err := r.sourceForThreadWithDeletionFence(ctx, ref, thread.ID)
	if err != nil {
		return nil //nolint:nilerr // best-effort relay: an unresolvable source means nothing to relay, not a caller error
	}
	if relayErr := r.attachRelayForThread(ctx, source, ref, thread); relayErr != nil {
		if isSessionUnavailableError(relayErr) {
			return nil
		}
		return relayErr
	}
	return nil
}

func isTerminalSessionUnavailableError(err error) bool {
	if !isSessionUnavailableError(err) {
		return false
	}
	data, ok := typedWireErrorData(err)
	return !ok || data.RetryDisposition != appwire.RetryDispositionAutomatic
}

func shouldRetryStartRelayError(err error) bool {
	if err == nil || isTargetDeletedError(err) || errors.Is(err, appsource.ErrSourceNotFound) {
		return false
	}
	return !isTerminalSessionUnavailableError(err)
}

func (r *hubRelay) startRelayForThreadWithRecovery(ctx context.Context, thread appwire.Thread) error {
	ref, threadID := relayThreadRef(thread)
	if threadID == "" {
		return nil
	}
	thread.ID = threadID
	source, err := r.sourceForThreadWithDeletionFence(ctx, ref, threadID)
	if err != nil {
		if shouldRetryStartRelayError(err) {
			return err
		}
		return nil //nolint:nilerr // terminal deletion, missing source, or non-retryable unavailability means nothing to relay
	}
	if relayErr := r.attachRelayForThread(ctx, source, ref, thread); relayErr != nil {
		if !shouldRetryStartRelayError(relayErr) {
			return nil
		}
		return relayErr
	}
	return nil
}

// scheduleStartRelayRecovery retries attaching the hub relay for a session
// whose initial thread/start attach failed, without binding to the starting
// client's connection or request lifetime. The loop exits once attached, when
// the target is deleted or terminally unavailable, when retries are exhausted,
// or when the server shuts down.
func (r *hubRelay) scheduleStartRelayRecovery(ctx context.Context, thread appwire.Thread) {
	ref, threadID := relayThreadRef(thread)
	if threadID == "" || r.server.Lifetime().Err() != nil {
		return
	}
	thread.ID = threadID
	r.mu.Lock()
	if _, active := r.startRecovering[ref]; active {
		r.mu.Unlock()
		return
	}
	r.startRecovering[ref] = struct{}{}
	r.mu.Unlock()

	bgCtx, cancel := context.WithCancel(appserver.WithoutConnection(context.WithoutCancel(ctx)))
	stopOnShutdown := context.AfterFunc(r.server.Lifetime(), cancel)
	go func() {
		defer func() {
			stopOnShutdown()
			cancel()
			r.mu.Lock()
			delete(r.startRecovering, ref)
			r.mu.Unlock()
		}()
		var backoff relayRetryBackoff
		for attempt := range startRelayRecoveryMaxAttempts {
			if err := r.retryClock.Wait(bgCtx, backoff.Next()); err != nil {
				return
			}
			if r.backgroundFenceError(ref, threadID) != nil {
				return
			}
			source, err := r.sourceForThreadWithDeletionFence(bgCtx, ref, threadID)
			if err != nil {
				if !shouldRetryStartRelayError(err) || r.backgroundFenceError(ref, threadID) != nil {
					return
				}
				continue
			}
			err = r.attachRelayForThread(bgCtx, source, ref, thread)
			if err == nil {
				return
			}
			if !shouldRetryStartRelayError(err) || r.backgroundFenceError(ref, threadID) != nil {
				return
			}
			r.log.Debug("Retrying live-update attach for started session", "ref", ref, "attempt", attempt+1, "error", err)
		}
		r.log.Warn("Stopped retrying live-update attach for started session", "ref", ref, "attempts", startRelayRecoveryMaxAttempts)
	}()
}

// resyncResumedThread tells the clients subscribed to a session that a daemon
// serves it again. A client that opened the session while it was stopped holds
// a subscription to saved history, which no frame of the new daemon reaches;
// its re-read subscribes to the daemon. Sending the re-read signal rather than
// attaching the relay here keeps a session nobody has open free of a
// daemon-side subscription, which the daemon would count as a viewer. The
// signal is idempotent, and it takes no ownership: the re-read it asks for is
// the one that is fenced. The readers of the session's delegates are told
// when the daemon serves those, see resyncDelegates.
func (r *hubRelay) resyncResumedThread(thread appwire.Thread) {
	ref, threadID := relayThreadRef(thread)
	if threadID == "" {
		return
	}
	r.resyncLocalThread(ref, threadID)
}

// resyncDelegates tells the readers of delegates to read again. The roster
// calls it once a daemon serves them: until then a read of a delegate was
// answered from saved history, however often the client asked.
func (r *hubRelay) resyncDelegates(childIDs []string) {
	for _, id := range childIDs {
		r.resyncLocalThread(localAppRef(id), id)
	}
}

// resyncUnfencedSession tells the clients that have a session or one of its
// delegates open that no daemon of another protocol holds it any longer. They
// read it while it was fenced, and what they read withholds every action until
// they read again.
func (r *hubRelay) resyncUnfencedSession(was hubcore.LiveEntry) {
	r.resyncLocalThread(hubcore.LiveRowRef(was), was.SessionID)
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
		r.log.Warn(fmt.Sprintf("readers of the delegates of %s are not told to read again: %v", was.SessionID, err))
	}
	r.resyncDelegates(delegates)
}

func (r *hubRelay) resyncLocalThread(ref, threadID string) {
	broadcastLocalThread(r.server, ref, threadID, appwire.NotifyEvenerThreadResync, appwire.ThreadResyncParams{ThreadID: threadID, Ref: ref})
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
