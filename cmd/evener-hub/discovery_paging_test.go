package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

// discoveryPageSource answers thread/list with a fixed roster, so the
// discovery tests can pin an order and a page boundary no source owns.
type discoveryPageSource struct {
	*scriptedAppSource
	rows   []appwire.Thread
	limits []int
}

func (s *discoveryPageSource) ListThreads(_ context.Context, params appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	s.limits = append(s.limits, params.Limit)
	return appwire.ThreadListResponse{Data: append([]appwire.Thread(nil), s.rows...)}, nil
}

func discoveryPageFixture(t *testing.T, rows ...appwire.Thread) (*sessionOperations, *discoveryPageSource, appwire.ManagerView) {
	t.Helper()
	source := &discoveryPageSource{scriptedAppSource: &scriptedAppSource{id: "local"}, rows: rows}
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	return owner, source, appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}
}

func discoveryRow(id string, created, updated int64, diagnostics *appwire.EvenerDiagnostics) appwire.Thread {
	return appwire.Thread{
		ID:        id,
		SessionID: id,
		Preview:   "preview-" + id,
		Name:      "name-" + id,
		CreatedAt: created,
		UpdatedAt: updated,
		Source:    "local",
		Evener:    appwire.EvenerThread{Ref: "local:" + id, Diagnostics: diagnostics},
	}
}

func discoveryRowRefs(rows []appwire.Thread) []string {
	refs := make([]string, len(rows))
	for i, row := range rows {
		refs[i] = row.Evener.Ref
	}
	return refs
}

// Discovery pages in creation order rather than update order, so two reads
// over a roster whose rows keep updating return the same order and the
// continuation cursor resumes after the page's last row instead of restarting
// at the top.
// Discovery's roster is ordered before its own page cut; a live-source row
// beyond that cut resolves nothing, so its retained meta.json is decoded only
// for the rows the page returns.
func TestManagerDiscoveryResolvesRootsOnlyForThePage(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-slim-discovery-0000000000")
	base := time.Unix(1700000000, 0).UTC()
	const newerID = "02wMz5Txv1C3Hut0M8GCeE"
	const olderID = "02wMz5Txv1C3Hut0M8GCeF"
	seedPastJournal(t, stateDir, newerID, "", schema.SessionMeta{CreatedAt: base, UpdatedAt: base})
	seedPastJournal(t, stateDir, olderID, "", schema.SessionMeta{CreatedAt: base.Add(-time.Minute), UpdatedAt: base.Add(-time.Minute)})
	cfg := testWebConfig(t, hubcore.WebConfig{Past: newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))})
	source := &discoveryPageSource{scriptedAppSource: &scriptedAppSource{id: "local"}, rows: []appwire.Thread{
		discoveryRow(newerID, base.Unix(), base.Unix(), nil),
		discoveryRow(olderID, base.Add(-time.Minute).Unix(), base.Add(-time.Minute).Unix(), nil),
	}}
	sources := appsource.NewRegistry()
	sources.Add(source)
	server := appserver.NewServer(appserver.ServerConfig{})
	owner := &sessionOperations{cfg: cfg, sources: sources, relays: newHubRelay(server, cfg, sources), server: server}
	loaded := recordPastMetaLoads(t)

	result, err := owner.discover(context.Background(), appwire.ManagerView{Manager: true}, appwire.ThreadListParams{Limit: 1})
	if err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if got := discoveryIDs(result.Threads.Data); len(got) != 1 || got[0] != newerID {
		t.Fatalf("page = %v, want [%s]", got, newerID)
	}
	if got := loaded.Count(olderID); got != 0 {
		t.Fatalf("omitted row decoded its meta %d times, want 0 (all loads: %v)", got, loaded.Snapshot())
	}
	if got := loaded.Count(newerID); got == 0 {
		t.Fatalf("returned row resolved no roots from its meta (all loads: %v)", loaded)
	}
}

func TestManagerDiscoveryPagesInStableCreatedOrder(t *testing.T) {
	t.Parallel()
	owner, source, caller := discoveryPageFixture(t,
		discoveryRow("alpha", 1000, 9000, nil),
		discoveryRow("bravo", 3000, 3000, nil),
		discoveryRow("charlie", 2000, 2000, nil),
	)

	first := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Limit: 2}})
	if got, want := discoveryRowRefs(first.Discover.Threads.Data), []string{"local:bravo", "local:charlie"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("first discovery page = %v, want creation order %v", got, want)
	}
	cursor := first.Discover.Threads.NextCursor
	if cursor == "" {
		t.Fatal("first discovery page returned no continuation cursor")
	}

	// A row that keeps updating must not move: the page stays diffable and the
	// cursor it handed out stays valid.
	source.rows[0].UpdatedAt = 20000
	again := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Limit: 2}})
	if got, want := discoveryRowRefs(again.Discover.Threads.Data), []string{"local:bravo", "local:charlie"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("repeated discovery page = %v, want the same order %v", got, want)
	}
	if again.Discover.Threads.NextCursor != cursor {
		t.Fatalf("repeated discovery cursor = %q, want %q", again.Discover.Threads.NextCursor, cursor)
	}

	second := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Limit: 2, Cursor: cursor}})
	if got, want := discoveryRowRefs(second.Discover.Threads.Data), []string{"local:alpha"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("second discovery page = %v, want the rows after the cursor %v", got, want)
	}
	if second.Discover.Threads.NextCursor != "" {
		t.Fatalf("last discovery page advertised another cursor: %q", second.Discover.Threads.NextCursor)
	}

	// The boundary row leaving the roster must not move the page: the cursor
	// names a position, not a row to look up.
	source.rows = []appwire.Thread{source.rows[0], source.rows[1]}
	stale := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Limit: 2, Cursor: cursor}})
	if got, want := discoveryRowRefs(stale.Discover.Threads.Data), []string{"local:alpha"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("page after a stale cursor = %v, want the rows after the boundary's position %v", got, want)
	}
}

func TestManagerDiscoveryAsksForTheWholeRoster(t *testing.T) {
	t.Parallel()
	owner, source, caller := discoveryPageFixture(t, discoveryRow("alpha", 1000, 1000, nil))
	managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Limit: 2}})
	if len(source.limits) != 1 {
		t.Fatalf("source list calls = %v, want one", source.limits)
	}
	// The disk index reads 100 saved entries when the limit is unset, so a
	// page-sized request would hide every session past the first hundred.
	if limit := source.limits[0]; limit <= 100 {
		t.Fatalf("source asked for limit %d, want the whole roster above the index default", limit)
	}
}

func TestProjectManagerRemoteArchiveMembership(t *testing.T) {
	const origin = "https://example.org/team/repo.git"
	for _, conflict := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict=%t", conflict), func(t *testing.T) {
			home := schema.EnvironmentInfo{WorkingDir: t.TempDir(), GitOriginURL: origin}
			clone := schema.EnvironmentInfo{WorkingDir: t.TempDir(), GitOriginURL: origin}
			// The oldest session falls outside thread/list's default saved preview.
			saved := make([]schema.SessionMeta, 101)
			for i := range saved {
				stamp := time.Unix(1700000000-int64(i), 0).UTC()
				saved[i] = schema.SessionMeta{ID: fmt.Sprintf("worker%03d", i), CreatedAt: stamp, UpdatedAt: stamp, EnvInfo: clone}
			}
			saved[1].IsSubagent, saved[1].ParentSessionID = true, saved[0].ID
			saved[2].IsSubagent, saved[2].ParentSessionID, saved[2].Manager = true, saved[0].ID, true
			saved[3].Manager, saved[3].ProjectManager = true, true
			if conflict {
				saved[100].EnvInfo.GitOriginURL = "https://example.org/team/other.git"
			}
			peer := testWebConfig(t, hubcore.WebConfig{})
			peer.Past.SeedForTest(saved)
			owner, _ := coldPeerController(t, peer, newExitedLocalRegistry())
			web := NewWebServer(testWebConfig(t, hubcore.WebConfig{}))
			web.sources = owner.sources
			web.injectMetasForTest([]schema.SessionMeta{{ID: "manager", Manager: true, ProjectManager: true, EnvInfo: home}})
			owner.cfg, owner.navigation = web.cfg, web.navigation
			caller := appwire.ManagerView{Ref: "local:manager", Manager: true, ProjectManager: true}
			allowed := owner.managerTargets(t.Context(), caller)
			if allowed("peer:worker002") {
				t.Error("admitted a Manager hidden from navigation")
			}
			if allowed("peer:worker003") {
				t.Error("admitted a saved Project Manager")
			}
			for _, ref := range []string{"peer:worker000", "peer:worker001", "peer:worker100"} {
				if got := allowed(ref); got == conflict {
					t.Errorf("%s admitted = %v, want %v", ref, got, !conflict)
				}
			}
		})
	}
}

// A discovery read with no page size still answers one bounded page and a
// cursor, rather than the whole roster that may overrun the Manager bound.
func TestManagerDiscoveryDefaultsToOnePage(t *testing.T) {
	t.Parallel()
	rows := make([]appwire.Thread, 0, discoveryDefaultPageSize+1)
	for i := discoveryDefaultPageSize + 1; i >= 1; i-- {
		rows = append(rows, discoveryRow(fmt.Sprintf("row-%03d", i), int64(i), int64(i), nil))
	}
	owner, _, caller := discoveryPageFixture(t, rows...)

	first := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})
	if got, want := len(first.Discover.Threads.Data), discoveryDefaultPageSize; got != want {
		t.Fatalf("default discovery page = %d rows, want %d", got, want)
	}
	cursor := first.Discover.Threads.NextCursor
	if cursor == "" {
		t.Fatal("default discovery page returned no continuation cursor")
	}
	second := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Cursor: cursor}})
	if got, want := len(second.Discover.Threads.Data), 1; got != want {
		t.Fatalf("second discovery page = %d rows, want the remaining %d", got, want)
	}
	if got, want := discoveryRowRefs(second.Discover.Threads.Data), []string{"local:row-001"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("second discovery page = %v, want %v", got, want)
	}
}

func TestManagerDiscoveryRejectsMalformedCursor(t *testing.T) {
	t.Parallel()
	owner, _, caller := discoveryPageFixture(t, discoveryRow("alpha", 1000, 1000, nil))
	response, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Cursor: "not-a-cursor"}})
	if err == nil {
		t.Fatalf("malformed discovery cursor was accepted: %+v", response.Discover)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("malformed discovery cursor error = %v, want invalid params", err)
	}
}

// statusOnly trims the row detail a full-fleet status read does not need: the
// preview and title, and every diagnostics facet except the jobs, watches and
// reduced delegates a liveness probe reads.
func TestManagerDiscoveryStatusOnlyTrimsRowDetail(t *testing.T) {
	t.Parallel()
	diagnostics := &appwire.EvenerDiagnostics{
		Tools:  []appwire.EvenerToolInfo{{Name: "bash", Source: "core"}},
		Skills: []appwire.EvenerSkillInfo{{Name: "simplify-code"}},
		Jobs:   []appwire.EvenerJobInfo{{JobID: "job-1", JobType: "shell", Status: "running", Command: "sleep 100", Intent: "wait"}},
		Delegates: []appwire.EvenerDelegateInfo{{
			DelegateID: "delegate-1", ChildSessionID: "child-1", Lifecycle: "running",
			Task: "a long delegated task", ReportPreview: "a long report",
		}},
		Watches: []appwire.EvenerWatchInfo{{ID: "watch-1", Active: true}},
	}
	owner, _, caller := discoveryPageFixture(t, discoveryRow("alpha", 1000, 1000, diagnostics))

	full := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})
	slim := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{StatusOnly: true}})
	if len(full.Discover.Threads.Data) != 1 || len(slim.Discover.Threads.Data) != 1 {
		t.Fatalf("rows full=%d slim=%d", len(full.Discover.Threads.Data), len(slim.Discover.Threads.Data))
	}
	fullRow, slimRow := full.Discover.Threads.Data[0], slim.Discover.Threads.Data[0]
	if fullRow.Preview == "" || fullRow.Name == "" || fullRow.Evener.Diagnostics == nil || len(fullRow.Evener.Diagnostics.Tools) == 0 {
		t.Fatalf("untrimmed discovery row lost detail: %+v", fullRow)
	}
	if slimRow.Preview != "" || slimRow.Name != "" {
		t.Fatalf("statusOnly row kept its preview/title: preview=%q name=%q", slimRow.Preview, slimRow.Name)
	}
	slimDiagnostics := slimRow.Evener.Diagnostics
	if slimDiagnostics == nil {
		t.Fatal("statusOnly row dropped diagnostics entirely")
	}
	if len(slimDiagnostics.Tools) != 0 || len(slimDiagnostics.Skills) != 0 {
		t.Fatalf("statusOnly kept tool/skill catalogs: %+v", slimDiagnostics)
	}
	if len(slimDiagnostics.Jobs) != 1 || len(slimDiagnostics.Watches) != 1 || len(slimDiagnostics.Delegates) != 1 {
		t.Fatalf("statusOnly dropped the status facets: %+v", slimDiagnostics)
	}
	delegate := slimDiagnostics.Delegates[0]
	if delegate.DelegateID != "delegate-1" || delegate.ChildSessionID != "child-1" || delegate.Lifecycle != "running" {
		t.Fatalf("statusOnly lost a delegate's identity/lifecycle: %+v", delegate)
	}
	if delegate.Task != "" || delegate.ReportPreview != "" {
		t.Fatalf("statusOnly kept a delegate's heavy detail: %+v", delegate)
	}
	fullJSON, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	slimJSON, err := json.Marshal(slim)
	if err != nil {
		t.Fatal(err)
	}
	if len(slimJSON) >= len(fullJSON) {
		t.Fatalf("statusOnly row encoded to %d bytes, not smaller than %d", len(slimJSON), len(fullJSON))
	}
}

// A default discovery page fits the bounded Manager result: rows drop from
// the tail until the answer fits, creation order survives, and the cursor
// names the last row actually returned.
func TestManagerDiscoveryDefaultPageFitsTheByteCap(t *testing.T) {
	t.Parallel()
	rows := []appwire.Thread{
		discoveryRow("newest", 10, 10, nil),
		discoveryRow("second", 9, 9, nil),
	}
	for i := 8; i >= 1; i-- {
		row := discoveryRow(fmt.Sprintf("big-%02d", i), int64(i), int64(i), nil)
		row.Preview = strings.Repeat("x", 100<<10)
		rows = append(rows, row)
	}
	owner, _, caller := discoveryPageFixture(t, rows...)

	first := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > managerReadMaxJSONBytes {
		t.Fatalf("default discovery answer = %d bytes, above the %d bound", len(raw), managerReadMaxJSONBytes)
	}
	got := discoveryRowRefs(first.Discover.Threads.Data)
	if len(got) == 0 || len(got) >= len(rows) {
		t.Fatalf("fitted page kept %d of %d rows, want a non-empty prefix", len(got), len(rows))
	}
	want := discoveryRowRefs(rows)
	if !reflect.DeepEqual(got, want[:len(got)]) {
		t.Fatalf("fitted page = %v, want the creation-order prefix %v", got, want[:len(got)])
	}
	cursor := first.Discover.Threads.NextCursor
	if cursor == "" {
		t.Fatal("fitted page returned no continuation cursor")
	}
	second := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{Cursor: cursor}})
	if len(second.Discover.Threads.Data) == 0 {
		t.Fatal("second discovery page returned no rows")
	}
	if gotRef := discoveryRowRefs(second.Discover.Threads.Data)[0]; gotRef != want[len(got)] {
		t.Fatalf("second page starts at %s, want %s", gotRef, want[len(got)])
	}
}

// A first row that alone overruns the bound refuses the read rather than
// returning an empty page the caller cannot advance from.
func TestManagerDiscoveryRefusesWhenTheFirstRowCannotFit(t *testing.T) {
	t.Parallel()
	row := discoveryRow("huge", 1, 1, nil)
	row.Preview = strings.Repeat("x", managerReadMaxJSONBytes)
	owner, _, caller := discoveryPageFixture(t, row)

	_, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})
	if err == nil {
		t.Fatal("a row larger than the Manager bound was accepted")
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidRequest {
		t.Fatalf("oversized first row error = %v, want invalid request", err)
	}
}

// The fitted page fits with its per-row status follow-ups: the Manager bound
// covers the whole response, not just the discovery payload.
func TestManagerDiscoveryPageFitsWithStatusFollowUps(t *testing.T) {
	t.Parallel()
	rows := make([]appwire.Thread, 0, discoveryDefaultPageSize)
	for i := discoveryDefaultPageSize; i >= 1; i-- {
		row := discoveryRow(fmt.Sprintf("row-%03d", i), int64(i), int64(i), nil)
		row.Preview = strings.Repeat("x", 2050)
		rows = append(rows, row)
	}
	owner, _, caller := discoveryPageFixture(t, rows...)

	first := managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Discover: &appwire.ThreadListParams{}})
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > managerReadMaxJSONBytes {
		t.Fatalf("discovery answer with follow-ups = %d bytes, above the %d bound", len(raw), managerReadMaxJSONBytes)
	}
	if len(first.FollowUps) != len(first.Discover.Threads.Data) {
		t.Fatalf("follow-ups = %d for %d rows, want one per row", len(first.FollowUps), len(first.Discover.Threads.Data))
	}
	if first.Discover.Threads.NextCursor == "" {
		t.Fatal("fitted page returned no continuation cursor")
	}
}

// The discovery order is total: creation time descends, then the
// source-qualified ref ascends, so a tie on creation time never depends on the
// order a source happened to answer in.
func TestDiscoveryThreadOrderIsTotal(t *testing.T) {
	t.Parallel()
	rows := sortDiscoveryThreads([]appwire.Thread{
		discoveryRow("zulu", 2000, 1, nil),
		discoveryRow("alpha", 2000, 2, nil),
		discoveryRow("newest", 3000, 3, nil),
	})
	if got, want := discoveryRowRefs(rows), []string{"local:newest", "local:alpha", "local:zulu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("discovery order = %v, want %v", got, want)
	}
	cursor := encodeDiscoveryCursor(rows[0])
	rest := discoveryRowsAfter(rows, mustDecodeDiscoveryCursor(t, cursor))
	if got, want := discoveryRowRefs(rest), []string{"local:alpha", "local:zulu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rows after %s = %v, want %v", rows[0].Evener.Ref, got, want)
	}
}

// A cursor naming a row that has since left the roster resumes after that
// row's position instead of restarting at the top. The boundary row is absent
// from the rows the cursor is applied to, so an implementation that searched
// for it by exact match would skip or repeat rows.
func TestDiscoveryCursorSurvivesAStaleRow(t *testing.T) {
	t.Parallel()
	boundary := discoveryRow("gone", 2000, 2000, nil)
	cursor := encodeDiscoveryCursor(boundary)
	remaining := discoveryRowsAfter([]appwire.Thread{
		discoveryRow("newest", 3000, 3000, nil),
		discoveryRow("oldest", 1000, 1000, nil),
	}, mustDecodeDiscoveryCursor(t, cursor))
	if got, want := discoveryRowRefs(remaining), []string{"local:oldest"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rows after a stale cursor = %v, want %v", got, want)
	}
}

func mustDecodeDiscoveryCursor(t *testing.T, cursor string) discoveryCursor {
	t.Helper()
	key, err := decodeDiscoveryCursor(cursor)
	if err != nil {
		t.Fatalf("decode %q: %v", cursor, err)
	}
	return key
}
