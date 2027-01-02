package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

// archivedRows builds n ended session rows in the rail's order.
func archivedRows(prefix string, n int, updated func(i int) time.Time, title func(i int) string) []hubcore.TreeNode {
	rows := make([]hubcore.TreeNode, n)
	for i := range rows {
		rows[i] = hubcore.TreeNode{ID: fmt.Sprintf("%s-%03d", prefix, i), Title: title(i), Kind: "session", State: "ended", UpdatedAt: updated(i), CreatedAt: updated(i)}
	}
	slices.SortStableFunc(rows, hubcore.ProjectTreeNodeCompare)
	return rows
}

func archivedProjection(t *testing.T, projects ...hubcore.TreeProject) navigationProjection {
	t.Helper()
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Revision: 1, Tree: hubcore.Tree{Projects: projects}})
	if err != nil {
		t.Fatal(err)
	}
	return projection
}

// pageAllArchived reads every page of a project's archived list at limit the
// way a client does, sending each page's cursor back with the same catalog
// hint, and returns the session IDs in the order served, and the reported
// total.
func pageAllArchived(t *testing.T, p navigationProjection, catalog navigationResourceKind, key string, limit int) ([]string, int) {
	t.Helper()
	var ids []string
	params := appwire.ArchivedListParams{Catalog: string(catalog), ProjectKey: key, Limit: limit}
	for pages := 0; ; pages++ {
		if pages > 10_000 {
			t.Fatal("paging did not terminate")
		}
		request, err := parseNavigationArchivedListParams(params)
		if err != nil {
			t.Fatalf("hint %q, page %d: %v", catalog, pages, err)
		}
		page, err := p.ArchivedList(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Sessions {
			ids = append(ids, row.SessionID)
		}
		if page.NextCursor == "" {
			return ids, page.Total
		}
		params.Cursor = page.NextCursor
	}
}

func TestArchivedListPagesEveryRowOnceAcrossTies(t *testing.T) {
	same := time.Unix(100, 0).UTC()
	titles := []string{"Alpha", "alpha", "beta", "Beta", "gamma"}
	rows := archivedRows("session", 23, func(int) time.Time { return same }, func(i int) string { return titles[i%len(titles)] })
	rows = append(rows, hubcore.TreeNode{ID: "session-zero", Title: "zero", Kind: "session", State: "ended"})
	p := archivedProjection(t, hubcore.TreeProject{Key: "project", Name: "project", Archived: rows})
	for limit := 1; limit <= len(rows)+1; limit++ {
		ids, total := pageAllArchived(t, p, navigationResourceProjects, "project", limit)
		if total != len(rows) || len(ids) != len(rows) {
			t.Fatalf("limit %d: total=%d ids=%d, want %d", limit, total, len(ids), len(rows))
		}
		for i, row := range rows {
			if ids[i] != row.ID {
				t.Fatalf("limit %d: row %d = %s, want %s", limit, i, ids[i], row.ID)
			}
		}
	}
}

// A key no catalog holds reads no catalog and answers an empty page, with a
// hint or without one.
func TestArchivedListUnknownProjectIsAnEmptyPage(t *testing.T) {
	p := archivedProjection(t)
	for _, hint := range []navigationResourceKind{"", navigationResourceProjects, navigationResourceArchivedProjects} {
		page, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: hint, ProjectKey: "missing"})
		if err != nil || len(page.Sessions) != 0 || page.Sessions == nil || page.Total != 0 || page.NextCursor != "" || page.Catalog != "" {
			t.Fatalf("hint %q: page=%#v err=%v", hint, page, err)
		}
	}
}

// The cursor finds its place by binary search, which is only right if every
// archived tier is already in the rail's order: the tree's own tier and a tier
// the projection merged from two groups with one key.
func TestArchivedTiersAreInSessionOrder(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	old := now.Add(-30 * 24 * time.Hour)
	titles := []string{"Alpha", "alpha", "beta", " Beta", "gamma"}
	metas := make([]schema.SessionMeta, 0, 70)
	for i := range 70 {
		updated := old.Add(time.Duration(i%7) * time.Minute)
		if i%11 == 0 {
			updated = time.Time{}
		}
		metas = append(metas, schema.SessionMeta{ID: fmt.Sprintf("session-order-%03d", i), Name: fmt.Sprintf("%s %02d", titles[i%len(titles)], i/len(titles)), CreatedAt: old.Add(time.Duration(i%3) * time.Minute), UpdatedAt: updated, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w/order"}})
	}
	tree := buildTreeAtResolved(metas, nil, map[hubcore.ArchiveKey]bool{}, now)
	built := append(append([]hubcore.TreeProject(nil), tree.Projects...), tree.ArchivedProjects...)
	if len(built) != 1 {
		t.Fatalf("tree built %d projects, want 1", len(built))
	}
	merged := hubcore.TreeProject{Key: built[0].Key, Name: "second group", IsArchived: built[0].IsArchived, Archived: archivedRows("merged", 9, func(i int) time.Time { return old.Add(time.Duration(i) * time.Minute) }, func(i int) string { return titles[i%len(titles)] })}
	p := archivedProjection(t, built[0], merged)
	if got := len(p.catalogs[navigationResourceProjects]) + len(p.catalogs[navigationResourceArchivedProjects]); got != 1 {
		t.Fatalf("projection has %d projects, want the two groups merged into 1", got)
	}
	for _, project := range append(p.catalogs[navigationResourceProjects], p.catalogs[navigationResourceArchivedProjects]...) {
		rows, _ := project.TierRows("archived")
		if len(rows) != 79 {
			t.Fatalf("project %s has %d archived rows, want 79 (70 built + 9 merged)", project.Key, len(rows))
		}
		if !slices.IsSortedFunc(rows, hubcore.ProjectTreeNodeCompare) {
			t.Fatalf("project %s archived tier is not in project session order", project.Key)
		}
	}
}

func dispatchArchivedList(t *testing.T, server *appserver.Server, params appwire.ArchivedListParams) (appwire.ArchivedListResponse, error) {
	t.Helper()
	return dispatchAppwire[appwire.ArchivedListResponse](context.Background(), t, server.Router(), appwire.MethodEvenerArchivedList, params)
}

// archivedListServer serves evener/archived/list over a test navigation source
// whose first project has n archived rows, and returns that project's key.
func archivedListServer(t *testing.T, n int) (*appserver.Server, string) {
	t.Helper()
	source := newTestNavigationSource(testNavigationNow())
	old := testNavigationNow().Add(-30 * 24 * time.Hour)
	source.inputs.Tree.Projects[0].Archived = archivedRows("archived", n, func(i int) time.Time { return old.Add(time.Duration(i) * time.Minute) }, func(i int) string { return fmt.Sprintf("archived %d", i) })
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerArchivedListHandler(server, newTestNavigationService(t, source))
	return server, source.inputs.Tree.Projects[0].Key
}

func TestHubArchivedListServesTheArchivedTierAndRejectsBadRequests(t *testing.T) {
	server, key := archivedListServer(t, 3)

	first, err := dispatchArchivedList(t, server, appwire.ArchivedListParams{Catalog: "projects", ProjectKey: key, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	var rows []hubapi.NavigationSessionSummary
	if err := json.Unmarshal(first.Sessions, &rows); err != nil {
		t.Fatal(err)
	}
	if first.Total != 3 || len(rows) != 2 || rows[0].SessionID != "archived-002" || first.NextCursor == "" {
		t.Fatalf("first page = total %d rows %+v cursor %q", first.Total, rows, first.NextCursor)
	}
	last, err := dispatchArchivedList(t, server, appwire.ArchivedListParams{Catalog: "projects", ProjectKey: key, Cursor: first.NextCursor, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(last.Sessions, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SessionID != "archived-000" || last.NextCursor != "" {
		t.Fatalf("last page = rows %+v cursor %q", rows, last.NextCursor)
	}

	_, err = dispatchArchivedList(t, server, appwire.ArchivedListParams{Catalog: "bogus", ProjectKey: key})
	assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
	_, err = dispatchArchivedList(t, server, appwire.ArchivedListParams{Catalog: "projects", ProjectKey: key, Cursor: "!"})
	assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
	for _, params := range []appwire.ArchivedListParams{
		{Catalog: "projects", ProjectKey: ""},
		{Catalog: "projects", ProjectKey: key, Limit: -1},
		{Catalog: "projects", ProjectKey: key, Limit: maxNavigationSectionRows + 1},
	} {
		_, err = dispatchArchivedList(t, server, params)
		assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
	}
}

func TestHubArchivedListLastActivityOrdersAcrossPages(t *testing.T) {
	source := newTestNavigationSource(testNavigationNow())
	project := &source.inputs.Tree.Projects[0]
	now := testNavigationNow()
	project.Archived = []hubcore.TreeNode{
		{ID: "new", Title: "New", Kind: "session", State: "ended", CreatedAt: now.Add(-48 * time.Hour), UpdatedAt: now.Add(-48 * time.Hour)},
		{ID: "old", Title: "Old", Kind: "session", State: "ended", CreatedAt: now.Add(-60 * 24 * time.Hour), UpdatedAt: now},
		{ID: "older", Title: "Older", Kind: "session", State: "ended", CreatedAt: now.Add(-90 * 24 * time.Hour), UpdatedAt: now.Add(-72 * time.Hour)},
	}
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerArchivedListHandler(server, newTestNavigationService(t, source))
	params := appwire.ArchivedListParams{ProjectKey: project.Key, Limit: 1}
	read := func(wantID string) appwire.ArchivedListResponse {
		t.Helper()
		page, err := dispatchArchivedList(t, server, params)
		if err != nil {
			t.Fatal(err)
		}
		var rows []hubapi.NavigationSessionSummary
		if err := json.Unmarshal(page.Sessions, &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].SessionID != wantID {
			t.Fatalf("got %+v, want %s", rows, wantID)
		}
		return page
	}
	created := read("new")
	params.SortKey = "lastActivity"
	params.Cursor = created.NextCursor
	if _, err := dispatchArchivedList(t, server, params); err == nil {
		t.Fatal("creation-order cursor accepted for last-activity order")
	}
	params.Cursor = ""
	params.Revision = created.Revision
	first := read("old")
	if first.SortKey != params.SortKey || first.Revision == created.Revision {
		t.Fatalf("last-activity order was not confirmed: %+v", first)
	}
	params.Cursor = first.NextCursor
	second := read("new")
	params.Cursor = second.NextCursor
	last := read("older")
	if first.NextCursor == "" || second.NextCursor == "" || last.NextCursor != "" ||
		first.Revision != second.Revision || second.Revision != last.Revision {
		t.Fatalf("inconsistent last-activity paging: %+v, %+v, %+v", first, second, last)
	}
}

// An absent limit pages at the maximum, not the whole tier.
func TestHubArchivedListOmittedLimitServesOneMaximumPage(t *testing.T) {
	server, key := archivedListServer(t, maxNavigationSectionRows+10)
	response, err := dispatchArchivedList(t, server, appwire.ArchivedListParams{Catalog: "projects", ProjectKey: key})
	if err != nil {
		t.Fatal(err)
	}
	var rows []hubapi.NavigationSessionSummary
	if err := json.Unmarshal(response.Sessions, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != maxNavigationSectionRows || response.NextCursor == "" || response.Total != maxNavigationSectionRows+10 {
		t.Fatalf("omitted limit served %d rows, cursor %q, total %d", len(rows), response.NextCursor, response.Total)
	}
}

// A cursor names the list it continues: one minted for another project, or
// for the same key in another catalog, is rejected rather than misapplied.
func TestHubArchivedListRejectsACursorFromAnotherList(t *testing.T) {
	server, key := archivedListServer(t, 3)
	first, err := dispatchArchivedList(t, server, appwire.ArchivedListParams{Catalog: "projects", ProjectKey: key, Limit: 1})
	if err != nil || first.NextCursor == "" {
		t.Fatalf("first page: cursor %q, err %v", first.NextCursor, err)
	}
	for _, params := range []appwire.ArchivedListParams{
		{Catalog: "projects", ProjectKey: "another-project", Cursor: first.NextCursor},
		{Catalog: "archived_projects", ProjectKey: key, Cursor: first.NextCursor},
	} {
		_, err := dispatchArchivedList(t, server, params)
		assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
	}
}

// An empty page carries an empty array, never null.
func TestHubArchivedListEmptyPageIsAnEmptyArray(t *testing.T) {
	service := newTestNavigationService(t, newTestNavigationSource(testNavigationNow()))
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerArchivedListHandler(server, service)
	response, err := dispatchArchivedList(t, server, appwire.ArchivedListParams{Catalog: "projects", ProjectKey: "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if string(response.Sessions) != "[]" {
		t.Fatalf("sessions = %s, want []", response.Sessions)
	}
}

// more_archived on a project summary is the project's archived session count:
// the count the rail's Archived fold shows, and the total the archived list
// pages through. It is the uncapped tier, not the beyond-cap remainder.
func TestProjectSummaryMoreArchivedIsTheArchivedCount(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	old := now.Add(-30 * 24 * time.Hour)
	metas := make([]schema.SessionMeta, 0, 62)
	for i := range 60 {
		metas = append(metas, schema.SessionMeta{ID: fmt.Sprintf("session-capped-%03d", i), Name: fmt.Sprintf("capped %d", i), CreatedAt: old, UpdatedAt: old.Add(time.Duration(i) * time.Second), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w/capped"}})
	}
	for i := range 2 {
		metas = append(metas, schema.SessionMeta{ID: fmt.Sprintf("session-current-%d", i), Name: fmt.Sprintf("current %d", i), CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w/capped"}})
	}
	tree := buildTreeAtResolved(metas, nil, map[hubcore.ArchiveKey]bool{}, now)
	small := hubcore.TreeProject{Key: "small", Name: "small", Archived: archivedRows("small", 3, func(i int) time.Time { return old.Add(time.Duration(i) * time.Minute) }, func(i int) string { return fmt.Sprintf("small %d", i) })}
	whole := hubcore.TreeProject{Key: "small", Name: "small", IsArchived: true, Archived: archivedRows("whole", 4, func(i int) time.Time { return old.Add(time.Duration(i) * time.Minute) }, func(i int) string { return fmt.Sprintf("whole %d", i) })}
	p := archivedProjection(t, append(append([]hubcore.TreeProject(nil), tree.Projects...), small, whole)...)
	for _, catalog := range []navigationResourceKind{navigationResourceProjects, navigationResourceArchivedProjects} {
		summaries, err := p.CatalogPage(catalog, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, summary := range summaries.Projects {
			ids, total := pageAllArchived(t, p, catalog, summary.Key, 50)
			if summary.MoreArchived != total || total != len(ids) {
				t.Fatalf("%s %s: more_archived=%d, list total=%d, listed=%d", catalog, summary.Key, summary.MoreArchived, total, len(ids))
			}
		}
	}
	capped, err := p.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, summary := range capped.Projects {
		if summary.Key != "small" && summary.MoreArchived != 60 {
			t.Fatalf("capped project more_archived=%d, want 60", summary.MoreArchived)
		}
	}
}

// Navigation carries a project's archived count, never its archived rows: the
// project resource's archived tier is empty with nothing remaining, its
// archived page is empty, and an archived row's change moves no project
// fingerprint. Locations and pin sections still index archived rows.
func TestNavigationServesNoArchivedRows(t *testing.T) {
	old := time.Unix(1_600_000_000, 0).UTC()
	current := []hubcore.TreeNode{{ID: "session-now", Title: "now", Kind: "session", State: "idle", UpdatedAt: old.Add(time.Hour)}}
	archived := archivedRows("archived", 3, func(i int) time.Time { return old.Add(time.Duration(i) * time.Minute) }, func(i int) string { return fmt.Sprintf("archived %d", i) })
	build := func(archived []hubcore.TreeNode) navigationProjection {
		return archivedProjection(t,
			hubcore.TreeProject{Key: "project", Name: "project", Current: current, Archived: archived},
			hubcore.TreeProject{Key: "only-archived", Name: "only archived", Archived: archivedRows("only", 2, func(i int) time.Time { return old.Add(time.Duration(i) * time.Minute) }, func(i int) string { return fmt.Sprintf("only %d", i) })},
		)
	}
	p := build(archived)

	resource, ok := p.Project("", "project", "")
	if !ok || len(resource.Current.Sessions) != 1 || len(resource.Archived.Sessions) != 0 || resource.Archived.Remaining != 0 {
		t.Fatalf("project resource = current %d, archived %d remaining %d", len(resource.Current.Sessions), len(resource.Archived.Sessions), resource.Archived.Remaining)
	}
	onlyArchived, _ := p.Project("", "only-archived", "")
	if err := validateNavigationPageProgress(navigationResourceProject, onlyArchived); err != nil {
		t.Fatalf("a project whose only rows are archived fails page progress: %v", err)
	}
	page, err := p.ProjectPage("", "project", "archived", 0, 50, "")
	if err != nil || len(page.Sessions) != 0 || page.Remaining != 0 {
		t.Fatalf("archived page = %d rows, remaining %d, err %v", len(page.Sessions), page.Remaining, err)
	}
	location, ok := p.Location("local:archived-001")
	if !ok || location.Tier != "archived" || location.ProjectKey != "project" || !location.TopLevel {
		t.Fatalf("archived location = %#v, found %v", location, ok)
	}

	renamed := append([]hubcore.TreeNode(nil), archived...)
	renamed[0].Title = "renamed archived row"
	before, _, err := navigationLogicalFingerprintsContext(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	after, _, err := navigationLogicalFingerprintsContext(context.Background(), build(renamed))
	if err != nil {
		t.Fatal(err)
	}
	key := navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "project"}
	if before[key] != after[key] {
		t.Fatal("renaming an archived row moved the project fingerprint")
	}
	// The archived count still rides the project summary, so archiving one
	// more session moves the fingerprint and the rail refetches its list.
	grown := append(append([]hubcore.TreeNode(nil), archived...), hubcore.TreeNode{ID: "session-archived-new", Title: "newly archived", Kind: "session", State: "idle", UpdatedAt: old.Add(-time.Hour)})
	moved, _, err := navigationLogicalFingerprintsContext(context.Background(), build(grown))
	if err != nil {
		t.Fatal(err)
	}
	if before[key] == moved[key] {
		t.Fatal("archiving one more session left the project fingerprint unchanged")
	}
}

// The out-of-range limit error states the range the parser accepts: 0 is
// accepted as absent, so the message must not claim the minimum is 1.
func TestParseNavigationArchivedListParamsLimitErrorNamesAcceptedRange(t *testing.T) {
	const want = "limit must be between 0 and 50 (0 or absent means 50)"
	for _, limit := range []int{-1, maxNavigationSectionRows + 1} {
		_, err := parseNavigationArchivedListParams(appwire.ArchivedListParams{Catalog: "projects", ProjectKey: "project", Limit: limit})
		if err == nil || err.Error() != want {
			t.Fatalf("limit %d: error = %v, want %q", limit, err, want)
		}
	}
	if _, err := parseNavigationArchivedListParams(appwire.ArchivedListParams{Catalog: "projects", ProjectKey: "project", Limit: 0}); err != nil {
		t.Fatalf("limit 0 must be accepted as absent: %v", err)
	}
}

func TestHubArchivedListPreservesForkOriginalsFromAuthoritativeTree(t *testing.T) {
	now := testNavigationNow()
	old := now.Add(-40 * 24 * time.Hour)
	env := schema.EnvironmentInfo{WorkingDir: "/projects/fork"}
	tree := buildTreeAtResolved([]schema.SessionMeta{
		{ID: "orig", ForkLabel: "before edit", CreatedAt: old, UpdatedAt: old, EnvInfo: env},
		{ID: "cont", ParentSessionID: "orig", CreatedAt: old, UpdatedAt: old, EnvInfo: env},
	}, nil, nil, now)
	if len(tree.ArchivedProjects) != 1 || len(tree.ArchivedProjects[0].Archived) != 1 {
		t.Fatalf("authoritative archived tree: %+v", tree)
	}
	project := &tree.ArchivedProjects[0]
	row := &project.Archived[0]
	if row.ID != "cont" || len(row.Children) != 1 || row.Children[0].ID != "orig" || row.Children[0].Kind != "fork" {
		t.Fatalf("authoritative fork ownership: %+v", row)
	}
	row.Children = append(row.Children, hubcore.TreeNode{ID: "delegate", Kind: "subagent", State: "ended"})
	source := newTestNavigationSource(now)
	source.inputs.Tree = tree
	service := newTestNavigationService(t, source)
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerArchivedListHandler(server, service)
	response, err := dispatchArchivedList(t, server, appwire.ArchivedListParams{Catalog: "archived_projects", ProjectKey: project.Key})
	if err != nil {
		t.Fatal(err)
	}
	var rows []hubapi.NavigationSessionSummary
	if err := json.Unmarshal(response.Sessions, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Ref != "local:cont" || len(rows[0].Children) != 1 || rows[0].Children[0].Ref != "local:orig" || rows[0].Children[0].Kind != "fork" {
		t.Fatalf("archived API loses fork-only discovery: %+v", rows)
	}
	if response.Total != 1 {
		t.Fatalf("total counts top-level sessions: %d", response.Total)
	}
}

func TestArchivedForkOriginalsRespectTraversalAndEnvelopeBounds(t *testing.T) {
	children := make([]hubcore.TreeNode, maxNavigationNodes+1)
	for i := range children {
		children[i] = hubcore.TreeNode{ID: fmt.Sprintf("original-%04d", i), Kind: "fork", State: "ended", Title: strings.Repeat("界", maxNavigationTitleRunes), LastMessage: strings.Repeat("界", appwire.MaxMessageExcerptRunes)}
	}
	first := hubcore.TreeNode{ID: "continuation", Kind: "session", State: "ended", UpdatedAt: time.Unix(200, 0), Children: children}
	second := hubcore.TreeNode{ID: "older", Kind: "session", State: "ended", UpdatedAt: time.Unix(100, 0)}
	p := archivedProjection(t, hubcore.TreeProject{Key: "project", Archived: []hubcore.TreeNode{first, second}})
	page, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: navigationResourceProjects, ProjectKey: "project", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) == 0 {
		t.Fatal("bounded fork page contains no session")
	}
	if len(page.Sessions) != 1 || page.Sessions[0].Ref != "local:continuation" || len(page.Sessions[0].Children) == 0 || page.Total != 2 || page.NextCursor == "" {
		t.Fatalf("bounded fork page lost progress: rows=%d children=%d total=%d cursor=%q", len(page.Sessions), len(page.Sessions[0].Children), page.Total, page.NextCursor)
	}
	if len(page.Sessions[0].Children) >= maxNavigationNodes-1 {
		t.Fatal("oversized fork page did not apply the byte budget")
	}
	assertArchivedForkAccounting(t, page.Sessions, 1+len(children))
	if nodes := navigationSummaryNodes(page.Sessions); nodes > maxNavigationNodes {
		t.Fatalf("nodes=%d", nodes)
	}
	if size := navigationEncodedSize(page); size > maxNavigationResponseBytes {
		t.Fatalf("bytes=%d", size)
	}
	after, err := decodeArchivedCursor(page.NextCursor, navigationResourceProjects, "project", "")
	if err != nil {
		t.Fatal(err)
	}
	next, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: navigationResourceProjects, ProjectKey: "project", Limit: 50, After: &after})
	if err != nil || len(next.Sessions) != 1 || next.Sessions[0].Ref != "local:older" || next.NextCursor != "" {
		t.Fatalf("continuation=%+v err=%v", next, err)
	}

	deep := hubcore.TreeNode{ID: "deepest", Kind: "fork", State: "ended"}
	for i := range maxNavigationDepth + 5 {
		deep = hubcore.TreeNode{ID: fmt.Sprintf("fork-%d", i), Kind: "fork", State: "ended", Children: []hubcore.TreeNode{deep}}
	}
	bounded := navigationProjector{projection: p}
	summary, ok := bounded.projectArchivedNode(deep, 1)
	if !ok || !bounded.truncated || navigationSummaryNodes(hubapi.NavigationArray[hubapi.NavigationSessionSummary]{summary}) != maxNavigationDepth {
		t.Fatalf("depth bound: ok=%v truncated=%v depth=%d", ok, bounded.truncated, bounded.depth)
	}
}

func assertArchivedForkAccounting(t *testing.T, rows []hubapi.NavigationSessionSummary, want int) {
	t.Helper()
	var visit func([]hubapi.NavigationSessionSummary) int
	visit = func(rows []hubapi.NavigationSessionSummary) int {
		weight := 0
		for _, row := range rows {
			if row.Kind == "subagent" || row.MoreSubagents != 0 {
				t.Fatalf("archived fork accounting includes activity: %+v", row)
			}
			weight += 1 + row.OmittedDescendants + visit(row.Children)
		}
		return weight
	}
	if got := visit(rows); got != want {
		t.Fatalf("archived fork accounting: published=%d accounted=%d want=%d", navigationSummaryNodes(rows), got, want)
	}
}

func TestArchivedForkDepthCapAccountsForOmittedOriginals(t *testing.T) {
	now := testNavigationNow()
	old := now.Add(-40 * 24 * time.Hour)
	env := schema.EnvironmentInfo{WorkingDir: "/projects/long-fork"}
	var metas []schema.SessionMeta
	for i := range maxNavigationDepth + 5 {
		meta := schema.SessionMeta{ID: fmt.Sprintf("fork-%02d", i), CreatedAt: old, UpdatedAt: old, EnvInfo: env}
		if i > 0 {
			meta.ParentSessionID = fmt.Sprintf("fork-%02d", i-1)
		}
		if i < maxNavigationDepth+4 {
			meta.ForkLabel = "before edit"
		}
		metas = append(metas, meta)
	}
	tree := buildTreeAtResolved(metas, nil, nil, now)
	if len(tree.ArchivedProjects) != 1 || len(tree.ArchivedProjects[0].Archived) != 1 {
		t.Fatalf("authoritative archived tree: %+v", tree)
	}
	project := &tree.ArchivedProjects[0]
	if nodes := countTreeNodes(project.Archived); nodes != len(metas) {
		t.Fatalf("authoritative fork nodes=%d want=%d", nodes, len(metas))
	}
	// A delegate branch beyond the cutoff is outside this archived discovery,
	// including a fork original that belongs to that delegate conversation.
	tail := &project.Archived[0]
	for range maxNavigationDepth {
		tail = &tail.Children[0]
	}
	tail.Children = append(tail.Children, hubcore.TreeNode{ID: "delegate", Kind: "subagent", Children: []hubcore.TreeNode{{ID: "delegate-original", Kind: "fork"}}})
	p, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "g", Revision: 1, Tree: tree})
	if err != nil {
		t.Fatal(err)
	}
	page, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: navigationResourceArchivedProjects, ProjectKey: project.Key, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if nodes := navigationSummaryNodes(page.Sessions); nodes != maxNavigationDepth || page.NextCursor != "" || page.Total != 1 {
		t.Fatalf("depth page: nodes=%d cursor=%q total=%d", nodes, page.NextCursor, page.Total)
	}
	assertArchivedForkAccounting(t, page.Sessions, len(metas))
}

func TestArchivedForkNodeBudgetAccountsForOmittedOriginals(t *testing.T) {
	const sourceForks = maxNavigationNodes + 5
	children := make([]hubcore.TreeNode, sourceForks)
	for i := range children {
		children[i] = hubcore.TreeNode{ID: fmt.Sprintf("fork-%04d", i), Kind: "fork", State: "ended"}
	}
	// An activity branch after node admission has been exhausted is not an
	// omitted fork original.
	children = append(children, hubcore.TreeNode{ID: "delegate", Kind: "subagent", Children: []hubcore.TreeNode{{ID: "delegate-original", Kind: "fork"}}})
	p := archivedProjection(t, hubcore.TreeProject{Key: "project", Archived: []hubcore.TreeNode{{ID: "continuation", Kind: "session", State: "ended", Children: children}}})
	page, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: navigationResourceProjects, ProjectKey: "project", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if nodes := navigationSummaryNodes(page.Sessions); nodes != maxNavigationNodes || page.NextCursor != "" || page.Total != 1 {
		t.Fatalf("node page: nodes=%d cursor=%q total=%d", nodes, page.NextCursor, page.Total)
	}
	assertArchivedForkAccounting(t, page.Sessions, 1+sourceForks)
}

// archivedAt dates row i base+i seconds after the epoch.
func archivedAt(base int) func(int) time.Time {
	return func(i int) time.Time { return time.Unix(int64(base+i), 0).UTC() }
}

// archivedTitle titles row i "<prefix> i".
func archivedTitle(prefix string) func(int) string {
	return func(i int) string { return fmt.Sprintf("%s %d", prefix, i) }
}

// archivedCatalogFixture is one project key in both archive-status catalogs,
// each with its own archived rows: 5 archived, 2 active.
func archivedCatalogFixture() (whole, active hubcore.TreeProject) {
	active = hubcore.TreeProject{Key: "moving", Name: "moving", Archived: archivedRows("active", 2, archivedAt(10), archivedTitle("active"))}
	whole = hubcore.TreeProject{Key: "moving", Name: "moving", IsArchived: true, Archived: archivedRows("whole", 5, archivedAt(20), archivedTitle("whole"))}
	return whole, active
}

// The catalog a client names is a hint. The same key can be in several
// catalogs, and hubcore's Tree moves a project between Projects and Archived
// projects as its sessions are archived and unarchived, so the hub reads the
// catalog that holds the key now and says which one it read.
func TestArchivedListReadsTheHintedCatalogWhenItHoldsTheKey(t *testing.T) {
	whole, active := archivedCatalogFixture()
	p := archivedProjection(t, active, whole)
	for _, tc := range []struct {
		catalog navigationResourceKind
		total   int
	}{{navigationResourceProjects, 2}, {navigationResourceArchivedProjects, 5}} {
		page, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: tc.catalog, ProjectKey: "moving"})
		if err != nil || page.Catalog != tc.catalog || page.Total != tc.total {
			t.Fatalf("hint %s: read %q total %d, err %v; want total %d", tc.catalog, page.Catalog, page.Total, err, tc.total)
		}
	}
}

func TestArchivedListFollowsAProjectToTheOtherMemberOfThePair(t *testing.T) {
	whole, active := archivedCatalogFixture()
	for _, tc := range []struct {
		held    hubcore.TreeProject
		hint    navigationResourceKind
		want    navigationResourceKind
		wantLen int
	}{
		{whole, navigationResourceProjects, navigationResourceArchivedProjects, 5},
		{active, navigationResourceArchivedProjects, navigationResourceProjects, 2},
	} {
		page, err := archivedProjection(t, tc.held).ArchivedList(t.Context(), navigationArchivedListRequest{Hint: tc.hint, ProjectKey: "moving"})
		if err != nil || page.Catalog != tc.want || page.Total != tc.wantLen {
			t.Fatalf("hint %s: read %q total %d, err %v; want %s total %d", tc.hint, page.Catalog, page.Total, err, tc.want, tc.wantLen)
		}
	}
}

// The retired test-runs catalog is a hint to an empty catalog: it reads no
// project, and no pair member falls back to it.
func TestArchivedListTestRunsHintIsIsolated(t *testing.T) {
	whole, active := archivedCatalogFixture()
	for _, held := range []hubcore.TreeProject{active, whole} {
		page, err := archivedProjection(t, held).ArchivedList(t.Context(), navigationArchivedListRequest{Hint: navigationResourceTestRuns, ProjectKey: "moving"})
		if err != nil || page.Catalog != "" || page.Total != 0 {
			t.Fatalf("test_runs hint: read %q total %d, err %v; want the empty retired catalog", page.Catalog, page.Total, err)
		}
	}
}

func TestArchivedListWithoutAHintReadsTheFirstCatalogHoldingTheKey(t *testing.T) {
	whole, active := archivedCatalogFixture()
	for _, tc := range []struct {
		projects []hubcore.TreeProject
		want     navigationResourceKind
	}{
		{[]hubcore.TreeProject{active, whole}, navigationResourceProjects},
		{[]hubcore.TreeProject{whole}, navigationResourceArchivedProjects},
	} {
		page, err := archivedProjection(t, tc.projects...).ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: "moving"})
		if err != nil || page.Catalog != tc.want {
			t.Fatalf("read %q, err %v; want %s", page.Catalog, err, tc.want)
		}
	}
}

// A cursor is bound to the hint the client sent, not to the catalog the hub
// read, so a list keeps paging when the two differ: with no hint, and with a
// hint to the pair member that no longer holds the project.
func TestArchivedListCursorIsBoundToTheHint(t *testing.T) {
	whole, _ := archivedCatalogFixture()
	p := archivedProjection(t, whole)
	want := make([]string, len(whole.Archived))
	for i, row := range whole.Archived {
		want[i] = row.ID
	}
	for _, hint := range []navigationResourceKind{"", navigationResourceProjects} {
		if ids, _ := pageAllArchived(t, p, hint, "moving", 2); strings.Join(ids, ",") != strings.Join(want, ",") {
			t.Fatalf("hint %q paged %v, want %v", hint, ids, want)
		}
	}

	first, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: navigationResourceProjects, ProjectKey: "moving", Limit: 2})
	if err != nil || first.NextCursor == "" {
		t.Fatalf("first page: cursor %q, err %v", first.NextCursor, err)
	}
	for _, hint := range []string{"", "archived_projects", "test_runs"} {
		_, err := parseNavigationArchivedListParams(appwire.ArchivedListParams{Catalog: hint, ProjectKey: "moving", Cursor: first.NextCursor})
		if !errors.Is(err, errArchivedCursorForeign) {
			t.Fatalf("hint %q accepted a cursor minted under projects: %v", hint, err)
		}
	}
}

// A cursor continues its list by row order, so a project that moves between
// pages keeps paging from where it was, even when its rows changed meanwhile.
func TestArchivedListCursorContinuesAcrossAMoveBetweenPages(t *testing.T) {
	rows := archivedRows("moving", 4, func(i int) time.Time { return time.Unix(int64(100+i), 0).UTC() }, func(i int) string { return fmt.Sprintf("moving %d", i) })
	before := archivedProjection(t, hubcore.TreeProject{Key: "moving", Name: "moving", Archived: rows})
	first, err := before.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: navigationResourceProjects, ProjectKey: "moving", Limit: 2})
	if err != nil || first.NextCursor == "" {
		t.Fatalf("first page: cursor %q, err %v", first.NextCursor, err)
	}
	// Moved, with two newer rows archived and the cursor's own row gone, so
	// skipping the two rows already served would land elsewhere.
	newer := archivedRows("newer", 2, func(i int) time.Time { return time.Unix(int64(200+i), 0).UTC() }, func(i int) string { return fmt.Sprintf("newer %d", i) })
	moved := append(append(newer, rows[0]), rows[2:]...)
	after := archivedProjection(t, hubcore.TreeProject{Key: "moving", Name: "moving", IsArchived: true, Archived: moved})
	request, err := parseNavigationArchivedListParams(appwire.ArchivedListParams{Catalog: "projects", ProjectKey: "moving", Cursor: first.NextCursor, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	next, err := after.ArchivedList(t.Context(), request)
	if err != nil || next.Catalog != navigationResourceArchivedProjects || len(next.Sessions) != 2 {
		t.Fatalf("next page: read %q, %d rows, err %v", next.Catalog, len(next.Sessions), err)
	}
	if next.Sessions[0].SessionID != rows[2].ID || next.Sessions[1].SessionID != rows[3].ID {
		t.Fatalf("next page rows %s, %s; want %s, %s", next.Sessions[0].SessionID, next.Sessions[1].SessionID, rows[2].ID, rows[3].ID)
	}
}

// The response names the catalog it read, and a request may leave the
// catalog out.
func TestHubArchivedListSaysWhichCatalogItRead(t *testing.T) {
	server, key := archivedListServer(t, 3)
	for _, catalog := range []string{"", "projects", "archived_projects"} {
		response, err := dispatchArchivedList(t, server, appwire.ArchivedListParams{Catalog: catalog, ProjectKey: key})
		if err != nil || response.Catalog != "projects" || response.Total != 3 {
			t.Fatalf("hint %q: read %q total %d, err %v", catalog, response.Catalog, response.Total, err)
		}
	}
	raw, err := json.Marshal(appwire.ArchivedListResponse{Sessions: json.RawMessage("[]")})
	if err != nil || strings.Contains(string(raw), "catalog") {
		t.Fatalf("a response that read no catalog carries %s, err %v", raw, err)
	}
}

// Archived rows are no part of a project's navigation, but an archived
// session's location is, through its project, and the location carries the
// session's title. So renaming an archived session invalidates its project,
// and a client's archived list for that project follows that to the new title.
func TestRenamingAnArchivedSessionInvalidatesItsProject(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	source := newTestNavigationSource(now)
	archive := func(title string) {
		source.mu.Lock()
		defer source.mu.Unlock()
		source.inputs.Tree.Projects[0].Archived = []hubcore.TreeNode{{ID: aliasRootID, Title: title, Project: "p1", Kind: "session", State: "ended", UpdatedAt: now.Add(-30 * 24 * time.Hour)}}
		source.revision++
	}
	archive("before")
	service := newTestNavigationService(t, source)
	if _, err := service.Refresh(t.Context(), navigationChangeHint{Projects: []string{"p1"}}); err != nil {
		t.Fatal(err)
	}

	archive("after")
	mutation, err := service.Refresh(t.Context(), navigationChangeHint{Projects: []string{"p1"}})
	if err != nil {
		t.Fatal(err)
	}
	if !hasNavigationTarget(mutation.Targets, appwire.NavigationTargetProject, "p1") {
		t.Fatalf("rename targets = %+v, want project p1", mutation.Targets)
	}
}

// An archived list carries a revision of the whole list it reads, so a client
// holding a list can ask whether it changed: a first-page read naming the
// revision it holds is answered unchanged, with no rows, until any row of the
// list changes.
func TestArchivedListRevisionAnswersUnchangedUntilTheListChanges(t *testing.T) {
	at := archivedAt(100)
	rows := archivedRows("old", 3, at, archivedTitle("old"))
	p := archivedProjection(t, hubcore.TreeProject{Key: "kept", Name: "kept", Archived: rows})
	first, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: "kept", Limit: 2})
	if err != nil || first.Revision == "" || first.Unchanged {
		t.Fatalf("first read: revision %q unchanged %v, err %v", first.Revision, first.Unchanged, err)
	}
	// A later page shares the list's revision.
	request, err := parseNavigationArchivedListParams(appwire.ArchivedListParams{ProjectKey: "kept", Cursor: first.NextCursor, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if next, err := p.ArchivedList(t.Context(), request); err != nil || next.Revision != first.Revision {
		t.Fatalf("next page revision %q (%v), want the list's %q", next.Revision, err, first.Revision)
	}

	// A cursor read wants its rows, whatever revision it names.
	request.KnownRevision = first.Revision
	if next, err := p.ArchivedList(t.Context(), request); err != nil || next.Unchanged || len(next.Sessions) != 1 {
		t.Fatalf("cursor read naming the held revision = %+v (%v), want its rows", next, err)
	}

	same, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: "kept", KnownRevision: first.Revision})
	if err != nil || !same.Unchanged || len(same.Sessions) != 0 || same.Revision != first.Revision || same.Total != 3 {
		t.Fatalf("read at the held revision = %+v (%v), want unchanged with no rows", same, err)
	}

	renamed := append([]hubcore.TreeNode(nil), rows...)
	renamed[2].Title = "renamed"
	changed := archivedProjection(t, hubcore.TreeProject{Key: "kept", Name: "kept", Archived: renamed})
	moved, err := changed.ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: "kept", KnownRevision: first.Revision})
	if err != nil || moved.Unchanged || moved.Revision == first.Revision || len(moved.Sessions) != 3 {
		t.Fatalf("read after a row changed = %+v (%v), want the rows and a new revision", moved, err)
	}

	// The same rows read from another catalog are another list.
	archived := archivedProjection(t, hubcore.TreeProject{Key: "kept", Name: "kept", IsArchived: true, Archived: rows})
	if other, err := archived.ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: "kept", KnownRevision: first.Revision}); err != nil || other.Unchanged || other.Revision == first.Revision {
		t.Fatalf("read of the same rows in another catalog = %+v (%v), want a new revision", other, err)
	}
	// A fork child's change shows on a page, so it changes the revision.
	forked := append([]hubcore.TreeNode(nil), rows...)
	forked[0].Children = []hubcore.TreeNode{{ID: "fork-000", Title: "fork", Kind: "fork", State: "ended", UpdatedAt: at(0), CreatedAt: at(0)}}
	withFork := archivedProjection(t, hubcore.TreeProject{Key: "kept", Name: "kept", Archived: forked})
	if fork, err := withFork.ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: "kept", KnownRevision: first.Revision}); err != nil || fork.Unchanged {
		t.Fatalf("read after a fork child appeared = %+v (%v), want a new revision", fork, err)
	}
}

// The hub's evener/archived/list carries the revision and honours it.
func TestHubArchivedListAnswersUnchangedAtTheHeldRevision(t *testing.T) {
	server, key := archivedListServer(t, 3)
	first, err := dispatchArchivedList(t, server, appwire.ArchivedListParams{ProjectKey: key})
	if err != nil || first.Revision == "" {
		t.Fatalf("first read: revision %q, err %v", first.Revision, err)
	}
	again, err := dispatchArchivedList(t, server, appwire.ArchivedListParams{ProjectKey: key, Revision: first.Revision})
	if err != nil || !again.Unchanged || string(again.Sessions) != "[]" || again.Total != 3 {
		t.Fatalf("read at the held revision = %+v (%v), want unchanged with no rows", again, err)
	}
}

// One projection caches each list's revision under its own catalog and key,
// and never a key no catalog holds, whatever keys clients send.
func TestArchivedListRevisionCacheKeepsListsApart(t *testing.T) {
	p := archivedProjection(t,
		hubcore.TreeProject{Key: "one", Name: "one", Archived: archivedRows("one", 2, archivedAt(100), archivedTitle("one"))},
		hubcore.TreeProject{Key: "two", Name: "two", Archived: archivedRows("two", 2, archivedAt(100), archivedTitle("two"))},
	)
	revisions := map[string]string{}
	for _, key := range []string{"one", "two"} {
		page, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: key})
		if err != nil {
			t.Fatal(err)
		}
		revisions[key] = page.Revision
	}
	if revisions["one"] == revisions["two"] {
		t.Fatalf("two lists share revision %q", revisions["one"])
	}
	for key, revision := range revisions {
		if again, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: key, KnownRevision: revision}); err != nil || !again.Unchanged {
			t.Fatalf("%s at its own revision = %+v (%v), want unchanged", key, again, err)
		}
	}
	if _, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: "nowhere"}); err != nil {
		t.Fatal(err)
	}
	cached := 0
	p.archivedLists.Range(func(key, _ any) bool {
		cached++
		if key.(archivedListKey).ProjectKey == "nowhere" {
			t.Errorf("cached a key no catalog holds: %q", key)
		}
		return true
	})
	if cached != 2 {
		t.Fatalf("cache holds %d lists, want 2", cached)
	}
}

// A key in both archive-status catalogs resolves per catalog for every read:
// each session is located with the catalog whose project holds it, and a read
// naming that catalog returns the project holding it. Only an unresolved
// directory's "no-project" key can be in both.
func TestAKeyInSeveralCatalogsResolvesToOneForEveryRead(t *testing.T) {
	at := func(base int) func(int) time.Time {
		return func(i int) time.Time { return time.Unix(int64(base+i), 0).UTC() }
	}
	named := func(prefix string) func(int) string {
		return func(i int) string { return fmt.Sprintf("%s %d", prefix, i) }
	}
	const key = "no-project"
	active := hubcore.TreeProject{Key: key, Name: key, Recent: archivedRows("active", 2, at(10), named("active")), Archived: archivedRows("active-old", 1, at(1), named("active old"))}
	archived := hubcore.TreeProject{Key: key, Name: key, IsArchived: true, Recent: archivedRows("archived", 2, at(30), named("archived")), Archived: archivedRows("archived-old", 1, at(2), named("archived old"))}
	p := archivedProjection(t, active, archived)

	for _, testCase := range []struct {
		project hubcore.TreeProject
		catalog navigationResourceKind
	}{
		{active, navigationResourceProjects},
		{archived, navigationResourceArchivedProjects},
	} {
		for _, row := range testCase.project.Recent {
			location, ok := p.Location("local:" + row.ID)
			if !ok {
				t.Fatalf("%s has no location", row.ID)
			}
			if got := navigationResourceKind(location.Catalog); got != testCase.catalog {
				t.Fatalf("%s location catalog = %q, want %q", row.ID, got, testCase.catalog)
			}
			project, ok := p.Project(testCase.catalog, location.ProjectKey, "")
			if !ok || !slices.ContainsFunc(project.Recent.Sessions, func(s hubapi.NavigationSessionSummary) bool { return s.SessionID == row.ID }) {
				t.Fatalf("%s is located in project %q, whose read does not hold it: %+v", row.ID, location.ProjectKey, project.Recent.Sessions)
			}
			page, err := p.ProjectPage(testCase.catalog, location.ProjectKey, location.Tier, 0, 10, "")
			if err != nil || !slices.ContainsFunc(page.Sessions, func(s hubapi.NavigationSessionSummary) bool { return s.SessionID == row.ID }) {
				t.Fatalf("%s is located in %s/%s, whose page does not hold it: %+v (%v)", row.ID, location.ProjectKey, location.Tier, page.Sessions, err)
			}
		}
		for _, row := range testCase.project.Archived {
			location, ok := p.Location("local:" + row.ID)
			if !ok {
				t.Fatalf("%s has no location", row.ID)
			}
			if got := navigationResourceKind(location.Catalog); got != testCase.catalog {
				t.Fatalf("%s location catalog = %q, want %q", row.ID, got, testCase.catalog)
			}
			archivedList, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: testCase.catalog, ProjectKey: location.ProjectKey})
			if err != nil || !slices.ContainsFunc(archivedList.Sessions, func(s hubapi.NavigationSessionSummary) bool { return s.SessionID == row.ID }) {
				t.Fatalf("%s is located in project %q, whose archived list does not hold it: %+v (%v)", row.ID, location.ProjectKey, archivedList.Sessions, err)
			}
		}
	}
}

// The unhinted candidates are a copy, so a caller changing them cannot change
// the order every read of a key resolves in.
func TestArchivedListCandidatesDoNotShareTheCatalogOrder(t *testing.T) {
	candidates := archivedListCandidates("")
	candidates[0] = navigationResourceTestRuns
	if order := navigationCatalogOrder(); order[0] != navigationResourceProjects {
		t.Fatalf("changing the candidates changed navigationCatalogOrder: %v", order)
	}
}

// A change only to a row's decoration (favorite, pin, its source going
// offline) shows on a page, so it moves the list's revision too.
func TestArchivedListRevisionMovesWithARowsDecoration(t *testing.T) {
	rows := archivedRows("old", 2, archivedAt(100), archivedTitle("old"))
	project := hubcore.TreeProject{Key: "kept", Name: "kept", Archived: rows}
	read := func(inputs navigationBuildInputs) string {
		t.Helper()
		inputs.GenerationID, inputs.Revision = "generation", 1
		inputs.Tree = hubcore.Tree{Projects: []hubcore.TreeProject{project}}
		p, err := buildNavigationProjection(t.Context(), inputs)
		if err != nil {
			t.Fatal(err)
		}
		page, err := p.ArchivedList(t.Context(), navigationArchivedListRequest{ProjectKey: "kept"})
		if err != nil {
			t.Fatal(err)
		}
		return page.Revision
	}
	plain := read(navigationBuildInputs{})
	favorite := map[string]bool{rows[0].ID: true}
	favored := read(navigationBuildInputs{SessionFavorite: favorite})
	if favored == plain {
		t.Errorf("a favorite left the revision at %q", favored)
	}
	// A row shows its pin by no longer showing as a favorite.
	pinned := read(navigationBuildInputs{
		SessionFavorite: favorite,
		PinSections:     []hubcore.PinSection{{ID: "pins", Name: "Pins"}},
		PinAssignments:  map[hubcore.ArchiveKey]hubcore.SessionPin{hubcore.SessionPinKey("local", rows[0].ID): {Source: "local", SessionID: rows[0].ID, SectionID: "pins"}},
	})
	if pinned == favored {
		t.Errorf("pinning a favorite left the revision at %q", pinned)
	}
	if offline := read(navigationBuildInputs{Sources: []hubapi.Source{{ID: "local", Label: "Local", Kind: "local", Online: false}}}); offline == plain {
		t.Errorf("its source going offline left the revision at %q", offline)
	}
}

func TestNavigationActivitySummaryCutover(t *testing.T) {
	service := newNavigationReadTestService(t)
	server := appserver.NewServer(appserver.ServerConfig{ServerName: "test"})
	registerNavigationReadHandler(server, service)
	_, err := dispatchNavigationReadRaw(t, server, `{"resource":"manifest","representationVersion":2}`)
	assertNavigationWireError(t, err, appwire.CodeInvalidParams, appwire.ErrorInvalidParams)
	if _, err := dispatchNavigationReadRaw(t, server, `{"resource":"manifest","representationVersion":3}`); err != nil {
		t.Fatal(err)
	}
	if _, err := navigationReadKey(appwire.NavigationReadParams{Resource: "subagents", Ref: "local:root"}); err == nil {
		t.Fatal("removed child resource accepted")
	}
}

func TestNavigationActivitySummaryHasCountsWithoutDetail(t *testing.T) {
	jobs := make([]appwire.EvenerJobInfo, 2000)
	for i := range jobs {
		jobs[i] = appwire.EvenerJobInfo{JobID: "job", Status: "running", Command: strings.Repeat("x", 8000)}
	}
	jobs[0].Command = ""
	watches := watchListForCap(2000, 700)
	node := hubcore.TreeNode{ID: "root", Kind: "session", State: "idle", RunningJobs: jobs, CompletedJobs: jobs, Watches: watches}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "g", Tree: hubcore.Tree{Live: []hubcore.TreeNode{node}}})
	if err != nil {
		t.Fatal(err)
	}
	page := projection.LivePage(0, 50)
	if len(page.Sessions) != 1 {
		t.Fatalf("sessions=%d", len(page.Sessions))
	}
	raw, err := json.Marshal(page.Sessions[0])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]float64{"running_job_count": 2000, "watch_count": 2000, "armed_watch_count": 1300} {
		if fields[name] != want {
			t.Errorf("%s=%v want%v", name, fields[name], want)
		}
	}
	command, ok := fields["running_job_command"].(string)
	if !ok || utf8.RuneCountInString(command) > maxNavigationLabelRunes || command == "" {
		t.Errorf("command bound=%d present=%v", len(command), ok)
	}
	for _, name := range []string{"running_jobs", "completed_jobs", "watches", "omitted_watches", "omitted_armed_watches", "needs_you_subagents"} {
		if _, ok := fields[name]; ok {
			t.Errorf("detail field %s emitted", name)
		}
	}
	if len(raw) > 1600 {
		t.Errorf("summary cost=%d", len(raw))
	}
	fingerprints, _, err := navigationLogicalFingerprintsContext(t.Context(), projection)
	if err != nil {
		t.Fatal(err)
	}
	for key := range fingerprints {
		if string(key.Kind) == "subagents" {
			t.Errorf("child fingerprint=%+v", key)
		}
	}
}

func TestNavigationFittingPreservesCompactCounts(t *testing.T) {
	rows := navigationMaxFieldSectionNodes(time.Unix(1_700_000_000, 0).UTC())
	for i := range rows {
		rows[i].Watches = watchListForCap(30, 10)
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "g", Revision: 1, Tree: hubcore.Tree{Live: rows}})
	if err != nil {
		t.Fatal(err)
	}
	key := navigationResourceKey{Kind: navigationResourceLive, Limit: maxNavigationSectionRows, Generation: "g", Revision: 1}
	page := projection.LivePage(0, maxNavigationSectionRows)
	response := appwire.NavigationReadResponse{Status: "ok", GenerationID: "g", Revision: 1, ETag: "etag", Representation: appwire.NavigationRepresentationSnapshot}
	full, err := normalizeNavigationResource(key, page)
	if err != nil {
		t.Fatal(err)
	}
	response.Data, err = json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	capBytes := len(encoded) / 2
	fitted, data, err := fitNavigationV3Snapshot(key, page, response, capBytes)
	if err != nil {
		t.Fatal(err)
	}
	response.Data = data
	encoded, err = json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > capBytes {
		t.Fatalf("response=%d cap=%d", len(encoded), capBytes)
	}
	count := 0
	for _, entity := range fitted.Entities {
		if entity.Kind != "session" {
			continue
		}
		var summary hubapi.NavigationSessionSummary
		if err := json.Unmarshal(entity.Value, &summary); err != nil {
			t.Fatal(err)
		}
		if summary.RunningJobCount != 12 || summary.WatchCount != 30 || summary.ArmedWatchCount != 20 || summary.RunningJobCommand == "" || len(summary.Children) != 0 {
			t.Fatalf("fitted summary lost own facts: %+v", summary)
		}
		count++
	}
	if count == 0 || count >= len(rows) {
		t.Fatalf("fit did not shed a nonempty prefix: %d/%d", count, len(rows))
	}
	var metadata hubapi.NavigationSectionResource
	if err := json.Unmarshal(fitted.Metadata, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.Remaining != len(rows)-count || !metadata.Truncated {
		t.Fatalf("metadata=%+v kept=%d", metadata, count)
	}
	if err := validateNavigationResourceSnapshot(key, "g", 1, fitted); err != nil {
		t.Fatal(err)
	}
}

// rowWithRunningJobs projects one live session carrying the given jobs and
// returns its summary row, the shape every running-job case below inspects.
func rowWithRunningJobs(t *testing.T, jobs ...appwire.EvenerJobInfo) hubapi.NavigationSessionSummary {
	t.Helper()
	node := hubcore.TreeNode{ID: "root", Kind: "session", State: "active", RunningJobs: jobs}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "g", Tree: hubcore.Tree{Live: []hubcore.TreeNode{node}}})
	if err != nil {
		t.Fatal(err)
	}
	page := projection.LivePage(0, 50)
	if len(page.Sessions) != 1 {
		t.Fatalf("sessions=%d", len(page.Sessions))
	}
	return page.Sessions[0]
}

// A running job's own stated intent is the row's work text: the command says
// what is executing, the intent says why. The projector takes it from the same
// job whose command it takes, bounded like every other row why text.
func TestNavigationSummaryCarriesTheRunningJobIntent(t *testing.T) {
	row := rowWithRunningJobs(t, appwire.EvenerJobInfo{
		JobID:   "job-1",
		JobType: "shell",
		Status:  "running",
		Command: "go test ./agent/...",
		Intent:  "Checking the rail's row tests.",
	})
	if row.RunningJobIntent != "Checking the rail's row tests." {
		t.Fatalf("running_job_intent = %q, want the job's stated intent", row.RunningJobIntent)
	}
	if row.RunningJobCommand != "go test ./agent/..." {
		t.Fatalf("running_job_command = %q, want the command it belongs to", row.RunningJobCommand)
	}
}

// A command with no stated intent leaves the field absent, so a client keeps
// its command fallback rather than rendering an empty line.
func TestNavigationSummaryOmitsAnUnstatedRunningJobIntent(t *testing.T) {
	row := rowWithRunningJobs(t, appwire.EvenerJobInfo{JobID: "job-1", JobType: "shell", Status: "running", Command: "make test"})
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, present := fields["running_job_intent"]; present {
		t.Fatalf("unstated intent reached the wire: %v", fields["running_job_intent"])
	}
}

// The intent is cut to the same bound the activity read uses, so one runaway
// statement cannot widen a row.
func TestNavigationSummaryBoundsTheRunningJobIntent(t *testing.T) {
	row := rowWithRunningJobs(t, appwire.EvenerJobInfo{
		JobID: "job-1", JobType: "shell", Status: "running",
		Command: "make test",
		Intent:  strings.Repeat("i", 5_000),
	})
	intent := row.RunningJobIntent
	if got := utf8.RuneCountInString(intent); got > appwire.MaxIntentRunes {
		t.Fatalf("running_job_intent is %d runes, want at most %d", got, appwire.MaxIntentRunes)
	}
	if intent == "" {
		t.Fatal("a stated intent was dropped")
	}
}

// The command and the intent come from ONE job: pairing them across jobs would
// name one command's purpose beside another's command. An intent-only job
// therefore wins the row outright and leaves the command empty.
func TestNavigationSummaryPairsCommandAndIntentFromOneJob(t *testing.T) {
	row := rowWithRunningJobs(t,
		appwire.EvenerJobInfo{JobID: "job-1", JobType: "shell", Status: "running", Intent: "Checking the rows."},
		appwire.EvenerJobInfo{JobID: "job-2", JobType: "shell", Status: "running", Command: "make test"},
	)
	if row.RunningJobIntent != "Checking the rows." {
		t.Fatalf("running_job_intent = %q, want the first job's", row.RunningJobIntent)
	}
	if row.RunningJobCommand != "" {
		t.Fatalf("running_job_command = %q, want the same job's (which stated none)", row.RunningJobCommand)
	}
}

// Job list order is not semantic, so the row's job is chosen by rule:
// foreground before background, then the lowest job ID. Two probes of one job
// set must never name different work.
func TestNavigationSummaryPicksTheRowJobByRule(t *testing.T) {
	foreground := appwire.EvenerJobInfo{JobID: "job-a", JobType: "shell", Status: "running", Command: "make test"}
	background := appwire.EvenerJobInfo{JobID: "job-b", JobType: "shell", Status: "running", Background: true, Intent: "Polling the logs."}
	// A silent job would blank the row, so it is skipped entirely.
	silent := appwire.EvenerJobInfo{JobID: "job-0", JobType: "shell", Status: "running"}
	for name, jobs := range map[string][]appwire.EvenerJobInfo{
		"foreground over background": {foreground, background},
		"reversed order":             {background, foreground},
		"a silent job":               {silent, foreground},
	} {
		row := rowWithRunningJobs(t, jobs...)
		if row.RunningJobCommand != "make test" || row.RunningJobIntent != "" {
			t.Errorf("%s: command=%q intent=%q, want the foreground job alone", name, row.RunningJobCommand, row.RunningJobIntent)
		}
	}
}

// TestNavigationRowsCarryApprovalPending pins the approval's wire contract: a
// live session blocked on a sandbox approval carries approval_pending on its
// Live and NeedsYou rows, keeps reporting its real state ("active"), and names
// what the oldest card asks for: approval_tool, the tool that was denied, and
// approval_target, the full path it was denied. A row without an approval
// omits all three keys.
func TestNavigationRowsCarryApprovalPending(t *testing.T) {
	projectDir := filepath.Join(t.TempDir(), "evener")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{Entry: rendezvous.Entry{PID: 1, SessionID: "01APPROVAL", WorkingDir: project.CanonicalPath}, SessionID: "01APPROVAL", Status: appwire.ThreadStatusActive, PendingEscalation: true, PendingEscalations: []appwire.SandboxEscalationRequested{
			{EscalationID: "esc_1", Tool: "write_file", Kind: "file_tool", DeniedPath: "/home/me/sites/docs/index.md"},
			{EscalationID: "esc_2", Tool: "edit_file", Kind: "file_tool", DeniedPath: "/etc/hosts"},
		}},
		hubcore.LiveEntry{Entry: rendezvous.Entry{PID: 2, SessionID: "01WORKING", WorkingDir: project.CanonicalPath}, SessionID: "01WORKING", Status: appwire.ThreadStatusActive},
	)
	web := NewWebServer(hubcore.WebConfig{Past: hubcore.NewPastIndex(""), Roster: roster})
	snapshot, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", time.Now())
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	projection, err := buildNavigationProjection(t.Context(), snapshot.Inputs)
	if err != nil {
		t.Fatalf("buildNavigationProjection: %v", err)
	}

	needsYou := projection.NeedsYouPage(0, 50).Sessions
	if len(needsYou) != 1 || needsYou[0].SessionID != "01APPROVAL" {
		t.Fatalf("needs-you rows = %#v, want only the session blocked on an approval", needsYou)
	}
	if !needsYou[0].ApprovalPending || needsYou[0].State != "active" {
		t.Fatalf("needs-you row = %#v, want approval_pending with its real state active", needsYou[0])
	}
	if needsYou[0].ApprovalTool != "write_file" || needsYou[0].ApprovalTarget != "/home/me/sites/docs/index.md" {
		t.Fatalf("needs-you row = %#v, want the first card's write_file and its full path", needsYou[0])
	}
	liveRows := projection.LivePage(0, 50).Sessions
	if len(liveRows) != 2 {
		t.Fatalf("live rows = %#v, want both sessions", liveRows)
	}
	for _, row := range liveRows {
		assertNavigationApprovalJSON(t, row, row.SessionID == "01APPROVAL")
	}
}

// assertNavigationApprovalJSON checks a row's approval keys on the wire: the
// row blocked on the write_file card carries all three with that card's
// values, and every other row omits them.
func assertNavigationApprovalJSON(t *testing.T, row hubapi.NavigationSessionSummary, approving bool) {
	t.Helper()
	want := map[string]string{"approval_pending": "true", "approval_tool": `"write_file"`, "approval_target": `"/home/me/sites/docs/index.md"`}
	fields := navigationSummaryJSONFields(t, row)
	for key, value := range want {
		raw, carried := fields[key]
		if approving && string(raw) != value {
			t.Fatalf("approval row %s JSON %s = %s, want %s (row = %#v)", row.Ref, key, raw, value, row)
		}
		if !approving && carried {
			t.Fatalf("row %s carries %s; want the key absent: %#v", row.Ref, key, row)
		}
	}
}

// A target past the label bound arrives cut to it, and a tool past the identity
// bound arrives cut to that, so one long path cannot make the hub's schema, and
// then the client's codec, refuse the whole section and every other row in it.
func TestNavigationProjectionTruncatesTheApprovalDetail(t *testing.T) {
	rows := liveNavigationRows(t, []hubcore.TreeNode{{
		ID: "session-approval", Title: "approval", Kind: "session", State: "active", ApprovalPending: true,
		ApprovalTool:   strings.Repeat("t", maxNavigationIdentityBytes+10),
		ApprovalTarget: strings.Repeat("é", 600),
	}})
	row := rows["session-approval"]
	if utf8.RuneCountInString(row.ApprovalTarget) != maxNavigationLabelRunes || !strings.HasSuffix(row.ApprovalTarget, "…") {
		t.Fatalf("target = %d runes, want it cut to %d ending in an ellipsis", utf8.RuneCountInString(row.ApprovalTarget), maxNavigationLabelRunes)
	}
	if len(row.ApprovalTool) > maxNavigationIdentityBytes || !strings.HasSuffix(row.ApprovalTool, "…") {
		t.Fatalf("tool = %d bytes, want it cut to at most %d ending in an ellipsis", len(row.ApprovalTool), maxNavigationIdentityBytes)
	}
}

// TestNavigationRemoteRowsCarryTheirQuestionAndApproval pins remote-host
// parity: a remote host's session reaches the controller's navigation with its
// question and its approval, as a local one does. The asking row carries
// ask_pending and sorts into NeedsYou's question band. The row blocked on an
// approval carries approval_pending and what its card asks for (approval_tool
// and approval_target), joins NeedsYou and keeps its real state, active:
// promotion changes membership, not state. A working remote row does none of
// this, and the attention summary counts the two that need the user.
func TestNavigationRemoteRowsCarryTheirQuestionAndApproval(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{
		{ID: "asking", Source: "devbox", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting}, Evener: appwire.EvenerThread{AskPending: true}},
		{ID: "approving", Source: "devbox", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}, Evener: appwire.EvenerThread{
			PendingEscalations: []appwire.SandboxEscalationRequested{
				{ThreadID: "approving", Ref: "devbox:approving", EscalationID: "esc_1", Tool: "write_file", Kind: "file_tool", DeniedPath: "/home/me/sites/docs/index.md"},
			},
		}},
		{ID: "working", Source: "devbox", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}, true), nil)
	web := NewWebServer(hubcore.WebConfig{RemoteThreadCache: cache})

	captured, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", time.Now())
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	projection, err := buildNavigationProjection(t.Context(), captured.Inputs)
	if err != nil {
		t.Fatalf("buildNavigationProjection: %v", err)
	}

	needsYou := projection.NeedsYouPage(0, 50).Sessions
	if len(needsYou) != 2 || needsYou[0].Ref != "devbox:asking" || needsYou[1].Ref != "devbox:approving" {
		t.Fatalf("needs-you rows = %#v, want the asking row, then the row blocked on an approval", needsYou)
	}
	if !needsYou[0].AskPending {
		t.Fatalf("asking needs-you row = %#v, want ask_pending", needsYou[0])
	}
	if !needsYou[1].ApprovalPending || needsYou[1].State != "active" || needsYou[1].AskPending {
		t.Fatalf("approval needs-you row = %#v, want approval_pending, its real state active and no question", needsYou[1])
	}
	if attention := captured.Inputs.AttentionSummary; attention.NeedsYou != 2 || attention.Working != 1 {
		t.Fatalf("attention summary = %+v, want two needing you and one working", attention)
	}

	if asking := navigationProjectedSummary(t, projection, "devbox:asking"); !asking.AskPending {
		t.Fatalf("asking row = %#v, want ask_pending", asking)
	}
	for _, ref := range []string{"devbox:approving", "devbox:working"} {
		row := navigationProjectedSummary(t, projection, ref)
		if _, carried := navigationSummaryJSONFields(t, row)["ask_pending"]; carried {
			t.Fatalf("row %s carries ask_pending; want the key absent: %#v", ref, row)
		}
	}
	for _, ref := range []string{"devbox:approving", "devbox:asking", "devbox:working"} {
		assertNavigationApprovalJSON(t, navigationProjectedSummary(t, projection, ref), ref == "devbox:approving")
	}
}

// A row asking a question names it: its text, the option labels and how many
// questions wait (S1b). The hub re-cuts what a daemon sent to the wire's
// bounds, so a remote host or an older daemon cannot widen a row, and a row
// with no question carries no key.
func TestNavigationRowsCarryThePendingQuestion(t *testing.T) {
	rows := liveNavigationRows(t, []hubcore.TreeNode{
		{ID: "session-asking", Title: "asking", Kind: "session", State: "awaiting", AskPending: true, Question: &appwire.PendingQuestion{
			Question: "Keep or drop the implied options?", Options: []string{"Drop them", "Keep them"}, Count: 2,
		}},
		{ID: "session-wide", Title: "wide", Kind: "session", State: "awaiting", AskPending: true, Question: &appwire.PendingQuestion{
			Question: "Line one\nline two " + strings.Repeat("word ", 100), Options: []string{"A", "", "B", "C", "D", "E", "F"}, Count: 1,
		}},
		{ID: "session-working", Title: "working", Kind: "session", State: "active"},
	})

	want := &hubapi.NavigationQuestion{Text: "Keep or drop the implied options?", Options: []string{"Drop them", "Keep them"}, Count: 2}
	if got := rows["session-asking"].Question; !reflect.DeepEqual(got, want) {
		t.Fatalf("asking row question = %+v, want %+v", got, want)
	}
	if got, want := string(navigationSummaryJSONFields(t, rows["session-asking"])["question"]), `{"text":"Keep or drop the implied options?","options":["Drop them","Keep them"],"count":2}`; got != want {
		t.Errorf("asking row question on the wire = %s, want %s", got, want)
	}
	wide := rows["session-wide"].Question
	if wide == nil || strings.ContainsAny(wide.Text, "\r\n") || utf8.RuneCountInString(wide.Text) > appwire.MaxQuestionTextRunes ||
		!reflect.DeepEqual(wide.Options, []string{"A", "B", "C", "D", "E"}) {
		t.Fatalf("wide row question = %+v, want one bounded line and five non-empty labels", wide)
	}
	if question, carried := navigationSummaryJSONFields(t, rows["session-working"])["question"]; carried {
		t.Fatalf("a row with no question carries %s", question)
	}
}

// A question the schema would refuse, which only a malformed daemon answer can
// carry, is dropped from its row instead of failing the whole resource; the
// row keeps its ask flag.
func TestNavigationRowsDropAQuestionTheSchemaRefuses(t *testing.T) {
	rows := liveNavigationRows(t, []hubcore.TreeNode{
		{ID: "session-blank", Title: "blank", Kind: "session", State: "awaiting", AskPending: true, Question: &appwire.PendingQuestion{Question: " \n ", Count: 1}},
		{ID: "session-uncounted", Title: "uncounted", Kind: "session", State: "awaiting", AskPending: true, Question: &appwire.PendingQuestion{Question: "Which?"}},
	})
	for _, id := range []string{"session-blank", "session-uncounted"} {
		row, listed := rows[id]
		if !listed || !row.AskPending || row.Question != nil {
			t.Errorf("%s = %+v (listed %v), want the asking row listed without a question", id, row.Question, listed)
		}
	}
}

// The hub schema refuses a question the codec would refuse, and text the
// projector's cut never yields.
func TestNavigationSchemaBoundsTheQuestion(t *testing.T) {
	session := navigationSchemaSession("local:schema-session", "schema-session")
	session.Question = &hubapi.NavigationQuestion{
		Text:    strings.Repeat("é", appwire.MaxQuestionTextRunes),
		Options: []string{strings.Repeat("x", appwire.MaxQuestionOptionRunes), "B", "C", "D", "E"},
		Count:   1,
	}
	if !navigationSessionValueValid(session) {
		t.Fatal("a question at every bound was refused")
	}
	for name, question := range map[string]hubapi.NavigationQuestion{
		"empty text":                  {Count: 1},
		"text past its bound":         {Text: strings.Repeat("é", appwire.MaxQuestionTextRunes+1), Count: 1},
		"a line break":                {Text: "one\ntwo", Count: 1},
		"a leading space":             {Text: " Which?", Count: 1},
		"invalid UTF-8":               {Text: "ok\xff", Count: 1},
		"no question counted":         {Text: "Which?"},
		"six options":                 {Text: "Which?", Options: []string{"A", "B", "C", "D", "E", "F"}, Count: 1},
		"an empty option":             {Text: "Which?", Options: []string{""}, Count: 1},
		"an option past its bound":    {Text: "Which?", Options: []string{strings.Repeat("x", appwire.MaxQuestionOptionRunes+1)}, Count: 1},
		"an option with a line break": {Text: "Which?", Options: []string{"a\nb"}, Count: 1},
	} {
		session.Question = &question
		if navigationSessionValueValid(session) {
			t.Errorf("a question with %s was accepted", name)
		}
	}
}

// A cloned summary owns its question: a row handed to one reader cannot change
// another's.
func TestCloneNavigationSummaryOwnsTheQuestion(t *testing.T) {
	original := hubapi.NavigationSessionSummary{Question: &hubapi.NavigationQuestion{Text: "Which?", Options: []string{"A", "B"}, Count: 1}}
	clone := cloneNavigationSummary(original)
	original.Question.Options[0] = "changed"
	original.Question.Count = 9
	if clone.Question == nil || clone.Question.Options[0] != "A" || clone.Question.Count != 1 {
		t.Fatalf("clone question = %+v, want its own copy", clone.Question)
	}
}

// pinSubagentFixture is a hub with one root, a subagent that has a parent, and
// a subagent whose parent link is lost (the tree still shows that one as a
// root today), all pinned into one section and favorited.
type pinSubagentFixture struct {
	web       *WebServer
	pins      *hubcore.PinSectionStore
	favorites *hubcore.FavoriteStore
	section   hubcore.PinSection
}

func newPinSubagentFixture(t *testing.T) pinSubagentFixture {
	t.Helper()
	now := timeNowForTest()
	dir := t.TempDir()
	pins := closeOnCleanup(t, hubcore.NewPinSectionStore(filepath.Join(dir, "pins.db")))
	favorites := closeOnCleanup(t, hubcore.NewFavoriteStore(filepath.Join(dir, "favorites.db")))
	web := NewWebServer(hubcore.WebConfig{Past: hubcore.NewPastIndex(""), PinSections: pins, Favorite: favorites})
	web.injectMetasForTest([]schema.SessionMeta{
		{ID: "01ROOT", UpdatedAt: now},
		{ID: "01CHILD", ParentSessionID: "01ROOT", IsSubagent: true, UpdatedAt: now},
		{ID: "01LOST", IsSubagent: true, UpdatedAt: now},
	})
	section, _, err := pins.CreateOrReuseAndAssign("Research", "", "01ROOT", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"01CHILD", "01LOST", "01UNKNOWN"} {
		if _, _, err := pins.Assign(section.ID, "", id, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"01ROOT", "01CHILD", "01LOST"} {
		if err := favorites.Set("", "session", id, true, now); err != nil {
			t.Fatal(err)
		}
	}
	return pinSubagentFixture{web: web, pins: pins, favorites: favorites, section: section}
}

func TestNavigationDropsPinnedSubagentsButKeepsTheirStoreRows(t *testing.T) {
	f := newPinSubagentFixture(t)
	snapshot, err := (webNavigationSource{web: f.web}).Capture(t.Context(), "generation", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	assigned := snapshot.Inputs.PinAssignments
	for _, id := range []string{"01CHILD", "01LOST"} {
		if _, ok := assigned[hubcore.SessionPinKey("", id)]; ok {
			t.Errorf("navigation presents a pin on subagent %s", id)
		}
	}
	// A root keeps its pin, and an id no source knows keeps its dormant pin.
	for _, id := range []string{"01ROOT", "01UNKNOWN"} {
		if _, ok := assigned[hubcore.SessionPinKey("", id)]; !ok {
			t.Errorf("navigation lost the pin on %s", id)
		}
	}
	if len(snapshot.Inputs.PinSections) != 1 || snapshot.Inputs.PinSections[0].MemberCount != 2 {
		t.Fatalf("navigation sections = %+v, want one section counting only the root and the unknown id", snapshot.Inputs.PinSections)
	}

	stored, err := f.pins.Assignments()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 4 {
		t.Fatalf("the store holds %d assignments after a build, want all 4 kept", len(stored))
	}
	sections, err := f.pins.Sections()
	if err != nil || len(sections) != 1 || sections[0].MemberCount != 4 {
		t.Fatalf("store sections = %+v, %v; the store keeps counting every row", sections, err)
	}
}

func TestNavigationDropsFavoritesOnSubagents(t *testing.T) {
	f := newPinSubagentFixture(t)
	snapshot, err := (webNavigationSource{web: f.web}).Capture(t.Context(), "generation", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	favorite := snapshot.Inputs.SessionFavorite
	if !favorite["01ROOT"] {
		t.Errorf("root favorite lost: %v", favorite)
	}
	for _, id := range []string{"01CHILD", "01LOST"} {
		if favorite[id] {
			t.Errorf("navigation presents a favorite on subagent %s", id)
		}
	}
	stored, err := f.favorites.Favorites()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 3 {
		t.Fatalf("the store holds %d favorites after a build, want all 3 kept", len(stored))
	}
}

func TestNavigationDropsPinOnLiveSubagentWithoutMeta(t *testing.T) {
	now := timeNowForTest()
	pins := closeOnCleanup(t, hubcore.NewPinSectionStore(filepath.Join(t.TempDir(), "pins.db")))
	web := NewWebServer(hubcore.WebConfig{
		Past:        hubcore.NewPastIndex(""),
		PinSections: pins,
		Roster:      hubcore.NewRosterWithEntries(liveForPinTest("01ROOT", "01RUNNING"), liveForPinTest("01RUNNING")),
	})
	section, _, err := pins.CreateOrReuseAndAssign("Research", "", "01ROOT", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := pins.Assign(section.ID, "", "01RUNNING", now); err != nil {
		t.Fatal(err)
	}
	snapshot, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := snapshot.Inputs.PinAssignments[hubcore.SessionPinKey("", "01RUNNING")]; ok {
		t.Fatal("navigation presents a pin on a running subagent whose meta has not arrived")
	}
	if _, ok := snapshot.Inputs.PinAssignments[hubcore.SessionPinKey("", "01ROOT")]; !ok {
		t.Fatal("navigation lost the live root's pin")
	}
}

func TestUnpinRemovesAStaleSubagentPin(t *testing.T) {
	f := newPinSubagentFixture(t)
	for _, ref := range []string{"local:01CHILD", "01LOST", "01UNKNOWN"} {
		response, err := dispatchPinning[appwire.SessionPinUnpinResponse](t, f.web, appwire.MethodEvenerSessionPinUnpin, appwire.SessionPinUnpinParams{SessionRef: ref})
		if err != nil {
			t.Fatalf("unpin %s: %v", ref, err)
		}
		if !response.OK || !response.Changed {
			t.Fatalf("unpin %s = %+v, want the stale row removed", ref, response)
		}
	}
	stored, err := f.pins.Assignments()
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 {
		t.Fatalf("store holds %d assignments, want only the root's", len(stored))
	}
}

func TestUnpinStillRefusesAnEmptyRef(t *testing.T) {
	f := newPinSubagentFixture(t)
	if _, err := dispatchPinning[appwire.SessionPinUnpinResponse](t, f.web, appwire.MethodEvenerSessionPinUnpin, appwire.SessionPinUnpinParams{SessionRef: " "}); err == nil {
		t.Fatal("unpin of an empty ref succeeded")
	}
}

func TestUnpinRemovesARemoteSubagentPin(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{
		{ID: "th_sub", Source: "host-a", Evener: appwire.EvenerThread{Ref: "host-a:th_sub", Kind: "subagent", ParentRef: "host-a:th_1"}, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}, true), nil)
	pins := closeOnCleanup(t, hubcore.NewPinSectionStore(filepath.Join(t.TempDir(), "pins.db")))
	web := NewWebServer(hubcore.WebConfig{Past: hubcore.NewPastIndex(""), PinSections: pins, RemoteThreadCache: cache})
	if _, _, err := pins.CreateOrReuseAndAssign("Research", "host-a", "th_sub", timeNowForTest()); err != nil {
		t.Fatal(err)
	}
	response, err := dispatchPinning[appwire.SessionPinUnpinResponse](t, web, appwire.MethodEvenerSessionPinUnpin, appwire.SessionPinUnpinParams{SessionRef: "host-a:th_sub"})
	if err != nil || !response.Changed {
		t.Fatalf("unpin = %+v, %v; want the remote subagent pin removed", response, err)
	}
}

// classifyReferenced runs the authority for the given decision ids against the
// hub's current sources, the way a capture does.
func classifyReferenced(t *testing.T, web *WebServer, ids ...string) map[string]hubcore.FavoriteDecisionClassification {
	t.Helper()
	snapshot := web.navigationSnapshot(t.Context())
	authority, _ := web.favoriteAuthorityForReferences(snapshot, ids)
	decisions := make(map[hubcore.ArchiveKey]bool, len(ids))
	for _, id := range ids {
		decisions[hubcore.ArchiveKey{Kind: "session", ID: id}] = true
	}
	out := make(map[string]hubcore.FavoriteDecisionClassification, len(ids))
	for key, classification := range hubcore.ClassifyFavoriteDecisions(decisions, authority).Classifications {
		out[key.ID] = classification
	}
	return out
}

func TestReferencedAuthorityClassifiesRootsSubagentsAndUnknownIDs(t *testing.T) {
	f := newPinSubagentFixture(t)
	got := classifyReferenced(t, f.web, "01ROOT", "local:01ROOT", "01CHILD", "01LOST", "01UNKNOWN")
	want := map[string]hubcore.FavoriteDecisionState{
		"01ROOT":       hubcore.FavoriteDecisionValid,
		"local:01ROOT": hubcore.FavoriteDecisionValid,
		"01CHILD":      hubcore.FavoriteDecisionConfirmedInvalid,
		"01LOST":       hubcore.FavoriteDecisionConfirmedInvalid,
		"01UNKNOWN":    hubcore.FavoriteDecisionDormant,
	}
	for id, state := range want {
		if got[id].State != state {
			t.Errorf("%s classified %s, want %s", id, got[id].State, state)
		}
	}
}

func TestReferencedAuthorityKeepsRemoteSourceQuality(t *testing.T) {
	threads := []appwire.Thread{
		{ID: "th_1", Source: "host-a", Evener: appwire.EvenerThread{Ref: "host-a:th_1"}, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
		{ID: "th_sub", Source: "host-a", Evener: appwire.EvenerThread{Ref: "host-a:th_sub", Kind: "subagent", ParentRef: "host-a:th_1"}, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}
	for _, test := range []struct {
		name     string
		complete bool
		want     map[string]hubcore.FavoriteDecisionState
	}{
		{"complete source", true, map[string]hubcore.FavoriteDecisionState{
			"host-a:th_1":   hubcore.FavoriteDecisionValid,
			"host-a:th_sub": hubcore.FavoriteDecisionConfirmedInvalid,
			"host-a:gone":   hubcore.FavoriteDecisionDormant,
		}},
		{"incomplete source", false, map[string]hubcore.FavoriteDecisionState{
			"host-a:th_1":   hubcore.FavoriteDecisionDormant,
			"host-a:th_sub": hubcore.FavoriteDecisionDormant,
			"host-a:gone":   hubcore.FavoriteDecisionDormant,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cache := &hubcore.RemoteThreadCache{}
			cache.Store(remoteThreadSnapshotForTest(threads, test.complete), nil)
			web := NewWebServer(hubcore.WebConfig{Past: hubcore.NewPastIndex(""), RemoteThreadCache: cache})
			got := classifyReferenced(t, web, "host-a:th_1", "host-a:th_sub", "host-a:gone")
			for id, state := range test.want {
				if got[id].State != state {
					t.Errorf("%s classified %s, want %s", id, got[id].State, state)
				}
			}
		})
	}
}

func TestReferencedAuthorityRequiresRemoteSourceMembership(t *testing.T) {
	const id = "host-a:th_1"
	row := appwire.Thread{ID: "th_1", Source: "host-a", CWD: t.TempDir(), Evener: appwire.EvenerThread{Ref: id}}
	refOnly := row
	refOnly.Source = ""
	malformed := row
	malformed.Evener.Ref = "bad ref"
	for _, test := range []struct {
		name       string
		source     string
		rows       []appwire.Thread
		incomplete []string
		want       hubcore.FavoriteAuthorityQuality
	}{
		{"matching", "host-a", []appwire.Thread{refOnly}, nil, hubcore.FavoriteAuthorityComplete},
		{"missing", "host-a", nil, nil, hubcore.FavoriteAuthorityIncomplete},
		{"other source", "host-b", []appwire.Thread{refOnly}, nil, hubcore.FavoriteAuthorityIncomplete},
		{"malformed ref", "host-a", []appwire.Thread{malformed}, nil, hubcore.FavoriteAuthorityIncomplete},
		{"flagged", "host-a", []appwire.Thread{row}, []string{id}, hubcore.FavoriteAuthorityIncomplete},
	} {
		t.Run(test.name, func(t *testing.T) {
			remote := remoteThreadSnapshotForTest([]appwire.Thread{row}, true)
			remote.Sources = map[string]hubcore.RemoteSourceSnapshot{
				test.source: {Complete: true, Threads: test.rows, IncompleteIDs: test.incomplete},
			}
			cache := &hubcore.RemoteThreadCache{}
			cache.Store(remote, nil)
			web := NewWebServer(hubcore.WebConfig{RemoteThreadCache: cache})
			authority, _ := web.favoriteAuthorityForReferences(web.navigationSnapshot(t.Context()), []string{id})
			if len(authority.Sessions) != 1 || authority.Sessions[0].Source != test.want ||
				len(authority.Projects) != 1 || authority.Projects[0].Quality != test.want {
				t.Fatalf("authority = %+v, want session and project quality %v", authority, test.want)
			}
		})
	}
}

// Parsing an invalid ref allocates an error. Extra invalid rows in a source
// must not multiply work when checking the same IDs after snapshot capture.
func TestReferencedAuthorityDoesNotReparseRemoteSourceRows(t *testing.T) {
	dir := t.TempDir()
	threads := make([]appwire.Thread, 16)
	ids := make([]string, len(threads))
	for i := range threads {
		id := fmt.Sprintf("th_%d", i)
		ids[i] = "host-a:" + id
		threads[i] = appwire.Thread{ID: id, Source: "host-a", CWD: dir, Evener: appwire.EvenerThread{Ref: ids[i]}}
	}
	cache := &hubcore.RemoteThreadCache{}
	web := NewWebServer(hubcore.WebConfig{RemoteThreadCache: cache})
	allocs := func(invalid int) float64 {
		remote := remoteThreadSnapshotForTest(threads, true)
		rows := make([]appwire.Thread, invalid)
		for i := range rows {
			rows[i].Evener.Ref = "bad ref"
		}
		remote.Sources["host-a"] = hubcore.RemoteSourceSnapshot{Complete: true, Threads: append(rows, threads...)}
		cache.Store(remote, nil)
		snapshot := web.navigationSnapshot(t.Context())
		return testing.AllocsPerRun(2, func() {
			web.favoriteAuthorityForReferences(snapshot, ids)
		})
	}
	clean, noisy := allocs(0), allocs(64)
	if noisy > 2*clean {
		t.Fatalf("authority allocations grew from %.0f to %.0f for the same referenced sessions and project", clean, noisy)
	}
}

// A root with a missing parent, or a fork original, no longer goes Dormant:
// rootness comes from the shared nesting rule (spec R3).
func TestReferencedAuthorityUsesTheSharedNestingRule(t *testing.T) {
	now := timeNowForTest()
	web := NewWebServer(hubcore.WebConfig{Past: hubcore.NewPastIndex("")})
	web.injectMetasForTest([]schema.SessionMeta{
		{ID: "01ORPHANFORK", ParentSessionID: "01MISSING", DivergenceTurn: 1, UpdatedAt: now},
		{ID: "01ORIG", ForkLabel: "edited", UpdatedAt: now},
		{ID: "01CONT", ParentSessionID: "01ORIG", DivergenceTurn: 1, UpdatedAt: now},
	})
	got := classifyReferenced(t, web, "01ORPHANFORK", "01ORIG", "01CONT")
	want := map[string]hubcore.FavoriteDecisionState{
		"01ORPHANFORK": hubcore.FavoriteDecisionValid,
		"01ORIG":       hubcore.FavoriteDecisionConfirmedInvalid,
		"01CONT":       hubcore.FavoriteDecisionValid,
	}
	for id, state := range want {
		if got[id].State != state {
			t.Errorf("%s classified %s, want %s", id, got[id].State, state)
		}
	}
}

// The authority reads one past-index entry per referenced id, however many
// sessions the hub holds.
func TestReferencedAuthorityWorkIsProportionalToReferencedIDs(t *testing.T) {
	now := timeNowForTest()
	metas := make([]schema.SessionMeta, 0, 2000)
	for i := range 2000 {
		metas = append(metas, schema.SessionMeta{ID: fmt.Sprintf("01BULK%05d", i), UpdatedAt: now})
	}
	metas = append(metas, schema.SessionMeta{ID: "01ROOT", UpdatedAt: now})
	past := hubcore.NewPastIndex("")
	past.SeedForTest(metas)

	lookups := 0
	local := localSessionIndex{
		roots: past.RootIndex(),
		known: func(id string) bool {
			lookups++
			_, ok := past.Lookup(id)
			return ok
		},
	}
	authorities, _ := referencedSessionAuthorities([]string{"01ROOT", "local:01ROOT", "01UNKNOWN"}, navigationSnapshot{}, local)
	if lookups != 2 {
		t.Fatalf("authority looked up %d ids for 2 distinct referenced local sessions", lookups)
	}
	if len(authorities) != 1 || authorities[0].ID != "01ROOT" {
		t.Fatalf("authorities = %+v, want only the known root", authorities)
	}
}

// seenLiveRows projects the Live section for one idle live session per entry of
// turnEnds against seen, keyed by session ID.
func seenLiveRows(t *testing.T, now time.Time, turnEnds map[string]time.Time, seen hubcore.SessionSeenSnapshot) map[string]hubapi.NavigationSessionSummary {
	t.Helper()
	return seenRows(t, now, turnEnds, seen, true)
}

// seenRows is seenLiveRows with the choice of whether the hub reports the
// sessions live: with markLive false they still have a live entry, but their
// rows are not live.
func seenRows(t *testing.T, now time.Time, turnEnds map[string]time.Time, seen hubcore.SessionSeenSnapshot, markLive bool) map[string]hubapi.NavigationSessionSummary {
	t.Helper()
	var metas []schema.SessionMeta
	var live []hubcore.LiveEntry
	liveIDs := make(map[string]bool)
	for id, ended := range turnEnds {
		liveIDs[id] = markLive
		metas = append(metas, schema.SessionMeta{ID: id, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}})
		live = append(live, hubcore.LiveEntry{PID: len(live) + 1, SessionID: id, Status: appwire.ThreadStatusIdle, LastTurnEndedAt: ended})
	}
	tree := buildTreeAtResolved(metas, live, nil, now)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: tree, SessionSeen: seen, Live: liveIDs})
	if err != nil {
		t.Fatal(err)
	}
	rows := make(map[string]hubapi.NavigationSessionSummary)
	for _, row := range projection.LivePage(0, 0).Sessions {
		rows[row.SessionID] = row
	}
	return rows
}

// A live row carries when its last turn ended and, against the hub's seen
// marker and epoch, whether that turn is unseen (S4). The phone reads unseen
// as Finished and its absence as Idle, and echoes turn_ended_at back as
// seenThrough, so the millisecond round trip through the wire must be exact.
func TestNavigationRowsCarryTurnEndedAtAndUnseen(t *testing.T) {
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	epoch := now.Add(-time.Hour)
	mark := now.Add(-10 * time.Minute)
	turnEnds := map[string]time.Time{
		"01SEEN":       mark,
		"01NEWER":      mark.Add(time.Millisecond),
		"01PREEPOCH":   epoch.Add(-time.Minute),
		"01POSTEPOCH":  epoch.Add(time.Minute),
		"01UNREAD":     mark.Add(-time.Minute),
		"01NEVERENDED": {},
	}
	seen := hubcore.SessionSeenSnapshot{Epoch: epoch, Records: map[hubcore.ArchiveKey]hubcore.SessionSeenRecord{
		hubcore.SessionPinKey("", "01SEEN"):   {SeenThrough: mark},
		hubcore.SessionPinKey("", "01NEWER"):  {SeenThrough: mark},
		hubcore.SessionPinKey("", "01UNREAD"): {SeenThrough: mark, Unread: true},
	}}
	rows := seenLiveRows(t, now, turnEnds, seen)
	for id, wantUnseen := range map[string]bool{
		"01SEEN": false, "01NEWER": true, "01PREEPOCH": false, "01POSTEPOCH": true, "01UNREAD": true, "01NEVERENDED": false,
	} {
		row, ok := rows[id]
		if !ok {
			t.Fatalf("no Live row for %s in %v", id, rows)
		}
		fields := navigationSummaryJSONFields(t, row)
		if _, present := fields["unseen"]; row.Unseen != wantUnseen || present != wantUnseen {
			t.Errorf("%s: unseen = %v (key present %v), want %v: the key is absent unless it is true", id, row.Unseen, present, wantUnseen)
		}
		ended := turnEnds[id]
		raw, present := fields["turn_ended_at"]
		if present == ended.IsZero() {
			t.Fatalf("%s: turn_ended_at present = %v for a turn end of %v", id, present, ended)
		}
		if want := `"` + ended.Format(time.RFC3339Nano) + `"`; present && string(raw) != want {
			t.Errorf("%s: turn_ended_at = %s, want %s", id, raw, want)
		}
	}

	// The phone marks a row seen with Date.parse(turn_ended_at): milliseconds
	// read back off the wire. That mark must clear exactly the turn it showed.
	var shownText string
	if err := json.Unmarshal(navigationSummaryJSONFields(t, rows["01NEWER"])["turn_ended_at"], &shownText); err != nil {
		t.Fatal(err)
	}
	shown, err := time.Parse(time.RFC3339Nano, shownText)
	if err != nil {
		t.Fatal(err)
	}
	seen.Records[hubcore.SessionPinKey("", "01NEWER")] = hubcore.SessionSeenRecord{SeenThrough: hubcore.UnixMilliTime(shown.UnixMilli())}
	if seenLiveRows(t, now, turnEnds, seen)["01NEWER"].Unseen {
		t.Fatal("marking the shown turn_ended_at seen left the row unseen: the millisecond round trip is not exact")
	}
}

// Capture reads the hub's seen markers beside its pins and favorites, so a
// navigation build decorates rows from the store evener/session/seen/set
// writes.
func TestNavigationCaptureReadsTheSeenMarkers(t *testing.T) {
	store := closeOnCleanup(t, hubcore.NewSessionSeenStore(filepath.Join(t.TempDir(), "index.db")))
	through := time.Date(2026, 9, 26, 11, 58, 0, 123_000_000, time.UTC)
	if _, err := markSeenForTest(store, "", "01A", through); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(hubcore.WebConfig{Past: hubcore.NewPastIndex(""), SessionSeen: store})
	snapshot, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", time.Now())
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	seen := snapshot.Inputs.SessionSeen
	if seen.Epoch.IsZero() || !seen.Records[hubcore.SessionPinKey("", "01A")].SeenThrough.Equal(through) {
		t.Fatalf("captured seen markers = %+v, want the store's epoch and the mark through %v", seen, through)
	}
}

// A navigation build owns the seen records it captured: cloning copies them.
func TestNavigationInputsCloneOwnsTheSeenRecords(t *testing.T) {
	key := hubcore.SessionPinKey("", "01A")
	inputs := navigationBuildInputs{SessionSeen: hubcore.SessionSeenSnapshot{Epoch: time.Now(), Records: map[hubcore.ArchiveKey]hubcore.SessionSeenRecord{key: {Unread: true}}}}
	clone, err := cloneNavigationInputs(t.Context(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	delete(clone.SessionSeen.Records, key)
	if !inputs.SessionSeen.Records[key].Unread {
		t.Fatal("a clone of the navigation inputs aliased the seen records")
	}
}

// A cloned summary owns its timestamps, and a summary without them clones
// without them, so the clone's JSON omits the same keys.
func TestNavigationSummaryCloneOwnsItsTimestamps(t *testing.T) {
	updatedAt := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	createdAt := updatedAt.Add(-time.Hour)
	turnEndedAt := updatedAt.Add(-time.Minute)
	updated, created, ended := updatedAt, createdAt, turnEndedAt
	original := hubapi.NavigationSessionSummary{UpdatedAt: &updated, CreatedAt: &created, TurnEndedAt: &ended}
	clone := cloneNavigationSummary(original)
	*original.UpdatedAt = updatedAt.Add(time.Hour)
	*original.CreatedAt = createdAt.Add(time.Hour)
	*original.TurnEndedAt = turnEndedAt.Add(time.Hour)
	if clone.UpdatedAt == nil || !clone.UpdatedAt.Equal(updatedAt) || clone.CreatedAt == nil || !clone.CreatedAt.Equal(createdAt) || clone.TurnEndedAt == nil || !clone.TurnEndedAt.Equal(turnEndedAt) {
		t.Fatalf("clone timestamps = %v, %v, %v; want its own %v, %v, %v", clone.UpdatedAt, clone.CreatedAt, clone.TurnEndedAt, updatedAt, createdAt, turnEndedAt)
	}
	if bare := cloneNavigationSummary(hubapi.NavigationSessionSummary{}); bare.UpdatedAt != nil || bare.CreatedAt != nil || bare.TurnEndedAt != nil {
		t.Fatalf("clone of a summary without timestamps = %v, %v, %v; want none", bare.UpdatedAt, bare.CreatedAt, bare.TurnEndedAt)
	}
}

// A live row carries the hub's seen-through mark for it, floored at the
// store's epoch, so a client can tell output that streamed after the mark
// from output the person already saw, even while a turn is still running and
// has no turn end yet. With no seen store the key is absent.
func TestNavigationRowsCarrySeenThrough(t *testing.T) {
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	epoch := now.Add(-time.Hour)
	mark := now.Add(-10 * time.Minute)
	turnEnds := map[string]time.Time{"01MARKED": mark, "01UNMARKED": {}, "01OLDMARK": mark}
	seen := hubcore.SessionSeenSnapshot{Epoch: epoch, Records: map[hubcore.ArchiveKey]hubcore.SessionSeenRecord{
		hubcore.SessionPinKey("", "01MARKED"):  {SeenThrough: mark},
		hubcore.SessionPinKey("", "01OLDMARK"): {SeenThrough: epoch.Add(-time.Minute)},
	}}
	rows := seenLiveRows(t, now, turnEnds, seen)
	for id, want := range map[string]time.Time{"01MARKED": mark, "01UNMARKED": epoch, "01OLDMARK": epoch} {
		raw, present := navigationSummaryJSONFields(t, rows[id])["seen_through"]
		if !present {
			t.Fatalf("%s: no seen_through", id)
		}
		if quoted := `"` + want.Format(time.RFC3339Nano) + `"`; string(raw) != quoted {
			t.Errorf("%s: seen_through = %s, want %s", id, raw, quoted)
		}
	}

	notLive, ok := seenRows(t, now, map[string]time.Time{"01NOTLIVE": {}}, seen, false)["01NOTLIVE"]
	if !ok {
		t.Fatal("no row for the session that isn't live")
	}
	if _, present := navigationSummaryJSONFields(t, notLive)["seen_through"]; present {
		t.Error("seen_through present on a row that isn't live")
	}

	for id, row := range seenLiveRows(t, now, turnEnds, hubcore.SessionSeenSnapshot{}) {
		if _, present := navigationSummaryJSONFields(t, row)["seen_through"]; present {
			t.Errorf("%s: seen_through present with no seen store", id)
		}
	}
}

func TestNavigationHistoryExactTupleMissesWrongETag(t *testing.T) {
	history := newNavigationHistory(4, 1<<20)
	view := navigationResourceKey{Kind: navigationResourceLive, Limit: 50}
	snapshot, err := normalizeNavigationResource(view, hubapi.NavigationSectionResource{GenerationID: "g", Revision: 1, Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{navigationSchemaSession("local:s1", "s1")}})
	if err != nil {
		t.Fatal(err)
	}
	base := testNavigationVersion(1)
	if err := history.Remember(view, base, &snapshot); err != nil {
		t.Fatal(err)
	}
	if _, ok := history.Lookup(view, appwire.NavigationReadBase{GenerationID: "g", Revision: 1, ETag: "wrong"}); ok {
		t.Fatal("wrong etag matched")
	}
	if _, ok := history.Lookup(view, base); !ok {
		t.Fatal("exact tuple missed")
	}
}

func TestNavigationHistoryKeysByCompleteViewWithoutVersion(t *testing.T) {
	history := newNavigationHistory(4, 1<<20)
	versioned := navigationResourceKey{
		Kind:       navigationResourceProjectPage,
		ProjectKey: "project",
		Tier:       "current",
		Offset:     2,
		Limit:      2,
		Generation: "generation-a",
		Revision:   9,
	}
	snapshot, err := normalizeNavigationResource(versioned, hubapi.NavigationProjectPage{GenerationID: "generation-a", Revision: 9, Key: "project", Tier: "current", Offset: 2, Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{navigationSchemaSession("local:s1", "s1")}})
	if err != nil {
		t.Fatal(err)
	}
	base := appwire.NavigationReadBase{GenerationID: "generation-a", Revision: 9, ETag: "tag-9"}
	if err := history.Remember(versioned, base, &snapshot); err != nil {
		t.Fatal(err)
	}
	if _, ok := history.Lookup(versioned.View(), base); !ok {
		t.Fatal("version fields changed complete-view history identity")
	}
	otherPage := versioned.View()
	otherPage.Offset++
	if _, ok := history.Lookup(otherPage, base); ok {
		t.Fatal("different page selector matched retained complete view")
	}
}

func TestNavigationHistoryRejectsNilSnapshot(t *testing.T) {
	history := newNavigationHistory(4, 1<<20)
	view := navigationResourceKey{Kind: navigationResourceLive, Limit: 50}
	base := testNavigationVersion(1)
	if err := history.Remember(view, base, nil); err == nil {
		t.Fatal("nil snapshot was accepted")
	}
}

func TestNavigationHistoryEvictsOldestGlobally(t *testing.T) {
	history := newNavigationHistory(2, 1<<20)
	view := navigationResourceKey{Kind: navigationResourceLive, Limit: 50}
	for revision := uint64(1); revision <= 3; revision++ {
		object := hubapi.NavigationSectionResource{
			GenerationID: "g",
			Revision:     revision,
			Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{
				navigationSchemaSession(fmt.Sprintf("local:s%d", revision), fmt.Sprintf("s%d", revision)),
			},
		}
		snapshot, err := normalizeNavigationResource(view, object)
		if err != nil {
			t.Fatal(err)
		}
		version := testNavigationVersion(revision)
		if err := history.Remember(view, version, &snapshot); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := history.Lookup(view, testNavigationVersion(1)); ok {
		t.Fatal("oldest version remained retained")
	}
}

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
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, map[hubcore.ArchiveKey]bool{}, snapshot.sessionProjects())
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

// The hub cannot know that a session ended because its source is offline, so
// its cached row stays in the live input set, marked. A row of a source that
// was removed is in metas only.
func TestNavigationSnapshotOfflineSourceRowsStayLive(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	cached := remoteThreadSnapshotForTest([]appwire.Thread{
		{ID: "offline-thread", Source: "remote-offline", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
		{ID: "online-thread", Source: "remote-online", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
		{ID: "removed-thread", Source: "remote-removed", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}, true)
	removed := cached.Sources["remote-removed"]
	removed.Tombstoned = true
	cached.Sources["remote-removed"] = removed
	cache.Store(cached, nil)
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
	if !metaIDs["remote-removed:removed-thread"] {
		t.Fatalf("removed row missing from metas: %#v", snapshot.metas)
	}
	offline := make(map[string]bool, len(snapshot.live))
	for _, entry := range snapshot.live {
		offline[entry.ThreadID] = entry.HostOffline
	}
	if want := map[string]bool{"offline-thread": true, "online-thread": false}; !maps.Equal(offline, want) {
		t.Fatalf("live rows and whether their source is offline = %v, want %v", offline, want)
	}
}

// A padded source id must resolve to the registered host instead of missing the
// registry and fail-opening an offline source's rows as online. Source and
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
// an offline source must not appear online just because its Source carries
// surrounding whitespace.
func TestNavigationSnapshotPaddedOfflineSourceRowIsMarked(t *testing.T) {
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest([]appwire.Thread{
		{ID: "padded-thread", Source: " remote-offline ", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}, true), nil)
	registry := appsource.NewRegistry()
	registry.Add(&offlineStubSource{scriptedAppSource: &scriptedAppSource{id: "remote-offline"}, online: false})
	web := NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", RemoteThreadCache: cache})
	web.sources = registry

	snapshot := web.navigationSnapshotInputs(t.Context())
	if len(snapshot.live) != 1 || snapshot.live[0].ThreadID != "padded-thread" || !snapshot.live[0].HostOffline {
		t.Fatalf("live = %#v, want the padded row alone, marked offline", snapshot.live)
	}
}
