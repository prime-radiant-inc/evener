package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/llm"
)

// assertToolAdvertisementIsComplete checks that one advertised version carries
// matching parts: the measured size of exactly its own list, and a full schema
// beside every deferred stub and a stub beside every full schema.
func assertToolAdvertisementIsComplete(t *testing.T, a toolAdvertisement) {
	t.Helper()
	if got, want := a.jsonBytes, serializeToolDefsSize(t, a.advertised); got != want {
		t.Fatalf("advertised jsonBytes = %d, want the serialized list's %d", got, want)
	}
	isStub := func(td llm.ToolDefinition) bool {
		additional, _ := td.Parameters["additionalProperties"].(bool)
		return td.Description == "" && additional
	}
	stubs := map[string]bool{}
	for _, td := range a.advertised {
		if isStub(td) {
			stubs[td.Name] = true
		}
	}
	if len(stubs) != len(a.deferredFull) {
		t.Fatalf("advertised %d deferred stubs, but the version carries %d full schemas", len(stubs), len(a.deferredFull))
	}
	for canonical, full := range a.deferredFull {
		if !stubs[full.Name] {
			t.Fatalf("deferred tool %q has a full schema under wire name %q but no advertised stub", canonical, full.Name)
		}
		if full.Name == "" || full.Description == "" {
			t.Fatalf("deferred tool %q carries no provider-facing schema", canonical)
		}
	}
}

// TestToolAdvertisementRebuildInstallsOneVersion pins the owner's contract on
// the real rebuild path: a rebuild measures and installs a complete version
// under the session lock, advances the generation, and leaves the version a
// reader already holds unchanged.
func TestToolAdvertisementRebuildInstallsOneVersion(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.mu.Lock()
	before := s.toolAdvert
	s.mu.Unlock()
	if before.generation == 0 {
		t.Fatal("fixture session installed no tool advertisement")
	}
	if len(before.advertised) == 0 {
		t.Fatal("fixture session advertised no tools")
	}
	assertToolAdvertisementIsComplete(t, before)

	public := s.ToolDefinitions()
	public[0].Name = "mutated_through_copy"
	s.mu.Lock()
	untouched := s.toolAdvert.advertised[0].Name
	s.mu.Unlock()
	if untouched == "mutated_through_copy" {
		t.Fatal("ToolDefinitions handed out the advertised list itself rather than a copy")
	}
	if untouched != before.advertised[0].Name {
		t.Fatalf("advertised first tool changed from %q to %q without a rebuild", before.advertised[0].Name, untouched)
	}

	s.registerTool("advert_probe_tool", "test-only: measures advertised versions", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return "done", nil })
	s.mu.Lock()
	after := s.toolAdvert
	s.mu.Unlock()
	if got, want := after.generation, before.generation+1; got != want {
		t.Fatalf("generation after rebuild = %d, want %d", got, want)
	}
	assertToolAdvertisementIsComplete(t, after)
	if after.jsonBytes <= before.jsonBytes {
		t.Fatalf("advertised jsonBytes after adding a tool = %d, want more than %d", after.jsonBytes, before.jsonBytes)
	}
	if !hasToolDef(after.advertised, "advert_probe_tool") {
		t.Fatal("newly registered tool is not advertised after the rebuild")
	}
	// The version captured before the rebuild keeps describing its own list.
	assertToolAdvertisementIsComplete(t, before)
	if hasToolDef(before.advertised, "advert_probe_tool") {
		t.Fatal("the earlier version absorbed a tool registered after it was captured")
	}
}

// TestToolAdvertisementResetClearsAndAdvances covers the no-registry path: an
// empty version replaces the advertised one, still counts as a new version so
// a measurement taken against the old list cannot be mistaken for current.
func TestToolAdvertisementResetClearsAndAdvances(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.mu.Lock()
	before := s.toolAdvert
	reg := s.reg
	s.reg = nil
	s.rebuildToolDefsCache()
	cleared := s.toolAdvert
	s.reg = reg
	s.rebuildToolDefsCache()
	restored := s.toolAdvert
	s.mu.Unlock()

	if cleared.advertised != nil || cleared.deferredFull != nil || cleared.jsonBytes != 0 {
		t.Fatalf("reset version is not empty: %d advertised, %d deferred, %d bytes",
			len(cleared.advertised), len(cleared.deferredFull), cleared.jsonBytes)
	}
	if got, want := cleared.generation, before.generation+1; got != want {
		t.Fatalf("generation after reset = %d, want %d", got, want)
	}
	if got, want := restored.generation, cleared.generation+1; got != want {
		t.Fatalf("generation after restoring the registry = %d, want %d", got, want)
	}
	assertToolAdvertisementIsComplete(t, restored)
	if len(restored.advertised) != len(before.advertised) {
		t.Fatalf("restored advertisement lists %d tools, want the original %d", len(restored.advertised), len(before.advertised))
	}
}
