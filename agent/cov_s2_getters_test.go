package agent

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

// s2cov_ tests for trivial session accessors and the closed-session guards on
// the runtime mutators.

func TestS2Cov_SessionAccessors(t *testing.T) {
	t.Parallel()
	dir := realTempDirForTest(t)
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))

	if sess.StateDir() != dir {
		t.Fatalf("StateDir = %q, want %q", sess.StateDir(), dir)
	}
	if sess.Client() == nil {
		t.Fatal("Client returned nil")
	}
	if got := sess.communicateOutput(); got != "" {
		t.Fatalf("CommunicateOutput = %q, want empty before any communicate", got)
	}
	if sess.contextPressure() < 0 {
		t.Fatalf("ContextPressure = %v, want >= 0", sess.contextPressure())
	}
}

func TestS2Cov_MutatorsAfterClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{MaxSubagentDepth: 1})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	model, effort := sess.currentProfile().Model(), sess.ReasoningEffort()
	sess.Close()

	// A closed session ignores both mutators.
	if err := sess.SetModel("", "gpt-5.1"); err != nil {
		t.Fatalf("SetModel after close: %v", err)
	}
	if err := sess.SetReasoningEffort("high"); err != nil {
		t.Fatalf("SetReasoningEffort after close: %v", err)
	}
	if gotModel, gotEffort := sess.currentProfile().Model(), sess.ReasoningEffort(); gotModel != model || gotEffort != effort {
		t.Fatalf("closed session changed to %s/%q, want %s/%q", gotModel, gotEffort, model, effort)
	}

	if sess.State() != SessionClosed {
		t.Fatalf("State = %v, want SessionClosed", sess.State())
	}
}
