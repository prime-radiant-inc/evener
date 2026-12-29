package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// sortedCopy orders a credit list so a slice comparison sees both membership
// and multiplicity: a cause that joined the turn twice fails the length.
func sortedCopy(ids []string) []string {
	ordered := slices.Clone(ids)
	slices.Sort(ordered)
	return ordered
}

// Coverage is credit for what the request that actually answered carried.
// Staging only records candidates; a failed attempt promotes nothing, a
// settled responses-continuation delta credits no steering and only adopts
// the inline deliveries its own turns carried, and the accepted trigger's
// latch survives both until a settled full-history request presents it.
func TestAttentionCoverageCreditsOnlyWhatTheSettledRequestCarried(t *testing.T) {
	t.Parallel()
	const (
		trigger    = "delegate:dlg_cov/report/0"
		earlier    = "delegate:dlg_cov/update/1"
		excluded   = "delegate:dlg_cov/update/2"
		carriedID  = "dlg_cov/delivery/3"
		beforeID   = "dlg_cov/delivery/4"
		carriedKey = "delegate:" + carriedID
		beforeKey  = "delegate:" + beforeID
	)
	latched := provenance.WithMessage(nil, "child-session", trigger)
	steering := func(id string) schema.Turn {
		turn := schema.NewTurn(schema.TurnSteering, llm.User("update"))
		turn.AttentionID = id
		return turn
	}
	inlineResult := func(deliveryID string) schema.Turn {
		turn := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("send", "delegate_send", "done", false))
		turn.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "send", DeliveryID: deliveryID}}
		return turn
	}
	// The round presents the trigger, two updates and two inline results; the
	// planned delta carries only the later inline result's tool-results turn.
	presented := []schema.Turn{
		steering(trigger),
		steering(earlier),
		steering(excluded),
		inlineResult(beforeID),
		schema.NewTurn(schema.TurnUserInput, llm.User("past the anchor")),
		inlineResult(carriedID),
	}
	deltaWindow := deltaInlineDeliveryIDs(presented[4:])
	// The retry's compaction folded the excluded update and the earlier inline
	// result away; its request carries the rest.
	retry := []schema.Turn{steering(trigger), steering(earlier), inlineResult(carriedID)}

	t.Run("a failed attempt promotes nothing", func(t *testing.T) {
		var cov attentionCoverage
		cov.stage(presented, nil)
		if cov.hasPresented(earlier) || cov.hasCoverage() {
			t.Fatal("staging alone credited coverage before any call settled")
		}
	})

	t.Run("a settled delta credits no steering and keeps the latch", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.holdAccepted(trigger, latched)
		cov.stage(presented, deltaWindow)
		inline := cov.takeDeltaInline()
		if len(cov.staged) != 0 || len(cov.stagedInline) != 0 || len(cov.stagedDeltaInline) != 0 {
			t.Fatal("the settled delta left its staged candidates behind for the retry")
		}
		credit := cov.adoptInline(inline)
		if cov.hasCoverage() {
			t.Fatalf("a settled delta credited steering coverage: %v", cov.coveredIDs())
		}
		if id, cause := cov.acceptedTrigger(); id != trigger || cause != latched {
			t.Fatalf("after a settled delta the latch = (%q, %v), want the trigger and its cause kept", id, cause)
		}
		if !slices.Equal(credit.fresh, []string{carriedKey}) || !slices.Equal(credit.spent, []string{carriedKey}) || credit.acceptedCause != nil {
			t.Fatalf("delta credit = %+v, want only the inline delivery the delta carried adopted and spent", credit)
		}
	})

	t.Run("a delta that carried no inline delivery adopts nothing", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.holdAccepted(trigger, latched)
		cov.stage(presented, deltaInlineDeliveryIDs(presented[4:5]))
		inline := cov.takeDeltaInline()
		if len(inline) != 0 {
			t.Fatalf("a delta carrying no tool-results turn adopted %v", inline)
		}
		if credit := cov.adoptInline(inline); len(credit.fresh) != 0 || len(credit.spent) != 0 {
			t.Fatalf("a delta with nothing to adopt credited %+v", credit)
		}
		if id, _ := cov.acceptedTrigger(); id != trigger {
			t.Fatalf("a delta with nothing to adopt spent the latch, now %q", id)
		}
	})

	t.Run("a retry that excludes an item never credits it", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.holdAccepted(trigger, latched)
		cov.stage(presented, nil) // the failed full-history attempt
		cov.stage(retry, nil)
		credit := cov.promote()
		if got := cov.coveredIDs(); !slices.Equal(sortedCopy(got), []string{trigger, earlier}) {
			t.Fatalf("covered after the retry = %v, want the trigger and the carried update only", got)
		}
		if cov.hasPresented(excluded) {
			t.Fatal("the retry credited an update its request no longer carried")
		}
		if credit.acceptedCause != latched {
			t.Fatalf("the request that presented the trigger returned cause %v, want the latched cause", credit.acceptedCause)
		}
		if id, _ := cov.acceptedTrigger(); id != "" {
			t.Fatalf("the presented trigger's latch survived as %q, want it spent", id)
		}
		// The trigger's cause joined through the latch: the sweep must not
		// report it fresh, which would look it up in the registry again.
		if fresh, spent := sortedCopy(credit.fresh), sortedCopy(credit.spent); !slices.Equal(fresh, []string{carriedKey, earlier}) || !slices.Equal(spent, []string{carriedKey}) {
			t.Fatalf("fresh causes = %v spent = %v, want the carried update and inline result once each and only the inline result spent", fresh, spent)
		}
		// A later settled request of the same turn merges nothing again.
		cov.stage(retry, nil)
		if again := cov.promote(); len(again.fresh) != 0 || len(again.spent) != 0 || again.acceptedCause != nil {
			t.Fatalf("a re-presentation merged causes again: %+v", again)
		}
	})

	t.Run("a presented trigger with no latched cause is not looked up either", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.holdAccepted(trigger, nil)
		cov.stage([]schema.Turn{steering(trigger)}, nil)
		credit := cov.promote()
		if credit.acceptedCause != nil || len(credit.fresh) != 0 || len(credit.spent) != 0 {
			t.Fatalf("a trigger with no cause credited %+v, want the latch spent and nothing looked up", credit)
		}
		if !cov.covers(trigger) {
			t.Fatal("the presented trigger was not covered")
		}
	})

	t.Run("a full-history fallback credits everything it carried", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		// The request was planned as a delta; its call fell back to a
		// full-history request that carried every staged turn.
		cov.stage(presented, deltaWindow)
		credit := cov.promote()
		if got := cov.coveredIDs(); !slices.Equal(sortedCopy(got), []string{trigger, earlier, excluded}) {
			t.Fatalf("covered after the fallback = %v, want every presented steering turn", got)
		}
		if fresh, spent := sortedCopy(credit.fresh), sortedCopy(credit.spent); !slices.Equal(fresh, []string{carriedKey, beforeKey, trigger, earlier, excluded}) || !slices.Equal(spent, []string{carriedKey, beforeKey}) {
			t.Fatalf("fresh causes = %v spent = %v, want each presented item once and both inline results spent", fresh, spent)
		}
	})

	t.Run("a re-hold of the latched trigger keeps its cause", func(t *testing.T) {
		var cov attentionCoverage
		cov.holdAccepted(trigger, latched)
		cov.holdAccepted(trigger, nil)
		if id, cause := cov.acceptedTrigger(); id != trigger || cause != latched {
			t.Fatalf("re-hold left the latch = (%q, %v), want the first hold's cause kept", id, cause)
		}
		cov.holdAccepted("delegate:dlg_cov/report/9", nil)
		if id, cause := cov.acceptedTrigger(); id != "delegate:dlg_cov/report/9" || cause != nil {
			t.Fatalf("a hold of a new trigger = (%q, %v), want the new trigger with no borrowed cause", id, cause)
		}
		cov.clearAccepted()
		if id, _ := cov.acceptedTrigger(); id != "" {
			t.Fatalf("clear left the latch at %q", id)
		}
	})

	t.Run("turn start clears every mark", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.stage(presented, deltaWindow)
		cov.promote()
		cov.reset()
		if cov.hasCoverage() || len(cov.staged) != 0 || len(cov.causesMerged) != 0 || len(cov.folded) != 0 {
			t.Fatalf("coverage survived the turn reset: %+v", cov)
		}
	})
}

// A mid-turn compaction suppresses the turns a settled request already
// presented, records each in arrival order relative to its neighbours, and
// restores nothing. When the turn then exits without resolving them, the
// recorded order drives the restoration, so an older uncovered turn still lands
// ahead of a newer covered one. An idle compaction outside a turn keeps every
// pending turn.
func TestAttentionCoverageFoldsPresentedTurnsInArrivalOrderUntilTheTurnExits(t *testing.T) {
	t.Parallel()
	const (
		first  = "delegate:dlg_fold/report/1"
		second = "delegate:dlg_fold/report/2"
		third  = "delegate:dlg_fold/report/3"
	)
	turn := func(id string) schema.Turn {
		steering := schema.NewTurn(schema.TurnSteering, llm.User(id))
		steering.AttentionID = id
		return steering
	}
	pending := []schema.Turn{turn(first), turn(second), turn(third)}
	order := func(history []schema.Turn) []string {
		var ids []string
		for _, held := range history {
			ids = append(ids, held.AttentionID)
		}
		return ids
	}

	t.Run("mid-turn compaction suppresses presented turns", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.stage([]schema.Turn{turn(second)}, nil)
		cov.promote()
		published, at := cov.restoreUncovered(nil, pending)
		if got := order(published); !slices.Equal(got, []string{first, third}) {
			t.Fatalf("restored order = %v, want the uncovered turns only in arrival order", got)
		}
		if !slices.Equal(at, []int{0, 1}) {
			t.Fatalf("restored positions = %v, want appended in order", at)
		}
		if len(cov.folded) != 1 || cov.folded[0].turn.AttentionID != second {
			t.Fatalf("folded = %+v, want only the presented turn recorded", cov.folded)
		}
		if folded := cov.folded[0]; !slices.Equal(folded.earlier, []string{first}) || !slices.Equal(order(folded.later), []string{third}) {
			t.Fatalf("folded neighbours = earlier %v later %v, want the turns around it in arrival order", folded.earlier, order(folded.later))
		}

		// The turn aborted without resolving the presented row.
		settlement := cov.settleFolded(nil)
		if len(settlement.unresolved) != 1 || settlement.folded[0].turn.AttentionID != second {
			t.Fatalf("settlement = %+v, want the presented turn still owed", settlement)
		}
		restores := settlement.restoresBehind(published)
		if len(restores) != 1 || restores[0].turn.AttentionID != second {
			t.Fatalf("restores = %+v, want the presented turn restored", restores)
		}
		if later := order(restores[0].later); !slices.Contains(later, third) || slices.Contains(later, first) {
			t.Fatalf("restore anchors = %v, want only the turns that arrived after it", later)
		}
		if settlement := cov.settleFolded(nil); !settlement.empty() {
			t.Fatal("the folded turns survived their settlement")
		}
	})

	t.Run("a resolved presented turn stays folded", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.stage([]schema.Turn{turn(second)}, nil)
		cov.promote()
		cov.restoreUncovered(nil, pending)
		if settlement := cov.settleFolded([]string{second}); !settlement.empty() {
			t.Fatalf("settlement = %+v, want nothing owed once the row resolved", settlement)
		}
	})

	t.Run("an idle compaction keeps every pending turn", func(t *testing.T) {
		var cov attentionCoverage
		cov.stage([]schema.Turn{turn(second)}, nil)
		cov.promote()
		cov.endRounds()
		if published, _ := cov.restoreUncovered(nil, pending); !slices.Equal(order(published), []string{first, second, third}) {
			t.Fatalf("restored order = %v, want every pending turn between turns", order(published))
		}
		if len(cov.folded) != 0 {
			t.Fatalf("an idle compaction recorded folded turns: %+v", cov.folded)
		}
	})
}

// A presented row whose journal resolution failed stays withheld from the
// selectable list until the paced retry lands; rows never presented stay
// selectable.
func TestAttentionCoverageWithholdsPresentedRowsUntilTheirResolutionLands(t *testing.T) {
	t.Parallel()
	const presented, unpresented = "delegate:dlg_await/report/1", "delegate:dlg_await/report/2"
	var cov attentionCoverage
	cov.noteAwaitingResolution([]string{presented})
	if got := cov.dropAwaitingResolution([]string{unpresented, presented}); !slices.Equal(got, []string{unpresented}) {
		t.Fatalf("selectable = %v, want only the unpresented row", got)
	}
	got := cov.awaitingResolutionIDs()
	slices.Sort(got)
	if len(got) != 1 || got[0] != presented {
		t.Fatalf("awaiting = %v, want the presented row", got)
	}
	cov.clearAwaitingResolution([]string{presented})
	if got := cov.dropAwaitingResolution([]string{unpresented, presented}); !slices.Equal(got, []string{unpresented, presented}) {
		t.Fatalf("selectable after the retry landed = %v, want both rows", got)
	}
}
