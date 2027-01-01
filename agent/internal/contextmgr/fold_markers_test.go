package contextmgr

import (
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func foldMarkerTurn(kind schema.TurnKind, text string) schema.Turn {
	return schema.Turn{Kind: kind, Message: llm.User(text)}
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
	if got := markers.Pending(); got != nil {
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
	if got := markers.Pending(); !reflect.DeepEqual(got, callbacks) {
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
		if got := markers.Pending(); !reflect.DeepEqual(got, []schema.Turn{ordinary, source}) {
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
		if got := markers.Pending(); !reflect.DeepEqual(got, artifacts) {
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
		pending := markers.Pending()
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
		if got := markers.Pending()[0]; got.ConversationFrontier != nil || got.ConversationCoverageRef != "current" {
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
		if got := markers.Pending()[0]; got.ConversationFrontier != node || got.ConversationCoverageRef != "frontier" {
			t.Fatalf("marker coverage = (%p, %q)", got.ConversationFrontier, got.ConversationCoverageRef)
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
	if got := testing.AllocsPerRun(50, func() { _ = markers.Pending() }); got != 0 {
		t.Fatalf("Pending allocated %.2f times, want 0", got)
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
