package agent

import (
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// restoreSavedSession restores a session from its files on disk, with a model
// that answers every request and records it.
func restoreSavedSession(t *testing.T, stateDir, id string) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatalf("load session meta: %v", err)
	}
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }}
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := RestoreSessionFromMeta(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
	if err != nil {
		t.Fatalf("restore session: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, adapter
}

// appendSavedTurn appends a turn to a session's transcript while no session
// runs it.
func appendSavedTurn(t *testing.T, stateDir, id string, turn schema.Turn) {
	t.Helper()
	writer, _, err := transcript.OpenWriterForSession(schema.SessionTranscriptPath(stateDir, id), id)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("append turn: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
}

// Attention a copied prefix still owes belongs to the source session: it wakes
// the source and never the copy. The copy's model reads it with the person's
// next message, and attention the copy is owed itself wakes it as usual.
func TestCopiedSessionLeavesInheritedAttentionToItsSource(t *testing.T) {
	t.Parallel()
	const reportID = "delegate:dlg_source/delivery/1"
	const reportText = `<delegate-notification delegate_id="dlg_source" kind="report">SOURCE_REPORT</delegate-notification>`

	for name, tc := range map[string]struct {
		after []schema.Turn // recorded behind the report before the copy is taken
		copy  func(stateDir, sourceID string) (string, error)
	}{
		"aside": {
			copy: func(stateDir, sourceID string) (string, error) { return AsideSession(stateDir, sourceID) },
		},
		"aside after a compaction": {
			after: []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nearlier work\n[END SUMMARY]"))},
			copy:  func(stateDir, sourceID string) (string, error) { return AsideSession(stateDir, sourceID) },
		},
		"edit fork": {
			after: []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("third task"))},
			copy: func(stateDir, sourceID string) (string, error) {
				id, _, err := ForkSessionAtUserTurn(stateDir, sourceID, 6, "")
				return id, err
			},
		},
		"copy of a copy": {
			copy: func(stateDir, sourceID string) (string, error) {
				id, err := AsideSession(stateDir, sourceID)
				if err != nil {
					return "", err
				}
				return AsideSession(stateDir, id)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir, sourceID := buildParentSession(t)
			report := schema.NewTurn(schema.TurnSteering, llm.User(reportText))
			report.AttentionID = reportID
			for _, turn := range append([]schema.Turn{report}, tc.after...) {
				appendSavedTurn(t, stateDir, sourceID, turn)
			}
			copyID, err := tc.copy(stateDir, sourceID)
			if err != nil {
				t.Fatalf("copy session: %v", err)
			}

			source, _ := restoreSavedSession(t, stateDir, sourceID)
			if wake, _, pending := attentionRailState(source); !wake || pending != 1 {
				t.Errorf("restarted source: wake %t with %d pending, want its report to wake it", wake, pending)
			}

			copied, adapter := restoreSavedSession(t, stateDir, copyID)
			if wake, _, pending := attentionRailState(copied); wake || pending != 0 || copied.sessionWorkPending() {
				t.Errorf("restored copy: wake %t with %d pending, want nothing to start a turn", wake, pending)
			}
			if _, err := copied.ProcessInput(t.Context(), "a question of my own", nil); err != nil {
				t.Fatalf("process the person's message: %v", err)
			}
			if !slices.ContainsFunc(adapter.Requests(), func(req llm.Request) bool {
				carries := func(text string) bool {
					return slices.ContainsFunc(req.Messages, func(m llm.Message) bool { return strings.Contains(m.Text(), text) })
				}
				return carries("SOURCE_REPORT") && carries("a question of my own")
			}) {
				t.Error("no request carried the inherited report together with the person's message")
			}

			armOneRootAttention(t, copied, "dlg_own", "delegate:dlg_own/delivery/1")
			if wake, _, pending := attentionRailState(copied); !wake || pending != 1 {
				t.Errorf("copy's own report: wake %t with %d pending, want it to wake the copy", wake, pending)
			}
			copied.Close()
			restarted, _ := restoreSavedSession(t, stateDir, copyID)
			if wake, _, pending := attentionRailState(restarted); !wake || pending != 1 {
				t.Errorf("restarted copy: wake %t with %d pending, want its own report alone to wake it", wake, pending)
			}
		})
	}
}
