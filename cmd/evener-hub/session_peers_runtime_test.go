package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// peersCallingAdapter lists peers once, then ends the turn, keeping what the
// tool returned to the model.
type peersCallingAdapter struct {
	called bool
	result string
}

func (*peersCallingAdapter) Name() string { return "openai" }
func (*peersCallingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *peersCallingAdapter) Complete(_ context.Context, r llm.Request) (llm.Response, error) {
	if len(r.Tools) == 0 {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Peers"}}}}, nil
	}
	if !a.called {
		a.called = true
		return activityRelayTool("job_list", map[string]any{"peers": map[string]any{}}), nil
	}
	for _, message := range r.Messages {
		for _, part := range message.Content {
			if part.ToolResult == nil {
				continue
			}
			if text, ok := part.ToolResult.Content.(string); ok {
				a.result = text
			}
		}
	}
	return activityRelayTool("communicate", map[string]any{"content": "done", "next": "send_and_end_turn"}), nil
}

// TestOrdinarySessionListsPeersThroughRealHub drives job_list from a model
// turn, through the daemon's hub binding, to the hub's roster and back.
func TestOrdinarySessionListsPeersThroughRealHub(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	adapter := &peersCallingAdapter{}
	client := llm.NewClient()
	client.Register(adapter)
	stateDir, workDir := t.TempDir(), t.TempDir()
	session, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{StateDir: stateDir, Sandbox: "off", PeerMessaging: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	ref := "local:" + session.ID()
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	t.Cleanup(daemon.Close)
	identity, err := daemonserver.PrepareAppIdentityForRef("local", session.ID(), ref, session.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("1@peers"), nil)
	daemon.UpdateSessionInfo(session.ID(), "", "")
	daemon.SetState("idle")
	daemon.SetWorkingDir(workDir)
	daemon.SetSessionTools(func() *agent.Session { return session })
	daemon.WireTranscriptHistory(session)
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(upstream.Close)

	entry := rendezvous.Entry{PID: 1, Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: session.ID(), SessionID: session.ID(), WorkspaceRef: ref, InstanceID: session.ID(), HubToken: "test-token", WorkingDir: workDir, StateDir: stateDir}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: session.ID()}}
	}, upstream.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)
	other := peerEntry(2, "other")
	other.AgentNote = "Rebuilding the parser"
	cfg := testWebConfig(t, hubcore.WebConfig{
		HubID: "hub-test", PeerMessaging: true,
		Roster: hubcore.NewRosterWithEntries(hubcore.LiveEntry{Entry: entry, SessionID: session.ID(), Status: "active"}, other),
	})
	web := NewWebServer(cfg)
	_ = newHubAppServerWithNavigation(cfg, sources, web.navigation, web.resolveTopLevelSessionRef)
	parsed, err := appwire.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := source.AcquireRelaySession(parsed)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	read, err := lease.Read(ctx, appwire.ThreadReadParams{Ref: ref, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	if !read.Handoff.Commit() {
		t.Fatal("initial relay snapshot was not committed")
	}

	if _, err := session.ProcessInput(ctx, "who else is working?", nil); err != nil {
		t.Fatal(err)
	}
	var got appwire.SessionPeersResponse
	if err := json.Unmarshal([]byte(adapter.result), &got); err != nil {
		t.Fatalf("model received %q: %v", adapter.result, err)
	}
	if len(got.Peers) != 1 || got.Peers[0].Ref != "local:other" || got.Peers[0].Whiteboard != other.AgentNote {
		t.Fatalf("peers = %+v, want only the other session", got.Peers)
	}
}
