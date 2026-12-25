package hub

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
)

// TestNavigationOfflineSourceRowsCarryOfflineField pins the fleet view's
// distinct "source unreachable" projection (component 06, spec §item 3):
// a folded row whose source is offline carries the offline marker, a live row
// from an online source and a local row never do, and the marker is absent
// from the wire for every other row so their shaping is unchanged.
//
// The offline fact is keyed off the row's source identity (its ref host), not
// the row's own state: the offline row here reports the same "active" remote
// status as the online one and still gets the marker, and the live/local rows
// never do. The marker is independent of Dormant, which keeps its never-run
// meaning rather than doubling as a reachability signal.
func TestNavigationOfflineSourceRowsCarryOfflineField(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{
		{ID: "offline-thread", Source: "remote-offline", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
		{ID: "online-thread", Source: "remote-online", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}, true), nil)
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false})
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-online"}, online: true})
	now := time.Now()
	past := hubcore.NewPastIndex("")
	past.SeedForTest([]schema.SessionMeta{{
		ID:        "local-past",
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-time.Minute),
	}})
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", RemoteThreadCache: cache, Past: past})
	web.sources = registry

	snapshot := web.navigationSnapshotInputs(t.Context())
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, map[hubcore.ArchiveKey]bool{}, snapshot.projects)
	inputs := navigationBuildInputsFromTreeSnapshot("generation", 1, tree, web.apiTreeSources(), hubapi.AttentionSummary{}, snapshot.live, nil, nil, nil, nil, nil)
	projection, err := buildNavigationProjection(t.Context(), inputs)
	if err != nil {
		t.Fatalf("buildNavigationProjection: %v", err)
	}

	// The manifest reports the source offline (pinned by
	// TestCovAPITreeSourcesReportsOfflineSource); this test pins the folded
	// rows carrying that same fact as their own marker.
	offline := navigationProjectedSummary(t, projection, "remote-offline:offline-thread")
	online := navigationProjectedSummary(t, projection, "remote-online:online-thread")
	local := navigationProjectedSummary(t, projection, "local:local-past")

	if !offline.Offline {
		t.Fatalf("offline source's folded row is not marked offline: %#v", offline)
	}
	if online.Offline {
		t.Fatalf("online source's live row is marked offline: %#v", online)
	}
	if local.Offline {
		t.Fatalf("local row is marked offline: %#v", local)
	}
	offlineFields := navigationSummaryJSONFields(t, offline)
	if got := string(offlineFields["offline"]); got != "true" {
		t.Fatalf("offline row JSON offline = %q, want true (row = %#v)", got, offline)
	}
	if _, ok := navigationSummaryJSONFields(t, online)["offline"]; ok {
		t.Fatalf("live row from an online source carries offline; want the key absent: %#v", online)
	}
	if _, ok := navigationSummaryJSONFields(t, local)["offline"]; ok {
		t.Fatalf("local row carries offline; want the key absent: %#v", local)
	}
}

// remoteNavigationProjection returns the navigation projection of a hub whose
// remote thread cache holds threads: the setup every remote-row projection test
// otherwise repeats.
func remoteNavigationProjection(t *testing.T, threads []appwire.Thread) navigationProjection {
	t.Helper()
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest(threads, true), nil)
	web := NewWebServer(hubcore.WebConfig{RemoteThreadCache: cache})
	captured, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	projection, err := buildNavigationProjection(t.Context(), captured.Inputs)
	if err != nil {
		t.Fatalf("buildNavigationProjection: %v", err)
	}
	return projection
}

func navigationProjectedSummary(t *testing.T, projection navigationProjection, ref string) hubapi.NavigationSessionSummary {
	t.Helper()
	location, ok := projection.locations[ref]
	if !ok || location.Session == nil {
		refs := make([]string, 0, len(projection.locations))
		for key := range projection.locations {
			refs = append(refs, key)
		}
		slices.Sort(refs)
		t.Fatalf("no projected session for %q; projected refs: %v", ref, refs)
	}
	return *location.Session
}

func navigationSummaryJSONFields(t *testing.T, row hubapi.NavigationSessionSummary) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal summary %s: %v", raw, err)
	}
	return fields
}

// offlineStubSource is a scripted source with a settable OnlineSource signal.
type offlineStubSource struct {
	*scriptedAppSource
	online bool
}

func (s *offlineStubSource) Online() bool { return s.online }

// apiTreeSources reports each source's own Online signal: a source that
// reports itself offline is listed offline, one that reports online is listed
// online, and the local entry stays online. A registered local source is not
// listed a second time, and a source that cannot say whether it deduplicates
// thread starts is listed as not doing so.
func TestAPITreeSourcesReportsOfflineSource(t *testing.T) {
	registry := appsource.NewRegistry()
	registry.Add(&scriptedAppSource{id: "local"})
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false})
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-online"}, online: true})
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", LocalHostName: "magic-kingdom"})
	web.sources = registry
	got := map[string]hubapi.Source{}
	var order []string
	for _, source := range web.apiTreeSources() {
		got[source.ID] = source
		order = append(order, source.ID)
	}
	if want := []string{"local", "remote-offline", "remote-online"}; !slices.Equal(order, want) {
		t.Fatalf("source order = %v, want %v", order, want)
	}
	if local := got["local"]; local.Kind != "local" || !local.Online || !local.ThreadStartIdempotency {
		t.Fatalf("local source = %+v", local)
	}
	for id, online := range map[string]bool{"remote-offline": false, "remote-online": true} {
		if source := got[id]; source.Kind != "appwire" || source.Online != online || source.Label != id || source.ThreadStartIdempotency {
			t.Fatalf("%s = %+v, want an appwire source with Online=%v, labeled by its id, without idempotent starts", id, source, online)
		}
	}
}

// A cached remote row from an offline source still contributes to metas (so it
// stays visible), but is not appended to the live input set. A row from an
// online source stays live.
func TestNavigationSnapshotOfflineSourceRowsNotLive(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{
		{ID: "offline-thread", Source: "remote-offline", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
		{ID: "online-thread", Source: "remote-online", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}, true), nil)
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false})
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-online"}, online: true})
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", RemoteThreadCache: cache})
	web.sources = registry

	snapshot := web.navigationSnapshotInputs(t.Context())
	metaIDs := make(map[string]bool, len(snapshot.metas))
	for _, meta := range snapshot.metas {
		metaIDs[meta.ID] = true
	}
	if !metaIDs["remote-offline:offline-thread"] {
		t.Fatalf("offline row missing from metas: %#v", snapshot.metas)
	}
	if !metaIDs["remote-online:online-thread"] {
		t.Fatalf("online row missing from metas: %#v", snapshot.metas)
	}
	liveIDs := make(map[string]bool, len(snapshot.live))
	for _, entry := range snapshot.live {
		liveIDs[entry.ThreadID] = true
	}
	if liveIDs["offline-thread"] {
		t.Fatalf("offline source row appeared live: %#v", snapshot.live)
	}
	if !liveIDs["online-thread"] {
		t.Fatalf("online source row missing from live: %#v", snapshot.live)
	}
}

// A padded source id must resolve to the registered host instead of missing the
// registry and fail-opening an offline source's rows as live. Source and
// decision code normalize with TrimSpace, so this lookup must too; an
// unregistered id still fails open.
func TestSourceOnlineTrimsPaddedRegisteredID(t *testing.T) {
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false})
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180"})
	web.sources = registry

	if web.sourceOnline("  remote-offline  ") {
		t.Fatal("padded offline source reported online")
	}
	if web.sourceOnline("remote-offline") {
		t.Fatal("offline source reported online")
	}
	if !web.sourceOnline("unregistered") {
		t.Fatal("unregistered source stopped failing open")
	}
}

// The padded spelling survives into the live projection too: a cached row from
// an offline source must not appear live just because its Source carries
// surrounding whitespace.
func TestNavigationSnapshotPaddedOfflineSourceRowNotLive(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{
		{ID: "padded-thread", Source: " remote-offline ", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}, true), nil)
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false})
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", RemoteThreadCache: cache})
	web.sources = registry

	snapshot := web.navigationSnapshotInputs(t.Context())
	for _, entry := range snapshot.live {
		if entry.ThreadID == "padded-thread" {
			t.Fatalf("padded offline source row appeared live: %#v", snapshot.live)
		}
	}
}
