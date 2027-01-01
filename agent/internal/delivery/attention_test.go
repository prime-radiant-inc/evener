package delivery

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
	deltaWindow := DeltaInlineDeliveryIDs(presented[4:])
	// The retry's compaction folded the excluded update and the earlier inline
	// result away; its request carries the rest.
	retry := []schema.Turn{steering(trigger), steering(earlier), inlineResult(carriedID)}

	t.Run("a failed attempt promotes nothing", func(t *testing.T) {
		var cov AttentionCoverage
		cov.Stage(presented, nil)
		if cov.HasPresented(earlier) || cov.HasCoverage() {
			t.Fatal("staging alone credited coverage before any call settled")
		}
	})

	t.Run("a settled delta credits no steering and keeps the latch", func(t *testing.T) {
		var cov AttentionCoverage
		cov.BeginRounds()
		cov.HoldAccepted(trigger, latched)
		cov.Stage(presented, deltaWindow)
		inline := cov.TakeDeltaInline()
		if len(cov.staged) != 0 || len(cov.stagedInline) != 0 || len(cov.stagedDeltaInline) != 0 {
			t.Fatal("the settled delta left its staged candidates behind for the retry")
		}
		credit := cov.AdoptInline(inline)
		if cov.HasCoverage() {
			t.Fatalf("a settled delta credited steering coverage: %v", cov.CoveredIDs())
		}
		if id, cause := cov.AcceptedTrigger(), cov.acceptedCause; id != trigger || cause != latched {
			t.Fatalf("after a settled delta the latch = (%q, %v), want the trigger and its cause kept", id, cause)
		}
		if !slices.Equal(credit.Fresh, []string{carriedKey}) || !slices.Equal(credit.Spent, []string{carriedKey}) || credit.AcceptedCause != nil {
			t.Fatalf("delta credit = %+v, want only the inline delivery the delta carried adopted and spent", credit)
		}
	})

	t.Run("a delta that carried no inline delivery adopts nothing", func(t *testing.T) {
		var cov AttentionCoverage
		cov.BeginRounds()
		cov.HoldAccepted(trigger, latched)
		cov.Stage(presented, DeltaInlineDeliveryIDs(presented[4:5]))
		inline := cov.TakeDeltaInline()
		if len(inline) != 0 {
			t.Fatalf("a delta carrying no tool-results turn adopted %v", inline)
		}
		if credit := cov.AdoptInline(inline); len(credit.Fresh) != 0 || len(credit.Spent) != 0 {
			t.Fatalf("a delta with nothing to adopt credited %+v", credit)
		}
		if id := cov.AcceptedTrigger(); id != trigger {
			t.Fatalf("a delta with nothing to adopt spent the latch, now %q", id)
		}
	})

	t.Run("a retry that excludes an item never credits it", func(t *testing.T) {
		var cov AttentionCoverage
		cov.BeginRounds()
		cov.HoldAccepted(trigger, latched)
		cov.Stage(presented, nil) // the failed full-history attempt
		cov.Stage(retry, nil)
		credit := cov.Promote()
		if got := cov.CoveredIDs(); !slices.Equal(slices.Sorted(slices.Values(got)), []string{trigger, earlier}) {
			t.Fatalf("covered after the retry = %v, want the trigger and the carried update only", got)
		}
		if cov.HasPresented(excluded) {
			t.Fatal("the retry credited an update its request no longer carried")
		}
		if credit.AcceptedCause != latched {
			t.Fatalf("the request that presented the trigger returned cause %v, want the latched cause", credit.AcceptedCause)
		}
		if id := cov.AcceptedTrigger(); id != "" {
			t.Fatalf("the presented trigger's latch survived as %q, want it spent", id)
		}
		// The trigger's cause joined through the latch: the sweep must not
		// report it fresh, which would look it up in the registry again.
		if fresh, spent := slices.Sorted(slices.Values(credit.Fresh)), slices.Sorted(slices.Values(credit.Spent)); !slices.Equal(fresh, []string{carriedKey, earlier}) || !slices.Equal(spent, []string{carriedKey}) {
			t.Fatalf("fresh causes = %v spent = %v, want the carried update and inline result once each and only the inline result spent", fresh, spent)
		}
		// A later settled request of the same turn merges nothing again.
		cov.Stage(retry, nil)
		if again := cov.Promote(); len(again.Fresh) != 0 || len(again.Spent) != 0 || again.AcceptedCause != nil {
			t.Fatalf("a re-presentation merged causes again: %+v", again)
		}
	})

	t.Run("a presented trigger with no latched cause is not looked up either", func(t *testing.T) {
		var cov AttentionCoverage
		cov.BeginRounds()
		cov.HoldAccepted(trigger, nil)
		for round := range 2 {
			cov.Stage([]schema.Turn{steering(trigger)}, nil)
			credit := cov.Promote()
			if credit.AcceptedCause != nil || len(credit.Fresh) != 0 || len(credit.Spent) != 0 {
				t.Fatalf("round %d credited %+v for a trigger with no cause", round+1, credit)
			}
		}
		if !cov.HasPresented(trigger) {
			t.Fatal("the presented trigger was not covered")
		}
	})

	t.Run("a full-history fallback credits everything it carried", func(t *testing.T) {
		var cov AttentionCoverage
		cov.BeginRounds()
		// The request was planned as a delta; its call fell back to a
		// full-history request that carried every staged turn.
		cov.Stage(presented, deltaWindow)
		credit := cov.Promote()
		if got := cov.CoveredIDs(); !slices.Equal(slices.Sorted(slices.Values(got)), []string{trigger, earlier, excluded}) {
			t.Fatalf("covered after the fallback = %v, want every presented steering turn", got)
		}
		if fresh, spent := slices.Sorted(slices.Values(credit.Fresh)), slices.Sorted(slices.Values(credit.Spent)); !slices.Equal(fresh, []string{carriedKey, beforeKey, trigger, earlier, excluded}) || !slices.Equal(spent, []string{carriedKey, beforeKey}) {
			t.Fatalf("fresh causes = %v spent = %v, want each presented item once and both inline results spent", fresh, spent)
		}
	})

	t.Run("a re-hold of the latched trigger keeps its cause", func(t *testing.T) {
		var cov AttentionCoverage
		cov.HoldAccepted(trigger, latched)
		cov.HoldAccepted(trigger, nil)
		if id, cause := cov.AcceptedTrigger(), cov.acceptedCause; id != trigger || cause != latched {
			t.Fatalf("re-hold left the latch = (%q, %v), want the first hold's cause kept", id, cause)
		}
		cov.HoldAccepted("delegate:dlg_cov/report/9", nil)
		if id, cause := cov.AcceptedTrigger(), cov.acceptedCause; id != "delegate:dlg_cov/report/9" || cause != nil {
			t.Fatalf("a hold of a new trigger = (%q, %v), want the new trigger with no borrowed cause", id, cause)
		}
		cov.ClearAccepted()
		if id := cov.AcceptedTrigger(); id != "" {
			t.Fatalf("clear left the latch at %q", id)
		}
	})

	t.Run("turn start clears every mark", func(t *testing.T) {
		var cov AttentionCoverage
		cov.BeginRounds()
		cov.Stage(presented, deltaWindow)
		cov.Promote()
		cov.Reset()
		if cov.HasCoverage() || len(cov.staged) != 0 || len(cov.causesMerged) != 0 || len(cov.folded) != 0 {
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
		var cov AttentionCoverage
		cov.BeginRounds()
		cov.Stage([]schema.Turn{turn(second)}, nil)
		cov.Promote()
		published, at := cov.RestoreUncovered(nil, pending)
		if got := order(published); !slices.Equal(got, []string{first, third}) {
			t.Fatalf("restored order = %v, want the uncovered turns only in arrival order", got)
		}
		if !slices.Equal(at, []int{0, 1}) {
			t.Fatalf("restored positions = %v, want appended in order", at)
		}
		if len(cov.folded) != 1 || cov.folded[0].Turn.AttentionID != second {
			t.Fatalf("folded = %+v, want only the presented turn recorded", cov.folded)
		}
		if folded := cov.folded[0]; !slices.Equal(folded.earlier, []string{first}) || !slices.Equal(order(folded.Later), []string{third}) {
			t.Fatalf("folded neighbours = earlier %v later %v, want the turns around it in arrival order", folded.earlier, order(folded.Later))
		}

		// The turn aborted without resolving the presented row.
		settlement := cov.SettleFolded(nil)
		if len(settlement.unresolved) != 1 || settlement.folded[0].Turn.AttentionID != second {
			t.Fatalf("settlement = %+v, want the presented turn still owed", settlement)
		}
		restores := settlement.RestoresBehind(published)
		if len(restores) != 1 || restores[0].Turn.AttentionID != second {
			t.Fatalf("restores = %+v, want the presented turn restored", restores)
		}
		if later := order(restores[0].Later); !slices.Contains(later, third) || slices.Contains(later, first) {
			t.Fatalf("restore anchors = %v, want only the turns that arrived after it", later)
		}
		if settlement := cov.SettleFolded(nil); !settlement.Empty() {
			t.Fatal("the folded turns survived their settlement")
		}
	})

	t.Run("a resolved presented turn stays folded", func(t *testing.T) {
		var cov AttentionCoverage
		cov.BeginRounds()
		cov.Stage([]schema.Turn{turn(second)}, nil)
		cov.Promote()
		cov.RestoreUncovered(nil, pending)
		if settlement := cov.SettleFolded([]string{second}); !settlement.Empty() {
			t.Fatalf("settlement = %+v, want nothing owed once the row resolved", settlement)
		}
	})

	t.Run("an idle compaction keeps every pending turn", func(t *testing.T) {
		var cov AttentionCoverage
		cov.Stage([]schema.Turn{turn(second)}, nil)
		cov.Promote()
		cov.EndRounds()
		if published, _ := cov.RestoreUncovered(nil, pending); !slices.Equal(order(published), []string{first, second, third}) {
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
	var cov AttentionCoverage
	cov.NoteAwaitingResolution([]string{presented})
	if got := cov.DropAwaitingResolution([]string{unpresented, presented}); !slices.Equal(got, []string{unpresented}) {
		t.Fatalf("selectable = %v, want only the unpresented row", got)
	}
	got := cov.AwaitingResolutionIDs()
	slices.Sort(got)
	if len(got) != 1 || got[0] != presented {
		t.Fatalf("awaiting = %v, want the presented row", got)
	}
	cov.ClearAwaitingResolution([]string{presented})
	if got := cov.DropAwaitingResolution([]string{unpresented, presented}); !slices.Equal(got, []string{unpresented, presented}) {
		t.Fatalf("selectable after the retry landed = %v, want both rows", got)
	}
}

// DelegateAttentionCauses keeps, per attention id, the cloned lineage that
// caused it, unions causes in id order, and releases them individually or all
// at once. The zero value is empty and a fresh instance starts empty again.
func TestDelegateAttentionCausesKeepCausalProvenanceAcrossAttentionLifecycle(t *testing.T) {
	t.Parallel()
	const (
		firstID  = "delegate:dlg_causes/update/1"
		secondID = "delegate:dlg_causes/update/2"
		thirdID  = "delegate:dlg_causes/update/3"
	)
	message := func(sessionID, deliveryID string) *provenance.Causal {
		return provenance.WithMessage(nil, sessionID, deliveryID)
	}
	entryIDs := func(cause *provenance.Causal) []string {
		if cause == nil {
			return nil
		}
		ids := make([]string, 0, len(cause.Chain))
		for _, entry := range cause.Chain {
			ids = append(ids, entry.DeliveryID)
		}
		return ids
	}

	t.Run("zero value and nil inputs hold nothing", func(t *testing.T) {
		var causes DelegateAttentionCauses
		if got := causes.Union(nil); got != nil {
			t.Fatalf("zero-value union of no ids = %v, want nil", got)
		}
		if got := causes.Union([]string{firstID}); got != nil {
			t.Fatalf("zero-value union = %v, want nil", got)
		}
		causes.Remember("", message("child-session", firstID))
		causes.Remember(firstID, nil)
		if got := causes.Union([]string{firstID}); got != nil {
			t.Fatalf("remembering a blank id or nil cause held %v, want nothing", got)
		}
		if len(causes.causes) != 0 {
			t.Fatalf("zero-value store holds %d causes, want none", len(causes.causes))
		}
		causes.Forget(firstID)
		causes.Clear()
	})

	t.Run("remember clones the cause it stores", func(t *testing.T) {
		var causes DelegateAttentionCauses
		cause := message("child-session", firstID)
		causes.Remember(firstID, cause)
		if len(causes.causes) != 1 {
			t.Fatalf("stored causes = %d, want the remembered one", len(causes.causes))
		}
		cause.Chain[0].SessionID = "tampered-session"
		cause.Chain = append(cause.Chain, provenance.Entry{Kind: provenance.EntryKindMessage, SessionID: "child-session", DeliveryID: "tampered-delivery"})
		stored := causes.Union([]string{firstID})
		if got := provenance.MessagesFrom(stored, "child-session"); got != 1 {
			t.Fatalf("stored cause holds %d child messages, want the remembered one", got)
		}
		if got := entryIDs(stored); !slices.Equal(got, []string{firstID}) {
			t.Fatalf("stored chain entries = %v, want only the remembered delivery", got)
		}
		stored.Chain[0].DeliveryID = "mutated-result"
		if got := entryIDs(causes.Union([]string{firstID})); !slices.Equal(got, []string{firstID}) {
			t.Fatalf("mutating a union result changed the stored cause: %v", got)
		}
	})

	t.Run("union preserves cause order across ids", func(t *testing.T) {
		var causes DelegateAttentionCauses
		causes.Remember(firstID, message("session-a", firstID))
		causes.Remember(secondID, message("session-b", secondID))
		causes.Remember(thirdID, message("session-c", thirdID))
		if got := entryIDs(causes.Union([]string{firstID, secondID})); !slices.Equal(got, []string{firstID, secondID}) {
			t.Fatalf("forward union = %v, want the ids' causes in order", got)
		}
		if got := entryIDs(causes.Union([]string{secondID, firstID})); !slices.Equal(got, []string{secondID, firstID}) {
			t.Fatalf("reverse union = %v, want the ids' causes in request order", got)
		}
		if got := entryIDs(causes.Union([]string{"missing", secondID, thirdID})); !slices.Equal(got, []string{secondID, thirdID}) {
			t.Fatalf("union with a missing id = %v, want only held causes in order", got)
		}
	})

	t.Run("partial and complete resolution forget only resolved ids", func(t *testing.T) {
		var causes DelegateAttentionCauses
		causes.Remember(firstID, message("session-a", firstID))
		causes.Remember(secondID, message("session-b", secondID))
		causes.Remember(thirdID, message("session-c", thirdID))
		if len(causes.causes) != 3 {
			t.Fatalf("stored causes = %d, want three", len(causes.causes))
		}
		causes.Forget(firstID)
		if len(causes.causes) != 2 {
			t.Fatalf("stored causes after partial resolution = %d, want two", len(causes.causes))
		}
		if got := causes.Union([]string{firstID}); got != nil {
			t.Fatalf("forgotten cause = %v, want nil", got)
		}
		if got := entryIDs(causes.Union([]string{firstID, secondID, thirdID})); !slices.Equal(got, []string{secondID, thirdID}) {
			t.Fatalf("union after partial resolution = %v, want remaining causes", got)
		}
		causes.Forget(secondID, thirdID)
		if len(causes.causes) != 0 {
			t.Fatalf("stored causes after complete resolution = %d, want none", len(causes.causes))
		}
		if got := causes.Union([]string{firstID, secondID, thirdID}); got != nil {
			t.Fatalf("union after complete resolution = %v, want nil", got)
		}
	})

	t.Run("clear drops every cause and a restarted store starts empty", func(t *testing.T) {
		var causes DelegateAttentionCauses
		causes.Remember(firstID, message("session-a", firstID))
		causes.Remember(secondID, message("session-b", secondID))
		causes.Clear()
		if len(causes.causes) != 0 {
			t.Fatalf("stored causes after clear = %d, want none", len(causes.causes))
		}
		if got := causes.Union([]string{firstID, secondID}); got != nil {
			t.Fatalf("union after clear = %v, want nil", got)
		}
		causes.Remember(firstID, message("session-a", firstID))
		if got := causes.Union([]string{firstID}); got == nil {
			t.Fatal("a store could not remember after clear")
		}
		restarted := &DelegateAttentionCauses{}
		if got := restarted.Union([]string{firstID, secondID}); got != nil {
			t.Fatalf("restarted store union = %v, want empty", got)
		}
	})
}
