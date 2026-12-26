package llm

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestChanStream_Close_UnblocksBlockedSend(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		_, cancel := context.WithCancel(context.Background())
		s := NewChanStream(cancel)

		// Fill the buffer. The constructor uses a fixed buffer size, so the next send
		// should block until Close closes the channel.
		for i := range 128 {
			s.Send(StreamEvent{Type: StreamEventProviderEvent, Raw: map[string]any{"i": i}})
		}

		sent := make(chan struct{})
		done := make(chan struct{})
		go func() {
			close(sent)
			s.Send(StreamEvent{Type: StreamEventProviderEvent})
			// Simulate a producer that finishes after being unblocked by Close.
			s.CloseSend()
			close(done)
		}()
		<-sent

		// Give the goroutine a moment to become blocked on Send. The fake clock
		// advances only once every goroutine is blocked.
		time.Sleep(20 * time.Millisecond)

		closed := make(chan struct{})
		go func() {
			_ = s.Close()
			close(closed)
		}()

		select {
		case <-closed:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("Close blocked; expected it to return promptly")
		}
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("blocked Send did not unblock after Close")
		}
	})
}

// Once Close has signalled senders to stop, Send drops the event instead of
// queueing it into the buffer, even while the producer has not called CloseSend.
func TestChanStream_SendAfterCloseSignalDropsEvents(t *testing.T) {
	t.Parallel()
	s := NewChanStream(nil)
	go func() { _ = s.Close() }()
	<-s.closing

	// A select that ignored the signal would queue about half of these.
	for range 100 {
		s.Send(StreamEvent{Type: StreamEventProviderEvent})
	}
	s.CloseSend()
	for ev := range s.Events() {
		t.Fatalf("event %+v was queued after Close signalled senders to stop", ev)
	}
}

func TestChanStream_SendAfterClose_DoesNotPanic(t *testing.T) {
	t.Parallel()
	_, cancel := context.WithCancel(context.Background())
	s := NewChanStream(cancel)
	s.CloseSend()
	_ = s.Close()
	s.Send(StreamEvent{Type: StreamEventProviderEvent})
}

// TestChanStream_NoRaceProducerVsConsumerClose drives the single-producer
// contract under -race: one producer goroutine Sends a stream then CloseSends,
// while the consumer reads Events() and triggers Close mid-stream. Confirms the
// removed Send recover() was unnecessary — no race, no send-on-closed panic.
func TestChanStream_NoRaceProducerVsConsumerClose(t *testing.T) {
	t.Parallel()
	for range 50 {
		_, cancel := context.WithCancel(context.Background())
		s := NewChanStream(cancel)
		go func() {
			defer s.CloseSend()
			for range 100 {
				s.Send(StreamEvent{Type: StreamEventTextDelta, Delta: "x"})
			}
		}()
		n := 0
		for range s.Events() {
			n++
			if n == 5 {
				go func() { _ = s.Close() }()
			}
		}
	}
}
