package contextmgr

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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

// FoldMarkers matches each compaction turn a fold reports against the one
// compaction marker its source history retains, and keeps unmatched callback
// turns as new markers in callback order.
func TestFoldMarkers_MatchesSourceArtifacts(t *testing.T) {
	t.Parallel()
	source := []schema.Turn{
		foldMarkerTurn(schema.TurnSummary, "existing"),
		foldMarkerTurn(schema.TurnUserInput, "ordinary"),
	}
	before := slices.Clone(source)
	markers := NewFoldMarkers(source)
	if got := foldMarkersTurns(markers); got != nil {
		t.Fatalf("new markers pending = %#v, want nil", got)
	}

	callbacks := []schema.Turn{
		foldMarkerTurn(schema.TurnCheckpoint, "new checkpoint"),
		foldMarkerTurn(schema.TurnSummary, "existing"),
	}
	if !markers.Observe(callbacks[0]) {
		t.Fatalf("new checkpoint reported retained: %+v", callbacks[0])
	}
	if markers.Observe(callbacks[1]) {
		t.Fatalf("summary matching source artifact reported produced: %+v", callbacks[1])
	}
	if got := foldMarkersTurns(markers); !reflect.DeepEqual(got, callbacks) {
		t.Fatalf("pending markers = %#v, want callback order %#v", got, callbacks)
	}
	if !reflect.DeepEqual(source, before) {
		t.Fatalf("source history changed while consuming artifacts: %#v", source)
	}

	t.Run("annotations participate in matching", func(t *testing.T) {
		t.Parallel()
		annotated := foldMarkerTurn(schema.TurnSummary, "same text")
		annotated.ConversationCoverageRef = "old-frontier"
		refreshed := NewFoldMarkers([]schema.Turn{annotated})
		if refreshed.Observe(annotated) {
			t.Fatal("the exact annotated source artifact was not consumed")
		}
		if got := foldMarkersTurns(refreshed); !reflect.DeepEqual(got, []schema.Turn{annotated}) {
			t.Fatalf("pending refreshed marker = %#v, want the annotated turn", got)
		}
		markers := NewFoldMarkers([]schema.Turn{annotated})
		callbacks := []schema.Turn{
			foldMarkerTurn(schema.TurnCheckpoint, "new checkpoint"),
			foldMarkerTurn(schema.TurnSummary, "same text"),
		}
		if !markers.Observe(callbacks[0]) {
			t.Fatal("new checkpoint reported retained")
		}
		if !markers.Observe(callbacks[1]) {
			t.Fatal("same text with different annotation consumed the source artifact")
		}
		if got := foldMarkersTurns(markers); !reflect.DeepEqual(got, callbacks) {
			t.Fatalf("pending = %#v, want callback order %#v", got, callbacks)
		}
	})

	t.Run("retained marker consumed before a new marker", func(t *testing.T) {
		t.Parallel()
		source := []schema.Turn{
			foldMarkerTurn(schema.TurnCheckpoint, "second"),
			foldMarkerTurn(schema.TurnUserInput, "ordinary"),
		}
		before := slices.Clone(source)
		markers := NewFoldMarkers(source)
		callbacks := []schema.Turn{
			foldMarkerTurn(schema.TurnCheckpoint, "second"),
			foldMarkerTurn(schema.TurnSummary, "first"),
		}
		if markers.Observe(callbacks[0]) {
			t.Fatal("retained checkpoint reported produced")
		}
		if !markers.Observe(callbacks[1]) {
			t.Fatal("new summary did not report produced")
		}
		if got := foldMarkersTurns(markers); !reflect.DeepEqual(got, callbacks) {
			t.Fatalf("pending = %#v, want callback order %#v", got, callbacks)
		}
		if !reflect.DeepEqual(source, before) {
			t.Fatalf("source history changed: %#v", source)
		}
	})

	t.Run("ordinary source turns stay ignored", func(t *testing.T) {
		t.Parallel()
		source := []schema.Turn{foldMarkerTurn(schema.TurnUserInput, "ordinary")}
		before := slices.Clone(source)
		markers := NewFoldMarkers(source)
		callbacks := []schema.Turn{
			foldMarkerTurn(schema.TurnCheckpoint, "new checkpoint"),
			foldMarkerTurn(schema.TurnSummary, "new summary"),
		}
		for i, callback := range callbacks {
			if !markers.Observe(callback) {
				t.Fatalf("new callback %d did not report produced", i)
			}
		}
		if got := foldMarkersTurns(markers); !reflect.DeepEqual(got, callbacks) {
			t.Fatalf("pending = %#v, want callback order %#v", got, callbacks)
		}
		if !reflect.DeepEqual(source, before) {
			t.Fatalf("ordinary source changed: %#v", source)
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
			{name: "single checkpoint", turns: []schema.Turn{
				foldMarkerTurn(schema.TurnCheckpoint, "checkpoint one"),
			}, want: "checkpoint one"},
			{name: "single summary", turns: []schema.Turn{
				foldMarkerTurn(schema.TurnSummary, "summary one"),
			}, want: "summary one"},
			{name: "checkpoint then summary", turns: []schema.Turn{
				foldMarkerTurn(schema.TurnCheckpoint, "checkpoint one"),
				foldMarkerTurn(schema.TurnSummary, "summary one"),
			}, want: "summary one"},
			{name: "empty summary text does not fall through", turns: []schema.Turn{
				foldMarkerTurn(schema.TurnCheckpoint, "checkpoint two"),
				foldMarkerTurn(schema.TurnSummary, ""),
			}, want: ""},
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
		first := foldMarkerTurn(schema.TurnCheckpoint, "checkpoint")
		first.SkillState = existingState
		second := foldMarkerTurn(schema.TurnSummary, "summary")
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
			foldMarkerTurn(schema.TurnSummary, "last"),
			foldMarkerTurn(schema.TurnUserInput, "last"),
			foldMarkerTurn(schema.TurnAssistant, "other"),
		}
		published[0].ConversationCoverageRef = "stale"
		published[0].ConversationFrontier = existingFrontier
		markers.PrepareCoverage(node, "frontier", published)
		pending := foldMarkersTurns(markers)
		if pending[0].ConversationCoverageRef != "" || pending[0].ConversationFrontier != nil {
			t.Fatalf("earlier marker annotated: %+v", pending[0])
		}
		if pending[1].ConversationFrontier != node || pending[1].ConversationCoverageRef != "frontier" {
			t.Fatalf("last marker coverage = (%p, %q), want node and frontier", pending[1].ConversationFrontier, pending[1].ConversationCoverageRef)
		}
		if published[0].ConversationCoverageRef != "frontier" {
			t.Fatalf("published matching turn coverage = %q, want frontier", published[0].ConversationCoverageRef)
		}
		if published[0].ConversationFrontier != existingFrontier {
			t.Fatalf("published matching turn frontier changed: %+v", published[0].ConversationFrontier)
		}
		if published[1].ConversationCoverageRef != "" || published[1].ConversationFrontier != nil || published[2].ConversationCoverageRef != "" || published[2].ConversationFrontier != nil {
			t.Fatalf("non-matching published turns annotated: %#v", published)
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
		latest := schema.Turn{}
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

	t.Run("surviving input blocks association", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "summary"))
		latest := foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", foldMarkerVoice("latest"))
		survivor := foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", foldMarkerVoice("survivor"))
		published := []schema.Turn{foldMarkerTurn(schema.TurnSummary, "summary"), survivor}
		before := slices.Clone(published)
		markers.PrepareVoicePresentation(latest, published)
		if !reflect.DeepEqual(published, before) {
			t.Fatalf("published changed while surviving association remained: %#v", published)
		}
		if got := foldMarkersTurns(markers)[0]; got.VoicePresentation != nil || got.VoicePresentationInputID != "" {
			t.Fatalf("marker annotated while surviving association remained: %+v", got)
		}
	})

	t.Run("copies to last pending marker and matching published turn", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnCheckpoint, "earlier"))
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "latest"))
		latest := foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", foldMarkerVoice("latest"))
		published := []schema.Turn{
			foldMarkerTurn(schema.TurnSummary, "latest"),
			foldMarkerTurn(schema.TurnUserInput, "latest"),
			foldMarkerTurn(schema.TurnAssistant, "other"),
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
		if published[1].VoicePresentation != nil || published[2].VoicePresentation != nil {
			t.Fatalf("published non-selected turn annotated: %#v", published)
		}
		if published[0].VoicePresentation == nil || published[0].VoicePresentationInputID != "client:input" {
			t.Fatalf("published match association = (%p, %q)", published[0].VoicePresentation, published[0].VoicePresentationInputID)
		}
		if !reflect.DeepEqual(published[0].VoicePresentation, latest.VoicePresentation) {
			t.Fatalf("published voice = %+v, want %+v", published[0].VoicePresentation, latest.VoicePresentation)
		}
	})

	t.Run("clones presentation for marker and published match", func(t *testing.T) {
		t.Parallel()
		markers := NewFoldMarkers(nil)
		markers.Observe(foldMarkerTurn(schema.TurnCheckpoint, "earlier"))
		markers.Observe(foldMarkerTurn(schema.TurnSummary, "summary"))
		voice := foldMarkerVoice("alias")
		latest := foldMarkerVoiceTurn(schema.TurnUserInput, "latest", "client:input", voice)
		published := []schema.Turn{foldMarkerTurn(schema.TurnSummary, "summary")}
		markers.PrepareVoicePresentation(latest, published)
		pending := foldMarkersTurns(markers)
		if pending[0].VoicePresentation != nil || pending[0].VoicePresentationInputID != "" {
			t.Fatalf("earlier marker annotated: %+v", pending[0])
		}
		markerVoice := pending[1].VoicePresentation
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
		if pending[1].VoicePresentationInputID != "client:input" || published[0].VoicePresentationInputID != "client:input" || latest.VoicePresentationInputID != "client:input" {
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

func writeStreamFixtureTranscript(t *testing.T, dir, sessionID string, turns []schema.Turn) (string, []transcript.Record) {
	t.Helper()
	path := schema.SessionTranscriptPath(dir, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir transcript dir: %v", err)
	}
	w, err := transcript.NewWriterNoSync(path, transcript.Header{
		SessionID: sessionID,
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("NewWriterNoSync: %v", err)
	}
	records := make([]transcript.Record, 0, len(turns))
	for _, turn := range turns {
		rec, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered})
		if err != nil {
			_ = w.Close()
			t.Fatalf("Record: %v", err)
		}
		records = append(records, rec)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return path, records
}

func referenceRetainedFoldReplayTail(entries []transcript.Entry, folded []schema.Turn) []schema.Turn {
	type key struct {
		kind, mutation string
		timestamp      time.Time
	}
	keyOf := func(turn schema.Turn) key {
		return key{string(turn.Kind), turn.ClientMutationID, turn.Timestamp.Round(0).UTC()}
	}
	candidates := make(map[key][]int)
	for i, entry := range entries {
		if entry.Turn.OriginalOrdinal == nil {
			k := keyOf(entry.Turn)
			candidates[k] = append(candidates[k], i)
		}
	}
	used := make(map[uint64]bool)
	for _, turn := range folded {
		if turn.OriginalOrdinal != nil {
			used[*turn.OriginalOrdinal] = true
		}
	}
	var tail []schema.Turn
	for _, live := range slices.Backward(folded) {
		if live.Kind.TranscriptOnly() || live.Kind.IsCompaction() {
			continue
		}
		ordinal := -1
		if live.OriginalOrdinal != nil {
			if *live.OriginalOrdinal < uint64(len(entries)) {
				ordinal = int(*live.OriginalOrdinal)
			}
		} else {
			k := keyOf(live)
			matches := candidates[k]
			for len(matches) > 0 {
				last := matches[len(matches)-1]
				matches = matches[:len(matches)-1]
				if !used[uint64(last)] {
					ordinal = last
					break
				}
			}
			candidates[k] = matches
		}
		if ordinal >= 0 {
			original := uint64(ordinal)
			used[original] = true
			persisted := entries[ordinal].Turn
			persisted.OriginalOrdinal = &original
			tail = append(tail, persisted)
		}
	}
	slices.Reverse(tail)
	return tail
}

type turnIdentity struct {
	ordinal uint64
	text    string
}

func turnIdentities(turns []schema.Turn) []turnIdentity {
	out := make([]turnIdentity, 0, len(turns))
	for _, t := range turns {
		var ord uint64
		if t.OriginalOrdinal != nil {
			ord = *t.OriginalOrdinal
		}
		out = append(out, turnIdentity{ordinal: ord, text: t.Message.Text()})
	}
	return out
}

func TestSelectFoldReplayEntries_RetainedTailParity(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	nonUTC := base.In(time.FixedZone("UTC+2", 2*3600))
	ord2 := uint64(2)
	ord3 := uint64(3)
	ord5 := uint64(5)
	ord999 := uint64(999)

	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("dup-0"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-1"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-2-explicit"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-3-reserved-by-summary"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-4-newest"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("explicit-5"), Timestamp: base.Add(time.Second), ClientMutationID: "m-exp"},
		{Kind: schema.TurnUserInput, Message: llm.User("copy-ignored-for-fallback"), Timestamp: base, ClientMutationID: "m-dup", OriginalOrdinal: &ord2},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-7-oldest-evicted"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-8-kept"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-9-kept"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
	}

	dir := t.TempDir()
	path, _ := writeStreamFixtureTranscript(t, dir, "parity-retained", turns)
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, dir)
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}

	folded := []schema.Turn{
		// Compaction turn with explicit OriginalOrdinal reserves ordinal 3 against fallback matching.
		{Kind: schema.TurnSummary, Message: llm.Assistant("summary"), OriginalOrdinal: &ord3},
		// Transcript-only turn is skipped in output.
		{Kind: schema.TurnReopen, Message: llm.User("reopen")},
		// Out-of-range explicit ordinal is ignored.
		{Kind: schema.TurnUserInput, Message: llm.User("missing"), OriginalOrdinal: &ord999},
		// Two fallback matches for m-dup must pick ordinals 4 and 1 (skipping reserved 2 and 3, evicting 0).
		{Kind: schema.TurnUserInput, Message: llm.User("live-dup-a"), Timestamp: nonUTC, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("live-dup-b"), Timestamp: base, ClientMutationID: "m-dup"},
		// Explicit ordinal 2 also matches m-dup and is returned separately.
		{Kind: schema.TurnUserInput, Message: llm.User("live-explicit-2"), Timestamp: base, ClientMutationID: "m-dup", OriginalOrdinal: &ord2},
		// Duplicate explicit references to ordinal 5 both survive in order.
		{Kind: schema.TurnUserInput, Message: llm.User("live-explicit-5a"), OriginalOrdinal: &ord5},
		{Kind: schema.TurnUserInput, Message: llm.User("live-explicit-5b"), OriginalOrdinal: &ord5},
		// Ring eviction: 3 candidates for m-ring, 2 needed -> keep 9 and 8, drop 7.
		{Kind: schema.TurnUserInput, Message: llm.User("live-ring-a"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
		{Kind: schema.TurnUserInput, Message: llm.User("live-ring-b"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
	}

	want := referenceRetainedFoldReplayTail(entries, folded)
	sel, err := SelectFoldReplayEntries(context.Background(), path, dir, nil, folded, nil)
	if err != nil {
		t.Fatalf("SelectFoldReplayEntries: %v", err)
	}
	if !slices.Equal(turnIdentities(sel.RetainedTail), turnIdentities(want)) {
		t.Fatalf("retained tail mismatch:\n got:  %+v\n want: %+v", turnIdentities(sel.RetainedTail), turnIdentities(want))
	}
	if sel.PendingAsk != nil {
		t.Fatalf("expected nil pendingAsk when no IDs requested, got %d turns", len(sel.PendingAsk))
	}
}

func TestSelectFoldReplayEntries_PendingAskAndPairTail(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 2, 1, 13, 0, 0, 0, time.UTC)
	ord1 := uint64(1)
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("before"), Timestamp: base},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("ask-a"), TurnID: "pending-a", Timestamp: base.Add(time.Second)},
		{Kind: schema.TurnToolResults, Message: llm.User("res-a"), TurnID: "pending-a", Timestamp: base.Add(2 * time.Second)},
		{Kind: schema.TurnSummary, Message: llm.Assistant("mid-summary"), Timestamp: base.Add(3 * time.Second)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("ask-a-copy"), TurnID: "pending-a", OriginalOrdinal: &ord1, Timestamp: base.Add(4 * time.Second)},
		{Kind: schema.TurnReopen, Message: llm.User("reopen-only"), TurnID: "pending-b", Timestamp: base.Add(5 * time.Second)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("ask-b"), TurnID: "pending-b", Timestamp: base.Add(6 * time.Second)},
		{Kind: schema.TurnToolResults, Message: llm.User("res-only"), TurnID: "tool-only", Timestamp: base.Add(7 * time.Second)},
		{Kind: schema.TurnUserInput, Message: llm.User("pair-recorded"), Timestamp: base.Add(8 * time.Second)},
	}

	dir := t.TempDir()
	path, recs := writeStreamFixtureTranscript(t, dir, "parity-ask-pair", turns)

	var rec conversation.Recorder
	rec.LogPair(turns[8])
	rec.BeginWrite()
	rec.NoteRecord(recs[8])
	rec.SettlePair()
	rec.LogPair(schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("unrecorded-held")})
	rec.LogPair(schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("discarded")})
	rec.BeginWrite()
	rec.DiscardPair()
	pairTail := rec.Tail(0)

	sel, err := SelectFoldReplayEntries(context.Background(), path, dir, pairTail, nil, []string{"pending-b", "pending-a", "pending-a"})
	if err != nil {
		t.Fatalf("SelectFoldReplayEntries: %v", err)
	}
	var gotAsk []uint64
	for _, turn := range sel.PendingAsk {
		if turn.OriginalOrdinal == nil {
			t.Fatal("pending ask turn missing OriginalOrdinal")
		}
		gotAsk = append(gotAsk, *turn.OriginalOrdinal)
	}
	if !slices.Equal(gotAsk, []uint64{1, 2, 6, 7, 8}) {
		t.Fatalf("pendingAsk ordinals = %v, want [1 2 6 7 8]", gotAsk)
	}
	if got, ok := sel.PairEntries[recs[8].Ordinal]; !ok || got.Message.Text() != "pair-recorded" {
		t.Fatalf("pairEntries[%d] = (%v, %q), want pair-recorded", recs[8].Ordinal, ok, got.Message.Text())
	}
	if len(sel.PairEntries) != 1 {
		t.Fatalf("len(pairEntries) = %d, want 1", len(sel.PairEntries))
	}

	// Missing pending ask source (including TurnID with only TurnToolResults and no TurnAssistant) is refused.
	if _, err := SelectFoldReplayEntries(context.Background(), path, dir, nil, nil, []string{"missing-id"}); !errors.Is(err, ErrPendingAskSourceMissing) {
		t.Fatalf("missing pending ask err = %v, want %v", err, ErrPendingAskSourceMissing)
	}
	if _, err := SelectFoldReplayEntries(context.Background(), path, dir, nil, nil, []string{"tool-only"}); !errors.Is(err, ErrPendingAskSourceMissing) {
		t.Fatalf("tool-only pending ask err = %v, want %v", err, ErrPendingAskSourceMissing)
	}

	// Missing recorded pair ordinal is refused.
	var missingRec conversation.Recorder
	missingRec.LogPair(schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("ghost")})
	missingRec.BeginWrite()
	missingRec.NoteRecord(transcript.Record{Recorded: true, Ordinal: uint64(len(turns))})
	missingRec.SettlePair()
	if _, err := SelectFoldReplayEntries(context.Background(), path, dir, missingRec.Tail(0), nil, nil); !errors.Is(err, ErrFoldPairEntryMissing) {
		t.Fatalf("missing pair entry err = %v, want %v", err, ErrFoldPairEntryMissing)
	}
}

func TestHasNewPendingAskID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		before, after []string
		want          bool
	}{
		{name: "unchanged", before: []string{"a", "b"}, after: []string{"a", "b"}},
		{name: "added", before: []string{"a"}, after: []string{"a", "b"}, want: true},
		{name: "replaced", before: []string{"a"}, after: []string{"b"}, want: true},
		{name: "removed only", before: []string{"a", "b"}, after: []string{"a"}},
		{name: "empty before", after: []string{"a"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := HasNewPendingAskID(tc.before, tc.after); got != tc.want {
				t.Fatalf("HasNewPendingAskID(%q, %q) = %v, want %v", tc.before, tc.after, got, tc.want)
			}
		})
	}
}

func TestMergeFoldReplayTail(t *testing.T) {
	t.Parallel()
	turns := func(ordinals ...uint64) []schema.Turn {
		out := make([]schema.Turn, 0, len(ordinals))
		for _, ordinal := range ordinals {
			ord := ordinal
			out = append(out, schema.Turn{OriginalOrdinal: &ord})
		}
		return out
	}
	for _, tc := range []struct {
		name       string
		retained   []uint64
		pending    []uint64
		concurrent []uint64
		want       []uint64
	}{
		{
			name:     "pending goes before its next shared retained record or at the end",
			retained: []uint64{4, 2, 6},
			pending:  []uint64{1, 2, 3, 4, 5, 6, 7},
			want:     []uint64{3, 4, 1, 2, 5, 6, 7},
		},
		{
			name:       "concurrent pairs stay out of the pre-steering tail",
			retained:   []uint64{4, 2, 6},
			pending:    []uint64{1, 2, 3, 4, 5, 6, 7},
			concurrent: []uint64{2, 5},
			want:       []uint64{1, 3, 4, 6, 7},
		},
		{
			name:     "duplicate retained records collapse to one",
			retained: []uint64{3, 3, 1},
			pending:  []uint64{2, 3},
			want:     []uint64{2, 3, 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			concurrent := make(map[uint64]bool, len(tc.concurrent))
			for _, ordinal := range tc.concurrent {
				concurrent[ordinal] = true
			}
			got := MergeFoldReplayTail(turns(tc.retained...), turns(tc.pending...), concurrent)
			gotOrdinals := make([]uint64, 0, len(got))
			for _, turn := range got {
				if turn.OriginalOrdinal == nil {
					t.Fatalf("merged turn has no original ordinal: %+v", turn)
				}
				gotOrdinals = append(gotOrdinals, *turn.OriginalOrdinal)
			}
			if !slices.Equal(gotOrdinals, tc.want) {
				t.Fatalf("merged ordinals = %v, want %v", gotOrdinals, tc.want)
			}
		})
	}
}

func TestSelectFoldReplayEntries_StreamErrorAndTornTail(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 2, 1, 14, 0, 0, 0, time.UTC)
	dir := t.TempDir()

	// Torn final line is skipped cleanly and valid entries remain selectable.
	tornTurns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("ok"), Timestamp: base},
	}
	tornPath, tornRecs := writeStreamFixtureTranscript(t, dir, "torn-tail", tornTurns)
	f, err := os.OpenFile(tornPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open torn transcript: %v", err)
	}
	if _, err := f.WriteString(`{"kind":"entry","turn":{"kind":"user_input"`); err != nil {
		_ = f.Close()
		t.Fatalf("append torn tail: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close torn transcript: %v", err)
	}
	var rec conversation.Recorder
	rec.LogPair(tornTurns[0])
	rec.BeginWrite()
	rec.NoteRecord(tornRecs[0])
	rec.SettlePair()
	sel, err := SelectFoldReplayEntries(context.Background(), tornPath, dir, rec.Tail(0), nil, nil)
	if err != nil {
		t.Fatalf("torn tail should be skipped, got err: %v", err)
	}
	if got := sel.PairEntries[0].Message.Text(); got != "ok" {
		t.Fatalf("pairEntries[0] = %q, want ok", got)
	}

	// Corrupt complete line rejects the whole scan.
	corruptPath := schema.SessionTranscriptPath(dir, "corrupt-line")
	if err := os.MkdirAll(filepath.Dir(corruptPath), 0o700); err != nil {
		t.Fatalf("mkdir corrupt dir: %v", err)
	}
	headerAndCorrupt := `{"kind":"header","format_version":2,"session_id":"corrupt-line","created_at":"2026-01-01T00:00:00Z","profile_id":"test","model":"m"}` + "\n" + `{not valid json}` + "\n"
	if err := os.WriteFile(corruptPath, []byte(headerAndCorrupt), 0o600); err != nil {
		t.Fatalf("write corrupt transcript: %v", err)
	}
	if _, err := SelectFoldReplayEntries(context.Background(), corruptPath, dir, nil, nil, nil); err == nil {
		t.Fatal("expected corrupt complete line to fail scan")
	}

	// Missing header fails with unsupported format / missing header sentinel.
	emptyPath := schema.SessionTranscriptPath(dir, "empty-header")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatalf("write empty transcript: %v", err)
	}
	if _, err := SelectFoldReplayEntries(context.Background(), emptyPath, dir, nil, nil, nil); !errors.Is(err, transcript.ErrUnsupportedFormat) {
		t.Fatalf("empty transcript err = %v, want ErrUnsupportedFormat", err)
	}

	// A canceled context stops either scan with its cancellation error.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SelectFoldReplayEntries(canceled, tornPath, dir, rec.Tail(0), nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled fold replay err = %v, want context.Canceled", err)
	}
	if _, err := SelectPendingAskEntries(canceled, tornPath, dir, []string{"pending"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled pending ask err = %v, want context.Canceled", err)
	}
}

type eofSampleReader struct {
	io.ReadCloser
	sampled  bool
	onSample func()
}

func (r *eofSampleReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if !r.sampled && errors.Is(err, io.EOF) {
		r.sampled = true
		r.onSample()
	}
	return n, err
}

func TestSelectFoldReplayEntries_RetainedHeapBoundedByHistorySize(t *testing.T) {
	base := time.Date(2026, 2, 1, 15, 0, 0, 0, time.UTC)
	largePayload := strings.Repeat("x", 32*1024)

	build := func(preCount int, sessionID string) (string, string, []conversation.PairRef, []schema.Turn) {
		t.Helper()
		dir := t.TempDir()
		turns := make([]schema.Turn, 0, preCount+2)
		for i := range preCount {
			turns = append(turns, schema.Turn{
				Kind:      schema.TurnUserInput,
				Message:   llm.User(largePayload),
				Timestamp: base.Add(time.Duration(i) * time.Millisecond),
			})
		}
		retained := []schema.Turn{
			{Kind: schema.TurnUserInput, Message: llm.User("keep-1"), Timestamp: base.Add(time.Hour), ClientMutationID: "m-keep-1"},
			{Kind: schema.TurnUserInput, Message: llm.User("keep-2"), Timestamp: base.Add(time.Hour + time.Second), ClientMutationID: "m-keep-2"},
		}
		turns = append(turns, retained...)
		path, recs := writeStreamFixtureTranscript(t, dir, sessionID, turns)
		last := len(recs) - 1
		var rec conversation.Recorder
		rec.LogPair(turns[last])
		rec.BeginWrite()
		rec.NoteRecord(recs[last])
		rec.SettlePair()
		return dir, path, rec.Tail(0), retained
	}

	measureMidScan := func(fn func()) uint64 {
		origOpen := transcriptview.OpenTranscriptFile
		var before, mid runtime.MemStats
		var sampled bool
		transcriptview.OpenTranscriptFile = func(path, root string) (io.ReadCloser, error) {
			rc, err := origOpen(path, root)
			if err != nil {
				return nil, err
			}
			return &eofSampleReader{
				ReadCloser: rc,
				onSample: func() {
					sampled = true
					runtime.GC()
					runtime.ReadMemStats(&mid)
				},
			}, nil
		}
		defer func() { transcriptview.OpenTranscriptFile = origOpen }()

		runtime.GC()
		runtime.ReadMemStats(&before)
		fn()
		if !sampled {
			t.Fatal("mid-scan EOF heap sample did not run")
		}
		if mid.HeapAlloc <= before.HeapAlloc {
			return 0
		}
		return mid.HeapAlloc - before.HeapAlloc
	}

	dirSmall, pathSmall, pairsSmall, foldedSmall := build(20, "heap-small")
	dirLarge, pathLarge, pairsLarge, foldedLarge := build(500, "heap-large")

	var gotSmall, gotLarge FoldReplaySelection
	midSmall := measureMidScan(func() {
		var err error
		gotSmall, err = SelectFoldReplayEntries(context.Background(), pathSmall, dirSmall, pairsSmall, foldedSmall, nil)
		if err != nil {
			t.Fatalf("small SelectFoldReplayEntries: %v", err)
		}
	})
	midLarge := measureMidScan(func() {
		var err error
		gotLarge, err = SelectFoldReplayEntries(context.Background(), pathLarge, dirLarge, pairsLarge, foldedLarge, nil)
		if err != nil {
			t.Fatalf("large SelectFoldReplayEntries: %v", err)
		}
	})
	midFullLarge := measureMidScan(func() {
		_, entries, _, err := transcriptview.ReadTranscript(context.Background(), pathLarge, dirLarge)
		if err != nil {
			t.Fatalf("large ReadTranscript: %v", err)
		}
		runtime.KeepAlive(entries)
	})

	t.Logf("mid-scan live bytes: stream(20)=%d stream(500)=%d full(500)=%d", midSmall, midLarge, midFullLarge)
	if len(gotSmall.RetainedTail) != 2 || len(gotLarge.RetainedTail) != 2 {
		t.Fatalf("retained tail sizes = (%d, %d), want (2, 2)", len(gotSmall.RetainedTail), len(gotLarge.RetainedTail))
	}
	if len(gotLarge.PairEntries) != 1 {
		t.Fatalf("pairEntries len = %d, want 1", len(gotLarge.PairEntries))
	}
	const maxMidScanBytes = 512 * 1024
	if midLarge > maxMidScanBytes {
		t.Fatalf("streaming selector held %d live bytes mid-scan for 500 large pre-compaction turns (want <= %d; full read held %d)", midLarge, maxMidScanBytes, midFullLarge)
	}
	if midFullLarge > 0 && midLarge*4 >= midFullLarge {
		t.Fatalf("streaming selector held %d bytes mid-scan vs full read %d bytes", midLarge, midFullLarge)
	}
}

func TestVoicePendingAsk_ReplayTailUsesOriginalRecords(t *testing.T) {
	t.Parallel()
	ordinal := uint64(1)
	entries := []transcript.Entry{
		{Turn: schema.Turn{Kind: schema.TurnAssistant, TurnID: "older"}},
		{Turn: schema.Turn{Kind: schema.TurnAssistant, TurnID: "pending-a"}},
		{Turn: schema.Turn{Kind: schema.TurnToolResults, TurnID: "pending-a"}},
		{Turn: schema.Turn{Kind: schema.TurnSummary}},
		{Turn: schema.Turn{Kind: schema.TurnAssistant, TurnID: "pending-a", OriginalOrdinal: &ordinal}},
		{Turn: schema.Turn{Kind: schema.TurnAssistant, TurnID: "pending-b"}},
	}
	selectPending := func(ids []string) ([]schema.Turn, error) {
		sel := newPendingAskReplaySelector(ids)
		if sel == nil {
			return nil, nil
		}
		for i, entry := range entries {
			sel.observe(uint64(i), entry.Turn)
		}
		return sel.finish()
	}
	tail, err := selectPending([]string{"pending-b", "pending-a", "pending-a"})
	if err != nil {
		t.Fatal(err)
	}
	var got []uint64
	for _, turn := range tail {
		if turn.OriginalOrdinal == nil {
			t.Fatal("copy has no original identity")
		}
		got = append(got, *turn.OriginalOrdinal)
	}
	if !slices.Equal(got, []uint64{1, 2, 5}) {
		t.Fatalf("replayed duplicate, marker or wrong tail: %v", got)
	}
	if tail, err := selectPending([]string{"missing"}); !errors.Is(err, ErrPendingAskSourceMissing) || tail != nil {
		t.Fatalf("missing source fabricated tail: %+v err=%v", tail, err)
	}
}

// stubHistoryTurns builds n alternating user and assistant text turns, each
// carrying the recorded range that licenses a payload drop.
func stubHistoryTurns(n int) []schema.Turn {
	turns := make([]schema.Turn, 0, n)
	for i := range n {
		text := "turn text " + string(rune('a'+i))
		var turn schema.Turn
		if i%2 == 0 {
			turn = schema.NewTurn(schema.TurnUserInput, llm.User(text))
		} else {
			turn = schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))
		}
		turn.Stored = &schema.TurnStored{Offset: int64(i + 1), Length: 1}
		turns = append(turns, turn)
	}
	return turns
}

// stubHistoryToolResultTurn builds a tool-results turn carrying one string
// result and a recorded range.
func stubHistoryToolResultTurn(callID, output string) schema.Turn {
	turn := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: callID,
		Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "shell", Content: output},
		}},
	})
	turn.Stored = &schema.TurnStored{Offset: 1, Length: 1}
	return turn
}

// stampStored stamps each turn that lacks one with a recorded range, so the
// sweep can treat it as re-readable.
func stampStored(turns []schema.Turn) []schema.Turn {
	for i := range turns {
		if turns[i].Stored == nil {
			turns[i].Stored = &schema.TurnStored{Offset: int64(i + 1), Length: 1}
		}
	}
	return turns
}

// stubSweepManager builds a manager over the standard test profile for a
// resident-history sweep.
func stubSweepManager() (*Manager, *provider.Profile) {
	profile := testProfile("openai", "gpt-5.2", 1_000_000)
	return NewManager(profile, nil, newAuxCaller(nil)), profile
}

// stubSweepCutoff is the index where the recent tail starts for plain turns.
func stubSweepCutoff(cm *Manager, history []schema.Turn) int {
	return len(history) - cm.PreserveRecentTurns
}

// TestStubSweep_KeepsIdentityAndSkeletons pins what a stub keeps: the turn's
// identity, each part's kind and provenance fields, and a tool result's
// identity, while the payload sub-values are the only thing dropped.
func TestStubSweep_KeepsIdentityAndSkeletons(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
	rich := schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "visible prose", Phase: "final_answer", GoogleStep: 2, Machinery: true},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID: "call-1",
				Name:       "shell",
				Content:    "tool output bytes",
				IsError:    true,
				PrevalOnly: true,
				DurationMS: 12,
				ToolState:  json.RawMessage(`{"k":1}`),
			}},
		},
	})
	turns := stampStored(append([]schema.Turn{rich}, stubHistoryTurns(7)...))
	before := turns[0]
	if got := cm.StubResidentHistory(turns, stubSweepCutoff(cm, turns), profile.Resolved(), profile); got != 2 {
		t.Fatalf("sweep stubbed %d turns, want 2", got)
	}
	after := turns[0]
	if after.BodyStub == nil {
		t.Fatal("the rich turn stayed resident")
	}
	if after.Stored == nil || *after.Stored != *before.Stored {
		t.Fatalf("stubbed turn Stored = %v, want %+v", after.Stored, before.Stored)
	}
	if after.Kind != before.Kind || !after.Timestamp.Equal(before.Timestamp) || after.TurnID != before.TurnID || after.TurnKind != before.TurnKind {
		t.Fatal("the stub changed the turn's identity")
	}
	if len(after.Message.Content) != len(before.Message.Content) {
		t.Fatalf("stub kept %d parts, want %d", len(after.Message.Content), len(before.Message.Content))
	}
	text := after.Message.Content[0]
	if text.Kind != llm.ContentText || text.Text != "" {
		t.Fatalf("text part = %+v, want kind kept and text dropped", text)
	}
	if text.Phase != "final_answer" || text.GoogleStep != 2 || !text.Machinery {
		t.Fatalf("text part lost its skeleton: %+v", text)
	}
	result := after.Message.Content[1].ToolResult
	if result == nil {
		t.Fatal("the tool result skeleton was dropped")
	}
	if result.ToolCallID != "call-1" || result.Name != "shell" || !result.IsError || !result.PrevalOnly || result.DurationMS != 12 {
		t.Fatalf("tool result lost its identity: %+v", result)
	}
	if result.Content != nil || result.ToolState != nil {
		t.Fatalf("tool result kept payload: content=%v state=%v", result.Content, result.ToolState)
	}
	if after.BodyStub.Parts.Chars == 0 {
		t.Fatal("the stub stored no priced parts")
	}
	if before.Message.Content[1].ToolResult.Content == nil {
		t.Fatal("the stub mutated the copy taken before the sweep")
	}
}

// TestStubSweep_SkipsTargetDependentParts pins the eligibility rule: a turn
// holding anything whose price depends on the resolved row stays resident.
func TestStubSweep_SkipsTargetDependentParts(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
	ineligible := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "look at this"},
			{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "https://example.com/chart.png", MediaType: "image/png"}},
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, ToolCallID: "call-pdf", Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID:     "call-pdf",
				Name:           "read",
				Content:        "a pdf",
				ImageData:      []byte("%PDF-1.7"),
				ImageMediaType: "application/pdf",
			}},
		}}),
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentDocument, Document: &llm.DocumentData{URL: "https://example.com/doc.pdf", MediaType: "application/pdf", FileName: "doc.pdf"}},
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "thinking first"},
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "reasoning"}},
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call-1", Name: "shell", Arguments: json.RawMessage(`{"cmd":"ls"}`)}},
		}}),
	}
	turns := stampStored(append(ineligible, stubHistoryTurns(6)...))

	if got := cm.StubResidentHistory(turns, stubSweepCutoff(cm, turns), profile.Resolved(), profile); got != 0 {
		t.Fatalf("sweep stubbed %d turns, want none", got)
	}
	for i := range ineligible {
		if turns[i].BodyStub != nil {
			t.Fatalf("turn %d holding a target-dependent part was stubbed", i)
		}
	}
}

// TestStubSweep_InvalidUTF8StaysResident pins the encoding condition: the
// transcript encoder rewrites invalid UTF-8, so a payload carrying it could not
// be hydrated back to the bytes that were dropped. A valid sibling still stubs,
// and only payloads whose JSON round trip is lossless are eligible.
func TestStubSweep_InvalidUTF8StaysResident(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
	invalidText := schema.NewTurn(schema.TurnAssistant, llm.Assistant("bad \xff byte"))
	invalidResult := stubHistoryToolResultTurn("call-bad", "bad \xfe result")
	validResult := stubHistoryToolResultTurn("call-good", "good result")
	turns := stampStored(append([]schema.Turn{invalidText, invalidResult, validResult}, stubHistoryTurns(6)...))

	roundTrip := func(turn schema.Turn) llm.Message {
		t.Helper()
		encoded, err := json.Marshal(turn.Message)
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		var decoded llm.Message
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("unmarshal message: %v", err)
		}
		return decoded
	}
	for _, rejected := range []int{0, 1} {
		if reflect.DeepEqual(roundTrip(turns[rejected]).Content, turns[rejected].Message.Content) {
			t.Fatalf("turn %d survived a JSON round trip; the fixture cannot prove why it stays resident", rejected)
		}
	}
	if got := roundTrip(turns[2]).Content; !reflect.DeepEqual(got, turns[2].Message.Content) {
		t.Fatalf("valid payload changed across JSON round trip: got %#v, want %#v", got, turns[2].Message.Content)
	}

	if got := cm.StubResidentHistory(turns, stubSweepCutoff(cm, turns), profile.Resolved(), profile); got != 1 {
		t.Fatalf("sweep stubbed %d turns, want 1", got)
	}
	if turns[0].BodyStub != nil {
		t.Fatal("a text part carrying invalid UTF-8 was stubbed")
	}
	if turns[1].BodyStub != nil {
		t.Fatal("a tool result carrying invalid UTF-8 was stubbed")
	}
	if turns[2].BodyStub == nil {
		t.Fatal("a valid UTF-8 tool result in the same history stayed resident")
	}
	if got := turns[2].Message.Content[0].ToolResult.Content; got != nil {
		t.Fatalf("the valid stub kept its payload: %v", got)
	}
}

// TestStubSweep_StoresTheProjectsAnswer pins that the stored parts are exactly
// what the estimator prices the turn at before the drop, for every resolved
// target row.
func TestStubSweep_StoresTheProjectsAnswer(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
	turns := stampStored(append([]schema.Turn{stubHistoryToolResultTurn("call-1", "a tool's output")}, stubHistoryTurns(6)...))
	before := turns[0]
	if got := cm.StubResidentHistory(turns, stubSweepCutoff(cm, turns), profile.Resolved(), profile); got != 1 {
		t.Fatalf("sweep stubbed %d turns, want 1", got)
	}
	after := turns[0]
	if after.BodyStub == nil {
		t.Fatal("the fixture turn was not stubbed")
	}
	rows := []registry.Resolved{
		profile.Resolved(),
		{Instance: "openai", Protocol: registry.ProtocolOpenAIChat, ModelID: "gpt-4o", WireID: "gpt-4o"},
		{Instance: "anthropic", Protocol: registry.ProtocolAnthropic, ModelID: "claude-opus-4-6", WireID: "claude-opus-4-6"},
	}
	for _, row := range rows {
		want := EstimateTokenPartsFor(row, []schema.Turn{before})
		if got := EstimateTokenPartsFor(row, turns[:1]); got != want {
			t.Fatalf("row %s/%s: stubbed parts = %+v, want %+v", row.Protocol, row.ModelID, got, want)
		}
	}
	want := EstimateTokenPartsFor(profile.Resolved(), []schema.Turn{before})
	if after.BodyStub.Parts != want || want.Chars == 0 {
		t.Fatalf("stored parts = %+v, want %+v with nonzero chars", after.BodyStub.Parts, want)
	}
}

// TestStubSweep_HandlesZeroAndNilPayloads pins the zero and nil edges: an
// empty history or cutoff reduces nothing, and a turn whose tool result is
// absent or carries no droppable payload stays resident.
func TestStubSweep_HandlesZeroAndNilPayloads(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
	if got := cm.StubResidentHistory(nil, 0, profile.Resolved(), profile); got != 0 {
		t.Fatalf("empty history sweep stubbed %d turns, want 0", got)
	}
	nilResult := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-nil",
		Content:    []llm.ContentPart{{Kind: llm.ContentToolResult}},
	})
	emptyResult := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-empty",
		Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
			ToolCallID: "call-empty",
			Name:       "shell",
		}}},
	})
	emptyText := schema.NewTurn(schema.TurnUserInput, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentPart{{Kind: llm.ContentText}},
	})
	nonString := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-map",
		Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
			ToolCallID: "call-map",
			Name:       "shell",
			Content:    map[string]any{"k": 1},
		}}},
	})
	stateOnly := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-state",
		Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
			ToolCallID: "call-state",
			Name:       "shell",
			ToolState:  json.RawMessage(`{"k":1}`),
		}}},
	})
	turns := stampStored([]schema.Turn{nilResult, emptyResult, emptyText, nonString, stateOnly})
	if got := cm.StubResidentHistory(turns, 0, profile.Resolved(), profile); got != 0 {
		t.Fatalf("zero cutoff sweep stubbed %d turns, want 0", got)
	}
	if got := cm.StubResidentHistory(turns, len(turns), profile.Resolved(), profile); got != 1 {
		t.Fatalf("sweep stubbed %d turns, want only the tool-state-only turn", got)
	}
	for i := range 4 {
		if turns[i].BodyStub != nil {
			t.Fatalf("turn %d with no droppable payload was stubbed", i)
		}
	}
	if turns[4].BodyStub == nil || turns[4].Message.Content[0].ToolResult.ToolState != nil {
		t.Fatal("a tool result carrying only tool state was not reduced")
	}
}

func TestConsumingHistoryTurnSelection(t *testing.T) {
	t.Parallel()
	toolCall := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "grep", Arguments: []byte(`{}`)}},
		},
	}
	cases := []struct {
		name string
		turn schema.Turn
		want bool
	}{
		{"accepted reply", schema.Turn{Kind: schema.TurnAssistant, AcceptedReply: true}, true},
		{"quiet yield", schema.Turn{Kind: schema.TurnAssistant, QuietYield: true}, true},
		{"tool call", schema.Turn{Kind: schema.TurnAssistant, Message: toolCall}, true},
		{"unaccepted prose", schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("partial")}, false},
		{"tool results", schema.Turn{Kind: schema.TurnToolResults, Message: llm.ToolResult("tc1", "ok", false)}, false},
		{"user input", schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("run")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isConsumingHistoryTurn(tc.turn); got != tc.want {
				t.Fatalf("isConsumingHistoryTurn = %v, want %v", got, tc.want)
			}
		})
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("run")},
		{Kind: schema.TurnAssistant, Message: toolCall},
		{Kind: schema.TurnToolResults, Message: llm.ToolResult("tc1", "ok", false)},
		{Kind: schema.TurnAssistant, AcceptedReply: true, Message: llm.Assistant("done")},
		{Kind: schema.TurnToolResults, Message: llm.ToolResult("tc2", "ok", false)},
	}
	if got := LastConsumingTurnIndex(history); got != 3 {
		t.Fatalf("LastConsumingTurnIndex = %d, want 3", got)
	}
	if got := LastConsumingTurnIndex(history[:2]); got != 1 {
		t.Fatalf("LastConsumingTurnIndex(tool call) = %d, want 1", got)
	}
	if got := LastConsumingTurnIndex([]schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User("run")}}); got != -1 {
		t.Fatalf("LastConsumingTurnIndex(no consumer) = %d, want -1", got)
	}
}

func TestFoldTranscriptGrepResultsFoldsConsumedGrepWithoutMutatingInputs(t *testing.T) {
	t.Parallel()
	bigGrep := strings.Repeat("g", OneTurnGrepFoldMinBytes+1)
	stored := &schema.TurnStored{Offset: 10, Length: 20}
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("run")},
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "gr1", Name: "grep", Arguments: []byte(`{}`)}},
		}}},
		{Kind: schema.TurnToolResults, Stored: stored, Message: llm.ToolResultNamed("gr1", "grep", bigGrep, false)},
		{Kind: schema.TurnAssistant, AcceptedReply: true, Message: llm.Assistant("inspected")},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("gr2", "grep", bigGrep, false)},
	}
	originalResult := turns[2].Message.Content[0].ToolResult
	ordinals := []int{0, 1, 2, 3, 4}
	type call struct {
		raw string
		ord int
	}
	var calls []call
	got := FoldTranscriptGrepResults(turns, ordinals, LastConsumingTurnIndex(turns), func(raw string, publicOrdinal int) (string, bool) {
		calls = append(calls, call{raw: raw, ord: publicOrdinal})
		return "COMPACT_GREP_BODY", false
	})

	if len(calls) != 1 || calls[0] != (call{raw: bigGrep, ord: 2}) {
		t.Fatalf("digest calls = %+v, want one call for the consumed grep result at ordinal 2", calls)
	}
	if got[2].Message.Content[0].ToolResult.Content != "COMPACT_GREP_BODY" {
		t.Fatalf("consumed grep content = %v, want folded digest", got[2].Message.Content[0].ToolResult.Content)
	}
	if got[2].Stored != nil {
		t.Fatal("folded turn kept its stored transcript range")
	}
	if got[4].Message.Content[0].ToolResult.Content != bigGrep || got[4].Stored != nil {
		t.Fatal("unconsumed trailing grep result was folded")
	}

	if turns[2].Message.Content[0].ToolResult != originalResult {
		t.Fatal("fold replaced the input tool result pointer")
	}
	if originalResult.Content != bigGrep {
		t.Fatalf("input tool result content changed to %v", originalResult.Content)
	}
	if turns[2].Stored != stored {
		t.Fatal("fold cleared the input turn's stored range")
	}
}

func TestFoldTranscriptGrepResultsColdDigestInvalidatesLaterResponseAnchors(t *testing.T) {
	t.Parallel()
	bigGrep := strings.Repeat("g", OneTurnGrepFoldMinBytes+1)
	makeTurns := func() []schema.Turn {
		return []schema.Turn{
			{Kind: schema.TurnUserInput, Message: llm.User("run")},
			{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "gr1", Name: "grep", Arguments: []byte(`{}`)}},
			}}},
			{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("gr1", "grep", bigGrep, false)},
			{Kind: schema.TurnAssistant, AcceptedReply: true, Message: llm.Assistant("done"), ResponseID: "resp_anchor", ResponseIDHash: "hash_anchor"},
		}
	}
	ordinals := []int{0, 1, 2, 3}

	coldTurns := makeTurns()
	cold := FoldTranscriptGrepResults(coldTurns, ordinals, len(coldTurns), func(string, int) (string, bool) {
		return "EXPAND_TURN_DIGEST", true
	})
	if cold[3].ResponseID != "" || cold[3].ResponseIDHash != "" {
		t.Fatalf("cold digest kept response anchor %q/%q", cold[3].ResponseID, cold[3].ResponseIDHash)
	}
	if coldTurns[3].ResponseID != "resp_anchor" || coldTurns[3].ResponseIDHash != "hash_anchor" {
		t.Fatal("cold digest cleared response anchors on the input turn")
	}

	liveTurns := makeTurns()
	live := FoldTranscriptGrepResults(liveTurns, ordinals, len(liveTurns), func(string, int) (string, bool) {
		return "LIVE_ARTIFACT_DIGEST", false
	})
	if live[3].ResponseID != "resp_anchor" || live[3].ResponseIDHash != "hash_anchor" {
		t.Fatalf("live artifact digest dropped response anchor %q/%q", live[3].ResponseID, live[3].ResponseIDHash)
	}
}

func TestFoldTranscriptGrepResultsSkipsIneligibleResultsAndUnconsumedHistory(t *testing.T) {
	t.Parallel()
	bigGrep := strings.Repeat("g", OneTurnGrepFoldMinBytes+1)
	toolResultTurn := func(msg llm.Message) schema.Turn {
		return schema.Turn{Kind: schema.TurnToolResults, Message: msg}
	}
	smallGrep := strings.Repeat("g", OneTurnGrepFoldMinBytes)
	cases := []struct {
		name      string
		turns     []schema.Turn
		ordinals  []int
		foldAll   bool
		wantCalls int
	}{
		{
			name: "unconsumed grep",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "gr", Name: "grep", Arguments: []byte(`{}`)}},
				}}},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", bigGrep, false)),
			},
			ordinals: []int{0, 1, 2},
		},
		{
			name: "non-grep tool",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(llm.ToolResultNamed("sh", "shell", bigGrep, false)),
			},
			ordinals: []int{0, 1},
			foldAll:  true,
		},
		{
			name: "grep error",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", bigGrep, true)),
			},
			ordinals: []int{0, 1},
			foldAll:  true,
		},
		{
			name: "grep at threshold",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", smallGrep, false)),
			},
			ordinals: []int{0, 1},
			foldAll:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			lastConsuming := len(tc.turns)
			if !tc.foldAll {
				lastConsuming = LastConsumingTurnIndex(tc.turns)
			}
			got := FoldTranscriptGrepResults(tc.turns, tc.ordinals, lastConsuming, func(string, int) (string, bool) {
				calls++
				return "SHOULD_NOT_FOLD", false
			})
			if calls != tc.wantCalls {
				t.Fatalf("digest calls = %d, want %d", calls, tc.wantCalls)
			}
			if len(got) != len(tc.turns) {
				t.Fatalf("returned %d turns, want %d", len(got), len(tc.turns))
			}
			for i := range got {
				for _, p := range got[i].Message.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Content == "SHOULD_NOT_FOLD" {
						t.Fatalf("turn %d folded an ineligible result", i)
					}
				}
			}
		})
	}
}

func TestParseCommunicateArgsMessagePrecedence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args string
		want string
	}{
		{"content", `{"content":"explicit","end_turn":true}`, "explicit"},
		{"contents alias", `{"contents":"alias","end_turn":true}`, "alias"},
		{"content beats contents", `{"content":"explicit","contents":"alias","output":{"message":"summary"}}`, "explicit"},
		{"contents beats output.message", `{"contents":"alias","output":{"message":"summary"}}`, "alias"},
		{"contents beats legacy message", `{"contents":"alias","message":"legacy"}`, "alias"},
		{"legacy message", `{"message":"legacy","end_turn":true}`, "legacy"},
		{"output.message fallback", `{"output":{"message":" summary "},"end_turn":true}`, "summary"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, got := parseCommunicateArgs([]byte(tc.args))
			if got != tc.want {
				t.Fatalf("parseCommunicateArgs(%s) message = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

// findToolCallArgs answers with the arguments of the tool call a result
// belongs to, and with nothing when no assistant turn made that call.
func TestFindToolCallArgs(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("c1", "shell", `{"command":"first"}`)},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "shell", "ok", false)},
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("c2", "shell", `{"command":"second"}`)},
	}
	for _, tc := range []struct {
		name    string
		history []schema.Turn
		id      string
		want    string
	}{
		{"first call", history, "c1", `{"command":"first"}`},
		{"second call", history, "c2", `{"command":"second"}`},
		{"unknown id", history, "c3", ""},
		{"empty history", nil, "c1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := findToolCallArgs(tc.history, tc.id)
			if string(got) != tc.want || (tc.want == "") != (got == nil) {
				t.Fatalf("findToolCallArgs(%q) = %q (nil=%v), want %q", tc.id, got, got == nil, tc.want)
			}
		})
	}
}
