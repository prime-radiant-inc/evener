package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/test/e2e/fakellm"
)

func voiceStopContinue(call *fakellm.Call, text string) {
	args := communicateArgs(text)
	args["next"] = "send_and_continue"
	call.RespondToolCall("communicate", args)
}

func voiceStopExecution(t *testing.T, f *voiceCorrectionStack, held *fakellm.Call, execution string) appwire.ThreadReadResponse {
	t.Helper()
	other := f.stack.dialRPC(f.ctx, t)
	id := newMutationID(t)
	result, err := clientRequest[appwire.TurnInterruptResponse](f.ctx, other, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{Ref: f.ref, ExpectedInstanceID: f.instance, ClientMutationID: id})
	if err != nil || result.Receipt.Disposition != appwire.MutationDispositionApplied || result.Receipt.TurnID != execution || result.Receipt.InstanceID != f.instance || result.Receipt.ClientMutationID != id {
		t.Fatalf("second-client Stop did not cancel the source execution: %+v %v", result, err)
	}
	select {
	case <-held.Cancelled():
	case <-f.ctx.Done():
		t.Fatal("accepted Stop did not cancel the actual held model request")
	}
	return f.waitRead(t, "source execution interrupted", func(read appwire.ThreadReadResponse) bool {
		for _, turn := range read.Thread.Turns {
			if turn.ID == execution {
				return turn.Status == appwire.TurnStatusInterrupted && read.Thread.Evener.ActiveTurnID == ""
			}
		}
		return false
	})
}

func voiceStopRequiredInput(t *testing.T, read appwire.ThreadReadResponse, input string, source appwire.ThreadItem) {
	t.Helper()
	state := read.Thread.Evener.ConversationProvenance
	if !slices.Contains(state.AdmittedInputs, "client:"+input) || slices.Contains(state.RetiredInputs, "client:"+input) || source.ConversationProvenance == nil || !voiceCorrectionFrontier(t, state, source.ConversationProvenance.FrontierID)["client:"+input] {
		t.Fatal("Stop retired recorded input or lost the source's actual request frontier")
	}
}

func voiceStopFence(t *testing.T, f *voiceCorrectionStack, old hubcore.SpeechDelivery) uint64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	_, raw, err := f.device.conn.Read(ctx)
	if err != nil {
		t.Fatalf("accepted remote Stop produced no device fence before new input or completion, durable interrupted=%t: %v", f.delivery(t, old.ID).Interrupted, err)
	}
	var stop map[string]any
	if err := json.Unmarshal(raw, &stop); err != nil {
		t.Fatal(err)
	}
	minimum, _ := stop["generation"].(float64)
	if stop["type"] != "stop" || minimum <= float64(old.PresentationGeneration) {
		t.Fatalf("remote Stop did not advance presentation generation: %v", stop)
	}
	f.waitDelivery(t, old.ID, func(d hubcore.SpeechDelivery) bool { return d.Interrupted })
	return uint64(minimum)
}

func voiceStopProvider(t *testing.T, peer realtimePeer, old hubcore.SpeechDelivery, response, item string, outputComplete bool) {
	t.Helper()
	if !outputComplete {
		cancel := peer.read()
		if cancel["type"] != "response.cancel" || cancel["response_id"] != response {
			t.Fatalf("Stop did not cancel the active provider response: %v", cancel)
		}
		peer.send(fmt.Sprintf(`{"type":"response.done","response":{"id":%q,"status":"cancelled","metadata":{"delivery_id":%q,"generation":%q},"output":[]}}`, response, old.ID, strconv.FormatUint(old.PresentationGeneration, 10)))
	}
	truncate := peer.read()
	if truncate["type"] != "conversation.item.truncate" || truncate["item_id"] != item || truncate["audio_end_ms"] != float64(10) || truncate["content_index"] != float64(0) {
		t.Fatalf("Stop did not truncate at the actual played watermark: %v", truncate)
	}
	peer.send(fmt.Sprintf(`{"type":"conversation.item.truncated","item_id":%q,"content_index":0,"audio_end_ms":10}`, item))
}

// Only the TCP transport is faulted. Both hubs use the original live manager,
// its mutation journal and transcript, and the production local source/relay.
func voiceStopRecoveryHub(t *testing.T, f *voiceCorrectionStack, beforeRead func(), savedHistory bool, readFailure func(context.Context, appwire.ThreadReadParams) error) (*voiceStopTransportGap, *appwire.Client) {
	t.Helper()
	gap, observer, addr := voiceStopRecoveryServer(t, f, beforeRead, savedHistory, readFailure)
	conn := voiceJourneyConnect(f.ctx, t, "ws://"+addr+f.armed.SocketPath, f.headers)
	t.Cleanup(func() { _ = conn.CloseNow() })
	f.device = realtimePeer{conn: conn, ctx: f.ctx, t: t}
	voiceJourneyAcknowledgeReady(t, f.device, voiceJourneyEvent(t, f.device, "ready"), 0)
	voiceJourneyEvent(t, f.device, "stop")
	return gap, observer
}

// voiceStopRecoveryServer starts the second hub over the original live manager
// and returns its address without connecting a device.
func voiceStopRecoveryServer(t *testing.T, f *voiceCorrectionStack, beforeRead func(), savedHistory bool, readFailure func(context.Context, appwire.ThreadReadParams) error) (*voiceStopTransportGap, *appwire.Client, string) {
	t.Helper()
	_ = f.device.conn.CloseNow()
	root := filepath.Join(f.stack.home, "state", "evener")
	entries, err := rendezvous.List(filepath.Join(root, "run"))
	if err != nil || len(entries) != 1 || entries[0].InstanceID != f.instance {
		t.Fatalf("live manager rendezvous not found: count=%d err=%v", len(entries), err)
	}
	gap := &voiceStopTransportGap{redial: make(chan struct{}, 1)}
	entries[0].Endpoint = gap.relay(t, entries[0].Endpoint)
	source := appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry { return entries }, nil)
	config := filepath.Join(f.stack.home, "config", "evener")
	auth := newTestAuthController(t, t.TempDir(), t.TempDir(), filepath.Join(config, "providers.toml"))
	srv := httptest.NewUnstartedServer(nil)
	past := hubcore.NewPastIndex("")
	if savedHistory {
		past = voiceStopSavedHistory(t, f)
	}
	web := NewWebServer(hubcore.WebConfig{HubAddr: srv.Listener.Addr().String(), AuthToken: f.stack.token, HubStateRoot: root, Registry: auth.reg, Past: past, RelayHooks: hubcore.RelayLifecycleHooks{BeforeReadThread: beforeRead, ReadThreadFailure: readFailure}})
	web.sources.Add(source)
	srv.Config.Handler = web.Handler()
	srv.Start()
	t.Cleanup(srv.Close)
	t.Cleanup(func() { gap.resume(); _ = web.appRPC.Shutdown(context.Background()) })
	second := f.stack
	second.addr = srv.Listener.Addr().String()
	observer := second.dialRPC(f.ctx, t)
	if _, err := observer.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: f.ref, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	return gap, observer, second.addr
}

// voiceStopSavedHistory gives the second hub a daemonless snapshot of the
// manager thread, so a live read defeated by the relay gap has saved history
// to fall back to unless the voice reads require a live response.
func voiceStopSavedHistory(t *testing.T, f *voiceCorrectionStack) *hubcore.PastIndex {
	t.Helper()
	ref, err := appwire.ParseRef(f.ref)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	state := filepath.Join(root, "projects", "project-voice-0000000000")
	if err := os.MkdirAll(filepath.Join(state, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: ref.ThreadID}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(state, "sessions", ref.ThreadID+".transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: ref.ThreadID})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	indexPastTranscriptForTest(t, state, ref.ThreadID)
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	if _, ok := past.Find(ref.ThreadID); !ok {
		t.Fatal("saved-history fixture did not index the manager thread")
	}
	return past
}

// voiceStopTransportGap relays the hub's connections to the real daemon
// socket, so a test can drop every live daemon connection and hold the hub's
// redial until it resumes.
type voiceStopTransportGap struct {
	mu          sync.Mutex
	connections []net.Conn
	gate        chan struct{}
	redial      chan struct{}
}

// relay serves a socket that forwards each connection to the daemon at
// endpoint, and returns the endpoint the hub dials instead.
func (g *voiceStopTransportGap) relay(t *testing.T, endpoint string) string {
	t.Helper()
	upstream, ok := rendezvous.UnixEndpointPath(endpoint)
	if !ok {
		t.Fatalf("daemon endpoint %q is not a Unix socket", endpoint)
	}
	dir, err := os.MkdirTemp("/tmp", "evr-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "relay.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go g.forward(conn, upstream)
		}
	}()
	return rendezvous.UnixEndpoint(listener.Addr().String())
}

func (g *voiceStopTransportGap) forward(conn net.Conn, upstream string) {
	g.mu.Lock()
	gate := g.gate
	g.mu.Unlock()
	if gate != nil {
		select {
		case g.redial <- struct{}{}:
		default:
		}
		<-gate
	}
	daemon, err := net.Dial("unix", upstream)
	if err != nil {
		_ = conn.Close()
		return
	}
	g.mu.Lock()
	g.connections = append(g.connections, conn, daemon)
	g.mu.Unlock()
	go func() { _, _ = io.Copy(daemon, conn); _ = daemon.Close() }()
	_, _ = io.Copy(conn, daemon)
	_ = conn.Close()
}

func (g *voiceStopTransportGap) drop(t *testing.T) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.connections) == 0 {
		t.Fatal("no real daemon transport to drop")
	}
	g.gate = make(chan struct{})
	for _, conn := range g.connections {
		_ = conn.Close()
	}
	g.connections = nil
}

func (g *voiceStopTransportGap) resume() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gate != nil {
		close(g.gate)
		g.gate = nil
	}
}
