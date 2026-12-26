package appwire

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// pingingTransport implements Transport + Pinger. Ping fails once armed, and
// Close unblocks Recv with an error — modeling a real WS transport, where
// closing the conn makes the read return.
type pingingTransport struct {
	reads     chan Message
	closeCh   chan struct{}
	pingFails atomic.Bool
	closed    atomic.Bool
}

func newPingingTransport() *pingingTransport {
	return &pingingTransport{reads: make(chan Message, 8), closeCh: make(chan struct{})}
}

func (p *pingingTransport) Send(context.Context, Message) error { return nil }

func (p *pingingTransport) Recv(ctx context.Context) (Message, error) {
	select {
	case msg := <-p.reads:
		return msg, nil
	case <-p.closeCh:
		return Message{}, errors.New("transport closed")
	case <-ctx.Done():
		return Message{}, ctx.Err()
	}
}

func (p *pingingTransport) Ping(ctx context.Context) error {
	if p.pingFails.Load() {
		return errors.New("ping failed")
	}
	return nil
}

func (p *pingingTransport) Close() error {
	if p.closed.CompareAndSwap(false, true) {
		close(p.closeCh)
	}
	return nil
}

func TestClientKeepaliveTearsDownOnPingFailure(t *testing.T) {
	transport := newPingingTransport()
	client := NewClient(transport)

	ctx := t.Context()
	client.startWithKeepalive(ctx, time.Millisecond, 50*time.Millisecond)

	transport.pingFails.Store(true)

	select {
	case _, ok := <-client.Notifications():
		if ok {
			t.Fatal("expected notifications channel to close, got a value")
		}
	case <-time.After(time.Second):
		t.Fatal("keepalive did not tear down the client after a failed ping")
	}
	if !transport.closed.Load() {
		t.Fatal("keepalive did not close the transport after a failed ping")
	}
}

// blockingPingerTransport is a pingingTransport whose Ping blocks until the
// ping context is cancelled, simulating a peer that never responds to pings.
// This exercises the pong-timeout branch of runClientKeepalive.
type blockingPingerTransport struct {
	*pingingTransport
}

func (b *blockingPingerTransport) Ping(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestClientKeepaliveTearsDownOnPongTimeout(t *testing.T) {
	base := newPingingTransport()
	transport := &blockingPingerTransport{base}
	client := NewClient(transport)

	ctx := t.Context()
	// 1 ms interval, 5 ms pong timeout: the blocking Ping will always exceed the
	// timeout, so runClientKeepalive must close the transport. The outer 1 s
	// deadline provides ample headroom under scheduler pressure.
	client.startWithKeepalive(ctx, time.Millisecond, 5*time.Millisecond)

	select {
	case _, ok := <-client.Notifications():
		if ok {
			t.Fatal("expected notifications channel to close, got a value")
		}
	case <-time.After(time.Second):
		t.Fatal("keepalive did not tear down the client after pong timeout")
	}
	if !transport.closed.Load() {
		t.Fatal("keepalive did not close the transport after pong timeout")
	}
}

func TestClientWithoutPingerHasNoKeepalive(t *testing.T) {
	// memoryTransport is not a Pinger; Start must not spuriously close it.
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)

	select {
	case <-client.Notifications():
		t.Fatal("notifications channel closed without any transport error")
	case <-time.After(50 * time.Millisecond):
	}
}

// A keepalive loop must end with its context, or every canceled client would
// leave a ticker goroutine behind.
func TestRunClientKeepaliveReturnsWhenContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	done := make(chan struct{})
	go func() {
		runClientKeepalive(ctx, newPingingTransport(), func() error { return nil }, time.Hour, time.Hour, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("keepalive loop kept running after its context was canceled")
	}
}

// TestClientKeepaliveTearsDownOnPingFailureOrPongTimeout pins the two keepalive
// teardown causes: a ping returning an error, and a ping that exceeds the pong
// timeout.
func TestClientKeepaliveTearsDownOnPingFailureOrPongTimeout(t *testing.T) {
	cases := []struct {
		name        string
		transport   func() (Transport, *pingingTransport)
		interval    time.Duration
		pongTimeout time.Duration
		fatalWait   string
		fatalClosed string
	}{
		{
			name: "ping failure",
			transport: func() (Transport, *pingingTransport) {
				base := newPingingTransport()
				base.pingFails.Store(true)
				return base, base
			},
			interval:    time.Millisecond,
			pongTimeout: 50 * time.Millisecond,
			fatalWait:   "keepalive did not tear down the client after a failed ping",
			fatalClosed: "keepalive did not close the transport after a failed ping",
		},
		{
			name: "pong timeout",
			transport: func() (Transport, *pingingTransport) {
				base := newPingingTransport()
				return &blockingPingerTransport{base}, base
			},
			interval:    time.Millisecond,
			pongTimeout: 5 * time.Millisecond,
			fatalWait:   "keepalive did not tear down the client after pong timeout",
			fatalClosed: "keepalive did not close the transport after pong timeout",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport, base := tc.transport()
			client := NewClient(transport)
			client.startWithKeepalive(t.Context(), tc.interval, tc.pongTimeout)

			select {
			case _, ok := <-client.Notifications():
				if ok {
					t.Fatal("expected notifications channel to close, got a value")
				}
			case <-time.After(time.Second):
				t.Fatal(tc.fatalWait)
			}
			if !base.closed.Load() {
				t.Fatal(tc.fatalClosed)
			}
		})
	}
}
