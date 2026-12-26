package server

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// TestQueuedInputRunsAfterItsWakeIsDropped is the kata's acceptance case, driven
// through the real seams rather than through a stand-in for the serve loop.
//
// A message the client queued is durably accepted while the one input slot is
// occupied, so its wake is dropped. The assertions then follow the message the
// rest of the way: the re-armed wake lands, it names this session, and the work
// it names is really there and really runs.
//
// The wake wiring below is the exact callback cmd/evener/serve.go:690-692
// installs, so this test exercises the production seam and not a paraphrase of
// it. There is deliberately no consumer loop here: a hand-written reader that
// branched on message kind would be a second implementation of the serve loop,
// free to drift from the real one while staying green.
func TestQueuedInputRunsAfterItsWakeIsDropped(t *testing.T) {
	const queuedText = "run me even though my wake was dropped"

	adapter := &queuedInputRecordingAdapter{}
	stateDir := t.TempDir()
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := agent.NewSession(
		client,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(stateDir),
		agent.SessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	srv := NewServer(ServerConfig{})
	sess.SetPendingUserInputWakeFunc(func() { srv.SubmitPendingUserInput(sess.ID()) })

	// Occupy the one slot, exactly as a job-completion notification does while a
	// question is pending. That occupant is what makes the wake below drop.
	srv.SubmitContinuation("session-1", "keep the slot busy")

	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID:   "cm-queued-under-full-slot",
		ExpectedInstanceID: sess.ID(),
		Input:              []appwire.InputItem{{Type: "text", Text: queuedText}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}

	// The serve loop consumes the occupant, freeing the slot.
	if occupant := <-srv.InputCh(); occupant.Kind != agent.EntryGoalContinuation {
		t.Fatalf("first message Kind = %v, want EntryGoalContinuation (the occupant)", occupant.Kind)
	}

	select {
	case msg := <-srv.InputCh():
		if !msg.QueuedInput {
			t.Fatalf("message = %#v, want QueuedInput", msg)
		}
		if msg.SessionID != sess.ID() {
			t.Fatalf("SessionID = %q, want this session %q", msg.SessionID, sess.ID())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the queued message was durably accepted and its wake dropped; nothing ever came back for it, so %q runs never", queuedText)
	}

	_, ran, err := sess.ProcessPendingUserInput(context.Background(), nil)
	if err != nil {
		t.Fatalf("ProcessPendingUserInput: %v", err)
	}
	if !ran {
		t.Fatal("the redelivered wake named no runnable work; it arrived, but too late or for the wrong session")
	}
	if !adapter.sawText(queuedText) {
		t.Fatalf("the turn ran but the model never saw %q; the wake landed and the payload did not", queuedText)
	}
}

// queuedInputRecordingAdapter ends every turn immediately and records the
// request text it was given, so a test can assert the queued payload actually
// reached the model rather than trusting that a turn ran.
type queuedInputRecordingAdapter struct {
	mu   sync.Mutex
	seen []string
}

func (a *queuedInputRecordingAdapter) Name() string { return "openai" }

func (a *queuedInputRecordingAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	var text strings.Builder
	for _, msg := range req.Messages {
		for _, part := range msg.Content {
			text.WriteString(part.Text)
			text.WriteString("\n")
		}
	}
	a.mu.Lock()
	a.seen = append(a.seen, text.String())
	a.mu.Unlock()

	if !requestHasTool(req, "communicate") {
		return llm.Response{
			Provider: a.Name(),
			Model:    req.Model,
			Message:  llm.Assistant(`{"name":"queued input wake"}`),
		}, nil
	}
	args, _ := json.Marshal(map[string]any{
		"content": "done",
		"next":    "send_and_end_turn",
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []string{},
		},
	})
	return llm.Response{
		Provider: a.Name(),
		Model:    req.Model,
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{
					ID:        "communicate-queued-input",
					Name:      "communicate",
					Arguments: args,
					Type:      "function",
				},
			}},
		},
	}, nil
}

func (a *queuedInputRecordingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *queuedInputRecordingAdapter) sawText(want string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, seen := range a.seen {
		if strings.Contains(seen, want) {
			return true
		}
	}
	return false
}
