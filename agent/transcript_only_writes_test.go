package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestConversationSignalsIgnoreTranscriptOnlyEntries(t *testing.T) {
	plain := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("u")), schema.NewTurn(schema.TurnAssistant, llm.Assistant("a"))}
	want, _ := (&Session{history: plain}).conversationSignals()
	if got, _ := (&Session{history: schematest.InterleaveTranscriptOnly(plain)}).conversationSignals(); got != want {
		t.Fatalf("history turns = %d, want %d", got, want)
	}
}

func TestExpandHistoryPassesOverTranscriptOnlyEntries(t *testing.T) {
	plain := ResumeHistory(transcripttest.Entries(schematest.TurnsWithOrphanedCall()))
	want := replay.Expand(plain, replay.Scope{})
	if got := replay.Expand(schematest.InterleaveTranscriptOnly(plain), replay.Scope{}); !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		t.Fatalf("wire messages differ:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}

// communicate records its message before it announces it: when the event
// reaches a consumer, the entry is already in the file, in the running
// execution and before the round's tool results.
func TestCommunicateIsRecordedBeforeItIsAnnounced(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(respond(agenttest.ToolCallResponse(communicateCallArgs("comm-1", map[string]any{"content": "halfway", "next": "send_and_continue"}))))
	var mu sync.Mutex
	recordedAtEmit := map[string]bool{}
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind != events.EventCommunicate {
			return
		}
		data := ev.Data.(events.CommunicateData)
		found := false
		for _, turn := range entriesOfKind(transcriptTurnsOf(t, s), schema.TurnCommunicate) {
			found = found || turn.Communicate.CallID == data.CallID
		}
		mu.Lock()
		recordedAtEmit[data.CallID] = found
		mu.Unlock()
	}, func() { close(drained) })
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	<-drained
	mu.Lock()
	defer mu.Unlock()
	if len(recordedAtEmit) != 2 || !recordedAtEmit["comm-1"] || !recordedAtEmit["communicate_test_call"] {
		t.Fatalf("communicate events and whether their entry was recorded first: %v", recordedAtEmit)
	}
	turns := transcriptTurnsOf(t, s)
	communicates := entriesOfKind(turns, schema.TurnCommunicate)
	first := communicates[0]
	if first.Communicate.Message != "halfway" || first.Communicate.EndTurn || first.TurnKind != "" {
		t.Fatalf("first communicate entry = %+v", first)
	}
	for i, turn := range turns {
		if turn.Kind == schema.TurnCommunicate && turn.Communicate.CallID == "comm-1" {
			if next := turns[i+1]; next.Kind != schema.TurnToolResults || next.TurnID != turn.TurnID {
				t.Fatalf("the communicate entry is followed by %s in %q, want its round's tool results", next.Kind, next.TurnID)
			}
		}
	}
}

// A communicate call that fails validation delivers nothing and records
// nothing.
func TestAFailedCommunicateRecordsNothing(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(respond(agenttest.ToolCallResponse(communicateCallArgs("comm-empty", map[string]any{"content": ""}))))
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	communicates := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnCommunicate)
	if len(communicates) != 1 || communicates[0].Communicate.CallID == "comm-empty" {
		t.Fatalf("communicate entries = %+v, want only the later delivered one", communicates)
	}
}

// A session with no state directory delivers communicate exactly as before.
func TestCommunicateWithoutATranscriptStillDelivers(t *testing.T) {
	s := newSession(t, withSteps(func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "done") }))
	events := drainEvents(s)
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	delivered := 0
	for _, ev := range events() {
		if ev.Kind == "COMMUNICATE" {
			delivered++
		}
	}
	if delivered != 1 {
		t.Fatalf("%d communicate events, want 1", delivered)
	}
}

// A communicate delivery whose entry a poisoned writer refuses to record is
// still announced for a session nobody serves: unserved sessions keep
// today's warn-and-continue (Task 27), so a served daemon consumer -- not a
// direct call through deliverCommunicate -- is what would fail closed instead
// (TestAnUnrecordedCommunicateFailsAServedSessionClosed,
// TestAPoisonedWriterFailsAServedSessionClosed). deliverCommunicate is
// exercised directly, past the tool call layer, so the fault lands exactly on
// its own write rather than an earlier one in the turn's admission.
func TestCommunicateNotRecordedByAPoisonedWriterStillAnnouncesWhenUnserved(t *testing.T) {
	s, _ := newExecutionSession(t)
	// COMMUNICATE goes through the synced door, which attempts a rollback on a
	// partial write; only a rollback that also fails leaves the writer
	// poisoned (attachEnvironmentPoisoningWrite), unlike the buffered door's
	// plain partial write (armEnvironmentPartialWrite).
	attachEnvironmentPoisoningWrite(t, s, errors.New("injected transcript write failure"), errors.New("injected rollback failure"))
	collectEvents := drainEvents(s)
	if err := s.deliverCommunicate(events.CommunicateData{CallID: "comm-poisoned", EndTurn: true, Message: "lost"}); err != nil {
		t.Fatalf("deliverCommunicate on an unserved session: %v", err)
	}
	if !s.attachedTranscript().Poisoned() {
		t.Fatal("setup: the writer was not poisoned")
	}
	s.Close()
	if got := countKind(collectEvents(), events.EventCommunicate); got != 1 {
		t.Fatalf("%d EventCommunicate for an unserved session's unrecorded message, want 1 (warn-and-continue)", got)
	}
	for _, turn := range entriesOfKind(transcriptTurnsOf(t, s), schema.TurnCommunicate) {
		t.Fatalf("a COMMUNICATE entry landed despite the poisoned writer: %+v", turn)
	}
}

// The communicate tool call itself succeeds for an unserved session even
// when its entry is not recorded: only a served session fails closed on an
// unrecorded COMMUNICATE (Task 27); an unserved one keeps today's
// warn-and-continue, so the model is told what a client was actually shown.
func TestCommunicateToolSucceedsWhenNotRecordedAndUnserved(t *testing.T) {
	s, _ := newExecutionSession(t)
	attachEnvironmentPoisoningWrite(t, s, errors.New("injected transcript write failure"), errors.New("injected rollback failure"))
	res := s.reg.ExecuteCall(context.Background(), s.env, communicateCallArgs("comm-poisoned", map[string]any{"content": "lost", "next": "send_and_end_turn"}))
	if res.IsError {
		t.Fatalf("communicate call failed on an unserved session despite warn-and-continue: %+v", res)
	}
	if !s.attachedTranscript().Poisoned() {
		t.Fatal("setup: the writer was not poisoned")
	}
}

func TestToolRepairIsRecordedAsANotice(t *testing.T) {
	s, adapter := newExecutionSession(t)
	s.registerTool("widget", "does a thing", widgetSchema(), func(context.Context, any) (any, error) { return "done", nil })
	adapter.Script(respond(agenttest.ToolCallResponse(llm.ToolCallData{ID: "w1", Name: "widget", Arguments: json.RawMessage(`{"path":"/x"}`)})))
	if _, err := s.ProcessInput(context.Background(), "call widget", nil); err != nil {
		t.Fatal(err)
	}
	notices := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnNotice)
	if len(notices) != 1 || notices[0].Notice.Kind != schema.NoticeToolRepair || notices[0].Notice.ToolRepair.CallID != "w1" || len(notices[0].Notice.ToolRepair.Changes) == 0 {
		t.Fatalf("notices = %+v", notices)
	}
}

func TestTurnLimitIsRecordedAsANotice(t *testing.T) {
	s, adapter := newExecutionSession(t)
	s.cfg.MaxToolRoundsPerInput = 1
	s.registerTool("widget", "does a thing", widgetSchema(), func(context.Context, any) (any, error) { return "done", nil })
	adapter.Script(respond(agenttest.ToolCallResponse(llm.ToolCallData{ID: "w1", Name: "widget", Arguments: json.RawMessage(`{"file_path":"/x"}`)})))
	if _, err := s.ProcessInput(context.Background(), "loop", nil); err == nil {
		t.Fatal("the tool-round cap did not end the input")
	}
	notices := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnNotice)
	if len(notices) != 1 || notices[0].Notice.Kind != schema.NoticeTurnLimit || notices[0].Notice.TurnLimit.MaxToolRoundsPerInput != 1 {
		t.Fatalf("notices = %+v", notices)
	}
	for _, turn := range entriesOfKind(transcriptTurnsOf(t, s), schema.TurnFailure) {
		t.Fatalf("a TURN_FAILURE already covers the limit: %+v", turn)
	}
}

func TestTranscriptOnlyWritesNeverEnterHistory(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(respond(agenttest.ToolCallResponse(communicateCallArgs("comm-1", map[string]any{"content": "halfway", "next": "send_and_continue"}))))
	if _, err := s.ProcessInput(context.Background(), "talk", nil); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range s.history {
		if turn.Kind.TranscriptOnly() {
			t.Fatalf("%s entered history", turn.Kind)
		}
	}
}
