package agent

import (
	"testing"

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
	if items := restored.SteeringQueueSnapshot(); len(items) != 1 || items[0].Text != pending[0].Text {
		t.Fatalf("restored %d notices, want the original notice before any new disclosure", len(items))
	}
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
