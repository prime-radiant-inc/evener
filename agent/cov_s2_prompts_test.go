package agent

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

// TestS2Cov_ValidateModelFallbacks_RejectsCrossSurface covers the
// cross-surface fallback rejection path via NewSession, which validates
// fallbacks at init. With no resolver configured the target instance's
// surface cannot be established, so the entry is refused while a same-surface
// fallback is accepted.
func TestS2Cov_ValidateModelFallbacks_RejectsCrossSurface(t *testing.T) {
	t.Parallel()
	sessionWithFallbacks := func(t *testing.T, fallbacks ...string) (*Session, error) {
		t.Helper()
		client := llm.NewClient()
		client.Register(&fakeAdapter{name: "openai"})
		return NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			MaxSubagentDepth: 1,
			ModelFallbacks:   fallbacks,
		})
	}
	sameSurface, err := sessionWithFallbacks(t, "openai/gpt-5.2")
	if err != nil {
		t.Fatalf("same-surface fallback refused: %v", err)
	}
	t.Cleanup(sameSurface.Close)
	crossSurface, err := sessionWithFallbacks(t, "anthropic/claude-haiku-4-5-20251001")
	if err == nil {
		t.Cleanup(crossSurface.Close)
		t.Fatal("cross-surface fallback was accepted")
	}
}
