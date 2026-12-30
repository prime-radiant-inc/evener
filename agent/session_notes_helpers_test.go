package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// newNotesToolSession builds a minimal Session with a real registry, suitable
// for invoking the notes tools through sess.reg.ExecuteCall (mirroring
// testGoalSession in session_tools_goal_test.go).
func newNotesToolSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

// notesToolExec invokes a notes tool through the session registry.
func notesToolExec(ctx context.Context, t *testing.T, s *Session, id, name string, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	res := s.reg.ExecuteCall(ctx, s.env, llm.ToolCallData{
		ID:        id,
		Name:      name,
		Arguments: json.RawMessage(raw),
	})
	if res.IsError {
		t.Fatalf("%s: unexpected error: %s", name, res.Output)
	}
	return res.Output
}

// agentNoteForTest reads the stored agent note under the session lock.
func (s *Session) agentNoteForTest() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, agent, _, _ := s.notes.Staged().Values()
	return agent
}

// nextNotesEvent returns the next NOTES_UPDATED or URLS_UPDATED event payload.
func nextNotesEvent(t *testing.T, sess *Session, want events.EventKind) events.EventData {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatalf("session event stream closed before %s", want)
			}
			if ev.Kind != want {
				continue
			}
			return ev.Data
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", want)
		}
	}
}

func newDurableHumanNoteSession(t *testing.T) *Session {
	t.Helper()
	s := newNotesToolSession(t)
	s.stateDir = t.TempDir()
	store, err := newClientMutationStore(s.stateDir, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.clientMutations = store
	return s
}

func isHumanNoteConflict(err error) bool {
	var wire appwire.WireError
	return errors.As(err, &wire) && wire.Code == appwire.CodeConflict
}

func saveHumanNoteWithLostResponse(t *testing.T, s *Session, id, note string) {
	t.Helper()
	s.clientMutations.Faults.AfterEffectSnapshotRename = func() error { return errors.New("lost response") }
	if _, err := s.SetHumanNote(id, note); err == nil {
		t.Fatal("missing fault")
	}
}

func reloadHumanNoteStore(t *testing.T, s *Session) {
	t.Helper()
	store, err := newClientMutationStore(s.stateDir, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.clientMutations = store
	s.restoreDurableClientMutationQueues()
}
