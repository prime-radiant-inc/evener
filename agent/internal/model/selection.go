package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// SwitchTarget is a switch's requested model together with the instance
// the caller named, if any. The two halves are kept apart because a model id
// may itself contain slashes: OpenRouter serves "anthropic/claude-opus-5" as
// one of its own model ids, so the first segment of a joined ref does not say
// which half was the instance. An empty provider means the caller named only a
// ref and the current instance decides (SetModel's historic reading).
type SwitchTarget struct {
	// Provider is the instance the caller named, or empty when the caller
	// named only a ref and the current instance decides.
	Provider string
	// Model is the requested model id or instance/model reference.
	Model string
}

// Ref renders the target as the instance/model reference the resolver and the
// live-listing calls take.
func (t SwitchTarget) Ref() string {
	if t.Provider == "" {
		return t.Model
	}
	return t.Provider + "/" + t.Model
}

// Explicit reports whether the caller named the instance, in which case it
// decides the target outright rather than the current profile.
func (t SwitchTarget) Explicit() bool { return t.Provider != "" }

// CrossProviderFrom reports whether the target moves the session off base's
// instance. An explicitly named instance decides it: the current instance may
// serve the same model id under a namespaced name, and that must not keep it.
func (t SwitchTarget) CrossProviderFrom(base *provider.Profile) bool {
	if t.Explicit() {
		return !strings.EqualFold(t.Provider, base.ID())
	}
	return base.CrossProviderRef(t.Model)
}

// ResolvePluginAgentRef passes known instance prefixes to the session
// resolver. For other IDs, prefer the current instance and then the first
// ranked match. An unknown ID without a match is unavailable.
func ResolvePluginAgentRef(r *registry.Registry, base *provider.Profile, requested string) (ref, reason string) {
	requested = strings.TrimSpace(requested)
	if inst, _, ok := strings.Cut(requested, "/"); ok {
		if _, known := r.Instance(inst); known {
			return requested, ""
		}
	}
	if r.ServesModel(base.ID(), requested) {
		return requested, ""
	}
	refs := r.FindModel(requested)
	for _, candidate := range refs {
		if candidate.Instance == base.ID() {
			return requested, ""
		}
	}
	if len(refs) > 0 {
		return refs[0].String(), ""
	}
	return "", "unavailable"
}

// Selection owns the ordering and acceptance of model picks: the issue
// counter, the choices queued for the turn boundary, the pick whose boundary
// application is validating, and the acceptance watermark that decides
// supersession. It carries no lock of its own: the caller's session lock
// guards every field, and each method requires the caller to hold it. Keeping
// these decisions together keeps an out-of-order validation from superseding
// an earlier valid choice.
type Selection struct {
	// pending holds the model switches requested while an input was in
	// flight (SetModel's queue path), together with the live listing each
	// pick-time preflight fetched, so the boundary application reuses it
	// instead of enumerating again. Insertion order means nothing: the applier
	// takes the newest entry by issue (popNewest), and the processing boundary
	// applies it (applyPendingModelSwitch) so the next turn runs on the newest
	// one that survives its own deferred validation. An empty slice queues
	// nothing.
	pending []PendingSwitch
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
	// replaces the advertised pair itself. AdvertisedProfile keeps naming it
	// through that window so a synchronous read racing the boundary cannot
	// regress to the pre-pick model after the acceptance was published - but
	// only while the committed watermark (accepted) has not passed it: a newer
	// pick that commits while this one validates owns the advertised pair
	// instead, so the validating pick must not shadow it.
	validating *PendingSwitch
}

// Issue stamps and returns the next model-pick issue. The caller holds the
// session lock.
func (m *Selection) Issue() uint64 {
	m.issued++
	return m.issued
}

// Superseded reports whether a newer pick has committed since seq was issued.
// A zero seq fences nothing (the immediate test seam). The caller holds the
// session lock.
func (m *Selection) Superseded(seq uint64) bool {
	return seq != 0 && m.accepted > seq
}

// NewerThanAccepted reports whether seq is still eligible to be stored for a
// boundary: a committed pick at or after it already owns the outcome. The
// caller holds the session lock.
func (m *Selection) NewerThanAccepted(seq uint64) bool {
	return seq > m.accepted
}

// RecordAccepted records that seq committed a profile swap, advancing the
// acceptance watermark only when it is newer. The caller holds the session
// lock.
func (m *Selection) RecordAccepted(seq uint64) {
	if seq > m.accepted {
		m.accepted = seq
	}
}

// Enqueue records a switch for the boundary applier. Order is decided at the
// pop by issue, not by insertion: an older pick can reach this point after a
// newer one queued (a slow preflight), and it must not become the newest
// choice merely by arriving last. The caller holds the session lock.
func (m *Selection) Enqueue(entry PendingSwitch) {
	m.pending = append(m.pending, entry)
}

// HasAnyQueued reports whether any queued entry remains, including one a newer
// committed pick may have superseded. The caller holds the session lock.
func (m *Selection) HasAnyQueued() bool {
	return len(m.pending) > 0
}

// popNewest removes and returns the newest queued switch, the one whose choice
// the next turn should run on. Entries strictly older than the newest
// committed pick are dropped: that newer pick already owns the outcome, so an
// older one must not apply over it. The caller holds the session lock.
func (m *Selection) popNewest() (PendingSwitch, bool) {
	live := m.pending[:0]
	for _, entry := range m.pending {
		// Strictly older than the newest committed pick, so that pick owns the
		// outcome and this one must not apply over it.
		if entry.Seq < m.accepted {
			continue
		}
		live = append(live, entry)
	}
	m.pending = live
	newest := m.newestIndex()
	if newest < 0 {
		m.pending = nil
		return PendingSwitch{}, false
	}
	entry := m.pending[newest]
	m.pending = append(m.pending[:newest], m.pending[newest+1:]...)
	return entry, true
}

// Newest returns the queued pick that owns the session's next turn: newest by
// issue, skipping the picks a committed newer one superseded. The caller holds
// the session lock.
func (m *Selection) Newest() (PendingSwitch, bool) {
	newest := m.newestIndex()
	if newest < 0 {
		return PendingSwitch{}, false
	}
	return m.pending[newest], true
}

// newestIndex is the one selection rule for which pending pick owns the
// session's next turn: newest by issue, skipping the picks a committed newer
// one superseded. popNewest applies it after pruning superseded entries;
// Newest and AdvertisedProfile apply it without touching the queue. The caller
// holds the session lock.
func (m *Selection) newestIndex() int {
	newest := -1
	for i, entry := range m.pending {
		if entry.Seq < m.accepted {
			continue
		}
		if newest < 0 || entry.Seq > m.pending[newest].Seq {
			newest = i
		}
	}
	return newest
}

// TakeForValidation pops the newest queued pick and holds it as the validating
// choice in the same lock hold. The popped pick is accepted but in neither the
// queue nor the profile for the whole application, so the thread/model/set
// hook's synchronous refresh samples it concurrently; a sample landing between
// two separate holds would find the pick in neither place and regress
// thread/read to the pre-pick model after the acceptance was published. The
// caller holds the session lock.
func (m *Selection) TakeForValidation() (PendingSwitch, bool) {
	entry, ok := m.popNewest()
	if ok {
		m.validating = &entry
	}
	return entry, ok
}

// SettleValidation retires the validating pick's hold on the advertised pair.
// The caller has settled that application, and its outcome - the committed
// profile, a re-queued entry, or the retraction announcement - now owns the
// advertised pair on its own. A close that cut a committed application short
// leaves the pick still owed, so it goes back on the queue. The caller holds
// the session lock.
func (m *Selection) SettleValidation(committed, closing bool) {
	if pick := m.validating; committed && pick != nil && closing && pick.Seq > m.accepted {
		// The close cut the application short, so the pick is still owed.
		m.pending = append(m.pending, *pick)
	}
	m.validating = nil
}

// AdvertisedProfile returns the profile a client should be shown right now:
// the newest queued pick, else the validating pick while no committed pick has
// superseded it, else nil for the committed session profile. The caller holds
// the session lock.
func (m *Selection) AdvertisedProfile() *provider.Profile {
	if newest, ok := m.Newest(); ok {
		return newest.Profile
	}
	if m.validating != nil && m.validating.Seq > m.accepted {
		return m.validating.Profile
	}
	return nil
}

// SavedPick is the accepted pick the session metadata names in place of the
// running profile, or nil when none waits. It is the newest one that no
// committed pick superseded and that the history so far can move to: a restore
// runs on the saved model without the boundary's history check. The caller
// holds the session lock.
func (m *Selection) SavedPick(history []schema.Turn) *PendingSwitch {
	picks := slices.Clone(m.pending)
	if m.validating != nil {
		picks = append(picks, *m.validating)
	}
	var newest *PendingSwitch
	for i := range picks {
		pick := &picks[i]
		if pick.Seq <= m.accepted || (newest != nil && pick.Seq < newest.Seq) ||
			len(UnrepresentableHistoryKinds(history, pick.Profile.Protocol())) > 0 {
			continue
		}
		newest = pick
	}
	return newest
}

// PendingSwitch is a switch picked mid-input, waiting for the turn boundary.
// The primed instance and listing are the ones the pick-time preflight
// fetched; the boundary's applyModelSwitch reuses them so a queued switch
// costs one live enumeration, not two. Seq is the pick generation SetModel
// stamped, which fences the boundary application against superseding picks.
type PendingSwitch struct {
	// Target is the requested model and instance the pick named.
	Target SwitchTarget
	// PrimedInstance and PrimedListing are the target instance and live
	// listing the pick-time preflight fetched, reused at the boundary.
	PrimedInstance string
	PrimedListing  *llm.ModelListing
	// Seq is the pick generation SetModel stamped.
	Seq uint64
	// Profile is the enriched profile the pick resolved to, the same one the
	// at-rest path commits, and the one source of the pick's identity: the
	// pair a client is shown while the pick waits for its boundary
	// (ReportedModelRef) and the profile a commit publication that lands after
	// this pick's acceptance re-announces from, so the visible selection moves
	// back to the queue's newest choice instead of resting on the
	// just-committed model until the pick's own boundary.
	Profile *provider.Profile
	// Fallbacks are the session's model fallbacks that stay valid under
	// Profile. The metadata names them beside the pick, because a restore
	// refuses a saved fallback its model cannot use.
	Fallbacks []string
}

// ResolveSwitchProfile resolves target to the profile it lands on. A target
// whose instance the caller named resolves on that instance, so a model the
// current instance also serves under a namespaced id keeps neither the model
// nor the instance: the reader picked the direct row. A target that names only
// a ref keeps the historic classification (CrossProviderRef, then WithModel).
func ResolveSwitchProfile(base *provider.Profile, target SwitchTarget, resolve func(string) (*provider.Profile, error), client *llm.Client) (*provider.Profile, bool, error) {
	if target.CrossProviderFrom(base) {
		var resolved *provider.Profile
		if resolve != nil {
			var err error
			resolved, err = resolve(target.Ref())
			if err != nil {
				// The ref may qualify its instance instead of passing it
				// separately, so the refusal names alternatives for whichever
				// instance the resolver was asked about.
				ref := registry.ParseRef(target.Ref())
				instance := ref.Instance
				if instance == "" {
					instance = client.DefaultProvider()
				}
				err = client.CodexRosterRefusal(instance, ref.Model, err)
				return nil, false, err
			}
		}
		if resolved != nil {
			if cheapModelRef := base.CheapModelRefString(); cheapModelRef != "" {
				resolved = provider.WithCheapModel(resolved, cheapModelRef)
			}
			return resolved, true, nil
		}
		if target.Explicit() {
			return nil, false, fmt.Errorf("provider %q is not configured", target.Provider)
		}
	}
	return base.WithModel(target.Ref()), false, nil
}

// PrimeCodexRoster fetches the target instance's live listing when a named
// model is a Codex id the bundled roster does not carry. Callers run this
// outside the session lock, passing their snapshotted base profile; a failure
// leaves the resolve to report its authoritative error.
func PrimeCodexRoster(client *llm.Client, base *provider.Profile, sessionID, ref string) (string, *llm.ModelListing) {
	ref = strings.TrimSpace(ref)
	instance, modelName, ok := strings.Cut(ref, "/")
	if !ok || instance == "" || client == nil {
		return "", nil
	}
	if base != nil && strings.EqualFold(instance, base.ID()) {
		return "", nil
	}
	r := client.Registry()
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
	if _, err := r.ResolveInstanceModelFacts(instance, modelName); err == nil || !errors.Is(err, registry.ErrCodexModelNotListed) {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), llm.LiveModelListTimeout)
	defer cancel()
	if sessionID != "" {
		ctx = llm.WithAPILogContext(ctx, sessionID)
	}
	listing, err := client.Models(ctx, instance)
	if err != nil || !listing.Usable {
		return "", nil
	}
	return instance, &listing
}

// SwitchMarkerParams collects the inputs to BuildSwitchMarkerText so the call
// site names each field rather than relying on positional order.
type SwitchMarkerParams struct {
	OldProfile                *provider.Profile
	NextProfile               *provider.Profile
	ContextWarning            bool
	ContextWarningPct         int
	ContextUsedTokens         int
	CompactionThresholdTokens int
	// ContextWindowAssumed and AssumedWindowTokens describe the window the
	// warning percentage is measured against when it is the unknown-window
	// assumption, not a size anything vouches for.
	ContextWindowAssumed bool
	AssumedWindowTokens  int
	DroppedFallbacks     []string
	// OrphanedToolResultMedia counts tool-result media payloads already in the
	// transcript that the new target cannot see. Request assembly drops their
	// bytes (#4217); the marker makes that drop visible instead of silent. The
	// same count covers images and documents once a protocol carries one.
	OrphanedToolResultMedia int
}

// BuildSwitchMarkerText renders the persisted model-switch marker text:
// "Switched model: <old provider/model> → <new provider/model>", with warning
// lines appended when estimated context usage exceeds the new profile's
// compaction threshold, the switch dropped now-invalid model fallbacks, or
// tool-result media became unreadable by the new target.
func BuildSwitchMarkerText(p SwitchMarkerParams) string {
	lines := []string{fmt.Sprintf("Switched model: %s/%s → %s/%s", p.OldProfile.ID(), p.OldProfile.Model(), p.NextProfile.ID(), p.NextProfile.Model())}
	if p.ContextWarning {
		if p.CompactionThresholdTokens > 0 {
			lines = append(lines, fmt.Sprintf("Warning: context usage (~%d tokens) is over %s/%s's compaction threshold (%d tokens).", p.ContextUsedTokens, p.NextProfile.ID(), p.NextProfile.Model(), p.CompactionThresholdTokens))
		} else if p.ContextWindowAssumed {
			lines = append(lines, fmt.Sprintf("Warning: context usage is at ~%d%% of %s's assumed context window (~%d tokens), over the compaction threshold.", p.ContextWarningPct, p.NextProfile.ID(), p.AssumedWindowTokens))
		} else {
			lines = append(lines, fmt.Sprintf("Warning: context usage is at ~%d%% of %s's context window, over the compaction threshold.", p.ContextWarningPct, p.NextProfile.ID()))
		}
	}
	if len(p.DroppedFallbacks) > 0 {
		lines = append(lines, fmt.Sprintf("Warning: dropped model fallbacks no longer valid for %s: %s", p.NextProfile.ID(), strings.Join(p.DroppedFallbacks, ", ")))
	}
	if p.OrphanedToolResultMedia > 0 {
		lines = append(lines, fmt.Sprintf("Warning: %s read earlier in this session cannot be seen by %s; they stay in the transcript but are omitted from requests.", sysmsg.PluralizedUnit(p.OrphanedToolResultMedia, "tool-result media item"), p.NextProfile.ID()))
	}
	return strings.Join(lines, "\n")
}
