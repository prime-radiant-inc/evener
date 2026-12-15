package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	agentsandbox "primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

type deniedReadEnv struct{ execenv.ExecutionEnvironment }

func (deniedReadEnv) ReadFile(path string, _ *int, _ *int) (string, error) {
	return "", &agentsandbox.DeniedError{
		Mode:        agentsandbox.ModeReadOnly,
		Tool:        "read_file",
		Path:        path,
		Reason:      "outside the readable roots",
		ReasonKind:  agentsandbox.DenialOutsideReadRoots,
		GrantTarget: path,
	}
}

func requestHasTool(req llm.Request, name string) bool {
	for _, tool := range req.Tools {
		if tool.Name == name {
			return true
		}
	}
	return false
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

type sessionEscalationSource struct {
	relayLifecycleSource
	sess *agent.Session
}

func (s *sessionEscalationSource) ID() string { return "local" }

func (s *sessionEscalationSource) ResolveSandboxEscalation(_ context.Context, params appwire.SandboxEscalationResolveParams) error {
	return s.sess.ResolveSandboxEscalation(params.EscalationID, params.Approve)
}

func TestSessionDecisionLeavesRealPendingEscalationForHuman(t *testing.T) {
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

	cfg := testWebConfig(t, hubcore.WebConfig{
		AuthToken:   matrixFixtureCredential,
		ResumeLocks: hubcore.NewResumeLocks(),
	})
	srv, web := startHubRPCTestServer(t, cfg)
	t.Cleanup(srv.Close)
	web.sources.Add(&sessionEscalationSource{sess: sess})
	web.sources.Add(appsource.NewLocalDaemonSourceWithEntries("session-source", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{
			Entry:     rendezvous.Entry{HubToken: matrixSessionTicket, SessionID: "sess-1", WorkspaceRef: "local:sess-1"},
			SessionID: "sess-1",
		}}
	}, nil))

	sessionClient := matrixDial(t, srv, matrixBearer(matrixSessionTicket), "")
	if err := matrixEscalationID(sessionClient, id); err == nil {
		t.Fatal("session decision was not refused")
	}
	if pending := sess.PendingEscalations(); len(pending) != 1 || pending[0].EscalationID != id {
		t.Fatalf("pending escalation after session denial = %+v, want the original", pending)
	}

	cookie := matrixCookie(t, srv)
	humanClient := matrixDial(t, srv, http.Header{"Cookie": []string{cookie.Name + "=" + cookie.Value}}, "token="+url.QueryEscape(matrixFixtureCredential))
	if err := matrixEscalationID(humanClient, id); err != nil {
		t.Fatalf("human decision refused: %v", err)
	}
	if pending := sess.PendingEscalations(); len(pending) != 0 {
		t.Fatalf("pending escalation after human decision = %+v, want none", pending)
	}
	<-done
}
