package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
)

const navigationSchemaGeneration = "schema-generation"
const navigationSchemaRevision uint64 = 7

func TestValidateNavigationResourceSnapshotRejectsWrongSchema(t *testing.T) {
	fixtures := navigationSchemaFixtures(t)
	for name, fixture := range fixtures {
		t.Run("valid_"+name, func(t *testing.T) {
			if err := validateNavigationResourceSnapshot(fixture.key, navigationSchemaGeneration, navigationSchemaRevision, fixture.snapshot); err != nil {
				t.Fatalf("valid fixture rejected: %v", err)
			}
		})
	}

	tests := []struct {
		name     string
		resource string
		category string
		mutate   func(*hubapi.NavigationSnapshot, navigationResourceKey)
	}{
		{
			name: "metadata generation or revision mismatch", resource: "live", category: "metadata",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				snapshot.Metadata = replaceNavigationSchemaJSONField(t, snapshot.Metadata, "generation_id", "private-generation")
			},
		},
		{
			name: "paged metadata selector mismatch", resource: "live", category: "metadata",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				snapshot.Metadata = replaceNavigationSchemaJSONField(t, snapshot.Metadata, "offset", float64(99))
			},
		},
		{
			name: "wrong or unknown entity kind", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				snapshot.Entities[0].Kind = "unknown"
			},
		},
		{
			name: "missing required value field", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				snapshot.Entities[0].Value = deleteNavigationSchemaJSONField(t, snapshot.Entities[0].Value, "host_id")
			},
		},
		{
			name: "unknown value field", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				snapshot.Entities[0].Value = replaceNavigationSchemaJSONField(t, snapshot.Entities[0].Value, "unknown", "private-body-value")
			},
		},
		{
			name: "non-empty session value children", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				snapshot.Entities[0].Value = replaceNavigationSchemaJSONField(t, snapshot.Entities[0].Value, "children", []any{map[string]any{"ref": "private-child"}})
			},
		},
		{
			name: "wrong root slot", resource: "live", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, key navigationResourceKey) {
				root := navigationSchemaRootContainer(t, snapshot)
				snapshot.Containers[root].Owner.Slot = "projects"
				snapshot.Containers[root].Key = navigationRootContainerKey(key, "projects")
			},
		},
		{
			name: "extra root", resource: "manifest", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, key navigationResourceKey) {
				snapshot.Containers = append(snapshot.Containers, hubapi.NavigationOrderContainer{Key: navigationRootContainerKey(key, "sessions"), Owner: hubapi.NavigationContainerOwner{Kind: "resource_root", Slot: "sessions"}, Children: []string{}})
			},
		},
		{
			name: "entity-owned slot not children/current/recent/archived as applicable", resource: "live", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				for i := range snapshot.Containers {
					if snapshot.Containers[i].Owner.Kind == "entity" {
						snapshot.Containers[i].Owner.Slot = "recent"
						snapshot.Containers[i].Key = navigationOwnedContainerKey(snapshot.Containers[i].Owner.EntityKey, "recent")
						return
					}
				}
			},
		},
		{
			name: "owner missing", resource: "live", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, key navigationResourceKey) {
				missing := navigationEntityKey(key, "session", "private-missing-owner")
				for i := range snapshot.Containers {
					if snapshot.Containers[i].Owner.Kind == "entity" {
						snapshot.Containers[i].Owner.EntityKey = missing
						snapshot.Containers[i].Key = navigationOwnedContainerKey(missing, "children")
						return
					}
				}
			},
		},
		{
			name: "orphan represented entity", resource: "live", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				snapshot.Containers[navigationSchemaRootContainer(t, snapshot)].Children = []string{}
			},
		},
		{
			name: "duplicate logical identity", resource: "live", category: "identity",
			mutate: func(snapshot *hubapi.NavigationSnapshot, key navigationResourceKey) {
				duplicate := snapshot.Entities[0]
				duplicate.Key = navigationEntityKey(key, "session", "private-second-key")
				snapshot.Entities = append(snapshot.Entities, duplicate)
				root := navigationSchemaRootContainer(t, snapshot)
				snapshot.Containers[root].Children = append(snapshot.Containers[root].Children, duplicate.Key)
				snapshot.Containers = append(snapshot.Containers, hubapi.NavigationOrderContainer{Key: navigationOwnedContainerKey(duplicate.Key, "children"), Owner: hubapi.NavigationContainerOwner{Kind: "entity", EntityKey: duplicate.Key, Slot: "children"}, Children: []string{}})
			},
		},
		{
			name: "wrong view scope", resource: "live", category: "scope",
			mutate: func(snapshot *hubapi.NavigationSnapshot, key navigationResourceKey) {
				other := key
				other.Offset++
				renameNavigationSchemaEntity(snapshot, snapshot.Entities[0].Key, navigationEntityKey(other, "session", "local:schema-session"))
			},
		},
		{
			name: "root container removed", resource: "live", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				root := navigationSchemaRootContainer(t, snapshot)
				snapshot.Containers = append(snapshot.Containers[:root], snapshot.Containers[root+1:]...)
			},
		},
		{
			// The anchor's current-tier rows move into its recent tier so every
			// session stays parented exactly once; only the anchor's own slot set
			// is then wrong (current is missing), which is the graph rule under
			// test.
			name: "anchor tier slot removed", resource: "project", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				current, recent := navigationSchemaTierContainer(t, snapshot, "current"), navigationSchemaTierContainer(t, snapshot, "recent")
				snapshot.Containers[recent].Children = append(snapshot.Containers[recent].Children, snapshot.Containers[current].Children...)
				snapshot.Containers = append(snapshot.Containers[:current], snapshot.Containers[current+1:]...)
			},
		},
		{
			name: "session children slot removed", resource: "live", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				for index := range snapshot.Containers {
					if snapshot.Containers[index].Owner.Kind == "entity" {
						snapshot.Containers = append(snapshot.Containers[:index], snapshot.Containers[index+1:]...)
						return
					}
				}
			},
		},
		{
			// A project detail has no root container of its own, so any
			// resource_root container is a foreign graft.
			name: "root container on the project detail", resource: "project", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, key navigationResourceKey) {
				snapshot.Containers = append(snapshot.Containers, hubapi.NavigationOrderContainer{
					Key:      navigationRootContainerKey(key, "sessions"),
					Owner:    hubapi.NavigationContainerOwner{Kind: "resource_root", Slot: "sessions"},
					Children: []string{},
				})
			},
		},
		{
			name: "project detail without its anchor entity", resource: "project", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationResourceKey) {
				snapshot.Entities = nil
				snapshot.Containers = nil
			},
		},
		{
			name: "entity key outside its identity", resource: "live", category: "scope",
			mutate: func(snapshot *hubapi.NavigationSnapshot, key navigationResourceKey) {
				// Well-formed key syntax naming some other identity: the scope
				// rule, not the syntax rule, must refuse it.
				renameNavigationSchemaEntity(snapshot, snapshot.Entities[0].Key, navigationViewScope(key)+"/entity/"+strings.Repeat("0", 64))
			},
		},
		{
			// A location is one session; a second entity is refused by the
			// graph rules whichever invariant fires first.
			name: "second location entity", resource: "location", category: "graph",
			mutate: func(snapshot *hubapi.NavigationSnapshot, key navigationResourceKey) {
				second := navigationSchemaSession("local:schema-second", "schema-second")
				secondKey := navigationEntityKey(key, "session", second.Ref)
				snapshot.Entities = append(snapshot.Entities, hubapi.NavigationEntityRecord{Key: secondKey, Kind: "session", Value: mustJSON(second)})
				snapshot.Containers = append(snapshot.Containers, hubapi.NavigationOrderContainer{
					Key:      navigationOwnedContainerKey(secondKey, "children"),
					Owner:    hubapi.NavigationContainerOwner{Kind: "entity", EntityKey: secondKey, Slot: "children"},
					Children: []string{},
				})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := fixtures[test.resource]
			snapshot := cloneNavigationSnapshot(fixture.snapshot)
			test.mutate(&snapshot, fixture.key)
			err := validateNavigationResourceSnapshot(fixture.key, navigationSchemaGeneration, navigationSchemaRevision, snapshot)
			if err == nil {
				t.Fatal("invalid snapshot accepted")
			}
			if violation, ok := errors.AsType[navigationSchemaViolationError](err); !ok || violation.category != test.category {
				t.Fatalf("error category = %q, want %q", err, test.category)
			}
			for _, private := range []string{"private-generation", "private-body-value", "private-child", "private-missing-owner", "private-second-key"} {
				if strings.Contains(err.Error(), private) {
					t.Fatalf("validation error contains private content: %q", err)
				}
			}
		})
	}
}

func TestValidateNavigationResourceSnapshotRejectsNullAndWrongWireTypes(t *testing.T) {
	fixtures := navigationSchemaFixtures(t)
	tests := []struct {
		name     string
		resource string
		category string
		mutate   func(*hubapi.NavigationSnapshot)
	}{
		{
			name: "required metadata null", resource: "live", category: "metadata",
			mutate: func(snapshot *hubapi.NavigationSnapshot) {
				snapshot.Metadata = replaceNavigationSchemaJSONField(t, snapshot.Metadata, "truncated", nil)
			},
		},
		{
			name: "nested metadata null", resource: "manifest", category: "metadata",
			mutate: func(snapshot *hubapi.NavigationSnapshot) {
				snapshot.Metadata = replaceNavigationSchemaJSONField(t, snapshot.Metadata, "sources", []any{
					map[string]any{"id": "source", "label": "Source", "kind": "local", "online": nil},
				})
			},
		},
		{
			name: "required entity null", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot) {
				snapshot.Entities[0].Value = replaceNavigationSchemaJSONField(t, snapshot.Entities[0].Value, "live", nil)
			},
		},
		{
			name: "optional entity null", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot) {
				snapshot.Entities[0].Value = replaceNavigationSchemaJSONField(t, snapshot.Entities[0].Value, "running_jobs", nil)
			},
		},
		{
			name: "nested entity null", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot) {
				snapshot.Entities[0].Value = replaceNavigationSchemaJSONField(t, snapshot.Entities[0].Value, "running_jobs", []any{
					map[string]any{"job_id": "job", "job_type": "shell", "status": nil},
				})
			},
		},
		{
			name: "required metadata wrong type", resource: "live", category: "metadata",
			mutate: func(snapshot *hubapi.NavigationSnapshot) {
				snapshot.Metadata = replaceNavigationSchemaJSONField(t, snapshot.Metadata, "truncated", "false")
			},
		},
		{
			name: "required entity wrong type", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot) {
				snapshot.Entities[0].Value = replaceNavigationSchemaJSONField(t, snapshot.Entities[0].Value, "live", "false")
			},
		},
		{
			name: "optional entity wrong type", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot) {
				snapshot.Entities[0].Value = replaceNavigationSchemaJSONField(t, snapshot.Entities[0].Value, "running_jobs", map[string]any{})
			},
		},
		{
			name: "nested entity wrong type", resource: "live", category: "entity",
			mutate: func(snapshot *hubapi.NavigationSnapshot) {
				snapshot.Entities[0].Value = replaceNavigationSchemaJSONField(t, snapshot.Entities[0].Value, "running_jobs", []any{
					map[string]any{"job_id": "job", "job_type": "shell", "status": 1},
				})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := fixtures[test.resource]
			snapshot := cloneNavigationSnapshot(fixture.snapshot)
			test.mutate(&snapshot)
			err := validateNavigationResourceSnapshot(fixture.key, navigationSchemaGeneration, navigationSchemaRevision, snapshot)
			if err == nil {
				t.Fatal("invalid snapshot accepted")
			}
			if got, want := err.Error(), "navigation schema: "+test.category; got != want {
				t.Fatalf("error = %q, want %q", got, want)
			}
		})
	}
}

func TestValidateNavigationResourceSnapshotRejectsChildrenOnLists(t *testing.T) {
	fixtures := navigationSchemaFixtures(t)
	for _, resource := range []string{"live", "needs_you", "pin_section", "project", "project_page", "location"} {
		t.Run(resource, func(t *testing.T) {
			fixture := fixtures[resource]
			// Depth 2 puts the second entity under a children slot: a
			// non-empty children link, which lists must reject.
			snapshot := navigationSchemaChainSnapshot(t, fixture, 2)
			err := validateNavigationResourceSnapshot(fixture.key, navigationSchemaGeneration, navigationSchemaRevision, snapshot)
			if err == nil {
				t.Fatalf("a children slot on %s was accepted", resource)
			} else if err.Error() != "navigation schema: graph" {
				t.Fatalf("error = %q, want graph category", err)
			}
		})
	}

}

// validateNavigationResourceSnapshot keeps only the graph rules that
// hubapi.NavigationSnapshot.Validate does not apply. Each additive case is
// refused by the hub walk while Validate accepts the same snapshot. The cases
// marked validateAccepts:false are the ones Validate already refuses: a child
// with two parents and a container owner that names no entity, the two checks
// this walk no longer repeats, plus a dangling child and a cycle that only
// Validate ever checked.
func TestValidateNavigationResourceSnapshotKeepsOnlyAdditiveGraphRules(t *testing.T) {
	fixtures := navigationSchemaFixtures(t)
	tests := []struct {
		name            string
		resource        string
		category        string
		validateAccepts bool
		mutate          func(*hubapi.NavigationSnapshot, navigationSchemaFixture)
	}{
		{
			name: "wrong root slot", resource: "live", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, fixture navigationSchemaFixture) {
				root := navigationSchemaRootContainer(t, snapshot)
				snapshot.Containers[root].Owner.Slot = "projects"
				snapshot.Containers[root].Key = navigationRootContainerKey(fixture.key, "projects")
			},
		},
		{
			name: "extra root", resource: "manifest", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, fixture navigationSchemaFixture) {
				snapshot.Containers = append(snapshot.Containers, hubapi.NavigationOrderContainer{Key: navigationRootContainerKey(fixture.key, "sessions"), Owner: hubapi.NavigationContainerOwner{Kind: "resource_root", Slot: "sessions"}, Children: []string{}})
			},
		},
		{
			// The manifest holds no entities, so a missing root is refused only by
			// the root-count rule: no other hub rule fires and Validate accepts an
			// empty graph.
			name: "root container missing", resource: "manifest", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationSchemaFixture) {
				snapshot.Containers = nil
			},
		},
		{
			name: "owned slot not allowed for the entity kind", resource: "live", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationSchemaFixture) {
				for index := range snapshot.Containers {
					if snapshot.Containers[index].Owner.Kind == "entity" {
						snapshot.Containers[index].Owner.Slot = "recent"
						snapshot.Containers[index].Key = navigationOwnedContainerKey(snapshot.Containers[index].Owner.EntityKey, "recent")
						return
					}
				}
			},
		},
		{
			name: "anchor tier slot removed", resource: "project", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationSchemaFixture) {
				current, recent := navigationSchemaTierContainer(t, snapshot, "current"), navigationSchemaTierContainer(t, snapshot, "recent")
				snapshot.Containers[recent].Children = append(snapshot.Containers[recent].Children, snapshot.Containers[current].Children...)
				snapshot.Containers = append(snapshot.Containers[:current], snapshot.Containers[current+1:]...)
			},
		},
		{
			name: "session children slot removed", resource: "live", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationSchemaFixture) {
				for index := range snapshot.Containers {
					if snapshot.Containers[index].Owner.Kind == "entity" {
						snapshot.Containers = append(snapshot.Containers[:index], snapshot.Containers[index+1:]...)
						return
					}
				}
			},
		},
		{
			name: "root container on the project detail", resource: "project", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, fixture navigationSchemaFixture) {
				snapshot.Containers = append(snapshot.Containers, hubapi.NavigationOrderContainer{Key: navigationRootContainerKey(fixture.key, "sessions"), Owner: hubapi.NavigationContainerOwner{Kind: "resource_root", Slot: "sessions"}, Children: []string{}})
			},
		},
		{
			name: "project detail without its anchor", resource: "project", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationSchemaFixture) {
				snapshot.Entities, snapshot.Containers = nil, nil
			},
		},
		{
			name: "orphan represented entity", resource: "live", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationSchemaFixture) {
				snapshot.Containers[navigationSchemaRootContainer(t, snapshot)].Children = []string{}
			},
		},
		{
			name: "duplicate logical identity", resource: "live", category: "identity", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, fixture navigationSchemaFixture) {
				duplicate := snapshot.Entities[0]
				duplicate.Key = navigationEntityKey(fixture.key, "session", "second-key")
				snapshot.Entities = append(snapshot.Entities, duplicate)
				root := navigationSchemaRootContainer(t, snapshot)
				snapshot.Containers[root].Children = append(snapshot.Containers[root].Children, duplicate.Key)
				snapshot.Containers = append(snapshot.Containers, hubapi.NavigationOrderContainer{Key: navigationOwnedContainerKey(duplicate.Key, "children"), Owner: hubapi.NavigationContainerOwner{Kind: "entity", EntityKey: duplicate.Key, Slot: "children"}, Children: []string{}})
			},
		},
		{
			name: "wrong view scope", resource: "live", category: "scope", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, fixture navigationSchemaFixture) {
				other := fixture.key
				other.Offset++
				renameNavigationSchemaEntity(snapshot, snapshot.Entities[0].Key, navigationEntityKey(other, "session", "local:schema-session"))
			},
		},
		{
			name: "entity key outside its identity", resource: "live", category: "scope", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, fixture navigationSchemaFixture) {
				renameNavigationSchemaEntity(snapshot, snapshot.Entities[0].Key, navigationViewScope(fixture.key)+"/entity/"+strings.Repeat("0", 64))
			},
		},
		{
			name: "children on a list", resource: "live", category: "graph", validateAccepts: true,
			mutate: func(snapshot *hubapi.NavigationSnapshot, fixture navigationSchemaFixture) {
				*snapshot = navigationSchemaChainSnapshot(t, fixture, 2)
			},
		},
		{
			name: "child with two parents", resource: "project", category: "graph", validateAccepts: false,
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationSchemaFixture) {
				current, recent := navigationSchemaTierContainer(t, snapshot, "current"), navigationSchemaTierContainer(t, snapshot, "recent")
				snapshot.Containers[recent].Children = append(snapshot.Containers[recent].Children, snapshot.Containers[current].Children...)
			},
		},
		{
			name: "dangling child", resource: "live", category: "graph", validateAccepts: false,
			mutate: func(snapshot *hubapi.NavigationSnapshot, fixture navigationSchemaFixture) {
				root := navigationSchemaRootContainer(t, snapshot)
				snapshot.Containers[root].Children = append(snapshot.Containers[root].Children, navigationEntityKey(fixture.key, "session", "missing"))
			},
		},
		{
			name: "container owner names no entity", resource: "live", category: "graph", validateAccepts: false,
			mutate: func(snapshot *hubapi.NavigationSnapshot, fixture navigationSchemaFixture) {
				missing := navigationEntityKey(fixture.key, "session", "missing")
				for index := range snapshot.Containers {
					if snapshot.Containers[index].Owner.Kind == "entity" {
						snapshot.Containers[index].Owner.EntityKey = missing
						snapshot.Containers[index].Key = navigationOwnedContainerKey(missing, "children")
						return
					}
				}
			},
		},
		{
			name: "cyclic graph", resource: "live", category: "graph", validateAccepts: false,
			mutate: func(snapshot *hubapi.NavigationSnapshot, _ navigationSchemaFixture) {
				for index := range snapshot.Containers {
					switch snapshot.Containers[index].Owner.Kind {
					case "resource_root":
						snapshot.Containers[index].Children = []string{}
					case "entity":
						snapshot.Containers[index].Children = []string{snapshot.Containers[index].Owner.EntityKey}
					}
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := fixtures[test.resource]
			snapshot := cloneNavigationSnapshot(fixture.snapshot)
			test.mutate(&snapshot, fixture)
			graphErr := snapshot.Validate(string(fixture.key.View().Kind))
			if got := graphErr == nil; got != test.validateAccepts {
				t.Fatalf("snapshot.Validate accepted = %v, want %v (error %v)", got, test.validateAccepts, graphErr)
			}
			err := validateNavigationResourceSnapshot(fixture.key, navigationSchemaGeneration, navigationSchemaRevision, snapshot)
			if violation, ok := errors.AsType[navigationSchemaViolationError](err); !ok || violation.category != test.category {
				t.Fatalf("error = %v, want category %q", err, test.category)
			}
		})
	}
}

// navigationSchemaRootContainer returns the index of the snapshot's single
// resource_root container. Sorting puts the entity-owned containers first
// ("…/entity/…" < "…/root/…"), so callers cannot assume index zero.
func navigationSchemaRootContainer(t *testing.T, snapshot *hubapi.NavigationSnapshot) int {
	t.Helper()
	for index := range snapshot.Containers {
		if snapshot.Containers[index].Owner.Kind == "resource_root" {
			return index
		}
	}
	t.Fatal("snapshot has no resource_root container")
	return -1
}

// navigationSchemaTierContainer returns the index of a project anchor's tier
// container, failing the test when the fixture lacks one.
func navigationSchemaTierContainer(t *testing.T, snapshot *hubapi.NavigationSnapshot, slot string) int {
	t.Helper()
	for index := range snapshot.Containers {
		if snapshot.Containers[index].Owner.Kind == "entity" && snapshot.Containers[index].Owner.Slot == slot {
			return index
		}
	}
	t.Fatalf("project fixture lacks the %q tier container", slot)
	return -1
}

// renameNavigationSchemaEntity moves one entity key through every container
// that names it, so the snapshot stays internally consistent and only the rule
// under test refuses it.
func renameNavigationSchemaEntity(snapshot *hubapi.NavigationSnapshot, oldKey, newKey string) {
	for index := range snapshot.Entities {
		if snapshot.Entities[index].Key == oldKey {
			snapshot.Entities[index].Key = newKey
			break
		}
	}
	for index := range snapshot.Containers {
		for child := range snapshot.Containers[index].Children {
			if snapshot.Containers[index].Children[child] == oldKey {
				snapshot.Containers[index].Children[child] = newKey
			}
		}
		if snapshot.Containers[index].Owner.EntityKey == oldKey {
			snapshot.Containers[index].Owner.EntityKey = newKey
			snapshot.Containers[index].Key = navigationOwnedContainerKey(newKey, snapshot.Containers[index].Owner.Slot)
		}
	}
}

func TestNavigationTimestampParityFixturesMatchGoTime(t *testing.T) {
	raw, err := os.ReadFile("testdata/navigation/timestamps.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Value string `json:"value"`
		Valid bool   `json:"valid"`
	}
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range fixtures {
		t.Run(fixture.Value, func(t *testing.T) {
			encoded, err := json.Marshal(fixture.Value)
			if err != nil {
				t.Fatal(err)
			}
			var value time.Time
			err = json.Unmarshal(encoded, &value)
			// The codec (and validNavigationTimestamp) deliberately reject an
			// offset whose hour or minute exceeds 23:59, while Go's time.Time
			// accepts it. Those fixtures carry valid:false to document the
			// codec's stricter grammar, so they are the one place where the
			// fixture and time.Time are expected to disagree.
			want := fixture.Valid || fixtureZoneExceedsCodecBound(fixture.Value)
			if got := err == nil; got != want {
				t.Fatalf("time.Time accepted = %v, want %v (error %v)", got, want, err)
			}
		})
	}
}

// fixtureZoneExceedsCodecBound reports whether value's +/-HH:MM offset is
// outside the range the web codec accepts (hour <= 23 and minute <= 59).
func fixtureZoneExceedsCodecBound(value string) bool {
	if len(value) < 6 {
		return false
	}
	zone := value[len(value)-6:]
	if zone[0] != '+' && zone[0] != '-' {
		return false
	}
	hour := int(zone[1]-'0')*10 + int(zone[2]-'0')
	minute := int(zone[4]-'0')*10 + int(zone[5]-'0')
	return hour > 23 || minute > 59
}

func TestNavigationSessionValueValidatesApprovalDetail(t *testing.T) {
	withApproval := func(tool, target string) hubapi.NavigationSessionSummary {
		session := navigationSchemaSession("local:schema-session", "schema-session")
		session.ApprovalPending = true
		session.ApprovalTool = tool
		session.ApprovalTarget = target
		return session
	}
	for name, session := range map[string]hubapi.NavigationSessionSummary{
		"a tool and its path":          withApproval("write_file", "/home/me/sites/docs/index.md"),
		"a target at the rune bound":   withApproval("write_file", strings.Repeat("😀", maxNavigationLabelRunes)),
		"a tool at the identity bound": withApproval(strings.Repeat("t", maxNavigationIdentityBytes), "/srv/docs"),
		"no approval detail":           withApproval("", ""),
	} {
		if !navigationSessionValueValid(session) {
			t.Errorf("%s rejected: tool %d bytes, target %d runes", name, len(session.ApprovalTool), utf8.RuneCountInString(session.ApprovalTarget))
		}
	}
	for name, session := range map[string]hubapi.NavigationSessionSummary{
		"an over-long target":      withApproval("write_file", strings.Repeat("t", maxNavigationLabelRunes+1)),
		"an over-long tool":        withApproval(strings.Repeat("t", maxNavigationIdentityBytes+1), "/srv/docs"),
		"a tool that is not UTF-8": withApproval("write\xff", "/srv/docs"),
	} {
		if navigationSessionValueValid(session) {
			t.Errorf("%s accepted: tool %d bytes, target %d runes", name, len(session.ApprovalTool), utf8.RuneCountInString(session.ApprovalTarget))
		}
	}
}

// Task progress is counts and a label on the wire, bounded as the codec's
// tasksValue bounds them: safe non-negative counts, no more tasks done and
// cancelled than exist, and a current task within the label bound.
func TestNavigationSessionValueValidatesTaskProgress(t *testing.T) {
	withTasks := func(tasks hubapi.NavigationTaskProgress) hubapi.NavigationSessionSummary {
		session := navigationSchemaSession("local:schema-session", "schema-session")
		session.Tasks = &tasks
		return session
	}
	for name, tasks := range map[string]hubapi.NavigationTaskProgress{
		"a list in progress":          {Total: 7, Done: 2, Cancelled: 1, CurrentID: 4, Current: "Fix the settle/drain race"},
		"a finished list":             {Total: 7, Done: 6, Cancelled: 1},
		"a current task at the bound": {Total: 1, CurrentID: 1, Current: strings.Repeat("😀", maxNavigationLabelRunes)},
		"counts at the safe bound":    {Total: int(maxNavigationSafeInteger), Done: int(maxNavigationSafeInteger), CurrentID: int(maxNavigationSafeInteger)},
	} {
		if !navigationSessionValueValid(withTasks(tasks)) {
			t.Errorf("%s rejected: %+v", name, tasks)
		}
	}
	for name, tasks := range map[string]hubapi.NavigationTaskProgress{
		"a negative total":              {Total: -1},
		"a negative done count":         {Total: 1, Done: -1},
		"a negative cancelled count":    {Total: 1, Cancelled: -1},
		"a negative current id":         {Total: 1, CurrentID: -1},
		"more done than exist":          {Total: 2, Done: 3},
		"more settled than exist":       {Total: 2, Done: 1, Cancelled: 2},
		"a total beyond the safe range": {Total: int(maxNavigationSafeInteger) + 1},
		"an over-long current task":     {Total: 1, CurrentID: 1, Current: strings.Repeat("t", maxNavigationLabelRunes+1)},
	} {
		if navigationSessionValueValid(withTasks(tasks)) {
			t.Errorf("%s accepted: %+v", name, tasks)
		}
	}
}

func navigationSchemaChainSnapshot(t *testing.T, fixture navigationSchemaFixture, depth int) hubapi.NavigationSnapshot {
	t.Helper()
	snapshot := cloneNavigationSnapshot(fixture.snapshot)
	snapshot.Entities = nil
	snapshot.Containers = nil
	parentContainer := -1
	if fixture.key.Kind == navigationResourceProject {
		for _, entity := range fixture.snapshot.Entities {
			if entity.Kind == "project" {
				snapshot.Entities = append(snapshot.Entities, entity)
				break
			}
		}
		for _, container := range fixture.snapshot.Containers {
			if container.Owner.Kind == "entity" && len(snapshot.Entities) == 1 && container.Owner.EntityKey == snapshot.Entities[0].Key {
				container.Children = nil
				snapshot.Containers = append(snapshot.Containers, container)
				if container.Owner.Slot == "current" {
					parentContainer = len(snapshot.Containers) - 1
				}
			}
		}
	} else {
		for _, container := range fixture.snapshot.Containers {
			if container.Owner.Kind == "resource_root" {
				container.Children = nil
				snapshot.Containers = append(snapshot.Containers, container)
				parentContainer = 0
				break
			}
		}
	}
	if parentContainer < 0 {
		t.Fatal("missing chain root container")
	}
	for index := range depth {
		ref := fmt.Sprintf("local:depth-%d", index)
		key := navigationEntityKey(fixture.key, "session", ref)
		value, err := json.Marshal(navigationSchemaSession(ref, fmt.Sprintf("depth-%d", index)))
		if err != nil {
			t.Fatal(err)
		}
		snapshot.Entities = append(snapshot.Entities, hubapi.NavigationEntityRecord{Key: key, Kind: "session", Value: value})
		snapshot.Containers[parentContainer].Children = []string{key}
		snapshot.Containers = append(snapshot.Containers, hubapi.NavigationOrderContainer{
			Key:      navigationOwnedContainerKey(key, "children"),
			Owner:    hubapi.NavigationContainerOwner{Kind: "entity", EntityKey: key, Slot: "children"},
			Children: []string{},
		})
		parentContainer = len(snapshot.Containers) - 1
	}
	return snapshot
}

type navigationSchemaFixture struct {
	key      navigationResourceKey
	snapshot hubapi.NavigationSnapshot
}

func navigationSchemaFixtures(t *testing.T) map[string]navigationSchemaFixture {
	t.Helper()
	session := navigationSchemaSession("local:schema-session", "schema-session")
	section := func() hubapi.NavigationSectionResource {
		return hubapi.NavigationSectionResource{GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision, Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{session}}
	}
	fixtures := map[string]struct {
		key    navigationResourceKey
		object any
	}{
		"manifest":          {navigationResourceKey{Kind: navigationResourceManifest}, hubapi.NavigationManifest{GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision, Sources: hubapi.NavigationArray[hubapi.Source]{}, Sections: hubapi.NavigationSections{}, Catalogs: hubapi.NavigationCatalogs{}}},
		"live":              {navigationResourceKey{Kind: navigationResourceLive, Offset: 0, Limit: 50}, section()},
		"needs_you":         {navigationResourceKey{Kind: navigationResourceNeedsYou, Offset: 0, Limit: 50}, section()},
		"pin_section":       {navigationResourceKey{Kind: navigationResourcePinSection, SectionID: "schema-pins", Offset: 0, Limit: 50}, section()},
		"pin_catalog":       {navigationResourceKey{Kind: navigationResourcePinCatalog, Offset: 0, Limit: 100}, hubapi.NavigationPinSectionCatalog{GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision, PinSections: hubapi.NavigationArray[hubapi.NavigationPinSectionDescriptor]{{ID: "schema-pins", Name: "Schema Pins", Count: 1}}}},
		"projects":          {navigationResourceKey{Kind: navigationResourceProjects, Offset: 0, Limit: 100}, hubapi.NavigationProjectCatalog{GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision, Projects: hubapi.NavigationArray[hubapi.NavigationProjectSummary]{{Key: "schema-project", Name: "Schema Project", SessionCount: 1}}}},
		"archived_projects": {navigationResourceKey{Kind: navigationResourceArchivedProjects, Offset: 0, Limit: 100}, hubapi.NavigationProjectCatalog{GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision, Projects: hubapi.NavigationArray[hubapi.NavigationProjectSummary]{{Key: "schema-project", Name: "Schema Project", SessionCount: 1}}}},
		"test_runs":         {navigationResourceKey{Kind: navigationResourceTestRuns, Offset: 0, Limit: 100}, hubapi.NavigationProjectCatalog{GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision, Projects: hubapi.NavigationArray[hubapi.NavigationProjectSummary]{{Key: "schema-project", Name: "Schema Project", SessionCount: 1}}}},
		"project":           {navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "schema-project"}, hubapi.NavigationProjectResource{GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision, Key: "schema-project", Current: hubapi.NavigationTier{Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{session}}, Recent: hubapi.NavigationTier{Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{}}, Archived: hubapi.NavigationTier{Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{}}}},
		"project_page":      {navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "schema-project", Tier: "current", Offset: 0, Limit: 50}, hubapi.NavigationProjectPage{GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision, Key: "schema-project", Tier: "current", Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{session}}},
		"location":          {navigationResourceKey{Kind: navigationResourceLocation, ID: "local:schema-session"}, hubapi.NavigationSessionLocation{GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision, Ref: "local:schema-session", TopLevelRef: "local:schema-session", TopLevel: true, Session: &session}},
	}
	out := make(map[string]navigationSchemaFixture, len(fixtures))
	for name, fixture := range fixtures {
		snapshot, err := normalizeNavigationResource(fixture.key, fixture.object)
		if err != nil {
			t.Fatalf("normalize valid %s fixture: %v", name, err)
		}
		out[name] = navigationSchemaFixture{key: fixture.key, snapshot: snapshot}
	}
	return out
}

func navigationSchemaSession(ref, sessionID string) hubapi.NavigationSessionSummary {
	return hubapi.NavigationSessionSummary{Ref: ref, HostID: "local", SessionID: sessionID, Title: "Schema session", Project: "schema-project", State: "idle", Kind: "session", Children: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{}}
}

func replaceNavigationSchemaJSONField(t *testing.T, raw json.RawMessage, name string, value any) json.RawMessage {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	object[name] = value
	result, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func deleteNavigationSchemaJSONField(t *testing.T, raw json.RawMessage, name string) json.RawMessage {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	delete(object, name)
	result, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestNavigationSessionValueValidatesCompactActivityCounts(t *testing.T) {
	session := navigationSchemaSession("local:schema-session", "schema-session")
	session.RunningJobCount = 4
	session.WatchCount = 7
	session.ArmedWatchCount = 3
	if !navigationSessionValueValid(session) {
		t.Fatal("valid own-session counts rejected")
	}
	for _, mutate := range []func(*hubapi.NavigationSessionSummary){
		func(s *hubapi.NavigationSessionSummary) { s.RunningJobCount = -1 },
		func(s *hubapi.NavigationSessionSummary) { s.WatchCount = -1 },
		func(s *hubapi.NavigationSessionSummary) { s.ArmedWatchCount = 8 },
		func(s *hubapi.NavigationSessionSummary) { s.ArmedWatchCount = -1 },
		func(s *hubapi.NavigationSessionSummary) {
			s.RunningJobCommand = strings.Repeat("x", maxNavigationLabelRunes+1)
		},
		func(s *hubapi.NavigationSessionSummary) {
			// The intent is bounded to appwire.MaxIntentRunes, narrower than
			// the command's label bound.
			s.RunningJobIntent = strings.Repeat("x", appwire.MaxIntentRunes+1)
		},
		func(s *hubapi.NavigationSessionSummary) {
			s.RunningJobIntent = "two\nlines"
		},
	} {
		bad := session
		mutate(&bad)
		if navigationSessionValueValid(bad) {
			t.Fatalf("invalid counts accepted:%+v", bad)
		}
	}
}

// Metadata is the read's own selector echoed on the wire: each kind's
// metadata must name the offset, limit, key, tier or ref the read asked with,
// and the generation and revision must themselves be well-formed. A valid
// control precedes each mismatch so the refusal is pinned to the selector,
// not to a malformed raw value.
func TestValidateNavigationMetadataRejectsSelectorMismatches(t *testing.T) {
	t.Parallel()
	generation, revision := navigationSchemaGeneration, navigationSchemaRevision
	paged := `{"generation_id":"` + generation + `","revision":` + strconv.FormatUint(revision, 10) + `,"offset":0,"limit":50,"remaining":0,"truncated":false}`
	catalog := `{"generation_id":"` + generation + `","revision":` + strconv.FormatUint(revision, 10) + `,"offset":0,"limit":100,"remaining":0}`
	project := `{"generation_id":"` + generation + `","revision":` + strconv.FormatUint(revision, 10) + `,"key":"schema-project","current_remaining":0,"recent_remaining":0,"archived_remaining":0,"truncated":false}`
	location := `{"generation_id":"` + generation + `","revision":` + strconv.FormatUint(revision, 10) + `,"ref":"local:schema-session","top_level_ref":"local:schema-session","top_level":true}`
	tests := []struct {
		name string
		key  navigationResourceKey
		raw  string
	}{
		{"catalog offset mismatch", navigationResourceKey{Kind: navigationResourceProjects, Offset: 0, Limit: 100},
			`{"generation_id":"` + generation + `","revision":` + strconv.FormatUint(revision, 10) + `,"offset":1,"limit":100,"remaining":0}`},
		{"project key mismatch", navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "schema-project"},
			`{"generation_id":"` + generation + `","revision":` + strconv.FormatUint(revision, 10) + `,"key":"other","current_remaining":0,"recent_remaining":0,"archived_remaining":0,"truncated":false}`},
		{"location ref mismatch", navigationResourceKey{Kind: navigationResourceLocation, ID: "local:schema-session"},
			`{"generation_id":"` + generation + `","revision":` + strconv.FormatUint(revision, 10) + `,"ref":"local:other","top_level_ref":"local:schema-session","top_level":true}`},
		{"unknown kind", navigationResourceKey{Kind: navigationResourceKind("bogus")}, `{}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := validateNavigationMetadata(test.key, generation, revision, []byte(test.raw)); err == nil {
				t.Fatal("mismatched metadata accepted")
			}
		})
	}
	// The same raw values pass with a matching key and generation, so the
	// refusals above name the selector mismatch.
	if _, err := validateNavigationMetadata(navigationResourceKey{Kind: navigationResourceLive, Offset: 0, Limit: 50}, generation, revision, []byte(paged)); err != nil {
		t.Fatalf("valid paged metadata rejected: %v", err)
	}
	if _, err := validateNavigationMetadata(navigationResourceKey{Kind: navigationResourceProjects, Offset: 0, Limit: 100}, generation, revision, []byte(catalog)); err != nil {
		t.Fatalf("valid catalog metadata rejected: %v", err)
	}
	if _, err := validateNavigationMetadata(navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "schema-project"}, generation, revision, []byte(project)); err != nil {
		t.Fatalf("valid project metadata rejected: %v", err)
	}
	if _, err := validateNavigationMetadata(navigationResourceKey{Kind: navigationResourceLocation, ID: "local:schema-session"}, generation, revision, []byte(location)); err != nil {
		t.Fatalf("valid location metadata rejected: %v", err)
	}
	if _, err := validateNavigationMetadata(navigationResourceKey{Kind: navigationResourceLive, Offset: 0, Limit: 50}, "", revision, []byte(paged)); err == nil {
		t.Fatal("empty generation accepted")
	}
	if _, err := validateNavigationMetadata(navigationResourceKey{Kind: navigationResourceLive, Offset: 0, Limit: 50}, generation, 0, []byte(paged)); err == nil {
		t.Fatal("zero revision accepted")
	}
}

// Every resource kind admits only the entity kinds and value shapes it can
// render; anything else is refused as an entity violation before the graph is
// even walked.
func TestValidateNavigationEntityRejectsWrongKindsAndValues(t *testing.T) {
	t.Parallel()
	session := mustJSON(navigationSchemaSession("local:schema-session", "schema-session"))
	tests := []struct {
		name     string
		key      navigationResourceKey
		metadata any
		entity   hubapi.NavigationEntityRecord
	}{
		{
			name:   "manifest admits no entity",
			key:    navigationResourceKey{Kind: navigationResourceManifest},
			entity: hubapi.NavigationEntityRecord{Key: navigationEntityKey(navigationResourceKey{Kind: navigationResourceManifest}, "session", "local:schema-session"), Kind: "session", Value: session},
		},
		{
			name:   "pin catalog holds only pin sections",
			key:    navigationResourceKey{Kind: navigationResourcePinCatalog},
			entity: hubapi.NavigationEntityRecord{Key: navigationEntityKey(navigationResourceKey{Kind: navigationResourcePinCatalog}, "session", "local:schema-session"), Kind: "session", Value: session},
		},
		{
			name:   "pin section value with a negative count",
			key:    navigationResourceKey{Kind: navigationResourcePinCatalog},
			entity: hubapi.NavigationEntityRecord{Key: navigationEntityKey(navigationResourceKey{Kind: navigationResourcePinCatalog}, "pin_section", "pins"), Kind: "pin_section", Value: []byte(`{"id":"pins","name":"Pins","count":-1}`)},
		},
		{
			name:   "catalog holds only projects",
			key:    navigationResourceKey{Kind: navigationResourceProjects},
			entity: hubapi.NavigationEntityRecord{Key: navigationEntityKey(navigationResourceKey{Kind: navigationResourceProjects}, "session", "local:schema-session"), Kind: "session", Value: session},
		},
		{
			name:   "project summary without an identity",
			key:    navigationResourceKey{Kind: navigationResourceProjects},
			entity: hubapi.NavigationEntityRecord{Key: navigationEntityKey(navigationResourceKey{Kind: navigationResourceProjects}, "project", "schema-project"), Kind: "project", Value: []byte(`{"key":"","name":"Project","session_count":1}`)},
		},
		{
			name:     "project anchor naming another key",
			key:      navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "schema-project"},
			metadata: navigationProjectMetadata{Key: "schema-project"},
			entity:   hubapi.NavigationEntityRecord{Key: navigationEntityKey(navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "schema-project"}, "project", "other"), Kind: "project", Value: []byte(`{"key":"other"}`)},
		},
		{
			name:     "project detail holding an unknown kind",
			key:      navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "schema-project"},
			metadata: navigationProjectMetadata{Key: "schema-project"},
			entity:   hubapi.NavigationEntityRecord{Key: navigationEntityKey(navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "schema-project"}, "pin_section", "pins"), Kind: "pin_section", Value: []byte(`{"id":"pins","name":"Pins","count":1}`)},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := validateNavigationEntity(test.key, test.metadata, test.entity)
			if violation, ok := errors.AsType[navigationSchemaViolationError](err); !ok || violation.category != "entity" {
				t.Fatalf("error = %v, want an entity violation", err)
			}
		})
	}
	// The project kind still accepts its anchor when the key matches.
	anchor := hubapi.NavigationEntityRecord{Key: navigationEntityKey(navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "schema-project"}, "project", "schema-project"), Kind: "project", Value: []byte(`{"key":"schema-project"}`)}
	identity, isAnchor, err := validateNavigationEntity(navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "schema-project"}, navigationProjectMetadata{Key: "schema-project"}, anchor)
	if err != nil || identity != "schema-project" || !isAnchor {
		t.Fatalf("anchor validation = %q %v %v, want the project's key marked as anchor", identity, isAnchor, err)
	}
}

// The strict decoder and the null scan are the wire's outer guard: a value
// that is not a JSON object, or a null masquerading as a field, never reaches
// the typed decoders.
func TestStrictNavigationDecodeRefusesNonObjectsAndNulls(t *testing.T) {
	t.Parallel()
	var destination map[string]any
	if err := strictNavigationDecode([]byte("[]"), nil, &destination); err == nil {
		t.Error("a non-object value was decoded")
	}
	if err := strictNavigationDecode([]byte("null"), nil, &destination); err == nil {
		t.Error("a null literal was decoded")
	}
	if err := strictNavigationDecode([]byte(`{"generation_id":"g"}`), []string{"generation_id", "revision"}, &destination); err == nil {
		t.Error("a missing required field was decoded")
	}
	if !navigationJSONContainsNull(json.RawMessage("{malformed")) {
		t.Error("a malformed raw value passed the null scan")
	}
	if navigationJSONContainsNull([]byte(`{"a":1}`)) {
		t.Error("a well-formed object was treated as null-containing")
	}
}

// The manifest's raw shape is checked before its typed value: the attention,
// section and catalog objects are exact, sources are an array of at most 64
// exact objects, and the top itself must be an object.
func TestValidateNavigationManifestRawRejectsCorruptedShapes(t *testing.T) {
	t.Parallel()
	manifest := hubapi.NavigationManifest{
		GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision,
		Sources:  hubapi.NavigationArray[hubapi.Source]{{ID: "source", Label: "Source", Kind: "local", Online: true}},
		Sections: hubapi.NavigationSections{Live: hubapi.NavigationResourceDescriptor{Count: 1}},
		Catalogs: hubapi.NavigationCatalogs{Projects: hubapi.NavigationResourceDescriptor{Count: 1}},
	}
	valid := mustJSON(manifest)
	if !validateNavigationManifestRaw(valid) {
		t.Fatal("a well-formed manifest raw was refused")
	}
	if validateNavigationManifestRaw([]byte("[]")) {
		t.Error("a non-object manifest raw was accepted")
	}
	corrupt := func(name string, value any) json.RawMessage {
		return replaceNavigationSchemaJSONField(t, valid, name, value)
	}
	if validateNavigationManifestRaw(corrupt("attentionSummary", map[string]any{"needsYou": 1})) {
		t.Error("an inexact attention summary was accepted")
	}
	if validateNavigationManifestRaw(corrupt("sections", map[string]any{"live": map[string]any{"count": 1, "extra": 0}, "needs_you": map[string]any{"count": 0}, "pin_sections": map[string]any{"count": 0}})) {
		t.Error("a section object with extra fields was accepted")
	}
	if validateNavigationManifestRaw(corrupt("catalogs", map[string]any{"projects": map[string]any{"size": 1}, "archived_projects": map[string]any{"count": 0}, "test_runs": map[string]any{"count": 0}})) {
		t.Error("a catalog object with the wrong fields was accepted")
	}
	if validateNavigationManifestRaw(corrupt("sources", map[string]any{})) {
		t.Error("a non-array sources field was accepted")
	}
	many := make([]map[string]any, 65)
	for index := range many {
		many[index] = map[string]any{"id": fmt.Sprintf("source-%02d", index), "label": "Source", "kind": "local", "online": true}
	}
	if validateNavigationManifestRaw(corrupt("sources", many)) {
		t.Error("more than 64 sources were accepted")
	}
	if validateNavigationManifestRaw(corrupt("sources", []any{map[string]any{"id": "source", "label": "Source", "kind": "local"}})) {
		t.Error("a source object with a missing field was accepted")
	}
	if !validateNavigationManifestRaw(corrupt("sources", []any{map[string]any{"id": "source", "label": "Source", "kind": "local", "online": true, "threadStartIdempotency": true}})) {
		t.Error("a source object with optional threadStartIdempotency was refused")
	}
	if validateNavigationManifestRaw(corrupt("sources", []any{map[string]any{"id": "source", "label": "Source", "kind": "local", "online": true, "extra": true}})) {
		t.Error("a source object with an unknown extra field was accepted")
	}
}

// TestNavigationManifestAcceptsWaitingAttentionCount: the attention summary's
// waiting count is an optional wire field — an older hub omits it — so a
// manifest carries it only when a session rests waiting, and both shapes
// validate. The count is bounded like the other summary counts.
func TestNavigationManifestAcceptsWaitingAttentionCount(t *testing.T) {
	t.Parallel()
	manifest := hubapi.NavigationManifest{
		GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision,
		Sources:  hubapi.NavigationArray[hubapi.Source]{{ID: "source", Label: "Source", Kind: "local", Online: true}},
		Sections: hubapi.NavigationSections{Live: hubapi.NavigationResourceDescriptor{Count: 1}},
		Catalogs: hubapi.NavigationCatalogs{Projects: hubapi.NavigationResourceDescriptor{Count: 1}},
	}
	waiting := manifest
	waiting.AttentionSummary.Waiting = 1
	raw := mustJSON(waiting)
	if !validateNavigationManifestRaw(raw) {
		t.Error("a manifest carrying a waiting count was refused")
	}
	if _, err := validateNavigationMetadata(navigationResourceKey{Kind: navigationResourceManifest}, navigationSchemaGeneration, navigationSchemaRevision, raw); err != nil {
		t.Fatalf("a manifest carrying a waiting count failed metadata validation: %v", err)
	}
	if !validateNavigationManifestRaw(mustJSON(manifest)) {
		t.Error("a manifest with no waiting count was refused")
	}
	negative := waiting
	negative.AttentionSummary.Waiting = -1
	if navigationManifestValuesValid(negative) {
		t.Error("a negative waiting count was accepted")
	}
}

// The manifest's typed values and the project summary are bounded the way
// the wire bounds them: identities are identities, counts are safe
// non-negative integers, and the source list fits the sources the inputs
// admit.
func TestNavigationManifestValuesAndProjectSummaryBounds(t *testing.T) {
	t.Parallel()
	manifest := hubapi.NavigationManifest{
		GenerationID: navigationSchemaGeneration, Revision: navigationSchemaRevision,
		Sources:  hubapi.NavigationArray[hubapi.Source]{{ID: "source", Label: "Source", Kind: "local"}},
		Sections: hubapi.NavigationSections{Live: hubapi.NavigationResourceDescriptor{Count: 1}},
	}
	if !navigationManifestValuesValid(manifest) {
		t.Fatal("a valid manifest value set was refused")
	}
	emptyID := manifest
	emptyID.Sources = hubapi.NavigationArray[hubapi.Source]{{ID: "", Label: "Source", Kind: "local"}}
	if navigationManifestValuesValid(emptyID) {
		t.Error("a source without an ID was accepted")
	}
	negative := manifest
	negative.Sections.Live.Count = -1
	if navigationManifestValuesValid(negative) {
		t.Error("a negative section count was accepted")
	}

	summary := hubapi.NavigationProjectSummary{Key: "schema-project", Name: "Schema Project", SessionCount: 1}
	if !navigationProjectSummaryValid(summary) {
		t.Fatal("a valid project summary was refused")
	}
	oversizeWorkingDir := summary
	oversizeWorkingDir.WorkingDir = strings.Repeat("/", maxNavigationWorkingDirBytes+1)
	if navigationProjectSummaryValid(oversizeWorkingDir) {
		t.Error("an over-long working directory was accepted")
	}
	withRepository := summary
	withRepository.Repository = "github.com/owner/repo"
	if !navigationProjectSummaryValid(withRepository) {
		t.Error("a project summary carrying its repository was refused")
	}
	oversizeRepository := withRepository
	oversizeRepository.Repository = strings.Repeat("r", maxNavigationIdentityBytes+1)
	if navigationProjectSummaryValid(oversizeRepository) {
		t.Error("an over-long repository was accepted")
	}
	tooManySources := summary
	tooManySources.Sources = make(hubapi.NavigationArray[string], maxNavigationProjectSources+1)
	if navigationProjectSummaryValid(tooManySources) {
		t.Error("more sources than the inputs admit were accepted")
	}
	emptySource := summary
	emptySource.Sources = hubapi.NavigationArray[string]{""}
	if navigationProjectSummaryValid(emptySource) {
		t.Error("an empty source name was accepted")
	}
	negativeCount := summary
	negativeCount.SessionCount = -1
	if navigationProjectSummaryValid(negativeCount) {
		t.Error("a negative session count was accepted")
	}
	withMembers := summary
	withMembers.Sources = hubapi.NavigationArray[string]{"local", "host-a"}
	withMembers.Members = hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: "local-project-0123456789", Source: "local", WorkingDir: "/local/repo"},
		{Key: "remote-project-0123456789", Source: "host-a", WorkingDir: "/remote/repo"},
	}
	if !navigationProjectSummaryValid(withMembers) {
		t.Fatal("a valid coalesced project's members were refused")
	}
	tooManyMembers := withMembers
	tooManyMembers.Members = make(hubapi.NavigationArray[hubapi.NavigationProjectMember], maxNavigationProjectMembers+1)
	if navigationProjectSummaryValid(tooManyMembers) {
		t.Error("more members than the bound were accepted")
	}
	duplicateMembers := withMembers
	duplicateMembers.Members = hubapi.NavigationArray[hubapi.NavigationProjectMember]{
		{Key: "same-project-0123456789", Source: "host-a"},
		{Key: "same-project-0123456789", Source: "host-a"},
	}
	if navigationProjectSummaryValid(duplicateMembers) {
		t.Error("duplicate source/project members were accepted")
	}
}

// Entity key syntax accepts only the view's scope prefix and lowercase hex,
// and the exact-slot helper refuses both a wrong count and a missing slot.
func TestNavigationEntityKeySyntaxAndExactSlotsRefuseCorruption(t *testing.T) {
	t.Parallel()
	key := navigationResourceKey{Kind: navigationResourceLive, Offset: 0, Limit: 50}
	valid := navigationEntityKey(key, "session", "local:schema-session")
	if !navigationEntityKeySyntax(key, valid) {
		t.Fatal("a minted entity key failed its own syntax check")
	}
	corrupted := valid[:len(valid)-1] + "g"
	if navigationEntityKeySyntax(key, corrupted) {
		t.Error("a non-hex entity key suffix was accepted")
	}
	if navigationEntityKeySyntax(key, valid+"0") {
		t.Error("an over-long entity key was accepted")
	}
	if navigationHasExactSlots(nil, "children") {
		t.Error("a missing slot set matched an exact slot list")
	}
	if navigationHasExactSlots(map[string]bool{"other": true}, "children") {
		t.Error("a wrong slot name matched an exact slot list")
	}
	if !navigationHasExactSlots(map[string]bool{"children": true}, "children") {
		t.Error("the exact slot set was refused")
	}
}

func TestNormalizeNavigationSectionCreatesCompleteContainers(t *testing.T) {
	object := hubapi.NavigationSectionResource{GenerationID: "g", Revision: 1, Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{{Ref: "local:parent", HostID: "local", SessionID: "parent", Title: "parent", Project: "p", State: "active", Kind: "session", Live: true, RunningJobCount: 1, Children: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{}}}}
	key := navigationResourceKey{Kind: navigationResourceLive}
	got, err := normalizeNavigationResource(key, object)
	if err != nil {
		t.Fatal(err)
	}
	if err := got.Validate("live"); err != nil {
		t.Fatal(err)
	}
	var found bool
	entityKey := navigationEntityKey(key, "session", "local:parent")
	for _, c := range got.Containers {
		if c.Key == navigationOwnedContainerKey(entityKey, "children") {
			found = true
			if len(c.Children) != 0 {
				t.Fatalf("children=%v", c.Children)
			}
		}
	}
	if !found {
		t.Fatal("missing complete child container")
	}
	for _, e := range got.Entities {
		if e.Key == entityKey && string(e.Value) != "" {
			return
		}
	}
	t.Fatal("missing shallow session entity")
}

func TestNormalizeNavigationResourcePreservesFlatSessionPageLimit(t *testing.T) {
	sessions := navigationSessionForest(maxNavigationSectionRows)
	for _, test := range []struct {
		name           string
		key            navigationResourceKey
		object         any
		wantEntities   int
		wantContainers int
	}{
		{
			name: "section",
			key:  navigationResourceKey{Kind: navigationResourceLive, Limit: maxNavigationSectionRows},
			object: hubapi.NavigationSectionResource{
				GenerationID: "g",
				Revision:     1,
				Sessions:     sessions,
			},
			wantEntities:   maxNavigationSectionRows,
			wantContainers: maxNavigationSectionRows + 1,
		},
		{
			name: "project",
			key:  navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "project"},
			object: hubapi.NavigationProjectResource{
				GenerationID: "g",
				Revision:     1,
				Key:          "project",
				Current:      hubapi.NavigationTier{Sessions: sessions},
			},
			wantEntities:   maxNavigationSectionRows + 1,
			wantContainers: maxNavigationSectionRows + 3,
		},
		{
			name: "project page",
			key:  navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "project", Tier: "current", Limit: maxNavigationSectionRows},
			object: hubapi.NavigationProjectPage{
				GenerationID: "g",
				Revision:     1,
				Key:          "project",
				Tier:         "current",
				Sessions:     sessions,
			},
			wantEntities:   maxNavigationSectionRows,
			wantContainers: maxNavigationSectionRows + 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			snapshot, err := normalizeNavigationResource(test.key, test.object)
			if err != nil {
				t.Fatalf("normalize maximum-size %s: %v", test.name, err)
			}
			if len(snapshot.Entities) != test.wantEntities || len(snapshot.Containers) != test.wantContainers {
				t.Fatalf("maximum-size %s graph = %d entities/%d containers, want %d/%d", test.name, len(snapshot.Entities), len(snapshot.Containers), test.wantEntities, test.wantContainers)
			}
		})
	}

	overLimit := navigationSessionForest(maxNavigationSectionRows + 1)
	for _, test := range []struct {
		name   string
		key    navigationResourceKey
		object any
	}{
		{
			name:   "section session count",
			key:    navigationResourceKey{Kind: navigationResourceLive, Limit: maxNavigationSectionRows},
			object: hubapi.NavigationSectionResource{GenerationID: "g", Revision: 1, Sessions: overLimit},
		},
		{
			name: "project aggregate graph",
			key:  navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "project"},
			object: hubapi.NavigationProjectResource{
				GenerationID: "g",
				Revision:     1,
				Key:          "project",
				Current:      hubapi.NavigationTier{Sessions: overLimit},
			},
		},
	} {
		t.Run(test.name+" over limit", func(t *testing.T) {
			if _, err := normalizeNavigationResource(test.key, test.object); err == nil {
				t.Fatalf("normalize accepted %d session nodes, limit is %d", maxNavigationSectionRows+1, maxNavigationSectionRows)
			}
		})
	}
}

func navigationSessionForest(count int) hubapi.NavigationArray[hubapi.NavigationSessionSummary] {
	summary := func(index int) hubapi.NavigationSessionSummary {
		id := fmt.Sprintf("session-%04d", index)
		return hubapi.NavigationSessionSummary{
			Ref:       "local:" + id,
			HostID:    "local",
			SessionID: id,
			Title:     id,
			Project:   "project",
			State:     "idle",
			Kind:      "session",
			Children:  hubapi.NavigationArray[hubapi.NavigationSessionSummary]{},
		}
	}

	forest := make(hubapi.NavigationArray[hubapi.NavigationSessionSummary], count)
	for i := range forest {
		forest[i] = summary(i)
	}

	return forest
}

func TestNavigationViewScopeParityVectors(t *testing.T) {
	tests := []struct {
		key  navigationResourceKey
		want string
	}{
		{
			key:  navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "项目/a|b", Tier: "recent", Offset: 2, Limit: 7},
			want: "nav3/project_page///6aG555uuL2F8Yg/cmVjZW50/2/7",
		},
		{
			key:  navigationResourceKey{Kind: navigationResourceLocation, ID: "源/α:β|?"},
			want: "nav3/location/5rqQL86xOs6yfD8////0/0",
		},
		{
			key:  navigationResourceKey{Kind: navigationResourcePinSection, SectionID: "pins/研发|?", Offset: 3, Limit: 11},
			want: "nav3/pin_section//cGlucy_noJTlj5F8Pw///3/11",
		},
		{
			key:  navigationResourceKey{Kind: navigationResourceLive, Offset: 4, Limit: 0},
			want: "nav3/live/////4/50",
		},
		{
			key:  navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "project", Tier: "current", Offset: 5, Limit: maxNavigationSectionRows + 1},
			want: "nav3/project_page///cHJvamVjdA/Y3VycmVudA/5/50",
		},
		{
			key:  navigationResourceKey{Kind: navigationResourcePinCatalog, Offset: 6, Limit: 0},
			want: "nav3/pin_catalog/////6/100",
		},
		{
			key:  navigationResourceKey{Kind: navigationResourceProjects, Offset: 7, Limit: maxNavigationCatalogRows + 1},
			want: "nav3/projects/////7/100",
		},
		{
			key:  navigationResourceKey{Kind: navigationResourceProject, ProjectKey: "no-project", Catalog: navigationResourceTestRuns},
			want: "nav3/project///bm8tcHJvamVjdA//0/0/catalog/test_runs",
		},
		{
			key:  navigationResourceKey{Kind: navigationResourceProjectPage, ProjectKey: "no-project", Catalog: navigationResourceArchivedProjects, Tier: "current", Offset: 1, Limit: 2},
			want: "nav3/project_page///bm8tcHJvamVjdA/Y3VycmVudA/1/2/catalog/archived_projects",
		},
	}
	for _, test := range tests {
		if got := navigationViewScope(test.key); got != test.want {
			t.Errorf("navigationViewScope(%+v) = %q, want %q", test.key, got, test.want)
		}
	}
}

func TestNormalizeNavigationCatalogRootsIncludeCompleteViewScope(t *testing.T) {
	tests := []struct {
		name   string
		kind   navigationResourceKind
		slot   string
		object any
	}{
		{
			name: "pin catalog",
			kind: navigationResourcePinCatalog,
			slot: "pin_sections",
			object: hubapi.NavigationPinSectionCatalog{GenerationID: "g", Revision: 1, PinSections: hubapi.NavigationArray[hubapi.NavigationPinSectionDescriptor]{
				{ID: "pins", Name: "Pins", Count: 1},
			}},
		},
		{
			name: "project catalog",
			kind: navigationResourceProjects,
			slot: "projects",
			object: hubapi.NavigationProjectCatalog{GenerationID: "g", Revision: 1, Projects: hubapi.NavigationArray[hubapi.NavigationProjectSummary]{
				{Key: "project", Name: "Project", SessionCount: 1},
			}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			firstKey := navigationResourceKey{Kind: test.kind, Offset: 2, Limit: 7}
			secondKey := navigationResourceKey{Kind: test.kind, Offset: 3, Limit: 7}
			first, err := normalizeNavigationResource(firstKey, test.object)
			if err != nil {
				t.Fatal(err)
			}
			second, err := normalizeNavigationResource(secondKey, test.object)
			if err != nil {
				t.Fatal(err)
			}
			firstRoot := navigationRootContainerKey(firstKey, test.slot)
			secondRoot := navigationRootContainerKey(secondKey, test.slot)
			if firstRoot == secondRoot {
				t.Fatal("distinct catalog pages have the same expected root")
			}
			if len(first.Containers) != 1 || first.Containers[0].Key != firstRoot {
				t.Fatalf("first root = %+v, want %q", first.Containers, firstRoot)
			}
			if len(second.Containers) != 1 || second.Containers[0].Key != secondRoot {
				t.Fatalf("second root = %+v, want %q", second.Containers, secondRoot)
			}
			if first.Containers[0].Key == second.Containers[0].Key {
				t.Fatal("catalog roots collide across offset views")
			}
		})
	}
}

func TestNormalizeNavigationRecordsAreStateless(t *testing.T) {
	object := hubapi.NavigationSectionResource{
		GenerationID: "g",
		Revision:     1,
		Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{
			{Ref: "local:stateless", HostID: "local", SessionID: "stateless", Title: "stateless", Project: "p", State: "idle", Kind: "session", Children: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{}},
		},
	}
	snapshot, err := normalizeNavigationResource(navigationResourceKey{Kind: navigationResourceLive, Limit: 50}, object)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range snapshot.Entities {
		wire, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(wire), `"revision"`) {
			t.Fatalf("entity record emitted resource revision: %s", wire)
		}
	}
	for _, record := range snapshot.Containers {
		wire, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(wire), `"revision"`) {
			t.Fatalf("container record emitted resource revision: %s", wire)
		}
	}
}

func TestNormalizeNavigationKeysIncludeCompleteViewScope(t *testing.T) {
	ref := strings.Repeat("r", maxNavigationIdentityBytes)
	sectionID := strings.Repeat("s", maxNavigationIdentityBytes)
	object := hubapi.NavigationSectionResource{
		GenerationID: "generation",
		Revision:     7,
		Sessions: hubapi.NavigationArray[hubapi.NavigationSessionSummary]{{
			Ref:       ref,
			HostID:    "local",
			SessionID: "session",
			Title:     "session",
			Project:   "project",
			State:     "idle",
			Kind:      "session",
			Children:  hubapi.NavigationArray[hubapi.NavigationSessionSummary]{},
		}},
	}
	firstKey := navigationResourceKey{Kind: navigationResourcePinSection, SectionID: sectionID, Offset: 2, Limit: 7, Generation: "generation-a", Revision: 1}
	secondKey := firstKey
	secondKey.Offset++

	first, err := normalizeNavigationResource(firstKey, object)
	if err != nil {
		t.Fatal(err)
	}
	second, err := normalizeNavigationResource(secondKey, object)
	if err != nil {
		t.Fatal(err)
	}
	firstScope, secondScope := navigationViewScope(firstKey), navigationViewScope(secondKey)
	if firstScope == secondScope {
		t.Fatalf("selector scopes collide: %q", firstScope)
	}
	for name, snapshot := range map[string]hubapi.NavigationSnapshot{"first": first, "second": second} {
		scope := map[string]string{"first": firstScope, "second": secondScope}[name]
		for _, entity := range snapshot.Entities {
			if !strings.HasPrefix(entity.Key, scope+"/") {
				t.Errorf("%s entity key %q does not start with complete view scope", name, entity.Key)
			}
			if len(entity.Key) > 2_048 {
				t.Errorf("%s entity key has %d bytes, max 2048", name, len(entity.Key))
			}
		}
		for _, container := range snapshot.Containers {
			if !strings.HasPrefix(container.Key, scope+"/") {
				t.Errorf("%s container key %q does not start with complete view scope", name, container.Key)
			}
			if len(container.Key) > 2_048 {
				t.Errorf("%s container key has %d bytes, max 2048", name, len(container.Key))
			}
		}
	}
	if first.Entities[0].Key == second.Entities[0].Key || first.Containers[0].Key == second.Containers[0].Key {
		t.Fatal("entity or container keys collide across selector views")
	}
}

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

// TestNavigationValueRecordFixtureNamesEveryWireField keeps the shared fixture
// testdata/navigation/value-records.json complete: it names every JSON field of
// every navigation value record, recursively, and nothing else. The client
// codec's test decodes the same file and fails if the codec drops any of it
// (appwire-client/typescript/state/navigation/codec.test.ts), so a field added
// to a type here without its codec entry fails there, where the tolerant codec
// would otherwise drop it without a sound.
func TestNavigationValueRecordFixtureNamesEveryWireField(t *testing.T) {
	raw, err := os.ReadFile("testdata/navigation/value-records.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	records := map[string]reflect.Type{
		"session":     reflect.TypeFor[hubapi.NavigationSessionSummary](),
		"project":     reflect.TypeFor[hubapi.NavigationProjectSummary](),
		"pin_section": reflect.TypeFor[hubapi.NavigationPinSectionDescriptor](),
		"manifest":    reflect.TypeFor[hubapi.NavigationManifest](),
		"location":    reflect.TypeFor[navigationLocationMetadata](),
	}
	if got, want := slices.Sorted(maps.Keys(fixture)), slices.Sorted(maps.Keys(records)); !slices.Equal(got, want) {
		t.Fatalf("fixture records = %v, want %v", got, want)
	}
	for name, typ := range records {
		assertFixtureNamesEveryField(t, name, typ, fixture[name])
	}
	// The hub's own validators accept the fixture, so the codec test decodes a
	// value the hub could really produce.
	live := navigationResourceKey{Kind: navigationResourceLive}
	session := hubapi.NavigationEntityRecord{Key: navigationEntityKey(live, "session", "fixture"), Kind: "session", Value: fixture["session"]}
	if _, _, err := validateNavigationEntity(live, nil, session); err != nil {
		t.Fatalf("fixture session is not a valid hub summary: %v", err)
	}
	manifest := navigationResourceKey{Kind: navigationResourceManifest}
	if _, err := validateNavigationMetadata(manifest, "g", 1, fixture["manifest"]); err != nil {
		t.Fatalf("fixture manifest is not a valid hub manifest: %v", err)
	}
}

// assertFixtureNamesEveryField checks that object carries exactly typ's JSON
// field names, and recurses into every field whose type is itself a record: a
// struct, a pointer to one, or a list of them. A list must hold at least one
// element so its element type is checked too. A session's children stay empty
// (the summary schema requires it), so that list is not recursed into.
func assertFixtureNamesEveryField(t *testing.T, path string, typ reflect.Type, object json.RawMessage) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(object, &fields); err != nil {
		t.Fatalf("%s: not an object: %v", path, err)
	}
	var want []string
	for field := range typ.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		want = append(want, name)
		raw, present := fields[name]
		if !present || name == "children" {
			continue
		}
		elem, list := field.Type, false
		for elem.Kind() == reflect.Pointer || elem.Kind() == reflect.Slice {
			list = list || elem.Kind() == reflect.Slice
			elem = elem.Elem()
		}
		if elem.Kind() != reflect.Struct || elem == reflect.TypeFor[time.Time]() {
			continue
		}
		if !list {
			assertFixtureNamesEveryField(t, path+"."+name, elem, raw)
			continue
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 {
			t.Fatalf("%s.%s: want a non-empty list so its element type is checked", path, name)
		}
		for index, item := range items {
			assertFixtureNamesEveryField(t, fmt.Sprintf("%s.%s[%d]", path, name, index), elem, item)
		}
	}
	slices.Sort(want)
	if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, want) {
		t.Fatalf("%s fields = %v, want every wire field of %s: %v", path, got, typ, want)
	}
}

func TestLoadConfigNavigationCacheBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(path, []byte("navigation_cache_bytes = 1048576\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NavigationCacheBytes != 1<<20 {
		t.Fatalf("navigation_cache_bytes = %d, want %d", cfg.NavigationCacheBytes, 1<<20)
	}
}

func TestLoadConfigDefaultsNavigationCacheBytes(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join(t.TempDir(), "missing.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NavigationCacheBytes != defaultNavigationCacheBytes {
		t.Fatalf("navigation_cache_bytes = %d, want the %d-byte default", cfg.NavigationCacheBytes, defaultNavigationCacheBytes)
	}
}

func TestNavigationServiceAppliesConfiguredCacheBudget(t *testing.T) {
	if !navigationHistoryRetains(t, newTestWebServerWithConfig(t, hubcore.WebConfig{})) {
		t.Fatal("default budget dropped an entry that fits it")
	}
	if navigationHistoryRetains(t, newTestWebServerWithConfig(t, hubcore.WebConfig{NavigationCacheBytes: 1})) {
		t.Fatal("configured budget retained an entry larger than the budget")
	}
}

func TestHubStartupAppliesNavigationCacheBytes(t *testing.T) {
	root, cfg, deps := newTraceMainTestDeps(t)
	configPath := filepath.Join(root, "hub.toml")
	body := fmt.Sprintf("addr = %q\nrun_dir = %q\nstate_glob = %q\npast_index_db = %q\nhub_state_root = %q\nplugin_auto_upgrade = false\nnavigation_cache_bytes = 1\n",
		cfg.Addr, cfg.RunDir, cfg.StateGlob, cfg.PastIndexDB, cfg.HubStateRoot)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	deps.loadConfig = loadConfigForCommandLine
	var served *WebServer
	deps.afterWeb = func(web *WebServer) { served = web }
	var stderr bytes.Buffer
	if err := runMain([]string{"--config", configPath, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	if served == nil {
		t.Fatal("startup built no web server")
	}
	if navigationHistoryRetains(t, served) {
		t.Fatal("startup ignored navigation_cache_bytes: a 1-byte budget retained a history entry")
	}
}

// navigationHistoryRetains reports whether the server's delta history keeps a
// small live-session entry under the server's configured budget.
func navigationHistoryRetains(t *testing.T, web *WebServer) bool {
	t.Helper()
	view := navigationResourceKey{Kind: navigationResourceLive, Limit: 50}
	snapshot, err := normalizeNavigationResource(view, hubapi.NavigationSectionResource{
		GenerationID: "g",
		Revision:     1,
		Sessions:     hubapi.NavigationArray[hubapi.NavigationSessionSummary]{navigationSchemaSession("local:s1", "s1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := appwire.NavigationReadBase{GenerationID: "g", Revision: 1, ETag: "tag-1"}
	if err := web.navigation.history.Remember(view, base, &snapshot); err != nil {
		t.Fatal(err)
	}
	_, ok := web.navigation.history.Lookup(view, base)
	return ok
}

// Sharing pins for the navigation capture's metas projection.
//
// Every capture projects one schema.SessionMeta (1736 bytes) per past row and
// per remote thread. That projection is a pure function of the past index's
// generation and the remote fetch's generation, so a capture whose pair is
// unchanged can read the previous capture's immutable slice instead of
// rebuilding tens of megabytes. Sharing has three obligations: an unchanged
// pair shares, either generation moving rebuilds, and the shared slice carries
// no spare capacity for a reader's append to write into.

// TestNavigationCaptureSharesMetasAcrossUnchangedCaptures pins the steady-state
// capture: the past index and the remote fetch have not moved, so the second
// capture reads the first capture's projection instead of allocating another.
func TestNavigationCaptureSharesMetasAcrossUnchangedCaptures(t *testing.T) {
	// Without sharing a capture pays two per-tick prices: the past index's row
	// listing (472 bytes per row) and the metas projection (1736 bytes per past
	// and remote row). The budgets sit above the per-capture bookkeeping a
	// shared projection still pays and far below a rebuild of either slice.
	tests := []struct {
		name   string
		past   int
		remote int
		budget int64
	}{
		{name: "past rows", past: 4000, budget: 1 << 20},
		// Remote rows add the remote metas values and the fetch's own
		// per-thread work, which the shared projection does not cover.
		{name: "past and remote rows", past: 4000, remote: 200, budget: 3 << 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			web, _ := captureWithRemoteRows(t, tt.past, tt.remote)
			first := web.navigationSnapshotInputs(t.Context())
			second := web.navigationSnapshotInputs(t.Context())
			if got, want := len(second.metas), tt.past+tt.remote; got != want {
				t.Fatalf("capture metas = %d rows, want %d", got, want)
			}

			measurement := testing.Benchmark(func(b *testing.B) {
				web.navigationSnapshotInputs(b.Context())
				b.ReportAllocs()
				for b.Loop() {
					web.navigationSnapshotInputs(b.Context())
				}
			})
			got := measurement.AllocedBytesPerOp()
			t.Logf("unchanged-generation capture of %d rows: %d bytes and %d allocs per capture, budget %d bytes",
				tt.past+tt.remote, got, measurement.AllocsPerOp(), tt.budget)
			if got > tt.budget {
				t.Fatalf("unchanged-generation capture allocated %d bytes for %d rows, budget %d: the capture rebuilt a slice the previous capture already projected",
					got, tt.past+tt.remote, tt.budget)
			}
			if &first.metas[0] != &second.metas[0] {
				t.Fatalf("an unchanged past index and remote fetch rebuilt %d metas instead of sharing the previous capture's projection", len(second.metas))
			}
		})
	}
}

// TestNavigationCaptureSharedMetasMatchAFreshProjection is the identity oracle
// for sharing: the slice a capture reads must equal one projected now from the
// installed rows and the remote fetch, in the same order.
func TestNavigationCaptureSharedMetasMatchAFreshProjection(t *testing.T) {
	web, _ := captureWithRemoteRows(t, 64, 3)
	web.navigationSnapshotInputs(t.Context())
	snapshot := web.navigationSnapshotInputs(t.Context())

	fresh := make([]schema.SessionMeta, 0, len(snapshot.metas))
	for _, entry := range web.cfg.Past.All() {
		row := entry.Row()
		meta := row.Meta()
		// The capture projects the row, so its prompt is the retained title
		// prefix: the full prompt is not resident.
		if meta.OriginalPrompt != row.PromptPrefix {
			t.Fatalf("capture meta prompt = %q, want the row's retained prefix", meta.OriginalPrompt)
		}
		fresh = append(fresh, meta)
	}
	for _, thread := range web.cfg.RemoteThreadCache.Snapshot().Threads {
		meta, _, ok := appThreadTreeEntries(thread)
		if !ok {
			continue
		}
		fresh = append(fresh, meta)
	}
	if !reflect.DeepEqual(snapshot.metas, fresh) {
		t.Fatalf("shared metas differ from a fresh projection of the installed rows and remote fetch: got %d rows, want %d",
			len(snapshot.metas), len(fresh))
	}
}

// TestNavigationCaptureMetasAppendStaysOutOfTheSharedProjection pins the shared
// slice's spare capacity: a reader that appends to a capture's metas must
// allocate, never write past the shared slice's length.
func TestNavigationCaptureMetasAppendStaysOutOfTheSharedProjection(t *testing.T) {
	web, _ := captureWithRemoteRows(t, 3, 0)
	// One thread projects and one cannot (no ref, no source), so the capture
	// builds a slice shorter than the capacity it sized for the fetch: the
	// shape that leaves a reader's append room to race another reader in the
	// shared array.
	web.cfg.RemoteThreadCache.Store(remoteThreadSnapshotForTest([]appwire.Thread{
		{ID: "th_1", Source: "host-a", Evener: appwire.EvenerThread{Ref: "host-a:th_1"}},
		{},
	}, true), nil)
	first := web.navigationSnapshotInputs(t.Context())
	if got, want := len(first.metas), 4; got != want {
		t.Fatalf("capture metas = %d rows, want %d (past rows plus the one projectable remote row)", got, want)
	}
	if got, want := cap(first.metas), len(first.metas); got != want {
		t.Fatalf("capture metas capacity = %d for %d rows: an append can write past the shared projection's length", got, want)
	}
	_ = append(first.metas, schema.SessionMeta{ID: "appended-row"})
	second := web.navigationSnapshotInputs(t.Context())
	for _, meta := range second.metas {
		if meta.ID == "appended-row" {
			t.Fatal("an append to one capture's metas reached the projection the next capture reads")
		}
	}
}

// TestNavigationCaptureRebuildsSharedMetasWhenGenerationsMove pins both halves
// of the sharing key: a past-index install and a remote-fetch publish each make
// the next capture project again.
func TestNavigationCaptureRebuildsSharedMetasWhenGenerationsMove(t *testing.T) {
	t.Run("past index", func(t *testing.T) {
		web, _ := captureWithRemoteRows(t, 3, 0)
		web.navigationSnapshotInputs(t.Context())
		web.cfg.Past.SeedForTest([]schema.SessionMeta{
			{ID: "replacement-a"},
			{ID: "replacement-b"},
			{ID: "replacement-c"},
		})
		after := web.navigationSnapshotInputs(t.Context())
		if got, want := sortedMetaIDs(after.metas), []string{"replacement-a", "replacement-b", "replacement-c"}; !slices.Equal(got, want) {
			t.Fatalf("capture metas after a past-index install = %v, want %v: the shared projection outlived its generation", got, want)
		}
	})
	t.Run("remote fetch", func(t *testing.T) {
		web, _ := captureWithRemoteRows(t, 2, 1)
		web.navigationSnapshotInputs(t.Context())
		threads := []appwire.Thread{{
			ID:     "th_replacement",
			Source: "host-a",
			Evener: appwire.EvenerThread{Ref: "host-a:th_replacement"},
		}}
		web.cfg.RemoteThreadCache.Store(remoteThreadSnapshotForTest(threads, true), nil)
		after := web.navigationSnapshotInputs(t.Context())
		ids := sortedMetaIDs(after.metas)
		if !slices.Contains(ids, "host-a:th_replacement") {
			t.Fatalf("capture metas after a remote publish = %v, want the published remote row", ids)
		}
		if slices.Contains(ids, "host-a:th_0") {
			t.Fatalf("capture metas after a remote publish = %v, still holds the replaced remote row", ids)
		}
	})
}

// sortedMetaIDs returns the metas' IDs in sorted order, so a fixture whose rows
// share a timestamp compares independently of the hub session ordering.
func sortedMetaIDs(metas []schema.SessionMeta) []string {
	ids := make([]string, 0, len(metas))
	for _, meta := range metas {
		ids = append(ids, meta.ID)
	}
	slices.Sort(ids)
	return ids
}

// A Failed row says why (S1c): the failure's headline and its cause's kind,
// provider and HTTP status, the title re-cut to the wire's bound. A crashed
// daemon's row names the hub's own crashed cause, and any other row carries
// no key. The summary has no message to give, so none reaches a row.
func TestNavigationRowsCarryTheFailure(t *testing.T) {
	rows := liveNavigationRows(t, []hubcore.TreeNode{
		{ID: "session-failed", Title: "failed", Kind: "session", State: "errored", Failure: &appwire.ThreadFailure{
			Title: "Provider error", Cause: &appwire.DiagnosticCause{Kind: "provider", Provider: "codex-jesse-fsck.com", Model: "gpt-5.6", Status: 401},
		}},
		{ID: "session-crashed", Title: "crashed", Kind: "session", State: "errored", Failure: &appwire.ThreadFailure{
			Cause: &appwire.DiagnosticCause{Kind: hubapi.NavigationFailureCrashed},
		}},
		{ID: "session-wide", Title: "wide", Kind: "session", State: "errored", Failure: &appwire.ThreadFailure{Title: "Provider\nerror " + strings.Repeat("x", 200)}},
		{ID: "session-quota", Title: "quota", Kind: "session", State: "active", Failure: &appwire.ThreadFailure{
			Title: "Usage limit reached", Cause: &appwire.DiagnosticCause{Kind: "provider", Provider: "oai-jrv", Status: 429},
			ResumesAt: time.Date(2026, 11, 7, 14, 30, 0, 0, time.UTC).UnixMilli(),
		}},
		{ID: "session-idle", Title: "idle", Kind: "session", State: "idle"},
	})
	for id, want := range map[string]string{
		"session-failed":  `{"title":"Provider error","cause_kind":"provider","provider":"codex-jesse-fsck.com","status":401}`,
		"session-crashed": `{"cause_kind":"crashed"}`,
		"session-quota":   `{"title":"Usage limit reached","cause_kind":"provider","provider":"oai-jrv","status":429,"resumes_at":"2026-11-07T14:30:00Z"}`,
	} {
		if got := string(navigationSummaryJSONFields(t, rows[id])["failure"]); got != want {
			t.Errorf("%s failure on the wire = %s, want %s", id, got, want)
		}
	}
	wide := rows["session-wide"].Failure
	if wide == nil || strings.ContainsAny(wide.Title, "\r\n") || utf8.RuneCountInString(wide.Title) > appwire.MaxFailureTitleRunes {
		t.Fatalf("wide failure = %+v, want one line of at most %d runes", wide, appwire.MaxFailureTitleRunes)
	}
	if failure, carried := navigationSummaryJSONFields(t, rows["session-idle"])["failure"]; carried {
		t.Fatalf("a row that is not failed carries %s", failure)
	}
}

// A session whose model call waits out a usage limit is working, not Failed,
// and its daemon's thread carries the limit's summary with the time the call
// resumes. That summary must survive the hub's own tree builder onto the
// working row the web rail and the phone Board read, while a working row
// with no resume time still carries no failure.
func TestNavigationRowsCarryAQuotaWaitFromAWorkingThread(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	resumesAt := now.Add(2 * time.Hour)
	thread := func(id string, failure *appwire.ThreadFailure) hubcore.LiveEntry {
		t.Helper()
		_, entry, ok := appThreadTreeEntries(appwire.Thread{
			ID: id, Source: "local", ModelProvider: "gpt-5.6",
			Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
			Evener: appwire.EvenerThread{Ref: "local:" + id, Failure: failure},
		})
		if !ok {
			t.Fatalf("appThreadTreeEntries rejected %s", id)
		}
		entry.PID = len(id)
		return entry
	}
	live := []hubcore.LiveEntry{
		thread("01WAITING", &appwire.ThreadFailure{
			Title: "Usage limit reached", Cause: &appwire.DiagnosticCause{Kind: "provider", Provider: "oai-jrv", Status: 429},
			ResumesAt: resumesAt.UnixMilli(),
		}),
		thread("01WORKING", &appwire.ThreadFailure{Title: "Provider error", Cause: &appwire.DiagnosticCause{Kind: "provider", Status: 500}}),
	}
	var metas []schema.SessionMeta
	liveIDs := map[string]bool{}
	for _, entry := range live {
		liveIDs[entry.SessionID] = true
		metas = append(metas, schema.SessionMeta{ID: entry.SessionID, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}})
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: buildTreeAtResolved(metas, live, nil, now), Live: liveIDs})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]hubapi.NavigationSessionSummary{}
	for _, row := range projection.LivePage(0, 0).Sessions {
		rows[row.SessionID] = row
	}
	waiting, listed := rows["01WAITING"]
	if !listed || hubcore.NormalizeState(waiting.State) == "errored" {
		t.Fatalf("waiting row = %+v (listed %v), want a working row", waiting, listed)
	}
	if waiting.Failure == nil || waiting.Failure.ResumesAt == nil || !waiting.Failure.ResumesAt.Equal(resumesAt) || waiting.Failure.Status != 429 {
		t.Fatalf("waiting row failure = %+v, want the usage limit resuming at %v", waiting.Failure, resumesAt)
	}
	if working := rows["01WORKING"]; working.Failure != nil {
		t.Fatalf("a working row with no resume time carries the failure %+v", working.Failure)
	}
}

// A summary with nothing to say (no title, and no cause kind), which only a
// malformed daemon answer can carry, is dropped from its row instead of
// failing the whole resource; the row stays Failed.
func TestNavigationRowsDropAFailureWithNothingToSay(t *testing.T) {
	rows := liveNavigationRows(t, []hubcore.TreeNode{
		{ID: "session-blank", Title: "blank", Kind: "session", State: "errored", Failure: &appwire.ThreadFailure{Title: " \n "}},
		{ID: "session-kindless", Title: "kindless", Kind: "session", State: "errored", Failure: &appwire.ThreadFailure{Cause: &appwire.DiagnosticCause{Provider: "openai", Status: 500}}},
	})
	for _, id := range []string{"session-blank", "session-kindless"} {
		row, listed := rows[id]
		if !listed || row.State != "errored" || row.Failure != nil {
			t.Errorf("%s = %+v (listed %v), want the Failed row listed without a failure", id, row.Failure, listed)
		}
	}
}

// The hub schema refuses a failure the codec would refuse, and a title the
// projector's cut never yields.
func TestNavigationSchemaBoundsTheFailure(t *testing.T) {
	session := navigationSchemaSession("local:schema-session", "schema-session")
	session.Failure = &hubapi.NavigationFailure{
		Title:     strings.Repeat("é", appwire.MaxFailureTitleRunes),
		CauseKind: "provider",
		Provider:  strings.Repeat("p", maxNavigationIdentityBytes),
		Status:    401,
	}
	if !navigationSessionValueValid(session) {
		t.Fatal("a failure at every bound was refused")
	}
	for name, failure := range map[string]hubapi.NavigationFailure{
		"nothing to say":                     {},
		"a status alone":                     {Status: 500},
		"a title past its bound":             {Title: strings.Repeat("é", appwire.MaxFailureTitleRunes+1)},
		"a title with a line break":          {Title: "Provider\nerror"},
		"a provider past the identity bound": {CauseKind: "provider", Provider: strings.Repeat("p", maxNavigationIdentityBytes+1)},
		"invalid UTF-8 in the cause kind":    {CauseKind: "prov\xffider"},
		"a negative status":                  {CauseKind: "provider", Status: -1},
	} {
		session.Failure = &failure
		if navigationSessionValueValid(session) {
			t.Errorf("a failure with %s was accepted", name)
		}
	}
}

// A cloned summary owns its failure, the resume time included.
func TestCloneNavigationSummaryOwnsTheFailure(t *testing.T) {
	resumesAt := time.Date(2026, 11, 7, 14, 30, 0, 0, time.UTC)
	originalResumesAt := resumesAt
	original := hubapi.NavigationSessionSummary{Failure: &hubapi.NavigationFailure{Title: "Provider error", CauseKind: "provider", Status: 401, ResumesAt: &originalResumesAt}}
	clone := cloneNavigationSummary(original)
	original.Failure.Status = 500
	*original.Failure.ResumesAt = resumesAt.Add(time.Hour)
	if clone.Failure == nil || clone.Failure.Status != 401 || !clone.Failure.ResumesAt.Equal(resumesAt) {
		t.Fatalf("clone failure = %+v, want its own copy", clone.Failure)
	}
}
