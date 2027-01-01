package contextmgr

import (
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func foldMarkerTurn(kind schema.TurnKind, text string) schema.Turn {
	return schema.Turn{Kind: kind, Message: llm.User(text)}
}

func foldMarkersTurns(markers *FoldMarkers) []schema.Turn {
	turns, _ := markers.AssembleTranscript(nil)
	return turns
}

func foldMarkerVoice(id string) *appwire.VoicePresentationContext {
	return &appwire.VoicePresentationContext{
		Version:                1,
		DeliveryID:             "delivery-" + id,
		BindingID:              "binding",
		Epoch:                  "epoch",
		InstanceID:             "instance",
		CanonicalSourceItemID:  "source-" + id,
		OriginatingRequestID:   "request-" + id,
		FrontierID:             "frontier-" + id,
		RunGeneration:          1,
		PresentationGeneration: 2,
		GeneratedTranscript:    "transcript-" + id,
		Interrupted:            true,
		SampleRateHz:           24000,
		Items: []appwire.VoicePresentationItem{{
			ResponseID:       "response-" + id,
			ItemID:           "item-" + id,
			GeneratedSamples: 24000,
			QueuedSamples:    12000,
			PlayedSamples:    6000,
		}},
	}
}

func foldMarkerVoiceTurn(kind schema.TurnKind, text, inputID string, voice *appwire.VoicePresentationContext) schema.Turn {
	turn := foldMarkerTurn(kind, text)
	turn.VoicePresentation = voice
	turn.VoicePresentationInputID = inputID
	return turn
}

// FoldMarkers matches each compaction turn a fold reports against the
// markers its source history already carried. Source order is independent
// of callback order, and each source artifact is consumed once.
func TestFoldMarkers_MatchesSourceArtifacts(t *testing.T) {
	t.Parallel()
	source := []schema.Turn{
		foldMarkerTurn(schema.TurnCheckpoint, "checkpoint one"),
		foldMarkerTurn(schema.TurnUserInput, "ordinary"),
		foldMarkerTurn(schema.TurnSummary, "duplicate"),
		foldMarkerTurn(schema.TurnSummary, "duplicate"),
		foldMarkerTurn(schema.TurnSummary, "annotated"),
	}
	source[4].ConversationCoverageRef = "source-frontier"
	before := slices.Clone(source)
	markers := NewFoldMarkers(source)
	if got := foldMarkersTurns(markers); got != nil {
		t.Fatalf("new markers pending = %#v, want nil", got)
	}

	callbacks := []schema.Turn{
		foldMarkerTurn(schema.TurnSummary, "duplicate"),
		foldMarkerTurn(schema.TurnCheckpoint, "checkpoint one"),
		foldMarkerTurn(schema.TurnSummary, "annotated"),
		foldMarkerTurn(schema.TurnSummary, "duplicate"),
	}
	callbacks[2].ConversationCoverageRef = "source-frontier"
	for i, turn := range callbacks {
		if markers.Observe(turn) {
			t.Fatalf("callback %d matched source artifact but reported produced: %+v", i, turn)
		}
	}
	if got := foldMarkersTurns(markers); !reflect.DeepEqual(got, callbacks) {
		t.Fatalf("pending markers = %#v, want callback order %#v", got, callbacks)
	}
	if !reflect.DeepEqual(source, before) {
		t.Fatalf("source history changed while consuming artifacts: %#v", source)
	}
	if !markers.Observe(foldMarkerTurn(schema.TurnSummary, "duplicate")) {
		t.Fatal("third duplicate matched although the source carried only two")
	}

	t.Run("annotations participate in matching", func(t *testing.T) {
		t.Parallel()
		annotated := foldMarkerTurn(schema.TurnSummary, "same text")
		annotated.ConversationCoverageRef = "old-frontier"
		markers := NewFoldMarkers([]schema.Turn{annotated})
		if !markers.Observe(foldMarkerTurn(schema.TurnSummary, "same text")) {
			t.Fatal("same text with different annotation consumed the source artifact")
		}
		if markers.Observe(annotated) {
			t.Fatal("the exact annotated source artifact was not consumed")
		}
	})

	t.Run("next artifact consumed in source order", func(t *testing.T) {
		t.Parallel()
		first := foldMarkerTurn(schema.TurnSummary, "first")
		second := foldMarkerTurn(schema.TurnCheckpoint, "second")
		third := foldMarkerTurn(schema.TurnSummary, "first")
		markers := NewFoldMarkers([]schema.Turn{first, second, third})
		for i, turn := range []schema.Turn{
			foldMarkerTurn(schema.TurnCheckpoint, "second"),
			foldMarkerTurn(schema.TurnSummary, "first"),
			foldMarkerTurn(schema.TurnSummary, "first"),
		} {
			if markers.Observe(turn) {
				t.Fatalf("callback %d reported produced for a remaining source artifact", i)
			}
		}
		if !markers.Observe(foldMarkerTurn(schema.TurnSummary, "first")) {
			t.Fatal("extra summary matched after both source duplicates were consumed")
		}
	})

	t.Run("non-compaction callbacks stay pending without consuming", func(t *testing.T) {
		t.Parallel()
		source := foldMarkerTurn(schema.TurnSummary, "existing")
		markers := NewFoldMarkers([]schema.Turn{source})
		ordinary := foldMarkerTurn(schema.TurnUserInput, "ordinary")
		if markers.Observe(ordinary) {
			t.Fatal("ordinary turn reported as a produced compaction artifact")
		}
		if markers.Observe(source) {
			t.Fatal("ordinary turn consumed a source compaction artifact")
		}
		if got := foldMarkersTurns(markers); !reflect.DeepEqual(got, []schema.Turn{ordinary, source}) {
			t.Fatalf("pending = %#v, want ordinary then callback artifact", got)
		}
	})

	t.Run("nil and empty source", func(t *testing.T) {
		t.Parallel()
		for name, source := range map[string][]schema.Turn{"nil": nil, "empty": {}} {
			markers := NewFoldMarkers(source)
			if !markers.Observe(foldMarkerTurn(schema.TurnCheckpoint, "new")) {
				t.Fatalf("%s source: compaction turn did not report produced", name)
			}
		}
	})

	t.Run("source snapshot is isolated from later mutation", func(t *testing.T) {
		t.Parallel()
		artifact := foldMarkerTurn(schema.TurnSummary, "artifact")
		markers := NewFoldMarkers([]schema.Turn{artifact})
		artifact.Kind = schema.TurnUserInput
		artifact.Message = llm.User("changed")
		if markers.Observe(foldMarkerTurn(schema.TurnSummary, "artifact")) {
			t.Fatal("later source mutation changed the artifact snapshot")
		}
	})
}

func TestFoldMarkers_AssembleTranscript(t *testing.T) {
	t.Parallel()
	t.Run("summary selection", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			turns []schema.Turn
			want  string
		}{
			{name: "empty", turns: nil, want: ""},
			{name: "last summary wins", turns: []schema.Turn{
				foldMarkerTurn(schema.TurnCheckpoint, "checkpoint one"),
				foldMarkerTurn(schema.TurnSummary, "summary one"),
				foldMarkerTurn(schema.TurnSummary, "summary two"),
			}, want: "summary two"},
			{name: "summary outranks later checkpoint", turns: []schema.Turn{
				foldMarkerTurn(schema.TurnSummary, "summary one"),
				foldMarkerTurn(schema.TurnCheckpoint, "checkpoint two"),
			}, want: "summary one"},
			{name: "last checkpoint without summary", turns: []schema.Turn{
				foldMarkerTurn(schema.TurnCheckpoint, "checkpoint one"),
				foldMarkerTurn(schema.TurnUserInput, "ordinary"),
				foldMarkerTurn(schema.TurnCheckpoint, "checkpoint two"),
			}, want: "checkpoint two"},
			{name: "empty summary text does not fall through", turns: []schema.Turn{
				foldMarkerTurn(schema.TurnSummary, ""),
				foldMarkerTurn(schema.TurnCheckpoint, "checkpoint two"),
			}, want: ""},
			{name: "duplicate summary picks final", turns: []schema.Turn{
				foldMarkerTurn(schema.TurnSummary, "same"),
				foldMarkerTurn(schema.TurnSummary, "same"),
			}, want: "same"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				markers := NewFoldMarkers(nil)
				for _, turn := range tc.turns {
					markers.Observe(turn)
				}
				artifacts, summary := markers.AssembleTranscript(nil)
				if summary != tc.want {
					t.Fatalf("summary = %q, want %q", summary, tc.want)
				}
				if !reflect.DeepEqual(artifacts, tc.turns) {
					t.Fatalf("artifacts = %#v, want observed turns %#v", artifacts, tc.turns)
				}
			})
		}
	})

	t.Run("empty markers", func(t *testing.T) {
		t.Parallel()
		artifacts, summary := NewFoldMarkers(nil).AssembleTranscript(&schema.SkillCompactionReceipt{})
		if artifacts != nil || summary != "" {
			t.Fatalf("empty assembly = (%#v, %q), want (nil, empty)", artifacts, summary)
		}
	})

	t.Run("receipt attaches cloned state and selection", func(t *testing.T) {
		t.Parallel()
		inputNames := []string{"existing-skill"}
		existingState := &schema.SkillTurnState{
			Input: &schema.SkillInputRecord{OriginalText: "original", Names: inputNames},
		}
		first := foldMarkerTurn(schema.TurnSummary, "summary")
		first.SkillState = existingState
		second := foldMarkerTurn(schema.TurnCheckpoint, "checkpoint")
		markers := NewFoldMarkers(nil)
		markers.Observe(first)
		markers.Observe(second)
		receipt := &schema.SkillCompactionReceipt{
			Revision:  7,
			SessionID: "session",
			Operation: schema.SkillCompactionOperation{
				Generation: 3,
				Selection:  schema.SkillReloadSelection{State: "valid", Names: []string{"skill-a", "skill-b"}},
			},
			Phase: "published",
		}
		artifacts, summary := markers.AssembleTranscript(receipt)
		if summary != "summary" {
			t.Fatalf("summary = %q, want summary turn text", summary)
		}
		if len(artifacts) != 2 {
			t.Fatalf("artifacts = %d, want 2", len(artifacts))
		}
		if artifacts[0].SkillState == existingState || artifacts[0].SkillState == nil {
			t.Fatal("existing skill state was not cloned")
		}
		if artifacts[0].SkillState.Input == nil || artifacts[0].SkillState.Input.OriginalText != "original" {
			t.Fatalf("existing skill state input lost: %+v", artifacts[0].SkillState.Input)
		}
		for i, turn := range artifacts {
			state := turn.SkillState
			if state == nil || state.Compaction == nil {
				t.Fatalf("artifact %d has no attached compaction receipt: %+v", i, state)
			}
			if state.Compaction == receipt {
				t.Fatalf("artifact %d aliases the source receipt", i)
			}
			if got := state.Compaction; got.Revision != 7 || got.SessionID != "session" || got.Operation.Generation != 3 || got.Phase != "published" {
				t.Fatalf("artifact %d receipt = %+v", i, got)
			}
			if !slices.Equal(state.Compaction.Operation.Selection.Names, []string{"skill-a", "skill-b"}) {
				t.Fatalf("artifact %d selection names = %v", i, state.Compaction.Operation.Selection.Names)
			}
		}
		if artifacts[0].SkillState == artifacts[1].SkillState || artifacts[0].SkillState.Compaction == artifacts[1].SkillState.Compaction {
			t.Fatal("artifacts share assembled state or receipt pointers")
		}
		receipt.Operation.Selection.Names[0] = "mutated-source"
		receipt.Phase = "cancelled"
		artifacts[0].SkillState.Compaction.Operation.Selection.Names[0] = "mutated-turn"
		artifacts[0].SkillState.Compaction.Phase = "changed"
		inputNames[0] = "mutated-input"
		if got := artifacts[1].SkillState.Compaction; got.Phase != "published" || got.Operation.Selection.Names[0] != "skill-a" {
			t.Fatalf("second artifact aliased receipt or first turn: %+v", got)
		}
		if got := artifacts[0].SkillState.Input.Names[0]; got != "existing-skill" {
			t.Fatalf("input names alias caller state: %q", got)
		}
		if got := foldMarkersTurns(markers); !reflect.DeepEqual(got, artifacts) {
			t.Fatalf("pending after assembly = %#v, want returned artifacts", got)
		}
	})

	t.Run("nil receipt preserves skill state", func(t *testing.T) {
		t.Parallel()
		state := &schema.SkillTurnState{Input: &schema.SkillInputRecord{OriginalText: "original"}}
		turn := foldMarkerTurn(schema.TurnSummary, "summary")
		turn.SkillState = state
		markers := NewFoldMarkers(nil)
		markers.Observe(turn)
		artifacts, _ := markers.AssembleTranscript(nil)
		if artifacts[0].SkillState != state {
			t.Fatal("nil receipt replaced the turn's skill state")
		}
	})
}

func TestFoldMarkers_PrepareCoverage(t *testing.T) {
	t.Parallel()
	node := &schema.ConversationFrontier{ID: "frontier", BaseID: "base", AddedInputs: []string{"input"}}

	t.Run("no pending markers leaves published untouched", func(t *testing.T) {
		t.Parallel()
		published := []schema.Turn{foldMarkerTurn(schema.TurnSummary, "summary")}
		before := slices.Clone(published)
		NewFoldMarkers(nil).PrepareCoverage(node, "frontier", published)
		if !reflect.DeepEqual(published, before) {
			t.Fatalf("published changed with no pending markers: %#v", published)
		}
	})

	t.Run("final marker and matching published text receive coverage", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnCheckpoint, "earlier"))
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "last"))
		existingFrontier := &schema.ConversationFrontier{ID: "published-frontier"}
		published := []schema.Turn{
			foldMarkerTurn(schema.TurnCheckpoint, "last"),
			foldMarkerTurn(schema.TurnSummary, "other"),
			foldMarkerTurn(schema.TurnSummary, "last"),
			foldMarkerTurn(schema.TurnUserInput, "last"),
			foldMarkerTurn(schema.TurnSummary, "last"),
		}
		published[2].ConversationCoverageRef = "stale"
		published[2].ConversationFrontier = existingFrontier
		markers.PrepareCoverage(node, "frontier", published)
		pending := foldMarkersTurns(markers)
		if pending[0].ConversationCoverageRef != "" || pending[0].ConversationFrontier != nil {
			t.Fatalf("earlier marker annotated: %+v", pending[0])
		}
		if pending[1].ConversationFrontier != node || pending[1].ConversationCoverageRef != "frontier" {
			t.Fatalf("last marker coverage = (%p, %q), want node and frontier", pending[1].ConversationFrontier, pending[1].ConversationCoverageRef)
		}
		if published[0].ConversationCoverageRef != "" || published[1].ConversationCoverageRef != "" || published[3].ConversationCoverageRef != "" {
			t.Fatalf("non-matching published turns annotated: %#v", published)
		}
		for _, i := range []int{2, 4} {
			if published[i].ConversationCoverageRef != "frontier" {
				t.Fatalf("published matching turn %d coverage = %q, want frontier", i, published[i].ConversationCoverageRef)
			}
		}
		if published[2].ConversationFrontier != existingFrontier {
			t.Fatalf("published matching turn frontier changed: %+v", published[2].ConversationFrontier)
		}
	})

	t.Run("reused frontier leaves node nil", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "summary"))
		published := []schema.Turn{foldMarkerTurn(schema.TurnSummary, "summary")}
		markers.PrepareCoverage(nil, "current", published)
		if got := foldMarkersTurns(markers)[0]; got.ConversationFrontier != nil || got.ConversationCoverageRef != "current" {
			t.Fatalf("marker coverage = (%p, %q), want nil frontier and current ref", got.ConversationFrontier, got.ConversationCoverageRef)
		}
		if published[0].ConversationCoverageRef != "current" {
			t.Fatalf("published coverage = %q, want current", published[0].ConversationCoverageRef)
		}
	})

	t.Run("nil published slice", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "summary"))
		markers.PrepareCoverage(node, "frontier", nil)
		if got := foldMarkersTurns(markers)[0]; got.ConversationFrontier != node || got.ConversationCoverageRef != "frontier" {
			t.Fatalf("marker coverage = (%p, %q)", got.ConversationFrontier, got.ConversationCoverageRef)
		}
	})
}

func TestFoldMarkers_PrepareVoicePresentation(t *testing.T) {
	t.Parallel()
	t.Run("no pending markers leaves published untouched", func(t *testing.T) {
		t.Parallel()
		published := []schema.Turn{foldMarkerTurn(schema.TurnSummary, "summary")}
		before := slices.Clone(published)
		latest := foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", foldMarkerVoice("latest"))
		NewFoldMarkers(nil).PrepareVoicePresentation(latest, published)
		if !reflect.DeepEqual(published, before) {
			t.Fatalf("published changed with no pending markers: %#v", published)
		}
	})

	t.Run("nil presentation leaves markers untouched", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "summary"))
		latest := foldMarkerTurn(schema.TurnUserInput, "latest")
		latest.VoicePresentationInputID = "client:input"
		published := []schema.Turn{foldMarkerTurn(schema.TurnSummary, "summary")}
		before := slices.Clone(published)
		markers.PrepareVoicePresentation(latest, published)
		if !reflect.DeepEqual(published, before) {
			t.Fatalf("published changed without presentation evidence: %#v", published)
		}
		if got := foldMarkersTurns(markers)[0]; got.VoicePresentation != nil || got.VoicePresentationInputID != "" {
			t.Fatalf("marker got presentation without evidence: %+v", got)
		}
	})

	t.Run("surviving input or earlier marker blocks association", func(t *testing.T) {
		t.Parallel()
		for name, survivor := range map[string]schema.Turn{
			"owning input":   foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", foldMarkerVoice("survivor")),
			"earlier marker": foldMarkerVoiceTurn(schema.TurnCheckpoint, "earlier marker", "client:input", foldMarkerVoice("survivor")),
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				markers := NewFoldMarkers(nil)
				markers.Observe(foldMarkerTurn(schema.TurnSummary, "summary"))
				latest := foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", foldMarkerVoice("latest"))
				published := []schema.Turn{survivor, foldMarkerTurn(schema.TurnSummary, "summary")}
				before := slices.Clone(published)
				markers.PrepareVoicePresentation(latest, published)
				if !reflect.DeepEqual(published, before) {
					t.Fatalf("published changed while surviving association remained: %#v", published)
				}
				if got := foldMarkersTurns(markers)[0]; got.VoicePresentation != nil || got.VoicePresentationInputID != "" {
					t.Fatalf("marker annotated while surviving association remained: %+v", got)
				}
			})
		}
	})

	t.Run("copies to last pending marker and last matching published turn", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnCheckpoint, "earlier"))
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "latest"))
		latest := foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", foldMarkerVoice("latest"))
		noVoiceInput := foldMarkerTurn(schema.TurnUserInput, "latest")
		noVoiceInput.VoicePresentationInputID = "client:input"
		published := []schema.Turn{
			foldMarkerTurn(schema.TurnSummary, "latest"),
			foldMarkerTurn(schema.TurnSummary, "other"),
			foldMarkerTurn(schema.TurnCheckpoint, "latest"),
			noVoiceInput,
			foldMarkerTurn(schema.TurnSummary, "latest"),
		}
		markers.PrepareVoicePresentation(latest, published)
		pending := foldMarkersTurns(markers)
		if pending[0].VoicePresentation != nil || pending[0].VoicePresentationInputID != "" {
			t.Fatalf("earlier marker annotated: %+v", pending[0])
		}
		if pending[1].VoicePresentation == nil || pending[1].VoicePresentationInputID != "client:input" {
			t.Fatalf("last marker voice association = (%p, %q)", pending[1].VoicePresentation, pending[1].VoicePresentationInputID)
		}
		if !reflect.DeepEqual(pending[1].VoicePresentation, latest.VoicePresentation) {
			t.Fatalf("last marker voice = %+v, want %+v", pending[1].VoicePresentation, latest.VoicePresentation)
		}
		for _, i := range []int{0, 1, 2, 3} {
			if published[i].VoicePresentation != nil {
				t.Fatalf("published non-selected turn %d annotated: %+v", i, published[i])
			}
		}
		if published[4].VoicePresentation == nil || published[4].VoicePresentationInputID != "client:input" {
			t.Fatalf("last published match association = (%p, %q)", published[4].VoicePresentation, published[4].VoicePresentationInputID)
		}
		if !reflect.DeepEqual(published[4].VoicePresentation, latest.VoicePresentation) {
			t.Fatalf("published voice = %+v, want %+v", published[4].VoicePresentation, latest.VoicePresentation)
		}
	})

	t.Run("nil published slice still annotates marker", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "summary"))
		latest := foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", foldMarkerVoice("latest"))
		markers.PrepareVoicePresentation(latest, nil)
		got := foldMarkersTurns(markers)[0]
		if got.VoicePresentation == nil || got.VoicePresentationInputID != "client:input" {
			t.Fatalf("marker association = (%p, %q)", got.VoicePresentation, got.VoicePresentationInputID)
		}
	})

	t.Run("clones presentation for marker and published match", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "summary"))
		voice := foldMarkerVoice("alias")
		latest := foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", voice)
		published := []schema.Turn{foldMarkerTurn(schema.TurnSummary, "summary")}
		markers.PrepareVoicePresentation(latest, published)
		pending := foldMarkersTurns(markers)
		markerVoice := pending[0].VoicePresentation
		publishedVoice := published[0].VoicePresentation
		if markerVoice == nil || publishedVoice == nil {
			t.Fatal("presentation was not copied to marker and published match")
		}
		if markerVoice == voice || publishedVoice == voice || markerVoice == publishedVoice {
			t.Fatal("marker or published match aliases presentation evidence")
		}
		if !reflect.DeepEqual(markerVoice, voice) || !reflect.DeepEqual(publishedVoice, voice) {
			t.Fatal("copied presentation differs from source")
		}
		voice.GeneratedTranscript = "source-mutated"
		voice.Items[0].PlayedSamples = 0
		markerVoice.GeneratedTranscript = "marker-mutated"
		markerVoice.Items[0].QueuedSamples = 1
		if publishedVoice.GeneratedTranscript != "transcript-alias" || publishedVoice.Items[0].PlayedSamples != 6000 || publishedVoice.Items[0].QueuedSamples != 12000 {
			t.Fatalf("published presentation aliased source or marker: %+v", publishedVoice)
		}
		if pending[0].VoicePresentationInputID != "client:input" || published[0].VoicePresentationInputID != "client:input" || latest.VoicePresentationInputID != "client:input" {
			t.Fatal("voice presentation input identity changed")
		}
	})
}

// No-op marker work stays allocation-free as history and published slices
// grow: source scanning copies only compaction artifacts, and published
// matching allocates nothing per turn.
func TestFoldMarkers_NoOpAllocations(t *testing.T) {
	// Not parallel: AllocsPerRun changes GOMAXPROCS for its measurement.
	large := make([]schema.Turn, 1000)
	for i := range large {
		large[i] = foldMarkerTurn(schema.TurnUserInput, "ordinary")
	}
	if got := testing.AllocsPerRun(50, func() { _ = NewFoldMarkers(large) }); got > 1 {
		t.Fatalf("NewFoldMarkers on compaction-free history allocated %.2f times, want at most 1", got)
	}
	markers := NewFoldMarkers(nil)
	if got := testing.AllocsPerRun(50, func() { _ = markers.HasPending() }); got != 0 {
		t.Fatalf("HasPending allocated %.2f times, want 0", got)
	}
	published := make([]schema.Turn, 1000)
	for i := range published {
		published[i] = foldMarkerTurn(schema.TurnUserInput, "ordinary")
	}
	markers.Observe(foldMarkerTurn(schema.TurnSummary, "summary"))
	if got := testing.AllocsPerRun(50, func() { markers.PrepareCoverage(nil, "frontier", published) }); got != 0 {
		t.Fatalf("PrepareCoverage scan allocated %.2f times, want 0", got)
	}
}
