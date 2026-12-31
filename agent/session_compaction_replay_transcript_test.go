package agent

// A replay tail carries original records past a compaction marker. Real model
// rounds exercise when those copies are needed; pending asks pin which
// original ordinals a replay must preserve.

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// countTurnText returns how many turns in turns have exactly want as their
// message text.
func countTurnText(turns []schema.Turn, want string) int {
	n := 0
	for _, t := range turns {
		if t.Message.Text() == want {
			n++
		}
	}
	return n
}

// The original record must land after the fold takes its snapshot and before
// it publishes a marker. Only a published marker makes a replay copy necessary.
func recordDuringRequestFold(t *testing.T, s *Session, entered <-chan struct{}, proceed chan<- struct{}, text string) {
	t.Helper()
	roundErr := make(chan error, 1)
	go func() {
		var rt events.RoundTimings
		_, err := s.prepareModelRequestWithError(context.Background(), 1, &rt)
		roundErr <- err
	}()
	<-entered
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	s.recordTurn(turn, turn)
	close(proceed)
	if err := <-roundErr; err != nil {
		t.Fatalf("prepareModelRequestWithError (fold round): %v", err)
	}
}

// TestCompactionReplay_RealRoundWritesReplayTailAndResumes drives the fold
// through a real model request (prepareModelRequestWithError) rather than the
// ForceCompact seam: forced pressure makes the round's ManageContext summarize
// layer fold through its cheap model. A turn recorded while that fold is in
// flight is the pair the publication carries past the marker as a replay copy —
// the marked copy is the only record ResumeHistory can reach, because the
// original sits before the marker it anchors on. A second request follows, so
// the assertions hold on the folded history the live session actually
// continues from.
func TestCompactionReplay_RealRoundWritesReplayTailAndResumes(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "real-round-replay-cheap", func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	forceRealRoundSummaryFold(t, s, 0.5, 0.85)
	const duringFold = "recorded while the real round's fold was in flight"
	recordDuringRequestFold(t, s, entered, proceed, duringFold)

	// The next request continues from the folded history; nothing here should
	// fold again, so the transcript run the first round wrote is what it is.
	var rt2 events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 2, &rt2); err != nil {
		t.Fatalf("prepareModelRequestWithError (next round): %v", err)
	}

	live := currentHistory(t, s)
	if got := countTurnText(live, duringFold); got != 1 {
		t.Fatalf("the merged-back turn appears %d times in live history, want exactly 1", got)
	}

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}

	// The marker: the fold landed a checkpoint/summary anchor ResumeHistory
	// reads, and it carries the fold's typed publication tag.
	markerIndex := -1
	for i, e := range data.Entries {
		if e.Turn.Kind != schema.TurnCheckpoint && e.Turn.Kind != schema.TurnSummary {
			continue
		}
		markerIndex = i
		state := e.Turn.SkillState
		if state == nil || state.Compaction == nil || state.Compaction.Operation.PublicationID == "" {
			t.Fatalf("compaction marker at %d carries no publication tag: %#v", i, state)
		}
	}
	if markerIndex < 0 {
		t.Fatal("the real-round fold wrote no compaction marker to the transcript")
	}

	// The copy: the pair recorded during the fold is re-appended after the
	// marker, tagged as a copy with its original entry ordinal.
	copyIndex := -1
	for i, e := range data.Entries {
		if e.Turn.Message.Text() == duringFold && e.Turn.OriginalOrdinal != nil {
			copyIndex = i
		}
	}
	if copyIndex < 0 {
		t.Fatal("the pair recorded during the real-round fold has no replay copy in the transcript: the merged-tail rewrite did not reach the production path")
	}
	if copyIndex <= markerIndex {
		t.Fatalf("the replay copy at %d sits at or before the marker at %d; ResumeHistory's last-marker anchor would discard it", copyIndex, markerIndex)
	}

	// Resume: the last-marker anchor keeps the copy, not the pre-marker
	// original, so the fold's turns survive and rebuild the live history.
	resumed := ResumeHistory(data.Entries)
	if got := countTurnText(resumed, duringFold); got != 1 {
		t.Fatalf("resumed history holds the during-fold turn %d times, want exactly 1 (the post-marker copy)", got)
	}
	for _, turn := range resumed {
		if turn.Message.Text() == duringFold && turn.OriginalOrdinal == nil {
			t.Fatalf("resumed history kept the un-tagged turn for %q; it should resume the post-marker copy", duringFold)
		}
	}
	if got, want := turnTexts(resumed), turnTexts(live); !slices.Equal(got, want) {
		t.Fatalf("ResumeHistory rebuilt a different history than the live session had:\n resumed=%v\n live=%v", got, want)
	}
}

// TestCompactionReplay_RealRoundMarkerLessFoldWritesNoReplayTail is the other
// half of the same rule, reached through a real model request: the per-request
// fold publishes whenever a strategy is configured, even when no layer folded
// anything. A fold that landed no marker moved no anchor, so the pairs recorded
// while it ran are already on the surviving side of ResumeHistory and a replay
// copy is a pure duplicate. This drives a real round whose summarize layer
// fails (so no marker lands) with a turn recorded mid-fold and asserts the
// transcript holds the turn exactly once, unchanged.
func TestCompactionReplay_RealRoundMarkerLessFoldWritesNoReplayTail(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	cheap := &agenttest.ScriptedAdapter{
		Provider: "real-round-nomarker-cheap",
		FaultResponder: func(llm.Request) error {
			if calls.Add(1) == 1 {
				close(entered)
				<-proceed
				return errors.New("summarizer unavailable")
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
		},
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	client.Register(cheap)
	stateDir := t.TempDir()
	s := newSession(t,
		withClient(client),
		withProfile(WithCheapModel(NewOpenAIProfile("gpt-5.2"), "real-round-nomarker-cheap/model")),
		withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: stateDir}),
	)
	forceRealRoundSummaryFold(t, s, 0.25, 0.3)
	const duringFold = "recorded while the real round's marker-less fold was in flight"
	recordDuringRequestFold(t, s, entered, proceed, duringFold)

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	markers, copies, originals := 0, 0, 0
	for _, e := range data.Entries {
		switch {
		case e.Turn.Kind == schema.TurnCheckpoint || e.Turn.Kind == schema.TurnSummary:
			markers++
		case e.Turn.OriginalOrdinal != nil:
			copies++
		case e.Turn.Message.Text() == duringFold:
			originals++
		}
	}
	if markers != 0 {
		t.Fatalf("test setup: the fold landed %d replacement markers, so this is not the marker-less path", markers)
	}
	if originals != 1 {
		t.Fatalf("the durable pair reached the transcript %d times, want once", originals)
	}
	if copies != 0 {
		t.Fatalf("a marker-less real-round fold wrote %d replay copies; nothing discards the originals, so each is a duplicate", copies)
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
	if tail, err := selectPending([]string{"missing"}); !errors.Is(err, errPendingAskSourceMissing) || tail != nil {
		t.Fatalf("missing source fabricated tail: %+v err=%v", tail, err)
	}
}
