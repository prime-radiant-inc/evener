package appserver

import (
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
