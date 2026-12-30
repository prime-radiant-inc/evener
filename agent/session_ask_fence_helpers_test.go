package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/asktest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func seedAskFence(t *testing.T, s *Session, generation string) (context.Context, *appwire.PendingAskState) {
	t.Helper()
	ctx := seedDurableAdmissionAsk(t, s)
	s.SetBootGeneration(generation)
	_, pair := s.PendingAskSnapshot()
	return ctx, pair
}

func armLiveAskExecution(s *Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.execution.turnID = "turn-live"
}

// appendFenceAsk records a same-execution ask with the real transcript append
// door, then runs the real ask tool's live append. No provider scheduling is
// needed to place this specific admission-to-consumption interleaving.
func appendFenceAsk(t *testing.T, s *Session, callID, turnID string) {
	t.Helper()
	call := agenttest.AskUserCall(callID, agenttest.AskUserArgsValid())
	assistant := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}})
	assistant.TurnID = turnID
	result := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "ask_user", ToolCallID: callID, ToolState: asktest.CanonicalAskToolState(t, agenttest.AskUserArgsValid())}}}})
	result.TurnID = turnID
	for _, turn := range []schema.Turn{assistant, result} {
		if err := s.appendTurnAfterTranscriptWrite(turn, func() error {
			_, err := s.recordTranscriptLocked(turn, transcript.DoorDurable, transcript.PlaceInTurn(turnID))
			return err
		}, func() { s.history = append(s.history, turn) }); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	previous := s.execution.turnID
	s.execution.turnID = turnID
	s.mu.Unlock()
	res := s.reg.ExecuteCall(context.WithValue(tripwireCtx(t), ctxToolCallID, callID), s.env, call)
	s.mu.Lock()
	s.execution.turnID = previous
	s.mu.Unlock()
	if res.IsError {
		t.Fatalf("append ask failed: %+v", res)
	}
}

func assertFenceSurvivor(t *testing.T, s *Session, callID string) {
	t.Helper()
	_, state := s.PendingAskSnapshot()
	if s.askPendingCount() != 1 || len(state.Calls) != 1 || state.Calls[0].CallID != callID {
		t.Fatalf("survivors=%+v questionCount=%d", state, s.askPendingCount())
	}
}

func assertAskEvidence(t *testing.T, s *Session, id string, calls []appwire.PendingAskCall, legacy int) schema.Turn {
	t.Helper()
	for _, turn := range s.history {
		if turn.ClientMutationID == id && turn.AskResolution != nil {
			if !reflect.DeepEqual(turn.AskResolution.Calls, calls) || turn.AskResolution.LegacyCount != legacy {
				t.Fatalf("resolving turn=%+v want calls=%+v legacy=%d", turn, calls, legacy)
			}
			return turn
		}
	}
	t.Fatalf("no resolving evidence for %s", id)
	return schema.Turn{}
}

func requireAskFenceError(t *testing.T, err error, info appwire.ErrorInfo) {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error=%v, want typed %s", err, info)
	}
	data, ok := appwire.DecodedErrorData(wire.Data)
	if !ok || data.EvenerErrorInfo != info {
		t.Fatalf("error data=%+v, want %s", data, info)
	}
}

func newDurableAdmissionAskSessionWithAdapter(t *testing.T, cfg SessionConfig) (*Session, *fakeAdapter) {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
	})
	c.Register(adapter)
	cfg.StateDir = dir
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, adapter
}

func newDurableAdmissionAskSession(t *testing.T, cfg SessionConfig) *Session {
	sess, _ := newDurableAdmissionAskSessionWithAdapter(t, cfg)
	return sess
}

func seedDurableAdmissionAsk(t *testing.T, sess *Session) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("initial ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("initial ask pending count = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("initial state = %q, want %q", got, SessionAwaiting)
	}
	return ctx
}

func answerLinkRecords(t *testing.T, sess *Session) []schema.Turn {
	t.Helper()
	data, err := os.ReadFile(sess.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	var turns []schema.Turn
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		var kind struct {
			Kind string `json:"kind"`
		}
		if len(line) == 0 {
			continue
		}
		if err := json.Unmarshal(line, &kind); err != nil {
			t.Fatal(err)
		}
		if kind.Kind != "entry" {
			continue
		}
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			t.Fatal(err)
		}
		turns = append(turns, entry.Turn)
	}
	return turns
}

func answerLinkIDs(t *testing.T, turn schema.Turn) []string {
	t.Helper()
	raw, err := json.Marshal(turn)
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		AnswerToTurnIDs []string `json:"answer_to_turn_ids"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	return record.AnswerToTurnIDs
}
