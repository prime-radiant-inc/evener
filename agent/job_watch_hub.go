package agent

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/appwire"
)

const (
	// hubWatchStateOutageBudget bounds how long the rebind loop keeps a watch
	// armed through failed state reads or retryable rebind attempts, before
	// connection recovery counts as exhausted and the watch ends durably with
	// re-registration guidance. A connection restored and rebound inside the
	// budget retains the watch (job-control.md).
	hubWatchStateOutageBudget = 2 * time.Minute
	// hubWatchStateRetryCeiling caps the backoff between failed state reads.
	hubWatchStateRetryCeiling = 30 * time.Second
)

type hubAnswerLookup func(ref, instance, generation, ancestor, candidate string) (bool, error)

func (s *Session) configureHubWatchRuntime(ctx context.Context, args map[string]any) (any, error) {
	ordinary, err := watch.ParseHubOrdinary(args)
	if err != nil {
		return nil, appwire.InvalidParams(err.Error())
	}
	if args["operation"] != "create" {
		return nil, appwire.InvalidParams("hub watches require operation=create")
	}
	encoded, err := json.Marshal(args["hub"])
	if err != nil {
		return nil, err
	}
	var request appwire.SessionWatchRequest
	decoded, err := hubtool.DecodeArguments[appwire.SessionWatchRequest](encoded)
	if err != nil {
		return nil, err
	}
	request = *decoded
	if request.Scope == "top_level" {
		var supplied map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &supplied); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
		_, refPresent := supplied["ref"]
		_, completionPresent := supplied["completion"]
		_, eventsPresent := supplied["events"]
		if refPresent || completionPresent || eventsPresent {
			return nil, appwire.InvalidParams("scope cannot combine ref, completion or events")
		}
	} else {
		if request.Scope != "" {
			return nil, appwire.InvalidParams("unsupported watch scope")
		}
		if _, err := appwire.ParseRef(request.Ref); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
	}
	// The roster's events are fixed and not selectable, so every has no kind
	// to count there; the single-kind rule for target watches lives in
	// hubtool.ValidateWatchSelectors, which configureHubWatchContext re-checks for
	// the seam it owns.
	if ordinary.Every > 0 && request.Scope == "top_level" {
		return nil, appwire.InvalidParams("invalid_request: every counts one selected event kind, and the top-level roster watch's events are fixed: new, needs_you, error, disappeared")
	}
	// Request-shape validation runs before the client is touched, so a
	// malformed watch fails fast without a round trip.
	if request.Scope == "" {
		if err := hubtool.ValidateWatchSelectors(request.Events, request.Completion, ordinary.Every); err != nil {
			return nil, appwire.InvalidParams(err.Error())
		}
	}
	s.mu.Lock()
	client, enabled, closing := s.hub.Client(), s.hub.Enabled(), s.closing
	s.mu.Unlock()
	if client == nil {
		client = s.waitForHubClient(ctx, hubClientBindingWait)
	}
	if client == nil || !enabled || closing {
		return nil, appwire.InvalidRequest("Manager tool unavailable")
	}
	state, err := client.State(ctx)
	if err != nil {
		return nil, err
	}
	if !state.Manager {
		return nil, appwire.InvalidRequest("session is not a Manager")
	}
	var rosterManager *jobmgr.Manager
	if request.Scope == "top_level" {
		rosterManager, err = sessionJobManager(s)
		if err != nil {
			return nil, err
		}
		unlock, err := rosterManager.LockHubRosterReplacement(ctx)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	var rosterHandoffID string
	var rosterHandoffDone <-chan struct{}
	defer func() {
		if rosterHandoffID != "" {
			if rosterManager.OwnsRosterConsumer(rosterHandoffID, rosterHandoffDone) {
				_ = rosterManager.EndHubWatchUntilPersisted(rosterHandoffID, "roster replacement subscription failed", nil)
			}
		}
	}()
	if rosterManager != nil {
		id, done := rosterManager.RosterConsumer()
		if done != nil {
			rosterHandoffID, rosterHandoffDone = id, done
			s.cancelHubWatch(id)
			select {
			case <-done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	watchCtx, cancel := context.WithCancel(context.Background())
	stopSetupCancellation := context.AfterFunc(ctx, cancel)
	defer stopSetupCancellation()
	// Pair the transport with the binding it is opened against: a handoff or
	// binding change during setup must not leave it carrying an older signal.
	s.mu.Lock()
	client, enabled, closing = s.hub.Client(), s.hub.Enabled(), s.closing
	boundSignal := s.hub.WatchSignal()
	s.mu.Unlock()
	if client == nil || !enabled || closing {
		cancel()
		return nil, appwire.InvalidRequest("Manager tool unavailable")
	}
	updates, err := client.Watch(watchCtx, request)
	if err != nil {
		cancel()
		return nil, err
	}
	var first appwire.SessionWatchUpdate
	select {
	case first = <-updates:
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
	if (request.Scope == "top_level" && (first.Roster == nil || !first.Roster.Initial)) || (request.Scope == "" && (first.Snapshot == nil || first.Metadata.Ref != request.Ref || first.Metadata.InstanceID == "" || first.Metadata.GenerationID == "")) {
		cancel()
		return nil, appwire.Unavailable("observation has no authoritative target generation")
	}
	jm, err := sessionJobManager(s)
	if err != nil {
		cancel()
		return nil, err
	}
	var result watch.Result
	if request.Scope == "top_level" {
		result, err = jm.ConfigureHubRosterWatch(ctx, state.Ref, ordinary.Note)
	} else {
		result, err = jm.ConfigureHubWatchContext(ctx, request.Ref, first.Metadata.InstanceID, first.Metadata.GenerationID, state.Ref, request.Events, request.Completion, ordinary.Note, ordinary.Every)
	}
	if err != nil {
		cancel()
		return nil, err
	}
	// Stop the setup-context bridge before installing the subscription. This
	// resolves the handoff: cancellation that already won must clear the durable
	// registration, while cancellation after this point no longer owns the
	// established watch.
	stopSetupCancellation()
	if err := ctx.Err(); err != nil {
		cancel()
		if endErr := jm.EndHubWatchUntilPersisted(result.WatchID, "setup canceled after registration", nil); endErr != nil {
			return nil, errors.Join(err, endErr)
		}
		return nil, err
	}
	if err := watchCtx.Err(); err != nil {
		if endErr := jm.EndHubWatchUntilPersisted(result.WatchID, "setup canceled after registration", nil); endErr != nil {
			return nil, errors.Join(err, endErr)
		}
		return nil, err
	}
	var done chan struct{}
	if request.Scope == "top_level" {
		done = make(chan struct{})
	}
	installed := s.installHubWatchSubscription(jm, result.WatchID, cancel, done)
	// A rejected install means another registration already installed a consumer
	// or the durable watch ended; do not end the winner in the deferred cleanup.
	rosterHandoffID = ""
	if installed {
		if request.Scope == "top_level" {
			// Only the installed transport may reset revisions or apply its initial.
			// The replacement gate keeps another setup out until this is complete.
			rosterHandoffID, rosterHandoffDone = result.WatchID, done
			jm.ResetHubRosterRevision(result.WatchID)
			if err := jm.OnHubRoster(result.WatchID, first); err != nil {
				s.cancelHubWatch(result.WatchID)
				close(done)
				return nil, err
			}
			rosterHandoffID = ""
		}
		go s.consumeHubWatch(watchCtx, result.WatchID, request, state.Ref, state.InstanceID, boundSignal, updates, first, done)
	}
	return watch.MarshalResult(result, jobToolResultDefaultMaxChar)
}

func (s *Session) installHubWatchSubscription(jm *jobmgr.Manager, id string, cancel context.CancelFunc, done ...chan struct{}) bool {
	s.mu.Lock()
	retired, installed := s.hub.InstallWatchLocked(id, cancel, jm.HubWatchPresent, func() {
		if len(done) != 0 && done[0] != nil {
			jm.RecordRosterConsumerDone(id, done[0])
		}
	})
	s.mu.Unlock()
	if !installed {
		cancel()
		return false
	}
	for _, stop := range retired {
		stop()
	}
	return true
}

func (s *Session) cancelHubWatch(id string) {
	s.hub.CancelWatch(&s.mu, id)
}

// consumeHubWatch owns just a transport subscription. The job manager owns
// durable watch state, delivery identities, provenance and restart teardown.
// callerRef and callerInstance name the Manager whose binding admitted the
// watch: a recheck ends the watch if the binding no longer serves that same
// Manager session. boundSignal identifies the hub binding the consumed
// transport was opened against: a change since then means a replacement
// transport exists, so a closed stream is a rebind rather than a stream
// that ended on a healthy connection. It is passed in because the consumer
// goroutine can start after that replacement is installed.
func (s *Session) consumeHubWatch(ctx context.Context, id string, request appwire.SessionWatchRequest, callerRef, callerInstance string, boundSignal <-chan struct{}, updates <-chan appwire.SessionWatchUpdate, initial appwire.SessionWatchUpdate, done ...chan struct{}) {
	if len(done) != 0 && done[0] != nil {
		defer close(done[0])
	}
	defer s.cancelHubWatch(id)
	jm := s.jobManager
	if jm == nil {
		return
	}
	// A canceled consumer has been superseded: a re-registration (or
	// shutdown) canceled this transport and owns the durable watch now. Its
	// cancellation or a closed subscription it left behind is not evidence
	// that the target is gone, and ending the watch here would discard the
	// baseline the replacement is about to compare its snapshot against.
	endWatch := func(reason string) {
		if ctx.Err() == nil {
			_ = jm.EndHubWatchUntilPersisted(id, reason, nil)
		}
	}
	stateFailures := 0
	var outageStart time.Time
	var history watch.HubHistory
	observe := func(update appwire.SessionWatchUpdate) error {
		if request.Scope == "top_level" {
			return jm.OnHubRoster(id, update)
		}
		if err := history.Observe(update.Snapshot); err != nil {
			return err
		}
		return jm.OnHubObservationLookup(id, update, false, func(ref, instance, generation, ancestor, candidate string) (bool, error) {
			lookup, err := history.Continuation(ref, instance, generation, ancestor, candidate)
			if err != nil {
				return false, err
			}
			s.mu.Lock()
			client := s.hub.Client()
			s.mu.Unlock()
			if client == nil {
				return false, errors.New("answer continuation transport unavailable")
			}
			for {
				matches, retry, err := lookup.Read(ctx, client.Invoke)
				if err == nil {
					jm.ResumeHubWatch(id)
					return matches, nil
				}
				if !retry {
					return false, err
				}
				jm.SuspendHubWatch(id)
				select {
				case <-ctx.Done():
					return false, ctx.Err()
				case <-time.After(watch.HubWatchRetryDelay):
				}
				if !jm.HubWatchPresent(id) {
					return false, context.Canceled
				}
			}
		})
	}
	for {
		if err := observe(initial); err != nil {
			if ctx.Err() != nil {
				return
			}
			endWatch("observation snapshot failed: " + err.Error())
			return
		}
		if !jm.HubWatchPresent(id) {
			return
		}
		jm.ResumeHubWatch(id)
	stream:
		for {
			select {
			case <-ctx.Done():
				return
			case update, ok := <-updates:
				if !ok {
					break stream
				}
				if request.Scope == "" && update.Snapshot != nil && (update.Metadata.Ref != initial.Metadata.Ref || update.Metadata.InstanceID != initial.Metadata.InstanceID || update.Metadata.GenerationID != initial.Metadata.GenerationID) {
					endWatch("target replaced; re-register")
					return
				}
				if err := observe(update); err != nil {
					if ctx.Err() != nil {
						return
					}
					endWatch("observation failed: " + err.Error())
					return
				}
				if !jm.HubWatchPresent(id) {
					return
				}
			}
		}
		if ctx.Err() != nil || !jm.HubWatchPresent(id) {
			return
		}
		// Quiet: the rebind loop's outcome decides whether this loss is
		// noticed at all (job-control.md).
		jm.SuspendHubWatchQuiet(id)
		for ctx.Err() == nil && jm.HubWatchPresent(id) {
			s.mu.Lock()
			client, signal := s.hub.Client(), s.hub.WatchSignal()
			s.mu.Unlock()
			if client == nil {
				return
			}
			// A failed state read leaves it undetermined whether the stream died
			// with the connection or ended on a healthy one. Resolve that with a
			// bounded retry: a healthy connection then reaches the same
			// "ended unexpectedly" arm a successful read would have reached,
			// instead of parking on a signal that only fires on a rebind.
			var recoveryErr error
			stateCtx, cancel := context.WithTimeout(ctx, watch.HubReadBudget)
			state, err := client.State(stateCtx)
			cancel()
			if err == nil {
				if !state.Manager || state.Ref != callerRef || state.InstanceID != callerInstance {
					endWatch("Manager binding no longer serves this session; re-register")
					return
				}
				// State answers for the binding installed now, not the one
				// sampled above. A reconnect that landed during the read must
				// be resolved against the new binding instead of being
				// mistaken for a stream that ended on a healthy connection. A
				// reconnect landing after this check still reaches the end
				// below; that residual window is the branch width, not the
				// state read.
				s.mu.Lock()
				currentSignal := s.hub.WatchSignal()
				s.mu.Unlock()
				if currentSignal != signal {
					// The binding moved under the read. Count the retry
					// against the outage budget so a binding that keeps moving
					// is still bounded by one recovery episode.
					stateFailures++
					if outageStart.IsZero() {
						outageStart = time.Now()
					}
					if time.Since(outageStart) >= s.hubWatchStateOutageBudget() {
						endWatch("observation unreachable: binding changed during recovery; re-register")
						return
					}
					continue
				}
				if signal == boundSignal {
					endWatch("observation subscription ended unexpectedly; re-register")
					return
				}
				rebound, watchErr := client.Watch(ctx, request)
				if watchErr == nil {
					var snapshot appwire.SessionWatchUpdate
					select {
					case snapshot = <-rebound:
					case <-ctx.Done():
						return
					}
					// A canceled consumer has been superseded: a re-registration
					// (or shutdown) canceled this transport and owns the durable
					// watch now. Its closed rebind subscription can win the select
					// above, but an empty update is not evidence that the target is
					// unavailable. Ending the watch here would discard the baseline
					// the replacement is about to compare its snapshot against.
					if ctx.Err() != nil {
						return
					}
					if (request.Scope == "top_level" && (snapshot.Roster == nil || !snapshot.Roster.Initial)) || (request.Scope == "" && (snapshot.Snapshot == nil || snapshot.Metadata.InstanceID != initial.Metadata.InstanceID || snapshot.Metadata.GenerationID != initial.Metadata.GenerationID || snapshot.Metadata.Ref != initial.Metadata.Ref)) {
						endWatch("target replaced or observation unavailable; re-register")
						return
					}
					if request.Scope == "top_level" {
						jm.ResetHubRosterRevision(id)
					}
					updates, initial, boundSignal = rebound, snapshot, signal
					stateFailures = 0
					outageStart = time.Time{}
					break
				}
				if permanentHubWatchError(watchErr) {
					endWatch("observation subscription rejected: " + watchErr.Error())
					return
				}
				recoveryErr = watchErr
			} else {
				recoveryErr = err
			}
			stateFailures++
			if outageStart.IsZero() {
				outageStart = time.Now()
			}
			// Exhausted recovery is decided on this fresh failure, so the
			// durable end always follows evidence from inside the outage
			// window: a recovery that answers again and rebinds within the
			// budget is observed before recovery counts as exhausted. The
			// budget bounds the whole episode, so a binding whose rebind
			// attempts keep failing retryably accrues the same window and no
			// loss retries forever unheard (job-control.md).
			if time.Since(outageStart) >= s.hubWatchStateOutageBudget() {
				endWatch("observation unreachable: " + recoveryErr.Error() + "; re-register")
				return
			}
			// A rebind resolves the ambiguity immediately; otherwise retry after
			// a bounded backoff that never sleeps past the outage budget's
			// deadline. An episode that outlasts the budget ends the watch
			// durably rather than retrying a broken recovery forever: the
			// Manager gets a notice it can
			// act on instead of an observation that silently stopped.
			next := s.hubWatchStateRetryDelay(stateFailures)
			if remaining := s.hubWatchStateOutageBudget() - time.Since(outageStart); remaining < next {
				next = remaining
			}
			select {
			case <-ctx.Done():
				return
			case <-signal:
			case <-time.After(next):
			}
		}
		if ctx.Err() != nil || !jm.HubWatchPresent(id) {
			return
		}
	}
}

// hubWatchStateRetryDelay paces consecutive failed recovery attempts in the
// rebind loop: the base delay at the first failure, doubling per failure after that
// and capped at hubWatchStateRetryCeiling. The testOnly seam shrinks the base
// for deterministic tests; zero keeps the production base.
func (s *Session) hubWatchStateRetryDelay(failures int) time.Duration {
	base := watch.HubWatchRetryDelay
	if s.cfg.testOnly.hubWatchRetryDelay > 0 {
		base = s.cfg.testOnly.hubWatchRetryDelay
	}
	return backoff.Delay(max(failures-1, 0), min(base, hubWatchStateRetryCeiling), hubWatchStateRetryCeiling)
}

// hubWatchStateOutageBudget bounds how long the rebind loop keeps a watch
// armed through failed state reads or retryable rebind attempts before
// connection recovery ends the watch durably. The testOnly seam shrinks the
// budget for deterministic tests; zero keeps the production budget.
func (s *Session) hubWatchStateOutageBudget() time.Duration {
	if s.cfg.testOnly.hubWatchStateOutageBudget > 0 {
		return s.cfg.testOnly.hubWatchStateOutageBudget
	}
	return hubWatchStateOutageBudget
}

// A server refusing the request or its selector cannot be repaired by another
// transport rebind. Unavailability and transport failures may be transient.
func permanentHubWatchError(err error) bool {
	if appwire.IsTransportFailure(err) {
		return false
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return false
	}
	switch wire.Code {
	case appwire.CodeInvalidParams, appwire.CodeInvalidRequest, appwire.CodeMethodNotFound:
		return true
	default:
		return false
	}
}
