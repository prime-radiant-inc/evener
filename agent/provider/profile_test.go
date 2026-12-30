package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// fixtureRegistry is the hermetic registry the profile tests resolve on: the
// embedded catalog and overlay with a handful of instances and no user layer,
// cache, or environment.
func fixtureRegistry(t *testing.T) *registry.Registry {
	return fixtureRegistryWith(t, nil)
}

// fixtureRegistryWith is fixtureRegistry with extra instances merged over the
// fixture set, for tests that need synthetic rows.
func fixtureRegistryWith(t *testing.T, extra map[string]registry.Provider) *registry.Registry {
	t.Helper()
	instances := map[string]registry.Provider{
		"anthropic":  {APIKey: "k"},
		"google":     {APIKey: "k"},
		"openrouter": {APIKey: "k"},
		// ollama is the instance with no curated cheap_model, so the
		// cheap-model fallthrough has something to fall through on.
		"ollama":   {},
		"work":     {Base: "openai", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric, APIKey: "k", Transport: registry.Transport{BaseURL: "https://gw.example.com/v1"}, DefaultModel: "glm-5", CheapModel: "glm-5-flash"},
		"orclaude": {Base: "openrouter", Protocol: registry.ProtocolAnthropic, APIKey: "k", Models: map[string]registry.Model{"minimax/*": {Surface: registry.SurfaceAnthropic}}},
	}
	maps.Copy(instances, extra)
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(), registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(instances),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return r
}

// gatewayProvider is a chat-completions gateway instance carrying the given
// per-model rows, the providers.toml [providers.gw.models.x] table as the
// registry sees it. Pass it to fixtureRegistryWith under the name "gw".
func gatewayProvider(models map[string]registry.Model) registry.Provider {
	return registry.Provider{
		Base: "openai", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric, APIKey: "k",
		Transport: registry.Transport{BaseURL: "https://gw.example.com/v1"},
		Models:    models,
	}
}

func mustResolve(t *testing.T, r *registry.Registry, ref string) *Profile {
	t.Helper()
	p, err := Resolve(r, ref)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", ref, err)
	}
	return p
}

// assertTaskListEffortEnum requires the task_list tool to be advertised and
// its effort enum to match levels. Its absence is a failure in its own right:
// the workflow surface losing the tool would otherwise slip past a comparison
// that only runs when the tool is there.
func assertTaskListEffortEnum(t *testing.T, p *Profile, levels []string) {
	t.Helper()
	got := findToolDef(p, "task_list")
	if got == nil {
		t.Fatalf("%s/%s advertises no task_list tool", p.ID(), p.Model())
	}
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(tool.DefTaskList(levels))
	if !bytes.Equal(gb, wb) {
		t.Fatalf("task_list effort enum does not match the ladder %v\n got=%s\nwant=%s", levels, gb, wb)
	}
}

func findToolDef(p *Profile, name string) *llm.ToolDefinition {
	for _, td := range p.ToolDefinitions() {
		if td.Name == name {
			d := td
			return &d
		}
	}
	return nil
}

// TestResolveProfileSurfaceConventions pins the surface-keyed conventions
// (spec §7.5): the doc files, the renamed tools, and that no surface
// advertises a client-side web_search function tool.
func TestResolveProfileSurfaceConventions(t *testing.T) {
	r := fixtureRegistry(t)
	cases := []struct {
		ref, surface, protocol string
		docs                   []string
		shellTool              string
	}{
		{"openai/gpt-5.5", registry.SurfaceOpenAI, registry.ProtocolOpenAIResponses, []string{"AGENTS.md", ".codex/instructions.md"}, "exec_command"},
		{"anthropic/claude-opus-5", registry.SurfaceAnthropic, registry.ProtocolAnthropic, []string{"CLAUDE.md", "AGENTS.md"}, ""},
		{"google/gemini-3-pro", registry.SurfaceGoogle, registry.ProtocolGoogle, []string{"GEMINI.md", "AGENTS.md"}, "run_shell_command"},
		{"work/glm-5", registry.SurfaceGeneric, registry.ProtocolOpenAIChat, []string{"AGENTS.md"}, ""},
		{"orclaude/minimax/minimax-m3", registry.SurfaceAnthropic, registry.ProtocolAnthropic, []string{"CLAUDE.md", "AGENTS.md"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.ref, func(t *testing.T) {
			p := mustResolve(t, r, tc.ref)
			if p.Surface() != tc.surface || p.Protocol() != tc.protocol {
				t.Fatalf("surface/protocol: %s %s", p.Surface(), p.Protocol())
			}
			if strings.Join(p.ProjectDocFiles(), ",") != strings.Join(tc.docs, ",") {
				t.Fatalf("docs: %v", p.ProjectDocFiles())
			}
			if got := p.ToolNameMap()["shell"]; got != tc.shellTool {
				t.Fatalf("shell tool name: %q", got)
			}
			if findToolDef(p, "web_search") != nil {
				t.Fatalf("web_search function tool unexpectedly advertised for %s", tc.ref)
			}
			wantApplyPatch := tc.surface == registry.SurfaceOpenAI
			if got := findToolDef(p, "apply_patch") != nil; got != wantApplyPatch {
				t.Fatalf("apply_patch advertised = %v, want %v for surface %q", got, wantApplyPatch, tc.surface)
			}
			if got := findToolDef(p, "edit_file") != nil; got == wantApplyPatch {
				t.Fatalf("edit_file advertised = %v, want %v for surface %q", got, !wantApplyPatch, tc.surface)
			}
		})
	}
}

// TestProfileFactsComeFromCaps pins §7.5: every model fact the agent reads is
// the registry's merged Caps record, and an unknown model reports no window
// with the §7.3 warning rather than a made-up default.
func TestProfileFactsComeFromCaps(t *testing.T) {
	p := mustResolve(t, fixtureRegistry(t), "anthropic/claude-opus-5")
	res := p.Resolved()
	if res.Caps.ContextWindow == nil || p.ContextWindowSize() != *res.Caps.ContextWindow {
		t.Fatalf("context window: %d vs %+v", p.ContextWindowSize(), res.Caps.ContextWindow)
	}
	if res.Caps.MaxOutputTokens == nil || p.MaxOutputTokens() != *res.Caps.MaxOutputTokens {
		t.Fatalf("max output: %d", p.MaxOutputTokens())
	}
	if !p.SupportsReasoning() || strings.Join(p.ReasoningEffortLevels(), ",") != strings.Join(res.Caps.EffortValues, ",") {
		t.Fatalf("effort ladder: %v", p.ReasoningEffortLevels())
	}
	if p.Cost() == nil || p.KnowledgeCutoff() == "" || len(p.InputModalities()) == 0 {
		t.Fatalf("cost/cutoff/modalities: %v %q %v", p.Cost(), p.KnowledgeCutoff(), p.InputModalities())
	}
	if p.CheapModel() == "" || p.CheapModel() == p.Model() {
		t.Fatalf("anthropic carries a curated cheap_model: %q", p.CheapModel())
	}
	unknown := mustResolve(t, fixtureRegistry(t), "anthropic/claude-new-thing")
	if unknown.ContextWindowSize() != 0 || len(unknown.Warnings()) == 0 {
		t.Fatalf("an unknown model has no window and a warning (spec §7.3): %d %v", unknown.ContextWindowSize(), unknown.Warnings())
	}
	if !unknown.SupportsReasoning() {
		t.Fatal("unknown reasoning is not disabled reasoning")
	}
	if levels := unknown.ReasoningEffortLevels(); len(levels) != 0 {
		t.Fatalf("an uncatalogued model advertises no effort ladder, got %v", levels)
	}
}

// TestProfileReasoningDisabledClearsTheLadder pins §7.4: an explicit
// reasoning = false row sends no reasoning control at all.
func TestProfileReasoningDisabledClearsTheLadder(t *testing.T) {
	p := mustResolve(t, fixtureRegistry(t), "work/glm-5")
	res := p.Resolved()
	res.Caps.Reasoning = new(false)
	res.Caps.EffortValues = []string{"low", "high"}
	q := p.WithResolved(res)
	if q.SupportsReasoning() || len(q.ReasoningEffortLevels()) != 0 {
		t.Fatalf("reasoning = false: %v %v", q.SupportsReasoning(), q.ReasoningEffortLevels())
	}
	assertTaskListEffortEnum(t, q, nil)
}

// TestProfileProviderOptionsByProtocol pins the protocol-keyed extras: the
// agent adds only what is not a capability the registry already carries.
func TestProfileProviderOptionsByProtocol(t *testing.T) {
	r := fixtureRegistry(t)
	openai := mustResolve(t, r, "openai/gpt-5.5")
	if opts, _ := openai.ProviderOptions()[registry.ProtocolOpenAIResponses].(map[string]any); opts["parallel_tool_calls"] != true {
		t.Fatalf("responses extras: %+v", openai.ProviderOptions())
	}
	google := mustResolve(t, r, "google/gemini-3-pro")
	if opts, _ := google.ProviderOptions()[registry.ProtocolGoogle].(map[string]any); opts["safety_settings"] == nil {
		t.Fatalf("google extras: %+v", google.ProviderOptions())
	}
	anthropic := mustResolve(t, r, "anthropic/claude-opus-5")
	if anthropic.ProviderOptions() != nil {
		t.Fatalf("anthropic sends no extras; caps carry max_tokens and betas: %+v", anthropic.ProviderOptions())
	}
}

// TestWithModelAndCrossProviderRef pins the model-switch contract: a
// namespaced id the instance serves stays on it, a re-resolve refreshes every
// cap, and the session resolver still owns real cross-instance switches.
func TestWithModelAndCrossProviderRef(t *testing.T) {
	r := fixtureRegistry(t)
	or := mustResolve(t, r, "openrouter/openai/gpt-5.5")
	if or.CrossProviderRef("anthropic/claude-opus-5") {
		t.Fatal("a namespaced id the instance serves stays on the instance")
	}
	if !or.CrossProviderRef("anthropic/model-nobody-has") {
		t.Fatal("an id the instance does not serve, under another instance's name, is cross-instance")
	}
	if or.CrossProviderRef("openrouter/anthropic/claude-opus-5") {
		t.Fatal("a redundant self-prefix is not cross-instance")
	}
	switched := or.WithModel("openrouter/anthropic/claude-opus-5")
	if switched.ID() != "openrouter" || switched.Model() != "anthropic/claude-opus-5" || switched.Surface() != registry.SurfaceAnthropic {
		t.Fatalf("self-prefix strip + re-resolve: %s/%s %s", switched.ID(), switched.Model(), switched.Surface())
	}
	ant := WithCheapModel(mustResolve(t, r, "anthropic/claude-opus-5"), "claude-haiku-4-5")
	next := ant.WithModel("claude-sonnet-4-5[1m]")
	if next.ContextWindowSize() != 1000000 || next.CheapModel() != "claude-haiku-4-5" || next.ID() != "anthropic" {
		t.Fatalf("WithModel re-resolves caps and keeps routing: %d %q %s", next.ContextWindowSize(), next.CheapModel(), next.ID())
	}
	kept := ant.WithModel("google/gemini-3-pro")
	if kept.ID() != "anthropic" || kept.Model() != "google/gemini-3-pro" {
		t.Fatalf("a cross-instance ref is the session resolver's job; WithModel keeps it verbatim: %s/%s", kept.ID(), kept.Model())
	}
	if same := ant.WithModel("  "); same.Model() != ant.Model() {
		t.Fatalf("an empty model keeps the active one: %q", same.Model())
	}
	// A window recorded for one model does not follow the session to the next
	// one: the new model's row does.
	pinned := withContextWindow(mustResolve(t, r, "anthropic/claude-opus-5"), 4096)
	switchedAway := pinned.WithModel("claude-sonnet-4-5")
	if switchedAway.ContextWindowSize() != mustResolve(t, r, "anthropic/claude-sonnet-4-5").ContextWindowSize() {
		t.Fatalf("WithModel carried the recorded window: %d", switchedAway.ContextWindowSize())
	}
}

// TestWithModelCarriesCommunicateOverrides pins that the re-resolve keeps the
// app layer's communicate schema: a model switch must not revert it.
func TestWithModelCarriesCommunicateOverrides(t *testing.T) {
	r := fixtureRegistry(t)
	base := WithAllowedDecisions(mustResolve(t, r, "anthropic/claude-opus-5"), []string{"ship", "hold"})
	want := findToolDef(base, "communicate")
	got := findToolDef(base.WithModel("claude-sonnet-4-5"), "communicate")
	gb, _ := json.Marshal(got)
	wb, _ := json.Marshal(want)
	if !bytes.Equal(gb, wb) {
		t.Fatalf("communicate schema lost across WithModel\n got=%s\nwant=%s", gb, wb)
	}
}

// An id the instance cannot resolve at all (the Codex allowlist) is kept
// verbatim on the instance, so the allowlist's membership check reports it.
func TestWithModelKeepsAnIDOffTheCodexAllowlistVerbatim(t *testing.T) {
	codex := mustResolve(t, fixtureRegistry(t), "openai-codex/gpt-5.6")
	off := codex.WithModel("not-on-the-allowlist")
	if off.ID() != "openai-codex" || off.Model() != "not-on-the-allowlist" {
		t.Fatalf("an id off the allowlist = %s/%s, want openai-codex/not-on-the-allowlist", off.ID(), off.Model())
	}
}

// TestWithResolvedReplacesFacts pins the live-listing seam: the profile is
// rebuilt from the fresh record, per-session overrides survive it.
func TestWithResolvedReplacesFacts(t *testing.T) {
	p := mustResolve(t, fixtureRegistry(t), "work/glm-5")
	baseWindow, baseEfforts := p.ContextWindowSize(), p.ReasoningEffortLevels()
	res := p.Resolved()
	res.Caps.ContextWindow = new(272000)
	res.Caps.EffortValues = []string{"low", "high"}
	q := p.WithResolved(res)
	if q == p || q.ContextWindowSize() != 272000 || strings.Join(q.ReasoningEffortLevels(), ",") != "low,high" || p.ContextWindowSize() == 272000 {
		t.Fatalf("WithResolved clones with the new record: %d %v", q.ContextWindowSize(), q.ReasoningEffortLevels())
	}
	assertTaskListEffortEnum(t, q, []string{"low", "high"})
	if p.ContextWindowSize() != baseWindow || !slices.Equal(p.ReasoningEffortLevels(), baseEfforts) {
		t.Fatalf("WithResolved changed its base profile: %d %v, want %d %v", p.ContextWindowSize(), p.ReasoningEffortLevels(), baseWindow, baseEfforts)
	}
	assertTaskListEffortEnum(t, p, baseEfforts)
	cheap := WithCheapModel(p, "gw/tiny")
	kept := cheap.WithResolved(res)
	if kept.ContextWindowSize() != 272000 || kept.CheapModelRefString() != "gw/tiny" {
		t.Fatalf("routing survives WithResolved: %d %q", kept.ContextWindowSize(), kept.CheapModelRefString())
	}
	decided := WithAllowedDecisions(p, []string{"ship", "hold"}).WithResolved(res)
	if _, bound := communicateOutputProperties(t, decided)["decision"]; !bound || !decided.HasCommunicateOutputOverride() {
		t.Fatal("WithResolved dropped the bound communicate decisions")
	}
	if (*Profile)(nil).WithResolved(res) != nil {
		t.Fatal("nil profile stays nil")
	}
}

// TestNewOpenAIProfileUsesTheEmbeddedRegistry pins the bare-client fixture:
// no registry, no credentials, one process-wide resolver.
func TestNewOpenAIProfileUsesTheEmbeddedRegistry(t *testing.T) {
	p := NewOpenAIProfile("gpt-5.5")
	if p.ID() != "openai" || p.Model() != "gpt-5.5" || p.Surface() != registry.SurfaceOpenAI || p.ContextWindowSize() == 0 {
		t.Fatalf("%s/%s %s %d", p.ID(), p.Model(), p.Surface(), p.ContextWindowSize())
	}
	first, second := EmbeddedRegistry(), EmbeddedRegistry()
	if first != second {
		t.Fatal("one embedded registry per process")
	}
	if q := FromResolved(p.Resolved(), nil); q.ID() != "openai" || q.WithModel("gpt-5.4").Model() != "gpt-5.4" {
		t.Fatalf("a nil registry falls back to the embedded one: %s/%s", q.ID(), q.Model())
	}
}

func TestJobControlCapabilityIncludesDelegateAndSend(t *testing.T) {
	defs := toolDefinitionsForCapabilities([]toolCapability{capabilityJobControl}, nil)
	have := map[string]bool{}
	for _, d := range defs {
		have[d.Name] = true
	}
	for _, name := range []string{"delegate", "job_watch", "delegate_send", "job_status", "job_list", "job_stop"} {
		if !have[name] {
			t.Errorf("capabilityJobControl missing %q", name)
		}
	}
}

func TestStandardProfilesAdvertiseJobControlWithoutLegacyAgentControl(t *testing.T) {
	profiles := map[string][]toolCapability{
		"openai":    openAICodexCapabilities,
		"anthropic": anthropicStyleCapabilities,
		"gemini":    geminiStyleCapabilities,
	}

	for profile, capabilities := range profiles {
		t.Run(profile, func(t *testing.T) {
			defs := toolDefinitionsForCapabilities(capabilities, nil)
			have := map[string]bool{}
			for _, d := range defs {
				have[d.Name] = true
			}

			for _, name := range []string{"delegate", "job_watch", "delegate_send", "job_status", "job_list", "job_stop"} {
				if !have[name] {
					t.Errorf("profile missing job-control tool %q", name)
				}
			}
			for _, legacy := range []string{"agent_control", "agent_list"} {
				if have[legacy] {
					t.Errorf("profile must NOT advertise legacy tool %q", legacy)
				}
			}
		})
	}
}

// TestContextWindowSource pins where the window a profile budgets against came
// from, as one value of the documented set, one exact value per case.
func TestContextWindowSource(t *testing.T) {
	size := 12345
	r := fixtureRegistryWith(t, map[string]registry.Provider{
		"pinned": {Base: "ollama", Models: map[string]registry.Model{"pinned-model": {Caps: registry.Caps{ContextWindow: &size}}}},
	})
	for _, tc := range []struct{ ref, want string }{
		{"ollama/qwen3:8b", "assumed"},
		{"pinned/pinned-model", "config"},
		{"anthropic/claude-opus-5", "snapshot"},
		// A cross-provider alias reports the source of its target's figure.
		{"anthropic/claude-mythos-5", "snapshot"},
	} {
		if got := mustResolve(t, r, tc.ref).ContextWindowSource(); got != tc.want {
			t.Errorf("%s: source = %q, want %q", tc.ref, got, tc.want)
		}
	}
	r.ApplyLive("ollama", []registry.Model{{ID: "qwen3:8b", Caps: registry.Caps{ContextWindow: new(8192)}}})
	if got := mustResolve(t, r, "ollama/qwen3:8b").ContextWindowSource(); got != "live" {
		t.Errorf("a window the live listing reported: source = %q, want live", got)
	}
}

// A window from the refreshed models.dev cache is catalog data like the
// embedded snapshot's.
func TestContextWindowSourceOfRefreshedCatalog(t *testing.T) {
	data, err := os.ReadFile("../../llm/registry/testdata/models.dev.sample.json")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "catalog")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := fmt.Sprintf("{\"fetched_at\":%q,\"etag\":\"fixture\",\"source\":\"test\"}\n", time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, "models.dev.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models.dev.meta.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithNoUserLayer(), registry.WithStateRoot(root),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{"anthropic": {APIKey: "k"}}),
	)
	if err != nil {
		t.Fatal(err)
	}
	p := mustResolve(t, r, "anthropic/claude-opus-5")
	if got := p.Resolved().Provenance["ContextWindow"]; !strings.HasPrefix(got, registry.LayerCache) {
		t.Fatalf("fixture must resolve its window from the cache layer, got %q", got)
	}
	if got := p.ContextWindowSource(); got != "snapshot" {
		t.Fatalf("source = %q, want snapshot", got)
	}
}

func TestProfileCompactionThreshold(t *testing.T) {
	if got := (*Profile)(nil).CompactionThreshold(); got != 0 {
		t.Fatalf("nil profile CompactionThreshold() = %d, want 0", got)
	}

	base := mustResolve(t, fixtureRegistry(t), "work/glm-5")
	if got := base.CompactionThreshold(); got != 0 {
		t.Fatalf("unset CompactionThreshold() = %d, want 0", got)
	}

	withCaps := func(cw, maxIn, ct *int) *Profile {
		res := base.Resolved()
		res.Caps.ContextWindow = cw
		res.Caps.MaxInputTokens = maxIn
		res.Caps.CompactionThreshold = ct
		return base.WithResolved(res)
	}

	valid := withCaps(new(1_000_000), nil, new(250_000))
	if got := valid.CompactionThreshold(); got != 250_000 {
		t.Fatalf("valid CompactionThreshold() = %d, want 250000", got)
	}

	inherited := valid.withModelID("other-model")
	if got := inherited.CompactionThreshold(); got != 0 {
		t.Fatalf("inherited rowFacts CompactionThreshold() = %d, want 0", got)
	}

	nonPositive := withCaps(new(1_000_000), nil, new(0))
	if got := nonPositive.CompactionThreshold(); got != 0 {
		t.Fatalf("zero CompactionThreshold() = %d, want 0", got)
	}

	atWindow := withCaps(new(250_000), nil, new(250_000))
	if got := atWindow.CompactionThreshold(); got != 0 {
		t.Fatalf("CompactionThreshold() at ContextWindow = %d, want 0", got)
	}

	aboveMaxInput := withCaps(new(1_000_000), new(200_000), new(250_000))
	if got := aboveMaxInput.CompactionThreshold(); got != 0 {
		t.Fatalf("CompactionThreshold() above MaxInputTokens ceiling = %d, want 0", got)
	}

	unknownWindow := withCaps(nil, nil, new(250_000))
	if got := unknownWindow.CompactionThreshold(); got != 250_000 {
		t.Fatalf("unknown window CompactionThreshold() = %d, want 250000", got)
	}
}

// instanceRegistry is fixtureRegistry plus the instance shapes the identity,
// model-switch, and tool-list tests resolve on: curated names, renamed
// instances backed by a base provider, and OpenRouter reached over the
// Anthropic protocol (spec §14.1), where every model it serves is an
// Anthropic-surface model.
func instanceRegistry(t *testing.T) *registry.Registry {
	return fixtureRegistryWith(t, map[string]registry.Provider{
		"minimax":         {APIKey: "k"},
		"kimi-for-coding": {APIKey: "k"},
		"moonshotai":      {APIKey: "k"},
		"kimi":            {Base: "moonshotai", APIKey: "k"},
		"glm":             {Base: "zai", APIKey: "k"},
		"orclaude":        {Base: "openrouter", Protocol: registry.ProtocolAnthropic, Surface: registry.SurfaceAnthropic, APIKey: "k"},
		"work-kimi":       {Base: "moonshotai", APIKey: "k"},
		"work-google":     {Base: "google", APIKey: "k"},
		"work-anthropic":  {Base: "anthropic", APIKey: "k"},
		"work-claude":     {Base: "anthropic", APIKey: "k"},
		"work-router":     {Base: "openrouter", APIKey: "k"},
		"plaingw": {
			Base: "openai-compatible", APIKey: "k",
			Transport: registry.Transport{BaseURL: "https://plaingw.example.com/v1"},
		},
	})
}

// instanceOf is the instance half of a "instance/model" reference.
func instanceOf(ref string) string {
	instance, _, _ := strings.Cut(ref, "/")
	return instance
}

func toolNames(p *Profile) []string {
	names := make([]string, 0, len(p.ToolDefinitions()))
	for _, td := range p.ToolDefinitions() {
		names = append(names, td.Name)
	}
	return names
}

// TestProfileToolListsPerSurface pins the exact, ordered canonical tool list
// each surface advertises. Provider-specific renaming (shell to exec_command,
// grep to grep_files) happens at the agent wire edge, so these are the
// canonical names.
func TestProfileToolListsPerSurface(t *testing.T) {
	r := instanceRegistry(t)
	anthropicStyle := []string{
		"read_file", "write_file", "edit_file", "shell", "grep", "glob",
		"job_status", "job_list", "job_stop", "delegate", "job_watch", "delegate_send",
		"task_list", "web_fetch", "communicate", "use_skill",
	}
	for _, tc := range []struct {
		ref  string
		want []string
	}{
		{"openai/gpt-5.2", []string{
			"read_file", "apply_patch", "write_file", "shell", "grep", "glob",
			"job_status", "job_list", "job_stop", "delegate", "job_watch", "delegate_send",
			"task_list", "web_fetch", "communicate", "use_skill",
		}},
		{"anthropic/claude-test", anthropicStyle},
		// MiniMax speaks the Anthropic protocol, so it carries the Anthropic
		// toolset: edit_file and use_skill, no apply_patch.
		{"minimax/MiniMax-M2.7", anthropicStyle},
		{"google/gemini-test", []string{
			"read_file", "write_file", "edit_file", "shell", "grep", "glob", "list_dir",
			"job_status", "job_list", "job_stop", "delegate", "job_watch", "delegate_send",
			"task_list", "web_fetch", "communicate", "use_skill",
		}},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			if got := toolNames(mustResolve(t, r, tc.ref)); !slices.Equal(got, tc.want) {
				t.Fatalf("tool list mismatch:\n got: %v\nwant: %v", got, tc.want)
			}
		})
	}
}

// Every instance shape, not only the three first-party surfaces, advertises
// use_skill.
func TestProfileAdvertisesUseSkillOnEveryInstanceShape(t *testing.T) {
	r := instanceRegistry(t)
	for _, ref := range []string{
		"openai/gpt-5.2", "anthropic/claude-test", "google/gemini-test", "minimax/MiniMax-M2.7",
		"orclaude/anthropic/claude-test", "openrouter/openai/gpt-test",
		"kimi/kimi-test", "glm/glm-test", "ollama/llama3",
	} {
		t.Run(ref, func(t *testing.T) {
			if findToolDef(mustResolve(t, r, ref), "use_skill") == nil {
				t.Fatalf("%s does not advertise use_skill", ref)
			}
		})
	}
}

// TestProfileRegistryKeys pins the surface/protocol/provider-id/instance
// quadruple each fixture resolves to (spec §7.5).
func TestProfileRegistryKeys(t *testing.T) {
	r := instanceRegistry(t)
	for _, tc := range []struct {
		name, ref                           string
		surface, protocol, providerID, inst string
	}{
		{"openai", "openai/gpt-5.2", registry.SurfaceOpenAI, registry.ProtocolOpenAIResponses, "openai", "openai"},
		{"anthropic", "anthropic/claude-test", registry.SurfaceAnthropic, registry.ProtocolAnthropic, "anthropic", "anthropic"},
		{"gemini", "google/gemini-test", registry.SurfaceGoogle, registry.ProtocolGoogle, "google", "google"},
		{"minimax", "minimax/MiniMax-M2.7", registry.SurfaceAnthropic, registry.ProtocolAnthropic, "minimax", "minimax"},
		{"openrouter over anthropic", "orclaude/anthropic/claude-test", registry.SurfaceAnthropic, registry.ProtocolAnthropic, "openrouter", "orclaude"},
		{"kimi for coding", "kimi-for-coding/k3", registry.SurfaceAnthropic, registry.ProtocolAnthropic, "kimi-for-coding", "kimi-for-coding"},
		{"openrouter", "openrouter/openai/gpt-test", registry.SurfaceGeneric, registry.ProtocolOpenAIChat, "openrouter", "openrouter"},
		{"kimi", "kimi/kimi-test", registry.SurfaceGeneric, registry.ProtocolOpenAIChat, "moonshotai", "kimi"},
		{"glm", "glm/glm-test", registry.SurfaceGeneric, registry.ProtocolOpenAIChat, "zai", "glm"},
		{"ollama", "ollama/llama3", registry.SurfaceGeneric, registry.ProtocolOpenAIChat, "ollama", "ollama"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mustResolve(t, r, tc.ref)
			if p.Surface() != tc.surface || p.Protocol() != tc.protocol || p.ProviderID() != tc.providerID || p.ID() != tc.inst {
				t.Fatalf("keys = %s/%s/%s on %s, want %s/%s/%s on %s",
					p.Surface(), p.Protocol(), p.ProviderID(), p.ID(), tc.surface, tc.protocol, tc.providerID, tc.inst)
			}
		})
	}
}

// Each first-party provider curates its own cheap_model; the exact values are
// what side calls (naming, summarization, web fetch) route to.
func TestProfileCheapModelIsCuratedPerProvider(t *testing.T) {
	r := fixtureRegistry(t)
	for _, tc := range []struct{ ref, want string }{
		{"openai/gpt-5.2", "gpt-4.1-nano"},
		{"anthropic/claude-opus-4-6", "claude-haiku-4-5"},
		{"google/gemini-3-pro", "gemini-3.5-flash-lite"},
	} {
		if got := mustResolve(t, r, tc.ref).CheapModel(); got != tc.want {
			t.Errorf("%s CheapModel() = %q, want %q", tc.ref, got, tc.want)
		}
	}
}

// An instance with no cheap_model anywhere (configured, instance row, or
// curated base) routes auxiliary work to the active instance and model rather
// than to nothing.
func TestProfileCheapModelRefDefaultsToPrimary(t *testing.T) {
	p := mustResolve(t, instanceRegistry(t), "plaingw/some-model")
	if got := p.ConfiguredCheapModel(); got != "" {
		t.Fatalf("fixture has a configured cheap model %q; the test needs none", got)
	}
	providerName, model := p.CheapModelRef()
	if providerName != p.ID() || model != p.Model() {
		t.Fatalf("CheapModelRef = (%q, %q), want the primary (%q, %q)", providerName, model, p.ID(), p.Model())
	}
	// The persistable form does not fall back: empty means "not configured".
	if got := p.CheapModelRefString(); got != "" {
		t.Fatalf("CheapModelRefString = %q, want empty when no cheap model is configured", got)
	}
}

// A model switch on one instance keeps the instance, re-resolves the clone,
// preserves its tools, and leaves the original untouched.
func TestWithModelClonesWithinTheInstance(t *testing.T) {
	orig := NewOpenAIProfile("gpt-5.2")
	cloned := orig.WithModel("gpt-4.1-mini")
	if cloned.Model() != "gpt-4.1-mini" || cloned.ID() != orig.ID() {
		t.Fatalf("clone = %s/%s, want %s/gpt-4.1-mini", cloned.ID(), cloned.Model(), orig.ID())
	}
	if orig.Model() != "gpt-5.2" {
		t.Fatalf("original model mutated: %q", orig.Model())
	}
	if !slices.Equal(toolNames(cloned), toolNames(orig)) {
		t.Fatalf("tools changed across the switch: %v vs %v", toolNames(cloned), toolNames(orig))
	}
}

// A namespaced model id the instance itself serves ("minimax/minimax-m2.7" on
// OpenRouter) passes through verbatim: the slash is part of the id, not an
// instance switch, so a model switch cannot silently drop the instance's
// routing. Upstream namespaces (anthropic, openai, google, minimax, deepseek)
// stay model namespaces.
func TestWithModelKeepsNamespacedIDsOnTheInstance(t *testing.T) {
	r := instanceRegistry(t)
	for _, tc := range []struct {
		start  string
		inputs []string
	}{
		{"openrouter/anthropic/claude-3-haiku-20240307", []string{"minimax/minimax-m2.7", "anthropic/claude-3-haiku-20240307", "deepseek/deepseek-r1"}},
		{"openrouter/x", []string{"anthropic/claude-3-haiku", "openai/gpt-5", "google/gemini-3", "minimax/minimax-m2.7", "deepseek/deepseek-r1"}},
		{"orclaude/minimax/minimax-m2.7", []string{"minimax/minimax-m2.7", "anthropic/claude-3-5-sonnet"}},
		{"orclaude/x", []string{"anthropic/claude-3-5-sonnet", "minimax/minimax-m2.7"}},
	} {
		for _, input := range tc.inputs {
			t.Run(tc.start+"_"+input, func(t *testing.T) {
				cloned := mustResolve(t, r, tc.start).WithModel(input)
				if cloned.ID() != instanceOf(tc.start) || cloned.Model() != input {
					t.Fatalf("WithModel(%q) = %s/%s, want %s/%s", input, cloned.ID(), cloned.Model(), instanceOf(tc.start), input)
				}
			})
		}
	}
}

// WithModel strips the instance's own name from a "<instance>/<model>"
// reference, whether or not the instance is a meta-provider, so the wire
// carries the canonical bare model.
func TestWithModelStripsTheInstanceOwnPrefix(t *testing.T) {
	r := instanceRegistry(t)
	for _, tc := range []struct{ start, input, wantModel string }{
		{"openai/gpt-5.4", "openai/gpt-5.4-mini", "gpt-5.4-mini"},
		{"openrouter/x", "openrouter/anthropic/claude-3-haiku-20240307", "anthropic/claude-3-haiku-20240307"},
		{"openrouter/x", "openrouter/minimax/minimax-m2.7", "minimax/minimax-m2.7"},
		{"orclaude/x", "orclaude/anthropic/claude-3-5-sonnet", "anthropic/claude-3-5-sonnet"},
		{"kimi/placeholder", "kimi/kimi-k2.5", "kimi-k2.5"},
		{"glm/placeholder", "glm/glm-5", "glm-5"},
	} {
		t.Run(tc.start+"_"+tc.input, func(t *testing.T) {
			cloned := mustResolve(t, r, tc.start).WithModel(tc.input)
			if cloned.ID() != instanceOf(tc.start) || cloned.Model() != tc.wantModel {
				t.Fatalf("WithModel(%q) = %s/%s, want %s/%s", tc.input, cloned.ID(), cloned.Model(), instanceOf(tc.start), tc.wantModel)
			}
		})
	}
}

// A same-instance model switch re-resolves every fact, notably the context
// window: a stale window is silent context truncation when a session moves
// between OpenRouter-routed models of different sizes.
func TestWithModelRecomputesCatalogFactsOnMetaProviders(t *testing.T) {
	r := instanceRegistry(t)

	haiku := mustResolve(t, r, "openrouter/anthropic/claude-3-haiku-20240307")
	if haiku.ContextWindowSize() != 200_000 || haiku.Model() != "anthropic/claude-3-haiku-20240307" {
		t.Fatalf("namespaced anthropic id on openrouter = %d, %q; want 200000 under the namespaced wire model", haiku.ContextWindowSize(), haiku.Model())
	}
	minimax := mustResolve(t, r, "openrouter/minimax/minimax-m2.7")
	if minimax.ContextWindowSize() != 204_800 {
		t.Fatalf("namespaced minimax id on openrouter = %d, want 204800 from its own row", minimax.ContextWindowSize())
	}
	if got := haiku.WithModel("minimax/minimax-m2.7").ContextWindowSize(); got != minimax.ContextWindowSize() {
		t.Fatalf("WithModel kept the old window: %d, want %d", got, minimax.ContextWindowSize())
	}

	sonnet := mustResolve(t, r, "orclaude/anthropic/claude-3-5-sonnet")
	cloned := sonnet.WithModel("anthropic/claude-3-haiku-20240307")
	fresh := mustResolve(t, r, "orclaude/anthropic/claude-3-haiku-20240307")
	if cloned.ID() != "orclaude" || cloned.Model() != "anthropic/claude-3-haiku-20240307" || cloned.ContextWindowSize() != fresh.ContextWindowSize() {
		t.Fatalf("orclaude switch = %s/%s window %d, want orclaude/anthropic/claude-3-haiku-20240307 window %d",
			cloned.ID(), cloned.Model(), cloned.ContextWindowSize(), fresh.ContextWindowSize())
	}
}

// A model switch keeps the app layer's communicate schema whichever way it is
// routed: re-resolved on the same instance, or kept verbatim for a reference
// to another instance, which is the session resolver's job. A silent revert
// would change the contract the caller bound.
func TestWithModelCarriesCommunicateOutputSchemaAcrossSwitches(t *testing.T) {
	r := instanceRegistry(t)
	custom := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"my_field": map[string]any{"type": "string"}},
		"required":             []any{"my_field"},
		"additionalProperties": false,
	}
	for _, tc := range []struct{ name, start, model string }{
		{"cross-instance openai to ollama", "openai/gpt-5.4", "ollama/llama3.1"},
		{"cross-instance openrouter to ollama", "openrouter/anthropic/claude-3-haiku-20240307", "ollama/llama3.1"},
		{"cross-instance openai to anthropic", "openai/gpt-5.4", "anthropic/claude-3-opus"},
		{"same-instance openrouter", "openrouter/anthropic/claude-3-haiku-20240307", "anthropic/claude-3-5-sonnet"},
		{"same-instance orclaude", "orclaude/anthropic/claude-3-5-sonnet", "anthropic/claude-3-haiku-20240307"},
		{"same-instance kimi", "kimi/kimi-k2.5", "kimi-k2.6"},
		{"same-instance ollama", "ollama/llama3.1", "llama3.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := mustResolve(t, r, tc.start)
			bound, err := WithCommunicateOutputSchema(base, custom)
			if err != nil {
				t.Fatal(err)
			}
			if base.HasCommunicateOutputOverride() || !bound.HasCommunicateOutputOverride() {
				t.Fatal("only the profile bound to an output schema is marked as overridden")
			}
			switched := bound.WithModel(tc.model)
			if !switched.HasCommunicateOutputOverride() {
				t.Fatalf("WithModel(%q) lost the override marker", tc.model)
			}
			if switched.Model() != tc.model && instanceOf(tc.model) == instanceOf(tc.start) {
				t.Fatalf("fixture did not switch the model: %q", switched.Model())
			}
			if _, ok := communicateOutputProperties(t, switched)["my_field"]; !ok {
				t.Fatalf("WithModel(%q) dropped the bound communicate output schema", tc.model)
			}
			if got := WithCheapModel(base, "other/tiny").WithModel(tc.model).CheapModelRefString(); got != "other/tiny" {
				t.Fatalf("WithModel(%q) left the configured cheap model as %q, want other/tiny", tc.model, got)
			}
		})
	}
}

// A renamed instance keeps the name the user gave it and inherits its base's
// facts; both survive a model switch.
func TestNamedInstanceKeepsItsIdentityAndInheritsBaseFacts(t *testing.T) {
	r := instanceRegistry(t)
	work := mustResolve(t, r, "work-kimi/kimi-k2.5")
	if work.ID() != "work-kimi" || work.ProviderID() != "moonshotai" {
		t.Fatalf("named instance = %s/%s, want work-kimi/moonshotai", work.ID(), work.ProviderID())
	}
	rebuilt := work.WithModel("kimi-k3")
	if rebuilt.ID() != "work-kimi" || rebuilt.ProviderID() != "moonshotai" || rebuilt.Model() != "kimi-k3" {
		t.Fatalf("after WithModel = %s/%s/%s", rebuilt.ID(), rebuilt.ProviderID(), rebuilt.Model())
	}

	// The base's curated cheap_model rides along with the name.
	for _, tc := range []struct{ name, base, model string }{
		{"work-kimi", "moonshotai", "kimi-k2.5"},
		{"work-google", "google", "gemini-2.5-pro"},
		{"work-anthropic", "anthropic", "claude-opus-4-6"},
	} {
		want := mustResolve(t, r, tc.base+"/"+tc.model).CheapModel()
		if want == "" || want == tc.model {
			t.Fatalf("%s curates no cheap model distinct from %q; the fixture proves nothing", tc.base, tc.model)
		}
		if got := mustResolve(t, r, tc.name+"/"+tc.model).CheapModel(); got != want {
			t.Fatalf("%s CheapModel() = %q, want %s's curated %q", tc.name, got, tc.base, want)
		}
	}

	// The window comes from the base provider's record, not from the name.
	direct := mustResolve(t, r, "anthropic/claude-opus-4-6")
	renamed := mustResolve(t, r, "work-claude/claude-opus-4-6")
	if direct.ContextWindowSize() == 0 || renamed.ContextWindowSize() != direct.ContextWindowSize() {
		t.Fatalf("window = %d, want the base's %d", renamed.ContextWindowSize(), direct.ContextWindowSize())
	}
	if rebuilt := renamed.WithModel("claude-opus-4-5"); rebuilt.ID() != "work-claude" || rebuilt.ProviderID() != "anthropic" {
		t.Fatalf("after WithModel = %s/%s", rebuilt.ID(), rebuilt.ProviderID())
	}
}

// A renamed OpenRouter instance keeps a namespaced upstream id verbatim: the
// slash is part of the model id, not an instance switch.
func TestNamedOpenRouterInstanceKeepsUpstreamNamespace(t *testing.T) {
	orWork := mustResolve(t, instanceRegistry(t), "work-router/anthropic/claude-3-haiku-20240307")
	cloned := orWork.WithModel("minimax/minimax-m2.7")
	if cloned.ID() != "work-router" || cloned.Model() != "minimax/minimax-m2.7" {
		t.Fatalf("WithModel = %s/%s, want work-router/minimax/minimax-m2.7", cloned.ID(), cloned.Model())
	}
	// The MiniMax-over-OpenRouter reasoning arrangement is a registry cap, not
	// an injected provider option.
	if cloned.ProviderOptions() != nil {
		t.Fatalf("chat-completions sends no extras: %+v", cloned.ProviderOptions())
	}
	if got := registry.StringValue(cloned.Resolved().Caps.ReasoningField); got != "reasoning_details" {
		t.Fatalf("reasoning_field = %q, want reasoning_details from the openrouter minimax glob", got)
	}
}

// The knowledge cutoff a profile reports is the row's own, per provider.
func TestProfileKnowledgeCutoffIsTheRows(t *testing.T) {
	r := fixtureRegistry(t)
	for _, ref := range []string{"openai/gpt-5.2", "anthropic/claude-opus-4-6", "google/gemini-2.5-pro"} {
		p := mustResolve(t, r, ref)
		want := registry.StringValue(p.Resolved().Caps.KnowledgeCutoff)
		if want == "" {
			t.Fatalf("the catalog carries no knowledge cutoff for %s", ref)
		}
		if got := p.KnowledgeCutoff(); got != want {
			t.Errorf("%s KnowledgeCutoff() = %q, want the row's %q", ref, got, want)
		}
	}
}

// Gemini requests carry permissive safety settings for coding-agent use: at
// least one, and every one at block_only_high.
func TestProfileGeminiSafetySettingsAreBlockOnlyHigh(t *testing.T) {
	opts := mustResolve(t, fixtureRegistry(t), "google/gemini-2.5-flash").ProviderOptions()
	gemini, ok := opts[registry.ProtocolGoogle].(map[string]any)
	if !ok {
		t.Fatalf("opts[%q] = %T, want map[string]any", registry.ProtocolGoogle, opts[registry.ProtocolGoogle])
	}
	settings, ok := gemini["safety_settings"].([]map[string]any)
	if !ok {
		t.Fatalf("safety_settings = %T, want []map[string]any", gemini["safety_settings"])
	}
	if len(settings) == 0 {
		t.Fatal("expected at least one safety setting")
	}
	for _, s := range settings {
		if threshold, _ := s["threshold"].(string); threshold != "block_only_high" {
			t.Errorf("safety threshold for %v = %q, want block_only_high", s["type"], threshold)
		}
	}
}

// ProviderOptions builds a fresh map on every call, so a caller that layers
// its own keys onto the result cannot leak them into the profile.
func TestProfileProviderOptionsAreNotAliased(t *testing.T) {
	p := mustResolve(t, fixtureRegistry(t), "google/gemini-2.5-pro")
	google, ok := p.ProviderOptions()[registry.ProtocolGoogle].(map[string]any)
	if !ok {
		t.Fatalf("missing %s key", registry.ProtocolGoogle)
	}
	google["injected"] = "bad"
	fresh, _ := p.ProviderOptions()[registry.ProtocolGoogle].(map[string]any)
	if _, found := fresh["injected"]; found {
		t.Fatal("mutating a returned provider-options map affected the profile")
	}
}

// Sonnet 4.5's 1M window is GA, and so is prompt caching: neither the base row
// nor the [1m] spelling sends an anthropic-beta header. Any value means a
// retired beta crept back onto every request.
func TestAnthropicProfileSendsNoBetaHeader(t *testing.T) {
	r := fixtureRegistry(t)
	for _, ref := range []string{"anthropic/claude-sonnet-4-5", "anthropic/claude-sonnet-4-5[1m]"} {
		if bh := mustResolve(t, r, ref).Resolved().Headers["anthropic-beta"]; bh != "" {
			t.Errorf("%s carries anthropic-beta %q, want no header", ref, bh)
		}
	}
}

// Context windows resolve from the row: Sonnet 4.5 is 1M on its base row
// (dated spelling included), the [1m] alias resolves to the same window and
// keeps its suffix in the model string, and Gemini is at least 1M.
func TestProfileContextWindowsComeFromTheRow(t *testing.T) {
	r := fixtureRegistry(t)
	if got := mustResolve(t, r, "anthropic/claude-sonnet-4-5-20250929").ContextWindowSize(); got != 1_000_000 {
		t.Errorf("claude-sonnet-4-5-20250929 window = %d, want 1000000", got)
	}
	aliased := mustResolve(t, r, "anthropic/claude-sonnet-4-5[1m]")
	if aliased.ContextWindowSize() != 1_000_000 || aliased.Model() != "claude-sonnet-4-5[1m]" {
		t.Errorf("claude-sonnet-4-5[1m] = %q window %d, want the suffix kept and 1000000", aliased.Model(), aliased.ContextWindowSize())
	}
	if got := mustResolve(t, r, "google/gemini-2.5-flash").ContextWindowSize(); got < 1_000_000 {
		t.Errorf("gemini-2.5-flash window = %d, want at least 1000000", got)
	}
}

// Opus 4.5 is the pair whose [1m] alias still moves the window: switching up
// and back down follows the row each time and never touches the original.
func TestWithModelRoundTripsTheContextWindowOnAnthropic(t *testing.T) {
	orig := mustResolve(t, fixtureRegistry(t), "anthropic/claude-opus-4-5")
	if orig.ContextWindowSize() != 200_000 {
		t.Fatalf("orig window = %d, want 200000", orig.ContextWindowSize())
	}
	upgraded := orig.WithModel("claude-opus-4-5[1m]")
	if upgraded.ContextWindowSize() != 1_000_000 || upgraded.Model() != "claude-opus-4-5[1m]" {
		t.Fatalf("upgraded = %q window %d, want claude-opus-4-5[1m] window 1000000", upgraded.Model(), upgraded.ContextWindowSize())
	}
	if downgraded := upgraded.WithModel("claude-opus-4-5"); downgraded.ContextWindowSize() != 200_000 {
		t.Fatalf("downgraded window = %d, want 200000", downgraded.ContextWindowSize())
	}
	if orig.ContextWindowSize() != 200_000 {
		t.Fatalf("original mutated: window = %d", orig.ContextWindowSize())
	}
}

// MiniMax's direct platform is an Anthropic-protocol instance with its own
// window and reasoning support.
func TestMiniMaxProfileFacts(t *testing.T) {
	p := mustResolve(t, instanceRegistry(t), "minimax/MiniMax-M2.7")
	if p.ID() != "minimax" || p.Model() != "MiniMax-M2.7" || p.ContextWindowSize() != 204_800 || !p.SupportsReasoning() {
		t.Fatalf("minimax = %s/%s window %d reasoning %v, want minimax/MiniMax-M2.7 window 204800 reasoning true",
			p.ID(), p.Model(), p.ContextWindowSize(), p.SupportsReasoning())
	}
}

// A profile keeps the registry it resolved on across a model switch, so the
// clone's facts and the client's catalog stay the same one.
func TestWithModelKeepsTheProfileRegistry(t *testing.T) {
	r := fixtureRegistry(t)
	p := mustResolve(t, r, "anthropic/claude-opus-5")
	if p.Registry() != r {
		t.Fatal("a resolved profile reports the registry it resolved on")
	}
	if p.WithModel("claude-sonnet-4-5").Registry() != r {
		t.Fatal("WithModel changed the profile's registry")
	}
}

// Every accessor that hands out a slice or map returns a copy, on each surface
// and instance shape the agent drives: a caller that edits what it got cannot
// change the profile. The ladder accessor is checked against the row's own
// record, since returning that slice would alias the registry's data.
func TestProfileAccessorsReturnCopies(t *testing.T) {
	r := fixtureRegistry(t)
	sliceAccessors := map[string]func(*Profile) []string{
		"ProjectDocFiles":       (*Profile).ProjectDocFiles,
		"ReasoningEffortLevels": (*Profile).ReasoningEffortLevels,
		"InputModalities":       (*Profile).InputModalities,
		"Warnings":              (*Profile).Warnings,
	}
	exercised := map[string]bool{}
	for _, tc := range []struct{ ref, instance, model, surface string }{
		{"openai/gpt-5.5", "openai", "gpt-5.5", registry.SurfaceOpenAI},
		{"anthropic/claude-opus-5", "anthropic", "claude-opus-5", registry.SurfaceAnthropic},
		{"google/gemini-3-pro", "google", "gemini-3-pro", registry.SurfaceGoogle},
		{"work/glm-5", "work", "glm-5", registry.SurfaceGeneric},
		{"orclaude/minimax/minimax-m3", "orclaude", "minimax/minimax-m3", registry.SurfaceAnthropic},
		{"openrouter/openai/gpt-5.5", "openrouter", "openai/gpt-5.5", registry.SurfaceOpenAI},
		{"ollama/llama3.1", "ollama", "llama3.1", registry.SurfaceGeneric},
		{"anthropic/claude-new-thing", "anthropic", "claude-new-thing", registry.SurfaceAnthropic},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			p := mustResolve(t, r, tc.ref)
			if p.ID() != tc.instance || p.Model() != tc.model || p.Surface() != tc.surface {
				t.Fatalf("identity = %s/%s %s, want %s/%s %s", p.ID(), p.Model(), p.Surface(), tc.instance, tc.model, tc.surface)
			}
			if got := p.ConfiguredCheapModel(); got != "" {
				t.Fatalf("a freshly resolved profile has configured cheap model %q", got)
			}

			defs := p.ToolDefinitions()
			if len(defs) == 0 {
				t.Fatal("profile advertises no tools")
			}
			defs[0].Name = "mutated"
			if again := p.ToolDefinitions(); again[0].Name == "mutated" {
				t.Fatal("ToolDefinitions exposed its slice")
			}

			for name, accessor := range sliceAccessors {
				values := accessor(p)
				if len(values) == 0 {
					continue
				}
				exercised[name] = true
				want := slices.Clone(values)
				values[0] = "mutated"
				if again := accessor(p); !slices.Equal(again, want) {
					t.Fatalf("%s exposed its slice: %v, want %v", name, again, want)
				}
			}
			if levels := p.ReasoningEffortLevels(); len(levels) > 0 {
				levels[0] = "mutated"
				if row := p.Resolved().Caps.EffortValues; row[0] == "mutated" {
					t.Fatal("ReasoningEffortLevels aliased the row's effort ladder")
				}
			}

			if names := p.ToolNameMap(); names != nil {
				exercised["ToolNameMap"] = true
				for key, value := range names {
					names[key] = "mutated"
					if again := p.ToolNameMap(); again[key] != value {
						t.Fatalf("ToolNameMap exposed its map: %q -> %q, want %q", key, again[key], value)
					}
					break
				}
			}
		})
	}
	for _, name := range []string{"ProjectDocFiles", "ReasoningEffortLevels", "InputModalities", "Warnings", "ToolNameMap"} {
		if !exercised[name] {
			t.Errorf("no resolved profile had a non-empty %s to check", name)
		}
	}
}

func TestCloneStringSlice(t *testing.T) {
	if got := cloneStringSlice(nil); got != nil {
		t.Fatalf("cloneStringSlice(nil) = %#v, want nil", got)
	}
	in := []string{"a", "b"}
	got := cloneStringSlice(in)
	if !slices.Equal(got, in) {
		t.Fatalf("cloneStringSlice = %v, want %v", got, in)
	}
	got[0] = "changed"
	if in[0] != "a" {
		t.Fatal("cloneStringSlice aliased its input")
	}
}

// A surface with no vendor conventions falls back to AGENTS.md and canonical
// tool names, so a profile on a surface this build does not know is still
// usable.
func TestSurfaceConventionsFallBackToAgentsMD(t *testing.T) {
	for _, surface := range []string{registry.SurfaceGeneric, "unheard-of"} {
		docs, names := surfaceConventions(surface)
		if !slices.Equal(docs, []string{"AGENTS.md"}) || names != nil {
			t.Errorf("surfaceConventions(%q) = %v, %v; want [AGENTS.md] and no tool renames", surface, docs, names)
		}
	}
}

// The helpers that carry app-layer state across a re-resolve leave the
// receiver alone when either side is missing.
func TestCarryForwardHelpersTolerateNilProfiles(t *testing.T) {
	base := NewOpenAIProfile("gpt-5.5")
	if base.WithCommunicateOverridesFrom(nil) != base || base.withCheapModelFrom(nil) != base {
		t.Fatal("a nil original must leave the receiver unchanged")
	}
	if (*Profile)(nil).WithCommunicateOverridesFrom(base) != nil || (*Profile)(nil).withCheapModelFrom(base) != nil {
		t.Fatal("a nil receiver must stay nil")
	}
}

// withCheapModelFrom restores the cheap-model routing a re-resolve dropped.
func TestWithCheapModelFromCarriesTheRouting(t *testing.T) {
	r := fixtureRegistry(t)
	configured := WithCheapModel(mustResolve(t, r, "anthropic/claude-opus-5"), "other/tiny")
	fresh := mustResolve(t, r, "anthropic/claude-opus-5")
	if got := fresh.withCheapModelFrom(configured); got != fresh || got.CheapModelRefString() != "other/tiny" {
		t.Fatalf("carried routing = %q, want other/tiny on the receiver", got.CheapModelRefString())
	}
}

// WithCommunicateOverridesFrom appends the original's communicate tool when
// the receiver has none, and leaves the receiver alone when the original has
// none either.
func TestWithCommunicateOverridesFromAppendsOrLeavesAlone(t *testing.T) {
	original := WithAllowedDecisions(NewOpenAIProfile("gpt-5.5"), []string{"ship", "hold"})

	target := &Profile{toolDefs: []llm.ToolDefinition{{Name: "shell"}}}
	got := target.WithCommunicateOverridesFrom(original)
	if names := toolNames(got); !slices.Equal(names, []string{"shell", "communicate"}) {
		t.Fatalf("tools after the carry = %v, want [shell communicate]", names)
	}
	gb, _ := json.Marshal(findToolDef(got, "communicate"))
	wb, _ := json.Marshal(findToolDef(original, "communicate"))
	if !bytes.Equal(gb, wb) {
		t.Fatalf("appended communicate differs from the original's\n got=%s\nwant=%s", gb, wb)
	}
	if !got.HasCommunicateOutputOverride() {
		t.Fatal("the carry dropped the override marker")
	}

	bare := &Profile{toolDefs: []llm.ToolDefinition{{Name: "shell"}}}
	untouched := &Profile{toolDefs: []llm.ToolDefinition{{Name: "shell"}}}
	if got := untouched.WithCommunicateOverridesFrom(bare); got != untouched || len(got.toolDefs) != 1 || got.HasCommunicateOutputOverride() {
		t.Fatalf("an original without communicate must change nothing: %v", toolNames(got))
	}
}
