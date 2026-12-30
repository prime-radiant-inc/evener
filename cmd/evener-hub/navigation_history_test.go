package hub

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/hubapi"
)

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
