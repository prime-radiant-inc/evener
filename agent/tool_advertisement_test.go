package agent

import (
	"context"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/events"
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

// serializeToolDefsSize measures a definition list the way the estimator
// bills it, independently of the cache under test.
func serializeToolDefsSize(t *testing.T, defs any) int {
	t.Helper()
	b, err := json.Marshal(defs)
	if err != nil {
		t.Fatalf("marshal tool defs: %v", err)
	}
	return len(b)
}

// TestCachedToolDefsJSONBytesTracksTheCachedList pins the cache's one
// invariant: the byte count a request stamps is exactly the serialized length
// of the tool list beside it. A rebuild that changes the list without
// re-measuring it would price every later round from a stale length, which
// silently changes the estimate rather than merely serving a stale cache
// (#6406).
func TestCachedToolDefsJSONBytesTracksTheCachedList(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	advert := s.toolAdvert
	if len(advert.Advertised) == 0 {
		t.Fatal("fixture session advertised no tools")
	}
	if got, want := advert.JSONBytes, serializeToolDefsSize(t, advert.Advertised); got != want {
		t.Fatalf("advertised jsonBytes = %d, want %d", got, want)
	}
	before := advert.JSONBytes

	// registerTool is the lifecycle path that grows the advertised list at
	// runtime; it rebuilds the cache, so the byte count must move with it.
	s.registerTool("byte_probe_tool", "test-only: measures cache invalidation", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) { return "done", nil })
	s.mu.Lock()
	advert = s.toolAdvert
	s.mu.Unlock()
	defs, bytes := advert.Advertised, advert.JSONBytes
	if got, want := bytes, serializeToolDefsSize(t, defs); got != want {
		t.Fatalf("after registering a tool advertised jsonBytes = %d, want %d", got, want)
	}
	if bytes <= before {
		t.Fatalf("after registering a tool advertised jsonBytes = %d, want more than %d", bytes, before)
	}

	// A request built from that snapshot carries exactly the cached length.
	built := s.buildModelRequest(s.currentProfile(), "sys", nil, defs, "", bytes)
	if built.ToolsJSONBytes != bytes {
		t.Fatalf("built request ToolsJSONBytes = %d, want the cached %d", built.ToolsJSONBytes, bytes)
	}
	if len(built.Tools) == 0 {
		t.Fatal("built request carried no tools")
	}
}

// TestPreparedRoundRequestCarriesTheToolByteStamp covers what the builder test
// above cannot: that the real per-round path threads the session's cached
// length into the request it prepares. Without this, dropping the snapshot in
// prepareModelRequestWithError would silently restore the per-round marshal
// with every other test still green — the estimate stays correct, only its
// cost returns (#6406).
func TestPreparedRoundRequestCarriesTheToolByteStamp(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.toolAdvert.JSONBytes <= 0 {
		t.Fatalf("fixture session cached no tool byte length")
	}
	var timings events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(context.Background(), 0, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if len(req.Tools) == 0 {
		t.Fatal("prepared request carried no tools")
	}
	if got, want := req.ToolsJSONBytes, serializeToolDefsSize(t, req.Tools); got != want {
		t.Fatalf("prepared request ToolsJSONBytes = %d, want the serialized list's %d", got, want)
	}
	// The stamp must price the same request the marshal would: compare against
	// the same request stripped of its stamp.
	unstamped := req
	unstamped.ToolsJSONBytes = 0
	if got, want := llm.EstimateInputTokensForResolved(s.currentProfile().Resolved(), req).Tokens,
		llm.EstimateInputTokensForResolved(s.currentProfile().Resolved(), unstamped).Tokens; got != want {
		t.Fatalf("stamped estimate = %d, want the unstamped %d", got, want)
	}
}
