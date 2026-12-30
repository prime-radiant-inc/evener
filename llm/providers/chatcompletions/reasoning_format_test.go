package chatcompletions

import (
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// Every dialect this builder spells must be one the registry accepts, and the
// reverse: the load-time vocabulary is what a live listing filters a gateway's
// per-model thinkingFormat through, so a dialect present in only one of the two
// is either unreachable config or a value silently dropped from a listing.
//
// Covered by behavior, not by copy: a format only counts as handled here if
// applyThinkingFormat writes something for it, so the switch can never drift
// from the list without this failing.
func TestApplyThinkingFormatAndRegistryVocabularyAgree(t *testing.T) {
	t.Parallel()
	on := true
	effort := "high"
	// A fully capable row: an effort control, a ladder that vouches for the
	// level, and template kwargs for the dialect that writes them.
	caps := func(format string) registry.Caps {
		return registry.Caps{
			Reasoning:          &on,
			ReasoningControls:  []string{"effort"},
			EffortValues:       []string{"high"},
			ThinkingFormat:     &format,
			ChatTemplateKwargs: map[string]any{"enable_thinking": true},
		}
	}
	req := llm.Request{ReasoningEffort: &effort}
	handled := map[string]bool{}
	for _, format := range registry.ThinkingFormats() {
		body := map[string]any{}
		applyThinkingFormat(body, req, caps(format))
		handled[format] = len(body) > 0
	}
	// The unset dialect is the documented default and writes reasoning_effort.
	body := map[string]any{}
	applyThinkingFormat(body, req, caps(""))
	if len(body) == 0 {
		t.Error("the unset dialect must spell an effort on an effort-capable row")
	}
	if registry.ValidThinkingFormat("") {
		t.Error("the unset dialect is not a configured vocabulary value")
	}
	for format, ok := range handled {
		if !ok {
			t.Errorf("dialect %q is in the registry vocabulary but applyThinkingFormat writes nothing for it", format)
		}
	}
}

// offReq is a request carrying the explicit off the agent sends when the user
// turned thinking off.
func offReq() llm.Request {
	none := llm.ReasoningEffortNone
	req := userReq("hi")
	req.ReasoningEffort = &none
	return req
}

// A model whose ladder lists the off level can be told to stop thinking, and
// two dialects have a wire shape that says so. On the rest the off has no
// spelling, so the request carries nothing and the provider's default applies.
func TestApplyThinkingFormat_ExplicitOffOnTheWire(t *testing.T) {
	t.Parallel()
	cases := map[string]map[string]any{
		"":                   {"reasoning_effort": "none"},
		"openai":             {"reasoning_effort": "none"},
		"openrouter":         {"reasoning": map[string]any{"effort": "none"}},
		"zai":                nil,
		"deepseek":           nil,
		"together":           nil,
		"qwen":               nil,
		"qwen-chat-template": nil,
		"chat-template":      nil,
		"string-thinking":    nil,
	}
	for format, want := range cases {
		t.Run(format, func(t *testing.T) {
			res := resolved(func(c *registry.Caps) {
				c.Reasoning = new(true)
				c.ReasoningControls = []string{"effort"}
				c.EffortValues = []string{"none", "low", "high"}
				if format != "" {
					c.ThinkingFormat = new(format)
				}
				c.ChatTemplateKwargs = map[string]any{"enable_thinking": true}
			})
			got := reasoningKeys(build(t, offReq(), res))
			if want == nil {
				want = map[string]any{}
			}
			if jsonOf(t, got) != jsonOf(t, want) {
				t.Fatalf("got %s want %s", jsonOf(t, got), jsonOf(t, want))
			}
		})
	}
}

// A model whose ladder has no off level cannot be told to stop, so the request
// carries nothing — and, critically, the explicit off must not fall through to
// the mandatory-thinking backstop, which would switch thinking ON against the
// user's stated intent. openrouter/minimax/minimax-m2.7 is the shape that
// makes it concrete: reasoning = true, toggle-only controls, always-on, no
// ladder, the openrouter dialect.
func TestApplyThinkingFormat_ExplicitOffNeverSwitchesThinkingOn(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"", "openai", "openrouter", "zai", "deepseek", "together", "qwen", "qwen-chat-template", "chat-template", "string-thinking"} {
		t.Run(format, func(t *testing.T) {
			res := resolved(func(c *registry.Caps) {
				c.Reasoning = new(true)
				c.ReasoningControls = []string{"toggle"}
				c.ThinkingAlwaysOn = new(true)
				if format != "" {
					c.ThinkingFormat = new(format)
				}
				c.ChatTemplateKwargs = map[string]any{"enable_thinking": true}
			})
			if got := reasoningKeys(build(t, offReq(), res)); len(got) != 0 {
				t.Fatalf("explicit off put %s on the wire for a model with no off level", jsonOf(t, got))
			}
		})
	}
}

// The mandatory-thinking backstop on the "openai" dialect fires for a request
// that reaches the adapter with no effort at all, but only when the row's
// ladder vouches for the default: evener never forces a level the row cannot
// accept. A row that takes no effort control has no field to ride either, so
// its body stays empty.
func TestApplyThinkingFormat_MandatoryBackstopNeedsAVouchedEffort(t *testing.T) {
	t.Parallel()
	alwaysOn := func(controls []string, ladder []string) registry.Resolved {
		return resolved(func(c *registry.Caps) {
			c.Reasoning = new(true)
			c.ReasoningControls = controls
			c.EffortValues = ladder
			c.ThinkingAlwaysOn = new(true)
			c.ThinkingFormat = new("openai")
		})
	}
	if body := build(t, userReq("hi"), alwaysOn([]string{"effort"}, []string{"low", "medium", "high"})); body["reasoning_effort"] != "medium" {
		t.Fatalf("body = %#v, want the medium backstop on the openai dialect", body)
	}
	if body := build(t, userReq("hi"), alwaysOn([]string{"effort"}, nil)); body["reasoning_effort"] != nil {
		t.Fatalf("an empty-ladder always-on row must not have a level forced on it: %#v", body)
	}
	if got := reasoningKeys(build(t, userReq("hi"), alwaysOn([]string{"toggle"}, nil))); len(got) != 0 {
		t.Fatalf("a row that takes no effort has no field for the backstop to ride, got %s", jsonOf(t, got))
	}
}

// reasoningKeys narrows a built body to the reasoning-related keys.
func reasoningKeys(body map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"reasoning_effort", "reasoning", "thinking", "enable_thinking", "chat_template_kwargs"} {
		if v, ok := body[k]; ok {
			out[k] = v
		}
	}
	return out
}

// The composed pin, on the real row rather than hand-written caps:
// openrouter/minimax/minimax-m2.7 is reasoning = true, toggle-only,
// thinking_always_on, no effort ladder, openrouter dialect. With nothing
// configured the always-on body is what keeps a mandatory-thinking model
// legal; with the user's explicit off it must not be sent, or turning
// reasoning off would turn it on.
func TestBuildBody_ExplicitOffOnAMandatoryThinkingRow(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{"openrouter": {APIKey: "k"}}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	res, err := r.Resolve("openrouter/minimax/minimax-m2.7")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !registry.BoolValue(res.Caps.ThinkingAlwaysOn) || res.Caps.EffortOffCapable() {
		t.Fatalf("fixture: want a mandatory-thinking row with no off level, got %+v", res.Caps)
	}

	unset := build(t, userReq("hi"), res)
	if jsonOf(t, unset["reasoning"]) != jsonOf(t, map[string]any{"enabled": true}) {
		t.Fatalf("nothing configured: reasoning = %s, want the always-on enable object", jsonOf(t, unset["reasoning"]))
	}
	if got := reasoningKeys(build(t, offReq(), res)); len(got) != 0 {
		t.Fatalf("--reasoning-effort none put %s on the wire, turning reasoning on", jsonOf(t, got))
	}
}
