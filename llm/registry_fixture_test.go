package llm

import (
	"cmp"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/llm/registry"
)

// fixtureVendors are the vendors most tests base an instance on. azure is the
// target of an anthropic alias.
var fixtureVendors = []string{"openai", "anthropic", "google", "azure"}

// fixtureVendorCatalog is the embedded catalog cut down to fixtureVendors.
var fixtureVendorCatalog = sync.OnceValues(func() ([]byte, error) {
	raw, _, err := registry.EmbeddedSnapshot()
	if err != nil {
		return nil, err
	}
	var catalog map[string]json.RawMessage
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return nil, err
	}
	kept := map[string]json.RawMessage{}
	for _, vendor := range fixtureVendors {
		if catalog[vendor] == nil {
			return nil, fmt.Errorf("the embedded catalog has no %q", vendor)
		}
		kept[vendor] = catalog[vendor]
	}
	return json.Marshal(kept)
})

// LoadFixtureRegistry loads a hermetic registry serving instances. Folding the
// whole embedded catalog costs tens of milliseconds a load, so instances based
// only on fixtureVendors load from those vendors' part of it, where they get
// the same rows.
func LoadFixtureRegistry(t testing.TB, instances map[string]registry.Provider) *registry.Registry {
	t.Helper()
	var opts []registry.Option
	if instancesUseOnly(instances, fixtureVendors) {
		catalog, err := fixtureVendorCatalog()
		if err != nil {
			t.Fatalf("fixture catalog: %v", err)
		}
		opts = append(opts, registry.WithSnapshot(catalog))
	}
	return loadHermeticRegistry(t, instances, opts...)
}

func instancesUseOnly(instances map[string]registry.Provider, vendors []string) bool {
	for name, instance := range instances {
		if !slices.Contains(vendors, cmp.Or(instance.Base, name)) {
			return false
		}
	}
	return true
}

func loadHermeticRegistry(t testing.TB, instances map[string]registry.Provider, opts ...registry.Option) *registry.Registry {
	t.Helper()
	r, err := registry.Load(append(opts,
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(instances),
	)...)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	return r
}

// An instance resolves every model the same from the fixture catalog as from
// the whole embedded one.
func TestFixtureRegistryMatchesTheEmbeddedCatalog(t *testing.T) {
	t.Parallel()
	instances := map[string]registry.Provider{}
	for _, vendor := range fixtureVendors {
		instances["fixture-"+vendor] = registry.Provider{Base: vendor, APIKey: "k", Transport: registry.Transport{BaseURL: "http://127.0.0.1:9"}}
	}
	fixture, embedded := LoadFixtureRegistry(t, instances), loadHermeticRegistry(t, instances)
	for name := range instances {
		got, err := fixture.ListedModels(name)
		if err != nil {
			t.Fatal(err)
		}
		want, err := embedded.ListedModels(name)
		if err != nil {
			t.Fatal(err)
		}
		if len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the fixture catalog lists %d models, the embedded one %d, or their rows differ", name, len(got), len(want))
		}
		gotUnlisted, err := fixture.Resolve(name + "/unlisted-model")
		if err != nil {
			t.Fatal(err)
		}
		if wantUnlisted, err := embedded.Resolve(name + "/unlisted-model"); err != nil || !reflect.DeepEqual(gotUnlisted, wantUnlisted) {
			t.Errorf("%s resolves an unlisted model to %+v, want %+v (%v)", name, gotUnlisted, wantUnlisted, err)
		}
	}
}
