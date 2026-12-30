package agent

import (
	"context"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// The vision side-channel (describeImage) builds its request manually rather
// than via buildModelRequest, so it needs its own SupportsReasoning guard —
// covered separately here since it has its own bug-prone code path.
func TestDescribeImage_OmitsEffortWhenProfileDoesNotSupportReasoning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var sawEffort bool
	adapter := newFakeAdapter("lunaroute", func(req llm.Request) llm.Response {
		sawEffort = req.ReasoningEffort != nil
		return llm.Response{Message: llm.Assistant("an image of a cat")}
	})
	c := llm.NewClient()
	c.Register(adapter)

	profile := nonReasoningProfile(t, "tiny-chat")
	sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:        dir,
		ReasoningEffort: "high",
		testOnly:        testConfig{metaFS: afero.NewMemMapFs()},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	drainEvents(sess)

	desc := sess.describeImage(context.Background(), tool.ExecResult{
		ImageData:      []byte("fake-png-bytes"),
		ImageMediaType: "image/png",
		ImagePrompt:    "what is in this image",
	})
	if desc == "" {
		t.Fatal("describeImage returned empty description")
	}
	if sawEffort {
		t.Fatal("vision request set ReasoningEffort, want nil (profile declared non-reasoning)")
	}
}

func newEffortFallbackSession(t *testing.T, primary *provider.Profile, fallback, effort string, observe func(llm.Request)) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	permErr := llm.ErrorFromHTTPStatus(primary.ID(), 403, "primary denied", nil, nil)
	c.Register(&agenttest.ModelTrackingAdapter{
		Provider: primary.ID(),
		Respond: func(req llm.Request) (llm.Response, error) {
			if req.Model == fallback {
				observe(req)
				return agenttest.FinalResponse("fallback answered"), nil
			}
			return llm.Response{}, permErr
		},
	})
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
	return sess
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
	var fbSawEffort bool
	fbInvoked := false
	primary := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
		"tiny-chat": {Caps: registry.Caps{Reasoning: new(false)}},
	}), "glm-5.2-nvfp4")
	sess := newEffortFallbackSession(t, primary, "tiny-chat", "max", func(req llm.Request) {
		fbInvoked = true
		fbSawEffort = req.ReasoningEffort != nil
	})
	defer sess.Close()
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v (fallback should succeed)", err)
	}
	if !fbInvoked {
		t.Fatal("fallback model was not invoked")
	}
	if fbSawEffort {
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
	var fbEffort string
	primary := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
		"glm-5.2": {Caps: registry.Caps{EffortValues: []string{"low", "medium"}}},
	}), "glm-5.2-nvfp4")
	sess := newEffortFallbackSession(t, primary, "glm-5.2", "max", func(req llm.Request) {
		if req.ReasoningEffort != nil {
			fbEffort = *req.ReasoningEffort
		}
	})
	defer sess.Close()
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v (fallback should succeed)", err)
	}
	if fbEffort != "medium" {
		t.Fatalf("fallback ReasoningEffort = %q, want %q (configured levels beat catalog)", fbEffort, "medium")
	}
}

// An ollama fallback model whose local name collides with another provider's
// catalog id must clamp against its OWN instance's ladder: the registry never
// crosses providers, so "glm-5.2" on an ollama instance is an uncatalogued row
// with no ladder and effort "low" passes through unchanged (spec §7.4).
func TestFallbackChain_OllamaSkipsCatalogLevels(t *testing.T) {
	t.Parallel()
	var fbEffort string
	primary := resolveTestProfile("local", map[string]registry.Provider{
		"local": {Base: "ollama"},
	}, "llama3:8b")
	sess := newEffortFallbackSession(t, primary, "glm-5.2", "low", func(req llm.Request) {
		if req.ReasoningEffort != nil {
			fbEffort = *req.ReasoningEffort
		}
	})
	defer sess.Close()
	drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v (fallback should succeed)", err)
	}
	if fbEffort != "low" {
		t.Fatalf("fallback ReasoningEffort = %q, want %q (ollama must not inherit catalog levels)", fbEffort, "low")
	}
}
