package agent

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A turn failure whose TURN_FAILURE entry is not recorded is not marked
// recorded: only the live error shows it.
func TestRoundEventsAnUnrecordedTurnFailureErrorIsNotMarkedRecorded(t *testing.T) {
	s, adapter := newExecutionSession(t)
	served := serveFailClosedSession(s)
	refuseEntries(t, s, schema.TurnFailure)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 401, "bad key", nil, nil)
	})
	if _, err := s.ProcessInput(context.Background(), "fail", nil); err == nil {
		t.Fatal("the failing request succeeded")
	}
	evs := served.settle(t, s)
	if failures := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnFailure); len(failures) != 0 {
		t.Fatalf("setup: %d TURN_FAILURE entries recorded, want none", len(failures))
	}
	var errs []events.ErrorData
	for _, ev := range evs {
		if data, ok := ev.Data.(events.ErrorData); ok {
			errs = append(errs, data)
		}
	}
	if len(errs) != 1 || errs[0].Recorded {
		t.Fatalf("error events = %+v, want one not marked recorded", errs)
	}
}

// The fail-closed diagnostic is recorded nowhere: it is not marked recorded.
func TestRoundEventsTheFailClosedDiagnosticIsNotMarkedRecorded(t *testing.T) {
	s, _ := newFailClosedSession(t, func(point string) error {
		if point == "new_transcript" {
			return errors.New("disk full")
		}
		return nil
	})
	served := serveFailClosedSession(s)
	if _, err := s.ProcessInput(context.Background(), "hello", nil); !errors.Is(err, ErrTranscriptFailedClosed) {
		t.Fatalf("input on a failed-closed session = %v, want the fail-closed refusal", err)
	}
	evs := served.settle(t, s)
	if failClosedDiagnostics(evs) != 1 {
		t.Fatal("no fail-closed diagnostic")
	}
	for _, ev := range evs {
		if data, ok := ev.Data.(events.ErrorData); ok && data.Recorded {
			t.Fatalf("error %+v is marked recorded", data)
		}
	}
}
