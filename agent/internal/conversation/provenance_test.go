package conversation

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestConversationProvenance_IndependentStagingKeepsFirstAttemptCoverage(t *testing.T) {
	t.Parallel()
	const sessionID = "conversation-owner"
	var state State
	state.BeginRun()
	const seedID = "seed-frontier"
	seed := schema.Turn{
		Kind: schema.TurnAssistant,
		ConversationProvenance: &schema.ConversationOutputProvenance{
			Version: 1, InstanceID: sessionID, RunGeneration: 1, RequestID: "seed-request", FrontierID: seedID,
		},
		ConversationFrontier: &schema.ConversationFrontier{ID: seedID, AddedInputs: []string{"seed-input"}},
	}
	if replacement := state.NoteTurn(seed, sessionID); replacement.Retracted != "" {
		t.Fatalf("initial frontier unexpectedly replaced a retracted node: %+v", replacement)
	}
	if got := state.resolveFrontier(seedID); !slices.Equal(got, []string{"seed-input"}) {
		t.Fatalf("seed frontier resolved to %v", got)
	}

	// The first attempt stages its own turns, including a coverage reference
	// resolved from the canonical chain.
	state.StageInputs([]schema.Turn{
		{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"first-input"}},
		{Kind: schema.TurnSummary, ConversationCoverageRef: seedID},
	}, nil)
	first := state.FreezeRequest(sessionID)
	if !slices.Equal(first.inputs, []string{"first-input", "seed-input"}) {
		t.Fatalf("first staged request inputs = %v", first.inputs)
	}

	// A later admission and a fold while the attempt runs advance the
	// canonical frontier without changing what that attempt presented.
	state.NoteTurn(schema.Turn{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"later-input"}}, sessionID)
	beforeFold := state.InputsForTurns([]schema.Turn{
		{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"first-input"}},
		{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"later-input"}},
		{Kind: schema.TurnSummary, ConversationCoverageRef: seedID},
	}, nil)
	foldNode, foldRef := state.FoldTransition(beforeFold, []schema.Turn{{Kind: schema.TurnSummary}})
	if foldNode == nil || foldNode.BaseID != seedID || foldRef != foldNode.ID ||
		!slices.Equal(foldNode.AddedInputs, []string{"first-input", "later-input"}) || len(foldNode.RemovedInputs) != 0 {
		t.Fatalf("fold transition node=%+v ref=%q", foldNode, foldRef)
	}
	state.NoteTurn(schema.Turn{Kind: schema.TurnSummary, ConversationCoverageRef: foldRef, ConversationFrontier: foldNode}, sessionID)
	if got := state.resolveFrontier(foldRef); !slices.Equal(got, []string{"first-input", "later-input", "seed-input"}) {
		t.Fatalf("fold frontier resolved to %v", got)
	}

	// The first attempt still resolves to its actual input IDs, not the later
	// input admitted while it ran.
	firstNode, firstOutput := state.OutputForRequest(first)
	if firstNode == nil || firstNode.BaseID != foldRef || firstOutput.FrontierID != firstNode.ID ||
		len(firstNode.AddedInputs) != 0 || !slices.Equal(firstNode.RemovedInputs, []string{"later-input"}) {
		t.Fatalf("first attempt transition node=%+v output=%+v", firstNode, firstOutput)
	}
	state.NoteTurn(schema.Turn{Kind: schema.TurnAssistant, ConversationProvenance: firstOutput, ConversationFrontier: firstNode}, sessionID)

	// A second request stages independently and cannot rewrite the first
	// attempt's frozen inputs or resolved coverage.
	state.BeginRun()
	state.StageInputs([]schema.Turn{
		{Kind: schema.TurnUserInput, ConversationInputIDs: []string{"later-input"}},
		{Kind: schema.TurnSummary, ConversationCoverageRef: firstNode.ID},
	}, nil)
	second := state.FreezeRequest(sessionID)
	if !slices.Equal(first.inputs, []string{"first-input", "seed-input"}) {
		t.Fatalf("staging later request changed first attempt inputs: %v", first.inputs)
	}
	if !slices.Equal(second.inputs, []string{"first-input", "later-input", "seed-input"}) {
		t.Fatalf("second staged request inputs = %v", second.inputs)
	}
	if second.provenance.RunGeneration <= first.provenance.RunGeneration || second.provenance.RequestID == first.provenance.RequestID {
		t.Fatalf("distinct requests shared provenance identity: first=%+v second=%+v", first.provenance, second.provenance)
	}
	snapshot := state.SnapshotState(sessionID, mutationstore.Snapshot{})
	covered, ok := appwire.ResolveConversationFrontier(snapshot, firstOutput.FrontierID)
	if !ok || !slices.Equal(covered, first.inputs) {
		t.Fatalf("first attempt resolved coverage = %v, ok=%t, want %v", covered, ok, first.inputs)
	}
	if got := state.resolveFrontier(firstNode.ID); !slices.Equal(got, []string{"first-input", "seed-input"}) {
		t.Fatalf("first attempt frontier changed after independent staging: %v", got)
	}
}
