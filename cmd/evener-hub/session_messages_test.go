package hub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// messageHub is a hub whose roster holds a sender and one receiver with a real
// daemon and session behind it.
type messageHub struct {
	owner     *sessionOperations
	receiver  string
	delivered []agent.PeerMessage
}

func newMessageHub(t *testing.T, others ...hubcore.LiveEntry) *messageHub {
	t.Helper()
	client := llm.NewClient()
	client.Register(&peersCallingAdapter{})
	stateDir, workDir := t.TempDir(), t.TempDir()
	session, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{StateDir: stateDir, Sandbox: "off"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	h := &messageHub{receiver: "local:" + session.ID()}
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	t.Cleanup(daemon.Close)
	identity, err := daemonserver.PrepareAppIdentityForRef("local", session.ID(), h.receiver, session.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("1@messages"), nil)
	daemon.UpdateSessionInfo(session.ID(), "", "")
	daemon.SetState("idle")
	daemon.SetSessionTools(func() *agent.Session { return session })
	daemon.WireTranscriptHistory(session)
	daemon.SetSessionMessageFunc(func(m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
		h.delivered = append(h.delivered, m)
		return appwire.SessionMessageWoken, nil
	})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(upstream.Close)

	entry := rendezvous.Entry{PID: 1, Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: session.ID(), SessionID: session.ID(), WorkspaceRef: h.receiver, InstanceID: session.ID(), HubToken: "test-token", WorkingDir: workDir, StateDir: stateDir}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: entry, SessionID: session.ID()}}
	}, upstream.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)
	roster := append([]hubcore.LiveEntry{{Entry: entry, SessionID: session.ID(), Status: "idle"}, peerEntry(1, "caller")}, others...)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test", PeerMessaging: true, Roster: hubcore.NewRosterWithEntries(roster...)})
	h.owner = &sessionOperations{cfg: cfg, sources: sources, hubID: "hub-test", resolve: NewWebServer(cfg).resolveTopLevelSessionRef}
	h.owner.install()
	// A running hub retains a relay to every daemon, which keeps its binding live.
	ref, err := appwire.ParseRef(h.receiver)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := source.AcquireRelaySession(ref)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Close)
	read, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: h.receiver, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	if !read.Handoff.Commit() {
		t.Fatal("initial relay snapshot was not committed")
	}
	return h
}

func (h *messageHub) send(t *testing.T, request appwire.SessionMessageRequest) (*appwire.SessionMessageResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, sessionBindingContextKey{}, appwire.SessionBinding{Ref: "local:caller", InstanceID: "caller", BindingID: "caller-binding"})
	response, err := h.owner.Invoke(ctx, appwire.ManagerView{Ref: "local:caller"}, appwire.SessionOperationRequest{Message: &request})
	return response.Message, err
}

func TestSessionMessageNamesTheAuthenticatedSender(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	got, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "Are you touching the parser?"})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Delivery != appwire.SessionMessageWoken || got.MessageID != "m1" {
		t.Fatalf("receipt = %+v", got)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered = %+v", h.delivered)
	}
	m := h.delivered[0]
	if m.FromRef != "local:caller" || m.FromName != "caller" || m.FromProject != "caller" || m.Text != "Are you touching the parser?" {
		t.Fatalf("message = %+v", m)
	}
	if n := provenance.SessionMessages(m.Provenance); n != 1 {
		t.Fatalf("lineage holds %d messages, want this one", n)
	}
}

func TestSessionMessageRefusals(t *testing.T) {
	t.Parallel()
	crashed := peerEntry(2, "crashed")
	crashed.Crashed = true
	parent := peerEntry(3, "parent")
	parent.RunningSubagentIDs = []string{"child"}
	h := newMessageHub(t, crashed, parent, peerEntry(4, "archived"))
	archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := archive.Set("", "session", "archived", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.owner.cfg.Archive = archive

	var exhausted *provenance.Causal
	for n := range maxLineageSessionMessages {
		exhausted = provenance.WithSessionMessage(exhausted, "local:caller", fmt.Sprintf("hop-%d", n))
	}
	for name, request := range map[string]appwire.SessionMessageRequest{
		"itself":            {Ref: "local:caller"},
		"delegate":          {Ref: "local:child"},
		"unknown":           {Ref: "local:nobody"},
		"crashed":           {Ref: "local:crashed"},
		"archived":          {Ref: "local:archived"},
		"another host":      {Ref: "elsewhere:session"},
		"not a ref":         {Ref: "nonsense"},
		"no text":           {Ref: h.receiver, Text: " \n"},
		"too long":          {Ref: h.receiver, Text: strings.Repeat("x", maxSessionMessageBytes+1)},
		"exhausted lineage": {Ref: h.receiver, Provenance: exhausted},
	} {
		request.ClientMutationID = name
		if request.Text == "" {
			request.Text = "hello"
		}
		if _, err := h.send(t, request); err == nil {
			t.Errorf("%s: message accepted", name)
		}
	}
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, Text: "hello"}); err == nil {
		t.Error("a message without an ID was accepted")
	}
	h.owner.cfg.PeerMessaging = false
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "off", Text: "hello"}); err == nil {
		t.Error("message accepted with the hub switch off")
	}
	if len(h.delivered) != 0 {
		t.Fatalf("refused messages were delivered: %+v", h.delivered)
	}
}

func TestSessionMessageRateLimit(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	now := peerEpoch
	h.owner.messageRates.now = func() time.Time { return now }
	send := func(id string) error {
		_, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: id, Text: "hello"})
		return err
	}
	for n := range maxSessionMessagesPerWindow {
		if err := send(fmt.Sprintf("m%d", n)); err != nil {
			t.Fatalf("message %d: %v", n, err)
		}
	}
	if err := send("one-too-many"); err == nil {
		t.Fatal("a message past the rate limit was accepted")
	}
	if err := send("m0"); err != nil {
		t.Fatalf("a retry was counted as a new message: %v", err)
	}
	now = now.Add(sessionMessageWindow + time.Second)
	if err := send("later"); err != nil {
		t.Fatalf("message after the window: %v", err)
	}
}

func TestSessionMessageResumesAnExitedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := buildRPCParentSessionWithWorkingDir(t, filepath.Join(root, "projects", "project-past-0000000000"), t.TempDir())
	h := newMessageHub(t)
	h.owner.cfg.Past = newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	h.owner.cfg.RunDir = t.TempDir()
	resumed := ""
	h.owner.cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		resumed = req.SessionID
		return rendezvous.Entry{}, nil
	}}
	// Archiving by age would refuse this old fixture before it is resumed.
	archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := archive.Set("", "session", sessionID, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.owner.cfg.Archive = archive
	h.owner.resolve = NewWebServer(h.owner.cfg).resolveTopLevelSessionRef

	// The spawner publishes no daemon, so only the resume is observable.
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: "local:" + sessionID, ClientMutationID: "m1", Text: "hello"}); err == nil {
		t.Fatal("message accepted with no daemon to take it")
	}
	if resumed != sessionID {
		t.Fatalf("resumed %q, want the exited session", resumed)
	}
}
