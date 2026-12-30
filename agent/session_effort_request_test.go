package agent

import (
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all" // the reporting rule is checked against the real builders
	"primeradiant.com/evener/llm/registry"
)

// resolveRequestEffort is the one rule for what effort a request carries.
func TestResolveRequestEffort(t *testing.T) {
	t.Parallel()
	levels := []string{"low", "medium", "high"}
	withNone := []string{"none", "low", "high"}
	str := func(s string) *string { return &s }
	cases := []struct {
		name         string
		configured   string
		supports     bool
		levels       []string
		modelDefault string
		want         *string
	}{
		{"non-reasoning model gets nothing even when configured", "high", false, []string{}, "", nil},
		// The off is carried whatever the ladder holds; which models can be
		// told off on the wire, and how, is the adapters' call (spec §8.4).
		{"explicit none is carried when the model has no off level", "none", true, levels, "", str("none")},
		{"explicit none is carried when the model lists it", "none", true, withNone, "", str("none")},
		{"a mixed-case configured off is still an off", "None", true, levels, "", str("none")},
		{"a ladder-cased off level still carries the explicit off", "none", true, []string{"None", "low", "high"}, "", str("none")},
		{"a stored disable alias is still an off", "off", true, levels, "", str("none")},
		{"an off is never clamped into a thinking tier", "none", true, []string{"high", "max"}, "", str("none")},
		{"configured effort is clamped", "xhigh", true, levels, "", str("high")},
		{"unset uses the model's stated default", "", true, levels, "high", str("high")},
		{"a model default of none is held to the same off rule", "", true, levels, "none", str("none")},
		{"a model default of none is carried when the model lists it", "", true, withNone, "none", str("none")},
		{"unset falls back to medium", "", true, levels, "", str("medium")},
		{"fallback medium is clamped to the model's levels", "", true, []string{"high", "max"}, "", str("high")},
		{"unset with unknown levels still sends medium", "", true, nil, "", str("medium")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveRequestEffort(tc.configured, tc.supports, tc.levels, tc.modelDefault)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("got %q, want nil", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("got nil, want %q", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("got %q, want %q", *got, *tc.want)
			}
		})
	}
}

// reasoningProfile resolves model on a lunaroute-style gateway whose row
// carries caps, so the request-effort rule runs against facts that came
// through registry.Resolve rather than a hand-built profile.
func reasoningProfile(model string, caps registry.Caps) *provider.Profile {
	caps.Reasoning = new(true)
	return resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{model: {Caps: caps}}), model)
}

func effortRequest(profile *provider.Profile, configured string) llm.Request {
	s := &Session{}
	return s.buildModelRequest(profile, "sys", []llm.Message{llm.User("hi")}, nil, configured, 0)
}

// buildModelRequest feeds the profile's model facts into that rule.
func TestBuildModelRequest_AppliesRequestEffortRule(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		profile    *provider.Profile
		configured string
		want       string // "" means no effort on the request
	}{
		{
			// A gateway-fronted glm-5.3 spent 25k reasoning tokens on one turn
			// when the request carried no effort; the default bounds that.
			name:       "unset gets the default clamped to the model's levels",
			profile:    reasoningProfile("glm-5.3", registry.Caps{EffortValues: []string{"high", "max"}}),
			configured: "",
			want:       "high",
		},
		{
			name:       "unset uses the model's stated default",
			profile:    reasoningProfile("gateway-model", registry.Caps{EffortValues: []string{"low", "medium", "high"}, DefaultEffort: new("high")}),
			configured: "",
			want:       "high",
		},
		{
			// The explicit off rides the request as "none" whatever the
			// model's ladder says. It is never replaced by the default, and
			// the adapters need it distinguishable from "nothing configured":
			// a mandatory-thinking row's backstop fires on the latter, which
			// would switch thinking on against the user's stated intent.
			name:       "explicit none rides the request as the off sentinel",
			profile:    reasoningProfile("glm-5.3", registry.Caps{EffortValues: []string{"low", "medium", "high"}}),
			configured: "none",
			want:       "none",
		},
		{
			name:       "an always-on row with no ladder still carries the explicit off",
			profile:    reasoningProfile("minimax-m2.7", registry.Caps{ReasoningControls: []string{"toggle"}, ThinkingAlwaysOn: new(true)}),
			configured: "off",
			want:       "none",
		},
		{
			name:       "a model declared non-reasoning gets no default",
			profile:    nonReasoningProfile(t, "tiny-chat"),
			configured: "",
			want:       "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := effortRequest(tc.profile, tc.configured)
			switch {
			case tc.want == "" && req.ReasoningEffort != nil:
				t.Fatalf("ReasoningEffort = %q, want none on the request", *req.ReasoningEffort)
			case tc.want != "" && req.ReasoningEffort == nil:
				t.Fatalf("ReasoningEffort = nil, want %q", tc.want)
			case tc.want != "" && *req.ReasoningEffort != tc.want:
				t.Fatalf("ReasoningEffort = %q, want %q", *req.ReasoningEffort, tc.want)
			}
		})
	}
}

// buildModelRequest must clamp the requested reasoning effort to the active
// model's supported levels, so loop-detector escalation / flag / UI values that
// exceed what the model accepts (e.g. "xhigh" to a model topping out at "high")
// don't reach the provider and 400.
func TestBuildModelRequest_ClampsEffortToProfileLevels(t *testing.T) {
	t.Parallel()
	profile := withEffortLevels(provider.NewOpenAIProfile("kimi-for-coding"), "minimal", "low", "medium", "high")

	req := effortRequest(profile, "xhigh")

	if req.ReasoningEffort == nil {
		t.Fatal("ReasoningEffort is nil, want clamped value")
	}
	if *req.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want high (clamped from xhigh)", *req.ReasoningEffort)
	}
}

func TestBuildModelRequest_KeepsSupportedEffort(t *testing.T) {
	t.Parallel()
	profile := withEffortLevels(provider.NewOpenAIProfile("m"), "low", "medium", "high")
	req := effortRequest(profile, "medium")
	if req.ReasoningEffort == nil || *req.ReasoningEffort != "medium" {
		t.Fatalf("ReasoningEffort = %v, want medium (supported, unchanged)", req.ReasoningEffort)
	}
}

// lunarouteInstance is a chat-completions gateway named "lunaroute" carrying
// the given per-model user rows — the providers.toml [providers.x.models.y]
// table, as the registry sees it.
func lunarouteInstance(models map[string]registry.Model) map[string]registry.Provider {
	return map[string]registry.Provider{"lunaroute": {
		Base: "openai-compatible", APIKey: "test",
		Transport: registry.Transport{BaseURL: "https://lunaroute.example.com/v1"},
		Models:    models,
	}}
}

// nonReasoningProfile builds a profile for a model the user declared
// reasoning = false: SupportsReasoning() == false and no effort ladder.
func nonReasoningProfile(t *testing.T, model string) *provider.Profile {
	t.Helper()
	p := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
		model: {Caps: registry.Caps{Reasoning: new(false)}},
	}), model)
	if p.SupportsReasoning() {
		t.Fatalf("fixture profile SupportsReasoning = true, want false")
	}
	return p
}

// A model explicitly declared non-reasoning must never receive
// reasoning_effort on the wire, even when a session effort is configured —
// ClampReasoningEffort passes the value through unchanged against an empty
// supported-levels list, so without the SupportsReasoning guard the request
// leaks reasoning_effort to a model that 400s on it.
func TestBuildModelRequest_OmitsEffortWhenProfileDoesNotSupportReasoning(t *testing.T) {
	t.Parallel()
	profile := nonReasoningProfile(t, "tiny-chat")

	req := effortRequest(profile, "high")

	if req.ReasoningEffort != nil {
		t.Fatalf("ReasoningEffort = %q, want nil (profile declared non-reasoning)", *req.ReasoningEffort)
	}
}

// alwaysOnThinkingProfile is a mandatory-reasoning row: thinking_always_on
// with a ladder of its own.
func alwaysOnThinkingProfile() *provider.Profile {
	p := provider.NewOpenAIProfile("stealth/ox-alpha")
	res := p.Resolved()
	res.Caps.Reasoning = new(true)
	res.Caps.ThinkingAlwaysOn = new(true)
	res.Caps.EffortValues = []string{"low", "high", "max"}
	return p.WithResolved(res)
}

// A mandatory-reasoning row is not a special case: it is a reasoning model,
// so with nothing configured it takes the request rule's default like any
// other — medium, clamped to its own ladder, which tops out below medium
// here at [low high max] and so resolves to high. The always-on flag is left
// to the protocol builder, which is what keeps the model legal when no
// effort reaches it at all.
func TestBuildModelRequest_ThinkingAlwaysOn_TakesTheDefault(t *testing.T) {
	t.Parallel()
	profile := alwaysOnThinkingProfile()

	// No session reasoning effort configured (empty string).
	req := effortRequest(profile, "")

	if req.ReasoningEffort == nil || *req.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %v, want high (medium clamped to [low high max])", req.ReasoningEffort)
	}
}

// TestBuildModelRequest_ThinkingAlwaysOn_ExplicitEffortWins verifies that an
// explicit session effort still reaches a ThinkingAlwaysOn model's request.
func TestBuildModelRequest_ThinkingAlwaysOn_ExplicitEffortWins(t *testing.T) {
	t.Parallel()
	profile := alwaysOnThinkingProfile()

	req := effortRequest(profile, "max")

	if req.ReasoningEffort == nil || *req.ReasoningEffort != "max" {
		t.Fatalf("ReasoningEffort = %v, want max (an explicit effort is honored)", req.ReasoningEffort)
	}
}

// TestBuildModelRequest_ThinkingAlwaysOn_ReasoningOffOmits verifies that a
// model the user declared reasoning=false gets no effort even when its row
// also carries thinking_always_on: the default reaches reasoning models only,
// and the protocol builder is what keeps a mandatory-reasoning model legal.
func TestBuildModelRequest_ThinkingAlwaysOn_ReasoningOffOmits(t *testing.T) {
	t.Parallel()
	p := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
		"mandatory-model": {Caps: registry.Caps{Reasoning: new(false), ThinkingAlwaysOn: new(true)}},
	}), "mandatory-model")
	if p.SupportsReasoning() || len(p.ReasoningEffortLevels()) != 0 {
		t.Fatalf("reasoning=false must clear the ladder: %v %v", p.SupportsReasoning(), p.ReasoningEffortLevels())
	}

	req := effortRequest(p, "")
	if req.ReasoningEffort != nil {
		t.Fatalf("ReasoningEffort = %q, want nil (the default reaches reasoning models only)", *req.ReasoningEffort)
	}
}

// wireEffortEvidence reads the reasoning tier a built request body carries: the
// level names the dialects spell, and the numeric thinking budgets they size
// from one. Both are empty when the body carries no tier at all.
func wireEffortEvidence(body map[string]any) (names []string, budgets []int) {
	addName := func(v any) {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			names = append(names, strings.ToLower(strings.TrimSpace(s)))
		}
	}
	addName(body["reasoning_effort"])
	if reasoning, ok := body["reasoning"].(map[string]any); ok {
		addName(reasoning["effort"])
	}
	if thinking, ok := body["thinking"].(map[string]any); ok {
		if budget, ok := thinking["budget_tokens"].(int); ok {
			budgets = append(budgets, budget)
		}
	} else {
		addName(body["thinking"])
	}
	if cfg, ok := body["output_config"].(map[string]any); ok {
		addName(cfg["effort"])
	}
	if gen, ok := body["generation_config"].(map[string]any); ok {
		addName(gen["thinking_level"])
	}
	return names, budgets
}

// withThinkingShape pins a resolved row's thinking shape and ladder, standing
// in for a catalog row that declares them: the case must run against the real
// protocol, so the profile keeps the one its provider resolves to.
func withThinkingShape(p *provider.Profile, shape string, levels ...string) *provider.Profile {
	res := p.Resolved()
	res.Caps.ThinkingShape = new(shape)
	res.Caps.EffortValues = levels
	res.Caps.Reasoning = new(true)
	return p.WithResolved(res)
}

// DefaultReasoningEffort is what clients show for an unset ("(default)")
// session effort, so it may name only a tier the session's requests actually
// put to work. The request itself always carries resolveRequestEffort's answer
// — budget-shaped thinking sizes its budget from it, and the explicit off must
// stay distinguishable from "nothing configured" — but a dialect that drops a
// level its ladder cannot vouch for leaves the provider at a default evener
// did not choose, and no tier may be claimed then (#6557). Each case builds the
// request and the real protocol body, then checks the reported tier against
// what that body carries.
func TestDefaultReasoningEffort_NamesTheTierTheWireCarries(t *testing.T) {
	t.Parallel()
	// An openai instance with a row the catalog does not know: the Responses
	// protocol, reasoning-capable, no ladder and no stated default.
	responsesGateway := map[string]registry.Provider{"responses-gateway": {
		Base: "openai", APIKey: "test",
		Models: map[string]registry.Model{"house-model": {}},
	}}
	chatDialect := func(format string, caps registry.Caps) *provider.Profile {
		caps.ThinkingFormat = new(format)
		return reasoningProfile("house-model", caps)
	}
	cases := []struct {
		name    string
		profile *provider.Profile
		want    string
		// wantCarried is the wire invariant: the reported tier must be one the
		// built body puts to work. A model's own stated default is exempt from
		// it (see the case below), because that fact is the row's, not the
		// request's.
		wantCarried bool
	}{
		{
			// The reported bug: the fallback is evener's own choice, not the
			// model's, and with no ladder to vouch for it the Chat
			// Completions builder writes no reasoning_effort at all, so the
			// provider's unknown default is all that runs.
			name:        "no ladder and no stated default claims no tier on the name-gated dialect",
			profile:     reasoningProfile("house-model", registry.Caps{}),
			want:        "",
			wantCarried: false,
		},
		{
			name:        "the fallback the model's ladder vouches for",
			profile:     reasoningProfile("glm-5.3", registry.Caps{EffortValues: []string{"high", "max"}}),
			want:        "high",
			wantCarried: true,
		},
		{
			// A stated default is the model's own statement about the tier it
			// runs at, so it stands even where evener cannot spell it: the
			// provider runs at that tier whether or not the request names it.
			name:        "the model's stated default with no ladder",
			profile:     reasoningProfile("gateway-model", registry.Caps{DefaultEffort: new("High")}),
			want:        "high",
			wantCarried: false,
		},
		{
			// OpenRouter normalizes reasoning.effort itself and its listing
			// often omits supported efforts, so the builder passes the
			// unvouched level through.
			name:        "OpenRouter consumes a fallback its row does not list",
			profile:     resolveTestProfile("openrouter", nil, "house-model"),
			want:        "medium",
			wantCarried: true,
		},
		{
			// The budget path sizes thinking.budget_tokens from the level, so
			// the level is in effect even though no name reaches the wire.
			name:        "a budget-shaped row sizes its budget from the fallback",
			profile:     newAnthropicProfile("claude-sonnet-4-5"),
			want:        "medium",
			wantCarried: true,
		},
		{
			// Google's level shape spells a level whenever the row names no
			// ladder to gate it.
			name:        "Google's level shape spells a fallback its row does not list",
			profile:     withEffortLevels(newGeminiProfile("gemini-3.8-flash")),
			want:        "medium",
			wantCarried: true,
		},
		{
			name:        "the Responses builder drops a level no ladder vouches for",
			profile:     resolveTestProfile("responses-gateway", responsesGateway, "house-model"),
			want:        "",
			wantCarried: false,
		},
		{
			// The adaptive body survives a dropped effort name, but the level
			// itself does not: an uncatalogued Claude row runs at whatever
			// Anthropic defaults to.
			name:        "an adaptive row with no ladder drops the level name",
			profile:     newAnthropicProfile("claude-unknown-model"),
			want:        "",
			wantCarried: false,
		},
		{
			// The enable-object dialects keep thinking on without naming a
			// tier the row cannot vouch for.
			name:        "a zai row with no ladder keeps thinking on without a tier",
			profile:     chatDialect("zai", registry.Caps{}),
			want:        "",
			wantCarried: false,
		},
		{
			name:        "a zai row whose ladder vouches for the fallback",
			profile:     chatDialect("zai", registry.Caps{EffortValues: []string{"low", "medium", "high"}}),
			want:        "medium",
			wantCarried: true,
		},
		{
			// qwen's dialect writes only enable_thinking: there is no tier on
			// its wire at all, ladder or not.
			name:        "a qwen row never carries a tier",
			profile:     chatDialect("qwen", registry.Caps{EffortValues: []string{"low", "medium", "high"}}),
			want:        "",
			wantCarried: false,
		},
		{
			name:        "a gateway's no-effort verdict carries no tier",
			profile:     reasoningProfile("house-model", registry.Caps{EffortParameterUnsupported: new(true)}),
			want:        "",
			wantCarried: false,
		},
		{
			// A row that states reasoning off writes nothing, whichever dialect
			// it names: every builder returns before touching the body. The
			// caller pre-filters this, so the case pins the predicate itself.
			name: "a row with reasoning off carries no tier",
			profile: func() *provider.Profile {
				p := chatDialect("openrouter", registry.Caps{EffortValues: []string{"low", "medium", "high"}})
				res := p.Resolved()
				res.Caps.Reasoning = new(false)
				return p.WithResolved(res)
			}(),
			want:        "",
			wantCarried: false,
		},
		{
			name:        "a stated off",
			profile:     reasoningProfile("gateway-model", registry.Caps{EffortValues: []string{"none", "low", "high"}, DefaultEffort: new("none")}),
			want:        "none",
			wantCarried: true,
		},
		{
			// The Responses dialect spells its own off value, on the same
			// off-capable gate the chat dialects use.
			name: "a stated off rides the Responses body its ladder vouches for",
			profile: func() *provider.Profile {
				p := resolveTestProfile("responses-gateway", responsesGateway, "house-model")
				res := p.Resolved()
				res.Caps.Reasoning = new(true)
				res.Caps.EffortValues = []string{"none", "low", "high"}
				res.Caps.DefaultEffort = new("none")
				return p.WithResolved(res)
			}(),
			want:        "none",
			wantCarried: true,
		},
		{
			// The budget+effort shape carries the tier two ways: a numeric
			// budget sized from it, or a level name its ladder vouches for.
			// A ladder that refuses the tier still leaves the budget to size.
			name: "a budget+effort row sizes its budget when its ladder refuses the tier",
			profile: withThinkingShape(newAnthropicProfile("claude-sonnet-4-5"), "budget+effort",
				"turbo"),
			want:        "medium",
			wantCarried: true,
		},
		{
			// A ladder that does vouch for the tier spells the level too.
			name: "a budget+effort row spells a level its ladder vouches for",
			profile: withThinkingShape(newAnthropicProfile("claude-sonnet-4-5"), "budget+effort",
				"low", "medium", "high"),
			want:        "medium",
			wantCarried: true,
		},
		{
			// Google's level shape gated by a ladder spells only a level the
			// ladder vouches for; one it refuses is dropped.
			name:        "Google's level shape drops a level its ladder refuses",
			profile:     withThinkingShape(newGeminiProfile("gemini-3.8-flash"), "level", "turbo"),
			want:        "",
			wantCarried: false,
		},
		{
			name:        "Google's level shape spells a level its ladder vouches for",
			profile:     withThinkingShape(newGeminiProfile("gemini-3.8-flash"), "level", "low", "medium", "high"),
			want:        "medium",
			wantCarried: true,
		},
		{
			// string-thinking spells its own control on the ladder's word
			// alone, without the effort-capability check the name-carrying
			// fields make.
			name:        "string-thinking spells a level its ladder vouches for",
			profile:     chatDialect("string-thinking", registry.Caps{EffortValues: []string{"low", "medium", "high"}}),
			want:        "medium",
			wantCarried: true,
		},
		{
			name:        "string-thinking spells nothing its ladder refuses",
			profile:     chatDialect("string-thinking", registry.Caps{}),
			want:        "",
			wantCarried: false,
		},
		{
			// The unset/openai dialect writes the level on an effort-capable
			// row whose ladder vouches for it.
			name:        "the openai chat dialect spells a level its ladder vouches for",
			profile:     chatDialect("", registry.Caps{EffortValues: []string{"low", "medium", "high"}}),
			want:        "medium",
			wantCarried: true,
		},
		{
			name:        "the openai chat dialect drops a level its ladder refuses",
			profile:     chatDialect("", registry.Caps{}),
			want:        "",
			wantCarried: false,
		},
		{
			// A stated default the ladder clamps away is evener's own choice,
			// not the model's statement: on a dialect that spells no level the
			// provider still runs at the stated default, so naming the clamped
			// substitute would report a tier nothing on the wire or in the row
			// says.
			name: "a stated default the ladder clamps away claims no tier on a dialect that spells none",
			profile: chatDialect("qwen", registry.Caps{
				EffortValues:  []string{"low", "medium"},
				DefaultEffort: new("high"),
			}),
			want:        "",
			wantCarried: false,
		},
		{
			// The same clamp on a dialect that does spell the level is carried,
			// because the request really asks for it.
			name: "a stated default the ladder clamps away reports the clamped tier where the wire spells it",
			profile: chatDialect("", registry.Caps{
				EffortValues:  []string{"low", "medium"},
				DefaultEffort: new("high"),
			}),
			want:        "medium",
			wantCarried: true,
		},
		{
			// Interactions supports xhigh directly on the wire.
			name:        "Google's level shape carries xhigh when vouched",
			profile:     withThinkingShape(newGeminiProfile("gemini-3.8-flash"), "level", "xhigh"),
			want:        "xhigh",
			wantCarried: true,
		},
		{
			// max clamps onto the ceiling and continues to report "".
			name:        "Google's level shape claims no tier for max",
			profile:     withThinkingShape(newGeminiProfile("gemini-3.8-flash"), "level", "max"),
			want:        "",
			wantCarried: false,
		},
		{
			// A row that turns generation_config.thinking_level off loses it to registry.Prune.
			name: "Google's level shape claims no tier where the row prunes the field away",
			profile: func() *provider.Profile {
				p := withThinkingShape(newGeminiProfile("gemini-3.8-flash"), "level", "low", "medium", "high")
				res := p.Resolved()
				res.Caps.Fields = map[string]bool{registry.FieldGoogleThinkingLevel: false}
				return p.WithResolved(res)
			}(),
			want:        "",
			wantCarried: false,
		},
		{
			name:        "nothing for a model that does not reason",
			profile:     nonReasoningProfile(t, "tiny-chat"),
			want:        "",
			wantCarried: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := effortRequest(tc.profile, "")
			res := tc.profile.Resolved()
			proto, ok := llm.ProtocolFor(res.Protocol)
			if !ok {
				t.Fatalf("no protocol registered for %q", res.Protocol)
			}
			body, err := proto.BuildBody(llm.ShapeRequest(req, res), res)
			if err != nil {
				t.Fatalf("BuildBody: %v", err)
			}
			// The request pipeline prunes disabled fields after the builder, so
			// the body that actually reaches the wire is the pruned one. Reading
			// the builder's output alone would let the test call a tier carried
			// that production deletes.
			registry.Prune(body, res.Caps, res.Protocol)
			names, budgets := wireEffortEvidence(body)
			got := profileDefaultReasoningEffort(tc.profile)
			if got != tc.want {
				t.Fatalf("DefaultReasoningEffort = %q, want %q", got, tc.want)
			}
			// The tier under test is the one the request actually carried, not
			// the one that was reported: a case whose report is "" still
			// carries a tier on the request, and the body must agree about
			// whether that tier is on the wire. Deriving it from tc.want would
			// make every negative case a tautology, unable to notice a builder
			// that started sending a tier for a dialect that spells none.
			asked := ""
			if req.ReasoningEffort != nil {
				asked = *req.ReasoningEffort
			}
			if asked == "" {
				// A model that does not reason never gets an effort on the
				// request, which is the whole of what this case asserts.
				if tc.wantCarried {
					t.Fatal("the request carried no effort but the case expects the wire to carry one")
				}
				if reached := llm.EffortReachesWire(tc.want, res); reached {
					t.Fatalf("EffortReachesWire(%q) = true but no request effort is under test", tc.want)
				}
				return
			}
			carried := slices.Contains(names, asked) ||
				(asked != llm.ReasoningEffortNone && slices.Contains(budgets, llm.ReasoningBudget(asked)))
			if carried != tc.wantCarried {
				t.Fatalf("the %s body carries effort names %v and thinking budgets %v; wantCarried = %v for the requested tier %q (reported %q)",
					res.Protocol, names, budgets, tc.wantCarried, asked, tc.want)
			}
			// The reported tier is right only if the predicate agrees with the
			// body this same request built. Checking only the reported tier
			// would let a wrong predicate pass wherever the two happen to
			// coincide; this is the check that a branch restating a builder's
			// gate is still true to it.
			if reached := llm.EffortReachesWire(asked, res); reached != carried {
				t.Fatalf("EffortReachesWire(%q) = %t but the %s body that carries effort names %v and thinking budgets %v answers %t",
					asked, reached, res.Protocol, names, budgets, carried)
			}
		})
	}
}
