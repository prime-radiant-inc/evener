package agent

import (
	"maps"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Coverage is credit for what the request that actually answered carried.
// Staging only records candidates; a failed attempt promotes nothing, a
// responses-continuation delta credits no steering and only the inline
// deliveries its own turns carried, and the accepted trigger's latch survives
// both until a settled full-history request presents it.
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
	full := llm.Request{HistoryMode: llm.HistoryModeFullHistory}
	delta := llm.Request{HistoryMode: llm.HistoryModeResponsesDelta}
	fallback := llm.Request{HistoryMode: llm.HistoryModeFullHistoryFallback}
	// The round presents the trigger, an update, and two inline results; the
	// planned delta carries only the later inline result's tool-results turn.
	presented := []schema.Turn{
		steering(trigger),
		steering(earlier),
		steering(excluded),
		inlineResult(beforeID),
		schema.NewTurn(schema.TurnUserInput, llm.User("past the anchor")),
		inlineResult(carriedID),
	}
	carriedByDelta := presented[4:]
	// The retry's compaction folded the excluded update and the earlier
	// inline result away; its request carries the rest.
	retry := []schema.Turn{steering(trigger), steering(earlier), inlineResult(carriedID)}
	sortedKeys := func(set map[string]struct{}) []string {
		return slices.Sorted(maps.Keys(set))
	}
	sortedIDs := func(ids ...string) []string { return sortedKeys(setOf(ids...)) }

	t.Run("a failed attempt promotes nothing", func(t *testing.T) {
		var cov attentionCoverage
		cov.stage(presented, carriedByDelta)
		if cov.hasPresented(earlier) || len(cov.covered) != 0 {
			t.Fatal("staging alone credited coverage before any call settled")
		}
	})

	t.Run("a settled delta credits no steering and keeps the latch", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.holdAccepted(trigger, latched)
		cov.stage(presented, carriedByDelta)
		credit := cov.promote(delta)
		if len(cov.covered) != 0 {
			t.Fatalf("a settled delta credited steering coverage: %v", sortedKeys(cov.covered))
		}
		if cov.hasPresented(earlier) {
			t.Fatal("unreachable: the delta credited an update")
		}
		if id, cause := cov.acceptedTrigger(); id != trigger || cause != latched {
			t.Fatalf("after a settled delta the latch = (%q, %v), want the trigger and its cause kept", id, cause)
		}
		if !slices.Equal(credit.fresh, []string{carriedKey}) || !slices.Equal(credit.spent, []string{carriedKey}) || credit.acceptedCause != nil {
			t.Fatalf("delta credit = %+v, want only the inline delivery the delta carried adopted and spent", credit)
		}
	})

	t.Run("a retry that excludes an item never credits it", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.holdAccepted(trigger, latched)
		cov.stage(presented, nil) // the failed full-history attempt
		cov.stage(retry, nil)
		credit := cov.promote(full)
		if !cov.hasPresented(trigger) || !cov.hasPresented(earlier) || cov.hasPresented(excluded) {
			t.Fatalf("covered after the retry = %v, want the trigger and the carried update only", sortedKeys(cov.covered))
		}
		if credit.acceptedCause != latched {
			t.Fatalf("the request that presented the trigger returned cause %v, want the latched cause", credit.acceptedCause)
		}
		if id, _ := cov.acceptedTrigger(); id != "" {
			t.Fatalf("the presented trigger's latch survived as %q, want it spent", id)
		}
		if !slices.Equal(sortedIDs(credit.fresh...), sortedIDs(carriedKey, earlier, trigger)) || !slices.Equal(credit.spent, []string{carriedKey}) {
			t.Fatalf("fresh causes = %v spent = %v, want each presented item once and only the inline result spent", credit.fresh, credit.spent)
		}
		// A later settled request of the same turn merges nothing again.
		cov.stage(retry, nil)
		if again := cov.promote(full); len(again.fresh) != 0 || len(again.spent) != 0 || again.acceptedCause != nil {
			t.Fatalf("a re-presentation merged causes again: %+v", again)
		}
	})

	t.Run("a full-history fallback credits everything it carried", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.stage(presented, nil)
		credit := cov.promote(fallback)
		for _, id := range []string{trigger, earlier} {
			if !cov.covers(id) {
				t.Fatalf("the settled fallback did not credit %q", id)
			}
		}
		if !slices.Equal(sortedIDs(credit.spent...), sortedIDs(beforeKey, carriedKey)) {
			t.Fatalf("spent = %v, want both inline results", credit.spent)
		}
	})

	t.Run("a re-hold of the latched trigger keeps its cause", func(t *testing.T) {
		var cov attentionCoverage
		cov.holdAccepted(trigger, latched)
		cov.holdAccepted(trigger, nil)
		if id, cause := cov.acceptedTrigger(); id != trigger || cause != latched {
			t.Fatalf("re-hold left the latch = (%q, %v), want the first hold's cause kept", id, cause)
		}
		cov.clearAccepted()
		if id, _ := cov.acceptedTrigger(); id != "" {
			t.Fatalf("clear left the latch at %q", id)
		}
	})

	t.Run("turn start clears every mark", func(t *testing.T) {
		var cov attentionCoverage
		cov.beginRounds()
		cov.stage(presented, carriedByDelta)
		cov.promote(full)
		cov.reset()
		if len(cov.covered) != 0 || len(cov.staged) != 0 || len(cov.causesMerged) != 0 || len(cov.folded) != 0 {
			t.Fatalf("coverage survived the turn reset: %+v", cov)
		}
	})
}

func setOf(ids ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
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
		cov.promote(llm.Request{HistoryMode: llm.HistoryModeFullHistory})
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
		cov.promote(llm.Request{HistoryMode: llm.HistoryModeFullHistory})
		cov.restoreUncovered(nil, pending)
		if settlement := cov.settleFolded([]string{second}); !settlement.empty() {
			t.Fatalf("settlement = %+v, want nothing owed once the row resolved", settlement)
		}
	})

	t.Run("an idle compaction keeps every pending turn", func(t *testing.T) {
		var cov attentionCoverage
		cov.stage([]schema.Turn{turn(second)}, nil)
		cov.promote(llm.Request{HistoryMode: llm.HistoryModeFullHistory})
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
