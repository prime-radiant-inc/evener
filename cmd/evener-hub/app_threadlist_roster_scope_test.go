package hub

import (
	"context"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
)

// A thread/list request stamps every row it merges, but the roster answers
// those rows ask are the request's: one publication serves the whole response.
// Counting the package's listing seam — the scan liveDaemonForThread falls
// back to for a thread that is not a live daemon's current session — pins that
// the request resolves the roster once. Saved-only rows are the ones that
// miss, so their count is what a per-row shape multiplies.
func TestThreadListResolvesRosterAnswersOncePerRequest(t *testing.T) {
	const liveRows, savedOnlyRows = 200, 50
	cfg := benchThreadListHub(t, liveRows, savedOnlyRows)
	sources := newHubSourceRegistry(cfg)
	params := appwire.ThreadListParams{SourceIDs: []string{"local"}, IncludeSubagents: true}

	var scans atomic.Int64
	previous := hubRosterList
	hubRosterList = func(r *hubcore.Roster) []hubcore.LiveEntry {
		scans.Add(1)
		return previous(r)
	}
	t.Cleanup(func() { hubRosterList = previous })

	response, err := hubThreadList(context.Background(), cfg, sources, params)
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	if len(response.Data) == 0 {
		t.Fatal("hubThreadList returned no rows")
	}
	if got := scans.Load(); got > 1 {
		t.Fatalf("one thread/list request over %d rows scanned the roster listing %d times; the request's roster answers must be resolved once, not once per row", len(response.Data), got)
	}
}

// Discovery stamps rows in the list core and again after paging. Both passes
// must answer from the publication the request bound, not from a second
// capture: a refresh between them could otherwise return a row selected under
// one publication and stamped under another.
func TestThreadFactsReuseTheBoundPublication(t *testing.T) {
	live := hubcore.LiveEntry{
		Entry:              rendezvous.Entry{PID: 1, SourceID: "local", ThreadID: "parent", SessionID: "parent"},
		SessionID:          "parent",
		RunningSubagentIDs: []string{"child"},
	}
	bound := requestThreadFacts(hubcore.WebConfig{Roster: hubcore.NewRosterWithEntries(live)})
	empty := hubcore.WebConfig{Roster: hubcore.NewRosterWithEntries()}
	if requestThreadFacts(empty).subagentActive("child") {
		t.Fatal("fixture bound a child the empty roster does not run")
	}
	ctx := withHubThreadFacts(context.Background(), bound)
	if !requestThreadFactsFor(ctx, empty).subagentActive("child") {
		t.Fatal("a request that already bound its roster publication captured a second one; both stamping passes must answer from the bound facts")
	}
}
