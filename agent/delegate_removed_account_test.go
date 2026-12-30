package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm/registry"
)

// Only a failure that a change of the settings alone can clear ends the tries
// at once; an account that is there but does not work keeps them.
func TestRemovedFromSettings(t *testing.T) {
	config := filepath.Join(t.TempDir(), "providers.toml")
	if err := os.WriteFile(config, []byte(`
[providers.anthropic.models."claude-opus-4-6"]
disabled = true

[providers.broken]
base = "no-such-provider"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load(
		registry.WithConfigPath(config),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithOffline(true),
		registry.WithoutCache(),
	)
	if err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]bool{
		"spare/some-model":            true,
		"anthropic/claude-opus-4-6":   true,
		"broken/some-model":           false,
		"anthropic/claude-sonnet-4-6": false,
	} {
		_, err := r.Resolve(ref)
		if err != nil {
			err = fmt.Errorf("resolve committed delegate profile: %w", err)
		}
		if got := removedFromSettings(err); got != want {
			t.Errorf("%s: removed = %v, want %v (error %v)", ref, got, want, err)
		}
	}
	if _, err := r.Resolve("broken/some-model"); err == nil {
		t.Error("the broken account resolved, so it proves nothing")
	}
}

// A helper whose account the settings no longer hold cannot be restored. What
// it is owed reaches the root at the first try, long before the give-up limit.
func TestAttentionOfAHelperWithoutItsAccountReachesTheRootAtOnce(t *testing.T) {
	fenced := newFencedGrandchildAttention(t)
	root, fixture := fenced.root, fenced.fixture
	root.resolveProfile = func(ref string) (*provider.Profile, error) {
		return nil, fmt.Errorf("resolve %q: %w", ref, registry.ErrUnknownInstance)
	}

	root.drivePendingDelegateAttention()

	rootFold, err := attentionfold.Read(transcriptPath(fixture.stateDir, fixture.meta.ID), fixture.meta.ID)
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := rootFold.Content[fenced.attentionID].Text(); got != "undelivered grandchild message" {
		t.Fatalf("root attention content = %q, want the grandchild's original message handed over", got)
	}
}
