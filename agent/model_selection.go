package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// modelSelection owns the ordering and acceptance of model picks: the issue
// counter, the choices queued for the turn boundary, the pick whose boundary
// application is validating, and the acceptance watermark that decides
// supersession. It carries no lock of its own: Session.mu guards every field,
// and each method requires the caller to hold it. Keeping these decisions
// together keeps an out-of-order validation from superseding an earlier valid
// choice.
type modelSelection struct {
	// pending holds the model switches requested while an input was in
	// flight (SetModel's queue path), together with the live listing each
	// pick-time preflight fetched, so the boundary application reuses it
	// instead of enumerating again. Insertion order means nothing: the applier
	// takes the newest entry by issue (popNewest), and the processing boundary
	// applies it (applyPendingModelSwitch) so the next turn runs on the newest
	// one that survives its own deferred validation. An empty slice queues
	// nothing.
	pending []pendingModelSwitch
	// issued is the issue counter for model picks: SetModel stamps the current
	// value on every admission, so each pick - accepted or rejected - owns a
	// unique, monotonic id.
	issued uint64
	// accepted is the issue of the newest pick an acceptance point committed:
	// a profile swap. A pick whose issue is older was superseded by a newer
	// accepted choice and drops at its commit check, and a queued entry older
	// than it is not applied. A store and a busy re-queue both leave it alone:
	// neither has passed the boundary's deferred history check, so neither may
	// cancel another pick. Validation failures never advance it, so a rejected
	// pick cannot cancel an earlier accepted one.
	accepted uint64
	// validating is the pick the boundary has popped and is applying:
	// accepted, but in neither pending nor the profile until the application
	// settles (commit, re-queue, drop, or retraction), every outcome of which
	// replaces the advertised pair itself. advertisedProfile keeps naming it
	// through that window so a synchronous read racing the boundary cannot
	// regress to the pre-pick model after the acceptance was published - but
	// only while the committed watermark (accepted) has not passed it: a newer
	// pick that commits while this one validates owns the advertised pair
	// instead, so the validating pick must not shadow it.
	validating *pendingModelSwitch
}

// issue stamps and returns the next model-pick issue. The caller holds s.mu.
func (m *modelSelection) issue() uint64 {
	m.issued++
	return m.issued
}

// superseded reports whether a newer pick has committed since seq was issued.
// A zero seq fences nothing (the immediate test seam). The caller holds s.mu.
func (m *modelSelection) superseded(seq uint64) bool {
	return seq != 0 && m.accepted > seq
}

// newerThanAccepted reports whether seq is still eligible to be stored for a
// boundary: a committed pick at or after it already owns the outcome. The
// caller holds s.mu.
func (m *modelSelection) newerThanAccepted(seq uint64) bool {
	return seq > m.accepted
}

// recordAccepted records that seq committed a profile swap, advancing the
// acceptance watermark only when it is newer. The caller holds s.mu.
func (m *modelSelection) recordAccepted(seq uint64) {
	if seq > m.accepted {
		m.accepted = seq
	}
}

// enqueue records a switch for the boundary applier. Order is decided at the
// pop by issue, not by insertion: an older pick can reach this point after a
// newer one queued (a slow preflight), and it must not become the newest
// choice merely by arriving last. The caller holds s.mu.
func (m *modelSelection) enqueue(entry pendingModelSwitch) {
	m.pending = append(m.pending, entry)
}

// hasAnyQueued reports whether any queued entry remains, including one a newer
// committed pick may have superseded. The caller holds s.mu.
func (m *modelSelection) hasAnyQueued() bool {
	return len(m.pending) > 0
}

// popNewest removes and returns the newest queued switch, the one whose choice
// the next turn should run on. Entries strictly older than the newest
// committed pick are dropped: that newer pick already owns the outcome, so an
// older one must not apply over it. The caller holds s.mu.
func (m *modelSelection) popNewest() (pendingModelSwitch, bool) {
	live := m.pending[:0]
	for _, entry := range m.pending {
		// Strictly older than the newest committed pick, so that pick owns the
		// outcome and this one must not apply over it.
		if entry.seq < m.accepted {
			continue
		}
		live = append(live, entry)
	}
	m.pending = live
	newest := m.newestIndex()
	if newest < 0 {
		m.pending = nil
		return pendingModelSwitch{}, false
	}
	entry := m.pending[newest]
	m.pending = append(m.pending[:newest], m.pending[newest+1:]...)
	return entry, true
}

// newest returns the queued pick that owns the session's next turn: newest by
// issue, skipping the picks a committed newer one superseded. The caller holds
// s.mu.
func (m *modelSelection) newest() (pendingModelSwitch, bool) {
	newest := m.newestIndex()
	if newest < 0 {
		return pendingModelSwitch{}, false
	}
	return m.pending[newest], true
}

// newestIndex is the one selection rule for which pending pick owns the
// session's next turn: newest by issue, skipping the picks a committed newer
// one superseded. popNewest applies it after pruning superseded entries;
// newest and advertisedProfile apply it without touching the queue. The caller
// holds s.mu.
func (m *modelSelection) newestIndex() int {
	newest := -1
	for i, entry := range m.pending {
		if entry.seq < m.accepted {
			continue
		}
		if newest < 0 || entry.seq > m.pending[newest].seq {
			newest = i
		}
	}
	return newest
}

// takeForValidation pops the newest queued pick and holds it as the validating
// choice in the same lock hold. The popped pick is accepted but in neither the
// queue nor the profile for the whole application, so the thread/model/set
// hook's synchronous refresh samples it concurrently; a sample landing between
// two separate holds would find the pick in neither place and regress
// thread/read to the pre-pick model after the acceptance was published. The
// caller holds s.mu.
func (m *modelSelection) takeForValidation() (pendingModelSwitch, bool) {
	entry, ok := m.popNewest()
	if ok {
		m.validating = &entry
	}
	return entry, ok
}

// settleValidation retires the validating pick's hold on the advertised pair.
// The caller has settled that application, and its outcome - the committed
// profile, a re-queued entry, or the retraction announcement - now owns the
// advertised pair on its own. A close that cut a committed application short
// leaves the pick still owed, so it goes back on the queue. The caller holds
// s.mu.
func (m *modelSelection) settleValidation(committed, closing bool) {
	if pick := m.validating; committed && pick != nil && closing && pick.seq > m.accepted {
		// The close cut the application short, so the pick is still owed.
		m.pending = append(m.pending, *pick)
	}
	m.validating = nil
}

// advertisedProfile returns the profile a client should be shown right now:
// the newest queued pick, else the validating pick while no committed pick has
// superseded it, else nil for the committed session profile. The caller holds
// s.mu.
func (m *modelSelection) advertisedProfile() *provider.Profile {
	if newest, ok := m.newest(); ok {
		return newest.profile
	}
	if m.validating != nil && m.validating.seq > m.accepted {
		return m.validating.profile
	}
	return nil
}

// savedPick is the accepted pick the session metadata names in place of the
// running profile, or nil when none waits. It is the newest one that no
// committed pick superseded and that the history so far can move to: a restore
// runs on the saved model without the boundary's history check. The caller
// holds s.mu.
func (m *modelSelection) savedPick(history []schema.Turn) *pendingModelSwitch {
	picks := slices.Clone(m.pending)
	if m.validating != nil {
		picks = append(picks, *m.validating)
	}
	var newest *pendingModelSwitch
	for i := range picks {
		pick := &picks[i]
		if pick.seq <= m.accepted || (newest != nil && pick.seq < newest.seq) ||
			len(unrepresentableHistoryKinds(history, pick.profile.Protocol())) > 0 {
			continue
		}
		newest = pick
	}
	return newest
}

// ReportedModelRef is the model a client should be shown for this session
// right now: the newest pick accepted for the turn boundary when one is
// queued, else the pick whose boundary application is still validating and
// that no committed pick has superseded, else the committed profile's pair.
// thread/model/set's hook samples it inside the
// server's critical section, so a pick accepted mid-turn is readable from
// thread/read before its boundary commits it - the read half of the acceptance
// SetModel publishes as EventNextModelChanged - and stays readable through
// the application itself, whose settle is what replaces the pair. A pick
// newer than the validating one that commits mid-application owns the sample,
// so the pair never regresses from a committed choice to the pick it
// superseded.
func (s *Session) ReportedModelRef() (model, provider string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if picked := s.modelSelection.advertisedProfile(); picked != nil {
		return picked.Model(), picked.ID()
	}
	p := s.profile
	return p.Model(), p.ID()
}

// modelSwitchTarget is a switch's requested model together with the instance
// the caller named, if any. The two halves are kept apart because a model id
// may itself contain slashes: OpenRouter serves "anthropic/claude-opus-5" as
// one of its own model ids, so the first segment of a joined ref does not say
// which half was the instance. An empty provider means the caller named only a
// ref and the current instance decides (SetModel's historic reading).
type modelSwitchTarget struct {
	provider string
	model    string
}

// ref renders the target as the instance/model reference the resolver and the
// live-listing calls take.
func (t modelSwitchTarget) ref() string {
	if t.provider == "" {
		return t.model
	}
	return t.provider + "/" + t.model
}

// explicit reports whether the caller named the instance, in which case it
// decides the target outright rather than the current profile.
func (t modelSwitchTarget) explicit() bool { return t.provider != "" }

// crossProviderFrom reports whether the target moves the session off base's
// instance. An explicitly named instance decides it: the current instance may
// serve the same model id under a namespaced name, and that must not keep it.
func (t modelSwitchTarget) crossProviderFrom(base *provider.Profile) bool {
	if t.explicit() {
		return !strings.EqualFold(t.provider, base.ID())
	}
	return base.CrossProviderRef(t.model)
}

// resolveProfileForRef resolves a model ref to a *provider.Profile. When the
// ref is classified as a cross-provider switch AND the session has a resolver,
// the resolver is called. Otherwise the current profile's WithModel is used
// (handles same-provider, strip, and keep cases).
func (s *Session) resolveProfileForRef(base *provider.Profile, ref string) (*provider.Profile, bool, error) {
	return s.resolveModelSwitchProfile(base, modelSwitchTarget{model: ref})
}

// resolveModelSwitchProfile resolves a switch target to the profile it lands
// on. A target whose instance the caller named resolves on that instance, so a
// model the current instance also serves under a namespaced id keeps neither
// the model nor the instance: the reader picked the direct row. A target that
// names only a ref keeps the historic classification (CrossProviderRef, then
// WithModel).
func (s *Session) resolveModelSwitchProfile(base *provider.Profile, target modelSwitchTarget) (*provider.Profile, bool, error) {
	if target.crossProviderFrom(base) {
		var resolved *provider.Profile
		if s.resolveProfile != nil {
			var err error
			resolved, err = s.resolveProfile(target.ref())
			if err != nil {
				// The ref may qualify its instance instead of passing it
				// separately, so the refusal names alternatives for whichever
				// instance the resolver was asked about.
				ref := registry.ParseRef(target.ref())
				instance := ref.Instance
				if instance == "" {
					instance = s.client.DefaultProvider()
				}
				err = s.client.CodexRosterRefusal(instance, ref.Model, err)
				return nil, false, err
			}
		}
		if resolved != nil {
			if cheapModelRef := base.CheapModelRefString(); cheapModelRef != "" {
				resolved = provider.WithCheapModel(resolved, cheapModelRef)
			}
			return resolved, true, nil
		}
		if target.explicit() {
			return nil, false, fmt.Errorf("provider %q is not configured", target.provider)
		}
	}
	return base.WithModel(target.ref()), false, nil
}

// pendingModelSwitch is a switch picked mid-input, waiting for the turn
// boundary. The primed instance and listing are the ones the pick-time
// preflight fetched; the boundary's applyModelSwitch reuses them so a queued
// switch costs one live enumeration, not two. The seq is the pick generation
// SetModel stamped, which fences the boundary application against superseding
// picks. popNewest's bool reports whether anything was queued.
type pendingModelSwitch struct {
	target         modelSwitchTarget
	primedInstance string
	primedListing  *llm.ModelListing
	seq            uint64
	// profile is the enriched profile the pick resolved to, the same one the
	// at-rest path commits, and the one source of the pick's identity: the
	// pair a client is shown while the pick waits for its boundary
	// (ReportedModelRef) and the profile a commit publication that lands after
	// this pick's acceptance re-announces from, so the visible selection moves
	// back to the queue's newest choice instead of resting on the
	// just-committed model until the pick's own boundary.
	profile *provider.Profile
	// fallbacks are the session's model fallbacks that stay valid under
	// profile. The metadata names them beside the pick, because a restore
	// refuses a saved fallback its model cannot use.
	fallbacks []string
}

// modelSwitchFence bounds one switch application's commit to the pick that
// started it. A zero value fences nothing (the immediate test seam).
type modelSwitchFence struct {
	// pickSeq is the issue SetModel stamped on this pick. At the commit
	// point an issue that the acceptance watermark (modelSelection.accepted)
	// has passed means a newer accepted pick owns the outcome: the
	// application drops instead of overwriting it.
	pickSeq uint64
	// queueWhenBusy re-queues the switch at the commit point instead of
	// committing when a turn is in flight: the at-rest pickers' "land it at
	// the next boundary" fallback, so a turn that started while the pick was
	// still validating never has the profile swapped under it. The pending
	// applier leaves it false - its own input call is the busy thing.
	queueWhenBusy bool
}

// SetModel changes the model used for future LLM calls. An explicit provider
// pins the target instance unambiguously (essential for upstream-namespaced
// model IDs like OpenRouter's "anthropic/claude-opus-5"). An empty provider
// ("") parses model as a bare model on the active instance or an
// "instance/model" ref.
//
// Takes effect on the next request. Returns an error (without changing any
// session state) when model is empty or cannot be resolved to a profile, when
// the current history contains content the target can't represent (see
// unrepresentableHistoryKinds), or when the target model fails live
// membership validation (see validateModelSwitchMembership). On a successful
// switch, cfg.ModelFallbacks entries that no longer validate against the new
// profile are dropped and reported in the model-switch marker.
//
// A switch requested while an input is in flight does not swap the profile
// under the running turn's rounds: it is validated as far as a moving session
// allows, then queued and applied at the turn boundary, so the next turn -
// typically the message the user was typing when they picked - runs on the new
// model and the running turn finishes on the one it started with. Acceptance
// publishes at once - EventNextModelChanged to subscribers, ReportedModelRef
// to thread/read - the same immediate reflection an effort change gets; the
// boundary's application then publishes the commit as EventModelChanged.
// History representability is re-checked at that boundary against the settled
// history; a switch that fails there surfaces as a transcript warning, is
// dropped rather than retried, and its acceptance is retracted.
//
// The metadata names an accepted pick before SetModel returns
// (modelSelection.savedPick), so a daemon that ends before the boundary
// restores on the picked model.
func (s *Session) SetModel(provider, model string) error {
	release, admissionErr := s.beginRetirementMutation("admission")
	if admissionErr != nil {
		return admissionErr
	}
	defer release()
	target := modelSwitchTarget{provider: strings.TrimSpace(provider), model: strings.TrimSpace(model)}
	if target.model == "" {
		return errors.New("model is required")
	}
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return nil
	}
	pickSeq := s.modelSelection.issue()
	if !s.turnInFlightLocked() {
		s.mu.Unlock()
		return s.applyModelSwitch(target, "", nil, modelSwitchFence{pickSeq: pickSeq, queueWhenBusy: true})
	}
	s.mu.Unlock()
	return s.queueModelSwitch(target, pickSeq)
}

// queueModelSwitch records a mid-input switch for the turn boundary. The
// pick-time validation mirrors the at-rest path as far as a moving session
// permits: the ref must resolve (a typo or unknown instance errors now, at
// the picker), and membership is preflighted against a live listing. The
// unrepresentable-history preflight is deliberately skipped - history is
// being appended to by the running turn - and re-run by the boundary's
// applyModelSwitch against settled history, reusing the listing this preflight
// fetched so the boundary pays no second enumeration.
// A pick that passes and is stored is accepted, and acceptance is published
// immediately (announceNextModel) even though the boundary applies it later:
// an accepted pick the composer cannot see until the boundary reads to the
// user as a pick that never happened.
func (s *Session) queueModelSwitch(target modelSwitchTarget, pickSeq uint64) error {
	primedInstance, primedListing := s.primeCodexRoster(target.ref())
	fence := modelSwitchFence{pickSeq: pickSeq, queueWhenBusy: true}
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return nil
	}
	if !s.turnInFlightLocked() {
		// The input ended while the preflight ran: the session is at rest, so
		// the switch can apply directly instead of waiting for a boundary
		// that already fired.
		s.mu.Unlock()
		return s.applyModelSwitch(target, primedInstance, primedListing, fence)
	}
	nextProfile, _, err := s.resolveModelSwitchProfile(s.profile, target)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	client := s.client
	s.mu.Unlock()

	// The returned profile is the one the enumeration enriched with the live
	// listing's rows - the same profile the at-rest path commits, and the one
	// the accepted pick advertises: a gateway's live listing is the only place
	// a model's reasoning tiers may appear, and announcing the pre-listing
	// profile would show the composer an empty ladder until the boundary.
	nextProfile, primedInstance, primedListing, err = resolveModelSwitchTarget(client, nextProfile, s.id, *s.providerAdapterTimeout(), primedInstance, primedListing)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return nil
	}
	if !s.turnInFlightLocked() {
		s.mu.Unlock()
		return s.applyModelSwitch(target, primedInstance, primedListing, fence)
	}
	// Last pick wins, but only among picks that pass their own validation.
	// Storing neither accepts the pick nor displaces an older queued one: the
	// boundary's deferred history check still runs against settled history, so
	// a store that advanced the acceptance watermark would let a pick that is
	// about to be rejected cancel another, which is the outcome this queue
	// exists to avoid. The watermark here only skips a store a newer pick has
	// already committed; ordering is the pop's job (see popNewest), so a slow
	// older pick still queues and can apply if the newer one fails its
	// deferred check.
	var announce *provider.Profile
	if s.modelSelection.newerThanAccepted(pickSeq) {
		s.enqueuePendingModelLocked(pendingModelSwitch{target: target, primedInstance: primedInstance, primedListing: primedListing, seq: pickSeq, profile: nextProfile})
		// A call waiting out the old model's usage limit retries on this
		// one now rather than at the turn boundary it is waiting to reach.
		s.wakeQuotaWaitLocked()
		// The queue owns the visible choice, so only the entry the queue would
		// pop next is announced: an older pick whose preflight finishes after a
		// newer one queued announces nothing, because the newer pick's own
		// announcement still stands and the late arrival must not move the
		// composer's label backwards.
		if newest, ok := s.modelSelection.newest(); ok && newest.seq == pickSeq {
			announce = newest.profile
		}
	}
	s.mu.Unlock()
	s.maybeAutoSave()
	if announce != nil {
		// The pick is accepted: the next turn runs on it, and a subscriber's
		// label plus thread/read must say so now - the same accept-time
		// reflection an effort change gets - instead of first at the
		// boundary's commit publication.
		s.announceNextModel(announce)
	}
	return nil
}

// enqueuePendingModelLocked partitions the session's model fallbacks for the
// switch's target profile and records the switch for the boundary applier.
// Callers hold s.mu.
func (s *Session) enqueuePendingModelLocked(entry pendingModelSwitch) {
	entry.fallbacks, _ = s.partitionModelFallbacks(entry.profile)
	s.modelSelection.enqueue(entry)
}

// applyPendingModelSwitch applies queued switches once no rounds remain. Its
// callers are the input loop's two ownership points: before admitting each
// turn (where the previous turn's deferred settlement has already run) and at
// the idle tail after the input drains. The guard is the PROCESSING state
// alone, not turnInFlightLocked, because goalInTurn is still set at both
// sites for the input call that owns them. A failed application is reported
// as a warning and dropped, not retried: the invalid choice stays visible in
// the transcript while a re-pick re-enters the normal path. A superseded
// application drops silently, and the loop then re-reads the queue: a newer
// pick may have been accepted while the superseded one was still fetching,
// and it must still land before the turn the caller is about to admit.
func (s *Session) applyPendingModelSwitch() {
	s.applyQueuedModelSwitches(false)
}

// applyQueuedModelSwitches is the shared pending applier. inWaitingCall is
// its one caller that applies while the state is still processing: a model
// call that waited out a usage limit (waitOutUsageLimit). The switch is what
// lets that call retry on a model the spent allowance may not limit; the
// call owns the input, and its round has started nothing the new profile
// could be swapped under.
//
// The applier takes no retirement-admission lease of its own. Every caller
// runs inside the input's "turn" lease: both input-loop sites are inside
// processInputKindWithProvenance, which holds that lease through its deferred
// apply, and the quota wait's call runs inside that input's rounds.
// RetirementController.TryClaim enters "preparing" only while no lease is
// active, so admission cannot close under this call. A nested lease here
// could only ever be refused after the pop, with the pick already out of the
// queue - the shape that lost an accepted pick in #6973.
func (s *Session) applyQueuedModelSwitches(inWaitingCall bool) {
	for {
		s.mu.Lock()
		// A closing session commits no switch. Its picks stay queued, so the
		// metadata its close saves still names the newest one.
		if (s.state == SessionProcessing && !inWaitingCall) || s.closingOrClosedLocked() {
			s.mu.Unlock()
			return
		}
		pending, ok := s.modelSelection.takeForValidation()
		s.mu.Unlock()
		if !ok {
			return
		}
		err := s.applyModelSwitch(pending.target, pending.primedInstance, pending.primedListing, modelSwitchFence{pickSeq: pending.seq})
		s.mu.Lock()
		s.modelSelection.settleValidation(err == nil, s.closingOrClosedLocked())
		s.mu.Unlock()
		if err != nil {
			// The metadata must stop naming the pick the session will not run.
			s.maybeAutoSave()
			s.emit(events.WarningData{
				Message: "queued model switch to " + pending.target.ref() + " did not apply: " + err.Error(),
				Source:  "model_switch",
			})
			// The pick's own acceptance announcement named a model the session
			// will not run. With nothing else queued, retract it to what the
			// session actually runs so no surface keeps showing the failed
			// pick; an older pick still queued announces itself when its own
			// application settles here.
			s.mu.Lock()
			_, stillQueued := s.modelSelection.newest()
			s.mu.Unlock()
			if !stillQueued {
				s.announceNextModel(s.currentProfile())
			}
		}
	}
}

// announceNextModel publishes the session's next-turn model as an
// EventNextModelChanged: the named profile's pair and reasoning ladder, over
// the context settlement current right now. The running turn's profile is
// untouched - the context figures stay the running model's, so a subscriber's
// meter does not re-basis against a model that has not started a turn; the
// boundary's EventModelChanged re-settles them against the new profile. The
// caller holds no locks: the emit blocks on the authoritative consumer, and
// that consumer reaches session state.
func (s *Session) announceNextModel(profile *provider.Profile) {
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	// The figures are what thread/read answers for this same state
	// (ContextStatus): one memoized sample, so a subscriber's meter and the
	// status projection can never disagree about the running model's context.
	usage, pressure := s.ContextStatus()
	s.emit(events.NextModelChangedData{
		Provider:               profile.ID(),
		Model:                  profile.Model(),
		ReasoningEffortLevels:  profile.ReasoningEffortLevels(),
		SupportsReasoning:      profile.SupportsReasoning(),
		DefaultReasoningEffort: profileDefaultReasoningEffort(profile),
		ContextUsed:            usage.Used,
		ContextWindow:          usage.Window,
		ContextPressure:        pressure,
		ContextAssumed:         usage.Assumed,
		CompactionThreshold:    usage.CompactionThreshold,
	})
}

// applyModelSwitch is SetModel's committed switch: resolve, validate against
// settled history, swap the profile, record the marker turn, publish
// EventModelChanged, and persist. The caller owns the retirement admission -
// SetModel and the pending applier each hold one. A primed listing the caller
// already fetched (the queue's pick-time preflight) is reused instead of a
// fresh enumeration; nil primes here. The fence bounds the commit to the pick
// that started it: a superseded pick drops, and an at-rest pick that finds a
// turn in flight at the commit point queues for that turn's boundary instead
// of swapping under it. The commit through the publication is serialized under
// modelSwitchPublishMu, so the marker and event land in the order the swaps
// committed; supersession is decided once, before the swap, so a committed
// application always publishes - a newer pick that has only queued can still
// fail its own deferred validation. The profile a commit replaces is read at
// the commit itself: an earlier pick's application can move the session
// through another provider while this one validates, so the
// communicate-override carry, the provider-tool reconciliation, and the
// marker's from-claim follow the transition that actually happened, never the
// pick-time classification.
func (s *Session) applyModelSwitch(target modelSwitchTarget, primedInstance string, primedListing *llm.ModelListing, fence modelSwitchFence) error {
	if primedListing == nil {
		// A named Codex model may exist only in the target instance's live
		// roster. List it before s.mu: the strict cross-provider resolve below
		// runs under the lock and must stay a pure registry lookup, while the
		// live rows this applies are what let it accept a model the bundled
		// roster lags.
		primedInstance, primedListing = s.primeCodexRoster(target.ref())
	}
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return nil
	}
	nextProfile, _, err := s.resolveModelSwitchProfile(s.profile, target)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	// Unrepresentable-history preflight: reject before any state changes when
	// the target can't faithfully carry content kinds already in history.
	if kinds := unrepresentableHistoryKinds(s.history, nextProfile.Protocol()); len(kinds) > 0 {
		s.mu.Unlock()
		return fmt.Errorf("cannot switch to %s: history contains content unrepresentable by that target (%s)", nextProfile.ID(), formatContentKinds(kinds))
	}
	client := s.client
	s.mu.Unlock()

	// Live model list is fetched once and reused for both metadata fill and
	// the membership preflight below (see resolveModelSwitchTarget) — this
	// rejects before any state changes when the target instance can
	// enumerate its models and the requested model isn't among them. The
	// instance and listing are kept for the fence's re-queue below.
	nextProfile, listedInstance, listing, err := resolveModelSwitchTarget(client, nextProfile, s.id, *s.providerAdapterTimeout(), primedInstance, primedListing)
	if err != nil {
		return err
	}

	// The publication lock spans the commit through the publication, so a
	// second application cannot commit - and so cannot publish - inside this
	// application's swap-to-publication window: publications land in the order
	// their swaps committed, and a committed swap always tells its own story.
	// Supersession is decided once, below, before the swap - a pick the
	// watermark has passed drops without committing, and a newer pick that has
	// merely queued must not suppress a committed publication, because that
	// queued pick can still fail its own deferred validation and leave nothing
	// to correct the subscribers with.
	s.modelSwitchPublishMu.Lock()
	defer s.modelSwitchPublishMu.Unlock()
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return nil
	}
	if s.modelSelection.superseded(fence.pickSeq) {
		// A newer accepted pick superseded this one while it validated; the
		// newer choice owns the outcome, so this application drops.
		s.mu.Unlock()
		return nil
	}
	if fence.queueWhenBusy && s.turnInFlightLocked() {
		// A turn started while this at-rest pick was still validating. Queue
		// for that turn's boundary instead of swapping the profile under it,
		// carrying the listing this validation already fetched. Queuing is not
		// accepting: the boundary re-runs the history check against the
		// history the in-flight turn appended, so this pick can still be
		// rejected there and must not cancel an older one in the meantime.
		// The pop orders entries by issue, so it still applies before any
		// older queued pick that survives.
		s.enqueuePendingModelLocked(pendingModelSwitch{target: target, primedInstance: listedInstance, primedListing: listing, seq: fence.pickSeq, profile: nextProfile})
		s.wakeQuotaWaitLocked()
		s.mu.Unlock()
		s.maybeAutoSave()
		// Queued is accepted for the next boundary, so the pick is published
		// the same moment the queue path above publishes one.
		s.announceNextModel(nextProfile)
		return nil
	}
	// Committing accepts the pick.
	s.modelSelection.recordAccepted(fence.pickSeq)
	// The profile this commit actually replaces is the one the session runs
	// right now: an earlier pick's application may have moved the session
	// through another provider while this one validated, so every
	// transition-relative fact - the communicate-override carry, the
	// provider-tool reconciliation, and the marker's from-claim - is read
	// here, under the commit lock, never from the pick-time snapshot.
	commitPrev := s.profile
	if target.crossProviderFrom(commitPrev) {
		nextProfile = nextProfile.WithCommunicateOverridesFrom(commitPrev)
	}
	s.profile = nextProfile
	// The namer's spent-allowance latch was learned against the profile being
	// replaced, so it does not survive the swap (see
	// forgetSessionNamerQuotaExhaustionLocked).
	s.forgetSessionNamerQuotaExhaustionLocked()
	if s.contextMgr != nil {
		s.contextMgr.SetProfile(s.profile)
	}
	s.rebuildToolDefsCache()
	// Knowledge cutoff must be recomputed BEFORE the prompt-cache refresh
	// below, or the cached prompt keeps claiming the launch model's cutoff
	// forever (G15).
	s.envInfo.KnowledgeCutoff = nextProfile.KnowledgeCutoff()
	promptWarning, _ := s.refreshSystemPromptCache(s.env) // already holding s.mu; currentEnv() would deadlock
	// Post-swap fallback re-validation: cfg.ModelFallbacks entries that no
	// longer validate against the new profile are dropped; their names are
	// surfaced in the switch marker's warning line below.
	s.lastDroppedModelFallbacks = s.revalidateModelFallbacksLocked()
	// Context-window-shrink warning: the new profile may have a smaller
	// window than the old one, so estimated usage against the just-applied
	// profile (contextMgr.SetProfile above) may already exceed its
	// compaction threshold. Blocking the switch would strand users on
	// expensive models; the marker just warns.
	var usage ContextMetrics
	var contextPressure float64
	contextWarningPct := 0
	contextWarning := false
	contextWindowAssumed := false
	assumedWindowTokens := 0
	if s.contextMgr != nil {
		// One EstimateUsage read carries the pressure AND whether the window it
		// is measured against is the unknown-window assumption, so the marker
		// can name the assumption instead of presenting a percentage of 128K as
		// a fact about the new model's real window (#4598 follow-up).
		usage = s.contextMgr.EstimateUsage(s.history, len(s.cachedSystemPrompt))
		if usage.Window > 0 {
			contextPressure = float64(usage.Used) / float64(usage.Window)
			if contextPressure >= s.contextMgr.CheckpointThresholdFor(nextProfile) {
				contextWarning = true
				contextWarningPct = int(contextPressure*100 + 0.5)
				contextWindowAssumed = usage.Assumed
				assumedWindowTokens = usage.Window
			}
		}
	}
	// Snapshot the facts the marker needs and leave the lock before the
	// history scan: the count walks every turn, and the lock is shared with
	// turn processing.
	markerHistory := append([]schema.Turn(nil), s.history...)
	droppedFallbacks := append([]string(nil), s.lastDroppedModelFallbacks...)
	s.mu.Unlock()
	markerText := buildModelSwitchMarkerText(modelSwitchMarkerParams{
		oldProfile:                commitPrev,
		nextProfile:               nextProfile,
		contextWarning:            contextWarning,
		contextWarningPct:         contextWarningPct,
		contextUsedTokens:         usage.Used,
		compactionThresholdTokens: usage.CompactionThreshold,
		contextWindowAssumed:      contextWindowAssumed,
		assumedWindowTokens:       assumedWindowTokens,
		droppedFallbacks:          droppedFallbacks,
		orphanedToolResultMedia:   orphanedToolResultMediaCount(markerHistory, commitPrev, nextProfile),
	})
	if hook := s.cfg.testOnly.beforeModelSwitchPublish; hook != nil {
		hook()
	}
	s.reportPromptRenderFailure(promptWarning)
	// Persisted marker turn (N5): a new schema.Turn kind rendered as a
	// systemMessage by both projection paths and excluded from
	// expandHistory. Must be appended (and thus visible to a replaying
	// client) before the live-only EventModelChanged notification below.
	marker := schema.NewTurn(schema.TurnModelSwitch, llm.System(markerText))
	marker.ModelSwitch = &schema.ModelSwitchInfo{
		OldProvider: commitPrev.ID(), OldModel: commitPrev.Model(),
		NewProvider: nextProfile.ID(), NewModel: nextProfile.Model(),
	}
	marker.ModelSwitch.ContextWindow, marker.ModelSwitch.ContextWindowSource = budgetingWindow(nextProfile)
	s.recordTurn(marker, marker)
	s.emit(events.ModelChangedData{
		OldProvider:            commitPrev.ID(),
		OldModel:               commitPrev.Model(),
		NewProvider:            nextProfile.ID(),
		NewModel:               nextProfile.Model(),
		ReasoningEffortLevels:  nextProfile.ReasoningEffortLevels(),
		SupportsReasoning:      nextProfile.SupportsReasoning(),
		DefaultReasoningEffort: profileDefaultReasoningEffort(nextProfile),
		MarkerText:             markerText,
		ContextUsed:            usage.Used,
		ContextWindow:          usage.Window,
		ContextPressure:        contextPressure,
		ContextAssumed:         usage.Assumed,
		CompactionThreshold:    usage.CompactionThreshold,
	})
	// A pick accepted while this switch was publishing is still the queue's
	// newest choice, and its acceptance was already published. The commit
	// frame above names the model the session runs now, so without this the
	// advertised selection rests on the committed model until the pick's own
	// boundary - burying the acceptance. Re-announce the newest accepted pick
	// here, under the publication lock, where no further commit can land
	// between the two and undo it.
	s.mu.Lock()
	var queuedPick *provider.Profile
	if newest, ok := s.modelSelection.newest(); ok {
		queuedPick = newest.profile
	}
	s.mu.Unlock()
	if queuedPick != nil {
		s.announceNextModel(queuedPick)
	}
	// Flush meta.json so a daemon crash before the next happy-path turn
	// boundary doesn't leave on-disk model stale. Kata wnfz. maybeAutoSave
	// re-acquires s.mu via s.Meta(), so the lock must be released first.
	s.maybeAutoSave()
	s.resumeRootAttentionAfterModelSwitch()
	return nil
}

// primeCodexRoster applies the target instance's live listing when a named
// model is a Codex id the bundled roster does not carry. The switch's own
// resolve runs under s.mu, so the network call lives here instead, outside the
// lock; a failure leaves the resolve to report its authoritative error.
func (s *Session) primeCodexRoster(ref string) (string, *llm.ModelListing) {
	ref = strings.TrimSpace(ref)
	instance, model, ok := strings.Cut(ref, "/")
	if !ok || instance == "" || s.client == nil {
		return "", nil
	}
	s.mu.Lock()
	base := s.profile
	s.mu.Unlock()
	if base != nil && strings.EqualFold(instance, base.ID()) {
		return "", nil
	}
	r := s.client.Registry()
	if base != nil {
		if res, err := r.ResolveInstanceModelFacts(base.ID(), ref); err == nil && !res.Synthesized && !registry.BoolValue(res.Model.Disabled) {
			// The current instance already serves this namespaced id; the
			// first segment is a model namespace, not a provider switch.
			return "", nil
		}
	}
	if !r.HasInstance(instance) {
		// A namespaced model on the current instance (an OpenRouter
		// "anthropic/..." id) is not a provider switch. Resolving the raw
		// ref would name the anthropic instance and mint its credential.
		return "", nil
	}
	if _, err := r.ResolveInstanceModelFacts(instance, model); err == nil || !errors.Is(err, registry.ErrCodexModelNotListed) {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), llm.LiveModelListTimeout)
	defer cancel()
	listing, err := s.client.Models(s.apiLogContext(ctx), instance)
	if err != nil || !listing.Usable {
		return "", nil
	}
	return instance, &listing
}

// buildModelSwitchMarkerText renders the persisted model-switch marker text:
// "Switched model: <old provider/model> → <new provider/model>", with
// warning lines appended when estimated context usage exceeds the new
// profile's compaction threshold and/or the switch dropped now-invalid
// cfg.ModelFallbacks entries (N5, decision rows "Transcript marker" /
// "Context-window shrink" / "Model-fallbacks after a switch").
// When the new profile's window is unknown the warning percentage is measured
// against contextmgr.AssumedContextWindow, so that warning names the assumed
// window (the "~" the clients mark an assumed window figure with) rather than
// reading as a fact about the model's real size.
// modelSwitchMarkerParams collects the inputs to buildModelSwitchMarkerText so
// the call site names each field rather than relying on positional order.
type modelSwitchMarkerParams struct {
	oldProfile                *provider.Profile
	nextProfile               *provider.Profile
	contextWarning            bool
	contextWarningPct         int
	contextUsedTokens         int
	compactionThresholdTokens int
	// contextWindowAssumed and assumedWindowTokens describe the window the
	// warning percentage is measured against when it is the unknown-window
	// assumption, not a size anything vouches for.
	contextWindowAssumed bool
	assumedWindowTokens  int
	droppedFallbacks     []string
	// orphanedToolResultMedia counts tool-result media payloads already in the
	// transcript that the new target cannot see. Request assembly drops their
	// bytes (#4217); the marker makes that drop visible instead of silent. The
	// same count covers images and documents once a protocol carries one.
	orphanedToolResultMedia int
}

func buildModelSwitchMarkerText(p modelSwitchMarkerParams) string {
	lines := []string{fmt.Sprintf("Switched model: %s/%s → %s/%s", p.oldProfile.ID(), p.oldProfile.Model(), p.nextProfile.ID(), p.nextProfile.Model())}
	if p.contextWarning {
		if p.compactionThresholdTokens > 0 {
			lines = append(lines, fmt.Sprintf("Warning: context usage (~%d tokens) is over %s/%s's compaction threshold (%d tokens).", p.contextUsedTokens, p.nextProfile.ID(), p.nextProfile.Model(), p.compactionThresholdTokens))
		} else if p.contextWindowAssumed {
			lines = append(lines, fmt.Sprintf("Warning: context usage is at ~%d%% of %s's assumed context window (~%d tokens), over the compaction threshold.", p.contextWarningPct, p.nextProfile.ID(), p.assumedWindowTokens))
		} else {
			lines = append(lines, fmt.Sprintf("Warning: context usage is at ~%d%% of %s's context window, over the compaction threshold.", p.contextWarningPct, p.nextProfile.ID()))
		}
	}
	if len(p.droppedFallbacks) > 0 {
		lines = append(lines, fmt.Sprintf("Warning: dropped model fallbacks no longer valid for %s: %s", p.nextProfile.ID(), strings.Join(p.droppedFallbacks, ", ")))
	}
	if p.orphanedToolResultMedia > 0 {
		lines = append(lines, fmt.Sprintf("Warning: %s read earlier in this session cannot be seen by %s; they stay in the transcript but are omitted from requests.", pluralizedUnit(p.orphanedToolResultMedia, "tool-result media item"), p.nextProfile.ID()))
	}
	return strings.Join(lines, "\n")
}

// orphanedToolResultMediaCount counts the tool-result media payloads already in
// history that from saw and to cannot: those are the attachments this switch
// puts out of the model's view. The delivery predicates decide per media type,
// so the count covers images and, on a protocol that carries one, documents.
func orphanedToolResultMediaCount(history []schema.Turn, from, to *provider.Profile) int {
	if from == nil || to == nil {
		return 0
	}
	count := 0
	for _, t := range history {
		for _, p := range t.Message.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 {
				continue
			}
			mt := p.ToolResult.ImageMediaType
			if llm.RowSeesToolResultMedia(from.Resolved(), mt) && !llm.RowSeesToolResultMedia(to.Resolved(), mt) {
				count++
			}
		}
	}
	return count
}
