package hub

import (
	"encoding/json"
	"fmt"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/hubapi"
)

func testNavigationVersion(revision uint64) appwire.NavigationReadBase {
	return appwire.NavigationReadBase{GenerationID: "g", Revision: revision, ETag: fmt.Sprintf("tag-%d", revision)}
}

func testNavigationSnapshot(t *testing.T, key navigationResourceKey, revision uint64, children map[string][]string) hubapi.NavigationSnapshot {
	t.Helper()
	rows := func(ids []string) hubapi.NavigationArray[hubapi.NavigationSessionSummary] {
		out := make(hubapi.NavigationArray[hubapi.NavigationSessionSummary], 0, len(ids))
		for _, id := range ids {
			out = append(out, navigationSchemaSession("local:"+id, id))
		}
		return out
	}
	object := hubapi.NavigationProjectResource{GenerationID: "g", Revision: revision, Key: key.ProjectKey, Current: hubapi.NavigationTier{Sessions: rows(children["current"])}, Recent: hubapi.NavigationTier{Sessions: rows(children["recent"])}}
	snapshot, err := normalizeNavigationResource(key, object)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot

}

func TestNavigationDeltaMovesSessionBetweenBothTiers(t *testing.T) {
	key := navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "p"}
	base := testNavigationSnapshot(t, key, 1, map[string][]string{"current": {"s1", "s2"}, "recent": {"s3"}})
	current := testNavigationSnapshot(t, key, 2, map[string][]string{"current": {"s2"}, "recent": {"s1", "s3"}})
	delta, err := diffNavigationSnapshots(
		key,
		testNavigationVersion(1),
		testNavigationVersion(2),
		base,
		current,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.UpsertedContainers) != 2 {
		t.Fatalf("upserted containers=%d, want 2", len(delta.UpsertedContainers))
	}
}

func TestNavigationDeltaEqualRecordsWithoutCountersProduceNoUpsert(t *testing.T) {
	key := navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "p"}
	base := testNavigationSnapshot(t, key, 1, map[string][]string{"current": {"same", "child"}})
	current := testNavigationSnapshot(t, key, 2, map[string][]string{"current": {"same", "child"}})
	delta, err := diffNavigationSnapshots(
		key,
		testNavigationVersion(1),
		testNavigationVersion(2),
		base,
		current,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.UpsertedEntities) != 0 || len(delta.UpsertedContainers) != 0 {
		t.Fatalf("equal semantic records produced upserts: entities=%+v containers=%+v", delta.UpsertedEntities, delta.UpsertedContainers)
	}
}

func TestNavigationDeltaReconstructsResourcesWithoutEntities(t *testing.T) {
	sectionKey := navigationResourceKey{Kind: navigationResourceLive, Limit: 50}
	cases := []struct {
		name    string
		key     navigationResourceKey
		base    any
		current any
	}{
		{
			name:    "manifest",
			key:     navigationResourceKey{Kind: navigationResourceManifest},
			base:    hubapi.NavigationManifest{GenerationID: "g", Revision: 1},
			current: hubapi.NavigationManifest{GenerationID: "g", Revision: 2, Sections: hubapi.NavigationSections{Live: hubapi.NavigationResourceDescriptor{Count: 1}}},
		},
		{
			name: "section emptied",
			key:  sectionKey,
			base: hubapi.NavigationSectionResource{GenerationID: "g", Revision: 1, Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{
				navigationSchemaSession("local:s1", "s1"),
			}},
			current: hubapi.NavigationSectionResource{GenerationID: "g", Revision: 2},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, err := normalizeNavigationResource(tc.key, tc.base)
			if err != nil {
				t.Fatal(err)
			}
			current, err := normalizeNavigationResource(tc.key, tc.current)
			if err != nil {
				t.Fatal(err)
			}
			if len(current.Entities) != 0 {
				t.Fatalf("test setup: current snapshot has %d entities, want an entity-less resource", len(current.Entities))
			}
			baseVersion := testNavigationVersion(1)
			currentVersion := testNavigationVersion(2)
			history := newNavigationHistory(4, 1<<20)
			if err := history.Remember(tc.key, baseVersion, &base); err != nil {
				t.Fatal(err)
			}
			retained, ok := history.Lookup(tc.key, baseVersion)
			if !ok {
				t.Fatal("base snapshot was not retained")
			}
			delta, err := diffNavigationSnapshots(tc.key, baseVersion, currentVersion, retained, current)
			if err != nil {
				t.Fatalf("diff entity-less current snapshot: %v", err)
			}
			if len(delta.UpsertedEntities) != 0 || len(delta.RemovedEntityKeys) != len(base.Entities) {
				t.Fatalf("delta = %+v, want removals only for %d base entities", delta, len(base.Entities))
			}
		})
	}
}

func TestNavigationDeltaEmptyPinCatalog(t *testing.T) {
	key := navigationResourceKey{Kind: navigationResourcePinCatalog, Limit: 50}
	version := func(revision uint64) appwire.NavigationReadBase {
		return appwire.NavigationReadBase{GenerationID: "g", Revision: revision, ETag: fmt.Sprintf("catalog-%d", revision)}
	}
	catalog := func(revision uint64, populated bool) hubapi.NavigationSnapshot {
		t.Helper()
		value := hubapi.NavigationPinSectionCatalog{GenerationID: "g", Revision: revision}
		if populated {
			value.PinSections = hubapi.NavigationArray[hubapi.NavigationPinSectionDescriptor]{{ID: "focus", Name: "Focus", Count: 1}}
		}
		snapshot, err := normalizeNavigationResource(key, value)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	for _, tc := range []struct {
		name      string
		populated bool
	}{
		{"remove final section", true}, {"metadata-only empty catalog", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, current := catalog(1, tc.populated), catalog(2, false)
			delta, err := diffNavigationSnapshots(key, version(1), version(2), base, current)
			if err != nil {
				t.Fatal(err)
			}
			applied, err := applyNavigationDelta(base, delta)
			if err != nil {
				t.Fatal(err)
			}
			if len(applied.Entities) != 0 || len(applied.Containers) != 1 {
				t.Fatalf("empty catalog has %d entities and %d containers", len(applied.Entities), len(applied.Containers))
			}
			root := applied.Containers[0]
			if root.Owner.Kind != "resource_root" || root.Owner.Slot != "pin_sections" || len(root.Children) != 0 {
				t.Fatalf("empty catalog root = %+v", root)
			}
			var metadata navigationPagedMetadata
			if err := json.Unmarshal(applied.Metadata, &metadata); err != nil {
				t.Fatal(err)
			}
			if metadata.Revision != 2 {
				t.Fatalf("metadata revision = %d, want 2", metadata.Revision)
			}
		})
	}
}
