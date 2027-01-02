package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

// The whole server journey for #4199: a live session the rail files as
// archived, pinned, reaches the Board's pin section as a live row that says it
// is archived. Without that flag the Board keeps its unread dot until the
// session stops running.
func TestPinnedArchivedLiveSessionReachesTheBoardAsArchived(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	metas := []schema.SessionMeta{{ID: "pinned", Name: "Pinned", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}}}
	live := []hubcore.LiveEntry{{SessionID: "pinned", Status: "active", Entry: rendezvous.Entry{SessionID: "pinned", StartedAt: now}}}
	decisions := map[hubcore.ArchiveKey]bool{{Kind: "session", ID: "pinned"}: true}
	tree := hubcore.BuildTreeAt(metas, live, decisions, now, map[string]identifier.Project{"/w": {ID: "p"}})
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Revision:     1,
		Tree:         tree,
		Live:         map[string]bool{"pinned": true},
		PinSections:  []hubcore.PinSection{{ID: "pins", Name: "Pins"}},
		PinAssignments: map[hubcore.ArchiveKey]hubcore.SessionPin{
			hubcore.SessionPinKey("", "pinned"): {SessionID: "pinned", SectionID: "pins"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	page, ok := projection.PinSectionPage("pins", 0, 50)
	if !ok {
		t.Fatal(`pin section "pins" is missing`)
	}
	if len(page.Sessions) != 1 {
		t.Fatalf("pin section served %d rows, want 1", len(page.Sessions))
	}
	row := page.Sessions[0]
	if !row.Live {
		t.Error("a still-running pinned archived session's row is not live")
	}
	if !row.Archived {
		t.Error("a still-running pinned archived session's row is not marked archived")
	}
}

// A pinned, archived, still-running session's pin-section row carries the
// archived flag (#4199): the Board reads it to suppress the row's unread dot,
// which no other navigation resource serves for an archived row.
func TestPinSectionRowCarriesTheArchivedFlag(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	archived := hubcore.TreeNode{ID: "pinned", Title: "Pinned", Kind: "session", State: "active", Archived: true, UpdatedAt: at}
	unarchived := hubcore.TreeNode{ID: "pinned-live", Title: "Live", Kind: "session", State: "active", UpdatedAt: at}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Revision:     1,
		Tree: hubcore.Tree{
			Projects: []hubcore.TreeProject{{Key: "p", Name: "p", Current: []hubcore.TreeNode{archived, unarchived}}},
		},
		Live:        map[string]bool{"pinned": true, "pinned-live": true},
		PinSections: []hubcore.PinSection{{ID: "pins", Name: "Pins"}},
		PinAssignments: map[hubcore.ArchiveKey]hubcore.SessionPin{
			hubcore.SessionPinKey("", "pinned"):      {SessionID: "pinned", SectionID: "pins"},
			hubcore.SessionPinKey("", "pinned-live"): {SessionID: "pinned-live", SectionID: "pins"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	page, ok := projection.PinSectionPage("pins", 0, 50)
	if !ok {
		t.Fatal(`pin section "pins" is missing`)
	}
	if len(page.Sessions) != 2 {
		t.Fatalf("pin section served %d rows, want 2", len(page.Sessions))
	}
	flag := map[string]bool{}
	for _, row := range page.Sessions {
		flag[row.SessionID] = row.Archived
	}
	if !flag["pinned"] {
		t.Error("a pinned archived session's row reads Archived false")
	}
	if flag["pinned-live"] {
		t.Error("a pinned unarchived session's row reads Archived true")
	}
}

// A session's immutable Manager role rides its navigation row: a live session
// takes it from its daemon's probe, an ended or resumed one from its saved
// meta, and an ordinary session omits it. The cleared row models the meta a
// Clear leaves behind, which still carries the bit; a fork starts with its own
// false bit.
func TestNavigationProjectionCarriesManagerRole(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	metas := []schema.SessionMeta{
		{ID: "live-manager", Name: "Live Manager", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}},
		{ID: "resumed-manager", Name: "Resumed Manager", Manager: true, ProjectManager: true, CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}},
		{ID: "cleared-manager", Name: "Cleared Manager", Manager: true, CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}},
		{ID: "ordinary", Name: "Ordinary", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}},
		{ID: "fork", Name: "Fork", ParentSessionID: "cleared-manager", CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}},
	}
	live := []hubcore.LiveEntry{
		{SessionID: "live-manager", Entry: rendezvous.Entry{SessionID: "live-manager", StartedAt: now}},
		// Registered before its first probe: the rendezvous entry carries no
		// answer yet, so the saved meta keeps the resumed Manager marked.
		{SessionID: "resumed-manager", Status: "idle", Entry: rendezvous.Entry{SessionID: "resumed-manager", StartedAt: now}},
		{SessionID: "ordinary", Status: "idle", Entry: rendezvous.Entry{SessionID: "ordinary", StartedAt: now}},
	}
	live[0] = hubcore.LiveEntryThreadFacts(live[0], hubcore.ProbeResultFromThread(appwire.Thread{
		Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle}, Evener: appwire.EvenerThread{Manager: true, ProjectManager: true},
	}))
	tree := hubcore.BuildTreeAt(metas, live, nil, now, map[string]identifier.Project{"/w": {ID: "project", CanonicalPath: "/w"}})
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Revision:     1,
		Tree:         tree,
		LiveEntries:  live,
		Live:         map[string]bool{"live-manager": true, "resumed-manager": true, "ordinary": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		ref     string
		manager bool
		project bool
	}{
		{"local:live-manager", true, true},
		{"local:resumed-manager", true, true},
		{"local:cleared-manager", true, false},
		{"local:ordinary", false, false},
		{"local:fork", false, false},
	} {
		location, ok := projection.Location(testCase.ref)
		if !ok || location.Session == nil {
			t.Fatalf("%s: location missing", testCase.ref)
		}
		if location.Session.Manager != testCase.manager {
			t.Errorf("%s: manager = %t, want %t", testCase.ref, location.Session.Manager, testCase.manager)
		}
		if location.Session.ProjectManager != testCase.project {
			t.Errorf("%s: project scope = %t, want %t", testCase.ref, location.Session.ProjectManager, testCase.project)
		}
		raw, err := json.Marshal(location.Session)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(raw), `"manager":`); got != testCase.manager {
			t.Errorf("%s: wire manager present = %t, want %t: %s", testCase.ref, got, testCase.manager, raw)
		}
	}
}

// TestNavigationProjectionIgnoresLegacyTestOrigin proves the retired launch
// marker no longer moves a project out of its archive-status catalog: sessions
// whose saved metadata still says origin "test" group by archive status alone.
// The wire test_runs catalog stays present and empty for older clients.
func TestNavigationProjectionIgnoresLegacyTestOrigin(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	root := t.TempDir()
	activeDir, archivedDir := filepath.Join(root, "active"), filepath.Join(root, "archived")
	for _, dir := range []string{activeDir, archivedDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	meta := func(id, dir string, updated time.Time) schema.SessionMeta {
		return schema.SessionMeta{
			ID:        id,
			Name:      id,
			Origin:    "test",
			CreatedAt: updated,
			UpdatedAt: updated,
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: dir},
		}
	}
	tree := buildTreeAtResolved([]schema.SessionMeta{
		meta("01ARZ3NDEKTSV4RRFFQ69G5FAV", activeDir, now.Add(-time.Hour)),
		meta("01ARZ3NDEKTSV4RRFFQ69G5FAW", archivedDir, now.Add(-30*24*time.Hour)),
	}, nil, map[hubcore.ArchiveKey]bool{}, now)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Revision:     1,
		Tree:         tree,
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest := projection.Manifest()
	if got := manifest.Catalogs.TestRuns.Count; got != 0 {
		t.Errorf("test_runs catalog count = %d, want the retired catalog empty", got)
	}
	if got := manifest.Catalogs.Projects.Count; got != 1 {
		t.Errorf("projects catalog count = %d, want the active all-test project", got)
	}
	if got := manifest.Catalogs.ArchivedProjects.Count; got != 1 {
		t.Errorf("archived_projects catalog count = %d, want the archived all-test project", got)
	}
	for _, testCase := range []struct {
		id      string
		catalog navigationResourceKind
	}{
		{"01ARZ3NDEKTSV4RRFFQ69G5FAV", navigationResourceProjects},
		{"01ARZ3NDEKTSV4RRFFQ69G5FAW", navigationResourceArchivedProjects},
	} {
		location, ok := projection.Location("local:" + testCase.id)
		if !ok || location.Session == nil {
			t.Fatalf("%s: location missing", testCase.id)
		}
		if got := navigationResourceKind(location.Catalog); got != testCase.catalog {
			t.Errorf("%s: location catalog = %q, want %q from archive status alone", testCase.id, got, testCase.catalog)
		}
	}
	page, err := projection.CatalogPage(navigationResourceTestRuns, 0, maxNavigationCatalogRows)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Projects) != 0 || page.Remaining != 0 {
		t.Fatalf("test_runs page = %d projects, %d remaining; want an empty page", len(page.Projects), page.Remaining)
	}
}

func TestNavigationSectionFlattensDeepTrees(t *testing.T) {
	// A 40-deep subagent chain no longer costs the list anything: the row is
	// flat, and the tree arrives through the per-session location instead.
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Revision:     7,
		Tree:         hubcore.Tree{Live: []hubcore.TreeNode{deepNavigationNode(40)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	section := projection.LivePage(0, 50)
	if section.Truncated {
		t.Fatal("a deep tree is one flat row; nothing truncates")
	}
	if got, want := len(section.Sessions), 1; got != want {
		t.Fatalf("rows=%d, want %d", got, want)
	}
	if got := len(section.Sessions[0].Children); got != 0 {
		t.Fatalf("list row carries %d children, want none", got)
	}

}

func TestNavigationProjectPagePreservesOrderAndUint32Offset(t *testing.T) {
	rows := make([]hubcore.TreeNode, 51)
	for i := range rows {
		rows[i] = hubcore.TreeNode{ID: fmt.Sprintf("session-%03d", i), Title: fmt.Sprintf("row %03d", i), Kind: "session", State: "idle", UpdatedAt: time.Unix(int64(i), 0).UTC()}
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation", Revision: 3,
		Tree: hubcore.Tree{Projects: []hubcore.TreeProject{{Key: "project", Name: "project", Current: rows}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := projection.ProjectPage("", "project", "current", 50, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(page.Sessions), 1; got != want {
		t.Fatalf("rows=%d, want %d", got, want)
	}
	if got, want := page.Sessions[0].SessionID, "session-050"; got != want {
		t.Fatalf("session=%q, want %q", got, want)
	}
	empty, err := projection.ProjectPage("", "project", "current", ^uint32(0), 50, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Sessions) != 0 || empty.Remaining != 0 {
		t.Fatalf("large offset returned %#v", empty)
	}
}

func TestNavigationManifestCountsProjectsAndLocationHasSummary(t *testing.T) {
	project := hubcore.TreeProject{Key: "project", Name: "project", Current: []hubcore.TreeNode{{ID: "session-parent", Title: "parent", Kind: "session", State: "idle", Children: []hubcore.TreeNode{{ID: "session-child", Title: "child", Kind: "subagent", State: "ended"}}}}}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Revision: 2, Tree: hubcore.Tree{Projects: []hubcore.TreeProject{project}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := projection.Manifest().Catalogs.Projects.Count; got != 1 {
		t.Fatalf("project count=%d", got)
	}
	location, ok := projection.Location("local:session-child")
	if !ok || location.Session == nil || location.TopLevel || location.TopLevelRef != "local:session-parent" || location.ProjectKey != "project" {
		t.Fatalf("location=%#v, found=%v", location, ok)
	}
}

// The flat-lists contract: rows in the section, pin, and project lists carry
// no children. Deep links resolve each selected session independently.
func TestNavigationListsCarryNoChildren(t *testing.T) {
	parent := hubcore.TreeNode{ID: "session-parent", Title: "parent", Kind: "session", State: "idle", Children: []hubcore.TreeNode{
		{ID: "session-sub", Title: "sub", Kind: "subagent", State: "active"},
		{ID: "session-original", Title: "original", Kind: "fork", State: "ended"},
	}}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation", Revision: 2,
		Tree: hubcore.Tree{Live: []hubcore.TreeNode{parent}},
	})
	if err != nil {
		t.Fatal(err)
	}
	section := projection.LivePage(0, 50)
	if got, want := len(section.Sessions), 1; got != want {
		t.Fatalf("rows=%d, want %d", got, want)
	}
	if got := len(section.Sessions[0].Children); got != 0 {
		t.Fatalf("list row carries %d children, want none", got)
	}
}

func TestValidNavigationTimestampMatchesCodecFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "navigation", "timestamps.json"))
	if err != nil {
		t.Fatalf("read codec fixture: %v", err)
	}
	var fixtures []struct {
		Value string `json:"value"`
		Valid bool   `json:"valid"`
	}
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatalf("decode codec fixture: %v", err)
	}
	if len(fixtures) == 0 {
		t.Fatal("codec fixture is empty")
	}
	for _, fixture := range fixtures {
		if got := validNavigationTimestamp(fixture.Value); got != fixture.Valid {
			t.Errorf("validNavigationTimestamp(%q) = %v, want the codec's %v", fixture.Value, got, fixture.Valid)
		}
	}
}

func TestNavigationSessionProjectMatchesCodecIdentityBytes(t *testing.T) {
	// 300 four-byte runes = 1200 bytes: past the 1024-byte identity cap while
	// still only ~300 runes, so the rune bound alone left it over budget.
	overLong := strings.Repeat("😀", 300)
	if len(overLong) <= maxNavigationIdentityBytes {
		t.Fatalf("fixture project = %d bytes, want it over the %d-byte identity cap", len(overLong), maxNavigationIdentityBytes)
	}
	project := hubcore.TreeProject{
		Key:  "project",
		Name: "project",
		Current: []hubcore.TreeNode{{
			ID: "session-a", Title: "a", Project: overLong, Kind: "session", State: "idle",
		}},
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Projects: []hubcore.TreeProject{project}}})
	if err != nil {
		t.Fatal(err)
	}
	resource, ok := projection.Project("", "project", "")
	if !ok {
		t.Fatal("project missing")
	}
	if len(resource.Current.Sessions) != 1 {
		t.Fatalf("sessions = %+v, want one session", resource.Current.Sessions)
	}
	summary := resource.Current.Sessions[0]
	if summary.Project == overLong {
		t.Fatalf("projected project = %d bytes, want it cut to the %d-byte identity cap", len(summary.Project), maxNavigationIdentityBytes)
	}
	if summary.Project == "" || len(summary.Project) > maxNavigationIdentityBytes {
		t.Fatalf("projected project = %q (%d bytes), want a non-empty value within %d bytes", summary.Project, len(summary.Project), maxNavigationIdentityBytes)
	}
	if !navigationSessionValueValid(summary) {
		t.Fatalf("projected summary rejected by the hub schema: %+v", summary)
	}
}

// A deep link requires a session summary, even when its envelope fits the cap.
func TestValidateNavigationPageProgressRejectsSessionlessLocation(t *testing.T) {
	if err := validateNavigationPageProgress(navigationResourceLocation, hubapi.NavigationSessionLocation{}); err == nil {
		t.Fatal("session-less location passed validation: the deep link would render nothing")
	}
	location := hubapi.NavigationSessionLocation{
		Session: &hubapi.NavigationSessionSummary{Ref: "local:root", SessionID: "root", State: "idle", Kind: "session"},
	}
	if err := validateNavigationPageProgress(navigationResourceLocation, location); err != nil {
		t.Fatalf("location carrying its session rejected: %v", err)
	}
}

func TestNavigationProjectionRejectsMalformedIdentity(t *testing.T) {
	_, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Live: []hubcore.TreeNode{{ID: "bad ref", Title: "bad", Kind: "session", State: "idle"}}}})
	if err == nil {
		t.Fatal("malformed identity accepted")
	}
}

func TestNavigationProjectionUsesStableTreeNodeRef(t *testing.T) {
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Tree: hubcore.Tree{Live: []hubcore.TreeNode{{
			ID: "new-instance", Ref: "local:old-instance", Title: "session", Kind: "session", State: "idle",
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	page := projection.LivePage(0, 50)
	if len(page.Sessions) != 1 || page.Sessions[0].Ref != "local:old-instance" {
		t.Fatalf("live page = %#v, want stable ref", page.Sessions)
	}
	location, ok := projection.Location("local:old-instance")
	if !ok || location.Session == nil || location.Session.Ref != "local:old-instance" {
		t.Fatalf("location = %#v, found=%v, want stable ref", location, ok)
	}
}

func TestNavigationBoundsLimitRowsCatalogAndStrings(t *testing.T) {
	live := make([]hubcore.TreeNode, 51)
	projects := make([]hubcore.TreeProject, 101)
	for i := range live {
		live[i] = hubcore.TreeNode{ID: fmt.Sprintf("session-%03d", i), Title: strings.Repeat("a", maxNavigationTitleRunes), Kind: "session", State: "idle"}
	}
	for i := range projects {
		projects[i] = hubcore.TreeProject{Key: fmt.Sprintf("project-%03d", i), Name: strings.Repeat("b", maxNavigationLabelRunes)}
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Live: live, Projects: projects}})
	if err != nil {
		t.Fatal(err)
	}
	section := projection.LivePage(0, 50)
	if got, want := len(section.Sessions), maxNavigationSectionRows; got != want || section.Remaining != 1 {
		t.Fatalf("section rows=%d remaining=%d, want %d and 1", got, section.Remaining, want)
	}
	if got := len(section.Sessions[0].Title); got != maxNavigationTitleRunes {
		t.Fatalf("title bytes=%d, want %d", got, maxNavigationTitleRunes)
	}
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(catalog.Projects), maxNavigationCatalogRows; got != want || catalog.Remaining != 1 {
		t.Fatalf("catalog rows=%d remaining=%d, want %d and 1", got, catalog.Remaining, want)
	}
}

func TestNavigationProjectionSanitizesOversizedUnicodeStrings(t *testing.T) {
	title := strings.Repeat("界", maxNavigationTitleRunes+10) + string([]byte{0xff})
	label := strings.Repeat("界", maxNavigationLabelRunes+10) + string([]byte{0xfe})
	workingDir := strings.Repeat("界", maxNavigationWorkingDirBytes)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Sources:      []hubapi.Source{{ID: "source", Label: label, Kind: "appwire"}},
		Tree: hubcore.Tree{
			Live:     []hubcore.TreeNode{{ID: "session", Title: title, Project: label, Branch: label, Kind: "session", State: "idle"}},
			Projects: []hubcore.TreeProject{{Key: "project", Name: label, WorkingDir: workingDir}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	row := projection.LivePage(0, 1).Sessions[0]
	if got := len([]rune(row.Title)); got != maxNavigationTitleRunes {
		t.Fatalf("title runes=%d, want %d", got, maxNavigationTitleRunes)
	}
	if !utf8.ValidString(row.Title) || !utf8.ValidString(row.Project) || !utf8.ValidString(row.Branch) {
		t.Fatalf("row strings are not valid UTF-8: %#v", row)
	}
	// Branch is a rendered label (the codec's boundedString(512) and the schema's
	// rune count both bound it in runes). Project is an identity on the wire: the
	// codec's identity(value.project, true) and navigationSessionValueValid both
	// bound it in BYTES, so it is length-checked as bytes here.
	if len([]rune(row.Branch)) != maxNavigationLabelRunes || len(row.Project) > maxNavigationIdentityBytes {
		t.Fatalf("row strings were not sanitized: %#v", row)
	}
	source := projection.Manifest().Sources[0]
	if !utf8.ValidString(source.Label) || len([]rune(source.Label)) != maxNavigationLabelRunes {
		t.Fatalf("source label was not sanitized: %q", source.Label)
	}
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 1)
	if err != nil || len(catalog.Projects) != 1 || !utf8.ValidString(catalog.Projects[0].WorkingDir) || len(catalog.Projects[0].WorkingDir) > maxNavigationWorkingDirBytes {
		t.Fatalf("working directory was not sanitized: %#v, %v", catalog, err)
	}
}

func TestNavigationProjectionPinsDecorationsAndOrder(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	rows := []hubcore.TreeNode{
		{ID: "session-z", Title: "z", Kind: "session", State: "idle", UpdatedAt: now},
		{ID: "session-a", Title: "a", Kind: "session", State: "idle", UpdatedAt: now},
		{ID: "session-ended", Title: "ended", Kind: "session", State: "ended", UpdatedAt: now},
		{ID: "session-dangling", Title: "dangling", Kind: "session", State: "idle", UpdatedAt: now},
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Tree:         hubcore.Tree{Live: rows, Projects: []hubcore.TreeProject{{Key: "project", Name: "project", Current: rows}}},
		Live:         map[string]bool{"session-ended": true},
		SessionFavorite: map[string]bool{
			"session-a":        true,
			"session-dangling": true,
		},
		PinSections: []hubcore.PinSection{{ID: "pin", Name: "Pinned", MemberCount: 3}, {ID: "empty", Name: "Empty", MemberCount: 0}},
		PinAssignments: map[hubcore.ArchiveKey]hubcore.SessionPin{
			hubcore.SessionPinKey("", "session-a"):        {SectionID: "pin"},
			hubcore.SessionPinKey("", "session-z"):        {SectionID: "pin"},
			hubcore.SessionPinKey("", "session-dangling"): {SectionID: "missing"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pins, ok := projection.PinSectionPage("pin", 0, 50)
	if !ok || len(pins.Sessions) != 2 || pins.Sessions[0].Ref != "local:session-a" || pins.Sessions[1].Ref != "local:session-z" {
		t.Fatalf("pin order=%+v, found=%v", pins.Sessions, ok)
	}
	empty, ok := projection.PinSectionPage("empty", 0, 50)
	if !ok || len(empty.Sessions) != 0 {
		t.Fatalf("empty pin section=%+v, found=%v", empty.Sessions, ok)
	}
	catalog := projection.PinCatalogPage(0, 50)
	if len(catalog.PinSections) != 2 || catalog.PinSections[0].ID != "empty" || catalog.PinSections[0].Count != 0 || catalog.PinSections[1].ID != "pin" || catalog.PinSections[1].Count != 3 {
		t.Fatalf("pin catalog=%+v, want every durable section and durable counts", catalog.PinSections)
	}
	if projection.Manifest().Sections.PinSections.Count != 2 {
		t.Fatalf("manifest pin count=%d, want 2 durable sections", projection.Manifest().Sections.PinSections.Count)
	}
	if pins.Sessions[0].Favorite {
		t.Fatal("named pin must clear legacy favorite")
	}
	live := projection.LivePage(0, 50)
	if live.Sessions[2].Live {
		t.Fatal("ended roster row must not be actionable live")
	}
	location, ok := projection.Location("local:session-dangling")
	if !ok || location.PinSectionID != "" || location.Session == nil || !location.Session.Favorite {
		t.Fatalf("dangling assignment leaked into location: %#v", location)
	}
}

func TestNavigationProjectionRetainsIndependentInputsAndReturnsCopies(t *testing.T) {
	tree := hubcore.Tree{Live: []hubcore.TreeNode{{ID: "session", Title: "before", Kind: "session", State: "idle", Children: []hubcore.TreeNode{{ID: "child", Title: "child", Kind: "subagent", State: "ended"}}}}}
	inputs := navigationBuildInputs{GenerationID: "generation", Sources: []hubapi.Source{{ID: "source", Label: "before", Kind: "remote"}}, Tree: tree}
	projection, err := buildNavigationProjection(t.Context(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	inputs.Sources[0].Label = "after"
	tree.Live[0].Title = "after"
	tree.Live[0].Children[0].Title = "after child"
	if got := projection.Manifest().Sources[0].Label; got != "before" {
		t.Fatalf("source aliased input: %q", got)
	}
	if got := projection.LivePage(0, 50).Sessions[0].Title; got != "before" {
		t.Fatalf("tree aliased input: %q", got)
	}
	location, ok := projection.Location("local:session")
	if !ok || location.Session == nil {
		t.Fatal("missing location")
	}
	location.Session.Title = "mutated"
	again, _ := projection.Location("local:session")
	if again.Session.Title != "before" {
		t.Fatalf("location return aliased cache: %q", again.Session.Title)
	}
}

func TestNavigationProjectionEnforcesExactEncodedCeilings(t *testing.T) {
	roots := make([]hubcore.TreeNode, 40)
	for root := range roots {
		children := make([]hubcore.TreeNode, 50)
		for child := range children {
			children[child] = hubcore.TreeNode{ID: fmt.Sprintf("session-%03d-%03d", root, child), Title: strings.Repeat("t", maxNavigationTitleRunes), Project: strings.Repeat("p", maxNavigationLabelRunes), Branch: strings.Repeat("b", maxNavigationLabelRunes), Kind: "subagent", State: "idle"}
		}
		roots[root] = hubcore.TreeNode{ID: fmt.Sprintf("session-root-%03d", root), Title: strings.Repeat("t", maxNavigationTitleRunes), Project: strings.Repeat("p", maxNavigationLabelRunes), Branch: strings.Repeat("b", maxNavigationLabelRunes), Kind: "session", State: "idle", Children: children}
	}
	projects := make([]hubcore.TreeProject, 100)
	for index := range projects {
		projects[index] = hubcore.TreeProject{Key: strings.Repeat(fmt.Sprintf("%03d", index), 342)[:maxNavigationIdentityBytes], Name: strings.Repeat("n", maxNavigationLabelRunes), WorkingDir: strings.Repeat("/", maxNavigationWorkingDirBytes)}
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Live: roots, Projects: projects}})
	if err != nil {
		t.Fatal(err)
	}
	section := projection.LivePage(0, 50)
	encoded, _ := json.Marshal(section)
	// List rows are flat now: the page holds every root untruncated under the
	// byte ceiling, and the fixture's children never ride the list.
	if len(encoded) > maxNavigationResponseBytes || section.Truncated {
		t.Fatalf("section bytes=%d truncated=%v, want the flat page complete under %d bytes", len(encoded), section.Truncated, maxNavigationResponseBytes)
	}
	if len(section.Sessions) != len(roots) {
		t.Fatalf("flat page rows=%d, want all %d roots", len(section.Sessions), len(roots))
	}
	for index, row := range section.Sessions {
		if len(row.Children) != 0 {
			t.Fatalf("row %d carries %d children, want a flat list row", index, len(row.Children))
		}
	}
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ = json.Marshal(catalog)
	if len(encoded) > maxNavigationCatalogBytes || catalog.Remaining == 0 {
		t.Fatalf("catalog bytes=%d remaining=%d", len(encoded), catalog.Remaining)
	}
	first, fingerprint, err := projection.Resource(navigationResourceKey{Kind: navigationResourceLive, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	second, nextFingerprint, err := projection.Resource(navigationResourceKey{Kind: navigationResourceLive, Limit: 50})
	if err != nil || fingerprint != nextFingerprint {
		t.Fatalf("fingerprints differ: %x %x (%v)", fingerprint, nextFingerprint, err)
	}
	if len(first.(hubapi.NavigationSectionResource).Sessions) != len(second.(hubapi.NavigationSectionResource).Sessions) {
		t.Fatal("resource output changed without input change")
	}
}

func TestNavigationByteTruncatedCatalogContinuationIsContiguous(t *testing.T) {
	projects := make([]hubcore.TreeProject, 100)
	for index := range projects {
		projects[index] = hubcore.TreeProject{
			Key:        fmt.Sprintf("project-%03d-%s", index, strings.Repeat("k", maxNavigationIdentityBytes-16)),
			Name:       strings.Repeat("n", maxNavigationLabelRunes),
			WorkingDir: strings.Repeat("/", maxNavigationWorkingDirBytes),
		}
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Tree:         hubcore.Tree{Projects: projects},
	})
	if err != nil {
		t.Fatal(err)
	}

	const offset, limit = uint32(0), uint32(100)
	first, err := projection.CatalogPage(navigationResourceProjects, offset, int(limit))
	if err != nil {
		t.Fatal(err)
	}
	firstRows := first.Projects
	if got := len(firstRows); got == 0 || got >= int(limit) {
		t.Fatalf("fixture did not force byte truncation: got %d of %d", got, limit)
	}
	nextOffset := offset + uint32(len(firstRows))
	second, err := projection.CatalogPage(navigationResourceProjects, nextOffset, int(limit))
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Projects) == 0 {
		t.Fatal("second byte-truncated catalog page did not advance")
	}

	// The authoritative project order is the independent unbounded reference.
	// Its same-length prefix must match page 1 + page 2 with no duplicate or gap.
	got := append(append(hubapi.NavigationArray[hubapi.NavigationProjectSummary](nil), firstRows...), second.Projects...)
	for index, row := range got {
		want := projects[int(offset)+index].Key
		if row.Key != want {
			t.Fatalf("row %d key=%q, want contiguous reference key %q", index, row.Key, want)
		}
	}
}

func TestNavigationCompactProjectPageContinuationIsContiguous(t *testing.T) {
	// Compact flat rows page by requested offsets without skipping identities.
	rows := navigationMaxFieldSectionNodes(time.Unix(1_700_000_000, 0).UTC())
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Tree: hubcore.Tree{Projects: []hubcore.TreeProject{{
			Key:     "project",
			Name:    "project",
			Current: rows,
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	const offset, limit = uint32(0), uint32(20)
	first, err := projection.ProjectPage("", "project", "current", offset, int(limit), "")
	if err != nil {
		t.Fatal(err)
	}
	firstRows := first.Sessions
	if got := len(firstRows); got != int(limit) {
		t.Fatalf("compact page did not retain its bounded rows: got %d of %d", got, limit)
	}
	nextOffset := offset + uint32(len(firstRows))
	second, err := projection.ProjectPage("", "project", "current", nextOffset, int(limit), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Sessions) == 0 {
		t.Fatal("second byte-truncated project page did not advance")
	}

	// The authoritative tier order is the independent unbounded reference. Its
	// same-length prefix must match page 1 + page 2 with no duplicate or gap.
	got := append(append(hubapi.NavigationArray[hubapi.NavigationSessionSummary](nil), firstRows...), second.Sessions...)
	for index, row := range got {
		want := "local:" + rows[int(offset)+index].ID
		if row.Ref != want {
			t.Fatalf("row %d ref=%q, want contiguous reference ref %q", index, row.Ref, want)
		}
	}
}

func TestNavigationProjectionValidatesIdentitiesAndTruncatesWorkingDir(t *testing.T) {
	badUTF8 := string([]byte{0xff})
	if _, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: badUTF8}); err == nil {
		t.Fatal("invalid UTF-8 generation accepted")
	}
	if _, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Sources: []hubapi.Source{{ID: "source", Label: "label", Kind: badUTF8}}}); err == nil {
		t.Fatal("invalid UTF-8 source kind accepted")
	}
	if _, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: strings.Repeat("g", maxNavigationIdentityBytes+1)}); err == nil {
		t.Fatal("overlength generation accepted")
	}
	// An over-limit working dir is sanitized at the wire boundary.
	oversizedDir := strings.Repeat("界", maxNavigationWorkingDirBytes)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Projects: []hubcore.TreeProject{{Key: "project", Name: "project", WorkingDir: oversizedDir}}}})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := projection.CatalogPage(navigationResourceProjects, 0, 1)
	if err != nil || len(catalog.Projects) != 1 || len(catalog.Projects[0].WorkingDir) > maxNavigationWorkingDirBytes {
		t.Fatalf("over-limit working directory was not sanitized: %#v, %v", catalog, err)
	}
	// A within-limit working dir passes validation and is safely bounded in the catalog.
	workingDir := strings.Repeat("/", maxNavigationWorkingDirBytes)
	projection, err = buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Projects: []hubcore.TreeProject{{Key: "project", Name: "project", WorkingDir: workingDir}}}})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err = projection.CatalogPage(navigationResourceProjects, 0, 1)
	if err != nil || len(catalog.Projects) != 1 || len(catalog.Projects[0].WorkingDir) > maxNavigationWorkingDirBytes {
		t.Fatalf("working dir was not safely truncated: %#v, %v", catalog, err)
	}
}

func TestNavigationProjectionPreservesRowFieldsAndCapsTheLocationTree(t *testing.T) {
	children := make([]hubcore.TreeNode, maxNavigationChildren+1)
	for index := range children {
		children[index] = hubcore.TreeNode{ID: fmt.Sprintf("session-child-%03d", index), Title: "child", Kind: "fork", State: "ended"}
	}
	updated := time.Unix(123, 0).UTC()
	root := hubcore.TreeNode{ID: "session-root", Title: "title", Project: "project", Branch: "branch", State: "awaiting", Kind: "session", AskPending: true, ApprovalPending: true, Dormant: true, UpdatedAt: updated, Children: children}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Live: []hubcore.TreeNode{root}}, Live: map[string]bool{"session-root": true}, Renameable: map[string]bool{"session-root": true}, SessionFavorite: map[string]bool{"session-root": true}})
	if err != nil {
		t.Fatal(err)
	}
	row := projection.LivePage(0, 50).Sessions[0]
	// The list row is flat: every field rides the row itself, children nowhere.
	if len(row.Children) != 0 {
		t.Fatalf("list row carries %d children, want none", len(row.Children))
	}
	if row.Ref != "local:session-root" || row.HostID != "local" || row.SessionID != "session-root" || row.Title != root.Title || row.Project != root.Project || row.State != root.State || row.Kind != root.Kind || row.Branch != root.Branch || !row.Favorite || !row.Rename || !row.Live || !row.AskPending || !row.ApprovalPending || !row.Dormant || row.UpdatedAt == nil || !row.UpdatedAt.Equal(updated) {
		t.Fatalf("row fields diverged: %#v", row)
	}
	// Deep links retain a shallow selected-session summary.
	location, ok := projection.Location("local:session-root")
	if !ok || location.Session == nil {
		t.Fatalf("location missing: %#v", location)
	}
	if len(location.Session.Children) != 0 {
		t.Fatalf("location carries %d children, want none", len(location.Session.Children))
	}

}

func TestNavigationProjectionSnapshotsAuthoritativeTierRows(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	metas := make([]schema.SessionMeta, 0, 60)
	for index := range 60 {
		metas = append(metas, schema.SessionMeta{ID: fmt.Sprintf("session-snapshot-%03d", index), CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w/snapshot"}})
	}
	tree := buildTreeAtResolved(metas, nil, map[hubcore.ArchiveKey]bool{}, now)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: tree})
	if err != nil {
		t.Fatal(err)
	}
	key := tree.Projects[0].Key
	before, fingerprint, err := projection.Resource(navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: key, Tier: "current", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := tree.Projects[0].TierRows("current")
	rows[0].Title = "mutated authoritative source"
	after, nextFingerprint, err := projection.Resource(navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: key, Tier: "current", Limit: 50})
	if err != nil || fingerprint != nextFingerprint || before.(hubapi.NavigationProjectPage).Sessions[0].Title != after.(hubapi.NavigationProjectPage).Sessions[0].Title {
		t.Fatalf("authoritative mutation changed projection: %x %x %v", fingerprint, nextFingerprint, err)
	}
	location, ok := projection.Location(before.(hubapi.NavigationProjectPage).Sessions[0].Ref)
	if !ok || location.Session == nil || location.Session.Title == "mutated authoritative source" {
		t.Fatalf("authoritative mutation changed location: %#v", location)
	}
}

func TestNavigationProjectionFittingUsesLogarithmicEnvelopeProbes(t *testing.T) {
	roots := navigationLargeDetailRoots()
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Live: roots}})
	if err != nil {
		t.Fatal(err)
	}
	originalMarshal := navigationEnvelopeMarshal
	probes := 0
	navigationEnvelopeMarshal = func(value any) ([]byte, error) {
		probes++
		return json.Marshal(value)
	}
	defer func() { navigationEnvelopeMarshal = originalMarshal }()
	section := projection.LivePage(0, 50)
	encoded, err := json.Marshal(section)
	if err != nil || len(encoded) > maxNavigationResponseBytes || section.Truncated {
		t.Fatalf("invalid bounded section bytes=%d truncated=%v err=%v", len(encoded), section.Truncated, err)
	}
	if probes > 14 {
		t.Fatalf("full-envelope probes=%d, want logarithmic bound <=14", probes)
	}
}

// bisectNavigationFittingBudget is the plain bisection from zero that
// navigationFittingBudget must agree with on every size function that never
// shrinks as the budget grows.
func bisectNavigationFittingBudget(nodes, maxBytes int, size func(int) int) int {
	low, high := 0, nodes+1
	for high-low > 1 {
		middle := low + (high-low)/2
		if size(middle) <= maxBytes {
			low = middle
		} else {
			high = middle
		}
	}
	return low
}

func TestNavigationFittingBudgetMatchesBisection(t *testing.T) {
	random := rand.New(rand.NewPCG(20260927, 1))
	for trial := range 5_000 {
		nodes := random.IntN(300)
		// Prefix sums of random row sizes, occasionally with one huge row or a
		// run of zero-size steps (the location fitter's candidate stops growing
		// after its single session).
		prefix := make([]int, nodes+1)
		prefix[0] = random.IntN(2_000)
		for budget := 1; budget <= nodes; budget++ {
			row := 50 + random.IntN(3_000)
			switch random.IntN(20) {
			case 0:
				row = 200_000 + random.IntN(2_000_000)
			case 1:
				row = 0
			}
			prefix[budget] = prefix[budget-1] + row
		}
		maxBytes := prefix[0] + random.IntN(prefix[nodes]-prefix[0]+1)
		fullBytes := prefix[nodes]
		if random.IntN(4) == 0 {
			// The estimate only picks where the search starts; any seed must
			// still land on the same answer.
			fullBytes = random.IntN(4 * (prefix[nodes] + 1))
		}
		probes := 0
		got, err := navigationFittingBudget(nodes, maxBytes, fullBytes, func(budget int) (int, error) {
			if budget <= 0 || budget > nodes {
				t.Fatalf("trial %d probed budget %d outside [1, %d]", trial, budget, nodes)
			}
			probes++
			return prefix[budget], nil
		})
		if err != nil {
			t.Fatal(err)
		}
		want := bisectNavigationFittingBudget(nodes, maxBytes, func(budget int) int { return prefix[budget] })
		if got != want {
			t.Fatalf("trial %d: nodes=%d maxBytes=%d fullBytes=%d budget=%d, bisection=%d", trial, nodes, maxBytes, fullBytes, got, want)
		}
		if limit := 2*bits.Len(uint(nodes)) + 1; probes > limit {
			t.Fatalf("trial %d: %d probes for %d nodes, want at most %d", trial, probes, nodes, limit)
		}
	}
}

func TestNavigationFittingBudgetFindsUniformRowsInFewProbes(t *testing.T) {
	const rowBytes, envelopeBytes = 1_437, 120
	for _, nodes := range []int{2, 50, 2_000, 20_000} {
		for _, maxBytes := range []int{envelopeBytes + rowBytes, maxNavigationCatalogBytes, maxNavigationResponseBytes} {
			size := func(budget int) int { return envelopeBytes + budget*rowBytes }
			if size(nodes) <= maxBytes {
				continue
			}
			probes := 0
			got, err := navigationFittingBudget(nodes, maxBytes, size(nodes), func(budget int) (int, error) {
				probes++
				return size(budget), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if want := (maxBytes - envelopeBytes) / rowBytes; got != want {
				t.Fatalf("nodes=%d maxBytes=%d: budget %d, want %d", nodes, maxBytes, got, want)
			}
			if probes > 3 {
				t.Fatalf("nodes=%d maxBytes=%d: %d probes, want at most 3", nodes, maxBytes, probes)
			}
		}
	}
}

func TestNavigationFittingBudgetReturnsProbeErrors(t *testing.T) {
	failure := errors.New("probe failed")
	if _, err := navigationFittingBudget(100, 1_000, 10_000, func(int) (int, error) { return 0, failure }); !errors.Is(err, failure) {
		t.Fatalf("error = %v, want the probe's error", err)
	}
}

// TestNavigationFittingRowOutweighsTheCountsItShrinks pins the premise that
// lets navigationFittingBudget start its search anywhere: one more unit of
// fitting budget adds a whole row, and the only bytes the same step can remove
// are one digit of a remaining count and, for a session row, its parent's
// omitted_descendants field (when that count drops to zero). Every row, even
// an empty one, is larger, so a candidate never gets smaller as its budget
// grows.
func TestNavigationFittingRowOutweighsTheCountsItShrinks(t *testing.T) {
	remainingDigit := 1
	omittedField := len(`,"omitted_descendants":`) + len(strconv.FormatUint(maxNavigationSafeInteger, 10))
	for name, row := range map[string]struct {
		value     any
		removable int
	}{
		"session":     {hubapi.NavigationSessionSummary{}, omittedField + remainingDigit},
		"pin section": {hubapi.NavigationPinSectionDescriptor{}, remainingDigit},
		"project":     {hubapi.NavigationProjectSummary{}, remainingDigit},
	} {
		encoded, err := json.Marshal(row.value)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) <= row.removable {
			t.Fatalf("an empty %s row encodes to %d bytes, no more than the %d bytes one fitting step can remove: %s", name, len(encoded), row.removable, encoded)
		}
	}
}

func TestNavigationProjectionFingerprintSurvivesReturnedOutputMutation(t *testing.T) {
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Live: []hubcore.TreeNode{{ID: "session", Title: "before", Kind: "session", State: "idle"}}}})
	if err != nil {
		t.Fatal(err)
	}
	resource, fingerprint, err := projection.Resource(navigationResourceKey{Kind: navigationResourceLive, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	resource.(hubapi.NavigationSectionResource).Sessions[0].Title = "mutated returned output"
	_, nextFingerprint, err := projection.Resource(navigationResourceKey{Kind: navigationResourceLive, Limit: 50})
	if err != nil || fingerprint != nextFingerprint {
		t.Fatalf("returned output changed fingerprint: %x %x %v", fingerprint, nextFingerprint, err)
	}
}

func navigationLargeDetailRoots() []hubcore.TreeNode {
	roots := make([]hubcore.TreeNode, 40)
	for root := range roots {
		// Each flat root has many source jobs but only compact navigation facts.
		id := fmt.Sprintf("session-log-root-%03d", root)
		roots[root] = hubcore.TreeNode{ID: id, Title: strings.Repeat("t", maxNavigationTitleRunes), Project: strings.Repeat("p", maxNavigationLabelRunes), Branch: strings.Repeat("b", maxNavigationLabelRunes), Kind: "session", State: "idle", RunningJobs: navigationFatRunningJobs(id, 12)}
	}
	return roots
}

func deepNavigationNode(depth int) hubcore.TreeNode {
	node := hubcore.TreeNode{ID: fmt.Sprintf("session-%02d", depth), Title: "node", Kind: "subagent", State: "idle"}
	if depth > 1 {
		node.Children = []hubcore.TreeNode{deepNavigationNode(depth - 1)}
	}
	return node
}

// TestCloneNavigationLiveEntriesOwnsWatches proves the navigation-input clone
// deep-copies each live entry's watch list. Without the Watches line the clone
// shares the roster's backing slices, so mutating the original's delivery
// instants (or appending a watch) would reach the cloned projection.
func TestCloneNavigationLiveEntriesOwnsWatches(t *testing.T) {
	original := []hubcore.LiveEntry{{
		Watches: []appwire.EvenerWatchInfo{{
			ID:            "w1",
			Source:        "self",
			Cadence:       []appwire.EvenerWatchCadence{{Kind: "every", Seconds: 10}},
			Events:        []string{"assistant.tool"},
			DeliveryTimes: []string{"1970-01-01T00:16:40Z"},
			Active:        true,
		}},
	}}
	clone := cloneNavigationLiveEntries(original)

	if !reflect.DeepEqual(clone, original) {
		t.Fatalf("clone = %+v, want a copy of %+v", clone, original)
	}
	original[0].Watches[0].DeliveryTimes[0] = "mutated"
	original[0].Watches[0].Cadence[0].Kind = "mutated"
	original[0].Watches[0].Events[0] = "mutated"
	if clone[0].Watches[0].DeliveryTimes[0] != "1970-01-01T00:16:40Z" ||
		clone[0].Watches[0].Cadence[0].Kind != "every" ||
		clone[0].Watches[0].Events[0] != "assistant.tool" {
		t.Fatalf("clone watch changed through the original: %+v", clone[0].Watches[0])
	}
	original[0].Watches = append(original[0].Watches, appwire.EvenerWatchInfo{ID: "w2"})
	if len(clone[0].Watches) != 1 {
		t.Fatalf("appending to the original's watches changed the clone: %d rows", len(clone[0].Watches))
	}
	if cloneNavigationLiveEntries(nil) != nil {
		t.Fatal("cloneNavigationLiveEntries(nil) must stay nil")
	}
}

// TestCloneNavigationLiveEntriesOwnsPendingEscalations: the navigation inputs
// own their escalation cards, so a roster refresh that edits its copy cannot
// change a projection built from the earlier one.
func TestCloneNavigationLiveEntriesOwnsPendingEscalations(t *testing.T) {
	original := []hubcore.LiveEntry{{
		PendingEscalation:  true,
		PendingEscalations: []appwire.SandboxEscalationRequested{{EscalationID: "esc_1", Tool: "write_file", DeniedPath: "/srv/docs/a.md"}},
	}}
	clone := cloneNavigationLiveEntries(original)
	if !reflect.DeepEqual(clone, original) {
		t.Fatalf("clone = %+v, want a copy of %+v", clone, original)
	}
	original[0].PendingEscalations[0].DeniedPath = "mutated"
	if clone[0].PendingEscalations[0].DeniedPath != "/srv/docs/a.md" {
		t.Fatalf("clone card changed through the original: %+v", clone[0].PendingEscalations)
	}
}

// The navigation inputs own their live entries' task progress too: a shared
// aggregate would let the roster's next probe rewrite a built projection's
// current task.
func TestCloneNavigationLiveEntriesOwnsTasks(t *testing.T) {
	original := []hubcore.LiveEntry{{Tasks: &appwire.TaskAggregate{
		Total: 2, Remaining: 2, Current: &appwire.TaskSummary{ID: 1, Description: "first"},
	}}}
	clone := cloneNavigationLiveEntries(original)
	original[0].Tasks.Total = 9
	original[0].Tasks.Current.Description = "mutated"
	if clone[0].Tasks.Total != 2 || clone[0].Tasks.Current.Description != "first" {
		t.Fatalf("clone task progress changed through the original: %+v %+v", clone[0].Tasks, clone[0].Tasks.Current)
	}
}

// The projection build must honor cancellation inside the duplicate-Key merge,
// not only around it. navigationMergeProjectBucketsContext folds every tree
// group that collides on a wire Key into one catalog row, and a tree whose
// groups all present the shared "no-project" Key - the shape one attached host
// produces - makes that merge the largest walk in the build. A context that
// goes away mid-merge must surface there, instead of letting the merge fold
// every group to completion first.
//
// The flip point is calibrated the way the sibling tombstone test's is
// (TestNavigationNextStatesChecksContextWhileCreatingTombstones): on this
// fixture the pre-merge walks (validate, clone, pin candidates) make 525
// ctx.Err() calls and the post-merge walks (catalog map, pin sections, location
// index) make 129, while the merge region between them contributes none of its
// own - so a limit of 690 can only be reached by checks the merge itself makes.
// The arithmetic is fixture-coupled on purpose: it pins that the merge carries
// its own loop-boundary checks rather than leaning on the walks around it.
func TestNavigationProjectionChecksContextWhileMergingDuplicateKeys(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	const groups = 40
	projects := make([]hubcore.TreeProject, 0, groups)
	for index := range groups {
		updated := now.Add(-time.Duration(index) * time.Minute)
		projects = append(projects, hubcore.TreeProject{
			Key:  "no-project",
			Name: fmt.Sprintf("unresolved-%02d", index),
			Current: []hubcore.TreeNode{{
				ID:        fmt.Sprintf("session-merge-cancel-%02d", index),
				Title:     "row",
				Project:   "no-project",
				Kind:      "session",
				State:     "idle",
				CreatedAt: updated,
				UpdatedAt: updated,
			}},
		})
	}
	inputs := navigationBuildInputs{GenerationID: "generation", Revision: 1, Tree: hubcore.Tree{Projects: projects}}
	projection, err := buildNavigationProjection(t.Context(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if merged := projection.projects["no-project"]; len(merged.Current) != groups {
		t.Fatalf("merged project holds %d current rows, want all %d groups folded into one row", len(merged.Current), groups)
	}

	ctx := &cancelAfterChecksContext{Context: context.Background(), limit: 690}
	if _, err := buildNavigationProjection(ctx, inputs); !errors.Is(err, context.Canceled) {
		t.Fatalf("projection error = %v, want cancellation while merging duplicate keys", err)
	}
	if got := ctx.checks.Load(); got > ctx.limit+2 {
		t.Fatalf("projection continued after cancellation: %d checks", got)
	}
}

// Colliding Keys fold into one row in a single pass: every colliding group
// reaches one merge call, so each tier is concatenated and sorted once. The
// fixture covers the shapes where the fold could go wrong: session rows whose
// comparator keys tie exactly (so only the stable sort's input order, the
// tree's own group order, fixes their merged position), a tier that overflows
// the sidebar cap, scalar folds with LastActivity ties, and a bucket whose
// Keys are unique (the untouched fast path).
func TestNavigationMergeProjectBucketsFoldsCollidingKeys(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	row := func(id string, age time.Duration) hubcore.TreeNode {
		return hubcore.TreeNode{ID: id, Title: id, Project: "no-project", Kind: "session", State: "idle", CreatedAt: now.Add(-age), UpdatedAt: now.Add(-age)}
	}
	// tiedRow's comparator key (creation time, title, ID) is the same in every
	// group, so only the stable sort's input order, the tree's group order, puts
	// one group's copy before another's; Project says which group it came from.
	tiedRow := func(group string) hubcore.TreeNode {
		node := row("tied-row", 10*time.Minute)
		node.Project = group
		return node
	}
	overflow := make([]hubcore.TreeNode, 0, hubcore.SidebarSessionPageSize+10)
	for index := range hubcore.SidebarSessionPageSize + 10 {
		overflow = append(overflow, row(fmt.Sprintf("r-%03d", index), time.Duration(25+index)*time.Minute))
	}
	buckets := navigationProjectBucket{
		active: []hubcore.TreeProject{
			{
				Key: "no-project", Name: "one", WorkingDir: "/work/one", Sources: []string{"b", "a"},
				RollupState: "idle", RollupLive: 2, RollupAttn: 1, Worktrees: 1,
				LastActivity: now.Add(-time.Hour), Age: "1h",
				Current: []hubcore.TreeNode{
					row("c1-a", 7*time.Minute),
					tiedRow("one"),
				},
				Recent: []hubcore.TreeNode{row("a-r0", 26*time.Hour)},
			},
			{
				Key: "no-project", Name: "two", WorkingDir: "/work/two", Sources: []string{"a", "c"},
				RollupState: "warning", RollupLive: 1, RollupAttn: 3, Worktrees: 2, Expanded: true,
				LastActivity: now.Add(-2 * time.Hour), Age: "2h",
				Current: []hubcore.TreeNode{
					row("c2-a", 9*time.Minute),
					tiedRow("two"),
					row("b-0", 10*time.Minute),
				},
				Recent:   overflow,
				Archived: []hubcore.TreeNode{row("c2-ax", 3*time.Hour), row("b-ax", 4*time.Hour)},
			},
			{
				Key: "no-project", Name: "three", Sources: []string{"b", "d"},
				// LastActivity ties group one's, so the merged Age must stay
				// group one's, not this group's.
				RollupState: "errored", RollupLive: 4, RollupAttn: 8, Worktrees: 16,
				LastActivity: now.Add(-time.Hour), Age: "3h",
				Current: []hubcore.TreeNode{
					row("c3-m", 12*time.Minute),
					row("c-0", 10*time.Minute),
				},
				Recent:   []hubcore.TreeNode{row("c3-r", 2*time.Hour)},
				Archived: []hubcore.TreeNode{row("c3-a0", 3*time.Hour)},
			},
			{Key: "solo", Name: "solo", Current: []hubcore.TreeNode{row("s-0", time.Minute)}},
		},
		archived: []hubcore.TreeProject{
			{Key: "dupe", Name: "one", IsArchived: true, Current: []hubcore.TreeNode{row("z-0", time.Hour)}},
			{Key: "dupe", Name: "two", IsArchived: true, Current: []hubcore.TreeNode{row("z-1", 30*time.Minute), row("z-2", 45*time.Minute)}},
		},
	}

	merged, err := navigationMergeProjectBucketsContext(context.Background(), buckets)
	if err != nil {
		t.Fatal(err)
	}

	// Expected values follow from the fixture. Rows order by creation time
	// (newest first), then title, then ID, and rows that tie on all three keep
	// the groups' order in the tree.
	if len(merged.active) != 2 || len(merged.archived) != 1 {
		t.Fatalf("bucket sizes = %d/%d, want 2/1", len(merged.active), len(merged.archived))
	}
	// Groups one, two and three collapse into one row at group one's position;
	// "one" sorts before "solo", so it leads the bucket.
	collapsed := merged.active[0]
	if collapsed.Key != "no-project" || collapsed.Name != "one" || collapsed.WorkingDir != "/work/one" {
		t.Fatalf("collapsed row = %q/%q/%q, want group one's identity no-project/one//work/one", collapsed.Key, collapsed.Name, collapsed.WorkingDir)
	}
	// Sums are 2+1+4, 1+3+8 and 1+2+16 over the three groups; every group
	// contributes a different amount so a dropped term changes the total.
	if collapsed.RollupLive != 7 || collapsed.RollupAttn != 12 || collapsed.Worktrees != 19 {
		t.Errorf("rollup live/attention/worktrees = %d/%d/%d, want 7/12/19", collapsed.RollupLive, collapsed.RollupAttn, collapsed.Worktrees)
	}
	// idle (rank 1), warning (3), errored (5): the highest wins.
	if collapsed.RollupState != "errored" {
		t.Errorf("RollupState = %q, want errored", collapsed.RollupState)
	}
	// Only group two is expanded, so an OR keeps it and an AND would lose it.
	if !collapsed.Expanded {
		t.Error("Expanded = false, want true when any group is expanded")
	}
	// {b,a} + {a,c} + {b,d}: the distinct union, sorted.
	if want := []string{"a", "b", "c", "d"}; !reflect.DeepEqual(collapsed.Sources, want) {
		t.Errorf("Sources = %v, want %v", collapsed.Sources, want)
	}
	// Groups one and three share the latest LastActivity; the first seen keeps
	// its Age, so group three's "3h" does not replace group one's "1h".
	if !collapsed.LastActivity.Equal(now.Add(-time.Hour)) || collapsed.Age != "1h" {
		t.Errorf("LastActivity/Age = %v/%s, want %v/1h", collapsed.LastActivity, collapsed.Age, now.Add(-time.Hour))
	}
	nodeIDs := func(rows []hubcore.TreeNode) []string {
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		return ids
	}
	// Minutes since creation: c1-a 7, c2-a 9, then b-0, c-0 and both tied-row
	// copies at 10 (ordered by title, the copies by group), then c3-m 12.
	wantCurrent := []string{"c1-a", "c2-a", "b-0", "c-0", "tied-row", "tied-row", "c3-m"}
	if got := nodeIDs(collapsed.Current); !slices.Equal(got, wantCurrent) {
		t.Fatalf("Current = %v, want %v", got, wantCurrent)
	}
	if collapsed.Current[4].Project != "one" || collapsed.Current[5].Project != "two" {
		t.Errorf("tied rows came from %q then %q, want group order one then two", collapsed.Current[4].Project, collapsed.Current[5].Project)
	}
	// The recent tier holds group two's 60 rows (25..84 minutes), group three's
	// c3-r (120 minutes) and group one's a-r0 (26 hours): 62 rows, all kept.
	// 12 lie beyond the 50-row page, and every other tier is under it.
	if len(collapsed.Recent) != 62 || collapsed.MoreRecent != 12 {
		t.Fatalf("Recent = %d rows with MoreRecent %d, want 62 and 12", len(collapsed.Recent), collapsed.MoreRecent)
	}
	for index := range 60 {
		if want := fmt.Sprintf("r-%03d", index); collapsed.Recent[index].ID != want {
			t.Fatalf("Recent[%d] = %q, want %q", index, collapsed.Recent[index].ID, want)
		}
	}
	if tail := nodeIDs(collapsed.Recent[60:]); !slices.Equal(tail, []string{"c3-r", "a-r0"}) {
		t.Errorf("Recent tail = %v, want [c3-r a-r0]", tail)
	}
	// c2-ax and c3-a0 are both 180 minutes old and order by title; b-ax is 240.
	wantArchived := []string{"c2-ax", "c3-a0", "b-ax"}
	if got := nodeIDs(collapsed.Archived); !slices.Equal(got, wantArchived) {
		t.Errorf("Archived = %v, want %v", got, wantArchived)
	}
	if collapsed.MoreCurrent != 0 || collapsed.MoreArchived != 0 {
		t.Errorf("MoreCurrent/MoreArchived = %d/%d, want 0/0", collapsed.MoreCurrent, collapsed.MoreArchived)
	}
	// A unique Key is left alone.
	if solo := merged.active[1]; solo.Key != "solo" || !slices.Equal(nodeIDs(solo.Current), []string{"s-0"}) {
		t.Errorf("solo row = %q %v, want it untouched", solo.Key, nodeIDs(solo.Current))
	}
	// The archived catalog merges on its own: both "dupe" groups fold into the
	// first, which keeps its identity and IsArchived, with rows 30, 45 and 60
	// minutes old.
	dupe := merged.archived[0]
	if dupe.Key != "dupe" || dupe.Name != "one" || !dupe.IsArchived {
		t.Errorf("archived row = %q/%q archived=%v, want dupe/one archived", dupe.Key, dupe.Name, dupe.IsArchived)
	}
	if got := nodeIDs(dupe.Current); !slices.Equal(got, []string{"z-1", "z-2", "z-0"}) {
		t.Errorf("archived Current = %v, want [z-1 z-2 z-0]", got)
	}
}

func TestTreeNodeOrderBreaksTiesByCreatedThenRawTitleThenID(t *testing.T) {
	at := func(s int64) time.Time { return time.Unix(s, 0).UTC() }
	rows := []hubcore.TreeNode{
		{ID: "b", Title: "alpha", UpdatedAt: at(10), CreatedAt: at(5)},
		{ID: "a", Title: "Alpha", UpdatedAt: at(10), CreatedAt: at(5)},
		{ID: "c", Title: "alpha", UpdatedAt: at(10), CreatedAt: at(5)},
		{ID: "z", Title: "zero"},
		{ID: "d", Title: "beta", CreatedAt: at(10)},
		{ID: "e", Title: "gamma", UpdatedAt: at(11), CreatedAt: at(1)},
	}
	slices.SortStableFunc(rows, hubcore.TreeNodeCompare)
	var got []string
	for _, row := range rows {
		got = append(got, row.ID)
	}
	// e is newest. d has no update time, so its creation time (10) stands in
	// and ties a, b and c, then wins on creation time. "Alpha" sorts before
	// "alpha" on the raw text, then the IDs break the remaining tie. z has no
	// times at all and sorts last.
	if want := []string{"e", "d", "a", "b", "c", "z"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

// Each catalog's rows sit where their names say they belong, and a Key in both
// catalogs stays two independent rows: sorting a bucket by name restores
// hubcore's own project order without merging across catalogs.
func TestNavigationMergeProjectBucketsOrdersEachCatalogByName(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	session := func(id string) hubcore.TreeNode {
		return hubcore.TreeNode{ID: id, Title: id, Project: "x", Kind: "session", State: "idle"}
	}
	tree := hubcore.Tree{
		// Deliberately out of name order: the bucket merge re-sorts it.
		Projects: []hubcore.TreeProject{
			{Key: "zulu", Name: "zulu", LastActivity: now,
				Current: []hubcore.TreeNode{session("01ARZ3NDEKTSV4RRFFQ69G5FAV")}},
			{Key: "mike", Name: "mike", LastActivity: now.Add(-time.Hour),
				Current: []hubcore.TreeNode{session("01ARZ3NDEKTSV4RRFFQ69G5FAW")}},
			{Key: "shared", Name: "shared", LastActivity: now.Add(-2 * time.Hour),
				Current: []hubcore.TreeNode{session("01ARZ3NDEKTSV4RRFFQ69G5FAY")}},
		},
		ArchivedProjects: []hubcore.TreeProject{
			{Key: "shared", Name: "shared", IsArchived: true, LastActivity: now.Add(-4 * time.Hour),
				Current: []hubcore.TreeNode{session("01ARZ3NDEKTSV4RRFFQ69G5FAZ")}},
			{Key: "alpha", Name: "alpha", IsArchived: true, LastActivity: now.Add(-3 * time.Hour),
				Current: []hubcore.TreeNode{session("01ARZ3NDEKTSV4RRFFQ69G5FAX")}},
		},
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "00112233445566778899aabbccddeeff", Revision: 1, Tree: tree})
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		catalog navigationResourceKind
		want    []string
	}{
		{navigationResourceProjects, []string{"mike", "shared", "zulu"}},
		{navigationResourceArchivedProjects, []string{"alpha", "shared"}},
	} {
		resource, err := projection.CatalogPage(testCase.catalog, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, project := range resource.Projects {
			got = append(got, project.Key)
		}
		if !reflect.DeepEqual(got, testCase.want) {
			t.Fatalf("%s catalog order = %v, want %v by name", testCase.catalog, got, testCase.want)
		}
	}
	// The two "shared" rows are independent: each catalog's project read holds
	// only its own session.
	for _, testCase := range []struct {
		catalog navigationResourceKind
		held    string
		absent  string
	}{
		{navigationResourceProjects, "01ARZ3NDEKTSV4RRFFQ69G5FAY", "01ARZ3NDEKTSV4RRFFQ69G5FAZ"},
		{navigationResourceArchivedProjects, "01ARZ3NDEKTSV4RRFFQ69G5FAZ", "01ARZ3NDEKTSV4RRFFQ69G5FAY"},
	} {
		project, ok := projection.Project(testCase.catalog, "shared", "")
		if !ok {
			t.Fatalf("%s: shared project missing", testCase.catalog)
		}
		held := false
		for _, row := range project.Current.Sessions {
			if row.SessionID == testCase.held {
				held = true
			}
			if row.SessionID == testCase.absent {
				t.Fatalf("%s: project read crossed catalogs into %s", testCase.catalog, testCase.absent)
			}
		}
		if !held {
			t.Fatalf("%s: project read does not hold its own session %s", testCase.catalog, testCase.held)
		}
	}
}

// Merging a project's groups unions their tiers; the union keeps the sidebar's
// creation order rather than reverting to update order.
func TestNavigationMergeProjectGroupsKeepsProjectSessionsInCreationOrder(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	row := func(id string, createdAgo, updatedAgo time.Duration) hubcore.TreeNode {
		return hubcore.TreeNode{ID: id, Title: id, Project: "shared", Kind: "session", State: "idle",
			CreatedAt: now.Add(-createdAgo), UpdatedAt: now.Add(-updatedAgo)}
	}
	buckets := navigationProjectBucket{
		active: []hubcore.TreeProject{
			{Key: "shared", Name: "shared", Current: []hubcore.TreeNode{
				row("older-created", 2*time.Hour, 0),
			}},
			{Key: "shared", Name: "shared", Current: []hubcore.TreeNode{
				row("newer-created", time.Hour, time.Hour),
			}},
		},
	}
	merged, err := navigationMergeProjectBucketsContext(context.Background(), buckets)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.active) != 1 {
		t.Fatalf("active bucket = %d rows, want the shared key merged", len(merged.active))
	}
	var got []string
	for _, node := range merged.active[0].Current {
		got = append(got, node.ID)
	}
	if want := []string{"newer-created", "older-created"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("merged current order = %v, want %v (newest creation first)", got, want)
	}
}

// The merge's first group owns the row's rendered identity and flags, so a
// merged row keeps one stable name and its first group's IsArchived flag
// regardless of which groups folded in.
func TestNavigationMergeProjectKeepsFirstGroupIdentity(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	session := func(id string) hubcore.TreeNode {
		return hubcore.TreeNode{ID: id, Title: id, Project: "x", Kind: "session", State: "idle"}
	}
	first := hubcore.TreeProject{
		Key: "dup", Name: "first", LastActivity: now.Add(-time.Hour),
		Current: []hubcore.TreeNode{session("01ARZ3NDEKTSV4RRFFQ69G5FAV")},
	}
	next := hubcore.TreeProject{
		Key: "dup", Name: "next", IsArchived: true, LastActivity: now.Add(-2 * time.Hour),
		Current: []hubcore.TreeNode{session("01ARZ3NDEKTSV4RRFFQ69G5FAW")},
	}
	merged, err := navigationMergeProjectContext(t.Context(), first, []hubcore.TreeProject{next})
	if err != nil {
		t.Fatal(err)
	}
	if merged.Name != first.Name || merged.Key != first.Key {
		t.Errorf("merged identity = %q/%q, want the first group's %q/%q", merged.Key, merged.Name, first.Key, first.Name)
	}
	if merged.IsArchived {
		t.Errorf("merged row IsArchived = true, want the first group's false flag")
	}
	if len(merged.Current) != 2 {
		t.Fatalf("merged rows = %d, want both groups' sessions", len(merged.Current))
	}
}

// A merged row carries a repository only when every group recorded the same
// non-empty origin. One group with a different origin, or with none beside
// one that has some, leaves the merged row without a repository, so a
// directory that shares a key with another host never borrows that host's
// origin for coalescing.
func TestMergeProjectRepositoryRequiresAgreement(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	for _, tc := range []struct {
		name         string
		repositories []string
		want         string
	}{
		{name: "agreement", repositories: []string{"github.com/owner/repo", "github.com/owner/repo"}, want: "github.com/owner/repo"},
		{name: "disagreement", repositories: []string{"github.com/owner/one", "github.com/owner/two"}, want: ""},
		{name: "first group without an origin", repositories: []string{"", "github.com/owner/repo"}, want: ""},
		{name: "later group without an origin", repositories: []string{"github.com/owner/repo", ""}, want: ""},
		{name: "one of three disagrees", repositories: []string{"github.com/owner/repo", "github.com/owner/other", "github.com/owner/repo"}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := make([]hubcore.TreeProject, 0, len(tc.repositories))
			for index, repository := range tc.repositories {
				groups = append(groups, hubcore.TreeProject{
					Key: "shared", Name: "shared", Repository: repository, LastActivity: now,
					Current: []hubcore.TreeNode{{ID: fmt.Sprintf("s%d", index), Title: "t", Project: "shared", Kind: "session", State: "idle"}},
				})
			}
			merged, err := navigationMergeProjectContext(t.Context(), groups[0], groups[1:])
			if err != nil {
				t.Fatal(err)
			}
			if merged.Repository != tc.want {
				t.Fatalf("merged repository = %q, want %q", merged.Repository, tc.want)
			}
		})
	}
}

// A project's default order is newest-created first. Opting into lastActivity
// orders the same tier by most recent update (creation time when no update is
// recorded), and a page request under it continues from offset 0 through the
// overflow page without dropping or duplicating a row. The shared tree slice
// stays in its original order for every default reader.
func TestNavigationProjectLastActivitySortAndPagination(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	const rowCount = 60
	rows := make([]hubcore.TreeNode, rowCount)
	for index := range rows {
		// hubcore hands the projector a tree already ordered newest-created
		// first, so the slice starts with the last-created session.
		sessionID := rowCount - 1 - index
		rows[index] = hubcore.TreeNode{
			ID:        "s" + strconv.Itoa(sessionID),
			Title:     "s" + strconv.Itoa(sessionID),
			Project:   "p",
			Kind:      "session",
			State:     "idle",
			CreatedAt: at.Add(time.Duration(sessionID) * time.Minute),
			// Later-created rows were updated earlier, so activity order is the
			// reverse of creation order.
			UpdatedAt: at.Add(time.Duration(index) * time.Minute),
		}
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Revision:     1,
		Tree:         hubcore.Tree{Projects: []hubcore.TreeProject{{Key: "p", Name: "p", Current: rows}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := func(page hubapi.NavigationArray[hubapi.NavigationSessionSummary]) []string {
		out := make([]string, len(page))
		for index, row := range page {
			out[index] = row.SessionID
		}
		return out
	}
	wantCreated := func() []string {
		out := make([]string, rowCount)
		for index := range out {
			out[index] = "s" + strconv.Itoa(rowCount-1-index)
		}
		return out
	}
	wantActivity := func() []string {
		out := make([]string, rowCount)
		for index := range out {
			out[index] = "s" + strconv.Itoa(index)
		}
		return out
	}

	createdFirst, err := projection.ProjectPage("", "p", "current", 0, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	createdSecond, err := projection.ProjectPage("", "p", "current", 50, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	created := append(ids(createdFirst.Sessions), ids(createdSecond.Sessions)...)
	if want := wantCreated(); !reflect.DeepEqual(created, want) {
		t.Fatalf("default order = %v, want newest-created first %v", created, want)
	}

	first, err := projection.ProjectPage("", "p", "current", 0, 50, "lastActivity")
	if err != nil {
		t.Fatal(err)
	}
	second, err := projection.ProjectPage("", "p", "current", 50, 50, "lastActivity")
	if err != nil {
		t.Fatal(err)
	}
	combined := append(ids(first.Sessions), ids(second.Sessions)...)
	if want := wantActivity(); !reflect.DeepEqual(combined, want) {
		t.Fatalf("lastActivity pagination = %v, want %v", combined, want)
	}
	if len(first.Sessions) == 0 || first.Remaining != rowCount-len(first.Sessions) {
		t.Fatalf("first page rows=%d remaining=%d, want %d rows and %d remaining", len(first.Sessions), first.Remaining, 50, rowCount-50)
	}
	if second.Remaining != 0 {
		t.Fatalf("second page remaining = %d, want 0", second.Remaining)
	}
	seen := make(map[string]bool, rowCount)
	for _, id := range combined {
		if seen[id] {
			t.Fatalf("lastActivity pagination repeated %q", id)
		}
		seen[id] = true
	}
	if len(seen) != rowCount {
		t.Fatalf("lastActivity pagination covered %d of %d rows", len(seen), rowCount)
	}

	project, ok := projection.projectIn("", "p")
	if !ok {
		t.Fatal("project p not found")
	}
	sharedBefore, _ := project.TierRows("current")
	before := make([]string, len(sharedBefore))
	for index, row := range sharedBefore {
		before[index] = row.ID
	}
	resource, ok := projection.Project("", "p", "lastActivity")
	if !ok {
		t.Fatal("lastActivity project read failed")
	}
	if got, want := ids(resource.Current.Sessions), wantActivity()[:len(resource.Current.Sessions)]; !reflect.DeepEqual(got, want) {
		t.Fatalf("lastActivity project rows = %v, want %v", got, want)
	}
	sharedAfter, _ := project.TierRows("current")
	after := make([]string, len(sharedAfter))
	for index, row := range sharedAfter {
		after[index] = row.ID
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("a lastActivity read reordered the shared tier slice: before %v, after %v", before, after)
	}
}

// A row with no update time sorts by its creation time in lastActivity order,
// the same fallback the hub's session comparator uses.
func TestNavigationProjectLastActivityFallsBackToCreatedAt(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Revision:     1,
		Tree: hubcore.Tree{Projects: []hubcore.TreeProject{{Key: "p", Name: "p", Current: []hubcore.TreeNode{
			{ID: "updated-old", Title: "updated-old", Project: "p", Kind: "session", State: "idle", CreatedAt: at.Add(time.Minute), UpdatedAt: at.Add(2 * time.Minute)},
			{ID: "created-newest", Title: "created-newest", Project: "p", Kind: "session", State: "idle", CreatedAt: at.Add(3 * time.Minute)},
			{ID: "updated-newest", Title: "updated-newest", Project: "p", Kind: "session", State: "idle", CreatedAt: at, UpdatedAt: at.Add(4 * time.Minute)},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := projection.ProjectPage("", "p", "current", 0, 50, "lastActivity")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(page.Sessions))
	for index, row := range page.Sessions {
		got[index] = row.SessionID
	}
	if want := []string{"updated-newest", "created-newest", "updated-old"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lastActivity fallback order = %v, want %v", got, want)
	}
}

// navigationCancellationInputs is a small fixture that reaches every
// context-checked walk in a projection build: input validation, the input
// clone (sources, live entries, every decoration map, pin assignments), pin
// candidates, the duplicate-key merge, pin sections, and the location index.
func navigationCancellationInputs() navigationBuildInputs {
	now := time.Unix(1_700_000_000, 0).UTC()
	row := func(id string, children ...hubcore.TreeNode) hubcore.TreeNode {
		return hubcore.TreeNode{ID: id, Title: id, Kind: "session", State: "idle", UpdatedAt: now, Children: children}
	}
	return navigationBuildInputs{
		GenerationID: "generation",
		Revision:     1,
		Sources: []hubapi.Source{
			{ID: "source-a", Label: "A", Kind: "local", Online: true},
			{ID: "source-b", Label: "B", Kind: "remote", Online: false},
		},
		LiveEntries:     []hubcore.LiveEntry{{SessionID: "session-live-a", Status: "active"}},
		Live:            map[string]bool{"session-live-a": true},
		Renameable:      map[string]bool{"session-live-a": true},
		SessionFavorite: map[string]bool{"session-live-a": true},
		ProjectFavorite: map[string]bool{"project-a": true},
		PinSections:     []hubcore.PinSection{{ID: "pins", Name: "Pins"}, {ID: "other", Name: "Other"}},
		PinAssignments: map[hubcore.ArchiveKey]hubcore.SessionPin{
			hubcore.SessionPinKey("", "session-live-a"): {SessionID: "session-live-a", SectionID: "pins"},
			hubcore.SessionPinKey("", "session-live-b"): {SessionID: "session-live-b", SectionID: "missing"},
		},
		Tree: hubcore.Tree{
			Live: []hubcore.TreeNode{
				row("session-live-a", hubcore.TreeNode{ID: "child-a", Title: "child", Kind: "subagent", State: "idle", UpdatedAt: now}),
				row("session-live-b"),
			},
			NeedsYou: []hubcore.TreeNode{row("session-need-a")},
			Projects: []hubcore.TreeProject{
				{Key: "project-a", Name: "a", Current: []hubcore.TreeNode{row("session-project-a")}},
				{Key: "project-a", Name: "a-two", Current: []hubcore.TreeNode{row("session-project-b")}},
				{Key: "project-run", Name: "run", Current: []hubcore.TreeNode{row("session-run-a")}},
			},
			ArchivedProjects: []hubcore.TreeProject{
				{Key: "project-z", Name: "z", IsArchived: true, Current: []hubcore.TreeNode{row("session-archived-a")}},
			},
		},
	}
}

// A projection build cancelled at any of its context checks must surface the
// cancellation as the build's error: no walk may swallow it and still hand back
// a projection. Sweeping every check count a full build makes — measured
// first, so the test never carries a hand-calibrated flip point — pins that
// property across all of them at once.
func TestNavigationProjectionBuildSurfacesCancellationAtEveryCheck(t *testing.T) {
	t.Parallel()
	inputs := navigationCancellationInputs()
	counting := &cancelAfterChecksContext{Context: context.Background(), limit: math.MaxInt32}
	if _, err := buildNavigationProjection(counting, inputs); err != nil {
		t.Fatalf("uncancelled build: %v", err)
	}
	total := counting.checks.Load()
	if total < 1 {
		t.Fatal("fixture made no context checks; the sweep would prove nothing")
	}
	for limit := int32(1); limit <= total; limit++ {
		_, err := buildNavigationProjection(&cancelAfterChecksContext{Context: context.Background(), limit: limit}, inputs)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("build cancelled at check %d of %d returned %v, want the cancellation surfaced", limit, total, err)
		}
	}
	// One check beyond everything a full build makes must never cancel.
	if _, err := buildNavigationProjection(&cancelAfterChecksContext{Context: context.Background(), limit: total + 1}, inputs); err != nil {
		t.Fatalf("build under a never-reached cancellation limit failed: %v", err)
	}
}

// The section fitter keeps a page under the response byte ceiling by dropping
// whole trailing rows. Every rendered label is already bounded by the
// projector, but State passes through from the source, so rows only a
// misbehaving daemon could send are the shape that reaches the ceiling; the
// fitter must still answer a deterministic leading prefix, never an
// oversized page.
func TestNavigationSectionDropsTrailingRowsWhenOverTheResponseBudget(t *testing.T) {
	t.Parallel()
	rows := make([]hubcore.TreeNode, maxNavigationSectionRows)
	state := strings.Repeat("s", 45_000)
	for index := range rows {
		rows[index] = hubcore.TreeNode{ID: fmt.Sprintf("session-%03d", index), Kind: "session", State: state}
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Live: rows}})
	if err != nil {
		t.Fatal(err)
	}
	page := projection.LivePage(0, maxNavigationSectionRows)
	if !page.Truncated {
		t.Fatal("an over-budget section page is not marked truncated")
	}
	if len(page.Sessions) == 0 || len(page.Sessions) >= len(rows) {
		t.Fatalf("rows=%d of %d, want a non-empty leading prefix", len(page.Sessions), len(rows))
	}
	if got, want := page.Remaining, len(rows)-len(page.Sessions); got != want {
		t.Fatalf("remaining=%d, want the %d dropped rows", got, want)
	}
	for index, row := range page.Sessions {
		if got, want := row.SessionID, fmt.Sprintf("session-%03d", index); got != want {
			t.Fatalf("row %d = %q, want %q: the prefix must keep source order", index, got, want)
		}
	}
	encoded, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > maxNavigationResponseBytes {
		t.Fatalf("fitted section encodes to %d bytes, want at most %d", len(encoded), maxNavigationResponseBytes)
	}
}

// The project detail carries two tiers in one envelope, so its fitter spends
// one node budget across both: the current tier is served first and the
// recent tier inherits whatever budget is left, with every dropped row counted
// in its tier's remaining.
func TestNavigationProjectDetailTruncatesAcrossTiersWhenOverBudget(t *testing.T) {
	t.Parallel()
	rows := func(prefix string) []hubcore.TreeNode {
		rows := make([]hubcore.TreeNode, maxNavigationSectionRows)
		state := strings.Repeat("s", 21_000)
		for index := range rows {
			rows[index] = hubcore.TreeNode{ID: fmt.Sprintf("%s-%03d", prefix, index), Kind: "session", State: state}
		}
		return rows
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Tree: hubcore.Tree{Projects: []hubcore.TreeProject{{
			Key:     "project",
			Name:    "project",
			Current: rows("current"),
			Recent:  rows("recent"),
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	resource, ok := projection.Project("", "project", "")
	if !ok {
		t.Fatal("project missing")
	}
	if !resource.Truncated {
		t.Fatal("an over-budget project detail is not marked truncated")
	}
	served := len(resource.Current.Sessions) + len(resource.Recent.Sessions)
	if served == 0 || served >= 2*maxNavigationSectionRows {
		t.Fatalf("served rows=%d, want a non-empty prefix under both tiers' caps", served)
	}
	if got, want := resource.Current.Remaining+resource.Recent.Remaining, 2*maxNavigationSectionRows-served; got != want {
		t.Fatalf("remaining=%d, want the %d dropped rows", got, want)
	}
	if len(resource.Current.Sessions) < len(resource.Recent.Sessions) {
		t.Fatalf("current=%d recent=%d: the current tier must be served first", len(resource.Current.Sessions), len(resource.Recent.Sessions))
	}
	encoded, err := json.Marshal(resource)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > maxNavigationResponseBytes {
		t.Fatalf("fitted project detail encodes to %d bytes, want at most %d", len(encoded), maxNavigationResponseBytes)
	}
}

// The archived page fitter can cut a subtree in the middle: the row that
// survives keeps its already-admitted children and reports the rest through
// omitted_descendants. Nested forks make the cut land inside a chain, so the
// accounting has to fold whole omitted subtrees, not just count rows.
func TestNavigationArchivedPageReportsPartiallyOmittedForks(t *testing.T) {
	t.Parallel()
	const grandchildren = 120
	// State is the one field the projector passes through unbounded, so it is
	// the lever that pushes the page over the byte budget: 242 nodes of ~12 KB
	// far exceed the 2 MB response ceiling and force a mid-subtree cut.
	grandchild := func(index int) hubcore.TreeNode {
		return hubcore.TreeNode{
			ID:    fmt.Sprintf("fork-%03d", index),
			Title: fmt.Sprintf("fork-%03d", index),
			Kind:  "fork",
			State: strings.Repeat("s", 12_000),
			Children: []hubcore.TreeNode{{
				ID:    fmt.Sprintf("fork-%03d-a", index),
				Title: fmt.Sprintf("fork-%03d-a", index),
				Kind:  "fork",
				State: strings.Repeat("s", 12_000),
			}},
		}
	}
	chain := make([]hubcore.TreeNode, grandchildren)
	for index := range chain {
		chain[index] = grandchild(index)
	}
	root := hubcore.TreeNode{
		ID: "continuation", Title: "continuation", Kind: "session", State: "ended",
		UpdatedAt: time.Unix(200, 0).UTC(),
		Children: []hubcore.TreeNode{{
			ID: "chain", Title: "chain", Kind: "fork",
			State:    strings.Repeat("s", 12_000),
			Children: chain,
		}},
	}
	total := 2 + 2*grandchildren
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Tree: hubcore.Tree{Projects: []hubcore.TreeProject{{
			Key:      "project",
			Name:     "project",
			Archived: []hubcore.TreeNode{root},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	page, err := projection.ArchivedList(t.Context(), navigationArchivedListRequest{Hint: navigationResourceProjects, ProjectKey: "project", Limit: maxNavigationSectionRows})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) != 1 || page.Sessions[0].Ref != "local:continuation" {
		t.Fatalf("archived page rows = %+v, want the single continuation root", page.Sessions)
	}
	forkChain := page.Sessions[0].Children
	if len(forkChain) != 1 || forkChain[0].Ref != "local:chain" {
		t.Fatalf("continuation children = %+v, want the single fork chain", forkChain)
	}
	kept := forkChain[0].Children
	if len(kept) == 0 || len(kept) >= grandchildren {
		t.Fatalf("chain kept %d of %d children, want a partial mid-subtree prefix", len(kept), grandchildren)
	}
	if last := kept[len(kept)-1]; last.OmittedDescendants == 0 {
		t.Fatalf("the last kept grandchild reports %d omitted descendants, want the rest of its own subtree", last.OmittedDescendants)
	}
	assertArchivedForkAccounting(t, page.Sessions, total)
	if size := navigationEncodedSize(page.Sessions); size > maxNavigationResponseBytes {
		t.Fatalf("fitted archived rows encode to %d bytes, want at most %d", size, maxNavigationResponseBytes)
	}
}

// Every refusal a projection read can answer is a structural error or a
// false ok: an unknown section, project, location or kind never falls back to
// a sibling resource, and a pin-section read by its key ID still resolves.
func TestNavigationResourceReadsRefuseUnknownSelectors(t *testing.T) {
	t.Parallel()
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Tree: hubcore.Tree{
			// The pinned row rides a project tier: pin candidates come from
			// the retained pin-candidate rows and project tiers, never from the
			// live section alone.
			Projects: []hubcore.TreeProject{{Key: "project", Name: "project", Current: []hubcore.TreeNode{
				{ID: "session-live", Title: "live", Kind: "session", State: "idle"},
				{ID: "session-project", Title: "row", Kind: "session", State: "idle"},
			}}},
		},
		PinSections: []hubcore.PinSection{{ID: "pins", Name: "Pins"}},
		PinAssignments: map[hubcore.ArchiveKey]hubcore.SessionPin{
			hubcore.SessionPinKey("", "session-live"): {SessionID: "session-live", SectionID: "pins"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func() error{
		"unknown pin section": func() error {
			_, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourcePinSection, SectionID: "missing"})
			return err
		},
		"unknown project": func() error {
			_, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "missing"})
			return err
		},
		"unknown location": func() error {
			_, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourceLocation, ID: "local:missing"})
			return err
		},
		"unknown resource kind": func() error {
			_, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourceKind("bogus")})
			return err
		},
		"unknown catalog": func() error {
			_, err := projection.CatalogPage(navigationResourceKind("bogus"), 0, maxNavigationCatalogRows)
			return err
		},
		"unknown project page key": func() error {
			_, err := projection.ProjectPage("", "missing", "current", 0, maxNavigationSectionRows, "")
			return err
		},
		"unknown project page tier": func() error {
			_, err := projection.ProjectPage("", "project", "bogus", 0, maxNavigationSectionRows, "")
			return err
		},
	} {
		if err := read(); err == nil {
			t.Errorf("%s: read succeeded, want a refusal", name)
		}
	}
	if _, ok := projection.PinSectionPage("missing", 0, maxNavigationSectionRows); ok {
		t.Error("unknown pin section page returned ok")
	}
	if _, ok := projection.Location("local:missing"); ok {
		t.Error("unknown location returned ok")
	}
	if _, ok := projection.Project("", "missing", ""); ok {
		t.Error("unknown project detail returned ok")
	}
	// A project in the active catalog is invisible to a read that names
	// another catalog: a catalog narrows, it never falls through.
	if _, ok := projection.Project(navigationResourceArchivedProjects, "project", ""); ok {
		t.Error("active project answered an archived-catalog read")
	}
	// A pin-section read without its SectionID falls back to the key's ID.
	section, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourcePinSection, ID: "pins"})
	if err != nil {
		t.Fatalf("pin section read by key ID: %v", err)
	}
	rows, ok := section.(hubapi.NavigationSectionResource)
	if !ok || len(rows.Sessions) != 1 || rows.Sessions[0].Ref != "local:session-live" {
		t.Fatalf("pin section by key ID = %#v, want the pinned live row", section)
	}
	// A value outside the revision-stamping switch passes through untouched.
	if got := navigationResourceWithRevision(42, 9); got != any(42) {
		t.Fatalf("revision stamping touched an unknown value: %#v", got)
	}
}

// An alias location is only as good as the ref it is asked for: a malformed
// ref refuses rather than minting a location for an identity no client can
// read back.
func TestNavigationAliasLocationRefusesMalformedRefs(t *testing.T) {
	t.Parallel()
	root := hubapi.NavigationSessionLocation{GenerationID: "generation", Revision: 1, Ref: "local:root", Session: &hubapi.NavigationSessionSummary{Project: "project"}}
	if _, ok := navigationAliasLocation("bad ref", "subagent", root); ok {
		t.Fatal("malformed alias ref produced a location")
	}
}

// A fitted page never answers zero rows while it still owes data: the client
// would treat the empty page as the end of the list.
func TestValidateNavigationPageProgressRejectsEmptyRowsWithRemaining(t *testing.T) {
	t.Parallel()
	err := validateNavigationPageProgress(navigationResourceLive, hubapi.NavigationSectionResource{Remaining: 3})
	if _, ok := errors.AsType[navigationPageProgressInvariantError](err); !ok {
		t.Fatalf("error = %v, want the page progress invariant", err)
	}
}

// The fitting search probes candidate budgets; a probe that fails must fail
// the whole search from whichever loop issued it — the doubling walk up, the
// doubling walk down, and the binary refinement between them.
func TestNavigationFittingBudgetPropagatesProbeErrorsFromEverySearchLoop(t *testing.T) {
	t.Parallel()
	probeFailure := errors.New("probe failed")
	// nodes=8, maxBytes=100, fullBytes=200 lands the first guess at 4.
	counting := func(failAt int32) func(int) (int, error) {
		var calls int32
		return func(int) (int, error) {
			if calls++; calls >= failAt {
				return 0, probeFailure
			}
			return 1, nil // small probes fit; large-budget probes are made to fail instead
		}
	}
	// Second probe: inside the upward doubling loop after the guess fits.
	if _, err := navigationFittingBudget(8, 100, 200, counting(2)); !errors.Is(err, probeFailure) {
		t.Fatalf("upward loop error = %v, want the probe's error", err)
	}
	// nodes=8, maxBytes=100, fullBytes=400 lands the first guess at 2, which
	// does not fit; the second probe runs inside the downward doubling loop.
	var calls int32
	nothingFitsUntil := func(int) (int, error) {
		if calls++; calls >= 2 {
			return 0, probeFailure
		}
		return 101, nil
	}
	if _, err := navigationFittingBudget(8, 100, 400, nothingFitsUntil); !errors.Is(err, probeFailure) {
		t.Fatalf("downward loop error = %v, want the probe's error", err)
	}
	// Fourth probe: the upward loop converged (guess 4, then 5, then 7) and the
	// binary refinement probes the middle next.
	if _, err := navigationFittingBudget(8, 100, 200, counting(4)); !errors.Is(err, probeFailure) {
		t.Fatalf("binary search error = %v, want the probe's error", err)
	}
}

// Pin rows inside one section keep a total order: recency first, then the
// canonical ref, then the bare ID — so two rows that share an instant and a
// ref still order by ID instead of racing on sort stability.
func TestNavigationPinSectionRowsOrderByUpdateThenRefThenID(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	rows := []hubcore.TreeNode{
		{ID: "b", Ref: "local:same", Title: "b", Kind: "session", State: "idle", UpdatedAt: now},
		{ID: "a", Ref: "local:same", Title: "a", Kind: "session", State: "idle", UpdatedAt: now},
		{ID: "old", Ref: "local:old", Title: "old", Kind: "session", State: "idle", UpdatedAt: now.Add(-time.Hour)},
		{ID: "newest", Ref: "local:newest", Title: "newest", Kind: "session", State: "idle", UpdatedAt: now.Add(time.Hour)},
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation",
		Tree:         hubcore.Tree{Projects: []hubcore.TreeProject{{Key: "project", Name: "project", Current: rows}}},
		PinSections:  []hubcore.PinSection{{ID: "pins", Name: "Pins"}},
		// The assignment is keyed by the (source, session id) pair a row's
		// canonical ref spells, so the two rows sharing a ref share one pin.
		PinAssignments: map[hubcore.ArchiveKey]hubcore.SessionPin{
			hubcore.SessionPinKey("local", "same"):   {SectionID: "pins"},
			hubcore.SessionPinKey("local", "old"):    {SectionID: "pins"},
			hubcore.SessionPinKey("local", "newest"): {SectionID: "pins"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	page, ok := projection.PinSectionPage("pins", 0, maxNavigationSectionRows)
	if !ok {
		t.Fatal("pin section missing")
	}
	var gotRefs []string
	for _, row := range page.Sessions {
		gotRefs = append(gotRefs, row.Ref)
	}
	if want := []string{"local:newest", "local:same", "local:same", "local:old"}; !slices.Equal(gotRefs, want) {
		t.Fatalf("pin order = %v, want %v", gotRefs, want)
	}
	// Two rows that share an instant and a ref differ only in their bare IDs;
	// the wire summary cannot tell them apart, so the tiebreak is pinned on
	// the section's own rows.
	var section *navigationPinSection
	for index := range projection.pinSections {
		if projection.pinSections[index].id == "pins" {
			section = &projection.pinSections[index]
		}
	}
	if section == nil {
		t.Fatal("pin section missing from the projection")
	}
	var gotIDs []string
	for _, row := range section.rows {
		gotIDs = append(gotIDs, row.ID)
	}
	if want := []string{"newest", "a", "b", "old"}; !slices.Equal(gotIDs, want) {
		t.Fatalf("pin row order = %v, want %v", gotIDs, want)
	}
}

// Cloning navigation inputs must own every decoration map, so a later roster
// or favorites refresh cannot rewrite a projection built from an earlier
// capture.
func TestCloneNavigationInputsOwnsDecorationMaps(t *testing.T) {
	t.Parallel()
	inputs := navigationBuildInputs{
		GenerationID:    "generation",
		Sources:         []hubapi.Source{{ID: "source", Label: "before", Kind: "local"}},
		Live:            map[string]bool{"session-a": true},
		Renameable:      map[string]bool{"session-a": true},
		SessionFavorite: map[string]bool{"session-a": true},
		ProjectFavorite: map[string]bool{"project-a": true},
		PinSections:     []hubcore.PinSection{{ID: "pins", Name: "Pins"}},
		PinAssignments: map[hubcore.ArchiveKey]hubcore.SessionPin{
			hubcore.SessionPinKey("", "session-a"): {SessionID: "session-a", SectionID: "pins"},
		},
	}
	clone, err := cloneNavigationInputs(t.Context(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	inputs.Sources[0].Label = "after"
	delete(inputs.Live, "session-a")
	delete(inputs.Renameable, "session-a")
	delete(inputs.SessionFavorite, "session-a")
	delete(inputs.ProjectFavorite, "project-a")
	inputs.PinSections[0].Name = "After"
	delete(inputs.PinAssignments, hubcore.SessionPinKey("", "session-a"))
	if clone.Sources[0].Label != "before" {
		t.Fatal("clone shares the sources slice with its input")
	}
	if !clone.Live["session-a"] || !clone.Renameable["session-a"] || !clone.SessionFavorite["session-a"] || !clone.ProjectFavorite["project-a"] {
		t.Fatal("clone shares a decoration map with its input")
	}
	if clone.PinSections[0].Name != "Pins" {
		t.Fatal("clone shares the pin sections slice with its input")
	}
	if _, ok := clone.PinAssignments[hubcore.SessionPinKey("", "session-a")]; !ok {
		t.Fatal("clone shares the pin assignment map with its input")
	}
}

// The projector's own row limit and tier lookup are the inner guards under
// every page: more rows than the limit mark the traversal truncated, and a
// tier the tree cannot name yields an empty page rather than a panic.
func TestNavigationProjectorCapsRowsAndUnknownTiers(t *testing.T) {
	t.Parallel()
	rows := []hubcore.TreeNode{
		{ID: "session-a", Kind: "session", State: "idle"},
		{ID: "session-b", Kind: "session", State: "idle"},
		{ID: "session-c", Kind: "session", State: "idle"},
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Live: rows}})
	if err != nil {
		t.Fatal(err)
	}
	projector := navigationProjector{projection: projection}
	served := projector.projectNodes(rows, 2)
	if len(served) != 2 || !projector.truncated {
		t.Fatalf("rows=%d truncated=%v, want 2 rows and the truncation mark", len(served), projector.truncated)
	}
	empty, remaining := projector.projectTier(hubcore.TreeProject{Key: "project", Current: rows}, "bogus", 0, maxNavigationSectionRows, "")
	if len(empty) != 0 || remaining != 0 {
		t.Fatalf("unknown tier served %d rows with %d remaining, want an empty page", len(empty), remaining)
	}
}

func idleSummarySession(title string) hubcore.TreeNode {
	return hubcore.TreeNode{ID: "session-" + title, Title: title, Kind: "session", State: "idle"}
}

// The hub cuts the last agent message to one line at the wire's bound and
// omits the field when the session has no message.
func TestNavigationRowsCarryTheLastMessage(t *testing.T) {
	finished := idleSummarySession("finished")
	finished.LastMessage = "Three layouts are ready for review. I recommend B."
	multiline := idleSummarySession("wide")
	multiline.LastMessage = "## Summary\n\n" + strings.Repeat("It keeps the project first. ", 20)
	silent := idleSummarySession("silent")
	rows := liveNavigationRows(t, []hubcore.TreeNode{finished, multiline, silent})
	if got, want := string(navigationSummaryJSONFields(t, rows[finished.ID])["last_message"]), `"Three layouts are ready for review. I recommend B."`; got != want {
		t.Fatalf("finished row last_message on the wire = %s, want %s", got, want)
	}
	wide := rows[multiline.ID].LastMessage
	if !strings.HasPrefix(wide, "## Summary It keeps the project first.") || strings.ContainsAny(wide, "\r\n") ||
		utf8.RuneCountInString(wide) > appwire.MaxMessageExcerptRunes {
		t.Fatalf("wide row last message = %q, want one line cut to %d runes", wide, appwire.MaxMessageExcerptRunes)
	}
	if message, carried := navigationSummaryJSONFields(t, rows[silent.ID])["last_message"]; carried {
		t.Fatalf("a row with no message carries %s", message)
	}
}

// The hub schema holds a row's last message to the excerpt the projector's cut
// yields: one trimmed line of valid UTF-8 within the bound.
func TestNavigationSchemaBoundsTheLastMessage(t *testing.T) {
	session := navigationSchemaSession("local:schema-session", "schema-session")
	session.LastMessage = strings.Repeat("é", appwire.MaxMessageExcerptRunes)
	if !navigationSessionValueValid(session) {
		t.Fatal("a last message at its bound was refused")
	}
	for name, message := range map[string]string{
		"past its bound":  strings.Repeat("é", appwire.MaxMessageExcerptRunes+1),
		"a line break":    "Three layouts\nare ready.",
		"a leading space": " Three layouts are ready.",
		"invalid UTF-8":   "ready\xff",
	} {
		session.LastMessage = message
		if navigationSessionValueValid(session) {
			t.Errorf("a last message with %s was accepted", name)
		}
	}
}

// Rows use model/list's family name for dated snapshots, bound long names,
// and omit the field for sessions without a model.
func TestNavigationRowsCarryTheModelName(t *testing.T) {
	gpt := idleSummarySession("gpt")
	gpt.Model = "gpt-5.6"
	dated := idleSummarySession("dated")
	dated.Model = "claude-opus-4-7-20260101"
	long := idleSummarySession("long")
	long.Model = strings.Repeat("m", maxNavigationLabelRunes+40)
	unknown := idleSummarySession("unknown")
	rows := liveNavigationRows(t, []hubcore.TreeNode{gpt, dated, long, unknown})
	if got, want := string(navigationSummaryJSONFields(t, rows[gpt.ID])["model_name"]), `"Gpt 5.6"`; got != want {
		t.Fatalf("model_name on the wire = %s, want %s", got, want)
	}
	if got, want := rows[dated.ID].ModelName, prettifyModelDisplayName(dated.Model); got != want || got != "Claude Opus 4 7" {
		t.Fatalf("dated model name = %q, want the picker's %q", got, want)
	}
	if got := utf8.RuneCountInString(rows[long.ID].ModelName); got != maxNavigationLabelRunes {
		t.Fatalf("long model name has %d runes, want the %d-rune label bound", got, maxNavigationLabelRunes)
	}
	if name, carried := navigationSummaryJSONFields(t, rows[unknown.ID])["model_name"]; carried {
		t.Fatalf("a row with no model carries %s", name)
	}
}

// The hub schema holds a row's model name to the label bound the projector
// cuts it to.
func TestNavigationSchemaBoundsTheModelName(t *testing.T) {
	session := navigationSchemaSession("local:schema-session", "schema-session")
	session.ModelName = strings.Repeat("é", maxNavigationLabelRunes)
	if !navigationSessionValueValid(session) {
		t.Fatal("a model name at its bound was refused")
	}
	session.ModelName = strings.Repeat("é", maxNavigationLabelRunes+1)
	if navigationSessionValueValid(session) {
		t.Fatal("a model name past its bound was accepted")
	}
}

// A root's row carries its whole tree's tally though subagents have no rows:
// the tally is the daemon's count, not the rows' (S3, Review Focus 5). A root
// with no subagents carries no key.
func TestNavigationRowsCarryTheWholeTreesSubagentTally(t *testing.T) {
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{
		{ID: "01ROOT", CreatedAt: now.Add(-time.Hour), UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
		{ID: "01QUIET", CreatedAt: now.Add(-time.Hour), UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}},
	}
	var childIDs []string
	for i := range 60 {
		childID := fmt.Sprintf("01CHILD%02d", i)
		childIDs = append(childIDs, childID)
		metas = append(metas, schema.SessionMeta{
			ID: childID, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Duration(i) * time.Second),
			ParentSessionID: "01ROOT", IsSubagent: true, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"},
		})
	}
	tally := appwire.SubagentTally{Running: 2, Failed: 1, Done: 57}
	live := []hubcore.LiveEntry{
		{PID: 1, SessionID: "01ROOT", Status: appwire.ThreadStatusActive, RunningSubagentIDs: childIDs, Subagents: tally},
		{PID: 2, SessionID: "01QUIET", Status: appwire.ThreadStatusIdle},
	}
	rows := liveNavigationRows(t, buildTreeAtResolved(metas, live, nil, now).Live)
	root := rows["01ROOT"]
	if len(root.Children) != 0 {
		t.Fatalf("root row carries %d children, want none: subagents have no rows", len(root.Children))
	}
	if want := (hubapi.NavigationSubagentTally{Running: 2, Failed: 1, Done: 57}); root.Subagents == nil || *root.Subagents != want {
		t.Fatalf("root tally = %+v, want %+v", root.Subagents, want)
	}
	if _, present := navigationSummaryJSONFields(t, rows["01QUIET"])["subagents"]; present {
		t.Fatal("a root with no subagents carries the subagents key")
	}
}

// A tally the schema would refuse, which only a malformed daemon answer can
// carry, is dropped from the row instead of failing the whole resource.
func TestNavigationRowsDropAMalformedSubagentTally(t *testing.T) {
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	metas := []schema.SessionMeta{{ID: "01ROOT", CreatedAt: now.Add(-time.Hour), UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}}}
	live := []hubcore.LiveEntry{{PID: 1, SessionID: "01ROOT", Status: appwire.ThreadStatusActive, Subagents: appwire.SubagentTally{Running: 2, Failed: -1}}}
	if root, listed := liveNavigationRows(t, buildTreeAtResolved(metas, live, nil, now).Live)["01ROOT"]; !listed || root.Subagents != nil {
		t.Fatalf("root row = %+v (listed %v), want it listed with no tally", root, listed)
	}
}

// The hub schema refuses a tally the codec would refuse.
func TestNavigationSchemaRefusesANegativeSubagentCount(t *testing.T) {
	session := navigationSchemaSession("local:schema-session", "schema-session")
	session.Subagents = &hubapi.NavigationSubagentTally{Running: 1}
	if !navigationSessionValueValid(session) {
		t.Fatal("a valid tally was refused")
	}
	session.Subagents = &hubapi.NavigationSubagentTally{Failed: -1}
	if navigationSessionValueValid(session) {
		t.Fatal("a negative subagent count was accepted")
	}
	session.Subagents = &hubapi.NavigationSubagentTally{Done: int(maxNavigationSafeInteger)}
	if !navigationSessionValueValid(session) {
		t.Fatal("a count at the largest safe integer was refused")
	}
	session.Subagents = &hubapi.NavigationSubagentTally{Done: int(maxNavigationSafeInteger) + 1}
	if navigationSessionValueValid(session) {
		t.Fatal("a count past the largest safe integer was accepted")
	}
}

// A cloned summary owns its tally: a row handed to one reader cannot change
// another's.
func TestCloneNavigationSummaryOwnsTheSubagentTally(t *testing.T) {
	original := hubapi.NavigationSessionSummary{Subagents: &hubapi.NavigationSubagentTally{Running: 1, Failed: 2, Done: 3}}
	clone := cloneNavigationSummary(original)
	original.Subagents.Failed = 9
	if clone.Subagents == nil || *clone.Subagents != (hubapi.NavigationSubagentTally{Running: 1, Failed: 2, Done: 3}) {
		t.Fatalf("clone tally = %+v, want its own copy", clone.Subagents)
	}
}

// liveNavigationRows projects rows onto the Live section and returns them by session
// ID, after proving the section passes the hub's own schema.
func liveNavigationRows(t *testing.T, rows []hubcore.TreeNode) map[string]hubapi.NavigationSessionSummary {
	t.Helper()
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Revision: 1, Tree: hubcore.Tree{Live: rows}})
	if err != nil {
		t.Fatal(err)
	}
	key := navigationResourceKey{Kind: navigationResourceLive, Limit: 50}
	section := projection.LivePage(0, 50)
	if _, err := normalizeNavigationResource(key, section); err != nil {
		t.Fatalf("live section rejected by the hub schema: %v", err)
	}
	out := make(map[string]hubapi.NavigationSessionSummary, len(section.Sessions))
	for _, row := range section.Sessions {
		out[row.SessionID] = row
	}
	return out
}

// A live session's task-list progress reaches its row as the facts the task
// line shows (S13a, "Task 4 of 7 · Fix the settle/drain race"): the counts,
// and the first task in progress cut to the label bound. A session with an
// empty list, or whose daemon cannot read its task state, carries no tasks
// record at all.
func TestNavigationProjectionCarriesTaskProgress(t *testing.T) {
	long := strings.Repeat("é", maxNavigationLabelRunes+10)
	rows := liveNavigationRows(t, []hubcore.TreeNode{
		{ID: "session-planned", Title: "planned", Kind: "session", State: "active", Tasks: &appwire.TaskAggregate{
			Total: 7, Done: 2, Cancelled: 1, Remaining: 4, Current: &appwire.TaskSummary{ID: 4, Description: "Fix the settle/drain race"},
		}},
		{ID: "session-between", Title: "between tasks", Kind: "session", State: "idle", Tasks: &appwire.TaskAggregate{Total: 2, Done: 1, Remaining: 1}},
		{ID: "session-long", Title: "long task", Kind: "session", State: "active", Tasks: &appwire.TaskAggregate{
			Total: 1, Remaining: 1, Current: &appwire.TaskSummary{ID: 1, Description: long},
		}},
		{ID: "session-empty", Title: "empty list", Kind: "session", State: "idle", Tasks: &appwire.TaskAggregate{}},
		{ID: "session-unknown", Title: "unknown", Kind: "session", State: "idle"},
	})

	want := map[string]*hubapi.NavigationTaskProgress{
		"session-planned": {Total: 7, Done: 2, Cancelled: 1, CurrentID: 4, Current: "Fix the settle/drain race"},
		"session-between": {Total: 2, Done: 1},
		"session-empty":   nil,
		"session-unknown": nil,
	}
	for id, tasks := range want {
		if got := rows[id].Tasks; !reflect.DeepEqual(got, tasks) {
			t.Errorf("%s tasks = %+v, want %+v", id, got, tasks)
		}
	}
	cut := rows["session-long"].Tasks
	if cut == nil || cut.CurrentID != 1 || utf8.RuneCountInString(cut.Current) != maxNavigationLabelRunes || !strings.HasSuffix(cut.Current, "…") {
		t.Fatalf("long current task = %+v, want it cut to %d runes", cut, maxNavigationLabelRunes)
	}

	planned := navigationSummaryJSONFields(t, rows["session-planned"])
	if got, want := string(planned["tasks"]), `{"total":7,"done":2,"cancelled":1,"current_id":4,"current":"Fix the settle/drain race"}`; got != want {
		t.Errorf("planned row tasks on the wire = %s, want %s", got, want)
	}
	for _, id := range []string{"session-empty", "session-unknown"} {
		if tasks, ok := navigationSummaryJSONFields(t, rows[id])["tasks"]; ok {
			t.Errorf("%s row carries tasks %s on the wire, want no tasks key", id, tasks)
		}
	}
}

// A daemon aggregate the schema would refuse is dropped from its row rather
// than carried: one invalid summary would make the whole resource, every other
// row in it included, unreadable. The row itself stays listed.
func TestNavigationProjectionDropsTaskProgressTheSchemaRefuses(t *testing.T) {
	rows := liveNavigationRows(t, []hubcore.TreeNode{
		{ID: "session-oversettled", Title: "oversettled", Kind: "session", State: "active", Tasks: &appwire.TaskAggregate{Total: 2, Done: 2, Cancelled: 1}},
		{ID: "session-negative", Title: "negative", Kind: "session", State: "active", Tasks: &appwire.TaskAggregate{Total: 3, Done: -1}},
		{ID: "session-valid", Title: "valid", Kind: "session", State: "active", Tasks: &appwire.TaskAggregate{Total: 3, Done: 1, Remaining: 2}},
	})
	for _, id := range []string{"session-oversettled", "session-negative"} {
		row, listed := rows[id]
		if !listed || row.Tasks != nil {
			t.Errorf("%s = %+v (listed %v), want the row listed without its task progress", id, row.Tasks, listed)
		}
	}
	if got, want := rows["session-valid"].Tasks, (&hubapi.NavigationTaskProgress{Total: 3, Done: 1}); !reflect.DeepEqual(got, want) {
		t.Errorf("valid row tasks = %+v, want %+v", got, want)
	}
}

// The byte-budget fitter and the location index work on clones of a summary,
// so a clone must own its task progress.
func TestCloneNavigationSummaryOwnsTaskProgress(t *testing.T) {
	original := hubapi.NavigationSessionSummary{Tasks: &hubapi.NavigationTaskProgress{Total: 2, Done: 1, CurrentID: 2, Current: "second"}}
	clone := cloneNavigationSummary(original)
	original.Tasks.Current = "mutated"
	original.Tasks.Done = 2
	if clone.Tasks == nil || clone.Tasks.Current != "second" || clone.Tasks.Done != 1 {
		t.Fatalf("clone task progress = %+v, want its own copy", clone.Tasks)
	}
}

// navigationManagerPageFixture builds a real hubcore tree with 50 active
// workers and a live idle Project Manager that starts last in Live order.
func navigationManagerPageFixture(t *testing.T, now time.Time) (hubcore.Tree, map[string]bool, []string) {
	t.Helper()
	const workerCount = 50
	metas := make([]schema.SessionMeta, 0, workerCount+1)
	live := make([]hubcore.LiveEntry, 0, workerCount+1)
	workerIDs := make([]string, 0, workerCount)
	managerAt := now.Add(-52 * time.Minute)
	metas = append(metas, schema.SessionMeta{ID: "project-manager", Name: "Project Manager", CreatedAt: managerAt, UpdatedAt: managerAt, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}})
	live = append(live, hubcore.LiveEntry{SessionID: "project-manager", Status: "idle", Manager: true, ProjectManager: true, Entry: rendezvous.Entry{SessionID: "project-manager", StartedAt: managerAt}})
	for index := range workerCount {
		id := fmt.Sprintf("worker-%02d", index+1)
		workerIDs = append(workerIDs, id)
		at := now.Add(-time.Duration(index+1) * time.Minute)
		metas = append(metas, schema.SessionMeta{ID: id, Name: id, CreatedAt: at, UpdatedAt: at, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}})
		live = append(live, hubcore.LiveEntry{SessionID: id, Status: "active", Entry: rendezvous.Entry{SessionID: id, StartedAt: at}})
	}
	tree := hubcore.BuildTreeAt(metas, live, nil, now, map[string]identifier.Project{"/w": {ID: "project", CanonicalPath: "/w"}})
	inputs := navigationBuildInputsFromTreeSnapshot("generation", 1, tree, nil, hubapi.AttentionSummary{}, live, nil, nil, nil, nil, nil)
	return tree, inputs.Live, append([]string{"project-manager"}, workerIDs...)
}

// The real tree's 50 active workers page ahead of one idle live Project
// Manager before priority. Afterwards the manager leads page one, worker-50
// moves to page two, each class keeps its order, and the input stays intact.
func TestNavigationLiveProjectManagerLeadsPages(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	tree, liveIDs, want := navigationManagerPageFixture(t, now)
	workerIDs := want[1:]
	beforeLive := navigationTreeNodeIDs(tree.Live)
	if !slices.Equal(beforeLive, append(slices.Clone(workerIDs), "project-manager")) {
		t.Fatalf("Live precondition order = %v, want 50 workers then project-manager", beforeLive)
	}
	for _, row := range tree.Live[:len(workerIDs)] {
		if row.State != "active" {
			t.Fatalf("Live precondition worker %s state = %q, want active", row.ID, row.State)
		}
	}
	if lead := tree.Live[len(workerIDs)]; lead.ID != "project-manager" || lead.State != "idle" || !lead.Manager || !lead.ProjectManager {
		t.Fatalf("Live precondition last row = %+v, want live idle Project Manager", lead)
	}
	projectRows, _ := tree.Projects[0].TierRows("current")
	beforeProject := navigationTreeNodeIDs(projectRows)
	inputs := navigationBuildInputs{
		GenerationID: "generation", Revision: 1, Tree: tree, Live: liveIDs,
		PinSections:    []hubcore.PinSection{{ID: "pins", Name: "Pins", MemberCount: len(want)}},
		PinAssignments: make(map[hubcore.ArchiveKey]hubcore.SessionPin, len(want)),
	}
	for _, row := range tree.Live {
		inputs.PinAssignments[hubcore.SessionPinKey("", row.ID)] = hubcore.SessionPin{SessionID: row.ID, SectionID: "pins"}
	}
	projection, err := buildNavigationProjection(t.Context(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	requirePrioritizedPages(t, want, func(offset uint32) (hubapi.NavigationArray[hubapi.NavigationSessionSummary], int) {
		page := projection.LivePage(offset, maxNavigationSectionRows)
		return page.Sessions, page.Remaining
	})
	requirePrioritizedPages(t, want, func(offset uint32) (hubapi.NavigationArray[hubapi.NavigationSessionSummary], int) {
		page, ok := projection.PinSectionPage("pins", offset, maxNavigationSectionRows)
		if !ok {
			t.Fatal(`pin section "pins" is missing`)
		}
		return page.Sessions, page.Remaining
	})
	projectKey := tree.Projects[0].Key
	for _, sortKey := range []string{"", "lastActivity"} {
		requirePrioritizedPages(t, want, func(offset uint32) (hubapi.NavigationArray[hubapi.NavigationSessionSummary], int) {
			page, err := projection.ProjectPage("", projectKey, "current", offset, maxNavigationSectionRows, sortKey)
			if err != nil {
				t.Fatal(err)
			}
			return page.Sessions, page.Remaining
		})
	}
	if got := navigationTreeNodeIDs(tree.Live); !slices.Equal(got, beforeLive) {
		t.Fatalf("input Live order changed: %v, want %v", got, beforeLive)
	}
	afterProject, _ := tree.Projects[0].TierRows("current")
	if got := navigationTreeNodeIDs(afterProject); !slices.Equal(got, beforeProject) {
		t.Fatalf("input project tier changed: %v, want %v", got, beforeProject)
	}
}

// Real hubcore Needs you ordering places failure, blocked and warning rows
// ahead of a warning Project Manager; navigation puts the manager first and
// keeps the alert order behind it.
func TestNavigationLiveProjectManagerLeadsNeedsYou(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0).UTC()
	live := []hubcore.LiveEntry{
		{SessionID: "project-manager", Status: "warning", Manager: true, ProjectManager: true, Entry: rendezvous.Entry{SessionID: "project-manager", StartedAt: now.Add(-time.Hour)}},
		{SessionID: "failure", Status: "errored", Entry: rendezvous.Entry{SessionID: "failure", StartedAt: now.Add(-4 * time.Hour)}},
		{SessionID: "blocked", Status: "awaiting", PendingAsk: true, Entry: rendezvous.Entry{SessionID: "blocked", StartedAt: now.Add(-3 * time.Hour)}},
		{SessionID: "warning", Status: "warning", Entry: rendezvous.Entry{SessionID: "warning", StartedAt: now.Add(-2 * time.Hour)}},
	}
	tree := hubcore.BuildTreeAt(nil, live, nil, now, nil)
	rows := tree.NeedsYou
	before := navigationTreeNodeIDs(rows)
	if len(rows) != 4 || rows[0].State != "errored" || rows[1].State != "awaiting" || !rows[1].AskPending || rows[2].State != "warning" || rows[3].State != "warning" || !rows[3].Manager || !rows[3].ProjectManager || !slices.Equal(before, []string{"failure", "blocked", "warning", "project-manager"}) {
		t.Fatalf("NeedsYou precondition = %+v, want failure, blocked, warning and live warning Project Manager", rows)
	}
	inputs := navigationBuildInputsFromTreeSnapshot("generation", 1, tree, nil, hubapi.AttentionSummary{}, live, nil, nil, nil, nil, nil)
	projection, err := buildNavigationProjection(t.Context(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	first := projection.NeedsYouPage(0, 3)
	second := projection.NeedsYouPage(3, 3)
	got := append(navigationPageSessionIDs(first.Sessions), navigationPageSessionIDs(second.Sessions)...)
	if want := []string{"project-manager", "failure", "blocked", "warning"}; !slices.Equal(got, want) || first.Remaining != 1 || second.Remaining != 0 {
		t.Fatalf("NeedsYou pages = %v remaining %d/%d, want %v remaining 1/0", got, first.Remaining, second.Remaining, want)
	}
	if got := navigationTreeNodeIDs(tree.NeedsYou); !slices.Equal(got, before) {
		t.Fatalf("NeedsYou alert order changed: %v, want %v", got, before)
	}
}

// Multiple live Project Managers keep the chosen date order among themselves
// and ordinary rows keep it among themselves. Past, ended, global and
// project-manager-only rows stay in the ordinary class; two groups sharing a
// key exercise the merged project Recent tier.
func TestNavigationLiveProjectManagerPriorityAndSortOrder(t *testing.T) {
	t.Parallel()
	at := time.Unix(1_700_000_000, 0).UTC()
	row := func(id, ref, state string, manager, projectManager bool, createdAgo, updatedAgo time.Duration) hubcore.TreeNode {
		return hubcore.TreeNode{
			ID: id, Ref: ref, Title: id, Project: "p", Kind: "session", State: state,
			Manager: manager, ProjectManager: projectManager,
			CreatedAt: at.Add(-createdAgo), UpdatedAt: at.Add(-updatedAgo),
		}
	}
	rows := []hubcore.TreeNode{
		row("worker-newest", "", "idle", false, false, time.Minute, 6*time.Minute),
		row("pm-by-id", "", "idle", true, true, 2*time.Minute, 5*time.Minute),
		row("global-manager", "", "active", true, false, 3*time.Minute, 4*time.Minute),
		row("ended-project-manager", "", "ended", true, true, 4*time.Minute, 3*time.Minute),
		row("past-project-manager", "", "idle", true, true, 5*time.Minute, 2*time.Minute),
		row("pm-by-ref", "local:pm-by-ref", "idle", true, true, 6*time.Minute, time.Minute),
		row("project-manager-only", "", "idle", false, true, 7*time.Minute, 7*time.Minute),
		row("worker-oldest", "", "idle", false, false, 8*time.Minute, 8*time.Minute),
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation", Revision: 1,
		Tree: hubcore.Tree{Projects: []hubcore.TreeProject{{Key: "p", Name: "p", Recent: rows[:4]}, {Key: "p", Name: "p", Recent: rows[4:]}}},
		Live: map[string]bool{"worker-newest": true, "pm-by-id": true, "global-manager": true, "ended-project-manager": true, "local:pm-by-ref": true, "project-manager-only": true, "worker-oldest": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		name    string
		sortKey string
		want    []string
	}{
		{
			name:    "newest_created",
			sortKey: "",
			want:    []string{"pm-by-id", "pm-by-ref", "worker-newest", "global-manager", "ended-project-manager", "past-project-manager", "project-manager-only", "worker-oldest"},
		},
		{
			name:    "recent_activity",
			sortKey: "lastActivity",
			want:    []string{"pm-by-ref", "pm-by-id", "past-project-manager", "ended-project-manager", "global-manager", "worker-newest", "project-manager-only", "worker-oldest"},
		},
	} {
		page, err := projection.ProjectPage(navigationResourceProjects, "p", "recent", 0, 50, testCase.sortKey)
		if err != nil {
			t.Fatal(err)
		}
		if got := navigationPageSessionIDs(page.Sessions); !slices.Equal(got, testCase.want) {
			t.Fatalf("%s merged project order = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func requirePrioritizedPages(t *testing.T, want []string, fetch func(offset uint32) (hubapi.NavigationArray[hubapi.NavigationSessionSummary], int)) {
	t.Helper()
	if len(want) != maxNavigationSectionRows+1 {
		t.Fatalf("fixture has %d rows, want %d", len(want), maxNavigationSectionRows+1)
	}
	first, firstRemaining := fetch(0)
	second, secondRemaining := fetch(maxNavigationSectionRows)
	gotFirst, gotSecond := navigationPageSessionIDs(first), navigationPageSessionIDs(second)
	if !slices.Equal(gotFirst, want[:maxNavigationSectionRows]) || !slices.Equal(gotSecond, want[maxNavigationSectionRows:]) || firstRemaining != 1 || secondRemaining != 0 {
		t.Fatalf("pages = %v + %v remaining %d + %d, want %v + %v remaining 1 + 0", gotFirst, gotSecond, firstRemaining, secondRemaining, want[:maxNavigationSectionRows], want[maxNavigationSectionRows:])
	}
}

func navigationPageSessionIDs(page hubapi.NavigationArray[hubapi.NavigationSessionSummary]) []string {
	out := make([]string, len(page))
	for index, row := range page {
		out[index] = row.SessionID
	}
	return out
}

func navigationTreeNodeIDs(rows []hubcore.TreeNode) []string {
	out := make([]string, len(rows))
	for index, row := range rows {
		out[index] = row.ID
	}
	return out
}
