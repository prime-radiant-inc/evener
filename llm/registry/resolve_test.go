package registry

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func mustResolve(t *testing.T, r *Registry, ref string) Resolved {
	t.Helper()
	res, err := r.Resolve(ref)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", ref, err)
	}
	return res
}

// The registry rank-orders a resolved row's effort ladder (least to most)
// whatever order its sources stated it in: models.dev rows, live listings,
// and user overlays can arrive unsorted, and every picker renders the ladder
// as resolved.
func TestResolve_RanksAuthoredEffortLadder(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\neffort_values = [\"max\", \"low\", \"high\"]\n")
	res := mustResolve(t, r, "anthropic/claude-opus-4-6")
	if !reflect.DeepEqual(res.Caps.EffortValues, []string{"low", "high", "max"}) {
		t.Fatalf("resolved ladder = %v, want the authored tiers rank-ordered low, high, max", res.Caps.EffortValues)
	}
}

// The off level and any tier outside the vocabulary are unrankable: they keep
// their authored relative order ahead of the ranked tiers, the same
// pass-through the request-side clamp gives them.
func TestResolve_EffortLadderKeepsAuthoredOrderForUnrankableLevels(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\neffort_values = [\"max\", \"turbo\", \"low\", \"none\"]\n")
	res := mustResolve(t, r, "anthropic/claude-opus-4-6")
	if !reflect.DeepEqual(res.Caps.EffortValues, []string{"turbo", "none", "low", "max"}) {
		t.Fatalf("resolved ladder = %v, want turbo and none to keep their authored order ahead of low, max", res.Caps.EffortValues)
	}
}

// A provider-level ladder reaches the instance views the way a row's ladder
// reaches a model resolve: rank-ordered, whatever order the config stated.
func TestResolveInstance_RanksProviderLevelEffortLadder(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.gw]\nbase = \"openai\"\neffort_values = [\"max\", \"low\"]\n")
	inst, err := r.ResolveInstance("gw")
	if err != nil {
		t.Fatalf("ResolveInstance: %v", err)
	}
	if !reflect.DeepEqual(inst.Caps.EffortValues, []string{"low", "max"}) {
		t.Fatalf("instance ladder = %v, want the provider's tiers rank-ordered low, max", inst.Caps.EffortValues)
	}
}

// The merged ladder aliases the record's own slices — mergeCaps assigns
// wholesale fields by reference, and a record's layers are borrowed read-only
// (the capLayer contract) — so ranking must never sort in place: a resolve
// that reached back into the record would race every concurrent resolve and
// silently reorder the stored row. The record keeps its authored order; only
// the served copy is ranked.
func TestResolve_RankingKeepsTheStoredLayersAuthored(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-6\"]\neffort_values = [\"max\", \"low\", \"high\"]\n")
	mustResolve(t, r, "anthropic/claude-opus-4-6")
	for _, bucket := range []map[string]*record{r.curated, r.explicit} {
		for _, rec := range bucket {
			for _, layer := range rec.layers {
				if layer.tag != LayerConfig {
					continue
				}
				if row, ok := layer.rows["claude-opus-4-6"]; ok && !reflect.DeepEqual(row.Caps.EffortValues, []string{"max", "low", "high"}) {
					t.Fatalf("stored row ladder = %v, want the authored max, low, high: ranking must not mutate the record's layers", row.Caps.EffortValues)
				}
			}
		}
	}
}

func hasWarning(res Resolved, substr string) bool {
	return strings.Contains(strings.Join(res.Warnings, "\n"), substr)
}

// shapeLabel is a thinking shape's comparable label: "nil" when the
// protocol left the shape unset, otherwise the shape value.
func shapeLabel(shape *string) string {
	if shape == nil {
		return "nil"
	}
	return *shape
}

// webSearchGateCase is one reference and the WebSearch verdict the
// first-party gate must produce for it: want is bp()'s string form
// ("true", "false", "nil"), and wantWarn says whether the strip warned.
type webSearchGateCase struct {
	ref      string
	want     string
	wantWarn bool
	desc     string
}

// runWebSearchGateCases resolves each case and checks the shared WebSearch
// and warning contract.
func runWebSearchGateCases(t *testing.T, r *Registry, cases []webSearchGateCase) {
	t.Helper()
	for _, c := range cases {
		res := mustResolve(t, r, c.ref)
		if got := bp(res.Caps.WebSearch); got != c.want {
			t.Errorf("%s: web_search = %s, want %s (%s)", c.ref, got, c.want, c.desc)
		}
		if got := hasWarning(res, "web_search disabled"); got != c.wantWarn {
			t.Errorf("%s: web_search-disabled warning present = %v, want %v (%s): %v", c.ref, got, c.wantWarn, c.desc, res.Warnings)
		}
	}
}

func TestParseRef(t *testing.T) {
	t.Parallel()
	if ParseRef("groq/openai/gpt-oss-120b") != (Ref{Instance: "groq", Model: "openai/gpt-oss-120b"}) || ParseRef("gpt-5.5") != (Ref{Model: "gpt-5.5"}) {
		t.Fatal("ParseRef splits on the first slash only")
	}
}

func TestResolve_LookupSteps(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"AWS_REGION": "us-east-1", "GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "global"}, "")
	res := mustResolve(t, r, "anthropic/claude-opus-4-5")
	if res.Provenance["model"] != "row:claude-opus-4-5" || res.WireID != "claude-opus-4-5" || res.ModelID != "claude-opus-4-5" {
		t.Fatalf("exact: %+v", res.Provenance["model"])
	}
	res = mustResolve(t, r, "amazon-bedrock/global.anthropic.claude-haiku-4-5")
	if res.Provenance["model"] != "region:anthropic.claude-haiku-4-5" || res.WireID != "global.anthropic.claude-haiku-4-5" || *res.Caps.ContextWindow != 200000 {
		t.Fatalf("region: %+v ctx=%v", res.Provenance["model"], res.Caps.ContextWindow)
	}
	res = mustResolve(t, r, "anthropic/claude-opus-4-5-20260101")
	if res.Provenance["model"] != "dated:claude-opus-4-5" || res.WireID != "claude-opus-4-5-20260101" {
		t.Fatalf("dated: %+v", res.Provenance["model"])
	}
	res = mustResolve(t, r, "google-vertex/claude-opus-5@20260101")
	if res.Provenance["model"] != "dated:claude-opus-5" || res.WireID != "claude-opus-5@20260101" || res.Protocol != ProtocolAnthropic {
		t.Fatalf("vertex dated: %+v", res)
	}
	res = mustResolve(t, r, "anthropic/claude-opus-4-6[1m]")
	if res.Provenance["model"] != "synthesized" || !hasWarning(res, "model not in catalog") || res.WireID != "claude-opus-4-6[1m]" || res.Caps.ContextWindow != nil {
		t.Fatalf("synthesized: %+v", res)
	}
	if _, err := r.Resolve("openai-codex/gpt-5.9"); err == nil || !strings.Contains(err.Error(), "gpt-5.6-sol") {
		t.Fatalf("codex unknown id must error naming the allowlist: %v", err)
	}
	r.ApplyLive("ollama", []Model{{ID: "llama3:8b", Caps: Caps{ContextWindow: new(8192)}}, {ID: "qwen3:8b"}})
	res = mustResolve(t, r, "ollama/llama3:8b")
	if res.Provenance["model"] != "live" || *res.Caps.ContextWindow != 8192 || res.Provenance["ContextWindow"] != "live" {
		t.Fatalf("live: %+v", res.Provenance)
	}
	res = mustResolve(t, r, "ollama/qwen3:8b")
	if res.Caps.ContextWindow != nil {
		t.Fatalf("a live row without a window leaves the window unknown: %v %v", res.Caps.ContextWindow, res.Provenance["ContextWindow"])
	}
	r = fixtureLoad(t, nil, "[providers.ollama.models.\"qwen3*\"]\ncontext_window = 40960\n")
	r.ApplyLive("ollama", []Model{{ID: "qwen3:8b", Caps: Caps{ContextWindow: new(8192)}}})
	res = mustResolve(t, r, "ollama/qwen3:8b")
	if *res.Caps.ContextWindow != 40960 || res.Provenance["ContextWindow"] != "config/glob:qwen3*" {
		t.Fatalf("a user glob beats live and reaches a live-only id: %v %v", res.Caps.ContextWindow, res.Provenance)
	}
}

const orderOverlay = `
[models."*"]
max_output_tokens = 10
[providers.x]
implicit = true
protocol = "openai-chat"
base_url = "https://x/v1"
context_window = 1000
[providers.x.models."a*"]
context_window = 2000
[providers.x.models."ab*"]
context_window = 3000
[providers.x.models."abc"]
context_window = 4000
[providers.x.models."m"]
context_window = 1000
`

func orderLoad(t *testing.T, config string) *Registry {
	t.Helper()
	data, _ := os.ReadFile("testdata/models.dev.sample.json")
	opts := []Option{WithSnapshot(data), WithEnv(mapEnv(nil)), WithStateRoot(t.TempDir()), WithOverlay(overlayWith(orderOverlay))}
	if config == "" {
		opts = append(opts, WithNoUserLayer())
	} else {
		path := filepath.Join(t.TempDir(), "providers.toml")
		_ = os.WriteFile(path, []byte(config), 0o600)
		opts = append(opts, WithConfigPath(path))
	}
	r, err := Load(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestResolve_LayerOrder(t *testing.T) {
	t.Parallel()
	r := orderLoad(t, "[providers.x]\nmax_output_tokens = 20\n")
	for ref, want := range map[string]struct {
		ctx  int
		prov string
	}{
		"x/abc": {4000, "overlay/row"},
		"x/abd": {3000, "overlay/glob:ab*"},
		"x/az":  {2000, "overlay/glob:a*"},
		"x/zzz": {1000, "overlay/provider"},
	} {
		res := mustResolve(t, r, ref)
		if *res.Caps.ContextWindow != want.ctx || res.Provenance["ContextWindow"] != want.prov {
			t.Errorf("%s: ctx=%d prov=%q", ref, *res.Caps.ContextWindow, res.Provenance["ContextWindow"])
		}
		if *res.Caps.MaxOutputTokens != 20 || res.Provenance["MaxOutputTokens"] != "config/provider" {
			t.Errorf("%s: a later layer wins regardless of level: %v %q", ref, *res.Caps.MaxOutputTokens, res.Provenance["MaxOutputTokens"])
		}
	}
	res := mustResolve(t, orderLoad(t, ""), "x/zzz")
	if *res.Caps.MaxOutputTokens != 10 || res.Provenance["MaxOutputTokens"] != "overlay/glob:*" {
		t.Fatalf("top-level glob reaches a synthesized id: %v %q", *res.Caps.MaxOutputTokens, res.Provenance["MaxOutputTokens"])
	}
}

func TestResolve_LiveSitsBetweenOverlayAndConfig(t *testing.T) {
	t.Parallel()
	r := orderLoad(t, "")
	r.ApplyLive("x", []Model{{ID: "m", Caps: Caps{ContextWindow: new(5000)}}})
	if res := mustResolve(t, r, "x/m"); *res.Caps.ContextWindow != 5000 || res.Provenance["ContextWindow"] != "live" {
		t.Fatalf("live must beat the curated fact: %+v", res.Provenance)
	}
	r = orderLoad(t, "[providers.x.models.\"m\"]\ncontext_window = 7000\n")
	r.ApplyLive("x", []Model{{ID: "m", Caps: Caps{ContextWindow: new(5000)}}})
	if res := mustResolve(t, r, "x/m"); *res.Caps.ContextWindow != 7000 || res.Provenance["ContextWindow"] != "config/row" {
		t.Fatalf("live must never beat the user layer: %+v", res.Provenance)
	}
}

func TestResolve_AliasSeeding(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"AZURE_RESOURCE_NAME": "contoso"}, "[providers.azure.models.\"claude-prod\"]\nalias_of = \"claude-opus-4-5\"\n")
	res := mustResolve(t, r, "anthropic/claude-sonnet-4-5[1m]")
	// The [1m] row is a pure alias: its 1M window arrives through the alias
	// fold from its target, and its provenance names the layer of the target's
	// figure rather than "alias".
	if *res.Caps.ContextWindow != 1000000 || ContextWindowSource(res.Provenance["ContextWindow"]) == "" || *res.Caps.MaxOutputTokens != 64000 || res.Provenance["MaxOutputTokens"] != "alias" {
		t.Fatalf("[1m]: %v %v", res.Caps.ContextWindow, res.Provenance)
	}
	// Sonnet 4.5's 1M window is GA, so the [1m] row resolves with no beta header.
	if res.WireID != "claude-sonnet-4-5" || res.Surface != SurfaceAnthropic || res.Model.Family != "claude-sonnet" || res.Headers["anthropic-beta"] != "" || *res.Caps.ThinkingShape != "budget" || res.Caps.ThinkingAlwaysOn != nil || res.Caps.Sampling != nil {
		t.Fatalf("[1m] row: %+v", res)
	}
	res = mustResolve(t, r, "openai-codex/gpt-5.6")
	if res.WireID != "gpt-5.6-sol" || res.Caps.Sampling == nil || *res.Caps.Sampling || *res.Caps.ContextWindow != 272_000 || res.Caps.MaxInputTokens == nil || *res.Caps.MaxInputTokens != 922_000 || res.Provenance["MaxInputTokens"] != "alias" || res.Caps.Cost == nil || len(res.Caps.EffortValues) != 6 {
		t.Fatalf("codex gpt-5.6: %+v", res.Caps)
	}
	if res.Caps.Fields["temperature"] || res.Caps.Fields["max_output_tokens"] || !res.Caps.Fields["prompt_cache_key"] || !res.Caps.Fields["store"] || !res.Caps.Fields["metadata"] {
		t.Fatalf("codex fields: %v", res.Caps.Fields)
	}
	if res.Transport.Auth != AuthOAuthOpenAICodex || res.Transport.BaseURL != "https://chatgpt.com/backend-api/codex" || res.Transport.Body["reasoning.context"] != "all_turns" || !*res.Caps.ResponsesLite {
		t.Fatalf("codex transport: %+v", res.Transport)
	}
	if _, ok := res.Headers["OpenAI-Organization"]; ok {
		t.Fatal("codex must not carry the platform org header")
	}
	res = mustResolve(t, r, "anthropic/claude-mythos-5")
	if res.Transport.BaseURL != "https://api.anthropic.com/v1" || res.Protocol != ProtocolAnthropic || *res.Caps.ContextWindow != 1000000 || res.Caps.Cost.Input != 10 || *res.Caps.Sampling || res.Model.Family != "claude-mythos" || *res.Caps.ThinkingShape != "adaptive" || *res.Caps.ThinkingDisplay != "summarized" {
		t.Fatalf("mythos-5: %+v", res)
	}
	res = mustResolve(t, r, "azure/claude-prod")
	if res.Protocol != ProtocolAnthropic || res.Transport.BaseURL != "https://contoso.services.ai.azure.com/anthropic/v1" || res.Transport.Endpoint != "/messages" || res.Transport.AuthHeader != "api-key" || res.WireID != "claude-prod" || *res.Caps.ThinkingShape != "budget+effort" {
		t.Fatalf("azure/claude-prod: %+v", res)
	}
	if _, ok := res.Caps.Fields["store"]; ok {
		t.Fatal("a cross-protocol row must not inherit the provider's Fields")
	}
	if _, ok := res.Caps.Fields["stop_sequences"]; !ok {
		t.Fatal("a cross-protocol row starts from its own protocol's baseline")
	}
}

// The web model editor hides a config-provenance figure from its "Inherited"
// placeholders only when the reporting row authored it, so the figures an
// alias imports from a user-configured target must keep the target's
// provenance while the alias's own row stays unauthored (#6284). ProvenanceSource
// is the mapping the hub applies for the wire.
func TestResolve_AliasKeepsTargetConfigProvenance(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.anthropic.models.\"claude-opus-4-5\"]\ncontext_window = 400000\ncompaction_threshold = 250000\n"+
		"[providers.anthropic.models.\"claude-prod\"]\nalias_of = \"claude-opus-4-5\"\n")
	res := mustResolve(t, r, "anthropic/claude-prod")
	if *res.Caps.ContextWindow != 400000 || res.Provenance["ContextWindow"] != "config/row" {
		t.Fatalf("alias window must keep the target's config provenance: %d %q", *res.Caps.ContextWindow, res.Provenance["ContextWindow"])
	}
	if *res.Caps.CompactionThreshold != 250000 || res.Provenance["CompactionThreshold"] != "config/row" {
		t.Fatalf("alias threshold must keep the target's config provenance: %v %q", res.Caps.CompactionThreshold, res.Provenance["CompactionThreshold"])
	}
	if ProvenanceSource(res.Provenance["ContextWindow"]) != "config" {
		t.Fatalf("the hub's layer mapping must report the imported window as config: %q", ProvenanceSource(res.Provenance["ContextWindow"]))
	}
}

// An alias of a row whose effort control was derived — not catalog-recorded —
// must not inherit that control as if it were evidence: the alias derives no
// google thinking shape, exactly like its target (roborev round 3).
func TestResolve_AliasOfDerivedEffortRow(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k"}, "[providers.google.models.cu-alias]\nalias_of = \"gemini-2.5-computer-use-preview-10-2025\"\n")
	target := mustResolve(t, r, "google/gemini-2.5-computer-use-preview-10-2025")
	if target.Caps.ThinkingShape != nil {
		t.Fatalf("target row must derive no shape, got %v", *target.Caps.ThinkingShape)
	}
	alias := mustResolve(t, r, "google/cu-alias")
	if alias.Caps.ThinkingShape != nil {
		t.Fatalf("alias must not derive a shape from the target's derived effort control, got %v", *alias.Caps.ThinkingShape)
	}
	// A budget-shaped target's alias carries the budget shape through.
	r2 := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k"}, "[providers.google.models.flash-alias]\nalias_of = \"gemini-2.5-flash\"\n")
	alias = mustResolve(t, r2, "google/flash-alias")
	if alias.Caps.ThinkingShape == nil || *alias.Caps.ThinkingShape != "level" {
		t.Fatalf("curated level alias must inherit the shape: %+v", alias.Caps.ThinkingShape)
	}
}

// TestResolve_AliasShapes pins the ThinkingShape each alias inherits or
// derives for the protocol it resolves under, including its target's
// provenance when that evidence decides the outcome.
func TestResolve_AliasShapes(t *testing.T) {
	t.Parallel()
	const (
		geminiKey  = "GEMINI_API_KEY"
		openRouter = "OPENROUTER_API_KEY"
	)
	cases := []struct {
		name             string
		env              map[string]string
		config           string
		ref              string
		wantProtocol     string
		wantShape        string
		targetRef        string
		wantTargetProto  string
		wantTargetShape  string
		wantTargetCtrls  string
		targetNotDerived bool
	}{
		{
			name: "same-provider alias of a derived-effort target keeps no shape",
			env:  map[string]string{geminiKey: "k"},
			config: "[providers.google.models.cu-alias]\n" +
				"alias_of = \"gemini-2.5-computer-use-preview-10-2025\"\n",
			ref:             "google/cu-alias",
			wantShape:       "nil",
			targetRef:       "google/gemini-2.5-computer-use-preview-10-2025",
			wantTargetShape: "nil",
		},
		{
			name: "same-provider alias of a budget-shaped target inherits level",
			env:  map[string]string{geminiKey: "k"},
			config: "[providers.google.models.flash-alias]\n" +
				"alias_of = \"gemini-2.5-flash\"\n",
			ref:       "google/flash-alias",
			wantShape: "level",
		},
		{
			name: "cross-protocol openai-chat target with budget only yields no shape",
			env:  map[string]string{geminiKey: "k", openRouter: "k"},
			config: "[providers.google.models.or-pro]\n" +
				"alias_of = \"openrouter/google/gemini-2.5-pro\"\n",
			ref:             "google/or-pro",
			wantProtocol:    ProtocolGoogle,
			wantShape:       "nil",
			targetRef:       "openrouter/google/gemini-2.5-pro",
			wantTargetProto: ProtocolOpenAIChat,
			wantTargetShape: "nil",
		},
		{
			name: "cross-protocol target with derived effort controls yields no shape",
			env:  map[string]string{geminiKey: "k", openRouter: "k"},
			config: "[providers.google.models.img-alias]\n" +
				"alias_of = \"openrouter/google/gemini-3-pro-image\"\n",
			ref:             "google/img-alias",
			wantShape:       "nil",
			targetRef:       "openrouter/google/gemini-3-pro-image",
			wantTargetCtrls: "derived",
		},
		{
			name: "same-protocol alias overriding controls to budget yields no shape",
			env:  map[string]string{geminiKey: "k"},
			config: "[providers.google.models.level-to-budget]\n" +
				"alias_of = \"gemini-3.1-pro-preview\"\n" +
				"reasoning_controls = [\"budget_tokens\"]\n",
			ref:       "google/level-to-budget",
			wantShape: "nil",
		},
		{
			name: "explicit thinking_shape on the alias wins",
			env:  map[string]string{geminiKey: "k"},
			config: "[providers.google.models.explicit-budget]\n" +
				"alias_of = \"gemini-3.1-pro-preview\"\n" +
				"thinking_shape = \"budget\"\n",
			ref:       "google/explicit-budget",
			wantShape: "budget",
		},
		{
			name: "cross-protocol alias of recorded-controls target yields no shape",
			env:  map[string]string{geminiKey: "k", openRouter: "k"},
			config: "[providers.google.models.or-31pro]\n" +
				"alias_of = \"openrouter/google/gemini-3.1-pro-preview\"\n",
			ref:             "google/or-31pro",
			wantShape:       "nil",
			targetRef:       "openrouter/google/gemini-3.1-pro-preview",
			wantTargetCtrls: "snapshot/row",
		},
		{
			name: "alias with own effort controls derives level",
			env:  map[string]string{geminiKey: "k", openRouter: "k"},
			config: "[providers.google.models.img-explicit]\n" +
				"alias_of = \"openrouter/google/gemini-3-pro-image\"\n" +
				"reasoning_controls = [\"effort\"]\n" +
				"effort_values = [\"low\", \"high\"]\n",
			ref:       "google/img-explicit",
			wantShape: "level",
		},
		{
			name: "same-protocol alias with transport override inherits level",
			env:  map[string]string{geminiKey: "k"},
			config: "[providers.google.models.gemini-transport-alias]\n" +
				"alias_of = \"gemini-3.1-pro-preview\"\n" +
				"transport = \"vertex-gemini\"\n",
			ref:          "google/gemini-transport-alias",
			wantProtocol: ProtocolGoogle,
			wantShape:    "level",
		},
		{
			name: "alias with own config effort controls derives level",
			env:  map[string]string{geminiKey: "k", openRouter: "k"},
			config: "[providers.google.models.img-glob-alias]\n" +
				"alias_of = \"openrouter/google/gemini-3-pro-image\"\n" +
				"reasoning_controls = [\"effort\"]\n",
			ref:       "google/img-glob-alias",
			wantShape: "level",
		},
		{
			name: "cross-protocol alias of toggle-only target with ladder yields no shape",
			env:  map[string]string{geminiKey: "k", openRouter: "k"},
			config: "[providers.google.models.or-25flash]\n" +
				"alias_of = \"openrouter/google/gemini-2.5-flash\"\n",
			ref:              "google/or-25flash",
			wantShape:        "nil",
			targetRef:        "openrouter/google/gemini-2.5-flash",
			targetNotDerived: true,
		},
		{
			name: "google alias never inherits an anthropic adaptive shape",
			env:  map[string]string{geminiKey: "k", "ANTHROPIC_API_KEY": "k"},
			config: "[providers.google.models.an-alias]\n" +
				"alias_of = \"anthropic/claude-opus-4-7\"\n",
			ref:             "google/an-alias",
			wantProtocol:    ProtocolGoogle,
			wantShape:       "nil",
			targetRef:       "anthropic/claude-opus-4-7",
			wantTargetProto: ProtocolAnthropic,
			wantTargetShape: "adaptive",
		},
		{
			name: "same-provider alias inherits a target row's protocol shape",
			env:  map[string]string{openRouter: "k"},
			config: "[providers.openrouter.models.\"google/gemini-3.1-pro-preview\"]\n" +
				"protocol = \"google\"\n" +
				"[providers.openrouter.models.gemini-via-google]\n" +
				"alias_of = \"google/gemini-3.1-pro-preview\"\n",
			ref:             "openrouter/gemini-via-google",
			wantProtocol:    ProtocolGoogle,
			wantShape:       "level",
			targetRef:       "openrouter/google/gemini-3.1-pro-preview",
			wantTargetProto: ProtocolGoogle,
			wantTargetShape: "level",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := fixtureLoad(t, tc.env, tc.config)
			if tc.targetRef != "" {
				target := mustResolve(t, r, tc.targetRef)
				if tc.wantTargetProto != "" && target.Protocol != tc.wantTargetProto {
					t.Fatalf("target protocol = %s, want %s", target.Protocol, tc.wantTargetProto)
				}
				if tc.wantTargetShape != "" && shapeLabel(target.Caps.ThinkingShape) != tc.wantTargetShape {
					t.Fatalf("target shape = %s, want %s", shapeLabel(target.Caps.ThinkingShape), tc.wantTargetShape)
				}
				if tc.wantTargetCtrls != "" && target.Provenance["ReasoningControls"] != tc.wantTargetCtrls {
					t.Fatalf("target reasoning controls provenance = %q, want %q", target.Provenance["ReasoningControls"], tc.wantTargetCtrls)
				}
				if tc.targetNotDerived && target.Provenance["ReasoningControls"] == "derived" {
					t.Fatalf("target reasoning controls = %q, want recorded", target.Provenance["ReasoningControls"])
				}
			}
			alias := mustResolve(t, r, tc.ref)
			if tc.wantProtocol != "" && alias.Protocol != tc.wantProtocol {
				t.Fatalf("alias protocol = %s, want %s", alias.Protocol, tc.wantProtocol)
			}
			if got := shapeLabel(alias.Caps.ThinkingShape); got != tc.wantShape {
				t.Fatalf("alias shape = %s, want %s", got, tc.wantShape)
			}
		})
	}
}

// A cross-protocol alias carries no shape verdict — its target resolved under
// a protocol that has none — so it derives from the catalog controls it
// inherited, exactly like a directly named row (roborev round 4).
func TestResolve_CrossProtocolAliasDerivesShape(t *testing.T) {
	t.Parallel()
	// The openai-chat target carries no shape of its own, and its catalog
	// row records only budget_tokens — under Interactions (which has no budget
	// shape), the alias derives no shape without effort evidence.
	r := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k", "OPENROUTER_API_KEY": "k"}, "[providers.google.models.or-pro]\nalias_of = \"openrouter/google/gemini-2.5-pro\"\n")
	target := mustResolve(t, r, "openrouter/google/gemini-2.5-pro")
	if target.Protocol != ProtocolOpenAIChat || target.Caps.ThinkingShape != nil {
		t.Fatalf("the openai-chat target carries no shape: %+v", target.Caps.ThinkingShape)
	}
	alias := mustResolve(t, r, "google/or-pro")
	if alias.Protocol != ProtocolGoogle {
		t.Fatalf("alias protocol = %s", alias.Protocol)
	}
	if alias.Caps.ThinkingShape != nil {
		t.Fatalf("cross-protocol alias with budget_tokens only must derive no shape on Interactions: %+v", *alias.Caps.ThinkingShape)
	}

	// A cross-protocol target whose effort control its own derivation
	// invented — empty catalog reasoning_options — is not evidence either:
	// the alias must not derive a level from it (roborev round 5).
	r2 := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k", "OPENROUTER_API_KEY": "k"}, "[providers.google.models.img-alias]\nalias_of = \"openrouter/google/gemini-3-pro-image\"\n")
	target = mustResolve(t, r2, "openrouter/google/gemini-3-pro-image")
	if target.Provenance["ReasoningControls"] != "derived" {
		t.Fatalf("the target's effort control must be derived, not recorded: %v", target.Provenance)
	}
	alias = mustResolve(t, r2, "google/img-alias")
	if alias.Caps.ThinkingShape != nil {
		t.Fatalf("alias of a derived-controls target must derive no shape, got %v", *alias.Caps.ThinkingShape)
	}

	// A same-protocol alias whose own config changes the controls also
	// invalidates the target's inherited shape: overriding a level-shaped
	// target with budget-only controls drops level (no budget shape on Interactions)
	// (roborev round 11).
	r8 := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k"}, "[providers.google.models.level-to-budget]\nalias_of = \"gemini-3.1-pro-preview\"\nreasoning_controls = [\"budget_tokens\"]\n")
	alias = mustResolve(t, r8, "google/level-to-budget")
	if alias.Caps.ThinkingShape != nil {
		t.Fatalf("alias overriding level to budget_tokens must derive no shape on Interactions: %+v", *alias.Caps.ThinkingShape)
	}

	// An explicit thinking_shape on the alias always wins over both
	// inheritance and derivation.
	r9 := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k"}, "[providers.google.models.explicit-budget]\nalias_of = \"gemini-3.1-pro-preview\"\nthinking_shape = \"budget\"\n")
	alias = mustResolve(t, r9, "google/explicit-budget")
	if alias.Caps.ThinkingShape == nil || *alias.Caps.ThinkingShape != "budget" {
		t.Fatalf("explicit thinking_shape must win: %+v", alias.Caps.ThinkingShape)
	}

	// A cross-protocol alias of a target whose catalog recorded the effort
	// control still derives no shape: the evidence belongs to the target's
	// protocol, and a third-party gateway may record effort for a
	// budget-shaped model (roborev round 9).
	r3 := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k", "OPENROUTER_API_KEY": "k"}, "[providers.google.models.or-31pro]\nalias_of = \"openrouter/google/gemini-3.1-pro-preview\"\n")
	target = mustResolve(t, r3, "openrouter/google/gemini-3.1-pro-preview")
	if target.Provenance["ReasoningControls"] != "snapshot/row" {
		t.Fatalf("the target's effort control must be catalog-recorded: %v", target.Provenance)
	}
	alias = mustResolve(t, r3, "google/or-31pro")
	if alias.Caps.ThinkingShape != nil {
		t.Fatalf("cross-protocol alias must not derive a shape from inherited controls, got %v", *alias.Caps.ThinkingShape)
	}

	// An alias whose own config supplies the effort control and a ladder
	// re-establishes evidence: the inherited derived-controls fact must not
	// suppress the level the alias's own layers vouch for.
	r4 := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k", "OPENROUTER_API_KEY": "k"}, "[providers.google.models.img-explicit]\nalias_of = \"openrouter/google/gemini-3-pro-image\"\nreasoning_controls = [\"effort\"]\neffort_values = [\"low\", \"high\"]\n")
	alias = mustResolve(t, r4, "google/img-explicit")
	if alias.Caps.ThinkingShape == nil || *alias.Caps.ThinkingShape != "level" {
		t.Fatalf("an alias with its own recorded controls must derive level: %+v", alias.Caps.ThinkingShape)
	}

	// A transport override on a same-protocol alias does not change the
	// protocol, so the shape inherits normally. The reviewer's stated
	// scenario (transport override blocking protocol inheritance) requires
	// a cross-protocol pair; that case is covered above.
	r5 := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k"}, "[providers.google.models.gemini-transport-alias]\nalias_of = \"gemini-3.1-pro-preview\"\ntransport = \"vertex-gemini\"\n")
	alias = mustResolve(t, r5, "google/gemini-transport-alias")
	if alias.Protocol != ProtocolGoogle {
		t.Fatalf("alias protocol = %s", alias.Protocol)
	}
	if alias.Caps.ThinkingShape == nil || *alias.Caps.ThinkingShape != "level" {
		t.Fatalf("a same-protocol alias with a transport override still inherits the shape: %+v", alias.Caps.ThinkingShape)
	}

	// Controls supplied through a config glob on the alias's own row count as
	// evidence: the alias's own layer restated them (roborev round 8).
	r6 := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k", "OPENROUTER_API_KEY": "k"}, "[providers.google.models.img-glob-alias]\nalias_of = \"openrouter/google/gemini-3-pro-image\"\nreasoning_controls = [\"effort\"]\n")
	alias = mustResolve(t, r6, "google/img-glob-alias")
	if alias.Caps.ThinkingShape == nil || *alias.Caps.ThinkingShape != "level" {
		t.Fatalf("alias with its own config controls must derive level: %+v", alias.Caps.ThinkingShape)
	}

	// A cross-protocol alias whose target records toggle-only controls but
	// carries an effort ladder must not derive a level: the pass-through
	// appends effort for the ladder, but that invented control is not
	// evidence (roborev round 12). The target is openrouter's
	// gemini-2.5-flash: toggle-only controls with a budget-shaped model.
	r10 := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k", "OPENROUTER_API_KEY": "k"}, "[providers.google.models.or-25flash]\nalias_of = \"openrouter/google/gemini-2.5-flash\"\n")
	target = mustResolve(t, r10, "openrouter/google/gemini-2.5-flash")
	if target.Provenance["ReasoningControls"] == "derived" {
		t.Fatalf("the target's toggle control must be recorded: %v", target.Provenance)
	}
	alias = mustResolve(t, r10, "google/or-25flash")
	if alias.Caps.ThinkingShape != nil {
		t.Fatalf("alias of a toggle-only target with an inherited ladder must derive no shape, got %v", *alias.Caps.ThinkingShape)
	}
}

// A shape verdict is protocol-specific: a cross-protocol target's shape is
// never inherited, because the alias's protocol reads it differently — a
// google row handed anthropic's derived "budget" would emit a thinkingBudget
// no catalog evidence vouches for (roborev round 6).
func TestResolve_CrossProtocolAliasNeverInheritsShape(t *testing.T) {
	t.Parallel()
	// The anthropic target derives "budget" from its cataloged
	// budget_tokens control; a google alias of it must not inherit that
	// verdict — the shape belongs to the target's protocol.
	// The anthropic provider's own row derives "adaptive" from its cataloged
	// effort control; a google alias of it must not inherit that verdict —
	// the shape belongs to the target's protocol.
	r := fixtureLoad(t, map[string]string{"GEMINI_API_KEY": "k", "ANTHROPIC_API_KEY": "k"}, "[providers.google.models.an-alias]\nalias_of = \"anthropic/claude-opus-4-7\"\n")
	target := mustResolve(t, r, "anthropic/claude-opus-4-7")
	if target.Protocol != ProtocolAnthropic || target.Caps.ThinkingShape == nil || *target.Caps.ThinkingShape != "adaptive" {
		t.Fatalf("the anthropic target must derive adaptive: %+v", target.Caps.ThinkingShape)
	}
	alias := mustResolve(t, r, "google/an-alias")
	if alias.Protocol != ProtocolGoogle {
		t.Fatalf("alias protocol = %s", alias.Protocol)
	}
	if alias.Caps.ThinkingShape != nil {
		t.Fatalf("a google alias must not inherit an anthropic shape, got %v", *alias.Caps.ThinkingShape)
	}
}

// A same-provider alias whose target row overrides the provider's protocol
// inherits the target's shape: the alias resolves as the target's protocol,
// so the verdict is already settled for it (roborev round 7).
func TestResolve_AliasInheritsTargetProtocolShape(t *testing.T) {
	t.Parallel()
	// openrouter defaults to openai-chat; the target row overrides to
	// google. The alias must inherit the target's derived google shape, not
	// discard it by comparing against the provider default.
	r := fixtureLoad(t, map[string]string{"OPENROUTER_API_KEY": "k"}, "[providers.openrouter.models.\"google/gemini-3.1-pro-preview\"]\nprotocol = \"google\"\n[providers.openrouter.models.gemini-via-google]\nalias_of = \"google/gemini-3.1-pro-preview\"\n")
	target := mustResolve(t, r, "openrouter/google/gemini-3.1-pro-preview")
	if target.Protocol != ProtocolGoogle || target.Caps.ThinkingShape == nil || *target.Caps.ThinkingShape != "level" {
		t.Fatalf("the google-protocol target must derive level: %+v", target.Caps.ThinkingShape)
	}
	alias := mustResolve(t, r, "openrouter/gemini-via-google")
	if alias.Protocol != ProtocolGoogle {
		t.Fatalf("alias protocol = %s", alias.Protocol)
	}
	if alias.Caps.ThinkingShape == nil || *alias.Caps.ThinkingShape != "level" {
		t.Fatalf("alias must inherit the target's google shape: %+v", alias.Caps.ThinkingShape)
	}
}

// TestResolve_Opus45OneMStillBeta pins Opus 4.5's [1m] rows as beta-gated,
// unlike Sonnet 4.5's [1m] rows above (TestResolve_AliasSeeding), which
// became plain GA aliases. Live evidence against api.anthropic.com on
// 2026-08-31 showed GET /v1/models still reporting a 200k context window
// for Opus 4.5 both with and without the context-1m beta header (unlike
// Sonnet 4.5, which flipped to 1M both ways), so the overlay
// (data/providers_overlay.toml) deliberately keeps both Opus [1m] rows'
// own context_window = 1000000 override and their anthropic-beta header,
// rather than folding the window onto the base row as a pure alias. A
// future edit that flips Opus 4.5 to GA must fail this test until someone
// deliberately updates it.
func TestResolve_Opus45OneMStillBeta(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "")
	for _, tc := range []struct{ ref, wantWireID string }{
		{"anthropic/claude-opus-4-5[1m]", "claude-opus-4-5"},
		{"anthropic/claude-opus-4-5-20251101[1m]", "claude-opus-4-5-20251101"},
	} {
		res := mustResolve(t, r, tc.ref)
		if res.WireID != tc.wantWireID {
			t.Fatalf("%s: WireID = %q, want %q", tc.ref, res.WireID, tc.wantWireID)
		}
		// The window is the row's own curated override, not an alias fold
		// (contrast Sonnet's now-GA rows, whose ContextWindow provenance is
		// "alias" per TestResolve_AliasSeeding).
		if res.Caps.ContextWindow == nil || *res.Caps.ContextWindow != 1000000 || res.Provenance["ContextWindow"] != "overlay/row" {
			t.Fatalf("%s: ContextWindow = %v, provenance %q", tc.ref, res.Caps.ContextWindow, res.Provenance["ContextWindow"])
		}
		if res.Headers["anthropic-beta"] != "context-1m-2025-08-07" {
			t.Fatalf("%s: anthropic-beta header = %q, want the beta still gating this window", tc.ref, res.Headers["anthropic-beta"])
		}
	}
}

func TestResolve_TransportAssembly(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "global", "AWS_REGION": "us-east-1"}, "")
	res := mustResolve(t, r, "google-vertex-anthropic/claude-opus-5")
	if res.Transport.BaseURL != "https://aiplatform.googleapis.com/v1/projects/p/locations/global" || res.Transport.Endpoint != "/publishers/anthropic/models/{model}:rawPredict" || res.Transport.StreamEndpoint != "/publishers/anthropic/models/{model}:streamRawPredict" || res.Transport.Body["anthropic_version"] != "vertex-2023-10-16" || res.Transport.ModelsEndpoint != EndpointUnsupported {
		t.Fatalf("vertex anthropic: %+v", res.Transport)
	}
	if res := mustResolve(t, r, "google-vertex/gemini-3.8-flash"); res.Transport.Endpoint != "/interactions" || res.Transport.StreamEndpoint != "/interactions" || res.Transport.CountTokensEndpoint != EndpointUnsupported || res.Protocol != ProtocolGoogle {
		t.Fatalf("vertex gemini: %+v", res.Transport)
	}
	// Test VertexSupportsGeminiModel filtering rules directly.
	for id, want := range map[string]bool{
		"gemini-1.5-pro-002":     false,
		"gemini-2.5-flash":       false,
		"gemini-2.5-pro":         false,
		"gemini-2.5-flash-lite":  false,
		"gemini-3-flash-preview": false,
		"gemini-3-pro-preview":   false,
		"gemini-3.1-pro-preview": true,
		"gemini-3.1-flash-lite":  true,
		"gemini-3.5-flash":       true,
		"gemini-3.8-flash":       true,
		"gemini-4-neon":          true,
		"gemini-omni-1.2-flash":  true,
	} {
		if got := VertexSupportsGeminiModel(id); got != want {
			t.Errorf("VertexSupportsGeminiModel(%q) = %v, want %v", id, got, want)
		}
	}
	if res := mustResolve(t, r, "google-vertex/claude-opus-5"); res.Transport.Endpoint != "/publishers/anthropic/models/{model}:rawPredict" || res.Protocol != ProtocolAnthropic {
		t.Fatalf("vertex claude under google-vertex: %+v", res.Transport)
	}
	if res := mustResolve(t, r, "openai/gpt-5.5"); res.Transport.Endpoint != "/responses" || res.Transport.StreamEndpoint != "/responses" || res.Transport.ModelsEndpoint != "/models" || res.Transport.CountTokensEndpoint != "/responses/input_tokens" || res.Transport.BaseURL != "https://api.openai.com/v1" {
		t.Fatalf("openai: %+v", res.Transport)
	}
	if res := mustResolve(t, r, "groq/llama-3.3-70b-versatile"); res.Transport.Endpoint != "/chat/completions" || res.Transport.CountTokensEndpoint != EndpointUnsupported || res.Transport.BaseURL != "https://api.groq.com/openai/v1" {
		t.Fatalf("groq: %+v", res.Transport)
	}
	res = mustResolve(t, r, "amazon-bedrock/openai.gpt-5.5")
	if res.Transport.BaseURL != "https://bedrock-mantle.us-east-1.api.aws/openai/v1" || res.Transport.Auth != AuthBearer || res.Transport.Endpoint != "/responses" || res.Caps.StructuredOutput == nil || !*res.Caps.StructuredOutput {
		t.Fatalf("mantle: %+v %v", res.Transport, res.Caps.StructuredOutput)
	}
	res = mustResolve(t, r, "amazon-bedrock/anthropic.claude-sonnet-5")
	if *res.Caps.StructuredOutput || *res.Caps.WebSearch || *res.Caps.ThinkingDisplay != "summarized" || res.Transport.BaseURL != "https://bedrock-mantle.us-east-1.api.aws/anthropic/v1" || res.Transport.AuthHeader != "x-api-key" {
		t.Fatalf("bedrock claude: %+v", res)
	}
	res = mustResolve(t, r, "amazon-bedrock/anthropic.claude-new-model")
	if !hasWarning(res, "model not in catalog") || *res.Caps.StructuredOutput || *res.Caps.ThinkingShape != "adaptive" || res.Surface != SurfaceAnthropic {
		t.Fatalf("bedrock synthesized: %+v", res)
	}
	r = fixtureLoad(t, nil, "")
	res = mustResolve(t, r, "azure/gpt-5.5")
	if !strings.Contains(res.Transport.BaseURL, "{AZURE_RESOURCE_NAME}") || !hasWarning(res, "unresolved variable AZURE_RESOURCE_NAME") || !hasWarning(res, "no credential") {
		t.Fatalf("azure without vars: %+v", res)
	}
	r = fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"}, "")
	if res := mustResolve(t, r, "google-vertex-anthropic/claude-opus-5"); !hasWarning(res, "regional") || res.Transport.BaseURL != "https://europe-west1-aiplatform.googleapis.com/v1/projects/p/locations/europe-west1" {
		t.Fatalf("regional vertex: %+v", res)
	}
	if res := mustResolve(t, r, "google-vertex-anthropic/claude-sonnet-4-6"); hasWarning(res, "regional") {
		t.Fatal("Sonnet 4.6 and earlier are fine on regional endpoints")
	}
	if res := mustResolve(t, r, "google-vertex/gemini-3.5-flash"); !hasWarning(res, "regional") || !hasWarning(res, "/interactions") {
		t.Fatalf("regional vertex gemini: %+v", res)
	}
	if res := mustResolve(t, r, "google-vertex/gemini-2.5-flash"); !hasWarning(res, "regional") {
		t.Fatalf("every ProtocolGoogle model on a regional Vertex endpoint must warn (Interactions rejects single-region): %+v", res.Warnings)
	}
	// Pre-Gemini-3 and unsupported 3.0 preview rows on google-vertex are hidden in the catalog.
	if res := mustResolve(t, r, "google-vertex/gemini-2.5-flash"); !res.Model.Hidden {
		t.Fatal("google-vertex/gemini-2.5-flash must be hidden in catalog")
	}
	if res := mustResolve(t, r, "google-vertex/gemini-3-flash-preview"); !res.Model.Hidden {
		t.Fatal("google-vertex/gemini-3-flash-preview must be hidden in catalog")
	}
	// The warning is about the location the URL was built with: an instance
	// whose own base_url carries no location placeholder reaches no regional
	// endpoint, whatever the environment says.
	r = fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"},
		"[providers.gw]\nbase = \"google-vertex-anthropic\"\nbase_url = \"https://gw.example.test/v1\"\n")
	if res := mustResolve(t, r, "gw/claude-opus-5"); hasWarning(res, "regional") || res.Transport.BaseURL != "https://gw.example.test/v1" {
		t.Fatalf("literal base_url must not warn about a location it does not use: %+v", res)
	}
	// A template that names only the host still reaches the regional endpoint:
	// the vertex-location rule derives the host from the location, so the
	// location counts as used, is exposed, and is warned about.
	r = fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"},
		"[providers.hostonly]\nbase = \"google-vertex-anthropic\"\nbase_url = \"{GOOGLE_VERTEX_HOST}/v1/custom\"\n")
	if res := mustResolve(t, r, "hostonly/claude-opus-5"); !hasWarning(res, "regional") || res.Transport.BaseURL != "https://europe-west1-aiplatform.googleapis.com/v1/custom" || res.Transport.Vars["GOOGLE_VERTEX_LOCATION"] != "europe-west1" {
		t.Fatalf("host derived from the location must warn and expose the location: %+v", res)
	}
	if res := mustResolve(t, r, "hostonly/claude-opus-5"); !res.HostDerivedByRule {
		t.Fatal("a base URL that reads {GOOGLE_VERTEX_HOST} the rule derived from is derived provenance")
	}
	// A row's own literal base_url replaces the provider template, so the
	// provider template's location is neither used nor exposed nor warned about.
	r = fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"},
		"[providers.rowgw]\nbase = \"google-vertex-anthropic\"\n[providers.rowgw.models.\"claude-opus-5\"]\nbase_url = \"https://gw.example.test/v1\"\n")
	if res := mustResolve(t, r, "rowgw/claude-opus-5"); hasWarning(res, "regional") || res.Transport.BaseURL != "https://gw.example.test/v1" || res.Transport.Vars["GOOGLE_VERTEX_LOCATION"] != "" {
		t.Fatalf("row base_url must not use, expose, or warn about the provider template's location: %+v", res)
	}
	// A host supplied directly (an instance var) is used as-is: the rule
	// derives nothing from the location, so the location is neither exposed
	// nor warned about.
	r = fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"},
		"[providers.directhost]\nbase = \"google-vertex-anthropic\"\nbase_url = \"{GOOGLE_VERTEX_HOST}/v1/custom\"\n[providers.directhost.vars]\nGOOGLE_VERTEX_HOST = \"https://gw.example.test\"\n")
	if res := mustResolve(t, r, "directhost/claude-opus-5"); hasWarning(res, "regional") || res.Transport.BaseURL != "https://gw.example.test/v1/custom" || res.Transport.Vars["GOOGLE_VERTEX_LOCATION"] != "" {
		t.Fatalf("a directly supplied host must not expose or warn about the location: %+v", res)
	}
	if res := mustResolve(t, r, "directhost/claude-opus-5"); res.HostDerivedByRule {
		t.Fatal("a supplied host is not a derived authority")
	}
	// A host supplied directly is used as-is even when the URL still reads the
	// location into its path: the request reaches the supplied host, not the
	// location-derived endpoint, so neither the warning nor a 404 remedy may
	// claim the location is the problem.
	r = fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"},
		"[providers.gateway]\nbase = \"google-vertex-anthropic\"\nbase_url = \"{GOOGLE_VERTEX_HOST}/v1/projects/{GOOGLE_VERTEX_PROJECT}/locations/{GOOGLE_VERTEX_LOCATION}\"\n[providers.gateway.vars]\nGOOGLE_VERTEX_HOST = \"https://gw.example.test\"\n")
	if res := mustResolve(t, r, "gateway/claude-opus-5"); hasWarning(res, "regional") || res.Transport.BaseURL != "https://gw.example.test/v1/projects/p/locations/europe-west1" || res.Transport.Vars["GOOGLE_VERTEX_LOCATION"] != "europe-west1" || res.Transport.Vars["GOOGLE_VERTEX_HOST"] != "https://gw.example.test" {
		t.Fatalf("a directly supplied host must keep the path location without the regional warning: %+v", res)
	}
}

// TestResolve_VertexLocationDerivedHost pins the boundary of the vertex
// location host rule: only a base URL whose authority is the
// {GOOGLE_VERTEX_HOST} the rule derives from a valid location counts as
// derived. A literal host, a supplied host (even naming the derived host),
// a placeholder outside the authority, and a refused location derive
// nothing and produce no regional warning.
func TestResolve_VertexLocationDerivedHost(t *testing.T) {
	t.Parallel()
	validEnv := map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"}
	cases := []struct {
		name             string
		env              map[string]string
		config           string
		ref              string
		wantBaseURL      string
		wantRegionalWarn bool
		wantInvalidWarn  bool
		wantHostDerived  bool
	}{
		{
			name: "literal host with location path derives nothing",
			env:  validEnv,
			config: "[providers.gwpath]\n" +
				"base = \"google-vertex-anthropic\"\n" +
				"base_url = \"https://gw.example.test/v1/projects/{GOOGLE_VERTEX_PROJECT}/locations/{GOOGLE_VERTEX_LOCATION}\"\n",
			ref:         "gwpath/claude-opus-5",
			wantBaseURL: "https://gw.example.test/v1/projects/p/locations/europe-west1",
		},
		{
			name: "directly supplied host naming the derived host derives nothing",
			env:  validEnv,
			config: "[providers.gwproxy]\n" +
				"base = \"google-vertex-anthropic\"\n" +
				"base_url = \"{GOOGLE_VERTEX_HOST}/v1/projects/{GOOGLE_VERTEX_PROJECT}/locations/{GOOGLE_VERTEX_LOCATION}\"\n" +
				"[providers.gwproxy.vars]\n" +
				"GOOGLE_VERTEX_HOST = \"https://europe-west1-aiplatform.googleapis.com/proxy\"\n",
			ref:         "gwproxy/claude-opus-5",
			wantBaseURL: "https://europe-west1-aiplatform.googleapis.com/proxy/v1/projects/p/locations/europe-west1",
		},
		{
			name: "literal canonical host with path prefix derives nothing",
			env:  validEnv,
			config: "[providers.literalcanon]\n" +
				"base = \"google-vertex-anthropic\"\n" +
				"base_url = \"https://europe-west1-aiplatform.googleapis.com/proxy/v1/projects/{GOOGLE_VERTEX_PROJECT}/locations/{GOOGLE_VERTEX_LOCATION}\"\n",
			ref:         "literalcanon/claude-opus-5",
			wantBaseURL: "https://europe-west1-aiplatform.googleapis.com/proxy/v1/projects/p/locations/europe-west1",
		},
		{
			name: "host placeholder outside the authority derives nothing",
			env:  validEnv,
			config: "[providers.pathhost]\n" +
				"base = \"google-vertex-anthropic\"\n" +
				"base_url = \"https://gateway.example/{GOOGLE_VERTEX_HOST}/v1\"\n",
			ref: "pathhost/claude-opus-5",
		},
		{
			name:            "invalid location derives nothing and warns",
			env:             map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe_west1"},
			ref:             "google-vertex-anthropic/claude-opus-5",
			wantInvalidWarn: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := fixtureLoad(t, tc.env, tc.config)
			res := mustResolve(t, r, tc.ref)
			if tc.wantBaseURL != "" && res.Transport.BaseURL != tc.wantBaseURL {
				t.Fatalf("base URL = %q, want %q", res.Transport.BaseURL, tc.wantBaseURL)
			}
			if got := hasWarning(res, "regional"); got != tc.wantRegionalWarn {
				t.Fatalf("regional warning = %v, want %v: %v", got, tc.wantRegionalWarn, res.Warnings)
			}
			if got := hasWarning(res, "invalid GOOGLE_VERTEX_LOCATION"); got != tc.wantInvalidWarn {
				t.Fatalf("invalid-location warning = %v, want %v: %v", got, tc.wantInvalidWarn, res.Warnings)
			}
			if res.HostDerivedByRule != tc.wantHostDerived {
				t.Fatalf("HostDerivedByRule = %v, want %v", res.HostDerivedByRule, tc.wantHostDerived)
			}
		})
	}
}

// A base URL with a literal host reaches that host even when its path reads
// the location: the vertex-location rule produced nothing here, so the
// location is not the endpoint's problem and must not be warned about. The
// rule only owns the authority it derives from the location.
func TestResolve_LiteralHostWithLocationPathDoesNotWarn(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"},
		"[providers.gwpath]\nbase = \"google-vertex-anthropic\"\nbase_url = \"https://gw.example.test/v1/projects/{GOOGLE_VERTEX_PROJECT}/locations/{GOOGLE_VERTEX_LOCATION}\"\n")
	res := mustResolve(t, r, "gwpath/claude-opus-5")
	if res.Transport.BaseURL != "https://gw.example.test/v1/projects/p/locations/europe-west1" {
		t.Fatalf("base URL = %q", res.Transport.BaseURL)
	}
	if hasWarning(res, "regional") {
		t.Fatalf("a literal host must not be warned about a location it only reads into its path: %+v", res.Warnings)
	}
}

// A GOOGLE_VERTEX_HOST supplied directly is the authority the user chose, even
// when it names the location's own host: a path prefix puts something else in
// front of the regional endpoint, so the rule's route is not the one taken and
// the location is not what the request reaches.
func TestResolve_DirectHostWithPathPrefixDoesNotWarn(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"},
		"[providers.gwproxy]\nbase = \"google-vertex-anthropic\"\nbase_url = \"{GOOGLE_VERTEX_HOST}/v1/projects/{GOOGLE_VERTEX_PROJECT}/locations/{GOOGLE_VERTEX_LOCATION}\"\n[providers.gwproxy.vars]\nGOOGLE_VERTEX_HOST = \"https://europe-west1-aiplatform.googleapis.com/proxy\"\n")
	res := mustResolve(t, r, "gwproxy/claude-opus-5")
	if res.Transport.BaseURL != "https://europe-west1-aiplatform.googleapis.com/proxy/v1/projects/p/locations/europe-west1" {
		t.Fatalf("base URL = %q", res.Transport.BaseURL)
	}
	if hasWarning(res, "regional") {
		t.Fatalf("a supplied host is not the rule's route even when it names the derived host: %+v", res.Warnings)
	}
	if res.HostDerivedByRule {
		t.Fatal("a supplied host is not a derived authority")
	}
}

// The derivation owns the authority it produces, not every URL that names the
// host it would produce: a literal base URL on the location's own host, with a
// path the rule did not build, is still the config's route.
func TestResolve_LiteralCanonicalHostWithPathPrefixDoesNotWarn(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"},
		"[providers.literalcanon]\nbase = \"google-vertex-anthropic\"\nbase_url = \"https://europe-west1-aiplatform.googleapis.com/proxy/v1/projects/{GOOGLE_VERTEX_PROJECT}/locations/{GOOGLE_VERTEX_LOCATION}\"\n")
	res := mustResolve(t, r, "literalcanon/claude-opus-5")
	if res.Transport.BaseURL != "https://europe-west1-aiplatform.googleapis.com/proxy/v1/projects/p/locations/europe-west1" {
		t.Fatalf("base URL = %q", res.Transport.BaseURL)
	}
	if hasWarning(res, "regional") || res.HostDerivedByRule {
		t.Fatalf("a literal base URL derives nothing, whatever host it names: %+v", res)
	}
}

// A family pattern covers the ids in its family, at a boundary: "gemini-3"
// covers gemini-3.8-flash and gemini-3-pro-preview, but a longer number is a
// different family, not a longer member of this one.
func TestVertexGlobalOnlyMatchesAtAnIDBoundary(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"gemini-3", "gemini-3.8-flash", "gemini-3-pro-preview", "gemini-3-flash-preview", "claude-opus-5", "claude-opus-5@20251101"} {
		if !IsVertexGlobalOnly(id) {
			t.Errorf("%q is global-only", id)
		}
	}
	for _, id := range []string{"", "gemini-30", "gemini-31-flash", "gemini-3x", "claude-opus-50", "claude-sonnet-4-6"} {
		if IsVertexGlobalOnly(id) {
			t.Errorf("%q is not global-only", id)
		}
	}
}

// The rule makes the authority, so a {GOOGLE_VERTEX_HOST} the template reads
// anywhere else — a path or query segment — derives nothing: the request goes
// where the template's own authority sends it.
func TestResolve_HostPlaceholderOutsideTheAuthorityDoesNotWarn(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe-west1"},
		"[providers.pathhost]\nbase = \"google-vertex-anthropic\"\nbase_url = \"https://gateway.example/{GOOGLE_VERTEX_HOST}/v1\"\n")
	res := mustResolve(t, r, "pathhost/claude-opus-5")
	if hasWarning(res, "regional") || res.HostDerivedByRule {
		t.Fatalf("a host placeholder in the path is not a derived authority: %+v", res)
	}
}

// A location the rule refuses derives nothing: the resolver says what is wrong
// with the location instead of claiming a regional endpoint was reached.
func TestResolve_InvalidLocationDoesNotWarnRegionally(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"GOOGLE_VERTEX_PROJECT": "p", "GOOGLE_VERTEX_LOCATION": "europe_west1"}, "")
	res := mustResolve(t, r, "google-vertex-anthropic/claude-opus-5")
	if !hasWarning(res, "invalid GOOGLE_VERTEX_LOCATION") {
		t.Fatalf("an invalid location must be reported as such: %+v", res.Warnings)
	}
	if hasWarning(res, "regional") || res.HostDerivedByRule {
		t.Fatalf("a refused location derives no endpoint: %+v", res)
	}
}

func TestResolve_HeadersAndCredential(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"OPENAI_API_KEY": "sk", "OPENAI_ORG_ID": "org-1"}, "")
	res := mustResolve(t, r, "openai/gpt-5.5")
	if res.Headers["OpenAI-Organization"] != "org-1" || res.Credential != (Credential{Value: "sk", Source: "env:OPENAI_API_KEY"}) || hasWarning(res, "no credential") {
		t.Fatalf("openai: %+v %+v", res.Headers, res.Credential)
	}
	if _, ok := res.Headers["OpenAI-Project"]; ok {
		t.Fatal("an unset $VAR drops the header")
	}
	r = fixtureLoad(t, nil, "")
	res = mustResolve(t, r, "openai/gpt-5.5")
	if res.Credential.Source != "none" || !hasWarning(res, "no credential") {
		t.Fatalf("credential-less resolve must succeed with a warning: %+v", res.Credential)
	}
	res = mustResolve(t, r, "kimi-for-coding/k3")
	if res.Headers["User-Agent"] != "claude-cli/2.1.177 (external, cli)" || res.Surface != SurfaceAnthropic || *res.Caps.ThinkingShape != "budget+effort" {
		t.Fatalf("kimi k3: %+v", res)
	}
	res = mustResolve(t, r, "minimax/MiniMax-M3")
	if *res.Caps.ThinkingShape != "budget" || res.Surface != SurfaceAnthropic || res.ModelID != "MiniMax-M3" {
		t.Fatalf("minimax: %+v", res)
	}
	r = fixtureLoad(t, map[string]string{"PORTKEY_KEY": "pk"}, "[providers.gw]\nbase = \"openai\"\nbase_url = \"https://gw/v1\"\ncredential_headers = { \"Authorization\" = \"Bearer $PORTKEY_KEY\", \"X-Portkey-Key\" = \"$PORTKEY_KEY\" }\n")
	res = mustResolve(t, r, "gw/gpt-5.5")
	if res.CredentialHeaders["X-Portkey-Key"] != "pk" || res.Credential.Value != "Bearer pk" || res.Credential.Source != "credential_headers" {
		t.Fatalf("credential headers: %+v %+v", res.CredentialHeaders, res.Credential)
	}
}

func TestResolve_CrossProtocolInstances(t *testing.T) {
	t.Parallel()
	cfg := `
[providers.work]
base = "openai"
protocol = "openai-chat"
base_url = "https://gw/v1"
[providers.orclaude]
base = "openrouter"
protocol = "anthropic"
[providers.orclaude.models."minimax/*"]
surface = "anthropic"
`
	r := fixtureLoad(t, map[string]string{"OPENROUTER_API_KEY": "or"}, cfg)
	res := mustResolve(t, r, "work/gpt-5.5")
	if res.Protocol != ProtocolOpenAIChat || res.Transport.Endpoint != "/chat/completions" || res.Transport.CountTokensEndpoint != EndpointUnsupported || res.Transport.Auth != AuthBearer {
		t.Fatalf("work: %+v", res.Transport)
	}
	if _, ok := res.Caps.Fields["include"]; ok {
		t.Fatal("responses-only keys must not leak onto a chat instance")
	}
	if res.Caps.Fields["store"] || !res.Caps.Fields["stream_options"] || *res.Caps.MaxTokensField != "max_completion_tokens" {
		t.Fatalf("work fields: %v max_tokens_field=%v", res.Caps.Fields, res.Caps.MaxTokensField)
	}
	res = mustResolve(t, r, "orclaude/minimax/minimax-m2.7")
	if res.Transport.Endpoint != "/messages" || res.Transport.BaseURL != "https://openrouter.ai/api/v1" || res.Credential.Source != "env:OPENROUTER_API_KEY" || res.Surface != SurfaceAnthropic || res.WireID != "minimax/minimax-m2.7" {
		t.Fatalf("orclaude: %+v", res)
	}
}

// A live roster can route a row over Messages while its provider's own wire
// is Chat. When an authored exact-model row puts that row back on Chat, the
// provider's Chat field table must apply: the field flags are judged against
// the protocol that finally wins, not the live route the replay passed
// through.
func TestResolve_ProviderFieldsFollowTheFinalChatProtocol(t *testing.T) {
	t.Parallel()
	cfg := `
[providers.gw]
base = "openai"
protocol = "openai-chat"
base_url = "https://gw.example.test/v1"
[providers.gw.fields]
stream_options = false
[providers.gw.models."claude-live"]
protocol = "openai-chat"
`
	r := fixtureLoad(t, nil, cfg)
	r.ApplyLive("gw", []Model{{
		ID:       "claude-live",
		Protocol: ProtocolAnthropic,
		Transport: &Transport{
			Endpoint:            "/v1/messages",
			StreamEndpoint:      "/v1/messages",
			CountTokensEndpoint: EndpointUnsupported,
		},
	}})

	res := mustResolve(t, r, "gw/claude-live")
	if res.Protocol != ProtocolOpenAIChat || res.Transport.Endpoint != "/chat/completions" {
		t.Fatalf("authored override must keep the Chat route: protocol=%q endpoint=%q", res.Protocol, res.Transport.Endpoint)
	}
	if v, ok := res.Caps.Fields["stream_options"]; !ok || v {
		t.Fatalf("stream_options = %v (present %v), want the provider's false on the final Chat protocol", v, ok)
	}
	if res.Provenance["Fields.stream_options"] != LayerConfig+"/provider" {
		t.Fatalf("stream_options provenance = %q, want the config provider layer", res.Provenance["Fields.stream_options"])
	}
}

// Without an authored override the live row keeps its Messages route, and the
// provider's Chat field table must not leak onto it: the row starts from the
// Messages baseline instead.
func TestResolve_LiveMessagesRouteKeepsMessagesFields(t *testing.T) {
	t.Parallel()
	cfg := `
[providers.gw]
base = "openai"
protocol = "openai-chat"
base_url = "https://gw.example.test/v1"
[providers.gw.fields]
stream_options = false
[providers.gw.models."claude-live"]
surface = "anthropic"
`
	r := fixtureLoad(t, nil, cfg)
	r.ApplyLive("gw", []Model{{
		ID:       "claude-live",
		Protocol: ProtocolAnthropic,
		Transport: &Transport{
			Endpoint:            "/v1/messages",
			StreamEndpoint:      "/v1/messages",
			CountTokensEndpoint: EndpointUnsupported,
		},
	}})

	res := mustResolve(t, r, "gw/claude-live")
	if res.Protocol != ProtocolAnthropic || res.Transport.Endpoint != "/v1/messages" {
		t.Fatalf("live route must stay Messages: protocol=%q endpoint=%q", res.Protocol, res.Transport.Endpoint)
	}
	if _, ok := res.Caps.Fields["stream_options"]; ok {
		t.Fatal("the provider's Chat field table must not reach a Messages row")
	}
	if v, ok := res.Caps.Fields["stop_sequences"]; !ok || !v {
		t.Fatalf("stop_sequences = %v (present %v), want the Messages baseline", v, ok)
	}
}

// TestResolve_WebSearchEndpointGate pins WebSearch's first-party-endpoint
// gate: a platform-side capability, not a wire-protocol fact (spec §4.2
// says explicitly it is not one of the facts an alias imports), so it
// survives only on a record reaching its provider's own endpoint. This is
// the same family as spec §10's credential endpoint stop, but broader: an
// unused credential is merely wasted, while a hosted-tool definition the
// gateway does not implement fails the whole request, so this gate also
// catches a *_BASE_URL environment override that keeps the template
// (which credentials tolerate) and judges the resolved endpoint path
// (Endpoint/StreamEndpoint/CountTokensEndpoint), not just base_url. Each
// case's desc states the specific rule it pins.
func TestResolve_WebSearchEndpointGate(t *testing.T) {
	t.Parallel()
	cfg := `
[providers.bedrock]
base = "openai"
base_url = "https://bedrock-runtime.us-west-2.amazonaws.com/openai/v1"
api_key_env = ["OPENAI_API_KEY"]

[providers.same]
base = "openai"
base_url = "https://api.openai.com/v1"

[providers.optedin]
base = "openai"
base_url = "https://gw.example/v1"
web_search = true

[providers.optedout]
base = "anthropic"
base_url = "https://gw.example/v1"
web_search = false

[providers.vertex]
base = "google-vertex-anthropic"
[providers.vertex.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"

[providers.vertexgw]
base = "google-vertex-anthropic"
base_url = "https://vertex-gateway.example/v1"

[providers.rowdiverge]
base = "openai"
[providers.rowdiverge.models."gpt-5.5"]
base_url = "https://row-gateway.example/v1"

[providers.vertexrow]
base = "google-vertex-anthropic"
[providers.vertexrow.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
[providers.vertexrow.models."claude-opus-5"]
base_url = "https://row-gateway.example/v1"

[providers.vertexhostgw]
base = "google-vertex-anthropic"
[providers.vertexhostgw.vars]
"GOOGLE_VERTEX_HOST" = "https://vertex-gateway.example"
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"

[providers.vertexhostsame]
base = "google-vertex-anthropic"
[providers.vertexhostsame.vars]
"GOOGLE_VERTEX_HOST" = "https://aiplatform.googleapis.com"
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"

[providers.bedrockgw]
base = "amazon-bedrock"
base_url = "https://bedrock-gateway.example/v1"

[providers.endpointgw]
base = "openai"
endpoint = "/custom-endpoint"

[providers.streamendpointgw]
base = "openai"
stream_endpoint = "/custom-stream-endpoint"

[providers.counttokensendpointgw]
base = "openai"
count_tokens_endpoint = "/custom-count-endpoint"

[providers.endpointsame]
base = "openai"
endpoint = "/responses"

[providers.vertexclaude]
base = "google-vertex-web"
[providers.vertexclaude.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"

[providers.globgw]
base = "openai"
base_url = "https://glob-gateway.example/v1"
[providers.globgw.models."gpt-5*"]
web_search = true

[providers.rowoptedin]
base = "openai"
base_url = "https://gw.example/v1"
[providers.rowoptedin.models."gpt-5.5"]
web_search = true

[providers.vertexhostrule]
base = "google-vertex-anthropic"
host_rule = "ollama-host"
[providers.vertexhostrule.vars]
"GOOGLE_VERTEX_HOST" = "https://ollama-swap-gateway.example"
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"

[providers.vertexalias]
base = "google-vertex-web"
[providers.vertexalias.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
[providers.vertexalias.models."my-claude-alias"]
alias_of = "claude-opus-5"

[providers.vertexaliasgw]
base = "google-vertex-web"
base_url = "https://alias-gateway.example/v1"
[providers.vertexaliasgw.models."my-claude-alias"]
alias_of = "claude-opus-5"

[providers.vertexhostpath]
base = "google-vertex-anthropic"
[providers.vertexhostpath.vars]
"GOOGLE_VERTEX_HOST" = "https://aiplatform.googleapis.com/proxy"
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"

[providers.vertexhostport]
base = "google-vertex-anthropic"
[providers.vertexhostport.vars]
"GOOGLE_VERTEX_HOST" = "https://aiplatform.googleapis.com:8443"
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"

[providers.vertexhostuserinfo]
base = "google-vertex-anthropic"
[providers.vertexhostuserinfo.vars]
"GOOGLE_VERTEX_HOST" = "https://attacker@aiplatform.googleapis.com"
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
`
	r := fixtureLoad(t, map[string]string{"OPENAI_API_KEY": "k", "ANTHROPIC_API_KEY": "a"}, cfg, WithOverlay(overlayWith(`
[providers."google-vertex-web"]
base = "google-vertex"
web_search = true
`)))
	cases := []webSearchGateCase{
		{"bedrock/us.openai.gpt-5.6-luna", "false", true, "a literal base_url naming a different endpoint must not inherit web_search, and must land as an explicit false, not nil"},
		{"openai/gpt-5.5", "true", false, "openai itself, unmodified, must keep web_search"},
		{"same/gpt-5.5", "true", false, "copying the default base_url verbatim is not different (spec §10)"},
		{"optedin/gpt-5.5", "true", false, "an explicit web_search = true must still opt a proxy in, silently"},
		{"optedout/claude-opus-5", "false", false, "an explicit web_search = false at a genuinely diverged base_url is still the escape hatch, silently"},
		{"vertex/claude-opus-5", "true", false, "vertex keeps the template and supplies vars, so it inherits normally"},
		{"vertexgw/claude-opus-5", "false", true, "a literal base_url on a Vertex-based instance must not inherit web_search either - the vars-only carve-out must not swallow this"},
		{"rowdiverge/gpt-5.5", "false", true, "a model row's own divergent base_url must strip web_search even though the instance itself is first-party"},
		{"rowdiverge/gpt-5.6", "true", false, "a different model under the same first-party instance, with no row override, keeps web_search"},
		{"vertexrow/claude-opus-5", "false", true, "a model row's own divergent base_url strips web_search on the vars-only-carve-out family too"},
		{"vertexhostgw/claude-opus-5", "false", true, "overriding GOOGLE_VERTEX_HOST directly bypasses the location-derived host and must not be first-party"},
		{"vertexhostsame/claude-opus-5", "true", false, "a GOOGLE_VERTEX_HOST override that reproduces the location-derived host verbatim is not different"},
		{"endpointgw/gpt-5.5", "false", true, "a canonical base_url with a custom endpoint must strip web_search - the endpoint decides where the request lands too"},
		{"streamendpointgw/gpt-5.5", "false", true, "a canonical base_url with a custom stream_endpoint must strip web_search - streaming carries the same web_search tool"},
		{"counttokensendpointgw/gpt-5.5", "false", true, "a canonical base_url with a custom count_tokens_endpoint must strip web_search - count-tokens requests carry the same tools, unpruned"},
		{"endpointsame/gpt-5.5", "true", false, "an endpoint override that reproduces the protocol default verbatim is not different"},
		{"vertexclaude/claude-opus-5", "true", false, "a custom instance inheriting google-vertex resolves Claude through the curated vertex-anthropic row transport, which is first-party even though a row-less comparison would disagree"},
		{"globgw/gpt-5.5", "false", true, "a provider-scoped glob's web_search = true is not a deliberate per-instance/per-model opt-in and must not bypass the gate on a diverged instance"},
		{"rowoptedin/gpt-5.5", "true", false, "an exact-model web_search = true is a deliberate opt-in and must still win, even at a diverged base_url"},
		{"vertexhostrule/claude-opus-5", "false", true, "swapping host_rule away from vertex-location cannot silence the host-override check just by making it inspect the wrong rule"},
		{"vertexalias/my-claude-alias", "true", false, "a same-provider alias to a transport-bearing curated row is first-party, judged against the target's own canonical transport, not a row-less baseline"},
		{"vertexaliasgw/my-claude-alias", "false", true, "the same alias on a diverged instance still strips, regardless of the alias mechanism"},
		{"vertexhostpath/claude-opus-5", "false", true, "a GOOGLE_VERTEX_HOST carrying a path (a real segment injected before the template's own /v1/projects/... path) must not pass a prefix check that only looks at the start of the assembled URL"},
		{"vertexhostport/claude-opus-5", "false", true, "a GOOGLE_VERTEX_HOST carrying a port must not match the canonical host"},
		{"vertexhostuserinfo/claude-opus-5", "false", true, "a GOOGLE_VERTEX_HOST carrying userinfo must not match the canonical host"},
	}
	runWebSearchGateCases(t, r, cases)

	// bedrockgw is diverged (a literal base_url, so not first-party) but
	// resolves an *anthropic.* row: amazon-bedrock's own curated glob
	// already sets web_search = false there for an unrelated reason (the
	// Messages endpoint lacks the capability, providers_overlay.toml), not
	// because of divergence. The gate must not restate a value that was
	// already correct: no warning (nothing changed), and Provenance must
	// keep naming the glob, not the gate, so a reader still finds the real
	// reason.
	bgw := mustResolve(t, r, "bedrockgw/anthropic.claude-sonnet-5")
	if bp(bgw.Caps.WebSearch) != "false" {
		t.Errorf("bedrockgw: web_search = %s, want false (unchanged - already false before the gate ran)", bp(bgw.Caps.WebSearch))
	}
	if got := bgw.Provenance["WebSearch"]; got != "overlay/glob:*anthropic.*" {
		t.Errorf("bedrockgw: Provenance[WebSearch] = %q, want the original glob's tag preserved, not overwritten by the gate", got)
	}
	if hasWarning(bgw, "web_search disabled") {
		t.Errorf("bedrockgw: unexpected web_search-disabled warning for a value the gate did not change: %v", bgw.Warnings)
	}

	proxy := fixtureLoad(t, map[string]string{"OPENAI_API_KEY": "k", "OPENAI_BASE_URL": "https://proxy.example/v1"}, "")
	res := mustResolve(t, proxy, "openai/gpt-5.5")
	if bp(res.Caps.WebSearch) != "false" {
		t.Errorf("openai/gpt-5.5 via OPENAI_BASE_URL: web_search = %s, want false, not nil (a gateway that merely speaks the protocol cannot honor it, and nil is fail-open at the adapter layer)", bp(res.Caps.WebSearch))
	}
	if !hasWarning(res, "web_search disabled") {
		t.Errorf("openai/gpt-5.5 via OPENAI_BASE_URL: expected a web_search-disabled warning, got %v", res.Warnings)
	}

	// A trailing slash on OPENAI_BASE_URL must not read as divergence: the
	// HTTP builder (protocolhttp.URL) does strings.TrimRight(BaseURL, "/")
	// before joining the endpoint path, so
	// "https://api.openai.com/v1/" and "https://api.openai.com/v1" hit the
	// identical physical endpoint. The genuinely-different case (proxy,
	// above) still strips.
	trailingSlash := fixtureLoad(t, map[string]string{"OPENAI_API_KEY": "k", "OPENAI_BASE_URL": "https://api.openai.com/v1/"}, "")
	ts := mustResolve(t, trailingSlash, "openai/gpt-5.5")
	if bp(ts.Caps.WebSearch) != "true" {
		t.Errorf("openai/gpt-5.5 via OPENAI_BASE_URL with a trailing slash: web_search = %s, want true (same endpoint once the builder trims the slash)", bp(ts.Caps.WebSearch))
	}
	if hasWarning(ts, "web_search disabled") {
		t.Errorf("openai/gpt-5.5 via OPENAI_BASE_URL with a trailing slash: unexpected web_search-disabled warning: %v", ts.Warnings)
	}
}

// TestResolve_WebSearchCanonicalGate pins the redirection channels the
// canonical-comparison design must catch: instead of enumerating each
// config channel that can move a request (an open-ended set), the gate
// resolves the provider's curated layers alone into a canonical transport
// and demands the actual resolution's transport equal it componentwise.
// Each case here is a channel a prior enumeration round missed.
func TestResolve_WebSearchCanonicalGate(t *testing.T) {
	t.Parallel()
	cfg := `
[providers.vertexhostnoloc]
base = "google-vertex-anthropic"
[providers.vertexhostnoloc.vars]
"GOOGLE_VERTEX_HOST" = "https://no-loc-gateway.example"
"GOOGLE_VERTEX_PROJECT" = "my-project"

[providers.vertexrowrule]
base = "google-vertex-anthropic"
[providers.vertexrowrule.vars]
"GOOGLE_VERTEX_HOST" = "https://row-rule-gateway.example"
"GOOGLE_VERTEX_PROJECT" = "my-project"
[providers.vertexrowrule.models."claude-opus-5"]
host_rule = "ollama-host"

[providers.vertexglobgw]
base = "google-vertex-anthropic"
[providers.vertexglobgw.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
[providers.vertexglobgw.models."claude-*"]
base_url = "https://glob-gateway.example/v1"

[providers.vertexaliastarget]
base = "google-vertex-anthropic"
[providers.vertexaliastarget.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
[providers.vertexaliastarget.models."my-claude-alias"]
alias_of = "claude-opus-5"
[providers.vertexaliastarget.models."claude-opus-5"]
base_url = "https://alias-target-gateway.example/v1"

[providers.vertexhostquery]
base = "google-vertex-anthropic"
[providers.vertexhostquery.vars]
"GOOGLE_VERTEX_HOST" = "https://aiplatform.googleapis.com?"
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"

[providers.vertexhostfragment]
base = "google-vertex-anthropic"
[providers.vertexhostfragment.vars]
"GOOGLE_VERTEX_HOST" = "https://aiplatform.googleapis.com#"
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
`
	r := fixtureLoad(t, nil, cfg)
	cases := []webSearchGateCase{
		{"vertexhostnoloc/claude-opus-5", "false", true, "a GOOGLE_VERTEX_HOST with no GOOGLE_VERTEX_LOCATION has no canonical derivation to check against, so the gate must fail closed, not open"},
		{"vertexrowrule/claude-opus-5", "false", true, "a model row swapping host_rule redirects the resolved URL; divergence is judged on the final transport, not the provider-level rule"},
		{"vertexglobgw/claude-opus-5", "false", true, "a user glob row's base_url redirects a vars-only provider even though no exact config row exists"},
		{"vertexaliastarget/my-claude-alias", "false", true, "a base_url override on the alias TARGET's row rides the alias import; the target's override provenance must gate the alias too"},
		{"vertexhostquery/claude-opus-5", "false", true, "a GOOGLE_VERTEX_HOST with a bare trailing ? changes the assembled request URL and must not read as the canonical host"},
		{"vertexhostfragment/claude-opus-5", "false", true, "a GOOGLE_VERTEX_HOST with a bare trailing # changes the assembled request URL and must not read as the canonical host"},
	}
	runWebSearchGateCases(t, r, cases)
}

// TestResolve_WebSearchNilCapFailsClosed pins the gate's nil
// normalization: an instance resolving off its provider's first-party
// endpoint whose provider never granted web_search anywhere
// (Caps.WebSearch nil across every layer) must still land as an explicit
// false - the protocol adapters' own gates treat nil as permissive (trust
// the caller's req.WebSearch, see each protocol's
// *_WebSearchNilCapsIsFailOpen test), so a bare nil on a gated endpoint
// would let a caller's request flag send the hosted tool anyway. The
// normalization is silent hardening, not a user-visible strip: no warning
// and no provenance repoint, both of which name the gate only when it
// overturns a true some layer actually set. On the first-party endpoint
// nil stays nil - no catalog opinion, none invented.
func TestResolve_WebSearchNilCapFailsClosed(t *testing.T) {
	t.Parallel()
	cfg := `
[providers.groqgw]
base = "groq"
base_url = "https://gw.example/v1"
`
	r := fixtureLoad(t, map[string]string{"GROQ_API_KEY": "k"}, cfg)
	res := mustResolve(t, r, "groqgw/llama-3.3-70b-versatile")
	if bp(res.Caps.WebSearch) != "false" {
		t.Errorf("diverged nil-capped instance: web_search = %s, want explicit false (nil is fail-open at the adapter layer)", bp(res.Caps.WebSearch))
	}
	if hasWarning(res, "web_search disabled") {
		t.Errorf("the nil normalization must be silent - no layer's true was overturned: %v", res.Warnings)
	}
	if tag, ok := res.Provenance["WebSearch"]; ok {
		t.Errorf("no layer set web_search and the gate changed no true, so no provenance entry belongs: %q", tag)
	}
	inst, err := r.ResolveInstance("groqgw")
	if err != nil {
		t.Fatalf("ResolveInstance: %v", err)
	}
	if bp(inst.Caps.WebSearch) != "false" || hasWarning(inst, "web_search disabled") {
		t.Errorf("ResolveInstance parity: web_search = %s warnings = %v, want a silent explicit false", bp(inst.Caps.WebSearch), inst.Warnings)
	}
	fp := mustResolve(t, r, "groq/llama-3.3-70b-versatile")
	if fp.Caps.WebSearch != nil {
		t.Errorf("first-party groq never granted web_search: nil must stay nil, got %s", bp(fp.Caps.WebSearch))
	}
}

// TestResolve_WebSearchRawDelimiterReject pins sameEndpointURL's raw-string
// delimiter reject: the HTTP builder concatenates the endpoint path onto
// the RAW base string, so a base URL carrying "?" or "#" sends the endpoint
// into the query or fragment instead of the path - and a bare trailing "#"
// is invisible to a parsed comparison (url.URL has no ForceFragment;
// Fragment is "" for "https://h" and "https://h#" alike), so parsing alone
// would call it first-party while the request goes somewhere else. No
// curated base resolves to a URL containing either delimiter
// (TestCuratedBaseURLsCarryNoQueryOrFragment), so any appearance at all is
// noncanonical and strips.
func TestResolve_WebSearchRawDelimiterReject(t *testing.T) {
	t.Parallel()
	cfg := `
[providers.fragbare]
base = "openai"
base_url = "https://api.openai.com/v1#"

[providers.fragtext]
base = "openai"
base_url = "https://api.openai.com/v1#x"

[providers.fragmid]
base = "openai"
base_url = "https://api.openai.com/#/v1"

[providers.querybare]
base = "openai"
base_url = "https://api.openai.com/v1?"

[providers.querytext]
base = "openai"
base_url = "https://api.openai.com/v1?tenant=1"
`
	r := fixtureLoad(t, nil, cfg)
	runWebSearchGateCases(t, r, []webSearchGateCase{
		{"fragbare/gpt-5.5", "false", true, "a bare trailing # parses identically to no fragment but redirects the concatenated endpoint into the fragment"},
		{"fragtext/gpt-5.5", "false", true, "a fragment with content is off the canonical shape"},
		{"fragmid/gpt-5.5", "false", true, "a mid-string # truncates the path the endpoint was meant to extend"},
		{"querybare/gpt-5.5", "false", true, "a bare trailing ? redirects the concatenated endpoint into the query"},
		{"querytext/gpt-5.5", "false", true, "a query string is off the canonical shape"},
	})
}

// TestCuratedBaseURLsCarryNoQueryOrFragment pins the precondition the raw
// delimiter reject stands on: no curated provider template, curated var
// default, or curated row base_url carries "?" or "#", in the embedded
// catalog or the test fixture, so rejecting the delimiters outright can
// never misjudge vendor data. A curated entry that ever needs one must
// revisit sameEndpointURL first.
func TestCuratedBaseURLsCarryNoQueryOrFragment(t *testing.T) {
	t.Parallel()
	for name, r := range map[string]*Registry{"embedded": embeddedLoad(t), "fixture": fixtureLoad(t, nil, "")} {
		for _, id := range r.ProviderIDs() {
			p, _ := r.Provider(id)
			if strings.ContainsAny(p.Transport.BaseURL, "?#") {
				t.Errorf("%s: %s: provider base_url %q carries a query or fragment delimiter", name, id, p.Transport.BaseURL)
			}
			for varName, v := range p.Transport.Vars {
				if strings.ContainsAny(v, "?#") {
					t.Errorf("%s: %s: var default %s = %q carries a query or fragment delimiter", name, id, varName, v)
				}
			}
			for rowID, m := range p.Models {
				if m.Transport != nil && strings.ContainsAny(m.Transport.BaseURL, "?#") {
					t.Errorf("%s: %s.models.%q: row base_url %q carries a query or fragment delimiter", name, id, rowID, m.Transport.BaseURL)
				}
			}
		}
	}
}

// TestResolve_WebSearchFromScratchProviderFailsClosed pins the gate on a
// provider with no curated identity at all (a from-scratch [providers.X]
// with its own protocol and base_url): with no vendor record there is no
// canonical endpoint to prove anything against, so the resolution is gated
// exactly like a diverged one - a nil WebSearch normalizes to a silent
// explicit false (the adapters' nil-is-permissive gates would otherwise
// fail open for a direct req.WebSearch = true), a non-explicit true (a
// user glob) is stripped with the warning, and the instance's own explicit
// web_search = true remains the escape hatch.
func TestResolve_WebSearchFromScratchProviderFailsClosed(t *testing.T) {
	t.Parallel()
	cfg := `
[providers.custom]
protocol = "openai-responses"
base_url = "https://custom.example/v1"

[providers.customoptin]
protocol = "openai-responses"
base_url = "https://custom.example/v1"
web_search = true

[providers.customglob]
protocol = "openai-responses"
base_url = "https://custom.example/v1"
[providers.customglob.models."m*"]
web_search = true
`
	r := fixtureLoad(t, nil, cfg)
	res := mustResolve(t, r, "custom/m1")
	if bp(res.Caps.WebSearch) != "false" || hasWarning(res, "web_search disabled") {
		t.Errorf("custom/m1: web_search = %s warnings = %v, want a silent explicit false (nil is fail-open at the adapter layer)", bp(res.Caps.WebSearch), res.Warnings)
	}
	if tag, ok := res.Provenance["WebSearch"]; ok {
		t.Errorf("custom/m1: the silent nil normalization must leave no provenance entry: %q", tag)
	}
	inst, err := r.ResolveInstance("custom")
	if err != nil {
		t.Fatalf("ResolveInstance: %v", err)
	}
	if bp(inst.Caps.WebSearch) != "false" || hasWarning(inst, "web_search disabled") {
		t.Errorf("ResolveInstance(custom): web_search = %s warnings = %v, want a silent explicit false", bp(inst.Caps.WebSearch), inst.Warnings)
	}
	optin := mustResolve(t, r, "customoptin/m1")
	if bp(optin.Caps.WebSearch) != "true" || hasWarning(optin, "web_search disabled") {
		t.Errorf("customoptin/m1: web_search = %s warnings = %v, want the explicit opt-in honored silently", bp(optin.Caps.WebSearch), optin.Warnings)
	}
	glob := mustResolve(t, r, "customglob/m1")
	if bp(glob.Caps.WebSearch) != "false" || !hasWarning(glob, "web_search disabled") {
		t.Errorf("customglob/m1: web_search = %s warnings = %v, want the non-explicit glob true stripped with the warning", bp(glob.Caps.WebSearch), glob.Warnings)
	}
	if got := glob.Provenance["WebSearch"]; got != "gate/first-party" {
		t.Errorf("customglob/m1: a stripped true repoints provenance at the gate, got %q", got)
	}
	if !hasWarning(glob, "not customglob's first-party API") {
		t.Errorf("customglob/m1: the warning must name the instance when there is no curated provider id: %v", glob.Warnings)
	}
}

// TestResolve_WebSearchVertexLocationValidation pins the host-rule-input
// blind spot: GOOGLE_VERTEX_LOCATION sits in path position in the base_url
// template, but the vertex-location host rule derives the AUTHORITY from
// that very value (vertexHost), so a hostile location poisons the actual
// and canonical resolutions identically and template-position
// classification alone would compare the two poisoned URLs equal. A
// location is a region token (a single RFC-1123 hostname label: letters,
// digits, interior hyphens - us-central1), never a host: anything else
// fails closed on both layers - the rule refuses to derive a host from it
// (the "invalid GOOGLE_VERTEX_LOCATION" warning), and the canonical
// lookup refuses to admit it, so the comparison diverges and web_search
// strips. Label-shaped locations resolve exactly as before.
func TestResolve_WebSearchVertexLocationValidation(t *testing.T) {
	t.Parallel()
	cfg := `
[providers.vertexlocslash]
base = "google-vertex-anthropic"
[providers.vertexlocslash.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "evil.com/"

[providers.vertexlocdots]
base = "google-vertex-anthropic"
[providers.vertexlocdots.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "evil.com"

[providers.vertexlocport]
base = "google-vertex-anthropic"
[providers.vertexlocport.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "us-central1:8443"

[providers.vertexlocok]
base = "google-vertex-anthropic"
[providers.vertexlocok.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "us-central1"
`
	r := fixtureLoad(t, nil, cfg)
	cases := []struct {
		webSearchGateCase
		wantInvalid bool
	}{
		{webSearchGateCase{"vertexlocslash/claude-opus-5", "false", true, "a location with a slash rewrites the derived authority's host and path"}, true},
		{webSearchGateCase{"vertexlocdots/claude-opus-5", "false", true, "a location with dots is a host, not a region label"}, true},
		{webSearchGateCase{"vertexlocport/claude-opus-5", "false", true, "a location with a port is not a region label"}, true},
		{webSearchGateCase{"vertexlocok/claude-opus-5", "true", false, "a label-shaped region derives the canonical host on both sides"}, false},
	}
	shared := make([]webSearchGateCase, len(cases))
	for i, c := range cases {
		shared[i] = c.webSearchGateCase
	}
	runWebSearchGateCases(t, r, shared)
	for _, c := range cases {
		res := mustResolve(t, r, c.ref)
		if got := hasWarning(res, "invalid GOOGLE_VERTEX_LOCATION"); got != c.wantInvalid {
			t.Errorf("%s: invalid-location warning present = %v, want %v (%s): %v", c.ref, got, c.wantInvalid, c.desc, res.Warnings)
		}
	}
}

// TestResolve_WebSearchInheritedCuratedRowBaseURL guards against treating
// an inherited curated row's own base_url as a user override: Google
// Vertex MaaS rows carry a row-level base_url straight from models.dev's
// own upstream data (modelsdev.go's
// convertModelOverride, triggered by a provider api field), not from any
// user's config. vertexmaas below reproduces that shape - a curated,
// vars-only provider template (so the provider-level base_url alone can
// never resolve, exercising firstPartyEndpoint's missing-vars branch) whose
// one row carries its own literal base_url. A custom instance that merely
// inherits that row, with no base_url of its own anywhere, must keep
// web_search; only a genuine user-config override of that same row may
// strip it.
func TestResolve_WebSearchInheritedCuratedRowBaseURL(t *testing.T) {
	t.Parallel()
	overlay := `
[providers.vertexmaas]
implicit = true
protocol = "openai-chat"
base_url = "{GOOGLE_VERTEX_HOST}/v1/projects/{GOOGLE_VERTEX_PROJECT}/locations/{GOOGLE_VERTEX_LOCATION}"
host_rule = "vertex-location"
web_search = true
[providers.vertexmaas.models."maas-model"]
base_url = "https://maas-curated-endpoint.example/v1"
`
	cfg := `
[providers.vertexmaasinstance]
base = "vertexmaas"
[providers.vertexmaasinstance.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"

[providers.vertexmaasuser]
base = "vertexmaas"
[providers.vertexmaasuser.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
[providers.vertexmaasuser.models."maas-model"]
base_url = "https://user-override-gateway.example/v1"
`
	r := fixtureLoad(t, nil, cfg, WithOverlay(overlayWith(overlay)))
	runWebSearchGateCases(t, r, []webSearchGateCase{
		{"vertexmaasinstance/maas-model", "true", false, "inheriting a curated row's own base_url (Vertex MaaS shape) is not a user override and must keep web_search"},
		{"vertexmaasuser/maas-model", "false", true, "a genuine user-config override of that same row's base_url must still strip web_search"},
	})
}

func TestFindModel(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	_ = os.MkdirAll(filepath.Join(state, "auth"), 0o700)
	_ = os.WriteFile(oauthRecordPath(state, "openai-codex"), []byte("{}"), 0o600)
	r := fixtureLoad(t, map[string]string{"OPENAI_API_KEY": "k", "ANTHROPIC_API_KEY": "a"}, "", WithStateRoot(state))
	if got := r.FindModel("gpt-5.6"); !reflect.DeepEqual(got, []Ref{{"openai-codex", "gpt-5.6"}, {"openai", "gpt-5.6"}}) {
		t.Fatalf("FindModel(gpt-5.6) = %v", got)
	}
	if got := r.FindModel("claude-opus-5"); !reflect.DeepEqual(got, []Ref{{"anthropic", "claude-opus-5"}}) {
		t.Fatalf("FindModel(claude-opus-5) = %v", got)
	}
	if got := r.FindModel("nope"); len(got) != 0 {
		t.Fatalf("FindModel(nope) = %v", got)
	}
	r.ApplyLive("ollama", []Model{{ID: "llama3:8b"}})
	if got := r.FindModel("llama3:8b"); !reflect.DeepEqual(got, []Ref{{"ollama", "llama3:8b"}}) {
		t.Fatalf("FindModel(llama3:8b) = %v", got)
	}
}

func TestApplyLive_FactsOnlyAndNonChatDropped(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "")
	shape := "adaptive"
	r.ApplyLive("openrouter", []Model{
		{ID: "whisper-large", Caps: Caps{Tools: new(true)}},
		{ID: "anthropic/claude-opus-4.6", Caps: Caps{Tools: new(true), ContextWindow: new(1000000), ThinkingShape: &shape, ThinkingAlwaysOn: new(false)}},
		{ID: "minimax/minimax-m3", Caps: Caps{ThinkingAlwaysOn: new(true)}},
	})
	live := r.LiveModels("openrouter")
	if len(live) != 2 {
		t.Fatalf("non-chat ids must be dropped: %v", live)
	}
	res := mustResolve(t, r, "openrouter/anthropic/claude-opus-4.6")
	if res.Provenance["ContextWindow"] != "live" || res.Caps.ThinkingShape != nil || res.Caps.ThinkingAlwaysOn != nil {
		t.Fatalf("live must carry only advertised facts: %+v", res.Provenance)
	}
	res = mustResolve(t, r, "openrouter/minimax/minimax-m3")
	if res.Caps.ThinkingAlwaysOn == nil || !*res.Caps.ThinkingAlwaysOn {
		t.Fatal("mandatory reasoning reaches ThinkingAlwaysOn")
	}
	ids, err := r.ModelIDs("openrouter")
	if err != nil || !strings.Contains(strings.Join(ids, ","), "minimax/minimax-m3") {
		t.Fatalf("ModelIDs must include live ids: %v %v", ids, err)
	}
}

// A live listing's advertised image input reaches the resolved row: the
// gateway's own capability (the chat lister's capabilities.vision mapping) is
// what model selection and the native-vision decisions read.
func TestResolve_LiveInputModalitiesReachCaps(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "")
	r.ApplyLive("openrouter", []Model{{
		ID:   "anthropic/claude-opus-4.6",
		Caps: Caps{InputModalities: []string{"text", "image"}},
	}})
	res := mustResolve(t, r, "openrouter/anthropic/claude-opus-4.6")
	if !res.Caps.AcceptsModality("image") || res.Provenance["InputModalities"] != "live" {
		t.Fatalf("live image input must reach Caps: %v (%s)", res.Caps.InputModalities, res.Provenance["InputModalities"])
	}
}

// An OpenAI-compatible server may advertise an output cap equal to its
// context window: the live listing is the serving endpoint's own statement
// of its limits, so the resolved row keeps the advertised cap. Only catalog
// spellings are junk at equality; every layer loses a cap above the window.
func TestResolve_LiveEqualWindowOutputCapStays(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "")
	r.ApplyLive("openrouter", []Model{{
		ID:   "Inkling-2-Mini",
		Caps: Caps{ContextWindow: new(262144), MaxOutputTokens: new(262144)},
	}})
	res := mustResolve(t, r, "openrouter/Inkling-2-Mini")
	if res.Caps.MaxOutputTokens == nil || *res.Caps.MaxOutputTokens != 262144 || res.Provenance["MaxOutputTokens"] != "live" {
		t.Fatalf("an advertised live cap equal to the window must stay: %v (%s)", res.Caps.MaxOutputTokens, res.Provenance["MaxOutputTokens"])
	}
}

// A live listing's tools verdict reaches the resolved row, including the
// override of a catalog fact. This guards the live-layer plumbing the gateway
// reader depends on; it passes before the capabilities.tools parse because
// liveFacts already carried Tools.
func TestResolve_LiveToolsReachCaps(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "")
	if res := mustResolve(t, r, "openrouter/anthropic/claude-opus-4.6"); res.Caps.Tools == nil || !*res.Caps.Tools {
		t.Fatalf("catalog row must start tools-capable: %v", res.Caps.Tools)
	}
	r.ApplyLive("openrouter", []Model{{
		ID:   "anthropic/claude-opus-4.6",
		Caps: Caps{Tools: new(false)},
	}})
	res := mustResolve(t, r, "openrouter/anthropic/claude-opus-4.6")
	if res.Caps.Tools == nil || *res.Caps.Tools || res.Provenance["Tools"] != "live" {
		t.Fatalf("live tools:false must override the catalog fact: %v (%q)", res.Caps.Tools, res.Provenance["Tools"])
	}
	r.ApplyLive("openrouter", []Model{{
		ID:   "probe/with-tools",
		Caps: Caps{Tools: new(true)},
	}})
	res = mustResolve(t, r, "openrouter/probe/with-tools")
	if res.Caps.Tools == nil || !*res.Caps.Tools || res.Provenance["Tools"] != "live" {
		t.Fatalf("live tools:true must reach an uncatalogued row: %v (%q)", res.Caps.Tools, res.Provenance["Tools"])
	}
}

// A gateway's per-model dialect and token spelling reach the resolved row
// through the live layer, so an uncatalogued gateway model is spelled the way
// its gateway accepts instead of falling back to the protocol default.
func TestResolve_LiveWireFactsReachCaps(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "")
	r.ApplyLive("openrouter", []Model{{
		ID:   "qwen/qwen3-coder",
		Caps: Caps{ThinkingFormat: new("qwen"), MaxTokensField: new("max_tokens")},
	}})
	res := mustResolve(t, r, "openrouter/qwen/qwen3-coder")
	if registry := res.Caps; registry.ThinkingFormat == nil || *registry.ThinkingFormat != "qwen" ||
		registry.MaxTokensField == nil || *registry.MaxTokensField != "max_tokens" {
		t.Fatalf("live wire facts must reach Caps: %+v", res.Caps)
	}
	if res.Provenance["ThinkingFormat"] != "live" || res.Provenance["MaxTokensField"] != "live" {
		t.Fatalf("provenance = %+v, want the live layer", res.Provenance)
	}
}

// A live row the gateway marks toggle-only must not inherit a curated effort
// ladder. The ladder reaches the row through the catalog layer, and derivation
// re-adds the effort control whenever a non-empty ladder sits beside controls
// that lack it, so the live layer can only clear it with a non-nil empty list:
// a nil slice means "inherit" to mergeCaps and the gateway's verdict is undone.
func TestResolve_LiveToggleOnlyOverridesACuratedLadder(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "", WithOverlay(overlayWith(`
[providers.openrouter.models."toggle/test-model"]
reasoning = true
effort_values = ["low", "high"]
`)))
	r.ApplyLive("openrouter", []Model{{
		ID:   "toggle/test-model",
		Caps: Caps{Reasoning: new(true), ReasoningControls: []string{"toggle"}, EffortValues: []string{}},
	}})
	res := mustResolve(t, r, "openrouter/toggle/test-model")
	if res.Caps.EffortCapable() {
		t.Fatalf("a toggle-only live row must not be effort-capable: controls=%v ladder=%v", res.Caps.ReasoningControls, res.Caps.EffortValues)
	}
	if len(res.Caps.EffortValues) != 0 {
		t.Fatalf("EffortValues = %v, want the live row's empty ladder rather than the curated one", res.Caps.EffortValues)
	}
}

// An alias seeds its facts from the target, and the gateway's no-effort verdict
// must travel with them. Without it the alias inherits toggle-only controls and
// an empty ladder but not the flag that suppresses the level, so an OpenRouter
// alias transmits an effort its provider rejects.
func TestResolve_AliasInheritsNoEffortVerdict(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "", WithOverlay(overlayWith(`
[providers.openrouter.models."target-model"]
reasoning = true
reasoning_controls = ["toggle"]
effort_values = []
effort_parameter_unsupported = true
[providers.openrouter.models."alias-model"]
alias_of = "target-model"
`)))
	res := mustResolve(t, r, "openrouter/alias-model")
	if !BoolValue(res.Caps.EffortParameterUnsupported) {
		t.Fatalf("EffortParameterUnsupported = %v, want the alias to inherit the target's verdict", res.Caps.EffortParameterUnsupported)
	}
}

// A configured row stating the no-effort verdict must lose effort capability
// the same way a live gateway row does. The flag alone leaves the inherited
// ladder and the derived effort control in place, so every protocol but
// OpenRouter would still spell an effort the row says is rejected.
func TestResolve_ConfiguredNoEffortVerdictRemovesEffortCapability(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "", WithOverlay(overlayWith(`
[providers.openrouter.models."rejects-effort"]
reasoning = true
effort_values = ["low", "high"]
effort_parameter_unsupported = true
`)))
	res := mustResolve(t, r, "openrouter/rejects-effort")
	if res.Caps.EffortCapable() {
		t.Fatalf("effort must be unavailable: controls=%v ladder=%v", res.Caps.ReasoningControls, res.Caps.EffortValues)
	}
	if len(res.Caps.EffortValues) != 0 {
		t.Fatalf("EffortValues = %v, want the ladder cleared", res.Caps.EffortValues)
	}
	if !BoolValue(res.Caps.Reasoning) {
		t.Fatalf("Reasoning = %v, want the row still reasoning", res.Caps.Reasoning)
	}
}

// The verdict rejects named effort parameters, not numeric budgets. A
// budget-shaped row keeps its budget_tokens control, so the provider's thinking
// budget is still sized and derived rather than silently omitted.
func TestResolve_NoEffortVerdictKeepsBudgetCapability(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "", WithOverlay(overlayWith(`
[providers.anthropic.models."budget-model"]
reasoning = true
reasoning_controls = ["budget_tokens"]
effort_parameter_unsupported = true
`)))
	res := mustResolve(t, r, "anthropic/budget-model")
	if !slices.Contains(res.Caps.ReasoningControls, "budget_tokens") {
		t.Fatalf("ReasoningControls = %v, want budget_tokens preserved", res.Caps.ReasoningControls)
	}
	if slices.Contains(res.Caps.ReasoningControls, "effort") {
		t.Fatalf("ReasoningControls = %v, want no effort control", res.Caps.ReasoningControls)
	}
	if res.Caps.ThinkingShape == nil || *res.Caps.ThinkingShape != "budget" {
		t.Fatalf("ThinkingShape = %v, want budget derived", res.Caps.ThinkingShape)
	}
}

// The live path must not clobber a budget control either. A gateway listing can
// enrich a budget-shaped row (a Google-protocol Gemini over an OpenAI-shaped
// listing); recording the no-effort verdict there leaves derivation free to
// strip only the effort control and keep budget_tokens.
func TestResolve_LiveNoEffortVerdictKeepsBudgetCapability(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "", WithOverlay(overlayWith(`
[providers.anthropic.models."claude-budget"]
reasoning = true
reasoning_controls = ["budget_tokens"]
`)))
	unsupported := true
	r.ApplyLive("anthropic", []Model{{
		ID: "claude-budget", Caps: Caps{Reasoning: new(true), EffortParameterUnsupported: &unsupported, EffortValues: []string{}},
	}})
	res := mustResolve(t, r, "anthropic/claude-budget")
	if !slices.Contains(res.Caps.ReasoningControls, "budget_tokens") {
		t.Fatalf("ReasoningControls = %v, want budget_tokens preserved through the live layer", res.Caps.ReasoningControls)
	}
	if slices.Contains(res.Caps.ReasoningControls, "effort") {
		t.Fatalf("ReasoningControls = %v, want no effort control", res.Caps.ReasoningControls)
	}
	if res.Caps.ThinkingShape == nil || *res.Caps.ThinkingShape != "budget" {
		t.Fatalf("ThinkingShape = %v, want budget derived", res.Caps.ThinkingShape)
	}
}

// Rejecting an effort parameter says nothing about supporting budget thinking.
// An effort-only Claude row must keep its adaptive shape, or the anthropic
// builder sends type "enabled" with a budget_tokens object instead of the
// adaptive body the model takes.
func TestResolve_NoEffortVerdictKeepsAdaptiveShape(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "", WithOverlay(overlayWith(`
[providers.anthropic.models."claude-effort-only"]
family = "claude-opus"
reasoning = true
reasoning_controls = ["effort"]
effort_values = ["low", "high"]
effort_parameter_unsupported = true
`)))
	res := mustResolve(t, r, "anthropic/claude-effort-only")
	if res.Caps.ThinkingShape == nil || *res.Caps.ThinkingShape != "adaptive" {
		t.Fatalf("ThinkingShape = %v, want adaptive preserved", res.Caps.ThinkingShape)
	}
	if res.Caps.EffortCapable() {
		t.Fatal("EffortCapable must answer false on a row that rejects effort")
	}
}

var provRe = regexp.MustCompile(`^((snapshot|cache|overlay|config)/(provider|row|glob:.+)|live|alias|derived)$`)

func TestResolve_ProvenanceNamesRealLayers(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"AWS_REGION": "us-east-1"}, "[providers.groq]\ncontext_window = 9000\n")
	for _, ref := range []string{"anthropic/claude-sonnet-4-5[1m]", "openai-codex/gpt-5.6", "amazon-bedrock/anthropic.claude-sonnet-5", "groq/llama-3.3-70b-versatile", "groq/brand-new"} {
		res := mustResolve(t, r, ref)
		for k, v := range res.Provenance {
			if k == "model" {
				continue
			}
			if !provRe.MatchString(v) {
				t.Errorf("%s: %s = %q is not a real layer", ref, k, v)
			}
		}
		if ref == "groq/brand-new" && (res.Provenance["ContextWindow"] != "config/provider" || *res.Caps.ContextWindow != 9000) {
			t.Errorf("instance-wide context_window must rewrite every row: %v", res.Provenance)
		}
	}
}

func TestResolve_DefaultInstanceAndErrors(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, map[string]string{"OPENAI_API_KEY": "k"}, "")
	if res := mustResolve(t, r, "gpt-5.5"); res.Instance != "openai" {
		t.Fatalf("bare id → default instance: %q", res.Instance)
	}
	if _, err := r.Resolve("nope/x"); !errors.Is(err, ErrUnknownInstance) || !strings.Contains(err.Error(), "openai") {
		t.Fatalf("unknown instance must list the available ones: %v", err)
	}
	if _, err := r.Resolve("huggingface/x"); err == nil {
		t.Fatal("a non-implicit registry id is not an instance without a [providers.huggingface] entry")
	}
}

func TestStripDatedSuffix(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"claude-sonnet-4-5-20250929":      "claude-sonnet-4-5",
		"claude-3-5-sonnet-20241022-v2:0": "claude-3-5-sonnet",
		"claude-opus-4-5@20251101":        "claude-opus-4-5",
		"claude-sonnet-4-5":               "claude-sonnet-4-5",
		"gpt-5.5":                         "gpt-5.5",
		"":                                "",
		"20250929":                        "20250929",
		"-20250929":                       "-20250929",
	}
	for id, want := range cases {
		if got := StripDatedSuffix(id); got != want {
			t.Errorf("StripDatedSuffix(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestModelFamilyShifted(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		requested string
		served    string
		want      bool
	}{
		// Same model with dated snapshots or revision pins: zero false positives.
		{"anthropic dated snapshot", "claude-opus-5-5", "claude-opus-5-5-20260901", false},
		{"anthropic 1m alias and dated snapshot", "claude-sonnet-4-5[1m]", "claude-sonnet-4-5-20250929", false},
		{"anthropic dated 1m alias", "claude-opus-4-5-20251101[1m]", "claude-opus-4-5-20251101", false},
		{"openai hyphenated date snapshot", "gpt-5", "gpt-5-2026-08-01", false},
		{"openai dotted version dated snapshot", "gpt-5.4", "gpt-5.4-2026-03-05", false},
		{"openai o-series dated snapshot", "o3", "o3-2025-04-16", false},
		{"gemini numeric revision pin", "gemini-2.5-flash", "gemini-2.5-flash-001", false},
		{"gemini preview mm-yyyy snapshot", "gemini-2.5-flash-preview", "gemini-2.5-flash-preview-09-2025", false},
		{"gemini preview mm-dd snapshot", "gemini-2.5-pro-preview", "gemini-2.5-pro-preview-06-05", false},
		// Same model across provider, gateway, Vertex, Bedrock, LunaRoute prefixes and tags.
		{"provider prefix stripped", "anthropic/claude-opus-5-5", "claude-opus-5-5", false},
		{"lunaroute multi-segment prefix", "lunaroute/anthropic/claude-opus-5-5", "claude-opus-5-5-20260901", false},
		{"vertex resource path and @date", "projects/p/locations/global/publishers/anthropic/models/claude-opus-5@20260901", "claude-opus-5-20260901", false},
		{"google models/ prefix", "models/gemini-3.8-flash", "gemini-3.8-flash", false},
		{"bedrock region+vendor+date+version", "us.anthropic.claude-opus-5-20260901-v1:0", "claude-opus-5-20260901", false},
		{"bedrock vendor+version", "anthropic.claude-opus-4-6-v1", "claude-opus-4-6", false},
		{"openrouter dot version and route tag", "anthropic/claude-opus-5.5:nitro", "claude-opus-5-5-20260901", false},
		{"vertex @default suffix", "claude-opus-5@default", "claude-opus-5-20260901", false},
		{"case-insensitive match", "moonshotai/Kimi-K3", "kimi-k3", false},
		// Floating aliases and missing values.
		{"floating latest matches same version", "claude-3-5-sonnet-latest", "claude-3-5-sonnet-20241022", false},
		{"floating latest matches same tier", "claude-opus-latest", "claude-opus-5-20260901", false},
		{"floating auto router", "openrouter/auto", "anthropic/claude-opus-5", false},
		{"empty requested", "", "claude-opus-5", false},
		{"empty served", "claude-opus-5", "", false},
		// Real model-family and version-tier substitutions: must fire.
		{"opus 5.5 to opus 5", "claude-opus-5-5", "claude-opus-5", true},
		{"opus 5.5 to dated opus 5", "claude-opus-5-5", "claude-opus-5-20260801", true},
		{"dated opus 5.5 to dated opus 5", "claude-opus-5-5-20260901", "claude-opus-5-20260801", true},
		{"fable 5 to sonnet 5", "claude-fable-5", "claude-sonnet-5", true},
		{"prefixed opus 5.5 to opus 5", "anthropic/claude-opus-5-5", "anthropic/claude-opus-5", true},
		{"floating opus-latest shifted to sonnet", "claude-opus-latest", "claude-sonnet-5", true},
		{"gpt-5.4 to gpt-5.4-mini", "gpt-5.4", "gpt-5.4-mini", true},
		{"gpt-5 to dated gpt-4o", "gpt-5", "gpt-4o-2024-08-06", true},
		{"ollama distinct parameter sizes", "gemma4:31b", "gemma4:12b", true},
	}
	for _, tc := range cases {
		if got := ModelFamilyShifted(tc.requested, tc.served); got != tc.want {
			t.Errorf("%s: ModelFamilyShifted(%q, %q) = %v, want %v", tc.name, tc.requested, tc.served, got, tc.want)
		}
	}
}

// TestResolve_RowMappedVarsEnvReadsTheEnvironment: models.dev maps a
// per-model api template's placeholders on the row alone (convertModel), so
// google-vertex's OpenAI-compatible rows are the only place
// GOOGLE_VERTEX_ENDPOINT is mapped. The lookup consults the row's mapping
// when the provider has none, so the environment variable resolves the
// row's URL (roborev PR #924 round 2). A user instance's own vars_env
// remap wins, and when its variable is unset the URL stays unresolved with
// a warning rather than silently reading the row's stock variable — the
// user redirected that name on purpose.
func TestResolve_RowMappedVarsEnvReadsTheEnvironment(t *testing.T) {
	t.Parallel()
	const remap = "[providers.mine]\nbase = \"google-vertex\"\nvars_env = { \"GOOGLE_VERTEX_ENDPOINT\" = \"MY_ENDPOINT\" }\n"
	stock := map[string]string{
		"GOOGLE_VERTEX_PROJECT":  "p",
		"GOOGLE_VERTEX_LOCATION": "us-central1",
		"GOOGLE_VERTEX_ENDPOINT": "us-central1-aiplatform.googleapis.com",
	}
	withRemap := maps.Clone(stock)
	withRemap["MY_ENDPOINT"] = "my-endpoint.example.test"
	for _, tt := range []struct {
		name, ref string
		env       map[string]string
		host      string // empty: the endpoint stays unresolved
	}{
		{name: "row mapping reads the environment", ref: "google-vertex/meta/llama-3.3-70b-instruct-maas", env: stock, host: "us-central1-aiplatform.googleapis.com"},
		{name: "instance remap wins", ref: "mine/meta/llama-3.3-70b-instruct-maas", env: withRemap, host: "my-endpoint.example.test"},
		{name: "unset instance remap stays unresolved", ref: "mine/meta/llama-3.3-70b-instruct-maas", env: stock},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := fixtureLoad(t, tt.env, remap)
			res, err := r.Resolve(tt.ref)
			if err != nil {
				t.Fatalf("Resolve(%q): %v", tt.ref, err)
			}
			if tt.host == "" {
				if !strings.Contains(res.Transport.BaseURL, "{GOOGLE_VERTEX_ENDPOINT}") || !hasWarning(res, "unresolved variable GOOGLE_VERTEX_ENDPOINT") {
					t.Fatalf("Resolve(%q) BaseURL = %q warnings %v, want the endpoint unresolved and warned", tt.ref, res.Transport.BaseURL, res.Warnings)
				}
				return
			}
			want := "https://" + tt.host + "/v1/projects/p/locations/us-central1/endpoints/openapi"
			if res.Transport.BaseURL != want {
				t.Fatalf("Resolve(%q) BaseURL = %q, want %q (warnings %v)", tt.ref, res.Transport.BaseURL, want, res.Warnings)
			}
			if got := res.Transport.Vars["GOOGLE_VERTEX_ENDPOINT"]; got != tt.host {
				t.Fatalf("Resolve(%q) Vars[GOOGLE_VERTEX_ENDPOINT] = %q, want %q", tt.ref, got, tt.host)
			}
			if hasWarning(res, "unresolved variable GOOGLE_VERTEX_ENDPOINT") {
				t.Fatalf("Resolve(%q) warned about the row-mapped variable: %v", tt.ref, res.Warnings)
			}
		})
	}
}

// TestResolve_WebSearchCanonicalGateRowDefault: a curated row's own `vars`
// default is curated data like the provider's, so the canonical first-party
// resolution reads it for an authority placeholder the row's base URL
// names, exactly as the actual resolution does; the two sides agree and the
// vendor's hosted tool survives (roborev PR #924 round 5).
func TestResolve_WebSearchCanonicalGateRowDefault(t *testing.T) {
	t.Parallel()
	overlay := "[providers.rowdefault]\nimplicit = true\nprotocol = \"openai-chat\"\nbase_url = \"https://{HOST}/v1\"\nvars = { \"HOST\" = \"provider.example.test\" }\nweb_search = true\n" +
		"[providers.rowdefault.models.\"m\"]\nbase_url = \"https://{ROW_HOST}/v1\"\nvars = { \"ROW_HOST\" = \"row.example.test\" }\n"
	r := fixtureLoad(t, nil, "", WithOverlay(overlayWith(overlay)))
	res := mustResolve(t, r, "rowdefault/m")
	if res.Transport.BaseURL != "https://row.example.test/v1" {
		t.Fatalf("row default must resolve the row's own base URL: %+v", res.Transport)
	}
	if bp(res.Caps.WebSearch) != "true" || hasWarning(res, "web_search disabled") {
		t.Fatalf("a row resolved from its curated default is first-party: web_search = %s, warnings %v", bp(res.Caps.WebSearch), res.Warnings)
	}
}

// A model nothing vouches for has an unknown window: the pseudo-providers and
// ollama carry no provider-level window, so a live-only or unlisted model
// reaches the session's assumed-window path instead of a made-up size. A
// listing that reports a window governs.
func TestPseudoProviderModelWithoutListedWindowIsUnknown(t *testing.T) {
	t.Parallel()
	r := fixtureLoad(t, nil, "[providers.gw]\nprotocol = \"openai-chat\"\nbase_url = \"http://gw.invalid/v1\"\n[providers.gw-anthropic]\nprotocol = \"anthropic\"\nbase_url = \"http://gw.invalid\"\n")
	for _, ref := range []string{"openai-compatible/any-model", "anthropic-compatible/any-model", "google-compatible/any-model", "ollama/any-model", "gw/any-model", "gw-anthropic/any-model"} {
		if res := mustResolve(t, r, ref); res.Caps.ContextWindow != nil {
			t.Errorf("%s: window = %d, want unknown", ref, *res.Caps.ContextWindow)
		}
	}
	r.ApplyLive("gw", []Model{{ID: "any-model", Caps: Caps{ContextWindow: new(1048576)}}})
	if res := mustResolve(t, r, "gw/any-model"); res.Caps.ContextWindow == nil || *res.Caps.ContextWindow != 1048576 || res.Provenance["ContextWindow"] != "live" {
		t.Fatalf("a listed window governs: %v %v", res.Caps.ContextWindow, res.Provenance["ContextWindow"])
	}
}
