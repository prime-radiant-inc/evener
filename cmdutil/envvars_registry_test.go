package cmdutil

import (
	"maps"
	"os"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/loopbackguard"
	"primeradiant.com/evener/llm/registry"
)

// TestEveryRegistryEnvVarIsDeclared pins that envvars declares every
// environment variable the provider registry reads: an instance's
// api_key_env names, the vars_env names its base URL is built from, and the
// host-rule variables the loader consults directly.
//
// The list that isolates tests from a developer's environment
// (loopbackguard.HostConfigEnvVars) is derived from envvars.All(), and
// `evener doctor` names variables from the same roster. A variable the
// registry reads but envvars does not declare is therefore one no test clears
// and no report mentions — a stray value on a developer machine silently
// configures an instance. One the list leaves out reaches the tests although
// it is declared. HOME is the exception: test setups redirect it.
//
// The registry is loaded with an environment that answers every lookup, so
// every implicit provider resolves a credential and every base URL
// substitutes, and with one that answers none, so the names read only after
// another came up empty are asked for too: what the recorder collects is the
// whole set the registry can read, not just the subset a bare machine happens
// to set.
func TestEveryRegistryEnvVarIsDeclared(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	for _, answer := range []string{"set", ""} {
		r, err := registry.Load(
			registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
			registry.WithStateRoot(t.TempDir()),
			registry.WithEnv(func(name string) (string, bool) {
				mu.Lock()
				seen[name] = true
				mu.Unlock()
				return answer, answer != ""
			}),
		)
		if err != nil {
			t.Fatalf("registry.Load: %v", err)
		}
		// Instances() resolves each record's credential and base URL, which is
		// where api_key_env and vars_env are read.
		if instances := r.Instances(); answer != "" && len(instances) == 0 {
			t.Fatal("no instances resolved; the recorder would prove nothing")
		}
	}

	cleared := map[string]bool{envvars.Home.Name: true}
	for _, v := range loopbackguard.HostConfigEnvVars() {
		cleared[v.Name] = true
	}
	// A run that opts in to real services keeps its provider settings.
	live := loopbackguard.OptedIn(os.Environ())

	mu.Lock()
	defer mu.Unlock()
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		if _, ok := envvars.Find(name); !ok {
			t.Errorf("the registry reads %s, which envvars does not declare", name)
		} else if !cleared[name] && !live {
			t.Errorf("the registry reads %s, which test setups leave in place", name)
		}
	}
}
