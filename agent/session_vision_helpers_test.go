package agent

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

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

func newVisionSession(t *testing.T, cfg SessionConfig, step func(req llm.Request) llm.Response) *Session {
	t.Helper()
	dir := t.TempDir()
	if cfg.StateDir == "" {
		cfg.StateDir = dir
	}
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", step))
	profile := NewOpenAIProfile("o3-mini")
	sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)
	return sess
}
