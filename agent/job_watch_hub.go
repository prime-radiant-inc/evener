package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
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

const hubRosterWatchKey = "hub:roster"

// A roster occupies one ordinary live-watch slot and journal identity. Its
// source is top_level, while the reserved target keys its registration.
// note rides its frames like any watch's payload.
func (jm *jobManager) configureHubRosterWatch(ctx context.Context, caller, note string) (watch.Result, error) {
	a := watch.Request{Target: hubRosterWatchKey, Source: hubRosterWatchKey, Send: &watch.Send{To: watch.Caller}, ReceiverSendInternal: true, Note: note}
	cfg, err := newWatchConfig(a, jm.now(), "")
	if err != nil {
		return watch.Result{}, err
	}
	cfg.sourcePublic = "top_level"
	cfg.hubRef, cfg.hubCaller = hubRosterWatchKey, caller
	cfg.configHash += ":top_level:" + caller
	key := watchKey{VisibleSessionID: jm.sessionID, Target: hubRosterWatchKey, SendTo: watch.Caller}
	jm.mu.Lock()
	if err := ctx.Err(); err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	existing := jm.watches.Get(key)
	if existing == nil && jm.watches.Len() >= maxLiveWatches {
		jm.mu.Unlock()
		return watch.Result{}, errors.New("invalid_request: too many live watches")
	}
	equal, detached, dropped, err := jm.persistWatchReplacementLocked(key, cfg)
	if err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	if equal {
		cfg = existing
	} else {
		if existing != nil {
			jm.recordWatchEndedLocked(key, existing, "replaced")
			closeWatchConfig(existing)
		}
		jm.watches.Put(key, cfg)
	}
	result := watchResultFromConfig(cfg, existing != nil && !equal)
	jm.mu.Unlock()
	jm.removeWatchSendTerminalSnapshots(dropped)
	jm.forgetDetachedWatchSendConfigsIfEmpty(detached)
	return result, nil
}

// A transport rebind restarts hub revisions, but keeps the old baseline until
// its replacement snapshot arrives so unchanged entries do not wake the Manager.
func (jm *jobManager) resetHubRosterRevision(id string) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(id); ok && cfg.hubRef == hubRosterWatchKey {
		cfg.rosterBound = false
	}
}

func (jm *jobManager) onHubRoster(id string, update appwire.SessionWatchUpdate) error {
	if update.Roster == nil {
		return nil
	}
	r := update.Roster
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(id)
	if !ok || cfg.hubRef != hubRosterWatchKey || cfg.rejectingDelivery || (cfg.rosterBound && r.Revision <= cfg.rosterRevision) {
		jm.mu.Unlock()
		return nil
	}
	// An in-stream project snapshot replaces the view. A rebind with the
	// same members only reports changed observations and Clear replacements.
	replaceScope := cfg.rosterProject && (cfg.rosterBound ||
		len(cfg.rosterWithheld) == 0 && len(r.Events) != len(cfg.rosterBaseline))
	cfg.rosterRevision, cfg.rosterBound = r.Revision, true
	var changed []appwire.RosterEvent
	deliverInitial := r.Initial && (replaceScope || cfg.rosterBaseline == nil || cfg.rosterNeedsResync)
	switch {
	case r.Resync:
		alreadyResync := cfg.rosterNeedsResync
		cfg.rosterBaseline = nil
		cfg.rosterNeedsResync = true
		if alreadyResync {
			jm.mu.Unlock()
			return nil
		}
	case r.Initial:
		cfg.rosterNeedsResync = false
		next := make(map[string]appwire.AttentionEntry, len(r.Events))
		for _, event := range r.Events {
			if event.Ref == "" {
				continue
			}
			next[event.Ref] = appwire.CloneAttentionEntry(event.AttentionEntry)
			if deliverInitial {
				changed = append(changed, event)
				continue
			}
			old, known := cfg.rosterBaseline[event.Ref]
			known = known && !cfg.rosterWithheld[event.Ref]
			// Fresh observation time alone is not a new roster fact on rebind.
			old.PublishedAt = event.PublishedAt
			if !known || !appwire.EqualAttentionEntry(old, event.AttentionEntry) {
				if !known || old.ID != event.ID || old.RosterInstanceID != event.RosterInstanceID {
					event.Kind = "new"
				}
				changed = append(changed, event)
			}
		}
		if !deliverInitial {
			for ref, old := range cfg.rosterBaseline {
				if _, present := next[ref]; present {
					continue
				}
				if cfg.rosterProject {
					// Losing membership is not a disappearance.
					deliverInitial, changed = true, r.Events
					break
				}
				changed = append(changed, appwire.RosterEvent{AttentionEntry: old, Kind: "disappeared"})
			}
		}
		cfg.rosterBaseline = next
	default:
		if cfg.rosterBaseline == nil {
			if !cfg.rosterNeedsResync {
				cfg.rosterBaseline = make(map[string]appwire.AttentionEntry)
			}
		}
		for _, event := range r.Events {
			if event.Ref == "" {
				continue
			}
			if !cfg.rosterNeedsResync {
				if event.Kind == "disappeared" {
					delete(cfg.rosterBaseline, event.Ref)
				} else {
					cfg.rosterBaseline[event.Ref] = appwire.CloneAttentionEntry(event.AttentionEntry)
				}
			}
			changed = append(changed, event)
		}
	}
	if r.Resync || deliverInitial || (r.Initial && len(changed) == 0) {
		cfg.rosterWithheld = nil
	}
	if !r.Resync && !deliverInitial && len(changed) == 0 {
		jm.mu.Unlock()
		return nil
	}
	snapshot := *r
	snapshot.Initial, snapshot.Events = deliverInitial, changed
	trigger, payload, err := watch.RosterSegment(snapshot)
	if err != nil {
		jm.mu.Unlock()
		return err
	}
	delivery := jm.watchSendSnapshot(cfg, hubRosterWatchKey, trigger, events.SessionEvent{SessionID: jm.sessionID})
	delivery.rosterPayload = payload
	delivery.rosterRevision = snapshot.Revision
	jm.mu.Unlock()
	if err := jm.recordWatchSendsAndKickErr([]watchSendDelivery{delivery}); err != nil {
		jm.mu.Lock()
		// The baseline advanced before persistence. A fresh snapshot must now
		// replace it authoritatively, even if the hub restarts its revisions.
		if _, current, ok := jm.watchConfigByIDLocked(id); ok && current.hubRef == hubRosterWatchKey {
			current.rosterBaseline = nil
			current.rosterNeedsResync = true
			current.rosterRevision, current.rosterBound = 0, false
		}
		jm.mu.Unlock()
		return err
	}
	return nil
}

// Hub watches use the same journal, pending-send rail and watch ID as ordinary
// watches. Their source is a canonical ref, not a local job or event stream.
// caller names the Manager whose binding admitted the watch; the durable
// identity keys on the target triple plus that caller, so two Managers
// watching the same target keep distinct watches. note is the ordinary
// payload and rides every delivery; every > 0 throttles observation fires of
// the single selected kind, the ordinary every-Nth semantics applied to hub
// observations.
func (jm *jobManager) configureHubWatchContext(ctx context.Context, ref, instance, generation, caller string, selectors []string, completion bool, note string, every int) (watch.Result, error) {
	if ref == "" || instance == "" || generation == "" || caller == "" {
		return watch.Result{}, errors.New("source_not_watchable: authoritative hub target generation and Manager caller are required")
	}
	if err := hubtool.ValidateWatchSelectors(selectors, completion, every); err != nil {
		return watch.Result{}, err
	}
	a := watch.Request{Target: ref, Source: ref, Send: &watch.Send{To: watch.Caller}, ReceiverSendInternal: true, Note: note}
	cfg, err := newWatchConfig(a, jm.now(), "")
	if err != nil {
		return watch.Result{}, err
	}
	cfg.events = watch.CanonicalEvents(selectors)
	// The every-Nth count for hub observations shares the ordinary path's
	// counter: the ordinary evaluator never advances it for a hub config,
	// because its target (a session ref) is never an active watch target and
	// its triggerKind stays unset.
	cfg.triggerEvery = every
	cfg.hubRef, cfg.hubInstance, cfg.hubGeneration, cfg.hubCaller, cfg.hubCompletion = ref, instance, generation, caller, completion
	cfg.configHash = fmt.Sprintf("%s:%s:%s:%s:%s:%v:%v:%d", cfg.configHash, ref, instance, generation, caller, cfg.events, completion, every)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: ref, SendTo: watch.Caller}
	jm.mu.Lock()
	if err := ctx.Err(); err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	existing := jm.watches.Get(key)
	if existing == nil && jm.watches.Len() >= maxLiveWatches {
		jm.mu.Unlock()
		return watch.Result{}, errors.New("invalid_request: too many live watches")
	}
	equal, detachedCfgs, dropped, err := jm.persistWatchReplacementLocked(key, cfg)
	if err != nil {
		jm.mu.Unlock()
		return watch.Result{}, err
	}
	if equal {
		cfg = existing
	} else {
		if existing != nil {
			jm.recordWatchEndedLocked(key, existing, "replaced")
			closeWatchConfig(existing)
		}
		jm.watches.Put(key, cfg)
	}
	result := watchResultFromConfig(cfg, existing != nil && !equal)
	jm.mu.Unlock()
	jm.removeWatchSendTerminalSnapshots(dropped)
	jm.forgetDetachedWatchSendConfigsIfEmpty(detachedCfgs)
	return result, nil
}

// latestAcceptedAwaitAnswerTurnID finds the newest recorded execution whose
// accepted communicate observation paused with EndReason "await_answer".
func latestAcceptedAwaitAnswerTurnID(turns []appwire.Turn) string {
	for _, turn := range slices.Backward(turns) {
		for _, item := range slices.Backward(turn.Items) {
			obs := item.Observation
			if obs == nil || obs.TerminalAccepted == nil || !*obs.TerminalAccepted || !obs.EndTurn || obs.EndReason != "await_answer" {
				continue
			}
			if obs.TurnID != "" {
				return obs.TurnID
			}
			if turn.ID != "" {
				return turn.ID
			}
		}
	}
	return ""
}

func hubObservationIdentity(m appwire.SessionObservationMetadata) string {
	if m.EntryID == "" {
		return ""
	}
	return m.InstanceID + "/" + m.GenerationID + "/" + m.EntryID
}

type hubAnswerLookup func(ref, instance, generation, ancestor, candidate string) (bool, error)

// onHubObservationLookup accepts evidence from the bound serving generation.
// Turn identity, not the serving boot, selects recorded completion evidence.
// The terminal send is persisted with the watch's clear, then its wake token is
// queued, and only then does the live ended row appear. recorded means the
// evidence came from an already validated snapshot: its execution provenance
// need not name the current serving boot, so missing provenance is not filled
// with the subscription's identity.
func (jm *jobManager) onHubObservationLookup(watchID string, update appwire.SessionWatchUpdate, recorded bool, lookup hubAnswerLookup) error {
	return jm.onHubObservationPayload(watchID, update, recorded, lookup, nil)
}

// onHubObservationPayload is the observation rail's single delivery path.
// observation carries the frame payload a snapshot replay has already decoded
// for the update it synthesizes; a live notification decodes its own.
func (jm *jobManager) onHubObservationPayload(watchID string, update appwire.SessionWatchUpdate, recorded bool, lookup hubAnswerLookup, observation *watch.HubObservation) error {
	if observation == nil {
		observation = hubObservationFrameFor(update)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if !ok || cfg.hubRef == "" {
		jm.mu.Unlock()
		return nil
	}
	if update.Notification != nil && update.Notification.Method == appwire.NotifyEvenerThreadResync {
		jm.mu.Unlock()
		// A resync re-reads authoritative state while the notification drain
		// continues: the hub runtime refreshes right after forwarding the
		// notification, and the snapshot from that re-read resumes the watch
		// and replays recorded evidence (deduplicated by hubSeen). It is not
		// an observation loss, so it owes no interruption notice.
		return nil
	}
	if update.Snapshot != nil {
		read := update.Snapshot
		if read.Thread.Evener.Ref != cfg.hubRef || read.Thread.Evener.InstanceID != cfg.hubInstance || read.BootGeneration != cfg.hubGeneration {
			jm.mu.Unlock()
			return nil
		}
		if !cfg.hubTurnBound {
			cfg.hubTurnID = read.Thread.Evener.ActiveTurnID
			if cfg.hubTurnID == "" && read.Thread.Evener.AwaitingAnswer {
				// A fresh watch bound after quiet background wakes must anchor
				// on the paused send_and_await_answer execution so the eventual
				// reply (which links back to that paused turn) settles completion.
				cfg.hubTurnID = read.Thread.Evener.AwaitingAnswerTurnID
				if cfg.hubTurnID == "" {
					// Daemons built before 2026-12-05 set AwaitingAnswer without
					// AwaitingAnswerTurnID; scan the snapshot page for them.
					cfg.hubTurnID = latestAcceptedAwaitAnswerTurnID(read.Thread.Turns)
				}
			}
			if cfg.hubTurnID == "" {
				// The indexed read classifies execution spans independently of the
				// item window, which may end with non-execution history turns.
				cfg.hubTurnID = read.LatestExecutionTurnID
			}
			cfg.hubTurnBound = cfg.hubTurnID != ""
		}
		// Seed the tracked status from the authoritative snapshot and refresh
		// it on every resync, so the first live transition carries the status
		// it replaced.
		if status := read.Thread.Status.Type; status != "" {
			cfg.hubStatus = status
		}
		cfg.hubSuspended = false
		jm.mu.Unlock()
		if update.Snapshot.Thread.Evener.AskPending {
			question := update.Metadata
			pending := update.Snapshot.Thread.Evener.PendingQuestion
			question.EntryID = appwire.QuestionObservationEntryID(update.Snapshot.Thread.Evener)
			payload := watch.HubObservation{
				Event: "question",
				Status: &appwire.ThreadStatusChangedParams{
					Status:       read.Thread.Status,
					ActiveTurnID: read.Thread.Evener.ActiveTurnID,
				},
				Question: pending,
			}
			if pending != nil {
				if payload.Status.ActiveTurnID == "" {
					payload.Status.EndedTurnID = pending.TurnID
				}
			}
			question.CausalKnown = true
			if err := jm.onHubObservationPayload(watchID, appwire.SessionWatchUpdate{Metadata: question, Event: "question"}, false, nil, &payload); err != nil {
				return err
			}
		}
		for _, escalation := range update.Snapshot.Thread.Evener.PendingEscalations {
			approval := update.Metadata
			approval.EntryID = "approval:" + escalation.EscalationID
			approval.CausalKnown = true
			pending := escalation
			payload := watch.HubObservation{Event: "approval", Approval: &pending}
			if err := jm.onHubObservationPayload(watchID, appwire.SessionWatchUpdate{Metadata: approval, Event: "approval"}, false, nil, &payload); err != nil {
				return err
			}
		}
		for _, turn := range update.Snapshot.Thread.Turns {
			for _, item := range turn.Items {
				if item.Observation == nil {
					continue
				}
				meta := *item.Observation
				if meta.EntryID == "" {
					meta.EntryID = item.TranscriptKey
					if meta.EntryID == "" {
						meta.EntryID = item.ID
					}
				}
				if meta.TurnID == "" {
					meta.TurnID = turn.ID
				}
				u := appwire.SessionWatchUpdate{Metadata: meta, Event: "communicate"}
				if err := jm.onHubObservationPayload(watchID, u, true, lookup, nil); err != nil {
					return err
				}
			}
		}
		return nil
	}
	m := update.Metadata
	if len(m.AnswerToTurnIDs) != 0 {
		jm.mu.Unlock()
		return nil // Answer input is history evidence, not a communicate event.
	}
	if !recorded && (m.Ref != cfg.hubRef || m.InstanceID != cfg.hubInstance || m.GenerationID != cfg.hubGeneration) {
		jm.mu.Unlock()
		return nil
	}
	switch update.Event {
	case "", "status", "question", "approval", "communicate":
	default:
		jm.mu.Unlock()
		return fmt.Errorf("unsupported hub observation %q; re-register", update.Event)
	}
	// Delivery identity belongs to this subscription, not the historical boot.
	identityMetadata := m
	identityMetadata.InstanceID, identityMetadata.GenerationID = cfg.hubInstance, cfg.hubGeneration
	entryIdentity := hubObservationIdentity(identityMetadata)
	if entryIdentity == "" {
		jm.mu.Unlock()
		return nil
	}
	if !cfg.hubTurnBound && m.TurnID != "" {
		cfg.hubTurnID, cfg.hubTurnBound = m.TurnID, true
	}
	matchingTurn := !cfg.hubTurnBound || m.TurnID == cfg.hubTurnID
	// The projection supplies acceptance on the displayed reply, whether it
	// came from a communicate call or from accepted tool-free root prose.
	// Historical waits are never completion evidence, even when accepted.
	terminal := cfg.hubCompletion && m.CausalKnown && m.TerminalAccepted != nil && *m.TerminalAccepted && m.EndTurn && (m.EndReason == "done" || m.EndReason == "")
	if terminal && !matchingTurn && m.TurnID != "" && lookup != nil {
		bound := cfg.hubTurnID
		ref, instance, generation := cfg.hubRef, cfg.hubInstance, cfg.hubGeneration
		jm.mu.Unlock()
		matches, err := lookup(ref, instance, generation, bound, m.TurnID)
		jm.mu.Lock()
		_, current, present := jm.watchConfigByIDLocked(watchID)
		if !present || current != cfg || cfg.rejectingDelivery || cfg.hubTurnID != bound || cfg.hubRef != ref || cfg.hubInstance != instance || cfg.hubGeneration != generation {
			jm.mu.Unlock()
			return nil
		}
		if err != nil {
			jm.mu.Unlock()
			return err
		}
		matchingTurn = matches
	}
	complete := terminal && matchingTurn
	identity := entryIdentity + ":" + update.Event
	if complete {
		// One recorded entry can first arrive without an acceptance verdict.
		// Its later terminal verdict must not inherit the earlier event's dedup.
		identity += ":completed"
	}
	if cfg.hubSeen == nil {
		cfg.hubSeen = map[string]bool{}
	}
	// A present true means the observation is handled (suppressed or queued
	// for delivery). A present false means it was counted but its queued
	// delivery was dropped by a membership exclusion: a replay still owes that
	// delivery and must not count as a new throttle occurrence.
	seen, counted := cfg.hubSeen[identity]
	if seen {
		jm.mu.Unlock()
		return nil
	}
	event := update.Event
	if event == "" && len(cfg.events) == 1 {
		event = cfg.events[0]
	}
	selected := slices.Contains(cfg.events, event)
	if !m.CausalKnown {
		complete = false
		event = "replay gap: unknown causality"
		selected = true
	}
	if !selected && !complete {
		jm.mu.Unlock()
		return nil
	}
	// The tracked status advances before the every-Nth throttle: a suppressed
	// status still moves it, so the next delivered frame names the transition
	// the session actually made. On shutdown the daemon emits
	// thread/status/changed(closed) immediately before thread/closed; the pair
	// is one transition, and the close frame owns it, so the baseline holds
	// through the status half and advances when the close arrives.
	if observation != nil && observation.Event == "status" {
		observation.PreviousStatus = cfg.hubStatus
		if next := observation.StatusType(); next != "" && (next != appwire.ThreadStatusClosed || observation.Closed) {
			cfg.hubStatus = next
		}
	}
	// every throttles matching observations the way the ordinary path's
	// every-Nth trigger does: each Nth selected observation delivers, the rest
	// count silently and are not condition fires, as on the ordinary path. A
	// suppressed observation commits its dedup marker so a replay of the same
	// entry is not a new occurrence. Completion is the watch's terminal condition and
	// replay-gap evidence is recovery information, so neither is throttled.
	// The counter is the ordinary path's own cfg.eventCount, which the
	// ordinary evaluator never advances for a hub config (see
	// configureHubWatchContext). An owed replay (present false marker) skips
	// this count and the match call: both already happened when it queued.
	if !counted && m.CausalKnown && !complete {
		if cfg.triggerEvery > 0 {
			cfg.eventCount++
			if cfg.eventCount%cfg.triggerEvery != 0 {
				cfg.hubSeen[identity] = true
				jm.mu.Unlock()
				return nil
			}
		}
		cfg.accounting.Match()
	}
	// The completion's dedup marker commits only after its terminal send
	// persists (in the end retry below): a failed end leaves the watch
	// registered — and reusable by an identical re-registration — where a
	// committed marker would suppress the replay that re-delivers the
	// completion once journal writes return.
	if !complete {
		cfg.hubSeen[identity] = true
	}
	trigger := event
	if complete {
		trigger = "completed: accepted terminal done"
	}
	root := events.SessionEvent{SessionID: jm.sessionID, Kind: events.EventCommunicate, Provenance: m.Causal}
	delivery := jm.watchSendSnapshot(cfg, identity, trigger, root).withSelfInfluence(jm.classifySelfInfluenceLocked(cfg, m.Causal))
	delivery.hubObservation = observation
	if m.CausalKnown && !complete {
		delivery = jm.conditionFireSendLocked(delivery)
	}
	jm.mu.Unlock()
	if complete {
		if err := jm.endHubWatchUntilPersisted(watchID, "completed", &delivery); err != nil {
			return err
		}
		jm.mu.Lock()
		if _, current, ok := jm.watchConfigByIDLocked(watchID); ok && current == cfg {
			if cfg.hubSeen == nil {
				cfg.hubSeen = map[string]bool{}
			}
			cfg.hubSeen[identity] = true
		}
		jm.mu.Unlock()
		return nil
	}
	jm.recordWatchSendsAndKick([]watchSendDelivery{delivery})
	return nil
}

// hubObservationFrameFor decodes what this observation reported about the
// watched session. It runs before the watch lock is taken: notification params
// are untrusted input, and the tracked previous status is filled in later under
// the lock. A nil or malformed notification, which an older hub or a test
// without one produces, yields a frame naming only the event kind it can prove;
// a communicate or unknown observation yields nil, since it renders its own
// event payload.
func hubObservationFrameFor(update appwire.SessionWatchUpdate) *watch.HubObservation {
	notification := update.Notification
	statusParams := func() *appwire.ThreadStatusChangedParams {
		if notification == nil || notification.Method != appwire.NotifyThreadStatusChanged {
			return nil
		}
		var params appwire.ThreadStatusChangedParams
		if json.Unmarshal(notification.Params, &params) != nil {
			return nil
		}
		return &params
	}
	switch update.Event {
	case "status":
		if notification == nil {
			return &watch.HubObservation{Event: "status"}
		}
		if notification.Method == appwire.NotifyThreadClosed {
			return &watch.HubObservation{Event: "status", Closed: true, Method: appwire.NotifyThreadClosed}
		}
		return &watch.HubObservation{Event: "status", Status: statusParams()}
	case "question":
		return &watch.HubObservation{Event: "question", Status: statusParams()}
	case "approval":
		if notification != nil && notification.Method == appwire.NotifyEvenerSandboxEscalationRequested {
			var request appwire.SandboxEscalationRequested
			if json.Unmarshal(notification.Params, &request) == nil {
				return &watch.HubObservation{Event: "approval", Approval: &request}
			}
		}
		return &watch.HubObservation{Event: "approval"}
	}
	return nil
}

// suspendHubWatch reports a single observation-loss episode without ending the
// durable watch or discarding a pending delivery.
func (jm *jobManager) suspendHubWatch(watchID string) {
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if !ok || cfg.hubRef == "" || cfg.hubSuspended {
		jm.mu.Unlock()
		return
	}
	cfg.hubSuspended = true
	delivery := jm.watchSendSnapshot(cfg, cfg.hubRef+"#interruption", "observation interrupted: waiting for recovery", events.SessionEvent{SessionID: jm.sessionID})
	jm.mu.Unlock()
	jm.recordWatchSendsAndKick([]watchSendDelivery{delivery})
}

// suspendHubWatchQuiet marks the episode that suspendHubWatch notices,
// without delivering the interruption frame: the stream-end arm defers the
// loss notice until the rebind outcome is known, so a rebind that succeeds
// inside the outage budget owes no frame, while every recovery that fails
// still ends the watch durably with re-registration guidance (job-control.md).
func (jm *jobManager) suspendHubWatchQuiet(watchID string) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok && cfg.hubRef != "" {
		cfg.hubSuspended = true
	}
}

func (jm *jobManager) resumeHubWatch(watchID string) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(watchID); ok {
		cfg.hubSuspended = false
	}
}

func (jm *jobManager) endHubWatch(watchID, reason string, completion *watchSendDelivery) error {
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(watchID)
	if !ok || cfg.hubRef == "" {
		jm.mu.Unlock()
		return nil
	}
	cfg.rejectingDelivery = true
	// The terminal delivery's eligibility must survive settlement of the
	// last prior pending send inside the unlock-to-record window below:
	// terminalDeliveryPending keeps forgetTerminalFlushIfEmptyLocked from
	// dropping the flush entry the terminal send needs to still count as
	// current. Cleared again on every completion and rollback path.
	cfg.terminalDeliveryPending = true
	jm.rememberDetachedPendingLocked(cfg)
	var ended watchSendDelivery
	if completion != nil {
		ended = *completion
	} else {
		ended = jm.watchSendSnapshot(cfg, cfg.hubRef+"#ended", "watch ended: "+strings.TrimSpace(reason)+"; re-register if observation is still needed", events.SessionEvent{SessionID: jm.sessionID})
		ended.endNotice = true
	}
	ended.allowAfterTerminalExpiry = true
	deliveries := cfg.accounting.Deliveries()
	jm.mu.Unlock()
	if jm.testOnlyBeforeTerminalWatchSend != nil {
		jm.testOnlyBeforeTerminalWatchSend()
	}
	ended = jm.snapshotWatchSendFrame(ended)
	state, _, recorded, err := jm.recordWatchSend(ended, []jobstore.Event{watchClearedEvent(jm, cfg, reason, deliveries)})
	committed := state.DeliveryID != ""
	if !committed {
		jm.mu.Lock()
		cfg.rejectingDelivery = false
		cfg.terminalDeliveryPending = false
		jm.watches.UnmarkDetached(cfg)
		jm.mu.Unlock()
		if err == nil {
			err = errors.New("terminal watch send was not persisted")
		}
		return err
	}
	// Queue the terminal wake BEFORE the ended state is published. A consumer
	// that observes the watch ended and then runs the one notification turn its
	// wake asked for must find the completion frame already pending to drain;
	// if the ended row came first, that turn could drain only the preceding
	// communicate token, leaving the completion receipt to a later turn that a
	// directly-driven Manager never runs. The token resolves against the live
	// watch until the config moves below, and against the terminal flush entry
	// after, so it is never orphaned by the detach.
	if recorded {
		if state.Key.ResolvedSendTo == watch.Caller {
			if !jm.enqueueNotifications([]delivery.JobNotification{delivery.WatchSendTokenNotification("", state)}) {
				jm.kick()
			}
		} else {
			jm.kick()
		}
	}
	jm.mu.Lock()
	if jm.watches.Get(key) != cfg {
		cfg.terminalDeliveryPending = false
		jm.forgetTerminalFlushIfEmptyLocked(cfg)
		jm.mu.Unlock()
		return nil
	}
	jm.watches.Remove(key)
	jm.recordWatchEndedLocked(key, cfg, reason)
	cfg.rejectingDelivery = false
	jm.rememberDetachedPendingLocked(cfg)
	jm.mu.Unlock()
	if jm.testOnlyAfterHubWatchDetach != nil {
		jm.testOnlyAfterHubWatchDetach()
	}
	jm.mu.Lock()
	cfg.terminalDeliveryPending = false
	jm.forgetTerminalFlushIfEmptyLocked(cfg)
	jm.mu.Unlock()
	jm.publishWatchActivity()
	return err
}

// endHubWatchUntilPersisted keeps ownership of an end the way the completion
// path does: a failed journal write is not an observation failure, and the
// pending-send retention is disabled for terminal sends while the config
// rejects deliveries, so no other path can finish this end. The caller —
// completion or a consumer that is already exiting — retries the same end
// until it persists, the manager closes, or the watch is ended or replaced by
// another path. Abandoning the end after a bounded window would strand the
// registered watch with no consumer and no re-registration notice.
func (jm *jobManager) endHubWatchUntilPersisted(watchID, reason string, completion *watchSendDelivery) error {
	for {
		err := jm.endHubWatch(watchID, reason, completion)
		if err == nil {
			return nil
		}
		if jm.isClosing() || !jm.hubWatchPresent(watchID) {
			return err
		}
		delay := watch.HubWatchRetryDelay
		if jm.testOnlyTerminalSendRetryDelay > 0 {
			delay = jm.testOnlyTerminalSendRetryDelay
		}
		time.Sleep(delay)
	}
}

// restore uses the existing restart end-notice rail, including generations
// that spoke before the runtime died; no continuing hub watch is restored.
func hubWatchLostAtRestart(w *jobstore.WatchRecord) bool { return w != nil && w.HubRef != "" }

// The roster's durable ID is reused across registrations. One setup owns the
// entire join/open/install transaction, including cleanup, so neither an old
// failure nor an uninstalled initial snapshot can affect a later registration.
func (jm *jobManager) lockHubRosterReplacement(ctx context.Context) (func(), error) {
	jm.mu.Lock()
	if jm.hubRosterReplacement == nil {
		jm.hubRosterReplacement = make(chan struct{}, 1)
	}
	gate := jm.hubRosterReplacement
	jm.mu.Unlock()
	select {
	case gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-gate
			return nil, err
		}
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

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
	if !state.Manager || state.ProjectManager != s.cfg.ProjectManager {
		return nil, appwire.InvalidRequest("session is not a Manager")
	}
	var rosterManager *jobManager
	if request.Scope == "top_level" {
		rosterManager, err = sessionJobManager(s)
		if err != nil {
			return nil, err
		}
		unlock, err := rosterManager.lockHubRosterReplacement(ctx)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	var rosterHandoffID string
	var rosterHandoffDone <-chan struct{}
	defer func() {
		if rosterHandoffID != "" {
			if rosterManager.ownsRosterConsumer(rosterHandoffID, rosterHandoffDone) {
				_ = rosterManager.endHubWatchUntilPersisted(rosterHandoffID, "roster replacement subscription failed", nil)
			}
		}
	}()
	if rosterManager != nil {
		id, done := rosterManager.rosterConsumer()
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
	stream, err := openHubWatch(watchCtx, client, request, s.cfg.ProjectManager)
	if err != nil {
		cancel()
		return nil, err
	}
	var first appwire.SessionWatchUpdate
	select {
	case first = <-stream.updates:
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
		result, err = jm.configureHubRosterWatch(ctx, state.Ref, ordinary.Note)
	} else {
		result, err = jm.configureHubWatchContext(ctx, request.Ref, first.Metadata.InstanceID, first.Metadata.GenerationID, state.Ref, request.Events, request.Completion, ordinary.Note, ordinary.Every)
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
		if endErr := jm.endHubWatchUntilPersisted(result.WatchID, "setup canceled after registration", nil); endErr != nil {
			return nil, errors.Join(err, endErr)
		}
		return nil, err
	}
	if err := watchCtx.Err(); err != nil {
		if endErr := jm.endHubWatchUntilPersisted(result.WatchID, "setup canceled after registration", nil); endErr != nil {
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
		jm.setHubWatchRefresh(result.WatchID, stream.refresh)
		if request.Scope == "top_level" {
			// Only the installed transport may reset revisions or apply its initial.
			// The replacement gate keeps another setup out until this is complete.
			rosterHandoffID, rosterHandoffDone = result.WatchID, done
			jm.resetHubRosterRevision(result.WatchID)
			if err := jm.onHubRoster(result.WatchID, first); err != nil {
				s.cancelHubWatch(result.WatchID)
				close(done)
				return nil, err
			}
			rosterHandoffID = ""
		}
		go s.consumeHubWatch(watchCtx, result.WatchID, request, state.Ref, state.InstanceID, boundSignal, stream, first, done)
	}
	return watch.MarshalResult(result, jobToolResultDefaultMaxChar)
}

func (s *Session) installHubWatchSubscription(jm *jobManager, id string, cancel context.CancelFunc, done ...chan struct{}) bool {
	s.mu.Lock()
	retired, installed := s.hub.InstallWatchLocked(id, cancel, jm.hubWatchPresent, func() {
		if len(done) != 0 && done[0] != nil {
			jm.recordRosterConsumerDone(id, done[0], s.cfg.ProjectManager)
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

// A membership check can drop an observation without the hub seeing a
// membership change. Refresh only this subscription for a current snapshot.
type hubWatchStream struct {
	updates     <-chan appwire.SessionWatchUpdate
	refresh     context.CancelFunc
	interrupted <-chan struct{}
}

func (stream hubWatchStream) needsRefresh() bool {
	return supervision.ChannelClosed(stream.interrupted)
}

func openHubWatch(ctx context.Context, client SessionHubClient, request appwire.SessionWatchRequest, projectManager bool) (hubWatchStream, error) {
	var stream hubWatchStream
	if projectManager {
		ctx, stream.refresh = context.WithCancel(ctx)
		stream.interrupted = ctx.Done()
	}
	var err error
	stream.updates, err = client.Watch(ctx, request)
	if err != nil && stream.refresh != nil {
		stream.refresh()
	}
	return stream, err
}

func (jm *jobManager) setHubWatchRefresh(id string, refresh context.CancelFunc) {
	if refresh == nil {
		return
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(id); ok {
		cfg.hubRefresh = refresh
	}
}

// The bound hub owns current project membership, including for frames queued
// before a regrouping or restored from the watch journal. A nil result means
// the read failed; an empty map confirms no targets are in scope. Only a
// positive deletion result makes a single-target exclusion permanent.
func (h sessionHubHost) watchTargets(ctx context.Context, refs []string) (allowed map[string]bool, deleted bool) {
	if len(refs) == 0 {
		return map[string]bool{}, false
	}
	client := h.ClientState().Client
	if client == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, watch.HubReadBudget)
	defer cancel()
	response, err := client.Invoke(ctx, appwire.SessionOperationRequest{WatchTargets: refs})
	if err != nil {
		if wire, ok := errors.AsType[appwire.WireError](err); ok && len(refs) == 1 {
			data, _ := appwire.DecodedErrorData(wire.Data)
			if data.MutationOutcome == appwire.MutationOutcomeTargetDeleted {
				return map[string]bool{}, true
			}
		}
		return nil, false
	}
	allowed = make(map[string]bool, len(response.WatchTargets))
	for _, ref := range response.WatchTargets {
		allowed[ref] = true
	}
	return allowed, false
}

// filterProjectWatchFrame applies current project membership to a queued
// caller frame. The second result keeps an undelivered roster recovery or
// detached terminal send on the notification queue for a paced retry.
func (w watchSendSettlement) filterProjectWatchFrame(ctx context.Context, host sessionHubHost, frame string) (string, bool) {
	ref := w.state.Key.WatchTarget
	if ref == hubRosterWatchKey {
		var retry bool
		authorize := func(refs []string, initial bool) map[string]bool {
			allowed, deleted := host.watchTargets(ctx, refs)
			if allowed == nil && !initial {
				// Retry the pending delta against current membership. A newer
				// frame can supersede it without losing the visible baseline.
				retry = true
				return nil
			}
			withheld := make(map[string]bool)
			for _, ref := range refs {
				if !deleted && allowed != nil && !allowed[ref] {
					withheld[ref] = true
				}
			}
			missing := allowed == nil || len(withheld) != 0
			w.jm.mu.Lock()
			// The broker may never repeat a filtered row. Reopen once for a
			// current view, then pace an entirely withheld recovery on the
			// existing notification queue until membership or the view changes.
			retry = missing && len(w.cfg.rosterWithheld) != 0 && len(allowed) == 0
			refresh := w.cfg.hubRefresh
			if !retry {
				w.cfg.rosterWithheld = withheld
				// A filtered initial replaces the Manager's view. A filtered
				// delta still leaves its previous row visible until a new
				// snapshot accounts for it. A failed read delivered no view.
				if allowed == nil {
					w.cfg.rosterBaseline = nil
				} else if initial {
					for ref := range withheld {
						delete(w.cfg.rosterBaseline, ref)
					}
				}
			}
			w.jm.mu.Unlock()
			if missing && !retry && refresh != nil {
				refresh()
			}
			return allowed
		}
		w.jm.mu.Lock()
		revision := w.cfg.rosterRevision
		w.jm.mu.Unlock()
		filtered := watch.FilterRosterFrame(frame, revision, authorize)
		return filtered, retry
	}
	// Hub targets are qualified refs. Timers, jobs and delegates on the
	// same pending-send rail have local identities.
	if _, err := appwire.ParseRef(ref); err != nil {
		return frame, false
	}
	allowed, deleted := host.watchTargets(ctx, []string{ref})
	// A teardown notice describes the registration, never the target's work.
	if allowed[ref] || deleted && w.state.EndNotice {
		return frame, false
	}
	w.jm.mu.Lock()
	terminal := w.jm.watches.IsDetached(w.cfg)
	refresh := w.cfg.hubRefresh
	if !terminal {
		// The live-watch frame was dropped without delivery: keep a counted
		// observation known with a false marker so its same-generation replay
		// delivers once when membership allows it again without advancing the
		// every-Nth count.
		if _, counted := w.cfg.hubSeen[w.state.TriggerIdentity]; counted {
			w.cfg.hubSeen[w.state.TriggerIdentity] = false
		}
	}
	w.jm.mu.Unlock()
	if terminal {
		return "", allowed == nil
	}
	if refresh != nil {
		refresh()
	}
	return "", false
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
func (s *Session) consumeHubWatch(ctx context.Context, id string, request appwire.SessionWatchRequest, callerRef, callerInstance string, boundSignal <-chan struct{}, stream hubWatchStream, initial appwire.SessionWatchUpdate, done ...chan struct{}) {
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
			_ = jm.endHubWatchUntilPersisted(id, reason, nil)
		}
	}
	stateFailures := 0
	var outageStart time.Time
	var history watch.HubHistory
	allowed := func() bool {
		if !s.cfg.ProjectManager || request.Scope != "" {
			return true
		}
		targets, deleted := sessionHubHost{s: s}.watchTargets(ctx, []string{request.Ref})
		if deleted {
			endWatch("target deleted")
		}
		if !targets[request.Ref] {
			stream.refresh()
		}
		return targets[request.Ref]
	}
	observe := func(update appwire.SessionWatchUpdate) error {
		if request.Scope == "top_level" {
			return jm.onHubRoster(id, update)
		}
		if !allowed() {
			return nil
		}
		if err := history.Observe(update.Snapshot); err != nil {
			return err
		}
		var scopeLost bool
		err := jm.onHubObservationLookup(id, update, false, func(ref, instance, generation, ancestor, candidate string) (bool, error) {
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
					jm.resumeHubWatch(id)
					return matches, nil
				}
				var wire appwire.WireError
				if s.cfg.ProjectManager && errors.As(err, &wire) && wire.Code == appwire.CodeUnavailable {
					data, _ := appwire.DecodedErrorData(wire.Data)
					if data.MutationOutcome == appwire.MutationOutcomeTargetDeleted ||
						data.RetryDisposition == appwire.RetryDispositionBlocked || data.RetryDisposition == appwire.RetryDispositionNone {
						return false, err
					}
					scopeLost = data.EvenerErrorInfo == appwire.ErrorActionUnavailable &&
						data.RetryDisposition == appwire.RetryDispositionAutomatic && data.MutationOutcome == ""
				}
				if scopeLost || !retry {
					return false, err
				}
				jm.suspendHubWatch(id)
				select {
				case <-ctx.Done():
					return false, ctx.Err()
				case <-time.After(watch.HubWatchRetryDelay):
				}
				if !jm.hubWatchPresent(id) {
					return false, context.Canceled
				}
			}
		})
		// Abort the whole replay before retiring the stream. Rebind checks
		// the Manager, current membership and worker identity again.
		if err != nil && scopeLost {
			stream.refresh()
			return nil
		}
		return err
	}
	for {
		if err := observe(initial); err != nil {
			if ctx.Err() != nil {
				return
			}
			endWatch("observation snapshot failed: " + err.Error())
			return
		}
		if !jm.hubWatchPresent(id) {
			return
		}
		jm.resumeHubWatch(id)
	readStream:
		for {
			select {
			case <-ctx.Done():
				return
			case <-stream.interrupted:
				break readStream
			case update, ok := <-stream.updates:
				if !ok || stream.needsRefresh() {
					break readStream
				}
				if request.Scope == "" && update.Snapshot != nil && (update.Metadata.Ref != initial.Metadata.Ref || update.Metadata.InstanceID != initial.Metadata.InstanceID || update.Metadata.GenerationID != initial.Metadata.GenerationID) {
					if !allowed() {
						continue
					}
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
				if !jm.hubWatchPresent(id) {
					return
				}
			}
		}
		if ctx.Err() != nil || !jm.hubWatchPresent(id) {
			return
		}
		// Quiet: the rebind loop's outcome decides whether this loss is
		// noticed at all (job-control.md).
		jm.suspendHubWatchQuiet(id)
		refresh := stream.needsRefresh()
		for ctx.Err() == nil && jm.hubWatchPresent(id) {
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
				if !state.Manager || state.ProjectManager != s.cfg.ProjectManager || state.Ref != callerRef || state.InstanceID != callerInstance {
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
				// The binding can be healthy while the project is uncertain. Wait
				// for current evidence, then open a fresh stream on this binding.
				if refresh || !allowed() {
					if !jm.hubWatchPresent(id) {
						return
					}
					refresh = false
					boundSignal = nil
					stateFailures, outageStart = 0, time.Time{}
					select {
					case <-ctx.Done():
						return
					case <-signal:
					case <-time.After(s.hubWatchStateRetryDelay(1)):
					}
					continue
				}
				if signal == boundSignal {
					endWatch("observation subscription ended unexpectedly; re-register")
					return
				}
				if stream.refresh != nil {
					stream.refresh()
				}
				rebound, watchErr := openHubWatch(ctx, client, request, s.cfg.ProjectManager)
				if watchErr == nil {
					stream = rebound
					jm.setHubWatchRefresh(id, stream.refresh)
					var snapshot appwire.SessionWatchUpdate
					var open bool
					select {
					case snapshot, open = <-stream.updates:
					case <-stream.interrupted:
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
					if stream.needsRefresh() {
						refresh = true
						continue
					}
					if !open || (request.Scope == "top_level" && (snapshot.Roster == nil || !snapshot.Roster.Initial)) || (request.Scope == "" && (snapshot.Snapshot == nil || snapshot.Metadata.InstanceID != initial.Metadata.InstanceID || snapshot.Metadata.GenerationID != initial.Metadata.GenerationID || snapshot.Metadata.Ref != initial.Metadata.Ref)) {
						if !allowed() {
							continue
						}
						endWatch("target replaced or observation unavailable; re-register")
						return
					}
					if request.Scope == "top_level" {
						jm.resetHubRosterRevision(id)
					}
					initial, boundSignal = snapshot, signal
					stateFailures = 0
					outageStart = time.Time{}
					break
				}
				if permanentHubWatchError(watchErr) {
					if !allowed() {
						continue
					}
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
		if ctx.Err() != nil || !jm.hubWatchPresent(id) {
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

// rosterConsumer returns the roster watch's ID and the done signal of the
// transport consuming it, when a roster watch is registered.
func (jm *jobManager) rosterConsumer() (string, <-chan struct{}) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.sessionID, Target: hubRosterWatchKey, SendTo: watch.Caller})
	if cfg == nil {
		return "", nil
	}
	return cfg.watchID, cfg.rosterConsumerDone
}

// ownsRosterConsumer reports whether id still names the roster watch whose
// transport completion signal is done.
func (jm *jobManager) ownsRosterConsumer(id string, done <-chan struct{}) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	_, cfg, ok := jm.watchConfigByIDLocked(id)
	return ok && cfg.rosterConsumerDone == done
}

// recordRosterConsumerDone records the transport completion signal on the
// roster watch registration id, when it is still present.
func (jm *jobManager) recordRosterConsumerDone(id string, done chan struct{}, project bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if _, cfg, ok := jm.watchConfigByIDLocked(id); ok {
		cfg.rosterConsumerDone = done
		cfg.rosterProject = project
	}
}

func (jm *jobManager) hubWatchPresent(id string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	_, cfg, ok := jm.watchConfigByIDLocked(id)
	return ok && cfg.hubRef != ""
}

func (jm *jobManager) isClosing() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.closing
}
