package agent

import (
	"slices"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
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
