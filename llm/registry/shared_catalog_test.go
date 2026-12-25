package registry

import (
	"encoding/json"
	"reflect"
	"sync"
	"testing"
)

// loadShared loads a registry on the embedded catalog and overlay, which every
// load in the process shares, with instances that merge their own values onto
// curated records.
func loadShared(t *testing.T, env map[string]string) *Registry {
	t.Helper()
	r, err := Load(
		WithOffline(true), WithoutCache(), WithNoUserLayer(), WithStateRoot(t.TempDir()),
		WithEnv(func(name string) (string, bool) { v, ok := env[name]; return v, ok }),
		WithInstances(map[string]Provider{
			"openai":    {APIKey: "k"},
			"anthropic": {APIKey: "k"},
			"mine": {
				Base: "openai", APIKey: "k", Headers: map[string]string{"X-Mine": "1"},
				Transport: Transport{Vars: map[string]string{"MINE": "1"}, Body: map[string]any{"mine": true}},
				Models:    map[string]Model{"gpt-5.2": {Headers: map[string]string{"X-Row": "1"}, Transport: &Transport{Body: map[string]any{"row": true}}}},
			},
			"few": {Base: "openrouter", APIKey: "k", InheritModelsMatching: []string{"anthropic/*"}},
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// handedOut is everything r returns for its curated ids and its instances.
func handedOut(t *testing.T, r *Registry) []any {
	t.Helper()
	must := func(v any, err error) any {
		if err != nil {
			t.Error(err)
		}
		return v
	}
	out := []any{r.Instances(), r.Warnings()}
	for _, id := range r.ProviderIDs() {
		provider, _ := r.Provider(id)
		unset, problems := r.UnresolvedBaseURL(id)
		out = append(out, &provider, r.TemplateVarsEnv(id), unset, problems)
		models, err := r.CatalogModelIDs(id)
		out = append(out, must(models, err))
		// One row of each provider, and every row of the instances below.
		for _, model := range models[:min(len(models), 1)] {
			if res, err := r.ResolveCatalog(id, model); err == nil {
				out = append(out, &res)
			}
		}
	}
	for _, instance := range []string{"openai", "anthropic", "mine", "few"} {
		res, err := r.ResolveInstance(instance)
		out = append(out, must(&res, err))
		for _, list := range []func(string) (any, error){
			func(name string) (any, error) { return r.ListedModels(name) },
			func(name string) (any, error) { return r.InstanceModels(name) },
		} {
			out = append(out, must(list(instance)))
		}
	}
	return out
}

func encodeAll(t *testing.T, values []any) []string {
	t.Helper()
	out := make([]string, len(values))
	for i, v := range values {
		b, err := json.Marshal(v)
		if err != nil {
			t.Error(err)
		}
		out[i] = string(b)
	}
	return out
}

// overwrite changes everything a caller can reach from v: what its pointers
// point at, its slices' elements and its maps' entries.
func overwrite(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			overwrite(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				overwrite(v.Field(i))
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			overwrite(v.Index(i))
		}
	case reflect.Map:
		for _, key := range v.MapKeys() {
			overwrite(v.MapIndex(key))
			v.SetMapIndex(key, reflect.Zero(v.Type().Elem()))
		}
	case reflect.Bool:
		if v.CanSet() {
			v.SetBool(!v.Bool())
		}
	case reflect.Int:
		if v.CanSet() {
			v.SetInt(v.Int() + 1)
		}
	case reflect.Float64:
		if v.CanSet() {
			v.SetFloat(v.Float() + 1)
		}
	case reflect.String:
		if v.CanSet() {
			v.SetString(v.String() + " overwritten")
		}
	}
}

// Loads share the embedded catalog's records. Whatever a caller does with what
// one registry returned, no registry answers differently, and under the race
// detector no load or caller writes to what another reads.
func TestCallersCannotChangeTheSharedCatalog(t *testing.T) {
	t.Parallel()
	want := encodeAll(t, handedOut(t, loadShared(t, nil)))
	registries := make([]*Registry, 2)
	var wg sync.WaitGroup
	for i := range registries {
		wg.Go(func() {
			r := loadShared(t, nil)
			registries[i] = r
			for _, v := range handedOut(t, r) {
				overwrite(reflect.ValueOf(v))
			}
		})
	}
	wg.Wait()
	for i, r := range append(registries, loadShared(t, nil)) {
		got := encodeAll(t, handedOut(t, r))
		if len(got) != len(want) {
			t.Fatalf("registry %d returns %d values, want %d", i, len(got), len(want))
		}
		var changed []int
		for j := range want {
			if got[j] != want[j] {
				changed = append(changed, j)
			}
		}
		if len(changed) > 0 {
			j := changed[0]
			t.Errorf("registry %d: %d of %d values changed, the first from\n%.2000s\nto\n%.2000s", i, len(changed), len(want), want[j], got[j])
		}
	}
}

// Whether a curated provider's base URL resolves depends on the environment of
// the load that asks, not on the loads that came before it.
func TestLoadsKeepTheirOwnEnvironment(t *testing.T) {
	t.Parallel()
	hidden := func(r *Registry) bool {
		provider, ok := r.Provider("google-vertex")
		if !ok {
			t.Fatal("the embedded catalog has no google-vertex")
		}
		return provider.Hidden
	}
	bare := loadShared(t, nil)
	set := loadShared(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "global"})
	if !hidden(bare) || hidden(set) || !hidden(loadShared(t, nil)) {
		t.Errorf("google-vertex hidden = %v without its variables and %v with them, want true and false", hidden(bare), hidden(set))
	}
}
