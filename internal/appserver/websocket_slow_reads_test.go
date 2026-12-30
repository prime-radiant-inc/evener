package appserver

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestServeWebSocketHistoryItemsFetchDoesNotHoldOrderedRequests pins why
// evener/thread/history/items/fetch dispatches concurrently: a body fetch can
// wait out a slow WAN or SSH round trip, and the client sends it on the same
// connection its turn starts and approvals ride.
func TestServeWebSocketHistoryItemsFetchDoesNotHoldOrderedRequests(t *testing.T) {
	requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodThreadHistoryItemsFetch,
		appwire.ThreadHistoryItemsFetchParams{
			Ref:         "local:th_1",
			Incarnation: "inc",
			Positions:   []appwire.ThreadItemPosition{{Entry: 1}},
		},
		appwire.ThreadHistoryItemsFetchResponse{})
}

// requireSlowMethodDoesNotHoldOrderedRequests parks a handler for method,
// then requires an ordered request issued behind it on the same connection to
// answer before the parked one is released.
func requireSlowMethodDoesNotHoldOrderedRequests[P, R any](t *testing.T, method string, params P, reply R) {
	t.Helper()
	server, httpServer, started, release := parkedMethodServer[P](t, method, reply)
	HandleTyped(server.Router(), appwire.MethodThreadModelSet, func(_ context.Context, _ appwire.ThreadModelSetParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, nil
	})
	client := dialAppWireClient(t, httpServer)
	ctx := context.Background()

	slowDone := make(chan error, 1)
	go func() {
		var out R
		slowDone <- client.Request(ctx, method, params, &out)
	}()
	waitFor(t, method+" to start", started)

	orderedDone := make(chan error, 1)
	go func() {
		orderedDone <- client.ThreadModelSet(ctx, appwire.ThreadModelSetParams{Ref: "local:th_1", ModelProvider: "p", Model: "m"})
	}()
	if err := waitFor(t, "an ordered request to answer while "+method+" is parked", orderedDone); err != nil {
		t.Fatalf("ordered request failed: %v", err)
	}

	release()
	if err := waitFor(t, method+" to answer once released", slowDone); err != nil {
		t.Fatalf("%s failed: %v", method, err)
	}
}

// TestServeWebSocketSlowMethodsDoNotHoldOrderedRequests pins the set of
// slow read methods that dispatch concurrently over a real WebSocket: each
// one must answer an ordered request issued behind it before it is released.
func TestServeWebSocketSlowMethodsDoNotHoldOrderedRequests(t *testing.T) {
	cases := []struct {
		name string
		run  func(*testing.T)
	}{
		{"slow activity read", func(t *testing.T) {
			requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodEvenerActivityRead, appwire.ActivityReadParams{}, appwire.ActivityReadResponse{Sessions: []appwire.SessionActivity{}})
		}},
		{"slow jobs list", func(t *testing.T) {
			requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodEvenerJobsList, appwire.JobsListParams{Ref: "local:th_1"}, appwire.JobsListResponse{})
		}},
		{"history read", func(t *testing.T) {
			requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodThreadHistoryRead, appwire.ThreadReadParams{Ref: "local:th_1"}, appwire.ThreadHistoryReadResponse{})
		}},
		{"history page", func(t *testing.T) {
			requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodThreadHistoryTurnsList, appwire.ThreadTurnsListParams{Ref: "local:th_1"}, appwire.ThreadHistoryTurnsListResponse{})
		}},
		{"slow upgrade", func(t *testing.T) {
			requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodEvenerUpgrade, appwire.UpgradeParams{Requested: "snapshot"}, appwire.UpgradeResponse{})
		}},
		{"session activity summary", func(t *testing.T) {
			requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodEvenerThreadActivityRead, appwire.SessionActivityReadParams{Ref: "local:child"}, appwire.SessionActivitySummary{})
		}},
		{"session activity delegates", func(t *testing.T) {
			requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodEvenerThreadDelegatesList, appwire.SessionActivityListParams{Ref: "local:child"}, appwire.SessionDelegatesResponse{})
		}},
		{"session activity jobs", func(t *testing.T) {
			requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodEvenerThreadJobsList, appwire.SessionActivityListParams{Ref: "local:child"}, appwire.SessionJobsResponse{})
		}},
		{"session activity watches", func(t *testing.T) {
			requireSlowMethodDoesNotHoldOrderedRequests(t, appwire.MethodEvenerThreadWatchesList, appwire.SessionActivityListParams{Ref: "local:child"}, appwire.SessionWatchesResponse{})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}
