package hub

import (
	"context"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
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

// The ACP probe that decides whether a merged row keeps its negotiated
// capabilities must answer from the request's publication. A live roster read
// could authorize mutations from a publication the rest of the row did not
// come from — for a delegate the roster published after the request captured
// its facts, that turns archive resume off for a row the hub cannot vouch for.
func TestACPMergeProbesTheBoundPublication(t *testing.T) {
	cfg, id := savedACPMCPThread(t, true)
	cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry:             rendezvous.Entry{SourceID: "local", ThreadID: id, SessionID: id},
		SessionID:         id,
		CapabilitiesKnown: true,
	})
	live := appwire.Thread{
		ID:        id,
		SessionID: id,
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: appwire.LocalRef(id).String()},
	}
	probed, err := mergePastMetadataForList(withHubThreadFacts(t.Context(), requestThreadFacts(cfg)), cfg, "local", live)
	if err != nil {
		t.Fatalf("merge a row whose bound publication knows its owner: %v", err)
	}
	if probed.Evener.ResumeRequired {
		t.Fatalf("a row whose bound publication knows its owner was forced into archive resume: %+v", probed.Evener)
	}
	stale := cfg
	stale.Roster = hubcore.NewRosterWithEntries()
	unprobed, err := mergePastMetadataForList(withHubThreadFacts(t.Context(), requestThreadFacts(stale)), cfg, "local", live)
	if err != nil {
		t.Fatalf("merge a row whose bound publication lacks its owner: %v", err)
	}
	if !unprobed.Evener.ResumeRequired || !unprobed.Evener.Capabilities.PageBefore {
		t.Fatalf("a row whose bound publication cannot establish its owner kept mutation capabilities: %+v", unprobed.Evener)
	}
}

// publishingChildSource publishes a daemon that runs one child as part of
// answering a list, the way a parent daemon can start a delegate while the
// hub is collecting its sources.
type publishingChildSource struct {
	*scriptedAppSource
	publish func()
}

func (s *publishingChildSource) ListThreads(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	s.publish()
	return s.scriptedAppSource.ListThreads(context.Background(), appwire.ThreadListParams{})
}

// A row the local source lists must be stamped from the publication the
// request captured after collecting its sources. A delegate the parent daemon
// published while it was listing is a live child then, and the row stays
// daemon-owned and read-only; facts captured before the fan-out would let it
// offer a fork the fork RPC refuses.
func TestDiscoveryStampsADelegatePublishedWhileListing(t *testing.T) {
	runDir := t.TempDir()
	const child = "child-session"
	parent := residentEntryForTest(t, 6401)
	prober := forceStopProberFunc(func(e rendezvous.Entry) hubcore.ProbeResult {
		return hubcore.ProbeResult{
			OK:                 true,
			SessionID:          e.SessionID,
			Status:             "active",
			RunningSubagentIDs: []string{child},
		}
	})
	roster := hubcore.NewRoster(runDir, prober).SetProcessAlive(func(int) bool { return true })
	roster.Refresh()
	cfg := hubcore.WebConfig{RunDir: runDir, Roster: roster, Past: hubcore.NewPastIndex("")}
	sources := appsource.NewRegistry()
	sources.Add(&publishingChildSource{
		scriptedAppSource: &scriptedAppSource{id: "local", thread: appwire.Thread{
			ID:        child,
			SessionID: child,
			Source:    "local",
			Evener:    appwire.EvenerThread{Ref: appwire.LocalRef(child).String()},
		}},
		publish: func() {
			writeRendezvous(t, runDir, parent)
			roster.Refresh()
		},
	})
	if _, _, _, facts, err := hubThreadListForDiscovery(t.Context(), cfg, sources, appwire.ThreadListParams{SourceIDs: []string{"local"}}); err != nil {
		t.Fatalf("discovery over a delegate published while listing: %v", err)
	} else if !facts.subagentActive(child) {
		t.Fatal("discovery stamped its page from a publication older than the rows it listed; a child published during the list must be a live child")
	}
}
