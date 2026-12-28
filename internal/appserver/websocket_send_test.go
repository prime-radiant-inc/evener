package appserver

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

type blockingSendTransport struct {
	sendStarted chan struct{}
	sendDone    chan struct{}
}

func newBlockingSendTransport() *blockingSendTransport {
	return &blockingSendTransport{
		sendStarted: make(chan struct{}),
		sendDone:    make(chan struct{}),
	}
}

func (t *blockingSendTransport) Send(ctx context.Context, _ appwire.Message) error {
	close(t.sendStarted)
	<-ctx.Done()
	close(t.sendDone)
	return ctx.Err()
}

type deadlineCapturingTransport struct {
	deadline chan bool
}

func (t *deadlineCapturingTransport) Send(ctx context.Context, _ appwire.Message) error {
	_, ok := ctx.Deadline()
	t.deadline <- ok
	return nil
}

func TestWebSocketSendLoopCancelsBlockedWriteWithConnectionContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	send := make(chan appwire.Message, 1)
	transport := newBlockingSendTransport()
	done := make(chan struct{})

	go func() {
		defer close(done)
		runWebSocketSendLoop(ctx, transport, send)
	}()
	send <- appwire.NotificationMessage("thread/status/changed", map[string]any{"threadId": "th_1"})

	testwait.Receive(t, "the send to start", transport.sendStarted)

	cancel()

	testwait.Receive(t, "the blocked send to observe connection context cancellation", transport.sendDone)
	testwait.Receive(t, "the send loop to exit after the blocked write was canceled", done)
}

func TestWebSocketSendLoopBoundsEachWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	send := make(chan appwire.Message, 1)
	transport := &deadlineCapturingTransport{deadline: make(chan bool, 1)}
	done := make(chan struct{})

	go func() {
		defer close(done)
		runWebSocketSendLoop(ctx, transport, send)
	}()
	send <- appwire.NotificationMessage("thread/status/changed", map[string]any{"threadId": "th_1"})

	ok := testwait.Receive(t, "the send to start", transport.deadline)
	if !ok {
		t.Fatal("send context did not include a deadline")
	}

	cancel()
	testwait.Receive(t, "the send loop to exit after context cancellation", done)
}

// The send loop ends when its context is canceled with nothing queued, and when
// the outbound channel is closed.
func TestWebSocketSendLoopEndsWithContextAndWithClosedChannel(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	closed := make(chan appwire.Message)
	close(closed)

	for name, run := range map[string]func(){
		"canceled context": func() { runWebSocketSendLoop(canceled, &deadlineCapturingTransport{}, make(chan appwire.Message)) },
		"closed channel":   func() { runWebSocketSendLoop(context.Background(), &deadlineCapturingTransport{}, closed) },
	} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			run()
		}()
		testwait.Receive(t, "the send loop to stop after "+name, done)
	}
}
