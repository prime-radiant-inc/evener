package agent

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestDeferredSchemaPendingNoticeSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	trigger := toolRoundDisclosures{needReadTranscript: true}
	sess.steerToolRoundSchemaDisclosures(trigger)
	pending := sess.SteeringQueueSnapshot()
	id := sess.ID()
	sess.Close()
	if len(pending) != 1 {
		t.Fatalf("queued %d notices, want 1", len(pending))
	}
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	restored.steerToolRoundSchemaDisclosures(trigger)
	items := restored.SteeringQueueSnapshot()
	if len(items) != 1 || items[0].Text != pending[0].Text {
		t.Errorf("repeat trigger on restore left %d queued notices, want only the original", len(items))
	}
}

func TestDeferredSchemaAbandonedNoticeAndUserEchoDoNotSuppressDelivery(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withStateDir(t.TempDir()))
	trigger := toolRoundDisclosures{needReadTranscript: true}
	sess.steerToolRoundSchemaDisclosures(trigger)
	first, ok := sess.popSteeringHead()
	if !ok {
		t.Fatal("fixture did not enqueue a notice")
	}
	// The original was removed without delivery. A user quotes its exact bytes.
	echo := schema.NewTurn(schema.TurnUserInput, llm.User(first.Text))
	sess.recordTurn(echo, echo)
	sess.steerToolRoundSchemaDisclosures(trigger)
	second := sess.SteeringQueueSnapshot()
	if len(second) != 1 || second[0].Text != first.Text {
		t.Errorf("trigger after abandoned delivery left %d notices, want one fresh copy", len(second))
	}
}

func TestDeferredSchemaOrdinaryInboxQuoteDoesNotReplaceFirstNotice(t *testing.T) {
	t.Parallel()
	source := newSession(t)
	source.steerToolRoundSchemaDisclosures(toolRoundDisclosures{needReadTranscript: true})
	notice, ok := source.popSteeringHead()
	if !ok {
		t.Fatal("source session did not produce the definition")
	}
	var sess *Session
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		if err := sess.Steer(notice.Text); err != nil {
			t.Fatal(err)
		}
		return agenttest.ToolCallResponse(communicateCall("inbox", "ok"))
	}, func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(useSkillCall("skill", "reading-transcripts"))
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	sess = newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	ctx := tripwireCtx(t)
	for _, input := range []string{"end turn", "load skill"} {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	var body struct{ Inbox []string }
	if err := json.Unmarshal([]byte(requestToolResult(reqs[1], "inbox")), &body); err != nil || len(body.Inbox) != 1 || body.Inbox[0] != notice.Text {
		t.Fatalf("expected the complete ordinary quote in the inbox: entries=%d err=%v", len(body.Inbox), err)
	}
	if got := len(requestNoticeSchemas(reqs[2], "read_transcript")) - len(requestNoticeSchemas(reqs[1], "read_transcript")); got != 1 {
		t.Fatalf("new automatic definitions after ordinary quote: got %d, want 1", got)
	}
}
