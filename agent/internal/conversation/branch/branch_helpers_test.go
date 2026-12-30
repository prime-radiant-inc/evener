package branch_test

import (
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestMain(m *testing.M) {
	sessiontest.Main(m)
}

func loadMeta(t *testing.T, stateDir, id string) schema.SessionMeta {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta(%s): %v", id, err)
	}
	return meta
}

func storedTranscript(t *testing.T, stateDir, id string) transcriptview.Data {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(t.Context(), schema.SessionTranscriptPath(stateDir, id), stateDir)
	if err != nil {
		t.Fatalf("ReadTranscriptFull(%s): %v", id, err)
	}
	return data
}

func parentWithMeta(t *testing.T, configure func(*schema.SessionMeta)) (stateDir, parentID string) {
	t.Helper()
	stateDir, parentID = transcripttest.BuildParentSession(t)
	meta := loadMeta(t, stateDir, parentID)
	configure(&meta)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta(parent): %v", err)
	}
	return stateDir, parentID
}

func buildAsideParentSession(t *testing.T, plugins ...string) (stateDir, parentID string) {
	t.Helper()
	return parentWithMeta(t, func(meta *schema.SessionMeta) {
		meta.Config.Sandbox = "workspace-write"
		meta.Config.PluginDirs = plugins
	})
}

// Fork positions count every transcript entry. A live session can record
// environment context before the input that caused it.
func userInputPosition(t *testing.T, entries []transcript.Entry, input string) int {
	t.Helper()
	for i, entry := range entries {
		if entry.Turn.Kind == schema.TurnUserInput && entry.Turn.Message.Text() == input {
			return i + 1
		}
	}
	t.Fatalf("missing user input %q", input)
	return 0
}

func newParent(t *testing.T, cfg agent.SessionConfig) *agent.Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&agenttest.ExecutionAdapter{})
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), agenttest.RegisterSessionNamer(client))
	parent, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parent.Close)
	return parent
}

func restoreBranch(t *testing.T, stateDir string, meta schema.SessionMeta) *agent.Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&agenttest.ExecutionAdapter{})
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), agenttest.RegisterSessionNamer(client))
	session, err := agent.RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, agent.RestoreSessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	return session
}

func startClientTurn(t *testing.T, s *agent.Session, mutationID string, input ...appwire.InputItem) string {
	t.Helper()
	s.SetClientMutationStartWakeFunc(func() {})
	accepted, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: mutationID, ExpectedInstanceID: s.ID(),
		Input: input,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ran, err := s.ProcessClientMutationStart(t.Context(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}
	return accepted.Turn.ID
}
