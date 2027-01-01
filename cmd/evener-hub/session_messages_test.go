package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// messageHub is a hub whose roster holds a sender and one receiver with a real
// daemon and session behind it.
type messageHub struct {
	owner    *sessionOperations
	receiver string
	// caller is the session the hub sends as; an empty value is the test
	// caller.
	caller    string
	delivered []agent.PeerMessage
	answer    error // what the receiving session returns instead of a receipt
}

func newMessageHub(t *testing.T, others ...hubcore.LiveEntry) *messageHub {
	t.Helper()
	h := &messageHub{}
	receiver := startMessageDaemon(t, &peersCallingAdapter{}, func(_ *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
		h.delivered = append(h.delivered, m)
		return appwire.SessionMessageWoken, h.answer
	})
	h.receiver = receiver.entry.WorkspaceRef
	h.owner = newMessageOperations(t, []messageDaemon{receiver}, append([]hubcore.LiveEntry{peerEntry(1, "caller")}, others...)...)
	return h
}

// messageDaemon is one real session behind its daemon, which a test can
// re-identify the way a Clear does.
type messageDaemon struct {
	session *agent.Session
	entry   rendezvous.Entry
	daemon  *daemonserver.Server
}

func startMessageDaemon(t *testing.T, adapter llm.ProviderAdapter, accept func(*agent.Session, agent.PeerMessage) (appwire.SessionMessageDelivery, error)) messageDaemon {
	t.Helper()
	return startMessageDaemonIn(t, adapter, accept, t.TempDir())
}

// startMessageDaemonIn is startMessageDaemon for a session that works in
// workDir.
func startMessageDaemonIn(t *testing.T, adapter llm.ProviderAdapter, accept func(*agent.Session, agent.PeerMessage) (appwire.SessionMessageDelivery, error), workDir string) messageDaemon {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	stateDir := t.TempDir()
	session, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{StateDir: stateDir, Sandbox: "off", MaxSubagentDepth: 2, PeerMessaging: true})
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
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("1@messages"), nil)
	daemon.UpdateSessionInfo(session.ID(), "", "")
	daemon.SetState("idle")
	daemon.SetSessionTools(func() *agent.Session { return session })
	daemon.WireTranscriptHistory(session)
	daemon.SetSessionMessageFunc(func(m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
		return accept(session, m)
	})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(upstream.Close)
	return messageDaemon{session: session, entry: rendezvous.Entry{PID: 1, Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: session.ID(), SessionID: session.ID(), WorkspaceRef: ref, InstanceID: session.ID(), HubToken: "test-token", WorkingDir: workDir, StateDir: stateDir}, daemon: daemon}
}

// newMessageOperations is a hub bound to daemons, whose roster also lists
// others.
func newMessageOperations(t *testing.T, daemons []messageDaemon, others ...hubcore.LiveEntry) *sessionOperations {
	t.Helper()
	var entries []appsource.LocalDaemonEntry
	var roster []hubcore.LiveEntry
	for i, d := range daemons {
		d.entry.PID = 1000 + i // the roster keys its sessions by process
		entries = append(entries, appsource.LocalDaemonEntry{Entry: d.entry, SessionID: d.entry.SessionID})
		roster = append(roster, hubcore.LiveEntry{Entry: d.entry, SessionID: d.entry.SessionID, Status: "idle"})
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry { return entries }, http.DefaultClient)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test", PeerMessaging: true, Roster: hubcore.NewRosterWithEntries(append(roster, others...)...)})
	owner := &sessionOperations{cfg: cfg, sources: sources, hubID: "hub-test", resolve: NewWebServer(cfg).resolveTopLevelSessionRef}
	owner.navigation = newTestNavigationService(t, newTestNavigationSource(peerEpoch))
	owner.install()
	// A running hub retains a relay to every daemon, which keeps its binding live.
	for _, d := range daemons {
		ref, err := appwire.ParseRef(d.entry.WorkspaceRef)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := source.AcquireRelaySession(ref)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Close)
		read, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: d.entry.WorkspaceRef, Subscribe: true})
		if err != nil {
			t.Fatal(err)
		}
		if !read.Handoff.Commit() {
			t.Fatal("initial relay snapshot was not committed")
		}
	}
	return owner
}

// forwardingAdapter answers every turn by messaging the same session, then ends
// the turn.
type forwardingAdapter struct{ to string }

func (*forwardingAdapter) Name() string { return "openai" }
func (*forwardingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *forwardingAdapter) Complete(_ context.Context, r llm.Request) (llm.Response, error) {
	if len(r.Tools) == 0 {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Loop"}}}}, nil
	}
	for _, part := range r.Messages[len(r.Messages)-1].Content {
		if part.ToolResult != nil {
			return activityRelayTool("communicate", map[string]any{"content": "done", "next": "send_and_end_turn"}), nil
		}
	}
	return activityRelayTool("delegate_send", map[string]any{"to": a.to, "content": "your turn"}), nil
}

// Sessions that always answer each other keep exchanging without their
// users: no exchange limit ends the conversation, so the twelfth message is
// delivered like the first, however many sessions it passes through.
func TestSessionMessageNoExchangeLimit(t *testing.T) {
	t.Parallel()
	const want = 12
	for _, size := range []int{2, 3} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			delivered := 0
			var woken []*agent.Session
			adapters := make([]*forwardingAdapter, size)
			daemons := make([]messageDaemon, size)
			for i := range daemons {
				adapters[i] = &forwardingAdapter{}
				daemons[i] = startMessageDaemon(t, adapters[i], func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
					delivered++
					woken = append(woken, s)
					return s.AcceptPeerMessage(m)
				})
			}
			for i := range adapters {
				adapters[i].to = daemons[(i+1)%size].entry.WorkspaceRef
			}
			newMessageOperations(t, daemons)

			if _, err := daemons[0].session.ProcessInput(ctx, "start", nil); err != nil {
				t.Fatal(err)
			}
			for len(woken) > 0 && delivered < want {
				next := woken[0]
				woken = woken[1:]
				if _, _, err := next.ProcessPendingUserInput(ctx, nil); err != nil {
					t.Fatal(err)
				}
			}
			if delivered != want {
				t.Fatalf("delivered %d messages, want the exchange to continue through %d", delivered, want)
			}
		})
	}
}

// delegatingForwardAdapter routes each incoming peer message through an
// existing subagent (EntryDelegateAttention -> parent EntryNotification)
// before replying to its peer, exercising autonomous subagent ping-pong.
type delegatingForwardAdapter struct {
	parentID     string
	to           string
	childID      string
	forwardTurns atomic.Int64
}

func (*delegatingForwardAdapter) Name() string { return "openai" }
func (*delegatingForwardAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *delegatingForwardAdapter) Complete(_ context.Context, r llm.Request) (llm.Response, error) {
	if len(r.Tools) == 0 {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Loop"}}}}, nil
	}
	if r.SessionID != a.parentID {
		for _, part := range r.Messages[len(r.Messages)-1].Content {
			if part.ToolResult != nil {
				return activityRelayTool("communicate", map[string]any{"content": "done", "next": "send_and_end_turn"}), nil
			}
		}
		return activityRelayTool("communicate", map[string]any{"content": "helper checked", "next": "send_and_end_turn"}), nil
	}
	last := r.Messages[len(r.Messages)-1]
	for _, part := range last.Content {
		if part.ToolResult != nil {
			if part.ToolResult.Name == "delegate" || (part.ToolResult.Name == "delegate_send" && strings.HasPrefix(a.childID, "dlg_") && !strings.Contains(fmt.Sprint(part.ToolResult.Content), "delivery")) {
				return activityRelayTool("communicate", map[string]any{"content": "waiting on helper", "next": "log_quietly_and_end_turn"}), nil
			}
			return activityRelayTool("communicate", map[string]any{"content": "done", "next": "send_and_end_turn"}), nil
		}
	}
	text := last.Text()
	if strings.Contains(text, "spawn helper") {
		return activityRelayTool("delegate", map[string]any{"prompt": "stand by", "delegation_allowance": 0}), nil
	}
	if strings.Contains(text, "ready") {
		return activityRelayTool("communicate", map[string]any{"content": "ready", "next": "send_and_end_turn"}), nil
	}
	if strings.Contains(text, "<agent-peer-message") {
		return activityRelayTool("delegate_send", map[string]any{"to": a.childID, "content": "check", "max_wait_ms": 0}), nil
	}
	a.forwardTurns.Add(1)
	return activityRelayTool("delegate_send", map[string]any{"to": a.to, "content": "your turn"}), nil
}

// goalForwardAdapter finishes the peer-message carrier turn and sends its peer
// reply on the subsequent autonomous goal continuation turn.
type goalForwardAdapter struct{ to string }

func (*goalForwardAdapter) Name() string { return "openai" }
func (*goalForwardAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *goalForwardAdapter) Complete(_ context.Context, r llm.Request) (llm.Response, error) {
	if len(r.Tools) == 0 {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Loop"}}}}, nil
	}
	last := r.Messages[len(r.Messages)-1]
	for _, part := range last.Content {
		if part.ToolResult != nil {
			return activityRelayTool("communicate", map[string]any{"content": "waiting on peer", "next": "send_and_await_answer"}), nil
		}
	}
	if strings.Contains(last.Text(), "<agent-peer-message") {
		return activityRelayTool("communicate", map[string]any{"content": "noted peer message", "next": "send_and_end_turn"}), nil
	}
	return activityRelayTool("delegate_send", map[string]any{"to": a.to, "content": "your turn"}), nil
}

// An exchange also continues without its users across delegate wakeups and goal
// continuations: none of them ends it at ten messages.
func TestSessionMessageLoopAcrossAutonomousTurnsHasNoExchangeLimit(t *testing.T) {
	t.Parallel()
	const want = 12
	t.Run("delegate attention and notification wakeups", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		delivered := 0
		var peerWoken []*agent.Session
		notifyCh := make(chan struct{}, 32)
		leftAdapter := &forwardingAdapter{}
		rightAdapter := &delegatingForwardAdapter{}
		left := startMessageDaemon(t, leftAdapter, func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
			delivered++
			peerWoken = append(peerWoken, s)
			return s.AcceptPeerMessage(m)
		})
		right := startMessageDaemon(t, rightAdapter, func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
			delivered++
			peerWoken = append(peerWoken, s)
			return s.AcceptPeerMessage(m)
		})
		// Keep pending peer-input wakes off notifyCh so notifyCh fires only for
		// delegate attention completions.
		right.session.SetPendingUserInputWakeFunc(func() {})
		right.session.SetNotifyFunc(func() {
			select {
			case notifyCh <- struct{}{}:
			default:
			}
		})
		rightAdapter.parentID = right.session.ID()
		leftAdapter.to = right.entry.WorkspaceRef
		rightAdapter.to = left.entry.WorkspaceRef
		newMessageOperations(t, []messageDaemon{left, right})

		if _, err := right.session.ProcessInput(ctx, "spawn helper", nil); err != nil {
			t.Fatal(err)
		}
		page, err := right.session.ListActivityDelegates(ctx, appwire.SessionActivityListParams{Ref: right.entry.WorkspaceRef})
		if err != nil || len(page.Delegates) != 1 {
			t.Fatalf("ListActivityDelegates = %+v, %v", page, err)
		}
		rightAdapter.childID = page.Delegates[0].DelegateID
		select {
		case <-notifyCh:
		case <-ctx.Done():
			t.Fatal("timed out waiting for initial helper completion")
		}
		if _, err := right.session.ProcessInput(ctx, "ready", nil); err != nil {
			t.Fatal(err)
		}
		for len(notifyCh) > 0 {
			<-notifyCh
		}

		if _, err := left.session.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatal(err)
		}
		for steps := 0; steps < 4*want && len(peerWoken) > 0 && delivered < want; steps++ {
			next := peerWoken[0]
			peerWoken = peerWoken[1:]
			// Capture before ProcessPendingUserInput so a fast child completion
			// handled before it returns does not leave this loop waiting forever.
			beforeForward := rightAdapter.forwardTurns.Load()
			if _, _, err := next.ProcessPendingUserInput(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if next == right.session && delivered < want {
				for rightAdapter.forwardTurns.Load() == beforeForward {
					select {
					case <-notifyCh:
					case <-ctx.Done():
						t.Fatalf("timed out waiting for subagent attention completion wake (delivered=%d before=%d got=%d)", delivered, beforeForward, rightAdapter.forwardTurns.Load())
					}
					if _, err := right.session.ProcessInputKind(ctx, "", nil, agent.EntryNotification); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		if delivered < want {
			t.Fatalf("delivered %d messages across delegate wakeups, want the exchange to continue through %d", delivered, want)
		}
	})

	t.Run("goal continuation turns", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		delivered := 0
		var peerWoken []*agent.Session
		leftAdapter := &forwardingAdapter{}
		rightAdapter := &goalForwardAdapter{}
		left := startMessageDaemon(t, leftAdapter, func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
			delivered++
			peerWoken = append(peerWoken, s)
			return s.AcceptPeerMessage(m)
		})
		right := startMessageDaemon(t, rightAdapter, func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
			delivered++
			peerWoken = append(peerWoken, s)
			return s.AcceptPeerMessage(m)
		})
		leftAdapter.to = right.entry.WorkspaceRef
		rightAdapter.to = left.entry.WorkspaceRef
		newMessageOperations(t, []messageDaemon{left, right})
		if _, err := right.session.SetGoal(ctx, "coordinate with left"); err != nil {
			t.Fatal(err)
		}

		if _, err := left.session.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatal(err)
		}
		for steps := 0; steps < 4*want && len(peerWoken) > 0 && delivered < want; steps++ {
			next := peerWoken[0]
			peerWoken = peerWoken[1:]
			if _, _, err := next.ProcessPendingUserInput(ctx, nil); err != nil {
				t.Fatal(err)
			}
		}
		if delivered < want {
			t.Fatalf("delivered %d messages across goal continuations, want the exchange to continue through %d", delivered, want)
		}
	})
}

func (h *messageHub) send(t *testing.T, request appwire.SessionMessageRequest) (*appwire.SessionMessageResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	return h.sendInContext(ctx, request)
}

// sendInContext sends a request under a context the caller controls, so a
// test can end the send before every receiver was tried.
func (h *messageHub) sendInContext(ctx context.Context, request appwire.SessionMessageRequest) (*appwire.SessionMessageResponse, error) {
	caller := h.caller
	if caller == "" {
		caller = "local:caller"
	}
	callerID := strings.TrimPrefix(caller, "local:")
	ctx = context.WithValue(ctx, sessionBindingContextKey{}, appwire.SessionBinding{Ref: caller, InstanceID: callerID, BindingID: callerID + "-binding"})
	response, err := h.owner.Invoke(ctx, appwire.ManagerView{Ref: caller}, appwire.SessionOperationRequest{Message: &request})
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

	for name, request := range map[string]appwire.SessionMessageRequest{
		"itself":       {Ref: "local:caller"},
		"delegate":     {Ref: "local:child"},
		"unknown":      {Ref: "local:nobody"},
		"crashed":      {Ref: "local:crashed"},
		"archived":     {Ref: "local:archived"},
		"another host": {Ref: "elsewhere:session"},
		"not a ref":    {Ref: "nonsense"},
		"no text":      {Ref: h.receiver, Text: " \n"},
		"too long":     {Ref: h.receiver, Text: strings.Repeat("x", maxSessionMessageBytes+1)},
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

// The facts the hub sets between hubs, a project delivery's flag and the
// instance a listing named, are refused on a session's own request before
// anything is admitted or recorded: neither can lift a message out of the
// sender's rate window.
func TestSessionMessageRefusesHubOnlyDeliveryFacts(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	instance := strings.TrimPrefix(h.receiver, "local:")
	for name, request := range map[string]appwire.SessionMessageRequest{
		"project delivery": {Ref: h.receiver, ClientMutationID: "d1", Text: "hello", ProjectDelivery: true, InstanceID: instance},
		"instance ID":      {Ref: h.receiver, ClientMutationID: "d2", Text: "hello", InstanceID: instance},
	} {
		if _, err := h.send(t, request); err == nil {
			t.Errorf("%s: a session's request carrying hub-only facts was accepted", name)
		}
		if _, recorded := h.owner.messageRates.lookup(request.ClientMutationID); recorded {
			t.Errorf("%s: the request left a delivery record", name)
		}
	}
	if len(h.delivered) != 0 {
		t.Fatalf("the refused requests were delivered: %+v", h.delivered)
	}
	if n := len(h.owner.messageRates.sent["local:caller"]); n != 0 {
		t.Fatalf("the refused requests left %d messages in the sender's window, want none", n)
	}
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "direct", Text: "hello"}); err != nil {
		t.Fatalf("a direct message after the refusals: %v", err)
	}
	if n := len(h.owner.messageRates.sent["local:caller"]); n != 1 {
		t.Errorf("the sender's window holds %d messages, want the direct message alone", n)
	}
}

// A sender whose every message has left the window is forgotten when a
// delivery is recorded, together with the record of its project send; a
// sender with a message still inside the window, and a delivery recorded
// inside it, are kept.
func TestSessionMessageRatesSweepForgetsAnExpiredSender(t *testing.T) {
	t.Parallel()
	now := peerEpoch
	rates := &sessionMessageRates{now: func() time.Time { return now }}
	rates.admit("local:gone", "m1")
	rates.recordProjectSend("local:gone", "m1", projectSendRecord{Text: "The build is red on main."})
	now = now.Add(sessionMessageWindow + time.Second)
	rates.admit("local:recent", "r1")

	rates.record(deliveryRecord{ID: "d1"})

	if gone, kept := rates.sent["local:gone"]; kept {
		t.Fatalf("the expired sender's record survived the sweep: %+v", gone)
	}
	if recent, kept := rates.sent["local:recent"]; !kept || len(recent) != 1 {
		t.Fatalf("the recent sender's record = %+v, %v, want its one message", recent, kept)
	}
	if rec, ok := rates.lookup("d1"); !ok || rec.ID != "d1" {
		t.Fatalf("a delivery recorded inside the window = %+v, %v, want it kept", rec, ok)
	}
}

// A hub that has delivered nothing to its own sessions still sweeps once a
// window when it admits a send, so a sender whose every message has left the
// window is forgotten there too.
func TestSessionMessageRatesSweepOnASendingHub(t *testing.T) {
	t.Parallel()
	now := peerEpoch
	rates := &sessionMessageRates{now: func() time.Time { return now }}
	rates.admit("local:gone", "m1")
	rates.recordProjectSend("local:gone", "m1", projectSendRecord{Text: "The build is red on main."})
	now = now.Add(sessionMessageWindow + time.Second)

	if _, admitted := rates.admit("local:other", "r1"); !admitted {
		t.Fatal("another sender's send was refused")
	}

	if gone, kept := rates.sent["local:gone"]; kept {
		t.Fatalf("the expired sender's record survived the sweep: %+v", gone)
	}
	if recent, kept := rates.sent["local:other"]; !kept || len(recent) != 1 {
		t.Fatalf("the sender just admitted = %+v, %v, want its one message", recent, kept)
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

func TestRefusedSessionMessagesLeaveTheRateLimitAlone(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	send := func(id string) error {
		_, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: id, Text: "hello"})
		return err
	}
	for n := range maxSessionMessagesPerWindow {
		id := fmt.Sprintf("refused-%d", n)
		h.answer = appwire.TargetBusy("backlog").NotAccepted(id)
		if err := send(id); err == nil {
			t.Fatal("the receiver's refusal was lost")
		}
	}
	h.answer = nil
	if err := send("accepted"); err != nil {
		t.Fatalf("refused messages used up the sender's window: %v", err)
	}

	// An unknown outcome may have been delivered, so it still counts.
	h.answer = appwire.InternalError("receipt lost")
	for n := range maxSessionMessagesPerWindow - 1 {
		if err := send(fmt.Sprintf("unknown-%d", n)); err == nil {
			t.Fatal("the lost receipt was reported as delivered")
		}
	}
	h.answer = nil
	if err := send("one-too-many"); err == nil {
		t.Fatal("uncertain messages did not count toward the rate limit")
	}
}

// A receiver missing from the roster at the first send, as an exited one is, is
// pinned to the instance that send reaches.
func TestSessionMessagePinsAReceiverTheRosterDidNotName(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	h.owner.resolve = func(context.Context, string) (pinSession, error) { return pinSession{}, nil }
	h.owner.cfg.Roster = hubcore.NewRosterWithEntries(peerEntry(1, "caller"))
	h.answer = appwire.InternalError("receipt lost")
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"}); err == nil || len(h.delivered) != 1 {
		t.Fatalf("err = %v, delivered = %+v, want one delivery with its receipt lost", err, h.delivered)
	}
	pinned := h.owner.messageRates.pin("local:caller", "m1", "replacement")
	if want := strings.TrimPrefix(h.receiver, "local:"); pinned != want {
		t.Fatalf("retry goes to %q, want %q", pinned, want)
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

// A running session can be archived by age or with its project, neither of
// which its roster entry records.
func TestSessionMessageRefusesALiveSessionArchivedOutsideTheRoster(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const project = "project-past-0000000000"
	filed := buildRPCParentSessionWithWorkingDir(t, filepath.Join(root, "projects", project), t.TempDir())
	byProject := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	projectArchived := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := projectArchived.Set("", "project", project, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	idle, recent := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	byAge := hubcore.NewPastIndex("")
	byAge.SeedForTest([]schema.SessionMeta{{ID: idle, UpdatedAt: time.Now().AddDate(-1, 0, 0)}, {ID: recent, UpdatedAt: time.Now()}})

	for name, tc := range map[string]struct {
		sessionID string
		past      *hubcore.PastIndex
		archive   *hubcore.ArchiveStore
		refused   bool
	}{
		"by project":           {filed, byProject, projectArchived, true},
		"project not archived": {filed, byProject, nil, false},
		"by age":               {idle, byAge, nil, true},
		"recently active":      {recent, byAge, nil, false},
	} {
		h := newMessageHub(t, peerEntry(2, tc.sessionID))
		h.owner.cfg.Past, h.owner.cfg.Archive = tc.past, tc.archive
		_, err := h.owner.admitSessionMessage(t.Context(), appwire.ManagerView{Ref: "local:caller"}, appwire.SessionMessageRequest{Ref: "local:" + tc.sessionID, ClientMutationID: "m1", Text: "hello"})
		if refused := err != nil; refused != tc.refused {
			t.Errorf("%s: refused = %t (%v), want %t", name, refused, err, tc.refused)
		}
	}
}

// A Clear gives a ref a new session, so the ref's own ID no longer names what
// is running.
func TestSessionMessageFollowsAClearedSession(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	workspace := func(sessionID string) hubcore.LiveEntry {
		entry := peerEntry(2, sessionID)
		entry.WorkspaceRef = "local:original"
		return entry
	}
	h.owner.resolve = func(context.Context, string) (pinSession, error) { return pinSession{}, nil }
	admit := func(id string) error {
		_, err := h.owner.admitSessionMessage(t.Context(), appwire.ManagerView{Ref: "local:caller"}, appwire.SessionMessageRequest{Ref: "local:original", ClientMutationID: id, Text: "hello"})
		return err
	}
	h.owner.cfg.Roster = hubcore.NewRosterWithEntries(workspace("second"))
	if err := admit("m1"); err != nil {
		t.Fatalf("replacement session refused: %v", err)
	}
	archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := archive.Set("", "session", "second", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.owner.cfg.Archive = archive
	if err := admit("m2"); err == nil {
		t.Fatal("an archived replacement session was messaged")
	}
}

func TestSessionMessageRetryNeverReachesAReplacement(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	h.owner.messageRates.admit("local:caller", "m1")
	h.owner.messageRates.pin("local:caller", "m1", "replaced")
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"}); err == nil || len(h.delivered) != 0 {
		t.Fatalf("err = %v, delivered = %+v, want the retry refused", err, h.delivered)
	}
}

// archiveReceiver archives the hub's receiver by session, the way a running
// session is archived outside the roster.
func archiveReceiver(t *testing.T, h *messageHub) {
	t.Helper()
	archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := archive.Set("", "session", strings.TrimPrefix(h.receiver, "local:"), true, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.owner.cfg.Archive = archive
}

// messageOutcome reads the mutation outcome a refused delivery carries.
func messageOutcome(err error) appwire.MutationOutcome {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return ""
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.MutationOutcome
}

// A delivery this hub has already answered is answered again from its record
// before any admission check: a retry after the receiver was archived gets the
// first answer and nothing is delivered twice.
func TestSessionMessageKnownDeliveryAnswersFromRecordBeforeAdmission(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	request := appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"}
	first, err := h.send(t, request)
	if err != nil {
		t.Fatal(err)
	}
	archiveReceiver(t, h)
	again, err := h.send(t, request)
	if err != nil {
		t.Fatalf("retry after the receiver was archived: %v", err)
	}
	if *again != *first {
		t.Fatalf("retry answered %+v, want the first answer %+v", again, first)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered %+v, want the message once", h.delivered)
	}
}

// A retry of a known message ID that omits its text asks for the recorded
// message again: the receiver gets nothing a second time and the retry brings
// back the first receipt, while text that differs from the recorded text is
// refused.
func TestSessionMessageKnownIDReplaysRecordedTextWhenOmitted(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	first, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1"})
	if err != nil || *again != *first {
		t.Fatalf("a retry without text = %+v, %v, want the first answer %+v", again, err, first)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered %+v, want the message once", h.delivered)
	}
	_, err = h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "goodbye"})
	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
		t.Errorf("a retry with different text: outcome %q (%v), want a definite refusal", outcome, err)
	}
}

// A retry of a known message ID is answered from the record only when it is
// the same message: one with different text, or from another sender, is refused
// and the receiver sees nothing new.
func TestSessionMessageKnownIDRefusesADifferentMessage(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	first, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "goodbye"})
	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
		t.Errorf("a retry with different text: outcome %q (%v), want a definite refusal", outcome, err)
	}
	_, err = h.owner.deliverMessage(t.Context(), appwire.SessionMessageSender{Ref: "other:caller", Name: "other"}, "", appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"})
	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
		t.Errorf("a retry from another sender: outcome %q (%v), want a definite refusal", outcome, err)
	}
	again, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"})
	if err != nil || *again != *first {
		t.Fatalf("the same message again = %+v, %v, want the first answer %+v", again, err, first)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered %+v, want the message once", h.delivered)
	}
}

// A delivery whose outcome is unknown may have been delivered, so a retry keeps
// that uncertainty when the receiver can no longer take it.
func TestSessionMessageUnknownOutcomeIsNotDowngraded(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	h.answer = appwire.InternalError("receipt lost")
	request := appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"}
	if _, err := h.send(t, request); err == nil || len(h.delivered) != 1 {
		t.Fatalf("err = %v, delivered = %+v, want one delivery whose receipt was lost", err, h.delivered)
	}
	archiveReceiver(t, h)
	_, err := h.send(t, request)
	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeUnknown {
		t.Fatalf("retry outcome = %q (%v), want the first attempt's unknown outcome", outcome, err)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered %+v, want the message once", h.delivered)
	}
}

// A project delivery is charged once, at the sending hub: a receiving hub
// delivers any number of them without touching the sender's window.
func TestProjectDeliveryNotCountedAtReceivingHub(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	sender := appwire.SessionMessageSender{Ref: "controller-id:caller", Name: "caller", Project: "caller"}
	instance := strings.TrimPrefix(h.receiver, "local:")
	const deliveries = maxSessionMessagesPerWindow + 5
	for n := range deliveries {
		receipt, err := h.owner.deliverMessage(t.Context(), sender, "", appwire.SessionMessageRequest{
			Ref: h.receiver, ClientMutationID: fmt.Sprintf("delivery-%d", n), Text: "hello", ProjectDelivery: true, InstanceID: instance,
		})
		if err != nil || receipt.Delivery != appwire.SessionMessageWoken {
			t.Fatalf("project delivery %d = %+v, %v", n, receipt, err)
		}
	}
	if len(h.delivered) != deliveries {
		t.Fatalf("delivered %d, want every project delivery", len(h.delivered))
	}
	// The whole window is still the sender's: twenty direct messages fit.
	for n := range maxSessionMessagesPerWindow {
		if _, err := h.owner.deliverMessage(t.Context(), sender, "", appwire.SessionMessageRequest{
			Ref: h.receiver, ClientMutationID: fmt.Sprintf("direct-%d", n), Text: "hello",
		}); err != nil {
			t.Fatalf("direct message %d after the project deliveries: %v", n, err)
		}
	}
}

// A project delivery reaches a running session alone: an exited receiver is
// refused as not running and nothing starts for it, and a receiver whose
// listed instance a Clear has replaced is refused without the replacement
// session seeing the message.
func TestProjectDeliveryDoesNotResumeAndPinsInstance(t *testing.T) {
	t.Parallel()
	sender := appwire.SessionMessageSender{Ref: "controller-id:caller", Name: "caller", Project: "caller"}

	t.Run("exited receiver", func(t *testing.T) {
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
		// Archiving by age would refuse this old fixture before its state is read.
		archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
		if err := archive.Set("", "session", sessionID, false, time.Now()); err != nil {
			t.Fatal(err)
		}
		h.owner.cfg.Archive = archive
		h.owner.resolve = NewWebServer(h.owner.cfg).resolveTopLevelSessionRef

		_, err := h.owner.deliverMessage(t.Context(), sender, "", appwire.SessionMessageRequest{
			Ref: "local:" + sessionID, ClientMutationID: "d1", Text: "hello", ProjectDelivery: true, InstanceID: sessionID,
		})
		if outcome := messageOutcome(err); outcome != appwire.MutationOutcomeNotAccepted {
			t.Errorf("delivery to an exited session: outcome %q (%v), want a refusal", outcome, err)
		}
		if resumed != "" {
			t.Fatalf("resumed %q, want nothing started for a project delivery", resumed)
		}
	})

	t.Run("cleared receiver", func(t *testing.T) {
		t.Parallel()
		h := newMessageHub(t)
		_, err := h.owner.deliverMessage(t.Context(), sender, "", appwire.SessionMessageRequest{
			Ref: h.receiver, ClientMutationID: "d2", Text: "hello", ProjectDelivery: true, InstanceID: "listed-before-the-clear",
		})
		if outcome := messageOutcome(err); outcome != appwire.MutationOutcomeNotAccepted {
			t.Errorf("delivery to a replaced instance: outcome %q (%v), want a refusal", outcome, err)
		}
		if len(h.delivered) != 0 {
			t.Fatalf("the replacement session received %+v", h.delivered)
		}
	})
}
