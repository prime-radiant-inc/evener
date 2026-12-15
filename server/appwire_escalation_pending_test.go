package server

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

type deniedReadEnv struct{ execenv.ExecutionEnvironment }

func (deniedReadEnv) ReadFile(path string, _ *int, _ *int) (string, error) {
	return "", &sandbox.DeniedError{
		Mode:        sandbox.ModeReadOnly,
		Tool:        "read_file",
		Path:        path,
		Reason:      "outside the readable roots",
		ReasonKind:  sandbox.DenialOutsideReadRoots,
		GrantTarget: path,
	}
}

type escalationDriverAdapter struct{ toolCalls atomic.Int32 }

func (a *escalationDriverAdapter) Name() string { return "openai" }

func (a *escalationDriverAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	response := llm.Response{Provider: a.Name(), Model: req.Model, Message: llm.Assistant("done")}
	if requestHasTool(req, "read_file") && a.toolCalls.Add(1) == 1 {
		args, _ := json.Marshal(map[string]any{"path": "/outside"})
		response.Message = llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: "call-1", Name: "read_file", Arguments: args, Type: "function"},
		}}}
	}
	return response, nil
}

func (a *escalationDriverAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	response, err := a.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	stream := llm.NewChanStream(nil)
	stream.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
	for _, part := range response.Message.Content {
		if part.ToolCall != nil {
			stream.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: part.ToolCall})
			stream.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: part.ToolCall})
		}
	}
	stream.Send(llm.StreamEvent{Type: llm.StreamEventFinish, Response: &response})
	stream.CloseSend()
	return stream, nil
}

func TestSandboxEscalationPendingSurvivesDeniedActor(t *testing.T) {
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(&escalationDriverAdapter{})
	env := deniedReadEnv{execenv.NewLocalExecutionEnvironment(dir)}
	sess, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), env, agent.SessionConfig{StateDir: dir, Sandbox: "read-only"})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	sess.SetSubscriberCountFunc(func() int { return 1 })

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = sess.ProcessInput(context.Background(), "read the outside file", nil)
	}()
	testwait.Until(t, "a real pending escalation", func() bool {
		return len(sess.PendingEscalations()) == 1
	})
	id := sess.PendingEscalations()[0].EscalationID

	srv := NewServer(ServerConfig{})
	defer srv.Close()
	allowHumanActorProof(srv)
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetSandboxEscalationResolveFunc(sess.ResolveSandboxEscalation)
	srv.SetSandboxEscalationResolveAsFunc(sess.ResolveSandboxEscalationAs)

	params := appwire.SandboxEscalationResolveParams{Ref: "local:" + sess.ID(), EscalationID: id, Approve: true}
	if _, err := srv.handleAppSandboxEscalationResolve(context.Background(), params); err == nil {
		t.Fatal("a decision with no human proof was not refused")
	}
	if pending := sess.PendingEscalations(); len(pending) != 1 || pending[0].EscalationID != id {
		t.Fatalf("pending escalation after denial = %+v, want the original", pending)
	}

	params.ManagerProof = &appwire.SessionActorProof{Actor: appwire.SessionActor{Kind: "human"}}
	if _, err := srv.handleAppSandboxEscalationResolve(context.Background(), params); err != nil {
		t.Fatalf("human decision refused: %v", err)
	}
	if pending := sess.PendingEscalations(); len(pending) != 0 {
		t.Fatalf("pending escalation after human decision = %+v, want none", pending)
	}
	<-done
}
