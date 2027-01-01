package conversation

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestClientMutationSteeringOrigins_ReadsCommittedJournalProvenance(t *testing.T) {
	t.Parallel()
	const sessionID = "conversation-steering-origins"
	stateDir := t.TempDir()
	store, err := mutationstore.New(afero.NewOsFs(), stateDir, sessionID, mutationstore.Faults{})
	if err != nil {
		t.Fatal(err)
	}

	if got := ClientMutationSteeringOrigins(nil); got != nil {
		t.Fatalf("nil store origins = %#v, want nil", got)
	}
	if got := ClientMutationSteeringOrigins(store); got != nil {
		t.Fatalf("empty journal origins = %#v, want nil", got)
	}

	record := func(id, method, kind string) mutationstore.Record {
		return mutationstore.Record{
			ClientMutationID:  id,
			Method:            method,
			SteeringKind:      kind,
			PayloadHash:       "payload-" + id,
			OperationState:    mutationstore.OperationTerminal,
			ExecutionState:    "incorporated",
			ProjectionState:   appwire.MutationProjectionReflected,
			AttemptGeneration: 1,
		}
	}
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.Journal["cm-note-method"] = record("cm-note-method", mutationstore.MethodNotesHumanSet, "")
		snapshot.Journal["cm-typed-steer"] = record("cm-typed-steer", mutationstore.MethodSteer, "")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	want := map[string]SteeringOrigin{
		"cm-note-method": {Method: mutationstore.MethodNotesHumanSet},
		"cm-typed-steer": {Method: mutationstore.MethodSteer},
	}
	if got := ClientMutationSteeringOrigins(store); !maps.Equal(got, want) {
		t.Fatalf("journal origins = %#v, want %#v", got, want)
	}

	// A record that persisted both fields keeps the recorded kind as well as
	// the writing method, even when they disagree, and a reopened store reads
	// the same committed generation.
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.Journal["cm-kind-and-method"] = record("cm-kind-and-method", mutationstore.MethodSteer, events.SteeringKindHumanNote)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want["cm-kind-and-method"] = SteeringOrigin{Kind: events.SteeringKindHumanNote, Method: mutationstore.MethodSteer}
	reopened, err := mutationstore.New(afero.NewOsFs(), stateDir, sessionID, mutationstore.Faults{})
	if err != nil {
		t.Fatal(err)
	}
	origins := ClientMutationSteeringOrigins(reopened)
	if !maps.Equal(origins, want) {
		t.Fatalf("reloaded journal origins = %#v, want %#v", origins, want)
	}

	recorded := SteeringOriginForTurn(schema.Turn{ClientMutationID: "cm-kind-and-method"}, origins)
	if recorded.Kind != events.SteeringKindHumanNote || !recorded.IsHumanNoteSteer("ordinary steer") {
		t.Fatalf("recorded kind did not decide note origin over method: %#v", recorded)
	}
	steer := SteeringOriginForTurn(schema.Turn{ClientMutationID: "cm-typed-steer"}, origins)
	if steer.Method != mutationstore.MethodSteer || steer.IsHumanNoteSteer(HumanNoteSteerPrefix+" text") {
		t.Fatalf("recorded steer method did not decide ordinary steering: %#v", steer)
	}
}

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

func TestTranscriptAuthorshipFromInputActor(t *testing.T) {
	t.Parallel()
	zero := schema.SessionActor{}
	if got := TurnActor(zero); got != nil {
		t.Fatalf("zero actor pointer = %+v, want nil", got)
	}
	actor := schema.SessionActor{Kind: "agent", ManagerRef: "manager", AgentRef: "parent", AgentSessionID: "parent-session"}
	pointer := TurnActor(actor)
	if pointer == nil || *pointer != actor {
		t.Fatalf("turn actor = %+v, want %+v", pointer, actor)
	}
	pointer.AgentSessionID = "changed"
	if actor.AgentSessionID != "parent-session" {
		t.Fatal("turn actor pointer aliases the input actor")
	}

	tests := []struct {
		name           string
		actor          schema.SessionActor
		wantActor      *schema.SessionActor
		wantAuthorKind schema.TranscriptAuthorKind
		wantSessionID  string
	}{
		{
			name:           "zero actor",
			actor:          schema.SessionActor{},
			wantActor:      nil,
			wantAuthorKind: schema.TranscriptAuthorHuman,
		},
		{
			name:           "human actor",
			actor:          schema.SessionActor{Kind: "human"},
			wantActor:      &schema.SessionActor{Kind: "human"},
			wantAuthorKind: schema.TranscriptAuthorHuman,
		},
		{
			name:           "manager actor",
			actor:          schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"},
			wantActor:      &schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"},
			wantAuthorKind: schema.TranscriptAuthorHuman,
		},
		{
			name:           "agent actor",
			actor:          schema.SessionActor{Kind: "agent", AgentRef: "local:parent", AgentSessionID: "parent-session"},
			wantActor:      &schema.SessionActor{Kind: "agent", AgentRef: "local:parent", AgentSessionID: "parent-session"},
			wantAuthorKind: schema.TranscriptAuthorAgent,
			wantSessionID:  "parent-session",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			turn := schema.Turn{
				Actor:      &schema.SessionActor{Kind: "stale"},
				Authorship: &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}, Inherited: true},
			}
			SetInputAuthor(&turn, tt.actor)
			if !reflect.DeepEqual(turn.Actor, tt.wantActor) {
				t.Fatalf("turn actor = %+v, want %+v", turn.Actor, tt.wantActor)
			}
			if turn.Authorship == nil {
				t.Fatal("turn authorship is nil")
			}
			if turn.Authorship.Author.Kind != tt.wantAuthorKind || turn.Authorship.Author.SessionID != tt.wantSessionID || turn.Authorship.Inherited || turn.Authorship.Author.OwnerSessionID != "" || turn.Authorship.Author.DelegateID != "" || turn.Authorship.Author.DelegateName != "" {
				t.Fatalf("turn authorship = %+v", turn.Authorship)
			}
		})
	}
}

func TestConversationProvenance_VoicePresentationAttachClonesOwnership(t *testing.T) {
	t.Parallel()
	existing := &appwire.VoicePresentationContext{DeliveryID: "existing"}
	turn := schema.Turn{VoicePresentation: existing, VoicePresentationInputID: "client:existing"}
	AttachVoicePresentation(&turn, nil, "ignored")
	if turn.VoicePresentation != existing || turn.VoicePresentationInputID != "client:existing" {
		t.Fatalf("nil presentation changed the turn: %+v", turn)
	}
	evidence := &appwire.VoicePresentationContext{
		Version:             1,
		DeliveryID:          "delivery",
		InstanceID:          "instance",
		GeneratedTranscript: "opaque-voice-transcript",
		Items:               []appwire.VoicePresentationItem{{ResponseID: "response", ItemID: "item", GeneratedSamples: 24000, QueuedSamples: 12000, PlayedSamples: 6000}},
	}
	want := appwire.CloneVoicePresentation(evidence)
	AttachVoicePresentation(&turn, evidence, "mutation-719")
	if turn.VoicePresentationInputID != "client:mutation-719" {
		t.Fatalf("association input id = %q", turn.VoicePresentationInputID)
	}
	if turn.VoicePresentation == evidence || !reflect.DeepEqual(turn.VoicePresentation, want) {
		t.Fatalf("attached presentation = %+v", turn.VoicePresentation)
	}
	evidence.Items[0].PlayedSamples = 0
	evidence.GeneratedTranscript = "changed"
	if !reflect.DeepEqual(turn.VoicePresentation, want) {
		t.Fatal("turn aliased caller presentation evidence")
	}
	turn.VoicePresentation.Items[0].QueuedSamples = 1
	if evidence.Items[0].QueuedSamples == 1 {
		t.Fatal("caller evidence aliased the turn's presentation")
	}
}

func TestConversationProvenance_VoicePresentationLatestScansBackwards(t *testing.T) {
	t.Parallel()
	if got := LatestVoicePresentationTurn(nil); got.Kind != "" || got.VoicePresentation != nil || got.VoicePresentationInputID != "" {
		t.Fatalf("empty history returned %+v", got)
	}
	older := &appwire.VoicePresentationContext{DeliveryID: "older"}
	newer := &appwire.VoicePresentationContext{DeliveryID: "newer"}
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, VoicePresentation: older, VoicePresentationInputID: "client:older"},
		{Kind: schema.TurnAssistant},
		{Kind: schema.TurnSummary, VoicePresentation: newer, VoicePresentationInputID: "client:newer"},
		{Kind: schema.TurnSteering},
		{Kind: schema.TurnCheckpoint},
	}
	got := LatestVoicePresentationTurn(history)
	if got.Kind != schema.TurnSummary || got.VoicePresentation != newer || got.VoicePresentationInputID != "client:newer" {
		t.Fatalf("latest association = %+v", got)
	}
	history[2] = schema.Turn{Kind: schema.TurnSummary, VoicePresentationInputID: "client:newer"}
	got = LatestVoicePresentationTurn(history)
	if got.Kind != schema.TurnUserInput || got.VoicePresentation != older || got.VoicePresentationInputID != "client:older" {
		t.Fatalf("backward association = %+v", got)
	}
}

func TestConversationProvenance_VoicePresentationCopyClonesAssociation(t *testing.T) {
	t.Parallel()
	sourceEvidence := &appwire.VoicePresentationContext{
		DeliveryID: "source",
		Items:      []appwire.VoicePresentationItem{{ResponseID: "response", ItemID: "item"}},
	}
	source := schema.Turn{VoicePresentation: sourceEvidence, VoicePresentationInputID: "client:source"}
	destination := schema.Turn{
		VoicePresentation:        &appwire.VoicePresentationContext{DeliveryID: "old"},
		VoicePresentationInputID: "client:old",
	}
	CopyVoicePresentationAssociation(&destination, source)
	if destination.VoicePresentationInputID != "client:source" || !reflect.DeepEqual(destination.VoicePresentation, sourceEvidence) {
		t.Fatalf("copied association = %+v", destination)
	}
	if destination.VoicePresentation == sourceEvidence {
		t.Fatal("copied presentation aliased the source")
	}
	sourceEvidence.Items[0].ResponseID = "changed"
	if destination.VoicePresentation.Items[0].ResponseID == "changed" {
		t.Fatal("destination aliased source presentation items")
	}
	CopyVoicePresentationAssociation(&destination, schema.Turn{})
	if destination.VoicePresentation != nil || destination.VoicePresentationInputID != "" {
		t.Fatalf("empty source did not clear association: %+v", destination)
	}
}
