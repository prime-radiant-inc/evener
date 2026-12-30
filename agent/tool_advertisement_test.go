package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/llm"
)

// assertToolAdvertisementIsComplete checks that one advertised version carries
// matching parts: the measured size of exactly its own list, and a full schema
// beside every deferred stub and a stub beside every full schema.
func assertToolAdvertisementIsComplete(t *testing.T, a toolcatalog.Advertisement) {
	t.Helper()
	if got, want := a.JSONBytes, serializeToolDefsSize(t, a.Advertised); got != want {
		t.Fatalf("advertised jsonBytes = %d, want the serialized list's %d", got, want)
	}
	isStub := func(td llm.ToolDefinition) bool {
		additional, _ := td.Parameters["additionalProperties"].(bool)
		return td.Description == "" && additional
	}
	stubs := map[string]bool{}
	for _, td := range a.Advertised {
		if isStub(td) {
			stubs[td.Name] = true
		}
	}
	if len(stubs) != len(a.DeferredFull) {
		t.Fatalf("advertised %d deferred stubs, but the version carries %d full schemas", len(stubs), len(a.DeferredFull))
	}
	for canonical, full := range a.DeferredFull {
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
	if before.Generation == 0 {
		t.Fatal("fixture session installed no tool advertisement")
	}
	if len(before.Advertised) == 0 {
		t.Fatal("fixture session advertised no tools")
	}
	assertToolAdvertisementIsComplete(t, before)

	public := s.ToolDefinitions()
	public[0].Name = "mutated_through_copy"
	s.mu.Lock()
	untouched := s.toolAdvert.Advertised[0].Name
	s.mu.Unlock()
	if untouched == "mutated_through_copy" {
		t.Fatal("ToolDefinitions handed out the advertised list itself rather than a copy")
	}
	if untouched != before.Advertised[0].Name {
		t.Fatalf("advertised first tool changed from %q to %q without a rebuild", before.Advertised[0].Name, untouched)
	}

	s.registerTool("advert_probe_tool", "test-only: measures advertised versions", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return "done", nil })
	s.mu.Lock()
	after := s.toolAdvert
	s.mu.Unlock()
	if got, want := after.Generation, before.Generation+1; got != want {
		t.Fatalf("generation after rebuild = %d, want %d", got, want)
	}
	assertToolAdvertisementIsComplete(t, after)
	if after.JSONBytes <= before.JSONBytes {
		t.Fatalf("advertised jsonBytes after adding a tool = %d, want more than %d", after.JSONBytes, before.JSONBytes)
	}
	if !hasToolDef(after.Advertised, "advert_probe_tool") {
		t.Fatal("newly registered tool is not advertised after the rebuild")
	}
	// The version captured before the rebuild keeps describing its own list.
	assertToolAdvertisementIsComplete(t, before)
	if hasToolDef(before.Advertised, "advert_probe_tool") {
		t.Fatal("the earlier version absorbed a tool registered after it was captured")
	}
}

// Clearing a goal retires its tool and the measurement of the larger list.
func TestToolAdvertisementResetClearsAndAdvances(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if _, err := s.SetGoal(tripwireCtx(t), "review files"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	before := s.toolAdvert
	s.mu.Unlock()
	if err := s.ClearGoal(); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	after := s.toolAdvert
	s.mu.Unlock()
	if !hasToolDef(before.Advertised, "update_goal") || hasToolDef(after.Advertised, "update_goal") {
		t.Fatal("clearing the goal did not retire update_goal")
	}
	assertToolAdvertisementIsComplete(t, after)
	if after.Generation <= before.Generation || after.JSONBytes >= before.JSONBytes {
		t.Fatalf("generation %d -> %d, advertised bytes %d -> %d", before.Generation, after.Generation, before.JSONBytes, after.JSONBytes)
	}
}
