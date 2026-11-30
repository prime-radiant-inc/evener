package appsource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
)

// TestLocalItemCandidatesKeepsFullViewLimit proves the local source accepts the
// raised full-view limit a view-aware request validator allows, forwards it on
// the snapshot read, and selects the same number of candidates.
func TestLocalItemCandidatesKeepsFullViewLimit(t *testing.T) {
	const limit = appwire.TranscriptItemPageLimit + 5
	daemon := appserver.NewServer(appserver.ServerConfig{
		ServerName: "daemon",
		SourceID:   "local",
		Features:   appwire.FeatureSet{HistoryOutlineV1: true},
	})
	var readParams appwire.ThreadReadParams
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		if err := appwire.ValidateThreadReadParams(params); err != nil {
			return appwire.ThreadReadResponse{}, appwire.InvalidParams(err.Error())
		}
		readParams = params
		return itemReadResponse(positionedItems(1, limit), ""), nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(httpServer.Close)
	source := newTestLocalDaemonSource(httpServer)

	result, err := source.ListItemCandidates(t.Context(), appwire.ThreadTurnsListParams{
		Ref:       "local:th_1",
		ItemsView: string(appwire.TurnItemsViewFull),
		ItemLimit: limit,
	})
	if err != nil {
		t.Fatalf("ListItemCandidates full view itemLimit %d: %v", limit, err)
	}
	if readParams.ItemsView != string(appwire.TurnItemsViewFull) || readParams.ItemLimit != limit {
		t.Fatalf("daemon read params itemsView=%q itemLimit=%d, want %q and %d", readParams.ItemsView, readParams.ItemLimit, appwire.TurnItemsViewFull, limit)
	}
	if got := len(result.Candidates.Candidates); got != limit {
		t.Fatalf("ListItemCandidates returned %d candidates, want %d", got, limit)
	}
}
