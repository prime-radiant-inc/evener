package provider

import (
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/llm/registry"
)

// TestResolveUnknownInstanceNamesTheAvailableOnes pins that Resolve reports
// the registry's own unknown-instance error with the configured instances,
// and rejects an empty model half as ErrEmptyModelReference rather than a
// lookup miss.
func TestResolveUnknownInstanceNamesTheAvailableOnes(t *testing.T) {
	r := fixtureRegistry(t)
	_, err := Resolve(r, "nope/model")
	if err == nil || !strings.Contains(err.Error(), `unknown instance "nope"`) || !strings.Contains(err.Error(), "anthropic") {
		t.Fatalf("want the registry's unknown-instance error, got %v", err)
	}
	if _, err := Resolve(r, "anthropic/"); err == nil || !errors.Is(err, registry.ErrEmptyModelReference) {
		t.Fatalf("an empty model half is a bad reference, got %v", err)
	}
	for _, ref := range []string{"", "   ", "missing/model"} {
		if got, err := Resolve(r, ref); got != nil || err == nil {
			t.Fatalf("Resolve(%q) = %v, %v; want no profile and an error", ref, got, err)
		}
	}
	// A bare model resolves on the default instance, so the ref the CLI
	// rejects the registry still accepts.
	p, err := Resolve(r, "claude-opus-5")
	if err != nil {
		t.Fatalf("bare model on the default instance: %v", err)
	}
	if p.ID() == "" || p.Model() != "claude-opus-5" {
		t.Fatalf("bare model resolved to %s/%s", p.ID(), p.Model())
	}
}

// TestResolveCodexAllowlist pins §7.3's one exception: the Codex transport
// serves a fixed roster, so an id off it fails to resolve at all.
func TestResolveCodexAllowlist(t *testing.T) {
	r := fixtureRegistry(t)
	if _, err := Resolve(r, "openai-codex/gpt-5.6"); err != nil {
		t.Fatalf("an allowlisted Codex model resolves without a credential: %v", err)
	}
	_, err := Resolve(r, "openai-codex/not-on-the-allowlist")
	if err == nil || !errors.Is(err, registry.ErrCodexModelNotListed) {
		t.Fatalf("want the Codex allowlist error, got %v", err)
	}
}
