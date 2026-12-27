package sandbox

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// TestResolveReadsEachIdentityOnce proves one resolution reads a directory's
// identity a bounded number of times however many masks and content roots it
// judges. The same ancestors were once compared by identity with every mask,
// rereading each of them per mask, and those reads were the larger part of
// what resolving a policy costs, which is what the test suite's CPU budget
// measures.
func TestResolveReadsEachIdentityOnce(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	skills := filepath.Join(home, ".config", "evener", "skills")
	for _, dir := range []string{filepath.Join(cache, "mkt", "plugin", "abc"), filepath.Join(skills, "mine")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	original := identityStat
	var mu sync.Mutex
	reads := map[string]int{}
	identityStat = func(p string) (os.FileInfo, error) {
		mu.Lock()
		reads[p]++
		mu.Unlock()
		return original(p)
	}
	t.Cleanup(func() { identityStat = original })

	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache, skills}
	facts.EvenerManagedContentRoots = []string{cache}
	if _, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, facts, materializeWorkspace(t, MainCheckout)); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	// A few separate judgments may each read a path once; a per-mask reread
	// runs to the mask count.
	const mostReadsAllowed = 4
	for _, p := range slices.Sorted(maps.Keys(reads)) {
		if reads[p] > mostReadsAllowed {
			t.Errorf("resolution read the identity of %s %d times, at most %d allowed", p, reads[p], mostReadsAllowed)
		}
	}
}
