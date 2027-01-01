package agent

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// visionScriptedRegistry loads an offline registry holding instances with no
// user layer, cache, or environment, so scripted-adapter tests resolve only
// their declared rows.
func visionScriptedRegistry(t *testing.T, stateDir string, instances map[string]registry.Provider) *registry.Registry {
	t.Helper()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(stateDir),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(instances),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	return r
}

func visionImageResult() tool.ExecResult {
	return tool.ExecResult{ImageData: []byte("fake-png"), ImageMediaType: "image/png", ImagePrompt: "describe it"}
}

// visionRouteError reaches the caller without triggering refusal fallback.
func visionRouteError(provider string) error {
	return llm.ErrorFromHTTPStatus(provider, 500, "vision route exploded", nil, nil)
}

// visionRouteRefusal triggers singlecall's session-model fallback.
func visionRouteRefusal(provider string) error {
	return llm.ErrorFromHTTPStatus(provider, 400, "The provided model identifier is invalid.", nil, nil)
}

// visionReplyAdapter answers every request with a fixed assistant reply.
func visionReplyAdapter(name, reply string) *fakeAdapter {
	return newFakeAdapter(name, func(llm.Request) llm.Response { return textResponse(reply) })
}

// visionRouteFailingAdapter fails every request with the route provider's error
// or refusal constructor.
func visionRouteFailingAdapter(name string, failure func(string) error) *fakeErrAdapter {
	return newFakeErrAdapter(name, []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, failure(name)
		},
	})
}

// newVisionClientSession builds a vision session over a fresh client with
// adapters registered in order. Callers own cleanup and event draining where
// their lifecycle needs it.
func newVisionClientSession(t *testing.T, dir string, cfg SessionConfig, profile *provider.Profile, adapters ...llm.ProviderAdapter) *Session {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
	if cfg.StateDir == "" {
		cfg.StateDir = dir
	}
	c := llm.NewClient()
	for _, adapter := range adapters {
		c.Register(adapter)
	}
	sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

func newVisionSession(t *testing.T, cfg SessionConfig, step func(req llm.Request) llm.Response) *Session {
	t.Helper()
	sess := newVisionClientSession(t, "", cfg, NewOpenAIProfile("o3-mini"), newFakeAdapter("openai", step))
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)
	return sess
}

// chatRequestCarriesPart reports whether a chat-completions body's user
// content holds any part of partType, the shape that proves media bytes
// reached the provider on this protocol.
func chatRequestCarriesPart(body map[string]any, partType string) bool {
	messages, _ := body["messages"].([]any)
	for _, m := range messages {
		message, _ := m.(map[string]any)
		if content, ok := message["content"].([]any); ok {
			for _, part := range content {
				entry, _ := part.(map[string]any)
				if entry["type"] == partType {
					return true
				}
			}
		}
	}
	return false
}

// chatRequestCarriesImage reports whether a chat-completions body's user
// content holds any image_url part.
func chatRequestCarriesImage(body map[string]any) bool {
	return chatRequestCarriesPart(body, "image_url")
}
