package hub

import (
	"testing"

	"primeradiant.com/evener/hubapi"
)

// The snapshot metadata is a wire contract clients decode by field name, so
// each resource's metadata must keep exactly these bytes: field order, names,
// and which empty fields are omitted.
func TestNavigationNormalizeMetadataWireBytes(t *testing.T) {
	for _, test := range []struct {
		name   string
		key    navigationResourceKey
		object any
		want   string
	}{
		{
			name:   "section",
			key:    navigationResourceKey{Kind: navigationResourceLive, Offset: 10, Limit: 5},
			object: hubapi.NavigationSectionResource{GenerationID: "g1", Revision: 7, Remaining: 3, Truncated: true},
			want:   `{"generation_id":"g1","revision":7,"offset":10,"limit":5,"remaining":3,"truncated":true}`,
		},
		{
			name:   "section with zero counts",
			key:    navigationResourceKey{Kind: navigationResourceNeedsYou, Limit: 5},
			object: hubapi.NavigationSectionResource{GenerationID: "g0", Revision: 1},
			want:   `{"generation_id":"g0","revision":1,"offset":0,"limit":5,"remaining":0,"truncated":false}`,
		},
		{
			name:   "pin catalog",
			key:    navigationResourceKey{Kind: navigationResourcePinCatalog, Offset: 2, Limit: 4},
			object: hubapi.NavigationPinSectionCatalog{GenerationID: "g2", Revision: 8, Remaining: 1},
			want:   `{"generation_id":"g2","revision":8,"offset":2,"limit":4,"remaining":1}`,
		},
		{
			name:   "project catalog",
			key:    navigationResourceKey{Kind: navigationResourceArchivedProjects, Offset: 6, Limit: 3},
			object: hubapi.NavigationProjectCatalog{GenerationID: "g3", Revision: 9, Remaining: 2},
			want:   `{"generation_id":"g3","revision":9,"offset":6,"limit":3,"remaining":2}`,
		},
		{
			name: "project",
			key:  navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "p1"},
			object: hubapi.NavigationProjectResource{
				GenerationID: "g4", Revision: 10, Key: "p1",
				Current: hubapi.NavigationTier{Remaining: 4}, Recent: hubapi.NavigationTier{Remaining: 5}, Archived: hubapi.NavigationTier{Remaining: 6},
				Truncated: true,
			},
			want: `{"generation_id":"g4","revision":10,"key":"p1","current_remaining":4,"recent_remaining":5,"archived_remaining":6,"truncated":true}`,
		},
		{
			name:   "project page",
			key:    navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "p2", Tier: "recent", Offset: 20, Limit: 7},
			object: hubapi.NavigationProjectPage{GenerationID: "g5", Revision: 11, Key: "p2", Tier: "recent", Offset: 99, Remaining: 8, Truncated: true},
			want:   `{"generation_id":"g5","revision":11,"key":"p2","tier":"recent","offset":20,"limit":7,"remaining":8,"truncated":true}`,
		},
		{
			name: "location",
			key:  navigationResourceKey{Kind: navigationResourceLocation, ID: "local:s1"},
			object: hubapi.NavigationSessionLocation{
				GenerationID: "g6", Revision: 12, Ref: "local:s1", TopLevelRef: "local:root",
				Catalog: "projects", ProjectKey: "p3", TopLevel: true, Tier: "current", PinSectionID: "pin-1",
			},
			want: `{"generation_id":"g6","revision":12,"ref":"local:s1","top_level_ref":"local:root","catalog":"projects","project_key":"p3","top_level":true,"tier":"current","pin_section_id":"pin-1"}`,
		},
		{
			name:   "location without placement",
			key:    navigationResourceKey{Kind: navigationResourceLocation, ID: "local:s2"},
			object: hubapi.NavigationSessionLocation{GenerationID: "g7", Revision: 13, Ref: "local:s2", TopLevelRef: "local:s2"},
			want:   `{"generation_id":"g7","revision":13,"ref":"local:s2","top_level_ref":"local:s2","top_level":false}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := normalizeNavigationResource(test.key, test.object)
			if err != nil {
				t.Fatal(err)
			}
			if string(got.Metadata) != test.want {
				t.Fatalf("metadata\n got: %s\nwant: %s", got.Metadata, test.want)
			}
		})
	}
}
