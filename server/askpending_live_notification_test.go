package server

// TestAskUserLiveStatusFrameCarriesAskPending pins a production invariant that
// had no end-to-end coverage: when a live ask_user round ends the turn, the
// accompanying thread/status/changed("awaiting") notification carries
// AskPending=true. RoboRev flagged this as missing on #1740 (internal/
// appprojector/appwire_projection.go's threadStatus() helper never sets the
// field), which is true but not the whole picture: the projector is not
// supposed to set it (stampAskPendingOnStatusChange's own doc comment — "the
// projector maps events to notifications and holds no session handle, and
// the flag lives on the envelope"); the SERVER stamps it afterward from the
// live session, at every notification egress. This test drives a real
// agent.Session through a real ask_user round, bridged into a real *Server
// the way cmd/evener/serve.go wires it (ConsumeEventsLossless -> BridgeEvent,
// a ThreadEnvelopeSource whose PendingAskSnapshot() reads the session directly),
// and reads back the actual recorded notification to prove the stamp lands.
import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// oneShotAskUserAdapter answers the first model round that offers ask_user as
// a tool with a single ask_user call, then ends the answering turn. Toolless
// rounds such as session naming get a bare final response.
type oneShotAskUserAdapter struct {
	name string

	mu   sync.Mutex
	used bool
}

func (a *oneShotAskUserAdapter) Name() string { return a.name }

func (a *oneShotAskUserAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	offersAskUser := false
	for _, td := range req.Tools {
		if td.Name == "ask_user" {
			offersAskUser = true
			break
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.used && offersAskUser {
		return parityCommunicate("finished", "ack", true), nil
	}
	if !offersAskUser {
		return llm.Response{Provider: a.name, Model: req.Model, Message: llm.Assistant("done")}, nil
	}
	a.used = true
	args, _ := json.Marshal(map[string]any{
		"questions": []map[string]any{
			{
				"header":   "Direction",
				"question": "Which way?",
				"options": []map[string]any{
					{"label": "North", "description": "up"},
					{"label": "South", "description": "down"},
				},
			},
		},
	})
	return llm.Response{
		Provider: a.name,
		Model:    req.Model,
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{
					ID:        "call_1",
					Name:      "ask_user",
					Arguments: args,
					Type:      "function",
				},
			}},
		},
	}, nil
}

func (a *oneShotAskUserAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// sessionAskPendingEnvelopeSource is stubThreadEnvelopeSource with exactly one
// facet backed by a real session: PendingAskSnapshot. Every other facet stays at
// its stub zero value, so nothing else in the recorded frame can be mistaken
// for live session state this test did not set up.
type sessionAskPendingEnvelopeSource struct {
	stubThreadEnvelopeSource
	sess *agent.Session
}

func (s *sessionAskPendingEnvelopeSource) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	return s.sess.PendingAskSnapshot()
}

func TestAskUserLiveStatusFrameCarriesAskPending(t *testing.T) {
	dir := t.TempDir()
	adapter := &oneShotAskUserAdapter{name: "openai"}
	c := llm.NewClient()
	c.Register(adapter)
	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	srv := NewServer(ServerConfig{AppReplaySize: 100})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetThreadEnvelopeSource(&sessionAskPendingEnvelopeSource{sess: sess})
	sess.SetExecutionStartedFunc(srv.SetProcessingTurn)

	drained := make(chan struct{})
	asked := make(chan struct{})
	var atAnswer int
	var pendingAfterAnswer bool
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		BridgeEvent(srv, ev, nil)
		if ev.Kind == events.EventSessionEnd && srv.envelopeAskPending() {
			close(asked)
		}
		if ev.Kind == events.EventUserInput {
			atAnswer = len(srv.AppNotificationsAfter(0, sess.ID()))
			pendingAfterAnswer = srv.envelopeAskPending()
		}
	}, func() { close(drained) })

	// TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "which way should we go?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.HasPendingAsk(); !got {
		t.Fatalf("live HasPendingAsk() = %v, want true (test setup broken)", got)
	}
	select {
	case <-asked:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	srv.SetProcessing(false)
	beforeAnswer := len(srv.AppNotificationsAfter(0, sess.ID()))
	srv.SetProcessing(true)
	if _, err := sess.ProcessInput(ctx, "North", nil); err != nil {
		t.Fatal(err)
	}

	// Close drains and closes the events channel once every in-flight emitter
	// has finished; waiting on drained is the deterministic point at which
	// the bridge goroutine has processed everything ProcessInput emitted,
	// including the EventSessionEnd this round's ask boundary settles on.
	sess.Close()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Fatal("event bridge never drained")
	}

	var awaiting *appwire.ThreadStatusChangedParams
	for _, s := range statusNotifications(t, srv, sess.ID()) {
		if s.Status.Type == appwire.ThreadStatusAwaiting {
			awaiting = &s
			break
		}
	}
	if awaiting == nil {
		t.Fatal("no thread/status/changed(awaiting) was recorded for the ask_user round ending")
	}
	if awaiting.AskPending == nil {
		t.Fatal("the live thread/status/changed(awaiting) frame carries no AskPending at all")
	}
	if !*awaiting.AskPending {
		t.Fatal("the live thread/status/changed(awaiting) frame says AskPending=false, want true")
	}
	if atAnswer <= beforeAnswer || pendingAfterAnswer || sess.HasPendingAsk() {
		t.Fatalf("answer setup: before=%d after=%d pending=%t", beforeAnswer, atAnswer, pendingAfterAnswer)
	}
	var activeID string
	var cleared bool
	for _, n := range srv.AppNotificationsAfter(0, sess.ID())[beforeAnswer:atAnswer] {
		if n.Notification.Method != appwire.NotifyThreadStatusChanged {
			continue
		}
		var status appwire.ThreadStatusChangedParams
		if err := json.Unmarshal(n.Notification.Params, &status); err != nil {
			t.Fatal(err)
		}
		if activeID == "" {
			activeID = status.ActiveTurnID
		}
		cleared = status.Status.Type == appwire.ThreadStatusActive && status.AskPending != nil && !*status.AskPending && activeID != "" && status.ActiveTurnID == activeID
	}
	if !cleared {
		t.Fatal("no active status cleared the question by the accepted input")
	}
}
