package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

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
	if picked := s.modelSelection.AdvertisedProfile(); picked != nil {
		return picked.Model(), picked.ID()
	}
	p := s.profile
	return p.Model(), p.ID()
}

// resolveProfileForRef resolves a model ref to a *provider.Profile. When the
// ref is classified as a cross-provider switch AND the session has a resolver,
// the resolver is called. Otherwise the current profile's WithModel is used
// (handles same-provider, strip, and keep cases).
func (s *Session) resolveProfileForRef(base *provider.Profile, ref string) (*provider.Profile, bool, error) {
	return s.resolveModelSwitchProfile(base, model.SwitchTarget{Model: ref})
}

// resolveModelSwitchProfile resolves a switch target to the profile it lands
// on. A target whose instance the caller named resolves on that instance, so a
// model the current instance also serves under a namespaced id keeps neither
// the model nor the instance: the reader picked the direct row. A target that
// names only a ref keeps the historic classification (CrossProviderRef, then
// WithModel).
func (s *Session) resolveModelSwitchProfile(base *provider.Profile, target model.SwitchTarget) (*provider.Profile, bool, error) {
	return model.ResolveSwitchProfile(base, target, s.resolveProfile, s.client)
}

// modelSwitchFence bounds one switch application's commit to the pick that
// started it. A zero value fences nothing (the immediate test seam).
type modelSwitchFence struct {
	// pickSeq is the issue SetModel stamped on this pick. At the commit
	// point an issue that the acceptance watermark (Selection.accepted)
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
// UnrepresentableHistoryKinds), or when the target model fails live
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
// (Selection.SavedPick), so a daemon that ends before the boundary
// restores on the picked model.
func (s *Session) SetModel(provider, modelRef string) error {
	release, admissionErr := s.beginRetirementMutation("admission")
	if admissionErr != nil {
		return admissionErr
	}
	defer release()
	target := model.SwitchTarget{Provider: strings.TrimSpace(provider), Model: strings.TrimSpace(modelRef)}
	if target.Model == "" {
		return errors.New("model is required")
	}
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return nil
	}
	pickSeq := s.modelSelection.Issue()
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
func (s *Session) queueModelSwitch(target model.SwitchTarget, pickSeq uint64) error {
	primedInstance, primedListing := s.primeCodexRoster(target.Ref())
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
	if s.modelSelection.NewerThanAccepted(pickSeq) {
		s.enqueuePendingModelLocked(model.PendingSwitch{Target: target, PrimedInstance: primedInstance, PrimedListing: primedListing, Seq: pickSeq, Profile: nextProfile})
		// A call waiting out the old model's usage limit retries on this
		// one now rather than at the turn boundary it is waiting to reach.
		s.wakeQuotaWaitLocked()
		// The queue owns the visible choice, so only the entry the queue would
		// pop next is announced: an older pick whose preflight finishes after a
		// newer one queued announces nothing, because the newer pick's own
		// announcement still stands and the late arrival must not move the
		// composer's label backwards.
		if newest, ok := s.modelSelection.Newest(); ok && newest.Seq == pickSeq {
			announce = newest.Profile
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
func (s *Session) enqueuePendingModelLocked(entry model.PendingSwitch) {
	entry.Fallbacks, _ = s.partitionModelFallbacks(entry.Profile)
	s.modelSelection.Enqueue(entry)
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
		pending, ok := s.modelSelection.TakeForValidation()
		s.mu.Unlock()
		if !ok {
			return
		}
		err := s.applyModelSwitch(pending.Target, pending.PrimedInstance, pending.PrimedListing, modelSwitchFence{pickSeq: pending.Seq})
		s.mu.Lock()
		s.modelSelection.SettleValidation(err == nil, s.closingOrClosedLocked())
		s.mu.Unlock()
		if err != nil {
			// The metadata must stop naming the pick the session will not run.
			s.maybeAutoSave()
			s.emit(events.WarningData{
				Message: "queued model switch to " + pending.Target.Ref() + " did not apply: " + err.Error(),
				Source:  "model_switch",
			})
			// The pick's own acceptance announcement named a model the session
			// will not run. With nothing else queued, retract it to what the
			// session actually runs so no surface keeps showing the failed
			// pick; an older pick still queued announces itself when its own
			// application settles here.
			s.mu.Lock()
			_, stillQueued := s.modelSelection.Newest()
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
func (s *Session) applyModelSwitch(target model.SwitchTarget, primedInstance string, primedListing *llm.ModelListing, fence modelSwitchFence) error {
	if primedListing == nil {
		// A named Codex model may exist only in the target instance's live
		// roster. List it before s.mu: the strict cross-provider resolve below
		// runs under the lock and must stay a pure registry lookup, while the
		// live rows this applies are what let it accept a model the bundled
		// roster lags.
		primedInstance, primedListing = s.primeCodexRoster(target.Ref())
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
	if kinds := model.UnrepresentableHistoryKinds(s.history, nextProfile.Protocol()); len(kinds) > 0 {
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
	if s.modelSelection.Superseded(fence.pickSeq) {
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
		s.enqueuePendingModelLocked(model.PendingSwitch{Target: target, PrimedInstance: listedInstance, PrimedListing: listing, Seq: fence.pickSeq, Profile: nextProfile})
		s.wakeQuotaWaitLocked()
		s.mu.Unlock()
		s.maybeAutoSave()
		// Queued is accepted for the next boundary, so the pick is published
		// the same moment the queue path above publishes one.
		s.announceNextModel(nextProfile)
		return nil
	}
	// Committing accepts the pick.
	s.modelSelection.RecordAccepted(fence.pickSeq)
	// The profile this commit actually replaces is the one the session runs
	// right now: an earlier pick's application may have moved the session
	// through another provider while this one validated, so every
	// transition-relative fact - the communicate-override carry, the
	// provider-tool reconciliation, and the marker's from-claim - is read
	// here, under the commit lock, never from the pick-time snapshot.
	commitPrev := s.profile
	if target.CrossProviderFrom(commitPrev) {
		nextProfile = nextProfile.WithCommunicateOverridesFrom(commitPrev)
	}
	s.profile = nextProfile
	// The namer's spent-allowance latch was learned against the profile being
	// replaced, so it does not survive the swap (see
	// naming.State.ClearQuotaSuppression).
	s.naming.ClearQuotaSuppression()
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
	markerThresholdTokens := usage.CompactionThreshold
	if s.cfg.CompactAtPercent > 0 {
		// The session percentage supplies this budget, so the warning's window
		// branches describe it instead of labelling it the model's threshold.
		markerThresholdTokens = 0
	}
	markerText := model.BuildSwitchMarkerText(model.SwitchMarkerParams{
		OldProfile:                commitPrev,
		NextProfile:               nextProfile,
		ContextWarning:            contextWarning,
		ContextWarningPct:         contextWarningPct,
		ContextUsedTokens:         usage.Used,
		CompactionThresholdTokens: markerThresholdTokens,
		ContextWindowAssumed:      contextWindowAssumed,
		AssumedWindowTokens:       assumedWindowTokens,
		DroppedFallbacks:          droppedFallbacks,
		OrphanedToolResultMedia:   replay.OrphanedToolResultMediaCount(markerHistory, commitPrev, nextProfile),
	})
	if hook := s.cfg.testOnly.beforeModelSwitchPublish; hook != nil {
		hook()
	}
	s.reportPromptRenderFailure(promptWarning)
	// Persisted marker turn (N5): a new schema.Turn kind rendered as a
	// systemMessage by both projection paths and excluded from
	// replay.Expand. Must be appended (and thus visible to a replaying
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
	if newest, ok := s.modelSelection.Newest(); ok {
		queuedPick = newest.Profile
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
// resolve runs under s.mu, so the network call lives outside the lock.
func (s *Session) primeCodexRoster(ref string) (string, *llm.ModelListing) {
	if s.client == nil {
		return "", nil
	}
	s.mu.Lock()
	base := s.profile
	s.mu.Unlock()
	return model.PrimeCodexRoster(s.client, base, s.id, ref)
}

// preparedModelCall carries one round's complete model-call inputs by value so
// a later preparation cannot replace the source, priced route, or projected
// request another round still holds. The primary and fallback targets share
// the system prompt, but each projects the captured turns for its own model.
type preparedModelCall struct {
	profile         *provider.Profile
	systemPrompt    string
	history         []llm.Message
	request         llm.Request
	omitted         replay.OmittedToolImages
	fullHistory     []llm.Message
	reasoningEffort string
	fallbackSource  roundFallbackSource
}

// providerAdapterTimeout resolves the validated session policy for auxiliary
// calls as well as their retries. It imposes no total request deadline.
func (s *Session) providerAdapterTimeout() *llm.AdapterTimeout {
	idle, _ := ParseProviderIdleTimeout(s.cfg.ProviderIdleTimeout)
	return &llm.AdapterTimeout{Connect: 10 * time.Second, StreamRead: idle}
}

func (s *Session) projectImageByteBudget(target registry.Resolved, messages []llm.Message) ([]llm.Message, replay.OmittedToolImages) {
	s.mu.Lock()
	budget, known := s.mediaReplay.ImageBudget(target)
	s.mu.Unlock()
	if !known {
		return messages, nil
	}
	return budget.Project(target.Protocol, messages)
}

func (s *Session) rememberImageBudget(target registry.Resolved, retry *replay.ImageByteRetry, used, limit int) {
	s.mu.Lock()
	dropped := retry.RememberImageBudget(&s.mediaReplay, target, limit)
	s.mu.Unlock()
	s.emit(events.WarningData{
		Source: string(diagnostic.SourceProvider), Code: "image_byte_budget",
		Title:   "Older tool images omitted",
		Message: fmt.Sprintf("The provider reported %d image bytes against a %d-byte limit. Continued without %s.", used, limit, sysmsg.PluralizedUnit(dropped, "older tool image")),
		Hint:    "The transcript keeps the original images.",
	})
}

// completeSingleShot executes one clean, zero-tool, history-free single-shot
// completion routed through the session's active provider configuration and
// shared auxiliary-caller refusal cache. It always records billed token usage
// on contextMgr (even when local schema validation fails) and never updates
// context-pressure input measurements (RecordInputTokensFor).
func (s *Session) completeSingleShot(ctx context.Context, req singlecall.Request) singlecall.Result {
	if s == nil {
		return singlecall.Result{Err: singlecall.ErrClientUnavailable}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = s.apiLogContext(ctx)

	res := s.auxLLM.Query(ctx, req)
	if hasSingleCallUsage(res.Usage) {
		if s.contextMgr != nil {
			s.contextMgr.AddUsage(res.Usage)
		}
		outerCallID := req.ParentCallID
		if outerCallID == "" {
			if id, ok := ctx.Value(ctxToolCallID).(string); ok {
				outerCallID = id
			}
		}
		s.emit(events.SubLMUsageData{
			QueryID:        req.QueryID,
			AttemptGroupID: res.AttemptGroupID,
			CellID:         req.CellID,
			OuterCallID:    outerCallID,
			RequestedRoute: res.RequestedRoute,
			ActualRoute:    res.ActualRoute,
			Usage:          res.Usage,
			DurationMS:     res.DurationMS,
			Status:         singlecall.StatusForError(res.Err),
		})
	}
	return res
}

func (s *Session) resolveSingleCallRoute(ctx context.Context, base *provider.Profile, ref string) (*provider.Profile, error) {
	resolved, crossProvider, err := s.resolveProfileForRef(base, ref)
	if err != nil {
		return nil, fmt.Errorf("model override %q: %w", ref, err)
	}
	if crossProvider {
		resolved = resolved.WithCommunicateOverridesFrom(base)
	}
	resolved, _, _, err = resolveModelSwitchTargetContext(ctx, s.client, resolved, s.id, *s.providerAdapterTimeout(), "", nil)
	if err != nil {
		return nil, fmt.Errorf("model override %q: %w", ref, err)
	}
	return resolved, nil
}

// hasSingleCallUsage reports whether u carries any non-zero token counter so
// all-zero usage from failed or unbilled calls skips contextMgr.AddUsage as a no-op.
func hasSingleCallUsage(u llm.Usage) bool {
	return u.InputTokens != 0 ||
		u.OutputTokens != 0 ||
		u.TotalTokens != 0 ||
		u.ReasoningTokens != nil ||
		u.ReasoningTokensEstimated != nil ||
		u.CacheReadTokens != nil ||
		u.CacheWriteTokens != nil ||
		u.CacheWrite1hTokens != nil
}

// formatContentKinds renders content kinds for an error message.
func formatContentKinds(kinds []llm.ContentKind) string {
	strs := make([]string, len(kinds))
	for i, k := range kinds {
		strs[i] = string(k)
	}
	return strings.Join(strs, ", ")
}

// modelSwitchEnumerationTimeout mirrors launchcheck's live model enumeration
// budget (cmd/evener/internal/launchcheck/launchcheck.go's validateLaunchCheckModel)
// for the analogous membership check SetModel performs.
const modelSwitchEnumerationTimeout = 8 * time.Second

// resolveModelSwitchTarget lists the target instance ONCE and reuses the
// listing for both metadata fill (WithResolved) and membership validation
// (validateModelSwitchMembership), rather than issuing two independent listing
// calls to the same instance for the same switch. A second call would double
// the network latency/timeout budget per switch and open a TOCTOU window where
// the provider's model list could change between the metadata-fill call and
// the membership-check call, letting the two disagree about availability.
// The instance and listing the enumeration produced are returned alongside the
// resolved profile so a queueing caller (Session.SetModel's queue path) can
// carry them to the switch's later application instead of enumerating again.
// sessionID attributes the canonical API-log attempt this listing produces
// (llm.WithAPILogContext), matching resolveLiveModelProfileWithEnumerationTimeout's
// pre-session counterpart — every caller here (SetModel, subagent model
// selection) runs on an already-existing session, so sessionID is always that
// session's own id.
func resolveModelSwitchTarget(client *llm.Client, profile *provider.Profile, sessionID string, timeout llm.AdapterTimeout, primedInstance string, primed *llm.ModelListing) (resolved *provider.Profile, listedInstance string, listing *llm.ModelListing, err error) {
	return resolveModelSwitchTargetContext(context.Background(), client, profile, sessionID, timeout, primedInstance, primed)
}

func resolveModelSwitchTargetContext(parentCtx context.Context, client *llm.Client, profile *provider.Profile, sessionID string, timeout llm.AdapterTimeout, primedInstance string, primed *llm.ModelListing) (resolved *provider.Profile, listedInstance string, listing *llm.ModelListing, err error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if err := validateVertexInteractionsModel(client, profile); err != nil {
		return profile, "", nil, err
	}
	if primed != nil && primedInstance == profile.ID() {
		// SetModel already listed this instance before it took the session
		// lock. Reuse that listing: a second fetch could return empty and clear
		// the rows the resolve just applied, and it would cost another full
		// enumeration budget.
		if res, err := client.Resolve(profile.ID() + "/" + profile.Model()); err == nil {
			profile = profile.WithResolved(res)
		}
		if err := validateVertexInteractionsModel(client, profile); err != nil {
			return profile, primedInstance, primed, err
		}
		if err := validateModelSwitchMembership(client, profile, *primed); err != nil {
			return profile, primedInstance, primed, err
		}
		return profile, primedInstance, primed, nil
	}
	ctx, cancel := context.WithTimeout(parentCtx, modelSwitchEnumerationTimeout)
	defer cancel()
	ctx = llm.WithModelListingTimeout(ctx, timeout)
	if sessionID != "" {
		ctx = llm.WithAPILogContext(ctx, sessionID)
	}
	filled, enumeration := fillLiveModelMetadata(ctx, client, profile)
	if enumeration.err != nil {
		if parentCtx.Err() != nil {
			return filled, "", nil, parentCtx.Err()
		}
		if err := validateVertexInteractionsModel(client, filled); err != nil {
			return filled, "", nil, err
		}
		// Fail open unconditionally: an instance that cannot be listed at all
		// and any listing failure (timeout, auth error, etc.) both accept the
		// switch, with no live metadata to fill and no listing to carry.
		return filled, "", nil, nil
	}
	if err := validateModelSwitchMembership(client, filled, enumeration.listing); err != nil {
		return filled, "", nil, err
	}
	return filled, profile.ID(), &enumeration.listing, nil
}

// validateModelSwitchMembership is the switch-time membership policy. The
// client settles servability first: a reference the registry refuses outright
// (spec §7.3 — an id off the Codex allowlist is the only such case) reports
// the resolver's own error. Everything else is checked against the listing the
// caller already fetched (resolveModelSwitchTarget): a usable listing must
// carry the model, and an account-owned roster that answered with no usable
// row is proof the target is unavailable. A failed fetch or a static fallback
// is not evidence of absence. The listing's rows are already filtered by the §5
// visibility rule, so no second visibility pass runs here;
// fail-open-on-listing-error is handled by the caller, before this is called.
func validateModelSwitchMembership(client *llm.Client, profile *provider.Profile, listing llm.ModelListing) error {
	if err := validateVertexInteractionsModel(client, profile); err != nil {
		return err
	}
	if client == nil || profile == nil {
		return nil
	}
	if !client.CanServe(profile.ID(), profile.Model()) {
		_, err := client.Resolve(profile.ID() + "/" + profile.Model())
		return client.CodexRosterRefusal(profile.ID(), profile.Model(), err)
	}
	if client.ListingProvesUnavailable(profile.ID(), listing) {
		return modelSwitchNotAvailableError(client, profile, listing)
	}
	if !listing.Usable {
		return nil // static fallback: every servable id is accepted (spec §7.3, §8.1)
	}
	if _, ok := liveModelFor(listing.Models, profile.Model()); ok {
		return nil
	}
	return modelSwitchNotAvailableError(client, profile, listing)
}

// modelSwitchNotAvailableError reports a target the instance's listing does
// not serve, naming any other configured instance whose catalog serves it.
func modelSwitchNotAvailableError(client *llm.Client, profile *provider.Profile, listing llm.ModelListing) error {
	return &llm.ModelNotAvailableError{
		Instance:     profile.ID(),
		Model:        profile.Model(),
		Available:    cappedModelIDs(listing.Models),
		Alternatives: client.AlternativeInstancesForModel(profile.Model(), profile.ID()),
	}
}

func validateVertexInteractionsResolved(res registry.Resolved, model, instance string) error {
	if res.Transport.Preset == registry.PresetVertexGemini && !registry.VertexSupportsGeminiModel(res.WireID) {
		return fmt.Errorf("model %q on %s is not supported by Vertex AI Interactions API (use a Gemini 3.1+/4 model such as gemini-3.8-flash)", model, instance)
	}
	return nil
}

func validateVertexInteractionsModel(client *llm.Client, profile *provider.Profile) error {
	if profile == nil || client.ServesOverride(profile.ID()) {
		return nil
	}
	cause := validateVertexInteractionsResolved(profile.Resolved(), profile.Model(), profile.ID())
	if cause == nil {
		return nil
	}
	return &llm.ModelNotAvailableError{
		Instance:     profile.ID(),
		Model:        profile.Model(),
		Alternatives: client.AlternativeInstancesForModel(profile.Model(), profile.ID()),
		Cause:        cause,
	}
}

// googleMigrationTargetError returns an error only when a persisted target
// names retired google-vertex-express (without a custom instance in reg) or a
// Vertex AI Gemini model unsupported by /interactions. Temporarily disabled
// models and missing credentials are NOT pruned here so user choices survive in
// meta.json until re-enabled.
func googleMigrationTargetError(client *llm.Client, reg *registry.Registry, targetProvider, targetModel string) error {
	if client.ServesOverride(targetProvider) {
		return nil
	}
	var cause error
	if strings.EqualFold(targetProvider, "google-vertex-express") && (reg == nil || !reg.HasInstance("google-vertex-express")) {
		cause = fmt.Errorf("provider %q is retired", targetProvider)
	} else if reg != nil {
		if res, err := reg.ResolveInstanceModelFacts(targetProvider, targetModel); err == nil {
			cause = validateVertexInteractionsResolved(res, targetModel, targetProvider)
		}
	}
	if cause == nil {
		return nil
	}
	return &llm.ModelNotAvailableError{
		Instance:     targetProvider,
		Model:        targetModel,
		Alternatives: client.AlternativeInstancesForModel(targetModel, targetProvider),
		Cause:        cause,
	}
}

// googleMigrationCheapModelError checks a persisted SessionMeta.CheapModel
// candidate only for retired google-vertex-express or unsupported Vertex
// Gemini models, keeping temporarily disabled or uncredentialed choices intact.
func (s *Session) googleMigrationCheapModelError(candidate *provider.Profile) error {
	if candidate == nil {
		return nil
	}
	cheapProv, cheapModel := candidate.CheapModelRef()
	reg := candidate.Registry()
	if reg == nil && s.client != nil {
		reg = s.client.Registry()
	}
	if err := googleMigrationTargetError(s.client, reg, cheapProv, cheapModel); err != nil {
		return err
	}
	if reg == nil && cheapProv == candidate.ID() {
		return validateVertexInteractionsModel(s.client, candidate.WithModel(cheapModel))
	}
	return nil
}

// googleMigrationFallbackError checks a persisted ModelFallbacks entry only for
// retired google-vertex-express or unsupported Vertex Gemini models.
func (s *Session) googleMigrationFallbackError(fbModel string) error {
	var reg *registry.Registry
	if s.profile != nil {
		reg = s.profile.Registry()
	}
	if reg == nil && s.client != nil {
		reg = s.client.Registry()
	}
	fbProv, fbMod := "", fbModel
	parts := strings.SplitN(fbModel, "/", 2)
	if s.profile != nil {
		if len(parts) == 2 && s.profile.CrossProviderRef(fbModel) {
			fbProv, fbMod = parts[0], parts[1]
		} else {
			fbProv = s.profile.ID()
			if len(parts) == 2 && strings.EqualFold(parts[0], fbProv) {
				fbMod = parts[1]
			}
		}
	} else if len(parts) == 2 {
		fbProv, fbMod = parts[0], parts[1]
	}
	if err := googleMigrationTargetError(s.client, reg, fbProv, fbMod); err != nil {
		return err
	}
	if reg == nil && s.profile != nil && fbProv == s.profile.ID() {
		return validateVertexInteractionsModel(s.client, s.profile.WithModel(fbModel))
	}
	return nil
}

// maxModelAlternatives caps how many live-list alternatives a not-a-member
// error names, so a large instance catalog doesn't blow up the message.
const maxModelAlternatives = 20

// cappedModelIDs renders the sorted, deduplicated model IDs from a listing,
// capped at maxModelAlternatives with a "+N more" entry when there are more.
func cappedModelIDs(models []registry.Resolved) []string {
	seen := make(map[string]bool, len(models))
	var ids []string
	for _, row := range models {
		if seen[row.ModelID] {
			continue
		}
		seen[row.ModelID] = true
		ids = append(ids, row.ModelID)
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > maxModelAlternatives {
		extra := len(ids) - maxModelAlternatives
		return append(ids[:maxModelAlternatives:maxModelAlternatives], fmt.Sprintf("+%d more", extra))
	}
	return ids
}

const liveModelMetadataTimeout = 2 * time.Second

type liveModelEnumeration struct {
	listing llm.ModelListing
	err     error
}

// StartupModelListing is the live listing a launcher already fetched for the
// session's model instance. NewSession and restore reuse it instead of asking
// the provider a second time: a transient empty second response would clear
// the live rows the initial resolve applied and reject a model the provider
// serves. Runtime-only; never persisted.
type StartupModelListing struct {
	Instance string
	Listing  llm.ModelListing
}

// resolveLiveModelProfileWithEnumerationTimeout lists the profile's instance
// under a fixed timeout. sessionID attributes the canonical API-log attempt
// this listing produces (llm.WithAPILogContext) when the caller already has
// one in scope — a restore's meta.ID, or a durable delegate's
// controller-reserved cfg.spawn.sessionID; pass "" when no session id exists
// yet (a brand-new root session), which leaves the attempt in the shared
// unattributed bucket exactly as before.
func resolveLiveModelProfileWithEnumerationTimeout(client *llm.Client, profile *provider.Profile, sessionID string, timeout llm.AdapterTimeout) (*provider.Profile, liveModelEnumeration) {
	ctx, cancel := context.WithTimeout(context.Background(), liveModelMetadataTimeout)
	defer cancel()
	ctx = llm.WithModelListingTimeout(ctx, timeout)
	if sessionID != "" {
		ctx = llm.WithAPILogContext(ctx, sessionID)
	}
	return fillLiveModelMetadata(ctx, client, profile)
}

// fillLiveModelMetadata is the shared fetch-and-fill core behind
// resolveLiveModelProfileValidated and
// resolveModelSwitchTarget: it lists the profile's instance ONCE, applying a
// live listing to the registry, then overlays the freshly resolved record onto
// the profile. It returns the listing so a caller can additionally run a
// membership check against the same listing or preserve the failure in a
// startup snapshot without a second listing call (avoiding both the extra
// network latency and a TOCTOU window where the provider's list could change
// between two calls). The profile is returned unchanged on nil inputs or any
// listing error; callers choose their own fail-open policy.
func fillLiveModelMetadata(ctx context.Context, client *llm.Client, profile *provider.Profile) (*provider.Profile, liveModelEnumeration) {
	if client == nil || profile == nil {
		return profile, liveModelEnumeration{err: errors.New("live model metadata inputs are nil")}
	}
	listing, err := client.Models(ctx, profile.ID())
	if err != nil {
		return profile, liveModelEnumeration{err: err}
	}
	if res, err := client.Resolve(profile.ID() + "/" + profile.Model()); err == nil {
		profile = profile.WithResolved(res)
	}
	return profile, liveModelEnumeration{listing: listing}
}

// resolveLiveModelProfileValidated is NewSession's live-model seam: it fills
// live model metadata (fillLiveModelMetadata, 2s budget) and, only when
// enumeration succeeded, runs validateModelSwitchMembership against the same
// listing — the same membership policy SetModel and delegate dispatch
// apply, so a session can no longer launch with a model the provider's live
// list definitively doesn't carry. Fails open (nil error, profile unchanged
// modulo any metadata fill) on any enumeration failure, matching NewSession's
// prior unvalidated behavior in that case. sessionID is forwarded to
// resolveLiveModelProfileWithEnumerationTimeout for API-log attribution; see
// its doc comment.
func resolveLiveModelProfileValidated(client *llm.Client, profile *provider.Profile, sessionID string, timeout llm.AdapterTimeout) (*provider.Profile, liveModelEnumeration, error) {
	if err := validateVertexInteractionsModel(client, profile); err != nil {
		return profile, liveModelEnumeration{}, err
	}
	filled, enumeration := resolveLiveModelProfileWithEnumerationTimeout(client, profile, sessionID, timeout)
	if err := validateVertexInteractionsModel(client, filled); err != nil {
		return filled, enumeration, err
	}
	if enumeration.err == nil {
		if err := validateModelSwitchMembership(client, filled, enumeration.listing); err != nil {
			return filled, enumeration, err
		}
	}
	return filled, enumeration, nil
}

// resolveStartupModelProfile is NewSession's and restore's seam: when the
// launcher already listed this instance, reuse that listing for the metadata
// fill and the membership check instead of fetching again.
func resolveStartupModelProfile(client *llm.Client, profile *provider.Profile, sessionID string, timeout llm.AdapterTimeout, primed *StartupModelListing) (*provider.Profile, liveModelEnumeration, error) {
	if err := validateVertexInteractionsModel(client, profile); err != nil {
		return profile, liveModelEnumeration{}, err
	}
	if primed == nil || primed.Instance != profile.ID() || !primed.Listing.Usable {
		return resolveLiveModelProfileValidated(client, profile, sessionID, timeout)
	}
	if res, err := client.Resolve(profile.ID() + "/" + profile.Model()); err == nil {
		profile = profile.WithResolved(res)
	}
	if err := validateVertexInteractionsModel(client, profile); err != nil {
		return profile, liveModelEnumeration{listing: primed.Listing}, err
	}
	enumeration := liveModelEnumeration{listing: primed.Listing}
	if err := validateModelSwitchMembership(client, profile, primed.Listing); err != nil {
		return profile, enumeration, err
	}
	return profile, enumeration, nil
}

// resolveStartupModelProfileWithReuse is the restore path's fail-open form:
// it reuses a launcher listing when one is present and otherwise fetches,
// without adding a membership rejection restore did not already make.
func resolveStartupModelProfileWithReuse(client *llm.Client, profile *provider.Profile, sessionID string, timeout llm.AdapterTimeout, primed *StartupModelListing) (*provider.Profile, liveModelEnumeration) {
	if primed == nil || primed.Instance != profile.ID() || !primed.Listing.Usable {
		return resolveLiveModelProfileWithEnumerationTimeout(client, profile, sessionID, timeout)
	}
	if res, err := client.Resolve(profile.ID() + "/" + profile.Model()); err == nil {
		profile = profile.WithResolved(res)
	}
	return profile, liveModelEnumeration{listing: primed.Listing}
}

// liveModelFor finds model among the listed rows: exact id first, then the
// same id with surrounding whitespace trimmed, then a case-insensitive match.
func liveModelFor(models []registry.Resolved, model string) (registry.Resolved, bool) {
	trimmedModel := strings.TrimSpace(model)
	if trimmedModel == "" {
		return registry.Resolved{}, false
	}
	for _, row := range models {
		if row.ModelID == model {
			return row, true
		}
	}
	for _, row := range models {
		if strings.TrimSpace(row.ModelID) == trimmedModel {
			return row, true
		}
	}
	for _, row := range models {
		if strings.EqualFold(strings.TrimSpace(row.ModelID), trimmedModel) {
			return row, true
		}
	}
	return registry.Resolved{}, false
}
