package hub

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/testwait"
)

// deliveryBarrier is the notification a test sends after the frames it cares
// about. A connection delivers in the order it was handed frames, so whatever
// the hub sent a client before the barrier arrives before it.
const deliveryBarrier = "test/alias-barrier"

// notificationsUntilBarrier returns everything client receives before the next
// deliveryBarrier, which the caller has already sent.
func notificationsUntilBarrier(t *testing.T, client *appwire.Client) []appwire.Notification {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	var got []appwire.Notification
	for {
		select {
		case notification, ok := <-client.Notifications():
			if !ok {
				t.Fatal("client notification stream closed before barrier")
			}
			if notification.Method == deliveryBarrier {
				return got
			}
			got = append(got, notification)
		case <-timer.C:
			t.Fatal("timed out waiting for the delivery barrier")
		}
	}
}

// requireNothingDelivered fails if the hub has sent any of the clients a
// notification they have not read yet. The caller must first know that the hub
// finished the work that could have sent one, and that the clients'
// subscriptions are not still buffering (awaitLiveHubSubscriptions).
func requireNothingDelivered(t *testing.T, server *appserver.Server, clients ...*appwire.Client) {
	t.Helper()
	server.BroadcastAll(deliveryBarrier, map[string]any{})
	for i, client := range clients {
		for _, got := range notificationsUntilBarrier(t, client) {
			t.Errorf("client %d received %s %s, want nothing", i, got.Method, got.Params)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

type relaySubscribeResult struct {
	notifications <-chan appwire.Notification
	err           error
}

type scriptedRelaySource struct {
	relayLifecycleSource
	id             string
	results        chan relaySubscribeResult
	subscribeCalls chan struct{}
}

func (s *scriptedRelaySource) ID() string {
	if s.id != "" {
		return s.id
	}
	return s.relayLifecycleSource.ID()
}

func (s *scriptedRelaySource) SubscribeThread(ctx context.Context, _ appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	select {
	case s.subscribeCalls <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case result := <-s.results:
		return result.notifications, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *scriptedRelaySource) relaySubscribeResults() chan<- relaySubscribeResult {
	return s.results
}

func (s *scriptedRelaySource) relaySubscribeCalls() <-chan struct{} {
	return s.subscribeCalls
}

// scriptedRelayHandshakeSource is a relay source whose SubscribeThread calls
// drain subscribeCalls and take their answer from the relaySubscribeResults
// channel, so a test can handshake one subscription at a time.
type scriptedRelayHandshakeSource interface {
	relaySubscribeResults() chan<- relaySubscribeResult
	relaySubscribeCalls() <-chan struct{}
}

// openScriptedRelay opens one subscribed ThreadRead for client and runs the
// first-subscribe handshake against source: wait for the source call, answer it
// with a notifications channel, and wait for the read to finish. It returns the
// channel the test drives notifications through.
func openScriptedRelay(t *testing.T, client *appwire.Client, source scriptedRelayHandshakeSource, params appwire.ThreadReadParams) <-chan appwire.Notification {
	t.Helper()
	readErr := make(chan error, 1)
	go func() {
		_, err := client.ThreadRead(context.Background(), params)
		readErr <- err
	}()
	awaitRelaySubscribeCall(t, source.relaySubscribeCalls())
	notifications := make(chan appwire.Notification)
	source.relaySubscribeResults() <- relaySubscribeResult{notifications: notifications}
	awaitRelayThreadRead(t, readErr)
	return notifications
}

func awaitRelaySubscribeCall(t *testing.T, calls <-chan struct{}) {
	t.Helper()
	select {
	case <-calls:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for relay subscribe call")
	}
}

func relayDeltaNotification(t *testing.T, threadID, ref, delta string) appwire.Notification {
	t.Helper()
	return appwire.Notification{
		Method: appwire.NotifyOverlayDelta,
		Params: testRawJSON(t, appwire.OverlayDeltaParams{
			ThreadID: threadID,
			Ref:      ref,
			Delta:    delta,
		}),
	}
}

// codexRelayThread returns the relay-source thread fixture the codex
// subscription scenarios key on: ID and session pinned to threadID, send
// capability on the codex ref.
func codexRelayThread(threadID string) appwire.Thread {
	return appwire.Thread{
		ID:        threadID,
		SessionID: threadID,
		Source:    "codex",
		Evener:    appwire.EvenerThread{Ref: "codex:" + threadID, Capabilities: appwire.ThreadCapabilities{Send: true}},
	}
}

// requireOffRelay proves client no longer hears ref's relay. The relay retires
// with its last subscriber, so a second client subscribes to give the source
// something to publish to. That client reading the second frame proves the
// first one has been sent to everyone it was going to reach.
func requireOffRelay(t *testing.T, srv *httptest.Server, web *WebServer, source *relayBroadcastSource, client *appwire.Client, ref string) {
	t.Helper()
	testwait.Until(t, "the relay to release its source subscription", func() bool {
		select {
		case <-source.canceled:
			return true
		default:
			return false
		}
	})
	subscriber := dialHubRPCInitialized(t, srv)
	if _, err := subscriber.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
		t.Fatalf("second client ThreadRead: %v", err)
	}
	expectRelaySubscription(t, source.subscribed)
	awaitLiveHubSubscriptions(t, web.appRPC, 1)
	for _, delta := range []string{"after unsubscribe", "and again"} {
		source.notifications <- appwire.Notification{
			Method: appwire.NotifyOverlayDelta,
			Params: testRawJSON(t, appwire.OverlayDeltaParams{ThreadID: source.thread.ID, Ref: ref, Delta: delta}),
		}
		expectRelayDelta(t, subscriber.Notifications(), delta)
	}
	requireNothingDelivered(t, web.appRPC, client)
}
