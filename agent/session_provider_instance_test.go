package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/google"
	"primeradiant.com/evener/llm/registry"
)

// ── Provider instances ───────────────────────────────────────────────────────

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
// session_provider_errors_test.go). Renamed-instance tool wiring stays
// pinned here with the google switch that replaces the openai wire aliases.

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

// assistantThinkingTurn builds a completed assistant turn carrying a signed
// thinking block plus answer text, stamped with the given provenance.
func assistantThinkingTurn(provider, reqModel, respModel string) schema.Turn {
	return schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "reasoning", Signature: "sig-abc"}},
			{Kind: llm.ContentText, Text: "answer"},
		}},
		ResponseProvider:     provider,
		ResponseRequestModel: reqModel,
		ResponseModel:        respModel,
	}
}

// hasThinking / hasWebSearch report whether any expanded message still carries
// the given content kind.
func hasContentKind(msgs []llm.Message, kind llm.ContentKind) bool {
	for _, m := range msgs {
		for _, p := range m.Content {
			if p.Kind == kind {
				return true
			}
		}
	}
	return false
}

// protocolResolver maps an instance id to the protocol it speaks today, the
// way the session resolves one through the registry. An id the map does not
// name is no longer configured and resolves to "", which makes turns it
// produced ineligible.
func protocolResolver(m map[string]string) func(string) string {
	return func(id string) string { return m[id] }
}

// replayProtocolOf resolves every instance id these tests produce turns from.
var replayProtocolOf = protocolResolver(map[string]string{
	"anthropic":   registry.ProtocolAnthropic,
	"anthropic-2": registry.ProtocolAnthropic,
	"kimi":        registry.ProtocolAnthropic,
	"google":      registry.ProtocolGoogle,
	"openai":      registry.ProtocolOpenAIResponses,
	"openai-a":    registry.ProtocolOpenAIResponses,
	"openai-b":    registry.ProtocolOpenAIResponses,
	"work":        registry.ProtocolOpenAIChat,
})

// TestChatSessionReplaysFullReasoningAcrossToolRounds: round one's chat reasoning rides its continuation.
func TestChatSessionReplaysFullReasoningAcrossToolRounds(t *testing.T) {
	t.Parallel()
	const thought, sig = "round one chain of thought", "sig-chat"
	check := func(t *testing.T, want, on bool) {
		round := agenttest.ToolCallResponse(llm.ToolCallData{ID: "call_unknown", Name: "no_such_tool", Arguments: []byte(`{}`)})
		round.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: thought, Signature: sig}}}, round.Message.Content...)
		adapter := newFakeAdapter("gw", func(llm.Request) llm.Response { return round }, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
		profile := provider.FromResolved(registry.Resolved{Instance: "gw", ModelID: "chat-row", WireID: "chat-row", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric, Caps: registry.Caps{Reasoning: new(on)}}, nil)
		sess := newSession(t, withProfile(profile), withAdapter(adapter))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := sess.ProcessInput(ctx, "go", nil)
		if reqs := adapter.Requests(); err != nil || len(reqs) < 2 {
			t.Fatalf("chat requests = %d, want the tool round and its continuation", len(reqs))
		} else if got := hasSignedThinking(reqs[1].Messages, thought, sig); got != want {
			t.Fatalf("continuation replayed reasoning = %v, want %v", got, want)
		}
	}
	t.Run("on", func(t *testing.T) { t.Parallel(); check(t, true, true) })
	t.Run("off", func(t *testing.T) { t.Parallel(); check(t, false, false) })
}

// --- the session-side lookups the scope is wired to ---

// TestSessionInstanceProtocol resolves through the registry rather than the
// credentialed instance list (controller ruling R1): a curated implicit
// provider has no credential on a bare client, so Instance() would not list it
// and a legacy turn from it would silently lose its thinking replay.
func TestSessionInstanceProtocol(t *testing.T) {
	t.Parallel()
	sess := &Session{client: llm.NewClient()}
	cases := map[string]string{
		"openai":    registry.ProtocolOpenAIResponses,
		"anthropic": registry.ProtocolAnthropic,
		"nope":      "",
	}
	for name, want := range cases {
		if got := sess.instanceProtocol(name); got != want {
			t.Errorf("instanceProtocol(%q) = %q, want %q", name, got, want)
		}
	}
	if got := (&Session{}).instanceProtocol("openai"); got != "" {
		t.Errorf("instanceProtocol without a client = %q, want empty", got)
	}
}

// TestSessionCanonicalModelID pins the G12 provenance fallback's
// canonicalization: a "[1m]" ref is an alias row, so it folds onto its target;
// a dated id the catalog does not carry as its own row folds onto the base row
// the registry matched; and a dated snapshot that IS its own catalog row folds
// onto the undated row the same instance serves — after the alias fold, so
// every spelling of one deployment lands on the same id.
func TestSessionCanonicalModelID(t *testing.T) {
	t.Parallel()
	sess := &Session{client: llm.NewClient()}
	cases := []struct{ model, want string }{
		{"claude-sonnet-4-5[1m]", "claude-sonnet-4-5"},
		{"claude-sonnet-4-5", "claude-sonnet-4-5"},
		{"claude-sonnet-4-5-20990101", "claude-sonnet-4-5"},
		{"  claude-sonnet-4-5[1m]  ", "claude-sonnet-4-5"},
		{"claude-sonnet-4-5-20250929", "claude-sonnet-4-5"},
		{"claude-sonnet-4-5-20250929[1m]", "claude-sonnet-4-5"},
	}
	for _, tc := range cases {
		if got := sess.canonicalModelID("anthropic", tc.model); got != tc.want {
			t.Errorf("canonicalModelID(anthropic, %q) = %q, want %q", tc.model, got, tc.want)
		}
	}
	if got := sess.canonicalModelID("nope", "some-model"); got != "some-model" {
		t.Errorf("canonicalModelID on an unresolvable instance = %q, want the trimmed ref", got)
	}
	if got := (&Session{}).canonicalModelID("anthropic", " claude-sonnet-4-5[1m] "); got != "claude-sonnet-4-5[1m]" {
		t.Errorf("canonicalModelID without a client = %q, want the trimmed ref", got)
	}
}

// TestModelFallbacks_RebindsGoogleWireIDProvenance verifies that falling back
// from Google Model A to Google Model B rebinds scope.WireID so Model B keeps
// its own prior thoughts/signatures while dropping Model A's, and same-WireID
// aliases retain signatures.
func TestModelFallbacks_RebindsGoogleWireIDProvenance(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(k string) (string, bool) {
			if k == "GEMINI_API_KEY" {
				return "k-test", true
			}
			return "", false
		}),
		registry.WithInstances(map[string]registry.Provider{
			"google": {
				Models: map[string]registry.Model{
					"alias-b": {AliasOf: "gemini-3.5-flash", WireID: "gemini-3.5-flash"},
				},
			},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}

	var captured []llm.Request
	adapter := newFakeErrAdapter("google", []func(llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) {
			captured = append(captured, req)
			return llm.Response{}, llm.ErrorFromHTTPStatus("google", 404, "primary model missing", nil, nil)
		},
		func(req llm.Request) (llm.Response, error) {
			captured = append(captured, req)
			return agenttest.FinalResponse("ok from fallback"), nil
		},
	})
	client := llm.NewClient(llm.WithRegistry(r))
	client.Register(adapter)

	primaryRes, err := r.Resolve("google/gemini-3.8-flash")
	if err != nil {
		t.Fatal(err)
	}
	sess := newSession(t,
		withClient(client),
		withProfile(provider.FromResolved(primaryRes, r)),
		withConfig(SessionConfig{
			ModelFallbacks: []string{"alias-b"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
		}),
	)
	// Seed prior turns from Model A (gemini-3.8-flash) and Model B (gemini-3.5-flash).
	sess.history = append(sess.history, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{
				GoogleInteraction: true, GoogleInstance: "google", GoogleModel: "gemini-3.8-flash",
				Text: "thought-A", Summary: []string{"thought-A"}, Signature: "sig-A",
			}},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				GoogleInteraction: true, GoogleInstance: "google", GoogleModel: "gemini-3.8-flash",
				ID: "call_A", Name: "glob", Arguments: json.RawMessage(`{"pattern":"*"}`), ThoughtSignature: "tc-sig-A",
			}},
		}},
		ResponseProvider: "google", ResponseProtocol: registry.ProtocolGoogle, ResponseModel: "gemini-3.8-flash",
	})
	sess.appendTurn(schema.TurnToolResults, llm.ToolResult("call_A", "ok", false))
	sess.history = append(sess.history, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{
				GoogleInteraction: true, GoogleInstance: "google", GoogleModel: "gemini-3.5-flash",
				Text: "thought-B", Summary: []string{"thought-B"}, Signature: "sig-B",
			}},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				GoogleInteraction: true, GoogleInstance: "google", GoogleModel: "gemini-3.5-flash",
				ID: "call_B", Name: "glob", Arguments: json.RawMessage(`{"pattern":"*"}`), ThoughtSignature: "tc-sig-B",
			}},
		}},
		ResponseProvider: "google", ResponseProtocol: registry.ProtocolGoogle, ResponseModel: "gemini-3.5-flash",
	})
	sess.appendTurn(schema.TurnToolResults, llm.ToolResult("call_B", "ok", false))

	if _, err := sess.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if len(captured) != 2 {
		t.Fatalf("captured = %d, want 2 (primary + fallback)", len(captured))
	}
	// Primary (gemini-3.8-flash) keeps thought-A and drops thought-B.
	if !hasSignedThinking(captured[0].Messages, "thought-A", "sig-A") || hasSignedThinking(captured[0].Messages, "thought-B", "sig-B") {
		t.Fatalf("primary messages did not isolate (google, gemini-3.8-flash): %+v", captured[0].Messages)
	}
	// Fallback (alias-b -> WireID gemini-3.5-flash) keeps thought-B and drops thought-A, and BuildBody emits only tc-sig-B.
	if hasSignedThinking(captured[1].Messages, "thought-A", "sig-A") || !hasSignedThinking(captured[1].Messages, "thought-B", "sig-B") {
		t.Fatalf("fallback messages did not rebind WireID to gemini-3.5-flash: %+v", captured[1].Messages)
	}
	fbRes, err := r.Resolve("google/alias-b")
	if err != nil {
		t.Fatal(err)
	}
	wireBody, err := (&google.Protocol{}).BuildBody(llm.ShapeRequest(captured[1], fbRes), fbRes)
	if err != nil {
		t.Fatalf("BuildBody(fallback): %v", err)
	}
	steps := wireBody["input"].([]any)
	var sawThoughtB, sawSigB, sawSigA bool
	for _, rawStep := range steps {
		s, _ := rawStep.(map[string]any)
		if s["type"] == "thought" && s["signature"] == "sig-B" {
			sawThoughtB = true
		}
		if s["type"] == "function_call" && s["signature"] == "tc-sig-B" {
			sawSigB = true
		}
		if s["type"] == "function_call" && s["signature"] == "tc-sig-A" {
			sawSigA = true
		}
	}
	if !sawThoughtB || !sawSigB || sawSigA {
		t.Fatalf("fallback wire steps provenance mismatch: thoughtB=%v sigB=%v sigA=%v", sawThoughtB, sawSigB, sawSigA)
	}
}

// TestVertexSupportsGeminiModel_SwitchAndStartupRejections verifies that
// resolveModelSwitchTarget, validateModelSwitchMembership, and
// resolveStartupModelProfile reject unsupported Vertex Gemini models locally
// before live discovery or committing.
func TestVertexSupportsGeminiModel_SwitchAndStartupRejections(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(k string) (string, bool) {
			switch k {
			case "GOOGLE_VERTEX_PROJECT":
				return "p", true
			case "GOOGLE_VERTEX_LOCATION":
				return "global", true
			}
			return "", false
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, unsupported := range []string{"gemini-2.5-flash", "gemini-3-flash-preview", "gemini-3-pro-preview"} {
		res, err := r.Resolve("google-vertex/" + unsupported)
		if err != nil {
			t.Fatalf("Resolve(%s): %v", unsupported, err)
		}
		prof := provider.FromResolved(res, r)
		if _, _, _, err := resolveModelSwitchTarget(client, prof, "", llm.DefaultAdapterTimeout(), "", nil); err == nil {
			t.Errorf("resolveModelSwitchTarget(%s) = nil, want rejection", unsupported)
		}
		if err := validateModelSwitchMembership(client, prof, llm.ModelListing{Usable: false}); err == nil {
			t.Errorf("validateModelSwitchMembership(%s) = nil, want rejection", unsupported)
		}
		if _, _, err := resolveStartupModelProfile(client, prof, "", llm.DefaultAdapterTimeout(), nil); err == nil {
			t.Errorf("resolveStartupModelProfile(%s) = nil, want rejection", unsupported)
		}
	}
}

// TestRestoreSession_PrunesRetiredCheapModelAndModelFallbacks verifies that
// restoring a pre-cutover session prunes saved ModelFallbacks and saved
// CheapModel targeting retired google-vertex-express or unsupported
// google-vertex/gemini-2.5-* with a warning, while keeping explicit
// RestoreSessionConfig.ModelFallbacks strict.
func TestRestoreSession_PrunesRetiredCheapModelAndModelFallbacks(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(k string) (string, bool) {
			switch k {
			case "GEMINI_API_KEY":
				return "k-gem", true
			case "GOOGLE_VERTEX_PROJECT":
				return "p", true
			case "GOOGLE_VERTEX_LOCATION":
				return "global", true
			}
			return "", false
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	client.Register(&fakeAdapter{name: "google"})

	gRes, err := r.Resolve("google/gemini-3.8-flash")
	if err != nil {
		t.Fatal(err)
	}
	prof := provider.FromResolved(gRes, r)

	stateDir := t.TempDir()
	meta := schema.SessionMeta{
		ID:         "0123456789ABCDEFGHJKMNPQRS",
		CreatedAt:  time.Now(),
		Model:      "gemini-3.8-flash",
		ProfileID:  "google",
		CheapModel: "google-vertex-express/gemini-2.5-flash-lite",
		Config: schema.ConfigSnapshot{
			ModelFallbacks: []string{"google-vertex-express/gemini-3.8-flash", "google-vertex/gemini-2.5-flash", "google-vertex/gemini-3.8-flash"},
		},
	}
	sess, err := RestoreSessionFromMetaWithConfig(client, prof, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir: stateDir,
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}

	if got := sess.profile.ConfiguredCheapModel(); got != "" {
		t.Fatalf("saved retired CheapModel was not pruned: %q", got)
	}
	if got := sess.profile.CheapModel(); got != "gemini-3.5-flash-lite" {
		t.Fatalf("CheapModel fallback = %q, want gemini-3.5-flash-lite", got)
	}
	if len(sess.cfg.ModelFallbacks) != 1 || sess.cfg.ModelFallbacks[0] != "google-vertex/gemini-3.8-flash" {
		t.Fatalf("saved ModelFallbacks = %v, want [google-vertex/gemini-3.8-flash]", sess.cfg.ModelFallbacks)
	}
	sess.Close()
	var warnings []string
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.WarningData); ok {
			warnings = append(warnings, d.Message)
		}
	}
	if len(warnings) < 2 {
		t.Fatalf("expected warning diagnostics for pruned CheapModel and ModelFallbacks, got %v", warnings)
	}

	// Explicit CLI --model-fallback stays strict and fails restore.
	if _, err := RestoreSessionFromMetaWithConfig(client, prof, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir:       t.TempDir(),
		ModelFallbacks: []string{"google-vertex/gemini-2.5-flash"},
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	}); err == nil {
		t.Fatal("expected explicit ModelFallbacks override targeting unsupported Vertex 2.5 model to fail restore")
	}
	// Explicit CLI --model-fallback also stays strict when --model changes the primary model on resume (e.g. upgrading a saved Vertex 2.5 session).
	metaModelChanged := schema.SessionMeta{
		ID:        "0123456789ABCDEFGHJKMNPQRY",
		CreatedAt: time.Now(),
		Model:     "gemini-2.5-flash",
		ProfileID: "google-vertex",
		Config: schema.ConfigSnapshot{
			ModelFallbacks: []string{"google-vertex/gemini-2.5-flash", "google-vertex/gemini-3.8-flash"},
		},
	}
	v38ResMain, err := r.Resolve("google-vertex/gemini-3.8-flash")
	if err != nil {
		t.Fatal(err)
	}
	profV38Main := provider.FromResolved(v38ResMain, r)
	if _, err := RestoreSessionFromMetaWithConfig(client, profV38Main, execenv.NewLocalExecutionEnvironment(t.TempDir()), metaModelChanged, RestoreSessionConfig{
		StateDir:       t.TempDir(),
		ModelFallbacks: []string{"google-vertex/gemini-2.5-flash"},
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	}); err == nil {
		t.Fatal("expected model-changing restore with explicit unsupported --model-fallback to fail strictly")
	}
	// Saved fallbacks on a model-changing resume still prune obsolete entries and keep valid ones.
	sessModelChangedSaved, err := RestoreSessionFromMetaWithConfig(client, profV38Main, execenv.NewLocalExecutionEnvironment(t.TempDir()), metaModelChanged, RestoreSessionConfig{
		StateDir: t.TempDir(),
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
	})
	if err != nil {
		t.Fatalf("model-changing restore with saved fallbacks failed: %v", err)
	}
	if len(sessModelChangedSaved.cfg.ModelFallbacks) != 1 || sessModelChangedSaved.cfg.ModelFallbacks[0] != "google-vertex/gemini-3.8-flash" {
		t.Fatalf("model-changing restore saved ModelFallbacks = %v, want [google-vertex/gemini-3.8-flash]", sessModelChangedSaved.cfg.ModelFallbacks)
	}
	sessModelChangedSaved.Close()

	t.Run("rejects unsupported Vertex primary model on restore without overwriting saved meta and allows supported override", func(t *testing.T) {
		dir := t.TempDir()
		savedMeta := schema.SessionMeta{
			ID:        "0123456789ABCDEFGHJKMNPQRW",
			CreatedAt: time.Now(),
			Model:     "gemini-3.8-flash",
			ProfileID: "google",
		}
		if err := schema.SaveSessionMeta(dir, savedMeta); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		v25Res, err := r.Resolve("google-vertex/gemini-2.5-flash")
		if err != nil {
			t.Fatal(err)
		}
		profV25 := provider.FromResolved(v25Res, r)
		if _, err := RestoreSessionFromMetaWithConfig(client, profV25, execenv.NewLocalExecutionEnvironment(t.TempDir()), savedMeta, RestoreSessionConfig{
			StateDir: dir,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
		}); err == nil {
			t.Fatal("expected RestoreSessionFromMetaWithConfig with unsupported google-vertex/gemini-2.5-flash to fail")
		}
		reloaded, err := schema.LoadSessionMeta(dir, savedMeta.ID)
		if err != nil {
			t.Fatalf("LoadSessionMeta after rejected restore: %v", err)
		}
		if reloaded.ProfileID != "google" || reloaded.Model != "gemini-3.8-flash" {
			t.Fatalf("rejected restore overwrote saved meta: got %s/%s, want google/gemini-3.8-flash", reloaded.ProfileID, reloaded.Model)
		}

		v38Res, err := r.Resolve("google-vertex/gemini-3.8-flash")
		if err != nil {
			t.Fatal(err)
		}
		profV38 := provider.FromResolved(v38Res, r)
		sessOK, err := RestoreSessionFromMetaWithConfig(client, profV38, execenv.NewLocalExecutionEnvironment(t.TempDir()), savedMeta, RestoreSessionConfig{
			StateDir: dir,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig with supported google-vertex/gemini-3.8-flash failed: %v", err)
		}
		sessOK.Close()
	})

	t.Run("registered adapter override under google-vertex bypasses Interactions model check across startup, switch, and fallbacks", func(t *testing.T) {
		cOverride := llm.NewClient(llm.WithRegistry(r))
		cOverride.Register(&fakeAdapter{name: "google"})
		cOverride.Register(&fakeAdapter{name: "google-vertex"})

		v25Res, err := r.Resolve("google-vertex/gemini-2.5-flash")
		if err != nil {
			t.Fatal(err)
		}
		profV25 := provider.FromResolved(v25Res, r)

		fresh, err := NewSession(cOverride, profV25, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			StateDir:       t.TempDir(),
			ModelFallbacks: []string{"google-vertex/gemini-2.5-flash"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
		})
		if err != nil {
			t.Fatalf("NewSession with registered google-vertex override failed: %v", err)
		}
		fresh.Close()

		sw, err := NewSession(cOverride, prof, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			StateDir: t.TempDir(),
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
		})
		if err != nil {
			t.Fatalf("NewSession for SetModel: %v", err)
		}
		if err := sw.SetModel("", "google-vertex/gemini-2.5-flash"); err != nil {
			t.Fatalf("SetModel to google-vertex/gemini-2.5-flash with registered override failed: %v", err)
		}
		sw.Close()

		metaOv := schema.SessionMeta{
			ID:         "0123456789ABCDEFGHJKMNPQRX",
			CreatedAt:  time.Now(),
			Model:      "gemini-2.5-flash",
			ProfileID:  "google-vertex",
			CheapModel: "google-vertex/gemini-2.5-flash-lite",
			Config: schema.ConfigSnapshot{
				ModelFallbacks: []string{"google-vertex/gemini-2.5-flash"},
			},
		}
		restoredOv, err := RestoreSessionFromMetaWithConfig(cOverride, profV25, execenv.NewLocalExecutionEnvironment(t.TempDir()), metaOv, RestoreSessionConfig{
			StateDir: t.TempDir(),
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig with registered override failed: %v", err)
		}
		if got := restoredOv.profile.CheapModelRefString(); got != "google-vertex/gemini-2.5-flash-lite" {
			t.Fatalf("overridden CheapModel = %q, want google-vertex/gemini-2.5-flash-lite", got)
		}
		if len(restoredOv.cfg.ModelFallbacks) != 1 || restoredOv.cfg.ModelFallbacks[0] != "google-vertex/gemini-2.5-flash" {
			t.Fatalf("overridden ModelFallbacks = %v, want [google-vertex/gemini-2.5-flash]", restoredOv.cfg.ModelFallbacks)
		}
		restoredOv.Close()
	})

	t.Run("preserves temporarily disabled saved CheapModel and ModelFallbacks while keeping explicit CLI strict", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "providers.toml")
		tomlCfg := `
[providers."google-vertex".models."gemini-3.5-flash-lite"]
disabled = true

[providers."google-vertex".models."gemini-3.8-flash"]
disabled = true
`
		if err := os.WriteFile(cfgPath, []byte(tomlCfg), 0o600); err != nil {
			t.Fatalf("WriteFile providers.toml: %v", err)
		}
		rDis, err := registry.Load(
			registry.WithConfigPath(cfgPath),
			registry.WithOffline(true), registry.WithoutCache(),
			registry.WithStateRoot(t.TempDir()),
			registry.WithEnv(func(k string) (string, bool) {
				switch k {
				case "GEMINI_API_KEY":
					return "k-gem", true
				case "GOOGLE_VERTEX_PROJECT":
					return "p", true
				case "GOOGLE_VERTEX_LOCATION":
					return "global", true
				}
				return "", false
			}),
		)
		if err != nil {
			t.Fatalf("registry.Load: %v", err)
		}
		cDis := llm.NewClient(llm.WithRegistry(rDis))
		cDis.Register(&fakeAdapter{name: "google"})

		gResDis, err := rDis.Resolve("google/gemini-3.8-flash")
		if err != nil {
			t.Fatal(err)
		}
		profDis := provider.FromResolved(gResDis, rDis)
		stateDirDis := t.TempDir()
		metaDis := schema.SessionMeta{
			ID:         "0123456789ABCDEFGHJKMNPQRT",
			CreatedAt:  time.Now(),
			Model:      "gemini-3.8-flash",
			ProfileID:  "google",
			CheapModel: "google-vertex/gemini-3.5-flash-lite",
			Config: schema.ConfigSnapshot{
				ModelFallbacks: []string{"google-vertex-express/gemini-3.8-flash", "google-vertex/gemini-2.5-flash", "google-vertex/gemini-3.8-flash"},
			},
		}
		if err := schema.SaveSessionMeta(stateDirDis, metaDis); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		sessDis, err := RestoreSessionFromMetaWithConfig(cDis, profDis, execenv.NewLocalExecutionEnvironment(t.TempDir()), metaDis, RestoreSessionConfig{
			StateDir: stateDirDis,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(rDis, ref)
			},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig with disabled saved entries: %v", err)
		}
		if got := sessDis.profile.CheapModelRefString(); got != "google-vertex/gemini-3.5-flash-lite" {
			t.Fatalf("disabled saved CheapModel dropped: got %q, want google-vertex/gemini-3.5-flash-lite", got)
		}
		if len(sessDis.cfg.ModelFallbacks) != 1 || sessDis.cfg.ModelFallbacks[0] != "google-vertex/gemini-3.8-flash" {
			t.Fatalf("disabled saved ModelFallbacks = %v, want [google-vertex/gemini-3.8-flash]", sessDis.cfg.ModelFallbacks)
		}
		if err := sessDis.saveMeta(); err != nil {
			t.Fatalf("saveMeta: %v", err)
		}
		reloaded, err := schema.LoadSessionMeta(stateDirDis, metaDis.ID)
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		if reloaded.CheapModel != "google-vertex/gemini-3.5-flash-lite" {
			t.Fatalf("on-disk CheapModel = %q, want google-vertex/gemini-3.5-flash-lite", reloaded.CheapModel)
		}
		if len(reloaded.Config.ModelFallbacks) != 1 || reloaded.Config.ModelFallbacks[0] != "google-vertex/gemini-3.8-flash" {
			t.Fatalf("on-disk ModelFallbacks = %v, want [google-vertex/gemini-3.8-flash]", reloaded.Config.ModelFallbacks)
		}
		sessDis.Close()
		var disWarnings []string
		for ev := range sessDis.Events() {
			if d, ok := ev.Data.(events.WarningData); ok {
				disWarnings = append(disWarnings, d.Message)
			}
		}
		if len(disWarnings) != 2 {
			t.Fatalf("expected 2 pruning warnings (express + 2.5) and zero for disabled models, got %v", disWarnings)
		}

		// Explicit CLI --model-fallback stays strict on disabled models.
		if _, err := RestoreSessionFromMetaWithConfig(cDis, profDis, execenv.NewLocalExecutionEnvironment(t.TempDir()), metaDis, RestoreSessionConfig{
			StateDir:       t.TempDir(),
			ModelFallbacks: []string{"google-vertex/gemini-3.8-flash"},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(rDis, ref)
			},
		}); !errors.Is(err, registry.ErrModelDisabled) {
			t.Fatalf("expected explicit ModelFallbacks targeting disabled model to fail with ErrModelDisabled, got %v", err)
		}
	})

	t.Run("preserves saved CheapModel and ModelFallbacks when custom google-vertex-express replacement instance is configured", func(t *testing.T) {
		dir := t.TempDir()
		credMarker := filepath.Join(dir, "cred-ran")
		cfgPath := filepath.Join(dir, "providers.toml")
		tomlCfg := fmt.Sprintf(
			"[providers.\"google-vertex-express\"]\nbase = \"google\"\nmodels_endpoint = \"-\"\napi_key = '''$(sh -c 'printf x >> %q; printf k-repl')'''\n",
			credMarker,
		)
		if err := os.WriteFile(cfgPath, []byte(tomlCfg), 0o600); err != nil {
			t.Fatalf("WriteFile providers.toml: %v", err)
		}
		rRepl, err := registry.Load(
			registry.WithConfigPath(cfgPath),
			registry.WithOffline(true), registry.WithoutCache(),
			registry.WithStateRoot(t.TempDir()),
			registry.WithEnv(func(k string) (string, bool) {
				if k == "GEMINI_API_KEY" {
					return "k-gem", true
				}
				return "", false
			}),
		)
		if err != nil {
			t.Fatalf("registry.Load: %v", err)
		}
		cRepl := llm.NewClient(llm.WithRegistry(rRepl))
		cRepl.Register(&fakeAdapter{name: "google"})

		gResRepl, err := rRepl.Resolve("google/gemini-3.8-flash")
		if err != nil {
			t.Fatal(err)
		}
		profRepl := provider.FromResolved(gResRepl, rRepl)

		// Check CheapModel migration alone is credential-free via HasInstance + ResolveInstanceModelFacts.
		// minimalWorktreeToolRegistry=true keeps delegate catalog enumeration out of startup so
		// only CheapModel migration touches google-vertex-express.
		metaCheapOnly := schema.SessionMeta{
			ID:         "0123456789ABCDEFGHJKMNPQRU",
			CreatedAt:  time.Now(),
			Model:      "gemini-3.8-flash",
			ProfileID:  "google",
			CheapModel: "google-vertex-express/gemini-3.5-flash-lite",
		}
		sessCheap, err := RestoreSessionFromMetaWithConfig(cRepl, profRepl, execenv.NewLocalExecutionEnvironment(t.TempDir()), metaCheapOnly, RestoreSessionConfig{
			StateDir: t.TempDir(),
			testOnly: testConfig{minimalWorktreeToolRegistry: true, skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(rRepl, ref)
			},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig (cheap only): %v", err)
		}
		if got := sessCheap.profile.CheapModelRefString(); got != "google-vertex-express/gemini-3.5-flash-lite" {
			t.Fatalf("configured replacement CheapModel pruned: got %q, want google-vertex-express/gemini-3.5-flash-lite", got)
		}
		if _, statErr := os.Stat(credMarker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("CheapModel migration check executed command credential unexpectedly: %v", statErr)
		}
		sessCheap.Close()

		// Also verify saved ModelFallbacks pointing to the configured replacement instance survive.
		metaBoth := schema.SessionMeta{
			ID:         "0123456789ABCDEFGHJKMNPQRV",
			CreatedAt:  time.Now(),
			Model:      "gemini-3.8-flash",
			ProfileID:  "google",
			CheapModel: "google-vertex-express/gemini-3.5-flash-lite",
			Config: schema.ConfigSnapshot{
				ModelFallbacks: []string{"google-vertex-express/gemini-3.8-flash"},
			},
		}
		sessBoth, err := RestoreSessionFromMetaWithConfig(cRepl, profRepl, execenv.NewLocalExecutionEnvironment(t.TempDir()), metaBoth, RestoreSessionConfig{
			StateDir: t.TempDir(),
			testOnly: testConfig{minimalWorktreeToolRegistry: true, skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(rRepl, ref)
			},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig (both): %v", err)
		}
		if got := sessBoth.profile.CheapModelRefString(); got != "google-vertex-express/gemini-3.5-flash-lite" {
			t.Fatalf("configured replacement CheapModel = %q, want google-vertex-express/gemini-3.5-flash-lite", got)
		}
		if len(sessBoth.cfg.ModelFallbacks) != 1 || sessBoth.cfg.ModelFallbacks[0] != "google-vertex-express/gemini-3.8-flash" {
			t.Fatalf("configured replacement ModelFallbacks = %v, want [google-vertex-express/gemini-3.8-flash]", sessBoth.cfg.ModelFallbacks)
		}
		sessBoth.Close()
	})
}

type modelAvailabilityAdapter struct {
	fakeAdapter
	models  []registry.Model
	calls   atomic.Int32
	observe func(context.Context)
	listErr error
}

func (a *modelAvailabilityAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	a.calls.Add(1)
	if a.observe != nil {
		a.observe(ctx)
	}
	if a.listErr != nil {
		return nil, a.listErr
	}
	return append([]registry.Model(nil), a.models...), nil
}

func TestNewSessionReusesValidatedModelsAndBoundsDelegateSchema(t *testing.T) {
	t.Parallel()
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 16))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)

	sess, err := NewSession(client, NewOpenAIProfile(models[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if got := adapter.calls.Load(); got != 1 {
		t.Fatalf("selected provider listing calls = %d, want one validation fetch reused by startup snapshot", got)
	}
	props := sess.delegateToolDefinition().Parameters["properties"].(map[string]any)
	modelDescription := props["model"].(map[string]any)["description"].(string)
	if got := len([]byte(modelDescription)); got > modelavailability.DefaultInlineMaxBytes {
		t.Fatalf("delegate model description = %d bytes, exceeds %d-byte contract", got, modelavailability.DefaultInlineMaxBytes)
	}
	if !sess.reg.RegisteredNames()["model_list"] {
		t.Fatal("model_list is not registered when the verified choices do not fit in the bounded schema description")
	}
}

func TestNewSessionEnumeratesOtherProvidersUnderLifetimeContext(t *testing.T) {
	t.Parallel()
	type ownerContextKey struct{}
	const ownerMarker = "one-shot-run"

	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
	selected.name = "openai"
	var inheritedOwner atomic.Bool
	other := &modelAvailabilityAdapter{
		models: []registry.Model{{ID: "claude-opus-4-6"}},
		observe: func(ctx context.Context) {
			inheritedOwner.Store(ctx.Value(ownerContextKey{}) == ownerMarker)
		},
	}
	other.name = "anthropic"
	client := llm.NewClient()
	client.Register(selected)
	client.Register(other)
	owner := context.WithValue(context.Background(), ownerContextKey{}, ownerMarker)

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{LifetimeContext: owner})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if !inheritedOwner.Load() {
		t.Fatal("other-provider model enumeration did not inherit the session lifetime context")
	}
}

func TestRestoreSessionReusesSelectedModelsAndAdvertisesSnapshot(t *testing.T) {
	t.Parallel()
	type ownerContextKey struct{}
	const ownerMarker = "restored-run"

	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
	selected.name = "openai"
	var inheritedOwner atomic.Bool
	other := &modelAvailabilityAdapter{
		models: []registry.Model{{ID: "claude-opus-4-6"}},
		observe: func(ctx context.Context) {
			inheritedOwner.Store(ctx.Value(ownerContextKey{}) == ownerMarker)
		},
	}
	other.name = "anthropic"
	client := llm.NewClient()
	client.Register(selected)
	client.Register(other)
	owner := context.WithValue(context.Background(), ownerContextKey{}, ownerMarker)
	stateDir := t.TempDir()
	meta := schema.SessionMeta{
		ID:        ulid.Make().String(),
		ProfileID: "openai",
		Model:     "gpt-5.5",
		Config:    (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}

	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.5"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{
			LifetimeContext: owner,
			StateDir:        stateDir,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	if got := selected.calls.Load(); got != 1 {
		t.Fatalf("selected provider listing calls = %d, want one metadata fetch reused by restored snapshot", got)
	}
	if got := other.calls.Load(); got != 1 {
		t.Fatalf("other provider listing calls = %d, want one restored snapshot fetch", got)
	}
	if !inheritedOwner.Load() {
		t.Fatal("other-provider model enumeration did not inherit the restored session lifetime context")
	}
	wantChoices := []string{"anthropic/claude-opus-4-6", "openai/gpt-5.5"}
	if sess.modelSnapshot == nil || !slices.Equal(sess.modelSnapshot.Choices, wantChoices) {
		t.Fatalf("restored model snapshot choices = %#v, want %q", sess.modelSnapshot, wantChoices)
	}
	properties := sess.delegateToolDefinition().Parameters["properties"].(map[string]any)
	modelDescription := properties["model"].(map[string]any)["description"].(string)
	if sess.delegateModelDescription == "" || !strings.HasSuffix(modelDescription, sess.delegateModelDescription) {
		t.Fatal("restored delegate schema does not advertise its captured model snapshot")
	}
}

func TestSessionsWithoutDelegateCapabilitySkipModelAvailabilityCapture(t *testing.T) {
	t.Parallel()
	newClient := func() (*llm.Client, *modelAvailabilityAdapter, *modelAvailabilityAdapter) {
		selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
		selected.name = "openai"
		other := &modelAvailabilityAdapter{models: []registry.Model{{ID: "claude-opus-4-6"}}}
		other.name = "anthropic"
		client := llm.NewClient()
		client.Register(selected)
		client.Register(other)
		return client, selected, other
	}
	assertLeaf := func(t *testing.T, sess *Session, selected, other *modelAvailabilityAdapter) {
		t.Helper()
		if got := selected.calls.Load(); got != 1 {
			t.Fatalf("selected provider listing calls = %d, want one live metadata fetch", got)
		}
		if got := other.calls.Load(); got != 0 {
			t.Fatalf("other provider listing calls = %d, want none for a leaf session", got)
		}
		if sess.modelSnapshot != nil {
			t.Fatalf("leaf model snapshot = %#v, want nil", sess.modelSnapshot)
		}
		if sess.reg.Get("model_list") != nil {
			t.Fatal("leaf registry contains model_list")
		}
		if sess.reg.Get("delegate") != nil {
			t.Fatal("leaf registry contains delegate")
		}
	}

	t.Run("fresh", func(t *testing.T) {
		client, selected, other := newClient()
		cfg := SessionConfig{}
		cfg.spawn.depth = 1
		cfg.spawn.parentSessionID = "parent-session"
		cfg.spawn.delegationAllowance = 0
		cfg.testOnly = testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		assertLeaf(t, sess, selected, other)
	})

	t.Run("restored", func(t *testing.T) {
		client, selected, other := newClient()
		meta := schema.SessionMeta{
			ID:         ulid.Make().String(),
			ProfileID:  "openai",
			Model:      "gpt-5.5",
			IsSubagent: true,
			Config:     (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
		}
		restoreCfg := RestoreSessionConfig{
			StateDir: t.TempDir(),
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}
		restoreCfg.spawn.depth = 1
		restoreCfg.spawn.parentSessionID = "parent-session"
		restoreCfg.spawn.delegationAllowance = 0
		sess, err := RestoreSessionFromMetaWithConfig(
			client,
			NewOpenAIProfile("gpt-5.5"),
			execenv.NewLocalExecutionEnvironment(t.TempDir()),
			meta,
			restoreCfg,
		)
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer sess.Close()
		assertLeaf(t, sess, selected, other)
	})

	t.Run("fresh restricted by allowed tools", func(t *testing.T) {
		client, selected, other := newClient()
		cfg := SessionConfig{}
		cfg.spawn.depth = 1
		cfg.spawn.parentSessionID = "parent-session"
		cfg.spawn.delegationAllowance = 1
		cfg.spawn.allowedToolNames = []string{"read_file"}
		cfg.testOnly = testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		assertLeaf(t, sess, selected, other)
	})

	t.Run("restored under tool ceiling", func(t *testing.T) {
		client, selected, other := newClient()
		meta := schema.SessionMeta{
			ID:         ulid.Make().String(),
			ProfileID:  "openai",
			Model:      "gpt-5.5",
			IsSubagent: true,
			Config:     (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
		}
		restoreCfg := RestoreSessionConfig{
			StateDir: t.TempDir(),
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}
		restoreCfg.spawn.depth = 1
		restoreCfg.spawn.parentSessionID = "parent-session"
		restoreCfg.spawn.delegationAllowance = 1
		restoreCfg.spawn.toolNameCeiling = []string{"communicate"}
		sess, err := RestoreSessionFromMetaWithConfig(
			client,
			NewOpenAIProfile("gpt-5.5"),
			execenv.NewLocalExecutionEnvironment(t.TempDir()),
			meta,
			restoreCfg,
		)
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer sess.Close()
		assertLeaf(t, sess, selected, other)
	})
}

// TestNewSessionSnapshotOmitsInvisibleRows pins the delegate snapshot to the
// client's visibility rule: a row an instance's own listing marks hidden or
// tool-less is never offered as a delegate choice (spec §5). The rule lives in
// Client.Models, so the session must not need a second filter of its own.
func TestNewSessionSnapshotOmitsInvisibleRows(t *testing.T) {
	t.Parallel()
	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
	selected.name = "openai"
	other := &modelAvailabilityAdapter{models: []registry.Model{
		{ID: "tool-model"},
		{ID: "tool-less-model", Caps: registry.Caps{Tools: new(false)}},
		{ID: "hidden-model", Hidden: true},
	}}
	other.name = "router"
	client := llm.NewClient()
	client.Register(selected)
	client.Register(other)

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	want := []string{"openai/gpt-5.5", "router/tool-model"}
	if sess.modelSnapshot == nil || !slices.Equal(sess.modelSnapshot.Choices, want) {
		t.Fatalf("visible startup choices = %#v, want %q", sess.modelSnapshot, want)
	}
}

func TestNewSessionBoundedSnapshotRetainsSelectedProvider(t *testing.T) {
	t.Parallel()
	const selectedName = "zz-selected-provider"
	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.5"}}}
	selected.name = selectedName
	client := llm.NewClient()
	client.Register(selected)
	for i := range 16 {
		name := fmt.Sprintf("provider-%02d", i)
		adapter := &modelAvailabilityAdapter{models: []registry.Model{{ID: "model"}}}
		adapter.name = name
		client.Register(adapter)
	}
	profile := namedInstanceProfile(selectedName, "openai", "gpt-5.5")

	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	want := selectedName + "/gpt-5.5"
	if sess.modelSnapshot == nil || !slices.Contains(sess.modelSnapshot.Choices, want) {
		t.Fatalf("bounded snapshot omitted selected provider choice %q: %#v", want, sess.modelSnapshot)
	}
	if sess.modelSnapshot.Complete {
		t.Fatal("provider-bounded snapshot claimed to be complete")
	}
}

func TestModelListToolReturnsEveryChoiceExactlyOnceWithinPageBound(t *testing.T) {
	t.Parallel()
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 16))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile(models[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.reg.Get("model_list") == nil {
		t.Fatal("model_list is not registered")
	}
	const maxBytes = 512
	var got []string
	cursor := ""
	pages := 0
	for {
		page := executeModelListPage(t, sess, cursor, modelavailability.DefaultPageMaxCount, maxBytes)
		if len(page.Oversized) != 0 {
			t.Fatalf("page %d marked ordinary choices oversized: %v", pages, page.Oversized)
		}
		got = append(got, page.Choices...)
		pages++
		if page.Terminal {
			if page.Next != "" {
				t.Fatalf("terminal page has continuation %q", page.Next)
			}
			break
		}
		if page.Next == "" {
			t.Fatalf("non-terminal page %d has no continuation", pages-1)
		}
		cursor = page.Next
		if pages > len(models) {
			t.Fatal("model_list did not terminate")
		}
	}
	if pages < 3 {
		t.Fatalf("model_list returned %d pages, want first, middle, and terminal pages", pages)
	}
	if !slices.Equal(got, sess.modelSnapshot.Choices) {
		t.Fatalf("paged choices differ from snapshot:\n got %q\nwant %q", got, sess.modelSnapshot.Choices)
	}
}

// TestModelListContinuationWithoutBoundsReusesTheCursors pins the recovery
// for a continuation that omits max_count and max_bytes: it pages with the
// bounds the cursor was issued for instead of failing on the defaults.
func TestModelListContinuationWithoutBoundsReusesTheCursors(t *testing.T) {
	t.Parallel()
	// Enough models that the snapshot is listed by model_list, not inlined.
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 16))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile(models[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	const maxBytes = 512
	first := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, maxBytes)
	if first.Next == "" {
		t.Fatalf("first page = %+v, want a continuation", first)
	}
	args, err := json.Marshal(map[string]any{"cursor": first.Next})
	if err != nil {
		t.Fatal(err)
	}
	result := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "model-list-continue", Name: "model_list", Arguments: args,
	})
	if result.IsError {
		t.Fatalf("continuation without bounds failed: %s", result.Output)
	}
	var next modelavailability.Page
	if err := json.Unmarshal([]byte(result.Output), &next); err != nil {
		t.Fatalf("decode model_list output: %v", err)
	}
	if len(next.Choices) == 0 || next.Choices[0] != sess.modelSnapshot.Choices[len(first.Choices)] {
		t.Fatalf("continuation choices = %q, want them to start at %q", next.Choices, sess.modelSnapshot.Choices[len(first.Choices)])
	}
	if len([]byte(result.Output)) > maxBytes {
		t.Fatalf("continuation output = %d bytes, want the cursor's max_bytes of %d", len([]byte(result.Output)), maxBytes)
	}
}

// TestModelListContinuationWithChangedBoundsNamesTheCursors pins the error a
// model sees when it changes page bounds mid-listing: the message names the
// cursor's bounds, never an empty page object.
func TestModelListContinuationWithChangedBoundsNamesTheCursors(t *testing.T) {
	t.Parallel()
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%03d-%s", i, strings.Repeat("x", 16))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile(models[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	first := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, 512)
	args, err := json.Marshal(map[string]any{"cursor": first.Next, "max_count": 5, "max_bytes": 512})
	if err != nil {
		t.Fatal(err)
	}
	result := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "model-list-changed", Name: "model_list", Arguments: args,
	})
	const want = "cursor was issued for max_count=128 and max_bytes=512; omit max_count and max_bytes or repeat those values with this cursor, or omit the cursor to start a new listing"
	if !result.IsError || result.Output != want {
		t.Fatalf("changed-bounds continuation = error %v, output %q; want error %q", result.IsError, result.Output, want)
	}
}

func TestModelListToolPreservesJSONUnderConfiguredOutputLimit(t *testing.T) {
	t.Parallel()
	models := make([]registry.Model, modelavailability.DefaultInlineMaxCount+1)
	for i := range models {
		models[i].ID = fmt.Sprintf("model-%02d-%s", i, strings.Repeat("x", 12))
	}
	adapter := &modelAvailabilityAdapter{models: models}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(
		client,
		NewOpenAIProfile(models[0].ID),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"model_list": {MaxChars: 64, MaxLines: 1, Strategy: schema.TruncTail},
		}},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	page := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, 512)
	if len(page.Choices) == 0 {
		t.Fatal("model_list returned no choices")
	}
	repeated := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, 512)
	if !slices.Equal(repeated.Choices, page.Choices) || repeated.Next != page.Next || repeated.Terminal != page.Terminal {
		t.Fatalf("repeated model_list page = %#v, want %#v", repeated, page)
	}
}

func TestModelListContinuationOmitsStatusUnderTightBudget(t *testing.T) {
	t.Parallel()
	models1 := []registry.Model{
		{ID: "model-01"},
		{ID: "model-02"},
	}
	adapter1 := &modelAvailabilityAdapter{models: models1}
	adapter1.name = "provider1"
	adapter2 := &modelAvailabilityAdapter{
		listErr: errors.New("enumeration unavailable"),
	}
	adapter2.name = "provider2"

	client := llm.NewClient()
	client.Register(adapter1)
	client.Register(adapter2)
	sess, err := NewSession(client, NewOpenAIProfile(models1[0].ID), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	first := executeModelListPage(t, sess, "", 1, 2048)
	if first.Next == "" {
		t.Fatalf("first page = %+v, want a continuation", first)
	}
	if len(first.Status) < 2 {
		t.Fatalf("first page status = %#v, want multi-provider status", first.Status)
	}

	next := executeModelListPage(t, sess, first.Next, 1, 2048)
	if next.Status != nil {
		t.Fatalf("continuation page status = %#v, want nil", next.Status)
	}
}

func TestModelListToolReturnsBoundedEmptyTerminalPage(t *testing.T) {
	t.Parallel()
	adapter := &modelAvailabilityAdapter{listErr: errors.New("enumeration unavailable")}
	adapter.name = "openai"
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.reg.Get("model_list") == nil {
		t.Fatal("model_list is not registered")
	}
	const maxBytes = 512
	page := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, maxBytes)
	if !page.Terminal || len(page.Choices) != 0 || page.Next != "" {
		t.Fatalf("empty page = %#v", page)
	}
}

// TestModelListFailedProviderRecoversThroughDelegateOverride pins the recovery
// path model_list advertises for a provider whose startup enumeration failed:
// paging keeps reporting the frozen failure, while a delegate model override
// naming that provider is checked against its live listing at spawn, so the
// provider's models are usable again once the problem clears.
func TestModelListFailedProviderRecoversThroughDelegateOverride(t *testing.T) {
	t.Parallel()
	selected := &modelAvailabilityAdapter{models: []registry.Model{{ID: "gpt-5.4"}}}
	selected.name = "work"
	recovering := &modelAvailabilityAdapter{listErr: errors.New("enumeration unavailable")}
	recovering.name = "work2"
	client := llm.NewClient()
	client.Register(selected)
	client.Register(recovering)
	sess, err := NewSession(client, namedOpenAIInstanceProfile("work", "gpt-5.4"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		ResolveProfile: instanceTestResolver,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.reg.Get("model_list") == nil {
		t.Fatal("model_list is not registered for an incomplete snapshot")
	}
	assertFrozenFailure := func(when string) {
		t.Helper()
		page := executeModelListPage(t, sess, "", modelavailability.DefaultPageMaxCount, modelavailability.DefaultPageMaxBytes)
		if got := page.Status["work2"].Kind; got != modelavailability.StatusFailure {
			t.Fatalf("%s: model_list status for work2 = %q, want %q", when, got, modelavailability.StatusFailure)
		}
		if page.Complete || !slices.Equal(page.Choices, []string{"work/gpt-5.4"}) {
			t.Fatalf("%s: model_list page = %+v, want the healthy provider's choice in an incomplete snapshot", when, page)
		}
	}
	assertFrozenFailure("before recovery")

	// The provider recovers after startup; the session is not restarted.
	recovering.listErr = nil
	recovering.models = []registry.Model{{ID: "gpt-5.2"}}
	listingsBefore := recovering.calls.Load()

	selection, err := sess.selectSubagentModel(context.Background(), "work2/gpt-5.2", "")
	if err != nil {
		t.Fatalf("delegate override for the recovered provider: %v", err)
	}
	if got := selection.profile.ID() + "/" + selection.profile.Model(); got != "work2/gpt-5.2" {
		t.Fatalf("delegate override resolved to %q, want work2/gpt-5.2", got)
	}
	if recovering.calls.Load() == listingsBefore {
		t.Fatal("delegate override did not consult the recovered provider's live listing")
	}
	if _, err := sess.selectSubagentModel(context.Background(), "work2/not-offered", ""); err == nil {
		t.Fatal("delegate override accepted a model the recovered provider's live listing does not offer")
	}
	assertFrozenFailure("after recovery")
}

func executeModelListPage(t *testing.T, sess *Session, cursor string, maxCount, maxBytes int) modelavailability.Page {
	t.Helper()
	args, err := json.Marshal(map[string]any{
		"cursor": cursor, "max_count": maxCount, "max_bytes": maxBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	result := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "model-list-page", Name: "model_list", Arguments: args,
	})
	if result.IsError {
		t.Fatalf("model_list: %s", result.Output)
	}
	if result.Truncated {
		t.Fatal("model_list output was generically truncated")
	}
	if len([]byte(result.Output)) > maxBytes {
		t.Fatalf("public model_list output = %d bytes, exceeds %d", len([]byte(result.Output)), maxBytes)
	}
	var page modelavailability.Page
	if err := json.Unmarshal([]byte(result.Output), &page); err != nil {
		t.Fatalf("decode model_list output: %v", err)
	}
	return page
}

func TestS5Cov_LiveModelFor(t *testing.T) {
	t.Parallel()
	models := []registry.Resolved{{ModelID: "gpt-5"}, {ModelID: "Claude-X"}}
	if _, ok := liveModelFor(models, ""); ok {
		t.Error("empty model should not match")
	}
	if row, ok := liveModelFor(models, "gpt-5"); !ok || row.ModelID != "gpt-5" {
		t.Errorf("exact match failed: %+v %v", row, ok)
	}
	if row, ok := liveModelFor(models, "claude-x"); !ok || row.ModelID != "Claude-X" {
		t.Errorf("case-insensitive match failed: %+v %v", row, ok)
	}
	if _, ok := liveModelFor(models, "unknown"); ok {
		t.Error("unknown model should not match")
	}
}

func TestLiveModelFor_PrefersExactIDBeforeWhitespaceNormalization(t *testing.T) {
	t.Parallel()
	models := []registry.Resolved{
		{ModelID: "gpt-5", WireID: "normalized"},
		{ModelID: "gpt-5 ", WireID: "exact"},
	}

	row, ok := liveModelFor(models, "gpt-5 ")
	if !ok || row.WireID != "exact" {
		t.Fatalf("liveModelFor exact match = (%+v, %v), want exact raw ID", row, ok)
	}
}

func TestS5Cov_ResolveLiveModelProfile_NilGuards(t *testing.T) {
	t.Parallel()
	if got := resolveLiveModelProfile(context.TODO(), nil, nil); got != nil {
		t.Error("nil client+profile should return the (nil) profile")
	}
}

func newProviderIdleSession(t *testing.T, adapter llm.ProviderAdapter, profile *provider.Profile, cfg SessionConfig) *Session {
	t.Helper()
	sess := newSession(t, withAdapter(adapter), withProfile(profile), withConfig(cfg))
	drainSessionEvents(sess)
	return sess
}

func providerIdleConfig(t *testing.T, value string) SessionConfig {
	t.Helper()
	var cfg SessionConfig
	if err := json.Unmarshal([]byte(`{"provider_idle_timeout":"`+value+`"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestProviderIdleConfigPersistsAndBuildsRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{{"", 10 * time.Minute}, {"45s", 45 * time.Second}} {
		cfg := providerIdleConfig(t, tc.value)
		cfg.applyDefaults()
		restored := configFromSnapshot(cfg.toSnapshot())
		s := &Session{cfg: restored}
		req := s.buildModelRequest(NewOpenAIProfile("gpt-5.2"), "sys", nil, nil, "", 0)
		if req.AdapterTimeout.Request != 0 {
			t.Errorf("total deadline=%v, want disabled", req.AdapterTimeout.Request)
		}
		if req.AdapterTimeout.StreamRead != tc.want {
			t.Errorf("idle for %q=%v, want %v", tc.value, req.AdapterTimeout.StreamRead, tc.want)
		}
	}
}

func TestProviderIdleConfigRejectsInvalidDuration(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"-1s", "0s", "forever", "999999999999999999999h"} {
		cfg := providerIdleConfig(t, value)
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err == nil {
			s.Close()
			t.Errorf("accepted invalid idle duration %q", value)
		}
	}
}

func TestProviderIdleConfigResumeAndFrozenDelegate(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	frozen := SessionConfig{ProviderIdleTimeout: "45s"}.toSnapshot()
	child := subagentConfigFromFrozenDescriptor(frozen, SessionConfig{ProviderIdleTimeout: "2m"})
	if child.ProviderIdleTimeout != "45s" {
		t.Fatalf("frozen delegate timeout=%q", child.ProviderIdleTimeout)
	}
	for _, override := range []string{"", "2m", "-1s"} {
		meta := schema.SessionMeta{ID: "idle-resume", ProfileID: "openai", Model: "gpt-5.2", Config: frozen}
		restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{ProviderIdleTimeout: override, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}})
		if override == "-1s" {
			if err == nil {
				restored.Close()
				t.Fatal("restore accepted invalid duration")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		want := "45s"
		if override != "" {
			want = override
		}
		if got := restored.cfg.ProviderIdleTimeout; got != want {
			t.Errorf("restored idle=%q, want %q", got, want)
		}
		restored.Close()
	}
}

func TestProviderIdleCompactionFallbackUsesSessionPolicy(t *testing.T) {
	t.Parallel()
	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model == "gpt-4.1-nano" {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "bad request", nil, nil)
		}
		return llm.Response{Message: llm.Assistant("summary")}, nil
	}
	sess := newProviderIdleSession(t, adapter, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"), SessionConfig{ProviderIdleTimeout: "45s"})
	if _, err := sess.contextMgr.ElicitNote(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	requests := adapter.Requests()
	if len(requests) != 2 || requests[0].Model != "gpt-4.1-nano" || requests[1].Model != "gpt-5.2" {
		t.Fatalf("expected cheap then session-model requests, got %+v", requests)
	}
	for _, req := range requests {
		if req.AdapterTimeout == nil || req.AdapterTimeout.StreamRead != 45*time.Second || req.AdapterTimeout.Request != 0 {
			t.Errorf("model %s timeout = %+v, want 45s idle and no total", req.Model, req.AdapterTimeout)
		}
	}
}

type visionIdleCaptureAdapter struct {
	fakeAdapter
	deadline bool
	request  llm.Request
}

func (a *visionIdleCaptureAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_, a.deadline = ctx.Deadline()
	a.request = req
	return llm.Response{Message: llm.Assistant("description")}, nil
}
func TestProviderIdleVisionUsesSessionPolicyWithoutTotalDeadline(t *testing.T) {
	t.Parallel()
	adapter := &visionIdleCaptureAdapter{name: "openai"}
	// The fixture is the text-only gpt-5.2-codex row: a session model that
	// sees tool-result images natively skips image descriptions by default,
	// and this test is about the idle policy the request carries.
	sess := newProviderIdleSession(t, adapter, NewOpenAIProfile("gpt-5.2-codex"), SessionConfig{ProviderIdleTimeout: "45s"})
	sess.describeImageCall(context.Background(), tool.ExecResult{ImageData: []byte("png"), ImageMediaType: "image/png"})
	if adapter.request.AdapterTimeout == nil {
		t.Fatal("vision request not captured")
	}
	if adapter.deadline {
		t.Error("vision request adds a default total context deadline")
	}
	if adapter.request.AdapterTimeout.Request != 0 {
		t.Errorf("vision total timeout=%v, want disabled", adapter.request.AdapterTimeout.Request)
	}
	if adapter.request.AdapterTimeout.StreamRead != 45*time.Second {
		t.Errorf("vision idle=%v, want configured 45s", adapter.request.AdapterTimeout.StreamRead)
	}
}

func TestProviderIdleAuxiliarySessionRequests(t *testing.T) {
	for _, value := range []string{"", "45s"} {
		for _, path := range []string{"compaction", "cheap caller", "naming", "prompt hook"} {
			t.Run(value+"/"+path, func(t *testing.T) {
				want := 10 * time.Minute
				if value != "" {
					want = 45 * time.Second
				}
				var captured []llm.Request
				adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
					captured = append(captured, req)
					return llm.Response{Message: llm.Assistant(`{"name":"Test Session"}`)}
				})
				sess := newProviderIdleSession(t, adapter, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-4.1-nano"), SessionConfig{ProviderIdleTimeout: value, PluginDirs: []string{t.TempDir()}})
				sess.client.SetDefaultProvider("openai")
				ctx := context.Background()
				var err error
				switch path {
				case "compaction":
					_, err = sess.contextMgr.ElicitNote(ctx, nil, nil)
				case "cheap caller":
					_, err = sess.auxLLM.Complete(ctx, sess.currentProfile(), singlecall.CompleteRequest{
						Messages: []llm.Message{llm.User("summarize")},
					})
				case "prompt hook":
					sess.hookRunner.Add(plugin.HookUserPromptSubmit, plugin.RegisteredHook{Type: "prompt", Prompt: "check request"})
					sess.hookRunner.RunUserPromptSubmit(ctx, hooks.Input{})
				case "naming":
					err = sess.nameSessionFromText(ctx, naming.SourcePrompt, "test the session")
				}
				if err != nil {
					t.Fatal(err)
				}
				if len(captured) != 1 {
					t.Fatalf("captured %d requests, want 1", len(captured))
				}
				for _, req := range captured {
					if req.AdapterTimeout == nil {
						t.Fatal("auxiliary request omitted session timeout")
					}
					if req.AdapterTimeout.StreamRead != want {
						t.Errorf("idle = %v, want %v", req.AdapterTimeout.StreamRead, want)
					}
					if req.AdapterTimeout.Request != 0 {
						t.Errorf("total = %v, want disabled", req.AdapterTimeout.Request)
					}
				}
			})
		}
	}
}

// ── Fallback chain and continuation recovery ─────────────────────────────────

// TestFallbackChain_MidChainProviderUnhealthyAbortsWalk: the primary rejects
// permanently so the chain walks, the first fallback burns its consume-phase
// streak and returns llm.ProviderUnhealthyError, and that verdict ends the
// round — the second fallback is never tried and last-error-wins does not
// replace the verdict with a later group's failure. An unhealthy verdict
// indicts the provider's transport, which every same-provider fallback shares.
func TestFallbackChain_MidChainProviderUnhealthyAbortsWalk(t *testing.T) {
	t.Parallel()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	midStreamErr := llm.ErrorFromHTTPStatus("openai", 503, "upstream stream died", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr: map[string]error{
			"primary":    permErr,
			"fallback-c": llm.ErrorFromHTTPStatus("openai", 403, "fallback-c denied", nil, nil),
		},
		script: map[string]func(*llm.ChanStream){
			"fallback-b": streamThenFail("partial draft", midStreamErr),
		},
	}
	sess := unhealthyChainSession(t, a)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))

	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); !ok {
		t.Fatalf("terminal error = %v (%T), want *llm.ProviderUnhealthyError from the fallback-b group", err, err)
	}
	got := a.Models()
	// The primary's permanent rejection is not retried; fallback-b burns the
	// four-attempt consume-phase streak; fallback-c is never reached.
	want := []string{"primary", "fallback-b", "fallback-b", "fallback-b", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("streamed models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("streamed models = %v, want %v", got, want)
		}
	}
}

// TestFallbackChain_ResetsAssistantTextBetweenGroups: spec's "Group-transition
// reset" — OnReset only fires between attempts WITHIN one group, so a chain
// walk from a group that already delivered partial output leaves that
// partial rendered above the next group's output. Before the fallback's
// callModel runs, the session must emit EventAssistantTextReset exactly once
// so the fallback's text replaces rather than appends to the primary's
// dangling partial.
func TestFallbackChain_ResetsAssistantTextBetweenGroups(t *testing.T) {
	t.Parallel()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	stop := llm.FinishReason{Reason: llm.FinishReasonStop, Raw: "stop"}
	a := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"primary": streamThenFail("partial answer", permErr),
			"fallback-b": func(st *llm.ChanStream) {
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "fallback answered"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextEnd, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &stop})
			},
		},
	}
	sess := unhealthyPrimarySession(t, a, "fallback-b")
	evs, mu, done := collectEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v, want nil (fallback should succeed)", err)
	}

	sess.Close()
	<-done

	mu.Lock()
	var resets int
	for _, ev := range *evs {
		if ev.Kind == events.EventAssistantTextReset {
			resets++
		}
	}
	mu.Unlock()
	if resets != 1 {
		t.Fatalf("EventAssistantTextReset count = %d, want exactly 1 (once, before the fallback group runs)", resets)
	}
}

// TestFallbackChain_NoResetWhenNoGroupProducedOutput is the negative control
// for TestFallbackChain_ResetsAssistantTextBetweenGroups: the primary is
// rejected at stream open (nothing ever rendered), so the fallback's
// callModel must run with NO reset — there is nothing on screen to clear.
// Without the BestSalvage() guard, an unconditional reset would still pass
// the "exactly 1" assertion above (that test's primary always has output);
// this is the case that actually discriminates a guarded reset from an
// unconditional one.
func TestFallbackChain_NoResetWhenNoGroupProducedOutput(t *testing.T) {
	t.Parallel()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	stop := llm.FinishReason{Reason: llm.FinishReasonStop, Raw: "stop"}
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr: map[string]error{
			"primary": permErr,
		},
		script: map[string]func(*llm.ChanStream){
			"fallback-b": func(st *llm.ChanStream) {
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "fallback answered"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextEnd, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &stop})
			},
		},
	}
	sess := unhealthyPrimarySession(t, a, "fallback-b")
	evs, mu, done := collectEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v, want nil (fallback should succeed)", err)
	}

	sess.Close()
	<-done

	mu.Lock()
	var resets int
	for _, ev := range *evs {
		if ev.Kind == events.EventAssistantTextReset {
			resets++
		}
	}
	mu.Unlock()
	if resets != 0 {
		t.Fatalf("EventAssistantTextReset count = %d, want 0 (the primary never rendered anything)", resets)
	}
}

// TestContinuationRecovery_SkippedOnProviderUnhealthyVerdict: the primary group
// burns its consume-phase streak and settles with llm.ProviderUnhealthyError.
// The verdict wraps its last attempt error, and that attempt error names a
// missing previous_response — so without a guard the verdict matches the
// continuation-recovery predicate *through* the wrapped error and the round
// spends a second full retry group against a provider RetryStream just declared
// unhealthy. Exactly one group must run.
func TestContinuationRecovery_SkippedOnProviderUnhealthyVerdict(t *testing.T) {
	t.Parallel()
	// A mid-stream in-band failure whose text names the anchor as missing: the
	// only error shape that reaches the recovery predicate through the verdict.
	midStreamErr := llm.ErrorFromHTTPStatus("openai", 503, "previous_response resp_anchor not found", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"primary": streamThenFail("partial draft", midStreamErr),
		},
	}
	sess := unhealthyPrimarySession(t, a)
	drainSessionEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), continuationRecoveryRequest(), []llm.Message{llm.User("full history")}, ""))

	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); !ok {
		t.Fatalf("terminal error = %v (%T), want *llm.ProviderUnhealthyError", err, err)
	}
	reqs := a.Requests()
	for _, req := range reqs {
		if req.HistoryMode == llm.HistoryModeFullHistoryFallback {
			t.Fatalf("continuation-recovery re-call issued after an unhealthy verdict (requests: %d)", len(reqs))
		}
	}
	if len(reqs) != modelRetryFailFastAfter {
		t.Fatalf("stream attempts = %d, want %d (the primary group alone)", len(reqs), modelRetryFailFastAfter)
	}
}

// TestContinuationRecovery_SkippedWithoutRetainedHistory pins the retry's own
// precondition: the rebuilt request sends the history the round retained, so a
// delta paired with none must decline rather than dispatch a message-less
// round.
func TestContinuationRecovery_SkippedWithoutRetainedHistory(t *testing.T) {
	t.Parallel()
	anchorMissing := llm.ErrorFromHTTPStatus("openai", 404, "previous_response resp_anchor not found", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr:  map[string]error{"primary": anchorMissing},
	}
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := newSession(t,
		withAdapter(a),
		withProfile(NewOpenAIProfile("primary")),
		withConfig(SessionConfig{LLMRetryPolicy: &policy}),
	)
	drainSessionEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), continuationRecoveryRequest(), nil, ""))

	if !errors.Is(err, anchorMissing) {
		t.Fatalf("terminal error = %v, want the anchor rejection itself — a message-less recovery round would replace it", err)
	}
	for _, req := range a.Requests() {
		if req.HistoryMode == llm.HistoryModeFullHistoryFallback {
			t.Fatalf("recovery re-call issued with no retained history: %+v", req)
		}
	}
}

func TestFallbackChain_ContinuationRejectionRetriesFullHistoryBeforeModelFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	continuationErr := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{
			"code":    "previous_response_not_found",
			"message": "Previous response not found",
			"type":    "invalid_request_error",
		},
	}, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch len(req.Messages) {
			case 1:
				return llm.Response{}, continuationErr
			case 2:
				if req.Model != "primary" {
					t.Fatalf("same-endpoint recovery model = %q, want primary", req.Model)
				}
				return agenttest.FinalResponse("full-history recovery answered"), nil
			default:
				t.Fatalf("unexpected request messages: %+v", req.Messages)
				return llm.Response{}, nil
			}
		},
	}
	c.Register(f)

	sess := openPrimaryFallbackSession(t, dir, c)
	defer sess.Close()
	drainSessionEvents(sess)

	req := phase8DeltaRequest()
	_, usedReq, attempt, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), req, phase8FullHistory(), ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	if usedReq.HistoryMode != llm.HistoryModeFullHistoryFallback {
		t.Fatalf("used history mode = %q, want %q", usedReq.HistoryMode, llm.HistoryModeFullHistoryFallback)
	}
	if attempt.HistoryMode != llm.HistoryModeFullHistoryFallback {
		t.Fatalf("attempt history mode = %q, want %q", attempt.HistoryMode, llm.HistoryModeFullHistoryFallback)
	}
	requests := f.Requests()
	if len(requests) != 2 {
		t.Fatalf("request count = %d, want 2", len(requests))
	}
	if requests[0].HistoryMode != llm.HistoryModeResponsesDelta || requests[0].PreviousResponseID != "resp_phase8_anchor" {
		t.Fatalf("first request = %+v", requests[0])
	}
	if requests[1].HistoryMode != llm.HistoryModeFullHistoryFallback ||
		requests[1].PreviousResponseID != "" ||
		requests[1].Continuation != nil ||
		requestMessagesContainText(requests[1].Messages, "PHASE8_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[1].Messages, "PHASE8_FULL_HISTORY_MARKER") {
		t.Fatalf("full-history retry request = %+v", requests[1])
	}
}

func TestFallbackChain_ContinuationRecoveryFailureThenModelFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	continuationErr := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{"code": "previous_response_not_found", "message": "Previous response not found"},
	}, nil)
	recoveryErr := llm.ErrorFromHTTPStatus("openai", 403, "recovery denied", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				if req.HistoryMode == llm.HistoryModeResponsesDelta {
					return llm.Response{}, continuationErr
				}
				if req.HistoryMode == llm.HistoryModeFullHistoryFallback {
					return llm.Response{}, recoveryErr
				}
			case "fallback-b":
				return agenttest.FinalResponse("fallback model answered"), nil
			}
			t.Fatalf("unexpected request: model=%q history_mode=%q", req.Model, req.HistoryMode)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	sess := openPrimaryFallbackSession(t, dir, c)
	defer sess.Close()
	drainSessionEvents(sess)

	_, usedReq, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), phase8DeltaRequest(), phase8FullHistory(), ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	if usedReq.Model != "fallback-b" || usedReq.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("used request = %+v", usedReq)
	}
	got := f.Models()
	want := []string{"primary", "primary", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("models = %v, want %v", got, want)
		}
	}
	requests := f.Requests()
	if len(requests) != 3 {
		t.Fatalf("request count = %d, want 3", len(requests))
	}
	if requests[2].HistoryMode != llm.HistoryModeFullHistory ||
		requests[2].PreviousResponseID != "" ||
		requests[2].Continuation != nil ||
		requestMessagesContainText(requests[2].Messages, "PHASE8_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[2].Messages, "PHASE8_FULL_HISTORY_MARKER") {
		t.Fatalf("model fallback request = %+v", requests[2])
	}
}

func TestFallbackChain_NonContinuationErrorSkipsFullHistoryRetry(t *testing.T) {
	dir := t.TempDir()
	c := llm.NewClient()

	invalidErr := llm.ErrorFromHTTPStatus("openai", 422, "input item is invalid", map[string]any{
		"error": map[string]any{"code": "invalid_request_error", "message": "input item is invalid"},
	}, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				return llm.Response{}, invalidErr
			case "fallback-b":
				return agenttest.FinalResponse("fallback model answered"), nil
			}
			t.Fatalf("unexpected model %q", req.Model)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	sess := openPrimaryFallbackSession(t, dir, c)
	defer sess.Close()
	drainSessionEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), phase8DeltaRequest(), phase8FullHistory(), ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	got := f.Models()
	want := []string{"primary", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("models = %v, want %v", got, want)
		}
	}
	requests := f.Requests()
	if len(requests) != 2 {
		t.Fatalf("request count = %d, want 2", len(requests))
	}
	if requests[1].HistoryMode != llm.HistoryModeFullHistory ||
		requests[1].PreviousResponseID != "" ||
		requests[1].Continuation != nil ||
		requestMessagesContainText(requests[1].Messages, "PHASE8_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[1].Messages, "PHASE8_FULL_HISTORY_MARKER") {
		t.Fatalf("model fallback request = %+v", requests[1])
	}
}

func phase8DeltaRequest() llm.Request {
	return llm.Request{
		Provider:           "openai",
		Model:              "primary",
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp_phase8_anchor",
		Continuation: &llm.ContinuationMetadata{
			PreviousResponseIDHash: "cont-handle-v1:response_id:phase8",
		},
		Messages: []llm.Message{
			llm.User("PHASE8_DELTA_ONLY_MARKER"),
		},
	}
}

// phase8FullHistory is the message list the round kept when it cut the delta:
// callModelWithFallback's own parameter now, never a request field.
func phase8FullHistory() []llm.Message {
	return []llm.Message{
		llm.User("PHASE8_FULL_HISTORY_MARKER"),
		llm.Assistant("prior assistant"),
	}
}

func TestSession_WebSearch_FlagSetOnRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "done"}},
			},
			Finish: llm.FinishReason{Reason: "stop"},
			Usage:  llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		})
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatalf("no requests captured")
	}
	if !reqs[0].WebSearch {
		t.Fatalf("WebSearch flag not set on request")
	}
}

// TestSession_WebSearch_FlagNotSetWhenBaseURLDiverges pins that an
// instance with its own base_url no longer inherits the vendor's
// provider-level web_search (llm/registry's endpoint gate), so the request
// this session builds must not carry the flag - a gateway that does not
// implement the hosted tool rejects it, ending the session on turn one.
// "gw" is the fixture's base=openai instance pointed at a different
// base_url (profile_testhelpers_test.go); it never sets web_search itself.
//
// This test only proves the session's own derivation (providerWebSearchEnabled
// -> profile.SupportsWebSearch -> registry.BoolValue) reads a gated profile
// correctly - BoolValue collapses nil and false alike, so it would pass
// unchanged whether the registry stripped WebSearch to nil or to false. It
// cannot, on its own, see a fail-open gap at the wire-building layer, where
// a caller that sets Request.WebSearch directly (bypassing
// providerWebSearchEnabled entirely - cmd/llmcall's --web-search flag, for
// one) would hit a protocol adapter's own gate (caps.WebSearch == nil ||
// *caps.WebSearch), which treats nil as permissive. The wire-layer leak is
// pinned separately and directly in llm/providers/responses
// (TestBuildBody_WebSearchNilCapsIsFailOpen); this test closes the gap at
// its own layer instead by also asserting the resolved Caps.WebSearch
// pointer itself is explicit false, not nil, so a registry regression back
// to nil'ing the cap fails here even though req.WebSearch would still read
// false.
func TestSession_WebSearch_FlagNotSetWhenBaseURLDiverges(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("gw", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "done"}},
			},
			Finish: llm.FinishReason{Reason: "stop"},
			Usage:  llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		})
	})
	c.Register(f)

	profile := resolveTestProfile("gw", nil, "gpt-5.2")
	if profile.SupportsWebSearch() {
		t.Fatal("pre-condition: gw must not resolve web_search (its base_url diverges from openai's default)")
	}
	if ws := profile.Resolved().Caps.WebSearch; ws == nil || *ws {
		t.Fatalf("pre-condition: gw's resolved Caps.WebSearch must be an explicit false, not nil (nil is fail-open at the adapter layer): %v", ws)
	}

	sess := newSession(t, withClient(c), withProfile(withTestSessionNamer(c, profile)), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatalf("no requests captured")
	}
	if reqs[0].WebSearch {
		t.Fatalf("WebSearch flag set on request for a base_url-diverged instance")
	}
}

func TestSession_RecordInputTokens_SkipsWebSearchResponse(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Response 1: contains ContentWebSearch — inflated tokens should NOT be recorded.
	// Response 2: no web search — tokens should be recorded normally.
	c.Register(newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{Query: "test query"}},
					{Kind: llm.ContentText, Text: "Found results via web search."},
				},
			},
			Usage: llm.Usage{InputTokens: 200_000}, // inflated ~2x
		})
	}, func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "done"}},
			},
			Usage: llm.Usage{InputTokens: 100_000}, // real count
		})
	}))

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-opus-4-6")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := context.Background()

	// First call: web search response with inflated tokens.
	if _, err := sess.ProcessInput(ctx, "search something", nil); err != nil {
		t.Fatal(err)
	}

	// The inflated 200K should NOT have been recorded as lastInputTokens;
	// the prior value (0 for a fresh session) must be preserved.
	lit := sess.contextMgr.LastInputTokens()
	if lit != 0 {
		t.Fatalf("lastInputTokens after web-search response = %d, want 0 (inflated tokens must not be recorded; prior value must be preserved)", lit)
	}

	// Second call: normal response.
	if _, err := sess.ProcessInput(ctx, "follow up", nil); err != nil {
		t.Fatal(err)
	}

	// Now the real 100K should be recorded.
	lit2 := sess.contextMgr.LastInputTokens()
	if lit2 != 100_000 {
		t.Fatalf("lastInputTokens after normal response = %d, want 100000", lit2)
	}
}

// kata 3xbh: when the model API call fails mid-session and retries are
// exhausted, ProcessInput must return the provider error to the caller
// rather than swallow it and return ("", nil). Toil and other callers cannot
// distinguish "agent finished" from "provider died" otherwise.
func TestSession_ProvideErrorReturnsErrorToCaller(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	// Adapter that returns a non-retryable stream-open error mimicking the
	// gpt-5.4 "failed on both endpoints" production failure: the provider
	// stream cannot be opened at all.
	f := &streamingAdapter{
		name: "openai",
		streamErr: llm.NewStreamError("openai",
			`openai: model "gpt-5.4" failed on both endpoints — `+
				`/v1/responses: empty stream (model not supported); `+
				`/v1/chat/completions: openai error (status=403)`, nil),
	}
	c.Register(f)

	// Zero retries so the test runs fast: one attempt, fail, propagate.
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.4")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	drainEvents(sess)

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err == nil {
		t.Fatalf("ProcessInput: got nil error, want provider error (got output %q)", out)
	}
	// The caller needs enough context to identify the failure as a provider
	// error, not an agent-quiescence. The wrapper must mention "provider" so
	// callers (e.g. toil) can pattern-match without parsing adapter-specific
	// error message formats.
	msg := err.Error()
	if !strings.Contains(strings.ToLower(msg), "provider") {
		t.Fatalf("ProcessInput error message does not contain \"provider\": %q", msg)
	}
	// And the original adapter detail must still be reachable via Unwrap so
	// callers that want to log the underlying cause can still get it.
	if !strings.Contains(msg, "failed on both endpoints") && !strings.Contains(msg, "openai") {
		t.Fatalf("ProcessInput error message does not retain adapter detail: %q", msg)
	}
	// The underlying llm.Error must remain reachable via errors.As so callers
	// inspecting status codes / provider names continue to work.
	if _, ok := errors.AsType[llm.Error](err); !ok {
		t.Fatalf("ProcessInput error does not unwrap to llm.Error: %v", err)
	}
}

func TestSession_NonRetryableProviderErrorLeavesSessionIdle(t *testing.T) {
	t.Parallel()
	adapter := newFakeErrAdapter("kimi-anthropic", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus(
				"kimi-anthropic", http.StatusForbidden,
				"billing-cycle quota exhausted", nil, nil,
			)
		},
		func(llm.Request) (llm.Response, error) {
			return agenttest.ToolCallResponse(communicateCall("after_failure", "recovered")), nil
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(
		client,
		namedInstanceProfile("kimi-anthropic", "kimi-for-coding", "k3"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{LLMRetryPolicy: &policy},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	sess.getOrCreateGoalStore().Set("recover from provider failure", sess.sclock().Now())

	collect := drainEvents(sess)

	_, processErr := sess.ProcessInput(context.Background(), "trigger quota failure", nil)
	if processErr == nil || !strings.Contains(processErr.Error(), "billing-cycle quota exhausted") {
		t.Fatalf("ProcessInput error = %v, want quota detail", processErr)
	}
	if _, ok := errors.AsType[llm.Error](processErr); !ok {
		t.Fatalf("ProcessInput error does not unwrap to llm.Error: %v", processErr)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider requests after failure = %d, want 1", got)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after provider failure = %q, want %q", got, SessionIdle)
	}
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusBlocked {
		t.Fatalf("goal after provider failure = %+v, want blocked", snap)
	}

	out, secondErr := sess.ProcessInput(context.Background(), "try again", nil)
	if secondErr != nil || out != "recovered" {
		t.Fatalf("second ProcessInput = (%q, %v), want (%q, nil)", out, secondErr, "recovered")
	}
	sess.Close()
	evs := collect()

	var errorEvents, turnEndedEvents, goalEndedEvents int
	var blockedGoalEnded int
	for _, ev := range evs {
		switch ev.Kind {
		case events.EventError:
			errorEvents++
		case events.EventTurnEnded:
			turnEndedEvents++
		case events.EventGoalEnded:
			goalEndedEvents++
			if data, ok := ev.Data.(events.GoalEndedData); ok && data.Status == string(goal.StatusBlocked) {
				blockedGoalEnded++
			}
		}
	}
	if errorEvents == 0 {
		t.Fatal("events contain no error event")
	}
	if turnEndedEvents == 0 {
		t.Fatal("events contain no turn-ended event")
	}
	if goalEndedEvents != 1 || blockedGoalEnded != 1 {
		t.Fatalf("provider failure emitted goal-ended events = %d (blocked = %d), want exactly one blocked report", goalEndedEvents, blockedGoalEnded)
	}
}

// kata 3xbh: agent quiescence — the agent calls communicate and finishes
// its turn — must still return (output, nil). This is the today-success
// case; do not break it.
func TestSession_AgentQuiescenceReturnsNilError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	comm := communicateCall("c1", "done")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(comm)
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	drainEvents(sess)

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: got error %v (output %q), want nil error", err, out)
	}
	if strings.TrimSpace(out) != "done" {
		t.Fatalf("ProcessInput output: got %q want %q", out, "done")
	}
}

func TestSession_ProviderErrorDoesNotRecordAssistantTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name: "openai",
		streamErr: llm.NewStreamError("openai",
			`openai: model "gpt-5.4" failed on both endpoints — `+
				`/v1/responses: empty stream (model not supported); `+
				`/v1/chat/completions: openai error (status=403)`, nil),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.4")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)

	ctx := tripwireCtx(t)
	_, err = sess.ProcessInput(ctx, "hi", nil)
	if err == nil {
		t.Fatal("ProcessInput: got nil error, want provider error")
	}
	tpath := sess.TranscriptPath()
	sess.Close()
	if tpath == "" {
		t.Fatal("TranscriptPath is empty; session lacks state dir")
	}

	data, rerr := transcriptview.ReadTranscriptFull(context.Background(), tpath, "")
	if rerr != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", rerr)
	}
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			t.Fatalf("terminal provider failure recorded assistant turn: %+v", entry.Turn)
		}
	}
}

func TestSession_SingleAttemptMetadataRecorded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	comm := communicateCall("c1", "ok")
	client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		resp := agenttest.ToolCallResponse(comm)
		resp.ID = "resp_1"
		resp.Provider = "openai"
		resp.Model = req.Model
		resp.Raw = map[string]any{"endpoint_url": "https://api.openai.com/v1/responses"}
		return resp
	}))
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	tpath := sess.TranscriptPath()
	sess.Close()
	if tpath == "" {
		t.Fatal("TranscriptPath is empty")
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	if len(data.Entries) == 0 {
		t.Fatalf("no transcript entries")
	}
	var assistant schema.Turn
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			assistant = entry.Turn
		}
	}
	if assistant.Kind == "" {
		t.Fatalf("no assistant transcript entry")
	}
	if assistant.ResponseID != "resp_1" {
		t.Fatalf("ResponseID = %q", assistant.ResponseID)
	}
	if assistant.ResponseProvider != "openai" ||
		assistant.ResponseModel != "gpt-5.2" ||
		assistant.ResponseRequestModel != "gpt-5.2" ||
		assistant.ResponseEndpoint != "https://api.openai.com/v1/responses" {
		t.Fatalf("assistant response metadata = %+v", assistant)
	}
	if !strings.HasPrefix(assistant.AttemptGroupID, "ag_") {
		t.Fatalf("AttemptGroupID = %q", assistant.AttemptGroupID)
	}
	if err := identifier.ValidateAgentCallID(assistant.AttemptGroupID); err != nil {
		t.Fatalf("AttemptGroupID %q: %v", assistant.AttemptGroupID, err)
	}
	if assistant.ResponseContextMarker != "" ||
		assistant.ResponseRequestFingerprint != "" ||
		assistant.ResponseStorageScopeFingerprint != "" {
		t.Fatalf("anchor eligibility metadata should stay empty in Phase 1A: %+v", assistant)
	}
	// An override serves this session, so no API attempt is begun and the
	// turn records no wire protocol.
	if assistant.ResponseProtocol != "" {
		t.Fatalf("ResponseProtocol = %q, want empty for an override-served turn", assistant.ResponseProtocol)
	}
}

func TestSession_SanitizesCustomAdapterEndpointMetadata(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		endpoint string
		want     string
	}{
		{
			name:     "credential components",
			endpoint: "https://endpoint-user:endpoint-password@provider.test/v1/responses?credential=endpoint-query#endpoint-fragment",
			want:     "https://provider.test/v1/responses",
		},
		{
			name:     "invalid endpoint",
			endpoint: "://not-a-valid-endpoint?credential=endpoint-query",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			client := llm.NewClient()
			client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
				resp := agenttest.ToolCallResponse(communicateCall("c1", "ok"))
				resp.Raw = map[string]any{"endpoint_url": tt.endpoint}
				return resp
			}))
			sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			go func() {
				for range sess.Events() {
				}
			}()
			if _, err := sess.ProcessInput(context.Background(), "hi", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			transcriptPath := sess.TranscriptPath()
			sess.Close()

			data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath, "")
			if err != nil {
				t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
			}
			var assistant schema.Turn
			for _, entry := range data.Entries {
				if entry.Turn.Kind == schema.TurnAssistant {
					assistant = entry.Turn
				}
			}
			if got := assistant.ResponseEndpoint; got != tt.want {
				t.Fatalf("ResponseEndpoint = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSingleAttemptRequestMetadataCreatesSemanticGroup(t *testing.T) {
	t.Parallel()
	req, attempt := singleAttemptRequestMetadata(llm.Request{
		Model:       "gpt-5.2",
		Provider:    "openai",
		HistoryMode: llm.HistoryModeResponsesDelta,
		Continuation: &llm.ContinuationMetadata{
			PreviousResponseIDHash: "cont-handle-v1:response_id:abc",
		},
	})

	if !strings.HasPrefix(attempt.AttemptGroupID, "ag_") {
		t.Fatalf("AttemptGroupID = %q", attempt.AttemptGroupID)
	}
	if req.Continuation == nil || req.Continuation.PreviousResponseIDHash != "cont-handle-v1:response_id:abc" {
		t.Fatalf("request continuation = %+v", req.Continuation)
	}
	if attempt.PreviousResponseIDHash != "cont-handle-v1:response_id:abc" {
		t.Fatalf("PreviousResponseIDHash = %q", attempt.PreviousResponseIDHash)
	}
}

func TestSingleAttemptRequestMetadataDefaultsToFullHistory(t *testing.T) {
	t.Parallel()
	req, attempt := singleAttemptRequestMetadata(llm.Request{Model: "gpt-5.2", Provider: "openai"})
	if req.HistoryMode != llm.HistoryModeFullHistory || attempt.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("history mode = request %q, attempt %q, want full history", req.HistoryMode, attempt.HistoryMode)
	}
	if attempt.AttemptGroupID == "" || attempt.RequestModel != "gpt-5.2" {
		t.Fatalf("attempt = %+v, want a group id and the request model", attempt)
	}
}

func TestResponseHasServerWebSearch(t *testing.T) {
	t.Parallel()
	if replay.ResponseHasServerWebSearch([]llm.ContentPart{{Kind: llm.ContentText, Text: "answer"}}) {
		t.Fatal("a text-only response was read as a web search")
	}
	if !replay.ResponseHasServerWebSearch([]llm.ContentPart{{Kind: llm.ContentText}, {Kind: llm.ContentWebSearch}}) {
		t.Fatal("a response with a web-search part was not detected")
	}
}

// A profile whose row does not serve provider-native web search never enables
// it; one that does enables it for a session with no sandbox.
func TestProviderWebSearchEnabledFollowsTheProfileCapability(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.providerWebSearchEnabled(withWebSearch(NewOpenAIProfile("gpt-5.2"), false)) {
		t.Fatal("web search was enabled for a profile that does not serve it")
	}
	if !s.providerWebSearchEnabled(withWebSearch(NewOpenAIProfile("gpt-5.2"), true)) {
		t.Fatal("web search was disabled for a profile that serves it")
	}
}

// kata ts0x: when the agent loop terminates a turn because of a provider
// failure (HTTP error from an adapter), the EventError it emits must carry a
// structured Cause field. Downstream consumers (toil, hub, debug-run) today
// substring-match the error message; a typed Cause lets them dispatch
// reliably on provider/model/status.
func TestProviderErrorEmitsStructuredCause(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected provider error from ProcessInput")
	}
	sess.Close()
	evs := collect()

	var found *events.SessionEvent
	for i, ev := range evs {
		if ev.Kind == events.EventError {
			found = &evs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no EventError emitted for provider failure")
	}
	d, ok := found.Data.(events.ErrorData)
	if !ok {
		t.Fatalf("EventError data: got %T, want ErrorData", found.Data)
	}
	if d.Cause == nil {
		t.Fatal("ErrorData.Cause is nil; expected structured provider cause")
	}
	if got, want := d.Cause.Kind, "provider"; got != want {
		t.Errorf("Cause.Kind: got %q want %q", got, want)
	}
	if got, want := d.Cause.Provider, "openai"; got != want {
		t.Errorf("Cause.Provider: got %q want %q", got, want)
	}
	if got, want := d.Cause.Model, "gpt-5.2"; got != want {
		t.Errorf("Cause.Model: got %q want %q", got, want)
	}
	if got, want := d.Cause.Status, 403; got != want {
		t.Errorf("Cause.Status: got %d want %d", got, want)
	}
}

func TestProviderErrorTranscriptRemainsSemanticOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected provider error from ProcessInput")
	}
	tpath := sess.TranscriptPath()
	sess.Close()
	if tpath == "" {
		t.Fatal("TranscriptPath is empty; session lacks state dir")
	}

	data, rerr := transcriptview.ReadTranscriptFull(context.Background(), tpath, "")
	if rerr != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", rerr)
	}
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			t.Fatalf("provider error recorded assistant turn: %+v", entry.Turn)
		}
	}
}

// kata ts0x: non-provider errors (anything that does not unwrap to llm.Error
// with a non-empty Provider) must leave ErrorData.Cause nil. Back-compat: a
// nil Cause is the explicit signal that the failure source is unknown.
func TestNonProviderErrorOmitsCause(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name:      "openai",
		streamErr: errors.New("opaque non-llm failure"),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.getOrCreateGoalStore().Set("preserve generic failure behavior", sess.sclock().Now())

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected non-nil error from ProcessInput")
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after non-provider failure = %q, want %q", got, SessionIdle)
	}
	if snap, ok := sess.getOrCreateGoalStore().Snapshot(); !ok || snap.Status != goal.StatusBlocked {
		t.Fatalf("goal after non-provider failure = %+v, want blocked", snap)
	}
	sess.Close()
	evs := collect()

	var found *events.SessionEvent
	for i, ev := range evs {
		if ev.Kind == events.EventError {
			found = &evs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no EventError emitted for non-provider failure")
	}
	d, ok := found.Data.(events.ErrorData)
	if !ok {
		t.Fatalf("EventError data: got %T, want ErrorData", found.Data)
	}
	if d.Cause != nil {
		t.Fatalf("ErrorData.Cause: got %+v, want nil for non-provider error", d.Cause)
	}
}
