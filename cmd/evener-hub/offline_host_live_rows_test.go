package hub

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// farHost is another machine's hub that can go out of reach.
type farHost struct {
	appsource.Source
	online bool
}

func (*farHost) ID() string     { return "far" }
func (h *farHost) Online() bool { return h.online }

// The hub cannot know that a session ended because its machine is out of reach:
// the row stays in Live as it was, marked offline, and asks nobody for anything.
func TestSessionsOfAHostOutOfReachStayInLive(t *testing.T) {
	const ended = "far:ended"
	thread := func(id, status string, ask bool) appwire.Thread {
		return appwire.Thread{
			ID: id, SessionID: id, Source: "far", CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix(),
			Status: appwire.ThreadStatus{Type: status},
			Evener: appwire.EvenerThread{Ref: "far:" + id, Kind: "session", AskPending: ask, Capabilities: appwire.ThreadCapabilities{Rename: true}},
		}
	}
	cache := &hubcore.RemoteThreadCache{}
	cache.RegisterSource("far")
	threads := []appwire.Thread{
		thread("works", appwire.ThreadStatusActive, false),
		thread("asks", appwire.ThreadStatusAwaiting, true),
		thread("ended", appwire.ThreadStatusClosed, false),
	}
	generation, _ := cache.SourceGeneration("far")
	cache.Store(hubcore.RemoteThreadSnapshot{Threads: threads, Complete: true, Sources: map[string]hubcore.RemoteSourceSnapshot{"far": {Threads: threads, Complete: true}}}, map[string]uint64{"far": generation})
	web := NewWebServer(hubcore.WebConfig{HubStateRoot: t.TempDir(), RemoteThreadCache: cache})
	host := &farHost{online: true}
	web.sources.Add(host)
	project := func() navigationProjection {
		t.Helper()
		snapshot, err := webNavigationSource{web: web}.Capture(context.Background(), "test", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		projection, err := buildNavigationProjection(context.Background(), snapshot.Inputs)
		if err != nil {
			t.Fatal(err)
		}
		return projection
	}
	states := func(p navigationProjection, offline bool) map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, row := range p.LivePage(0, 10).Sessions {
			if !row.Live || row.Offline != offline || row.Rename == offline {
				t.Errorf("%s: live %v, offline %v, rename %v with the host offline: %v", row.Ref, row.Live, row.Offline, row.Rename, offline)
			}
			out[row.Ref] = row.State
		}
		return out
	}

	before := project()
	known := states(before, false)
	if len(known) != 2 || known[ended] != "" {
		t.Fatalf("live rows of the attached host: %v", known)
	}
	if n := len(before.NeedsYouPage(0, 10).Sessions); n != 1 || before.Manifest().AttentionSummary.NeedsYou != 1 {
		t.Fatalf("%d rows need somebody, want 1", n)
	}

	host.online = false
	away := project()
	for ref, state := range states(away, true) {
		if known[ref] != state {
			t.Errorf("%s went from %q to %q with its host", ref, known[ref], state)
		}
		delete(known, ref)
	}
	if len(known) != 0 {
		t.Errorf("left Live with their host: %v", known)
	}
	summary := away.Manifest().AttentionSummary
	if n := len(away.NeedsYouPage(0, 10).Sessions); n != 0 || summary != (appwire.AttentionSummary{}) {
		t.Errorf("sessions out of reach ask for somebody: %d rows, %+v", n, summary)
	}
}
