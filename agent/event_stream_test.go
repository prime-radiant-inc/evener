package agent

import (
	"testing"

	"primeradiant.com/evener/agent/events"
)

// An unread child drops locally but still forwards its events to the parent.
// Closing the stream is what ends both routes.
func TestEventStreamDistinguishesDroppedFromClosed(t *testing.T) {
	t.Parallel()
	stream := newEventStream(1)
	var deadline closeDeadline
	ctx := t.Context()
	ev := events.New(events.WarningData{})
	if open, sent := stream.send(ctx, ctx, &deadline, ev); !open || !sent {
		t.Fatalf("first send: open=%t sent=%t", open, sent)
	}
	if open, sent := stream.send(ctx, ctx, &deadline, ev); !open || sent {
		t.Fatalf("saturated observer: open=%t sent=%t", open, sent)
	}
	stream.close()
	if open, sent := stream.send(ctx, ctx, &deadline, ev); open || sent {
		t.Fatalf("send after close: open=%t sent=%t", open, sent)
	}
}
