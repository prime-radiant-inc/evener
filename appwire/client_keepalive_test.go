package appwire

import (
	"bytes"
	"context"
	"errors"
	"log"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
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
	testwait.Receive(t, "the keepalive loop to return", done)
}

func runKeepaliveTearDown(t *testing.T, client *Client, pongTimeout time.Duration) {
	t.Helper()
	client.startWithKeepalive(t.Context(), time.Millisecond, pongTimeout)
	select {
	case _, ok := <-client.Notifications():
		if ok {
			t.Fatal("expected notifications channel to close, got a value")
		}
	case <-time.After(time.Second):
		t.Fatal("keepalive did not tear down the client")
	}
}

func TestClientKeepaliveTearsDownOnPingFailureOrPongTimeout(t *testing.T) {
	cases := []struct {
		name        string
		transport   func() (Transport, *pingingTransport)
		pongTimeout time.Duration
	}{
		{
			name: "ping failure",
			transport: func() (Transport, *pingingTransport) {
				base := newPingingTransport()
				base.pingFails.Store(true)
				return base, base
			},
			pongTimeout: 50 * time.Millisecond,
		},
		{
			name: "pong timeout",
			transport: func() (Transport, *pingingTransport) {
				base := newPingingTransport()
				return &blockingPingerTransport{base}, base
			},
			pongTimeout: 5 * time.Millisecond,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport, base := tc.transport()
			runKeepaliveTearDown(t, NewClient(transport), tc.pongTimeout)
			if !base.closed.Load() {
				t.Fatalf("keepalive did not close the transport after %s", tc.name)
			}
		})
	}
}

// These tests run serially because the standard log writer is process-wide.
// A nil logger leaves the client's default sink untouched.
func captureKeepaliveLog(t *testing.T, logger *slog.Logger) *bytes.Buffer {
	t.Helper()
	var globalLog bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&globalLog)
	t.Cleanup(func() { log.SetOutput(prev) })

	client := NewClient(&blockingPingerTransport{newPingingTransport()})
	if logger != nil {
		client.SetLogger(logger)
	}
	runKeepaliveTearDown(t, client, 5*time.Millisecond)
	return &globalLog
}

// A pong timeout must identify the keepalive failure in the installed sink.
// The standard logger would write into the live TUI on stderr.
func TestClientKeepaliveLogsTearDown(t *testing.T) {
	var sink bytes.Buffer
	globalLog := captureKeepaliveLog(t, slog.New(slog.NewTextHandler(&sink, nil)))

	// The log line is written before closeFn runs, and the teardown the helper
	// waited for is what closeFn caused, so the line is already in the buffer.
	logged := sink.String()
	for _, want := range []string{"keepalive", "ping_interval", "pong_timeout", "err="} {
		if !strings.Contains(logged, want) {
			t.Fatalf("keepalive teardown sink lacks %q; got:\n%s", want, logged)
		}
	}
	if globalLog.Len() != 0 {
		t.Fatalf("keepalive teardown wrote to the standard log package's writer (would corrupt a live TUI render, issue #783); got:\n%s", globalLog.String())
	}
}

func TestClientKeepaliveDefaultLoggerDiscards(t *testing.T) {
	globalLog := captureKeepaliveLog(t, nil)
	if globalLog.Len() != 0 {
		t.Fatalf("keepalive teardown wrote to the standard log package's writer with no sink configured; got:\n%s", globalLog.String())
	}
}
