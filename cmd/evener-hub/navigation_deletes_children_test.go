package hub

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
)

// deletingSession returns the navigation row and location for a past session,
// asserting the project listing and the deep link agree on the delete scope.
func deletingSession(t *testing.T, projection navigationProjection, ref string) hubapi.NavigationSessionSummary {
	t.Helper()
	location, ok := projection.Location(ref)
	if !ok || location.Session == nil {
		t.Fatalf("no location for %q", ref)
	}
	project, ok := projection.Project("", location.ProjectKey, "")
	if !ok {
		t.Fatalf("no project %q for %q", location.ProjectKey, ref)
	}
	rows := append(append([]hubapi.NavigationSessionSummary{}, project.Current.Sessions...), project.Recent.Sessions...)
	for _, row := range rows {
		if row.Ref == ref {
			return row
		}
	}
	t.Fatalf("project %q does not list %q", location.ProjectKey, ref)
	return hubapi.NavigationSessionSummary{}
}

// A single-session delete expands to the whole tree only for an ACP root with
// delegated children. Every other row deletes just itself: an ACP root without
// children, a native root (its native subagents are retained), and an ACP child.
func TestNavigationDeletesChildrenScope(t *testing.T) {
	now := time.Now()
	delegated := func(id string, parent string) schema.SessionMeta {
		return schema.SessionMeta{ID: id, IsSubagent: true, ParentSessionID: parent, JobTreeRootSessionID: parent, ACPHarness: "fixture", CreatedAt: now, UpdatedAt: now}
	}
	past := hubcore.NewPastIndex("")
	past.SeedForTest([]schema.SessionMeta{
		{ID: "acp-root", ACPHarness: "fixture", CreatedAt: now, UpdatedAt: now},
		delegated("acp-child", "acp-root"),
		{ID: "acp-alone", ACPHarness: "fixture", CreatedAt: now, UpdatedAt: now},
		{ID: "native-root", CreatedAt: now, UpdatedAt: now},
		{ID: "native-child", IsSubagent: true, ParentSessionID: "native-root", CreatedAt: now, UpdatedAt: now},
	})
	web := NewWebServer(hubcore.WebConfig{Past: past})
	captured, err := (webNavigationSource{web: web}).Capture(t.Context(), "generation", now)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	projection, err := buildNavigationProjection(t.Context(), captured.Inputs)
	if err != nil {
		t.Fatalf("buildNavigationProjection: %v", err)
	}

	for _, fixture := range []struct {
		ref  string
		want bool
	}{
		{ref: "local:acp-root", want: true},
		{ref: "local:acp-alone", want: false},
		{ref: "local:native-root", want: false},
	} {
		listed := deletingSession(t, projection, fixture.ref)
		location, _ := projection.Location(fixture.ref)
		for name, got := range map[string]bool{"listing": listed.DeletesChildren, "location": location.Session.DeletesChildren} {
			if got != fixture.want {
				t.Errorf("%s %s deletes_children = %v, want %v", name, fixture.ref, got, fixture.want)
			}
		}
	}

	// A delegate never gets a top-level row of its own, so pin its exclusion
	// where the delete scope is decided.
	if ids := deletedSessionChildIDs(past.All()); ids["acp-child"] || ids["native-child"] {
		t.Errorf("a delegate is marked as deleting children: %v", ids)
	}
}
