// Package delivery owns the delegate attention coverage accounting the live
// Session consults while its requests present attention rows to the model.
package delivery

import (
	"maps"
	"slices"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
)

// DelegateAttentionID names the attention row a delegate delivery carries.
func DelegateAttentionID(deliveryID string) string { return "delegate:" + deliveryID }

// AttentionCoverage owns what a turn's model requests presented: the
// candidate coverage each built request stages, the coverage credited when
// the request that actually answered settles, the accepted trigger's latch,
// the rows presented but not yet durably resolved, and the attention turns a
// mid-turn compaction suppressed because a settled request had presented
// them. The zero value is a turn that has covered nothing.
//
// Staging is candidacy, not credit: a failed attempt's candidates never
// outlive the request that staged them, and nothing but a settled request
// credits coverage or joins a cause to the turn. Session serializes every
// call with attentionMu; the owner takes no lock and never calls back.
type AttentionCoverage struct {
	// active marks that the session is inside a turn's model round loop, so
	// mid-turn compactions suppress presented turns while idle between-turn
	// compactions keep still-pending turns intact.
	active bool
	// covered is the running turn's coverage set: every attention item a
	// settled request of this turn presented. Reset at each turn start.
	covered map[string]struct{}
	// folded holds pending attention turns a mid-turn compaction suppressed
	// because covered already names them. Any still unresolved when the turn
	// exits is restored into history so the retry wake still sees them.
	// Reset with covered at turn start.
	folded []FoldedCoveredAttentionTurn
	// staged is the latest built request's candidate coverage: the attention
	// IDs among the turns it presents. Every request build replaces it.
	staged map[string]struct{}
	// stagedInline names the delegate results the latest request presented
	// inline, keyed by attention ID: a reply that carried a held result
	// spends its delivery without an attention turn, so the delivery commits
	// on the presented turns are the only record of what it showed.
	stagedInline map[string]struct{}
	// stagedDeltaInline is the subset of stagedInline whose tool-results turn
	// the planned responses-continuation delta carries. A delta presents only
	// turns after its anchor, so an inline result staged from an earlier
	// turn was not presented by that call.
	stagedDeltaInline map[string]struct{}
	// causesMerged names the attention items whose causes already joined the
	// running turn's lineage: an item's cause joins at the first settled
	// request that presents it. Reset at each turn start.
	causesMerged map[string]struct{}
	// acceptedID is the trigger of an accepted attention generation that no
	// settled request has presented yet. The row stays in delegatestore until
	// it is presented and consumed, so the latch only records which row the
	// generation carries.
	acceptedID string
	// acceptedCause is acceptedID's cause, kept for the request that presents
	// it: the controller's copy may be dropped at accept time.
	acceptedCause *provenance.Causal
	// awaitingResolution names the rows a settled request presented whose
	// journal resolution append failed. The model already read them, so no
	// later drive may present them until the paced retry resolves them.
	awaitingResolution map[string]struct{}
}

// AttentionCredit is what a settled request's promotion leaves the session to
// publish once it has released attentionMu: the accepted trigger's cause, the
// items whose causes join the running turn's lineage for the first time, and
// the inline deliveries that presentation spent, whose causes leave the
// controller's registry because nothing else will resolve them.
type AttentionCredit struct {
	// AcceptedCause is the accepted trigger's latched cause, set only by the
	// settled request that presented the trigger.
	AcceptedCause *provenance.Causal
	// Fresh lists the attention items whose causes join the running turn's
	// lineage for the first time.
	Fresh []string
	// Spent lists the inline deliveries whose presentation consumed them, so
	// the caller drops their causes from the controller's registry.
	Spent []string
}

// BeginRounds marks the start of a turn's model round loop.
func (c *AttentionCoverage) BeginRounds() { c.active = true }

// EndRounds marks the end of a turn's model round loop.
func (c *AttentionCoverage) EndRounds() { c.active = false }

// Reset clears every per-turn mark. It runs for every turn, so a turn that
// covers nothing never inherits an earlier turn's coverage.
func (c *AttentionCoverage) Reset() {
	c.covered = nil
	c.staged = nil
	c.stagedInline = nil
	c.stagedDeltaInline = nil
	c.causesMerged = nil
	c.folded = nil
}

// Covers reports whether a settled request of the running turn presented id.
func (c *AttentionCoverage) Covers(id string) bool {
	_, covered := c.covered[id]
	return covered
}

// HasCoverage reports whether any settled request of the running turn
// presented attention.
func (c *AttentionCoverage) HasCoverage() bool { return len(c.covered) != 0 }

// HasPresented reports whether the turn now running its model rounds already
// presented id in a settled request, so a drain may hand the row off to the
// turn's exit instead of treating it as outstanding work.
func (c *AttentionCoverage) HasPresented(id string) bool {
	return c.active && c.Covers(id)
}

// Uncovered drops from ids, in order, every row a settled request presented:
// restoring such a turn would re-inject a report the model already read.
func (c *AttentionCoverage) Uncovered(ids []string) []string {
	uncovered := make([]string, 0, len(ids))
	for _, id := range ids {
		if !c.Covers(id) {
			uncovered = append(uncovered, id)
		}
	}
	return uncovered
}

// CoveredAmong keeps from ids, in order, the rows a settled request presented.
func (c *AttentionCoverage) CoveredAmong(ids []string) []string {
	var covered []string
	for _, id := range ids {
		if c.Covers(id) {
			covered = append(covered, id)
		}
	}
	return covered
}

// CoveredIDs lists every attention item a settled request presented, in no
// particular order.
func (c *AttentionCoverage) CoveredIDs() []string {
	return slices.Collect(maps.Keys(c.covered))
}

// Stage records one built request's candidate coverage: the attention IDs
// among presentedTurns, the exact history the request projects, and the
// inline delivery commits its turns carry. deltaInline is the delivery ids the
// request carries when it is a planned responses-continuation delta
// (DeltaInlineDeliveryIDs), nil for a full-history request; an inline delivery
// whose turn the delta does not carry was not presented by that call. Every
// build replaces the candidates, so a failed attempt leaves nothing behind
// for the retry.
func (c *AttentionCoverage) Stage(presentedTurns []schema.Turn, deltaInline map[string]struct{}) {
	var staged, inline, inlineInDelta map[string]struct{}
	for _, turn := range presentedTurns {
		if turn.AttentionID != "" {
			if staged == nil {
				staged = make(map[string]struct{})
			}
			staged[turn.AttentionID] = struct{}{}
		}
		for _, commit := range turn.DelegateDeliveryCommits {
			if commit.DeliveryID == "" {
				continue
			}
			if inline == nil {
				inline = make(map[string]struct{})
			}
			attentionID := DelegateAttentionID(commit.DeliveryID)
			inline[attentionID] = struct{}{}
			if _, carried := deltaInline[commit.DeliveryID]; carried {
				if inlineInDelta == nil {
					inlineInDelta = make(map[string]struct{})
				}
				inlineInDelta[attentionID] = struct{}{}
			}
		}
	}
	c.staged = staged
	c.stagedInline = inline
	c.stagedDeltaInline = inlineInDelta
}

// DeltaInlineDeliveryIDs returns the delivery ids of the tool-results turns in
// deltaTurns, the turns a planned responses-continuation delta carries. nil
// deltaTurns reports no delta at all, so nothing is scoped in. A pure
// function of the turns, so the caller runs it before taking attentionMu.
func DeltaInlineDeliveryIDs(deltaTurns []schema.Turn) map[string]struct{} {
	if len(deltaTurns) == 0 {
		return nil
	}
	var ids map[string]struct{}
	for _, turn := range deltaTurns {
		for _, commit := range turn.DelegateDeliveryCommits {
			if commit.DeliveryID == "" {
				continue
			}
			if ids == nil {
				ids = make(map[string]struct{})
			}
			ids[commit.DeliveryID] = struct{}{}
		}
	}
	return ids
}

// Promote credits the staged candidates of a round whose call settled as a
// full-history request (or as the full-history fallback of a planned delta,
// which carried every staged turn), and returns what the caller publishes
// after releasing attentionMu. The caller holds attentionMu across the whole
// promotion, so credit, latch and cause bookkeeping land together. It runs
// on the success path only.
//
// A presented trigger's cause joins the turn once, through the credit's
// acceptedCause: the latch spent it here, so the sweep below marks it merged
// and never looks its cause up in the registry again, whether or not the
// latch held a cause.
func (c *AttentionCoverage) Promote() AttentionCredit {
	staged, inline := c.staged, c.stagedInline
	c.staged, c.stagedInline, c.stagedDeltaInline = nil, nil, nil
	if len(staged) == 0 && len(inline) == 0 {
		return AttentionCredit{}
	}
	var credit AttentionCredit
	presentedTrigger := ""
	// A settled full-history request carried the accepted trigger to the
	// model. The row stays durably queued until the turn's exit rule consumes
	// it; it stays in covered so a mid-turn compaction treats it as already
	// presented instead of restoring its still-queued row as fresh steering.
	if _, presented := staged[c.acceptedID]; presented && c.acceptedID != "" {
		presentedTrigger = c.acceptedID
		credit.AcceptedCause = c.acceptedCause
		c.acceptedID, c.acceptedCause = "", nil
	}
	merged := c.mergedCauses()
	if presentedTrigger != "" {
		// The presented trigger's cause joined the turn through the credit;
		// marking it merged keeps the sweep below from adopting it twice.
		merged[presentedTrigger] = struct{}{}
	}
	// Each item's cause joins the turn at the first settled request that
	// presents it; a later request of the same turn re-presenting the item
	// merges nothing.
	for id := range staged {
		if _, done := merged[id]; done {
			continue
		}
		merged[id] = struct{}{}
		credit.Fresh = append(credit.Fresh, id)
	}
	// An inline result is consumed by the turn that presented it, so its cause
	// joins the turn and then leaves the registry: nothing else will resolve it.
	inlineFresh, spent := joinInlineDeliveries(merged, inline)
	credit.Fresh = append(credit.Fresh, inlineFresh...)
	credit.Spent = spent
	if c.covered == nil {
		c.covered = make(map[string]struct{}, len(staged))
	}
	maps.Copy(c.covered, staged)
	return credit
}

// TakeDeltaInline spends the staged candidates of a round that settled as a
// responses-continuation delta and returns the inline deliveries the delta's
// own turns carried. A delta never carries an attention delivery: every
// steering one is a steering turn, and the eligibility rules reject any delta
// whose suffix holds a steering turn, so a settled delta credits no steering
// coverage, clears no latch and leaves a latched trigger's reopen owed.
func (c *AttentionCoverage) TakeDeltaInline() map[string]struct{} {
	inlineInDelta := c.stagedDeltaInline
	c.staged, c.stagedInline, c.stagedDeltaInline = nil, nil, nil
	return inlineInDelta
}

// AdoptInline joins to the running turn, once each, the causes of the inline
// deliveries a settled delta carried, and reports them spent: the reply that
// carried the result consumed it, so no attention turn will ever resolve it.
// Steering items are untouched, since the delta did not carry them.
func (c *AttentionCoverage) AdoptInline(inline map[string]struct{}) AttentionCredit {
	fresh, spent := joinInlineDeliveries(c.mergedCauses(), inline)
	return AttentionCredit{Fresh: fresh, Spent: spent}
}

// mergedCauses returns the running turn's cause-merge set, allocating it on
// first use.
func (c *AttentionCoverage) mergedCauses() map[string]struct{} {
	if c.causesMerged == nil {
		c.causesMerged = make(map[string]struct{})
	}
	return c.causesMerged
}

// joinInlineDeliveries marks each inline delivery in merged as joining this
// turn, skipping any an earlier settled request of the turn already merged, and
// returns the ones that joined plus the same ids as spent: an inline result is
// consumed by the turn that presented it, so nothing else will resolve it.
func joinInlineDeliveries(merged, inline map[string]struct{}) (fresh, spent []string) {
	for id := range inline {
		if _, done := merged[id]; done {
			continue
		}
		merged[id] = struct{}{}
		fresh = append(fresh, id)
		spent = append(spent, id)
	}
	return fresh, spent
}

// HoldAccepted latches the trigger of an accepted attention generation with
// the cause the request that presents it must join. The accept path and the
// restart of an owed generation both hold it. A re-hold of the same trigger (a
// commit whose journal append failed and retried) finds the controller's copy
// of the cause already dropped, so a nil cause keeps what the first hold
// latched instead of replacing it with none.
func (c *AttentionCoverage) HoldAccepted(attentionID string, cause *provenance.Causal) {
	if cause == nil && c.acceptedID == attentionID {
		cause = c.acceptedCause
	}
	c.acceptedID = attentionID
	c.acceptedCause = cause
}

// AcceptedTrigger returns the latched trigger and its cause, or "" when no
// accepted generation waits for a request to present its trigger.
func (c *AttentionCoverage) AcceptedTrigger() (string, *provenance.Causal) {
	return c.acceptedID, c.acceptedCause
}

// ClearAccepted drops the latch. The trigger's row stays in delegatestore, so
// the next drive or the turn's exit rule selects it again; only the in-memory
// latch is spent.
func (c *AttentionCoverage) ClearAccepted() {
	c.acceptedID, c.acceptedCause = "", nil
}

// NoteAwaitingResolution records presented rows whose journal resolution
// append failed, so no drive presents them again before the retry resolves
// them.
func (c *AttentionCoverage) NoteAwaitingResolution(ids []string) {
	for _, id := range ids {
		if c.awaitingResolution == nil {
			c.awaitingResolution = make(map[string]struct{}, len(ids))
		}
		c.awaitingResolution[id] = struct{}{}
	}
}

// ClearAwaitingResolution ends the retry episode for ids whose resolution
// append finally landed.
func (c *AttentionCoverage) ClearAwaitingResolution(ids []string) {
	for _, id := range ids {
		delete(c.awaitingResolution, id)
	}
}

// DropAwaitingResolution removes the presented-but-unresolved rows from a
// selectable list, keeping its order. Unpresented rows stay selectable, so a
// plain retry still presents them.
func (c *AttentionCoverage) DropAwaitingResolution(ids []string) []string {
	if len(c.awaitingResolution) == 0 {
		return ids
	}
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, awaiting := c.awaitingResolution[id]; !awaiting {
			kept = append(kept, id)
		}
	}
	return kept
}

// AwaitingResolutionIDs snapshots the rows whose resolution the paced retry
// still owes, in no particular order.
func (c *AttentionCoverage) AwaitingResolutionIDs() []string {
	return slices.Collect(maps.Keys(c.awaitingResolution))
}

// FoldedCoveredAttentionTurn is a pending attention turn a mid-turn
// compaction suppressed because a settled request of the running turn had
// already presented it, recorded with the turns around it in arrival order so
// a later restoration keeps the row behind its older uncovered neighbours and
// ahead of the turns that arrived after it.
type FoldedCoveredAttentionTurn struct {
	// Turn is the suppressed attention turn itself.
	Turn schema.Turn
	// earlier names, in arrival order, the attention items that arrived
	// before it.
	earlier []string
	// Later holds the turns that arrived after it.
	Later []schema.Turn
}

// RestoreUncovered restores to published the attention turns it does not
// already hold, skipping any turn a settled request of the running turn
// already presented. Full arrival-ordered attention anchors every insertion
// so an older uncovered turn still lands ahead of a newer covered turn that
// survived in published. A presented turn absent from published is recorded
// in folded for restoration if it is still unresolved when the turn exits;
// outside a turn's rounds nothing is presented, so every pending turn is
// kept. The caller serializes the call with the coverage and the history it
// reads. Returns the published turns and the position each restored turn took.
func (c *AttentionCoverage) RestoreUncovered(published, attention []schema.Turn) ([]schema.Turn, []int) {
	var restoredAt []int
	for i, turn := range attention {
		alreadyHeld := slices.ContainsFunc(published, func(held schema.Turn) bool {
			return held.AttentionID == turn.AttentionID
		})
		if c.HasPresented(turn.AttentionID) {
			if !alreadyHeld && !slices.ContainsFunc(c.folded, func(existing FoldedCoveredAttentionTurn) bool {
				return existing.Turn.AttentionID == turn.AttentionID
			}) {
				earlier := make([]string, 0, i)
				for _, prev := range attention[:i] {
					earlier = append(earlier, prev.AttentionID)
				}
				c.folded = append(c.folded, FoldedCoveredAttentionTurn{
					Turn:    turn,
					earlier: earlier,
					Later:   slices.Clone(attention[i+1:]),
				})
			}
			continue
		}
		if alreadyHeld {
			continue
		}
		var at int
		published, at = InsertAttentionTurn(published, turn, attention[i+1:])
		restoredAt = append(restoredAt, at)
	}
	return published, restoredAt
}

// FoldedCoveredSettlement is what a turn's exit still owes for the attention
// turns its mid-turn compactions suppressed: every suppressed turn in arrival
// order, and which of them the exit left unresolved.
type FoldedCoveredSettlement struct {
	folded     []FoldedCoveredAttentionTurn
	unresolved map[string]struct{}
}

func (s FoldedCoveredSettlement) Empty() bool { return len(s.unresolved) == 0 }

// Owed reports whether the turn exited without resolving id.
func (s FoldedCoveredSettlement) Owed(id string) bool {
	_, owed := s.unresolved[id]
	return owed
}

// RestoresBehind plans, in arrival order, the restoration of every unresolved
// suppressed turn when the durable pending turns cannot be read: each turns is
// anchored by the suppressed turns that arrived after it and by the resident
// turns that were neither suppressed nor arrived before it. resident is the
// resident attention history.
func (s FoldedCoveredSettlement) RestoresBehind(resident []schema.Turn) []FoldedCoveredAttentionTurn {
	earlierIDs := make(map[string]struct{})
	var restores []FoldedCoveredAttentionTurn
	for i, item := range s.folded {
		for _, id := range item.earlier {
			earlierIDs[id] = struct{}{}
		}
		if !s.Owed(item.Turn.AttentionID) {
			earlierIDs[item.Turn.AttentionID] = struct{}{}
			continue
		}
		later := slices.Clone(item.Later)
		for _, next := range s.folded[i+1:] {
			later = append(later, next.Turn)
		}
		for _, resTurn := range resident {
			if resTurn.AttentionID == item.Turn.AttentionID {
				continue
			}
			if _, wasEarlier := earlierIDs[resTurn.AttentionID]; !wasEarlier {
				later = append(later, resTurn)
			}
		}
		restores = append(restores, FoldedCoveredAttentionTurn{Turn: item.Turn, Later: later})
		earlierIDs[item.Turn.AttentionID] = struct{}{}
	}
	return restores
}

// SettleFolded ends the turn's mid-turn fold record: every suppressed turn
// whose row the exit resolved leaves for good, and the rest stay owed so the
// caller restores them. With nothing folded nothing is owed.
func (c *AttentionCoverage) SettleFolded(resolvedIDs []string) FoldedCoveredSettlement {
	if len(c.folded) == 0 {
		return FoldedCoveredSettlement{}
	}
	settlement := FoldedCoveredSettlement{folded: c.folded}
	c.folded = nil
	resolved := make(map[string]struct{}, len(resolvedIDs))
	for _, id := range resolvedIDs {
		resolved[id] = struct{}{}
	}
	for _, item := range settlement.folded {
		if _, ok := resolved[item.Turn.AttentionID]; !ok {
			if settlement.unresolved == nil {
				settlement.unresolved = make(map[string]struct{})
			}
			settlement.unresolved[item.Turn.AttentionID] = struct{}{}
		}
	}
	return settlement
}

// InsertAttentionTurn puts turn before the first held turn of a later-arriving
// item (later, in arrival order), or at the end when none is held, and returns
// the position it took.
func InsertAttentionTurn(history []schema.Turn, turn schema.Turn, later []schema.Turn) ([]schema.Turn, int) {
	at := slices.IndexFunc(history, func(held schema.Turn) bool {
		return slices.ContainsFunc(later, func(next schema.Turn) bool { return next.AttentionID == held.AttentionID })
	})
	if at < 0 {
		at = len(history)
	}
	return slices.Insert(history, at, turn), at
}
