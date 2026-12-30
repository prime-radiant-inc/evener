package agent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// newIdentitySession is a stateful session with a scripted provider: every
// request answers with a terminal communicate.
func newIdentitySession(t *testing.T) *Session {
	t.Helper()
	steps := make([]func(llm.Request) llm.Response, 8)
	for i := range steps {
		steps[i] = func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "done") }
	}
	return newSession(t,
		withSteps(steps...),
		withConfig(SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}))
}

func transcriptEntries(t *testing.T, s *Session) []transcript.Entry {
	t.Helper()
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), s.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestSessionWritesCarryIdentityAndModel(t *testing.T) {
	s := newIdentitySession(t)
	// A model switch before the first execution of a fresh session is a
	// startup entry: the prelude.
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatal(err)
	}
	entries := transcriptEntries(t, s)
	if len(entries) < 3 {
		t.Fatalf("only %d entries", len(entries))
	}
	for i, entry := range entries {
		turn := entry.Turn
		if turn.Format != schema.TurnFormatIdentity || turn.TurnID == "" {
			t.Errorf("entry %d (%s) lacks identity: format %d, turn %q", i, turn.Kind, turn.Format, turn.TurnID)
		}
		if turn.Model == "" {
			t.Errorf("entry %d (%s) has no model", i, turn.Kind)
		}
	}
	first := entries[0].Turn
	if first.Kind != schema.TurnModelSwitch || first.TurnID != appwire.SystemPreludeTurnID || first.TurnKind != schema.TurnSpanPrelude {
		t.Fatalf("first entry = %s in %q (%s), want the prelude's model switch", first.Kind, first.TurnID, first.TurnKind)
	}
}

func TestAttentionDeliveredWhileIdleIsADeliveryTurn(t *testing.T) {
	s := newIdentitySession(t)
	if _, err := s.appendDelegateNotificationDurably("delegate:d1", "the delegate reported"); err != nil {
		t.Fatal(err)
	}
	entries := transcriptEntries(t, s)
	last := entries[len(entries)-1].Turn
	if last.AttentionID != "delegate:d1" || last.TurnKind != schema.TurnSpanDelivery || !strings.HasPrefix(last.TurnID, "t_") {
		t.Fatalf("attention entry = %+v", last)
	}
}

func TestColdAttentionIsADeliveryTurn(t *testing.T) {
	s := newIdentitySession(t)
	path, id := s.TranscriptPath(), s.ID()
	s.Close()
	if _, err := delivery.AppendColdNotification(path, id, "delegate:cold", "a cold report", time.Now(), transcript.OpenWriterForSession); err != nil {
		t.Fatal(err)
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	last := entries[len(entries)-1].Turn
	if last.AttentionID != "delegate:cold" || last.TurnKind != schema.TurnSpanDelivery || last.Format != schema.TurnFormatIdentity {
		t.Fatalf("cold attention entry = %+v", last)
	}
}

// withoutRecordedIdentity is turn as a session appended it, before the writer
// stamped the identity and model it records every entry with.
func withoutRecordedIdentity(turn schema.Turn) schema.Turn {
	turn.Format, turn.TurnID, turn.TurnKind, turn.Model = 0, "", "", ""
	return turn
}

// A resident session's attention resolutions carry its model, like every
// other entry it records.
func TestResidentAttentionResolutionCarriesTheModel(t *testing.T) {
	s := newIdentitySession(t)
	if _, err := s.appendDelegateNotificationDurably("delegate:d1", "the delegate reported"); err != nil {
		t.Fatal(err)
	}
	if err := s.resolveAttentionDurably([]string{"delegate:d1"}, attentionfold.Consumed); err != nil {
		t.Fatal(err)
	}
	entries := transcriptEntries(t, s)
	last := entries[len(entries)-1].Turn
	if last.Kind != schema.TurnAttentionResolution || last.Model == "" {
		t.Fatalf("resolution = %s with model %q", last.Kind, last.Model)
	}
}

// A client mutation ID can survive a copy in any of the transcript's identity fields.
func TestHighestClientMutationTurnSequence(t *testing.T) {
	turns := []schema.Turn{
		{TurnID: "turn_m2"}, {StableTurnID: "turn_m5"}, {OwningTurnID: "turn_m3"},
		{TurnID: "t_abc"}, {StableTurnID: "turn_11"}, {StableTurnID: "q_1"},
	}
	for _, tc := range []struct {
		copy schema.Turn
		want uint64
	}{
		{schema.Turn{}, 5},
		{schema.Turn{TurnID: "turn_m8"}, 8},
		{schema.Turn{OwningTurnID: "turn_m9"}, 9},
	} {
		entries := transcripttest.Entries(append(turns, tc.copy))
		if got := highestClientMutationTurnSequence(slices.All(entries)); got != tc.want {
			t.Errorf("highest = %d, want %d", got, tc.want)
		}
	}
}
