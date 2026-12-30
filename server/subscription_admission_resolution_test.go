package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
)

// requestOutcome reduces a request error to the wire code the client saw, or 0
// for success, so the table below asserts dispositions and never copy.
func requestOutcome(err error) int {
	if err == nil {
		return 0
	}
	if wire, ok := errors.AsType[appwire.WireError](err); ok {
		return wire.Code
	}
	return -1
}

// The local subscription-admission resolver decides, per thread read and
// unsubscribe, whether the request is a subscribe against a thread this daemon
// serves. These cases pin what each input does to the request and subscription.
func TestLocalSubscriptionAdmissionDispositions(t *testing.T) {
	cases := []struct {
		name           string
		method         string
		params         any
		wantOutcome    int
		wantSubscribed int
	}{
		{"subscribing read of the served thread installs a subscription", appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: "local:th_1", Subscribe: true}, 0, 1},
		{"non-subscribing read installs nothing", appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: "local:th_1"}, 0, 0},
		{"subscribing read of an unknown thread is refused as unavailable", appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: "local:other", Subscribe: true}, appwire.CodeUnavailable, 0},
		{"undecodable read params are an invalid request", appwire.MethodThreadRead, json.RawMessage(`"not an object"`), appwire.CodeInvalidParams, 0},
	}
	for _, tc := range cases {
		tc.name = appwire.MethodThreadHistoryRead + "/" + tc.name
		tc.method = appwire.MethodThreadHistoryRead
		cases = append(cases, tc)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			t.Cleanup(srv.Close)
			setAppIdentity(t, srv, "local", "th_1")
			client := dialServerAppWire(t, srv)
			err := client.Request(context.Background(), tc.method, tc.params, nil)
			if got := requestOutcome(err); got != tc.wantOutcome {
				t.Fatalf("outcome = %d (%v), want %d", got, err, tc.wantOutcome)
			}
			if got := srv.AppSubscriberCount("th_1"); got != tc.wantSubscribed {
				t.Fatalf("subscribers = %d, want %d", got, tc.wantSubscribed)
			}
		})
	}
}

func TestLocalSubscriptionAdmissionUnsubscribe(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "th_1")
	client := dialServerAppWire(t, srv)
	ctx := context.Background()
	if _, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: "local:th_1", Subscribe: true}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// An unsubscribe naming a thread this daemon does not serve succeeds and
	// leaves the live subscription alone.
	if _, err := client.ThreadUnsubscribe(ctx, appwire.ThreadUnsubscribeParams{Ref: "local:other"}); err != nil {
		t.Fatalf("unknown unsubscribe: %v", err)
	}
	if got := srv.AppSubscriberCount("th_1"); got != 1 {
		t.Fatalf("subscribers after unknown unsubscribe = %d, want 1", got)
	}

	if _, err := client.ThreadUnsubscribe(ctx, appwire.ThreadUnsubscribeParams{Ref: "local:th_1"}); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	if got := srv.AppSubscriberCount("th_1"); got != 0 {
		t.Fatalf("subscribers after unsubscribe = %d, want 0", got)
	}

	err := client.Request(ctx, appwire.MethodThreadUnsubscribe, json.RawMessage(`"not an object"`), nil)
	if got := requestOutcome(err); got != appwire.CodeInvalidParams {
		t.Fatalf("undecodable unsubscribe outcome = %d (%v), want invalid params", got, err)
	}
}

// A request whose params cannot be decoded is Invalid, as on the hub; a read
// that does not subscribe, or a method the resolver does not admit, is
// NotSubscribe.
func TestLocalSubscriptionAdmissionIntent(t *testing.T) {
	cases := []struct {
		name   string
		method string
		params string
		want   appserver.SubscriptionAdmissionIntent
	}{
		{"undecodable read", appwire.MethodThreadRead, `"not an object"`, appserver.SubscriptionAdmissionInvalid},
		{"undecodable unsubscribe", appwire.MethodThreadUnsubscribe, `"not an object"`, appserver.SubscriptionAdmissionInvalid},
		{"non-subscribing read", appwire.MethodThreadRead, `{"ref":"local:th_1"}`, appserver.SubscriptionAdmissionNotSubscribe},
		{"other method", appwire.MethodPing, `"not an object"`, appserver.SubscriptionAdmissionNotSubscribe},
		{"subscribing read of the served thread", appwire.MethodThreadRead, `{"ref":"local:th_1","subscribe":true}`, appserver.SubscriptionAdmissionResolved},
		{"subscribing read of an unknown thread", appwire.MethodThreadRead, `{"ref":"local:other","subscribe":true}`, appserver.SubscriptionAdmissionUnresolved},
		{"legacy page cannot subscribe", appwire.MethodThreadTurnsList, `{"ref":"local:th_1","subscribe":true}`, appserver.SubscriptionAdmissionNotSubscribe},
		{"versioned page cannot subscribe", appwire.MethodThreadHistoryTurnsList, `{"ref":"local:th_1","subscribe":true}`, appserver.SubscriptionAdmissionNotSubscribe},
	}
	for _, tc := range cases {
		if tc.method == appwire.MethodThreadRead {
			tc.name = appwire.MethodThreadHistoryRead + "/" + tc.name
			tc.method = appwire.MethodThreadHistoryRead
			cases = append(cases, tc)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			t.Cleanup(srv.Close)
			setAppIdentity(t, srv, "local", "th_1")
			msg := appwire.Message{Request: &appwire.Request{Method: tc.method, Params: json.RawMessage(tc.params)}}
			if got := srv.resolveSubscriptionAdmission(msg).Intent; got != tc.want {
				t.Fatalf("intent = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestAdmissionStableOwnerSwapCancellation(t *testing.T) {
	probeAdmissionIdentitySwap(t, true, true)
}

func TestAdmissionChangedRootRejected(t *testing.T) {
	probeAdmissionIdentitySwap(t, false, true)
}

func TestAdmissionStableOwnerSwapSucceeds(t *testing.T) { probeAdmissionIdentitySwap(t, true, false) }

func probeAdmissionIdentitySwap(t *testing.T, sameOwner, unsubscribe bool) {
	t.Helper()
	for _, method := range []string{appwire.MethodThreadRead, appwire.MethodThreadHistoryRead} {
		t.Run(method, func(t *testing.T) {
			probeAdmissionIdentitySwapMethod(t, method, sameOwner, unsubscribe)
		})
	}
}

func probeAdmissionIdentitySwapMethod(t *testing.T, method string, sameOwner, unsubscribe bool) {
	t.Helper()
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	oldRef, newRef := "local:stable", "local:stable"
	params := appwire.ThreadReadParams{Ref: oldRef, Subscribe: true}
	if !sameOwner {
		oldRef, newRef = "local:old-workspace", "local:new-workspace"
		params.Ref = "" // A supported implicit-root request follows the root.
	}
	prepared, err := PrepareAppIdentityForRef("local", "old", oldRef, "")
	if err != nil {
		t.Fatal(err)
	}
	srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	// Ordered ingress has created its admission before dispatch reaches this
	// wrapper. Everything after the barrier is the real production handler.
	read := func(ctx context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return srv.handleAppThreadRead(ctx, p)
	}
	if method == appwire.MethodThreadHistoryRead {
		appserver.HandleTyped(srv.AppServer().Router(), method, func(ctx context.Context, p appwire.ThreadReadParams) (appwire.ThreadHistoryReadResponse, error) {
			response, err := read(appwire.WithHistoryServingFacts(ctx), p)
			return appwire.HistoryReadResponse(response), err
		})
	} else {
		appserver.HandleTyped(srv.AppServer().Router(), method, read)
	}
	client := dialServerAppWire(t, srv)
	done := make(chan error, 1)
	go func() {
		done <- client.Request(ctx, method, params, nil)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("handler barrier not reached")
	}
	prepared, err = PrepareAppIdentityForRef("local", "new", newRef, "")
	if err != nil {
		t.Fatal(err)
	}
	srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
	if unsubscribe {
		if _, err := client.ThreadUnsubscribe(ctx, appwire.ThreadUnsubscribeParams{Ref: newRef}); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	select {
	case err := <-done:
		if unsubscribe || !sameOwner {
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
				t.Errorf("stale read error=%v, want unavailable", err)
			}
		} else if err != nil {
			t.Fatalf("same-owner read rejected: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("read blocked")
	}
	want := 0
	if sameOwner && !unsubscribe {
		want = 1
	}
	if got := srv.AppSubscriberCount("new"); got != want {
		t.Errorf("new-identity registration=%d, want %d", got, want)
	}
	if got := srv.AppSubscriberCount("old"); got != 0 {
		t.Errorf("stale old-identity registration=%d, want 0", got)
	}
}
