package agent

// Provider instance binding journeys (PRI-1880).
//
// A five-instance providers.toml fixture pins the instance lifecycle:
//   work         openai
//   work2        openai
//   compat-x     openai-compatible + custom base_url
//   anthro-corp  anthropic         + custom base_url
//   kc           moonshotai
//
// Identity is the instance name while behavior follows the registry identity:
// routing, profile resolution, per-instance OAuth, cross-instance model
// switches and resume all keep the name distinct from its base provider.
// Session prompt-cache stamping belongs to the session for every instance and
// the resolved row decides at dispatch which fields it carries (pinned in
// session_openai_prompt_cache_test.go). Renamed-instance tool wiring stays
// pinned here with the google switch that replaces the openai wire aliases.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// ── Fixture and resolvers ─────────────────────────────────────────────────────

// phase1bInstances is the five-instance fixture: each name based on the
// curated provider it inherits from.
func phase1bInstances() map[string]registry.Provider {
	return map[string]registry.Provider{
		"anthro-corp": {Base: "anthropic", APIKey: "ant-key", Transport: registry.Transport{BaseURL: "https://anthropic.example.com"}},
		"compat-x":    {Base: "openai-compatible", APIKey: "compat-key", Transport: registry.Transport{BaseURL: "https://compat.example.com/v1"}},
		"kc":          {Base: "moonshotai", APIKey: "kimi-key"},
		"work":        {Base: "openai", APIKey: "sk-work"},
		"work2":       {Base: "openai", APIKey: "sk-work2"},
	}
}

// resolvePhase1bProfile resolves a reference on the phase-1b registry.
func resolvePhase1bProfile(ref string) (*provider.Profile, error) {
	return provider.Resolve(mustTestRegistry(phase1bInstances()), ref)
}

func mustResolvePhase1bProfile(t *testing.T, ref string) *provider.Profile {
	t.Helper()
	p, err := resolvePhase1bProfile(ref)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", ref, err)
	}
	return p
}

// instanceClient registers one fakeAdapter per named instance, so routing is
// testable without credentials or a network.
func instanceClient(names ...string) *llm.Client {
	c := llm.NewClient()
	for _, name := range names {
		c.Register(&fakeAdapter{name: name})
	}
	return c
}

// buildPhase1bClient builds an llm.Client over the fixture by registering one
// fakeAdapter per instance name.
func buildPhase1bClient() *llm.Client {
	c := llm.NewClient()
	for name := range phase1bInstances() {
		c.Register(&fakeAdapter{name: name})
	}
	c.SetDefaultProvider("work")
	return c
}

func newInstanceSession(t *testing.T, c *llm.Client, profile *provider.Profile, dir string) *Session {
	t.Helper()
	return newSession(t, withClient(c), withProfile(profile), withDir(dir), withConfig(SessionConfig{}))
}

// newResolvingInstanceSession builds a session over c and profile whose model
// switches resolve through resolve.
func newResolvingInstanceSession(t *testing.T, c *llm.Client, profile *provider.Profile, dir string, resolve func(string) (*provider.Profile, error)) *Session {
	t.Helper()
	sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ResolveProfile: resolve,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

// instanceTestResolver maps "work/<model>" → renamed openai "work",
// "work2/<model>" → renamed openai "work2", "google/<model>" → gemini "google".
// Unknown prefixes return (nil, nil), falling through to WithModel.
func instanceTestResolver(ref string) (*provider.Profile, error) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 {
		return nil, nil
	}
	provider := strings.ToLower(parts[0])
	model := parts[1]
	switch provider {
	case "work":
		return namedOpenAIInstanceProfile("work", model), nil
	case "work2":
		return namedOpenAIInstanceProfile("work2", model), nil
	case "google", "gemini":
		return newGeminiProfile(model), nil
	case "openai":
		return NewOpenAIProfile(model), nil
	}
	return nil, nil
}

// ── Client routing and profile resolution ─────────────────────────────────────

// TestPhase1b_ClientRouting_AllFiveInstances verifies that a client built with
// the same wiring as NewFromProviders (register adapter per instance, SetNameToTag)
// lists all five instance names and routes each explicit req.Provider to the
// correct adapter.
func TestPhase1b_ClientRouting_AllFiveInstances(t *testing.T) {
	t.Parallel()
	c := buildPhase1bClient()

	// All five names must be present.
	names := c.ProviderNames()
	slices.Sort(names)
	want := []string{"anthro-corp", "compat-x", "kc", "work", "work2"}
	if len(names) != len(want) {
		t.Fatalf("ProviderNames() = %v (len %d), want %v (len %d)", names, len(names), want, len(want))
	}
	for i, w := range want {
		if names[i] != w {
			t.Errorf("ProviderNames()[%d] = %q, want %q", i, names[i], w)
		}
	}

	// Each name must route to its own adapter (verified via resp.Provider).
	for _, name := range want {
		resp, err := c.Complete(t.Context(), llm.Request{
			Provider: name,
			Model:    "test-model",
			Messages: []llm.Message{llm.User("ping")},
		})
		if err != nil {
			t.Errorf("Complete(provider=%q): %v", name, err)
			continue
		}
		if resp.Provider != name {
			t.Errorf("routing to %q: resp.Provider = %q, want %q", name, resp.Provider, name)
		}
	}
}

// TestPhase1b_ResolveProfile_RegistryKeys verifies that each instance in the
// fixture resolves to the right surface and provider id while keeping its own
// name as ID.
func TestPhase1b_ResolveProfile_RegistryKeys(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ref                                 string
		wantID, wantProviderID, wantSurface string
		wantModel                           string
	}{
		{"work/gpt-5.2", "work", "openai", registry.SurfaceOpenAI, "gpt-5.2"},
		{"work2/gpt-5.4", "work2", "openai", registry.SurfaceOpenAI, "gpt-5.4"},
		{"compat-x/gpt-4o", "compat-x", "openai-compatible", registry.SurfaceGeneric, "gpt-4o"},
		{"anthro-corp/claude-opus-4-6", "anthro-corp", "anthropic", registry.SurfaceAnthropic, "claude-opus-4-6"},
		{"kc/kimi-k2", "kc", "moonshotai", registry.SurfaceGeneric, "kimi-k2"},
	}
	for _, tc := range cases {
		t.Run(tc.ref, func(t *testing.T) {
			p := mustResolvePhase1bProfile(t, tc.ref)
			if got := p.ID(); got != tc.wantID {
				t.Errorf("ID() = %q, want %q", got, tc.wantID)
			}
			if got := p.ProviderID(); got != tc.wantProviderID {
				t.Errorf("ProviderID() = %q, want %q", got, tc.wantProviderID)
			}
			if got := p.Surface(); got != tc.wantSurface {
				t.Errorf("Surface() = %q, want %q", got, tc.wantSurface)
			}
			if got := p.Model(); got != tc.wantModel {
				t.Errorf("Model() = %q, want %q", got, tc.wantModel)
			}
		})
	}
}

// ── Session identity and prompt-cache stamping ────────────────────────────────

// TestPhase1b_CompatX_NoOpenAIBehavior verifies cohesively that work resolves
// to surface "openai" and compat-x to "generic", and that the prompt-cache
// fields are no longer part of that boundary: the session stamps them for
// every instance and llm.ShapeRequest drops what the resolved row cannot send.
func TestPhase1b_CompatX_NoOpenAIBehavior(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := instanceClient("work", "compat-x")

	workProfile := mustResolvePhase1bProfile(t, "work/gpt-5.2")
	compatProfile := mustResolvePhase1bProfile(t, "compat-x/gpt-4o")

	// Pre-conditions: surfaces must be as expected.
	if got := workProfile.Surface(); got != registry.SurfaceOpenAI {
		t.Fatalf("workProfile.Surface() = %q, want openai", got)
	}
	if got := compatProfile.Surface(); got != registry.SurfaceGeneric {
		t.Fatalf("compatProfile.Surface() = %q, want generic", got)
	}

	// ── work instance: the session stamps the prompt-cache fields ──
	workSess := newInstanceSession(t, c, workProfile, dir)
	defer workSess.Close()

	workReq := llm.Request{Model: "gpt-5.2", Provider: workProfile.ID()}
	workSess.applyModelRequestMetadata(&workReq)
	if strings.TrimSpace(workReq.PromptCacheKey) == "" {
		t.Error("work session: PromptCacheKey empty — the session stamps it for every instance")
	}
	if workReq.PromptCacheRetention != "24h" {
		t.Errorf("work session: PromptCacheRetention = %q, want 24h", workReq.PromptCacheRetention)
	}

	// ── compat-x instance: stamped the same way ──
	compatSess := newInstanceSession(t, c, compatProfile, dir)
	defer compatSess.Close()

	// The prompt-cache fields are stamped here for compat-x too; what the
	// endpoint may carry is the row's decision at dispatch, not the profile's.
	compatReq := llm.Request{Model: "gpt-4o", Provider: compatProfile.ID()}
	compatSess.applyModelRequestMetadata(&compatReq)
	if strings.TrimSpace(compatReq.PromptCacheKey) == "" || compatReq.PromptCacheRetention != "24h" {
		t.Errorf("compat-x session: prompt-cache fields = key %q retention %q, want both stamped", compatReq.PromptCacheKey, compatReq.PromptCacheRetention)
	}
}

// TestProviderInstance_RenamedOpenAI_IdentityAndBehavior drives a complete
// session turn with a "work" (renamed openai) profile and asserts:
//  1. ID()=="work", ProviderID()=="openai" (identity fields).
//  2. ProcessInput returns the fake response (session is functional).
//  3. The error-path event reports provider "work" (llm.Client stamping).
//  4. applyModelRequestMetadata stamps the session's request metadata.
func TestProviderInstance_RenamedOpenAI_IdentityAndBehavior(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	// The fake adapter must be registered under the instance NAME ("work")
	// because that is what req.Provider is set to by the session main loop.
	f := newFakeAdapter("work", func(req llm.Request) llm.Response { return agenttest.FinalResponse("hello from work") })
	c.Register(f)

	renamedProfile := namedOpenAIInstanceProfile("work", "gpt-5.2")

	// ── Pre-condition assertions (unit-level; fail fast before driving a session) ──
	if got := renamedProfile.ID(); got != "work" {
		t.Fatalf("ID() = %q, want work", got)
	}
	if got := renamedProfile.ProviderID(); got != "openai" {
		t.Fatalf("ProviderID() = %q, want openai", got)
	}

	sess, err := NewSession(c, renamedProfile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// ── Assertion 1: session turn completes with the right response ──
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(out, "hello from work") {
		t.Fatalf("output = %q, want it to contain 'hello from work'", out)
	}

	// ── Assertion 2: the request was sent with Provider=="work" ──
	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("no LLM requests recorded")
	}
	if got := reqs[0].Provider; got != "work" {
		t.Fatalf("req.Provider = %q, want work (llm.Client must stamp the instance name)", got)
	}

	// ── Assertion 3: the session stamps the prompt-cache fields ──
	// Which of them survive is the resolved row's decision at dispatch
	// (llm.ShapeRequest, spec §7.5), not the instance name's.
	req := llm.Request{
		Model:    renamedProfile.Model(),
		Provider: renamedProfile.ID(), // "work"
	}
	sess.applyModelRequestMetadata(&req)
	if strings.TrimSpace(req.PromptCacheKey) == "" {
		t.Fatalf("PromptCacheKey empty — the session stamps it for every instance")
	}
	if got, want := req.PromptCacheRetention, "24h"; got != want {
		t.Fatalf("PromptCacheRetention = %q, want %q", got, want)
	}
}

// ── Per-instance OAuth round-trip ─────────────────────────────────────────────

// TestPhase1b_PerInstanceOAuth_RoundTrip verifies that SaveAuth("work", rec)
// writes auth/work.json and can be loaded back independently of auth/openai.json.
func TestPhase1b_PerInstanceOAuth_RoundTrip(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	workRec := openai.AuthRecord{
		Version:      1,
		Provider:     "openai",
		Source:       "api-key",
		ObtainedAt:   time.Now().UTC().Round(time.Second),
		TokenType:    "Bearer",
		Scope:        "all",
		AccessToken:  "sk-work-token",
		RefreshToken: "rk-work-refresh",
		Expiry:       time.Now().Add(24 * time.Hour).UTC().Round(time.Second),
	}

	// Save as "work" instance.
	if err := openai.SaveAuth(stateDir, "work", workRec); err != nil {
		t.Fatalf("SaveAuth(work): %v", err)
	}

	// auth/work.json must exist.
	workPath := openai.AuthFilePath(stateDir, "work")
	if workPath == "" {
		t.Fatal("AuthFilePath(work) returned empty path")
	}

	// Load back as "work".
	loaded, err := openai.LoadAuth(stateDir, "work")
	if err != nil {
		t.Fatalf("LoadAuth(work): %v", err)
	}
	if loaded.AccessToken != workRec.AccessToken {
		t.Errorf("loaded.AccessToken = %q, want %q", loaded.AccessToken, workRec.AccessToken)
	}

	// auth/openai.json must NOT exist — "work" is a separate instance.
	_, err = openai.LoadAuth(stateDir, "openai")
	if err == nil {
		t.Error("LoadAuth(openai) succeeded — must not exist; work and openai must be independent auth stores")
	}
	if err != nil && !isAuthNotFound(err) {
		t.Errorf("LoadAuth(openai) returned unexpected error %v (want ErrAuthNotFound)", err)
	}
}

// isAuthNotFound reports whether err wraps openai.ErrAuthNotFound.
func isAuthNotFound(err error) bool {
	return errors.Is(err, openai.ErrAuthNotFound)
}

// ── Cross-instance model switches ─────────────────────────────────────────────

// TestPhase1b_SetModel_Work2_PreservesOutputSchema verifies that with the config
// resolver injected, SetModel("work2/<model>") from a "work" session swaps to
// ID()=="work2" while preserving a WithCommunicateOutputSchema override.
func TestPhase1b_SetModel_Work2_PreservesOutputSchema(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := instanceClient("work", "work2")

	workProfile := mustResolvePhase1bProfile(t, "work/gpt-5.2")

	customSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"my_field": map[string]any{"type": "string"},
		},
	}
	startProfile := WithCommunicateOutputSchema(workProfile, customSchema)

	// The resolver is the registry resolution itself (mirrors
	// cmdutil.BuildResolveProfile).
	resolver := resolvePhase1bProfile

	sess := newResolvingInstanceSession(t, c, startProfile, dir, resolver)
	defer sess.Close()

	// Verify initial state.
	if got := sess.profile.ID(); got != "work" {
		t.Fatalf("initial profile ID = %q, want work", got)
	}
	if got := sess.profile.ProviderID(); got != "openai" {
		t.Fatalf("initial ProviderID = %q, want openai", got)
	}

	// Switch to work2 via resolver.
	sess.SetModel("", "work2/gpt-5.4")

	if got := sess.profile.ID(); got != "work2" {
		t.Fatalf("after SetModel, profile ID = %q, want work2", got)
	}
	if got := sess.profile.Model(); got != "gpt-5.4" {
		t.Fatalf("after SetModel, model = %q, want gpt-5.4", got)
	}
	if got := sess.profile.ProviderID(); got != "openai" {
		t.Fatalf("after SetModel, ProviderID = %q, want openai (work2 is also an openai instance)", got)
	}

	// The communicate-output-schema override must have been preserved.
	var communicateDef *llm.ToolDefinition
	for _, td := range sess.profile.ToolDefinitions() {
		if td.Name == "communicate" {
			communicateDef = &td
			break
		}
	}
	if communicateDef == nil {
		t.Fatal("communicate tool not found after cross-instance SetModel to work2")
	}
	props, _ := communicateDef.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)
	if _, ok := outProps["my_field"]; !ok {
		t.Error("communicate.output.properties missing my_field — custom schema was not preserved across SetModel(work2)")
	}
}

// TestProviderInstance_CrossInstanceSwitch_PreservesOverrideAndIdentity verifies
// that SetModel("work2/gpt-5.2") via instanceTestResolver:
//   - swaps the active profile to a "work2" openai instance
//   - preserves a WithCommunicateOutputSchema override applied before the switch
//   - keeps the instance identity ID()=="work2" after the switch
func TestProviderInstance_CrossInstanceSwitch_PreservesOverrideAndIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := instanceClient("work", "work2")

	customSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"my_field": map[string]any{"type": "string"},
		},
	}
	startProfile := WithCommunicateOutputSchema(
		namedOpenAIInstanceProfile("work", "gpt-5.4"),
		customSchema,
	)

	sess := newResolvingInstanceSession(t, c, startProfile, dir, instanceTestResolver)
	defer sess.Close()

	// Verify initial state.
	if got := sess.profile.ID(); got != "work" {
		t.Fatalf("initial profile ID = %q, want work", got)
	}
	if got := sess.profile.ProviderID(); got != "openai" {
		t.Fatalf("initial ProviderID = %q, want openai", got)
	}

	// Switch to "work2" via resolver.
	sess.SetModel("", "work2/gpt-5.2")

	// Identity must now be "work2".
	if got := sess.profile.ID(); got != "work2" {
		t.Fatalf("after SetModel, profile ID = %q, want work2", got)
	}
	if got := sess.profile.Model(); got != "gpt-5.2" {
		t.Fatalf("after SetModel, model = %q, want gpt-5.2", got)
	}
	if got := sess.profile.ProviderID(); got != "openai" {
		t.Fatalf("after SetModel, ProviderID = %q, want openai", got)
	}

	// The communicate-output-schema override must have been preserved.
	var communicateDef *llm.ToolDefinition
	for _, td := range sess.profile.ToolDefinitions() {
		if td.Name == "communicate" {
			communicateDef = &td
			break
		}
	}
	if communicateDef == nil {
		t.Fatal("communicate tool not found in switched profile")
	}
	props, _ := communicateDef.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)
	if _, ok := outProps["my_field"]; !ok {
		t.Errorf("after cross-instance SetModel, communicate.output.properties is missing my_field — custom schema was not preserved")
	}
}

// ── Provider-conditional tool on switch ───────────────────────────────────────

// TestProviderInstance_GoogleSwitchDoesNotWireWebSearch verifies that switching
// between a renamed openai instance ("work") and a google instance updates
// wire tool names and never wires a legacy web_search function tool.
func TestProviderInstance_GoogleSwitchDoesNotWireWebSearch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := instanceClient("work", "google")

	startProfile := namedOpenAIInstanceProfile("work", "gpt-5.4")

	sess := newResolvingInstanceSession(t, c, startProfile, dir, instanceTestResolver)
	defer sess.Close()

	hasWireTool := func(name string) bool {
		for _, td := range sess.ToolDefinitions() {
			if td.Name == name {
				return true
			}
		}
		return false
	}

	if sess.reg.Get("web_search") != nil {
		t.Fatal("pre-condition: renamed openai session must not have web_search function tool")
	}

	// Switch to google via resolver.
	sess.SetModel("", "google/gemini-2.5-pro")

	if got := sess.profile.Surface(); got != registry.SurfaceGoogle {
		t.Fatalf("after SetModel, Surface = %q, want google", got)
	}
	if sess.reg.Get("web_search") != nil {
		t.Fatal("after switching to google profile, legacy web_search function tool must not be wired")
	}
	if !hasWireTool("run_shell_command") {
		t.Fatal("after switching to google profile, run_shell_command wire tool alias must be advertised")
	}

	// Switch back to a renamed openai instance.
	sess.SetModel("", "work2/gpt-5.2")

	if got := sess.profile.ID(); got != "work2" {
		t.Fatalf("after second SetModel, profile ID = %q, want work2", got)
	}
	if sess.reg.Get("web_search") != nil || !hasWireTool("exec_command") {
		t.Fatal("after switching back to openai, exec_command must be advertised and web_search absent")
	}
}

// ── Resume via SessionMeta.ProfileID ──────────────────────────────────────────

// TestPhase1b_Resume_ProfileIDPreserved verifies that a session on the "work"
// instance persists ProfileID=="work" in SessionMeta, and that
// SaveSessionMeta/LoadSessionMeta round-trips the instance name correctly
// (so the hub can reconstruct the work/<model> ref on resume).
func TestPhase1b_Resume_ProfileIDPreserved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := instanceClient("work")

	workProfile := mustResolvePhase1bProfile(t, "work/gpt-5.2")

	sess := newInstanceSession(t, c, workProfile, dir)
	defer sess.Close()

	// Meta() must carry the instance name as ProfileID.
	meta := sess.Meta()
	if meta.ProfileID != "work" {
		t.Fatalf("Meta().ProfileID = %q, want work", meta.ProfileID)
	}
	if meta.Model != "gpt-5.2" {
		t.Errorf("Meta().Model = %q, want gpt-5.2", meta.Model)
	}

	// SaveSessionMeta / LoadSessionMeta must round-trip ProfileID.
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	loaded, err := schema.LoadSessionMeta(dir, meta.ID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if loaded.ProfileID != "work" {
		t.Errorf("loaded ProfileID = %q, want work — instance name must survive persistence round-trip", loaded.ProfileID)
	}

	// The loaded ProfileID can be used to reconstruct the work/<model> ref,
	// confirming that the registry can reconstitute the profile.
	reconstructRef := loaded.ProfileID + "/" + loaded.Model
	reconstructed := mustResolvePhase1bProfile(t, reconstructRef)
	if reconstructed.ID() != "work" {
		t.Errorf("reconstructed profile ID = %q, want work", reconstructed.ID())
	}
	if reconstructed.ProviderID() != "openai" {
		t.Errorf("reconstructed ProviderID = %q, want openai", reconstructed.ProviderID())
	}
}
