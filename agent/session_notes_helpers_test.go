package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// Tool tests run against the real session registry without a transcript.
func newNotesToolSession(t *testing.T) *Session {
	t.Helper()
	return newNotesSession(t, SessionConfig{testOnly: sharingHostProbe(testConfig{})})
}

func newNotesSession(t *testing.T, cfg SessionConfig) *Session {
	t.Helper()
	c, _ := agenttest.OpenAIClient()
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func restoreSeededNotesSession(t *testing.T, stateDir string, meta schema.SessionMeta) *Session {
	t.Helper()
	c, _ := agenttest.OpenAIClient()
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	return restored
}

func resumeNotesSession(t *testing.T, live *Session, meta schema.SessionMeta) *Session {
	t.Helper()
	restored, err := RestoreSessionFromMeta(live.client, NewOpenAIProfile("gpt-5.2"), live.env, meta, live.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	return restored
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

// modelBoundText joins the messages replay.Expand would send to a provider for
// the session's current history, so a test can assert on exactly what the model
// would receive.
func modelBoundText(s *Session) string {
	turns := residentHistoryCopy(s)
	var b strings.Builder
	for _, m := range replay.Expand(turns, replay.Scope{}) {
		b.WriteString(m.Text())
		b.WriteString("\n")
	}
	return b.String()
}

func userRoleTextMessages(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role != llm.RoleUser {
			continue
		}
		if text := m.Text(); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func hasToolResultNamed(msgs []llm.Message, name string) bool {
	for _, m := range msgs {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Name == name {
				return true
			}
		}
	}
	return false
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
	timer := time.NewTimer(testwait.Budget(t))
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

// newTestNotesSession builds a minimal Session with the given working
// directory and empty notes state.
func newTestNotesSession(t *testing.T, cwd string) *Session {
	t.Helper()
	return &Session{env: execenv.NewLocalExecutionEnvironment(cwd)}
}

// Direct store fixtures publish without a metadata save.
func (s *Session) setAgentNote(note string) (stored string, changed bool) {
	stored, changed = s.stageAgentNote(note)
	s.publishStandaloneNotesCommit()
	return stored, changed
}

func (s *Session) removeSessionURL(id string) bool {
	removed := s.stageSessionURLRemove(id)
	if removed {
		s.publishStandaloneNotesCommit()
	}
	return removed
}

// sessionURLsForTest returns a copy of the session's URL list.
func (s *Session) sessionURLsForTest() []schema.SessionURL {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notes.StagedURLs()
}

// drainNotesEvents clears the seeded mutations' events so a later assertion
// that a rejected save emitted nothing cannot trip over seed traffic.
func drainNotesEvents(s *Session) {
	for {
		select {
		case _, open := <-s.Events():
			if !open {
				return
			}
		default:
			return
		}
	}
}
