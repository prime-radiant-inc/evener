package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
)

// A template that fails to render must not leave the session without a prompt:
// the caller gets a stand-in prompt naming the failure, the failed flag, and the
// diagnostic to report. Not parallel: forceSystemPromptRenderFailure swaps a
// package variable.
func TestRenderSystemPromptFailureReturnsStandInPromptAndDiagnostic(t *testing.T) {
	forceSystemPromptRenderFailure(t)
	s := &Session{profile: NewOpenAIProfile("gpt-5.2"), reg: tool.NewRegistry()}

	prompt, warning, failed := s.renderSystemPrompt(execenv.NewLocalExecutionEnvironment(t.TempDir()))
	if !failed {
		t.Fatal("render failure was not flagged as failed")
	}
	if !strings.Contains(prompt, "forced render failure") {
		t.Fatalf("stand-in prompt does not name the failure: %q", prompt)
	}
	// The diagnostic is returned, never emitted from inside renderSystemPrompt:
	// it runs under s.mu at three call sites and emit takes s.mu, so emitting
	// would self-deadlock. The caller must be handed something to report.
	if !strings.Contains(warning, "forced render failure") {
		t.Fatalf("diagnostic does not name the failure: %q", warning)
	}
}
