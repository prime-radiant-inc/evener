package agent

import (
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// runFallbackEffort builds a session whose primary call is refused by the
// provider and whose same-provider fallback answers, then returns the request
// the fallback received. Every test here pins the effort a fallback route is
// asked for, so the helper fails when the fallback is never invoked.
func runFallbackEffort(t *testing.T, primary *provider.Profile, fallback, effort string) llm.Request {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	permErr := llm.ErrorFromHTTPStatus(primary.ID(), 403, "primary denied", nil, nil)
	adapter := &agenttest.ModelTrackingAdapter{Provider: primary.ID()}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model == fallback {
			return agenttest.FinalResponse("fallback answered"), nil
		}
		return llm.Response{}, permErr
	}
	c.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, primary), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:        dir,
		LLMRetryPolicy:  &policy,
		ModelFallbacks:  []string{fallback},
		ReasoningEffort: effort,
		testOnly:        testConfig{metaFS: afero.NewMemMapFs()},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v (fallback should succeed)", err)
	}
	invoked := false
	var fallbackReq llm.Request
	for _, req := range adapter.Requests() {
		switch req.Model {
		case fallback:
			invoked = true
			fallbackReq = req
		case primary.Model():
		default:
			t.Errorf("unexpected model %q", req.Model)
		}
	}
	if !invoked {
		t.Fatal("fallback model was not invoked")
	}
	return fallbackReq
}

func fallbackRequestEffort(req llm.Request) string {
	if req.ReasoningEffort == nil {
		return ""
	}
	return *req.ReasoningEffort
}

// When the primary fails over to a same-provider fallback whose model supports
// FEWER effort levels, the fallback request must clamp to the FALLBACK model's
// levels — not the primary's. WithModel keeps the primary's levels for anthropic,
// so the clamp consults the catalog for the fallback model.
//
// Primary claude-opus-4-6 supports "max"; the fallbacks top out at "high" (per
// the embedded catalog), so a "max" request must reach each fallback as "high".
// The cases also exercise the [1m] 1M-context suffix (stripped before catalog
// lookup) and a date-versioned ID (inherits the family's catalog levels).
func TestFallbackChain_ClampsToFallbackModelLevels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		fallback      string
		sessionEffort string
		want          string
		wantEffortMsg string
	}{
		{
			name:          "PlainFallbackModel",
			fallback:      "claude-opus-4-5",
			sessionEffort: "max",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (max clamped to the fallback model's catalog levels)",
		},
		{
			name:          "1MSuffix",
			fallback:      "claude-opus-4-5[1m]",
			sessionEffort: "max",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (max clamped to opus-4-5 catalog levels after stripping [1m])",
		},
		{
			name:          "DatedFallbackToFamilyLevels",
			fallback:      "claude-opus-4-5-20251101[1m]",
			sessionEffort: "max",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (max clamped to the opus-4-5 family levels for the dated [1m] fallback)",
		},
		{
			// The fallback applies the same rule as the primary path: with
			// no effort configured, a reasoning model gets the default,
			// clamped to its own levels, rather than a reasoning-less request.
			name:          "UnsetGetsDefault",
			fallback:      "claude-opus-4-5",
			sessionEffort: "",
			want:          "medium",
			wantEffortMsg: "fallback effort = %q, want medium (the default, within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredLow",
			fallback:      "claude-opus-4-5",
			sessionEffort: "low",
			want:          "low",
			wantEffortMsg: "fallback effort = %q, want low (a configured low effort is within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredMedium",
			fallback:      "claude-opus-4-5",
			sessionEffort: "medium",
			want:          "medium",
			wantEffortMsg: "fallback effort = %q, want medium (a configured medium effort is within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredHigh",
			fallback:      "claude-opus-4-5",
			sessionEffort: "high",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (a configured high effort is within opus-4-5's levels)",
		},
		{
			name:          "ConfiguredXhighClamps",
			fallback:      "claude-opus-4-5",
			sessionEffort: "xhigh",
			want:          "high",
			wantEffortMsg: "fallback effort = %q, want high (xhigh clamped to opus-4-5's levels)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := runFallbackEffort(t, newAnthropicProfile("claude-opus-4-6"), tc.fallback, tc.sessionEffort)
			if got := fallbackRequestEffort(req); got != tc.want {
				t.Fatalf(tc.wantEffortMsg, got)
			}
		})
	}
}

// A fallback carrying both a dated snapshot and the "[1m]" suffix
// ("claude-opus-4-5-20251101[1m]") must still resolve the opus-4-5 family's
// effort ladder — the registry folds the dated suffix onto the base row and
// the "[1m]" row is an alias of it — otherwise a "max" request reaches the
// 4.5 fallback unclamped.
func TestFallbackChain_ClampsQualifiedDatedFallbackToFamilyLevels(t *testing.T) {
	t.Parallel()
	req := runFallbackEffort(t, newAnthropicProfile("claude-opus-4-6"), "claude-opus-4-5-20251101[1m]", "max")
	if fbEffort := fallbackRequestEffort(req); fbEffort != "high" {
		t.Fatalf("fallback effort = %q for model %q, want high (max clamped to the opus-4-5 family the dated/[1m] ref resolves to)", fbEffort, req.Model)
	}
}

// When the fallback chain switches to a same-provider model explicitly
// declared non-reasoning, the fallback request must not carry
// reasoning_effort either — the guard on the primary path in
// buildModelRequest does not cover the separately-constructed fallback
// request in callModelWithFallback. Cross-provider fallbacks are rejected by
// validateModelFallbacks, so both the primary ("glm-5.2-nvfp4") and the
// fallback ("tiny-chat") live on the same "lunaroute" instance.
func TestFallbackChain_OmitsEffortWhenFallbackProfileDoesNotSupportReasoning(t *testing.T) {
	t.Parallel()
	primary := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
		"tiny-chat": {Caps: registry.Caps{Reasoning: new(false)}},
	}), "glm-5.2-nvfp4")
	req := runFallbackEffort(t, primary, "tiny-chat", "max")
	if req.ReasoningEffort != nil {
		t.Fatal("fallback request set ReasoningEffort, want nil (fallback profile declared non-reasoning)")
	}
}

// Explicit providers.toml thinking_levels on the fallback model are
// authoritative: the fallback clamp must not replace them with catalog levels
// for the same model id. glm-5.2 ships catalog levels [high, max]; the
// instance here restricts it to [low, medium], so a session effort of "max"
// must clamp DOWN to medium — with the old catalog-first behavior it would
// stay at the catalog's "max".
func TestFallbackChain_ConfiguredLevelsBeatCatalog(t *testing.T) {
	t.Parallel()
	primary := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
		"glm-5.2": {Caps: registry.Caps{EffortValues: []string{"low", "medium"}}},
	}), "glm-5.2-nvfp4")
	req := runFallbackEffort(t, primary, "glm-5.2", "max")
	if got := fallbackRequestEffort(req); got != "medium" {
		t.Fatalf("fallback ReasoningEffort = %q, want %q (configured levels beat catalog)", got, "medium")
	}
}

// An ollama fallback model whose local name collides with another provider's
// catalog id must clamp against its OWN instance's ladder: the registry never
// crosses providers, so "glm-5.2" on an ollama instance is an uncatalogued row
// with no ladder and effort "low" passes through unchanged (spec §7.4).
func TestFallbackChain_OllamaSkipsCatalogLevels(t *testing.T) {
	t.Parallel()
	primary := resolveTestProfile("local", map[string]registry.Provider{
		"local": {Base: "ollama"},
	}, "llama3:8b")
	req := runFallbackEffort(t, primary, "glm-5.2", "low")
	if got := fallbackRequestEffort(req); got != "low" {
		t.Fatalf("fallback ReasoningEffort = %q, want %q (ollama must not inherit catalog levels)", got, "low")
	}
}
