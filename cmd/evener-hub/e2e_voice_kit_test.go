package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/test/e2e/fakellm"
)

type realtimePeer struct {
	conn *websocket.Conn
	ctx  context.Context
	t    *testing.T
}

func openRealtimeTest(t *testing.T) (*VoiceRealtime, realtimePeer) {
	t.Helper()
	cfg, peers := realtimeTestServer(t)
	type result struct {
		v   *VoiceRealtime
		err error
	}
	done := make(chan result, 1)
	go func() { v, e := OpenVoiceRealtime(t.Context(), t.Context(), cfg); done <- result{v, e} }()
	p := <-peers
	p.read()
	p.send(`{"type":"session.updated","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"turn_detection":null},"output":{"format":{"type":"audio/pcm","rate":24000},"voice":"marin"}},"tools":[],"output_modalities":["text"]}}`)
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	t.Cleanup(func() { _ = r.v.Close() })
	return r.v, p
}

func (p realtimePeer) read() map[string]any {
	p.t.Helper()
	_, b, err := p.conn.Read(p.ctx)
	if err != nil {
		p.t.Fatalf("provider read: %v", err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		p.t.Fatal(err)
	}
	return v
}
func (p realtimePeer) send(v string) {
	p.t.Helper()
	if err := p.conn.Write(p.ctx, websocket.MessageText, []byte(v)); err != nil {
		p.t.Fatalf("provider write: %v", err)
	}
}

func realtimeTestServer(t *testing.T) (VoiceRealtimeConfig, <-chan realtimePeer) {
	t.Helper()
	accepted := make(chan realtimePeer, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(2 << 20)
		accepted <- realtimePeer{c, t.Context(), t}
		<-t.Context().Done()
		_ = c.CloseNow()
	}))
	t.Cleanup(server.Close)
	return VoiceRealtimeConfig{Endpoint: "ws" + strings.TrimPrefix(server.URL, "http"), Model: "gpt-realtime-2.1-mini", Voice: "marin", HTTPClient: server.Client()}, accepted
}

func voiceJourneyInspection(t *testing.T, call *fakellm.Call, toolCallID string) appwire.SessionOperationResponse {
	t.Helper()
	messages, _ := call.Body["messages"].([]any)
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if message["role"] != "tool" || message["tool_call_id"] != toolCallID {
			continue
		}
		body, _ := message["content"].(string)
		var result appwire.SessionOperationResponse
		// Loop protection may append a warning after the operation's JSON.
		if err := json.NewDecoder(strings.NewReader(body)).Decode(&result); err != nil {
			t.Fatalf("decode correlated manager inspection: %v", err)
		}
		return result
	}
	t.Fatal("manager request has no result for the current inspection call")
	return appwire.SessionOperationResponse{}
}

// A quiet socket is only a control connection. Provider startup belongs to Talk.
func voiceJourneyConnect(ctx context.Context, t *testing.T, endpoint string, headers http.Header) *websocket.Conn {
	t.Helper()
	device, response, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
			if response.Body != nil {
				_ = response.Body.Close()
			}
		}
		t.Fatalf("voice socket boundary: durable Arm passed, scoped-grant WebSocket upgrade returned HTTP %d instead of 101; Talk/PCM and later phases were not exercised", status)
	}
	return device
}

// Match native ready handling: every connection reports its retained playback
// floor, even a fresh Arm whose minimum is still zero.
func voiceJourneyAcknowledgeReady(t *testing.T, device realtimePeer, ready map[string]any, minimum uint64) {
	t.Helper()
	generation, ok := ready["generation"].(float64)
	if !ok || generation < 1 || generation >= voiceMaxGeneration || generation != float64(uint64(generation)) {
		t.Fatal("ready did not advertise a representable positive generation")
	}
	device.send(fmt.Sprintf(`{"type":"interrupt","generation":%d,"playedSamples":{}}`, max(uint64(generation), minimum)-1))
}

func voiceJourneyEvent(t *testing.T, device realtimePeer, want string) map[string]any {
	t.Helper()
	for {
		event := device.read()
		kind, _ := event["type"].(string)
		if kind == want {
			return event
		}
		switch kind {
		case "error", "speech_start", "audio", "speech_text", "speech_end", "delivery_end":
			t.Fatalf("device event %q (code=%v) before expected %q", kind, event["code"], want)
		}
	}
}

type voiceCorrectionStack struct {
	ctx           context.Context
	client        *appwire.Client
	provider      *fakellm.Server
	peers         <-chan realtimePeer
	device        realtimePeer
	journal       *hubcore.VoiceJournal
	ref, instance string
	stack         hubStack
	armed         voiceArmResponse
	headers       http.Header
}

func newVoiceCorrectionStack(t *testing.T) *voiceCorrectionStack {
	t.Helper()
	return newVoiceCorrectionStackOnProvider(t, nil)
}

func newVoiceCorrectionStackOnProvider(t *testing.T, wrap func(string) string) *voiceCorrectionStack {
	t.Helper()
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: real hub and manager daemon")
	}
	provider := newFakeLLMProvider(t)
	endpoint := provider.BaseURL()
	if wrap != nil {
		endpoint = wrap(endpoint)
	}
	config, peers := realtimeTestServer(t)
	stack := startHubStackOnProvider(t, fmt.Sprintf(`
default = "fake"
[providers.fake]
base = "openai-compatible"
base_url = %q
api_key = "fakellm-not-a-secret"
[providers.voice-fixture]
base = "openai-compatible"
base_url = %q
api_key = "voice-fixture-not-a-secret"
`, endpoint, "http"+strings.TrimPrefix(config.Endpoint, "ws")+"/v1"), "fake/"+fakellm.ModelID)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	client := stack.dialRPC(ctx, t)
	ref := startManagerThread(ctx, t, client, stack, "CORRECTION-OPENING-61")
	opening, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	opening.RespondToolCall("communicate", communicateArgs("CORRECTION-READY-61"))
	f := &voiceCorrectionStack{ctx: ctx, client: client, provider: provider, peers: peers, ref: ref, stack: stack}
	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, Subscribe: true, IncludeTurns: true})
	if err != nil {
		t.Fatal(err)
	}
	f.instance = read.Thread.Evener.InstanceID
	f.waitRead(t, "opening settled", func(read appwire.ThreadReadResponse) bool { return read.Thread.Evener.ActiveTurnID == "" })
	status, raw := voiceTestPost(ctx, t, stack, "/api/voice/arm", stack.token, map[string]any{
		"ref": ref, "expectedInstanceId": f.instance, "deviceId": "correction-device", "provider": "voice-fixture", "model": "gpt-realtime-2.1-mini", "voice": "marin",
	})
	if status != http.StatusOK {
		t.Fatalf("correction Arm status=%d", status)
	}
	var armed voiceArmResponse
	if err := json.Unmarshal(raw, &armed); err != nil {
		t.Fatal(err)
	}
	if armed.BindingID == "" || armed.Epoch == "" || armed.Grant == "" || armed.SocketPath != "/api/voice/socket" {
		t.Fatal("Arm lacks concrete scoped transport")
	}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+armed.Grant)
	headers.Set("X-Evener-Voice-Binding", armed.BindingID)
	headers.Set("X-Evener-Voice-Epoch", armed.Epoch)
	headers.Set("X-Evener-Voice-Device", "correction-device")
	f.armed, f.headers = armed, headers
	ready := f.connect(t)
	voiceJourneyAcknowledgeReady(t, f.device, ready, 0)
	voiceJourneyEvent(t, f.device, "stop")
	f.journal, err = hubcore.NewVoiceJournal(filepath.Join(stack.home, "state", "evener"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.journal.Close() })
	return f
}

func (f *voiceCorrectionStack) connect(t *testing.T) map[string]any {
	t.Helper()
	device := voiceJourneyConnect(f.ctx, t, "ws://"+f.stack.addr+f.armed.SocketPath, f.headers)
	t.Cleanup(func() { _ = device.CloseNow() })
	f.device = realtimePeer{conn: device, ctx: f.ctx, t: t}
	return voiceJourneyEvent(t, f.device, "ready")
}

// hangUp ends the device's connection and returns once its bridge can no longer
// touch the journal. A bridge recovers the journal's intents in the background
// after it reports ready, and a device that merely closes its socket cannot tell
// when that work has stopped. A control the bridge refuses makes the bridge
// itself hang up, and it cancels its work before it closes the socket.
func (f *voiceCorrectionStack) hangUp(t *testing.T) {
	t.Helper()
	f.device.send("not a control")
	for {
		if _, _, err := f.device.conn.Read(f.ctx); err != nil {
			if f.ctx.Err() != nil {
				t.Fatal("the bridge kept the connection after a refused control")
			}
			return
		}
	}
}

func (f *voiceCorrectionStack) read(t *testing.T) appwire.ThreadReadResponse {
	t.Helper()
	read, err := f.readThread()
	if err != nil {
		t.Fatal(err)
	}
	if !liveManagerThread(read, f.instance) {
		e := read.Thread.Evener
		t.Fatalf("read lost authoritative original manager identity/provenance: boot=%q instance=%q want %q manager=%v mutationAuthority=%v provenance=%+v", read.BootGeneration, e.InstanceID, f.instance, e.Manager, e.MutationStateAuthoritative, e.ConversationProvenance)
	}
	return read
}

func (f *voiceCorrectionStack) readThread() (appwire.ThreadReadResponse, error) {
	return f.client.ThreadRead(f.ctx, appwire.ThreadReadParams{Ref: f.ref, IncludeTurns: true, ItemLimit: appwire.TranscriptItemPageLimit})
}

// readLiveManager returns a read that proves the live original manager. A
// non-subscribing read may be answered from the saved transcript while a live
// read is transiently unavailable, and that daemonless projection carries no
// manager identity or provenance. A baseline that needs the live manager waits
// for it instead of treating one such answer as a lost identity.
func (f *voiceCorrectionStack) readLiveManager(t *testing.T, boundary string) appwire.ThreadReadResponse {
	t.Helper()
	return f.readLiveManagerAfter(t, boundary, f.readThread)
}

// readLiveManagerAfter is readLiveManager over an explicit read, so a test can
// drive the retry without a live stack. The relay refuses a read outright while
// a replaced socket retires its subscription, and that refusal marks itself
// automatically retryable like any other lost connection; the voice bridge
// waits it out before holding speech (see voiceBridge.readBaseline). Every
// other refusal fails here, because a permanent one would only spin.
func (f *voiceCorrectionStack) readLiveManagerAfter(t *testing.T, boundary string, fetch func() (appwire.ThreadReadResponse, error)) appwire.ThreadReadResponse {
	t.Helper()
	return f.pollRead(t, boundary, 50*time.Millisecond, func() appwire.ThreadReadResponse {
		read, err := fetch()
		if err != nil {
			if !voiceRelayOutage(err) {
				t.Fatal(err)
			}
			return appwire.ThreadReadResponse{}
		}
		return read
	}, func(read appwire.ThreadReadResponse) bool {
		return liveManagerThread(read, f.instance)
	})
}

func (f *voiceCorrectionStack) waitRead(t *testing.T, boundary string, ready func(appwire.ThreadReadResponse) bool) appwire.ThreadReadResponse {
	t.Helper()
	return f.pollRead(t, boundary, 0, func() appwire.ThreadReadResponse { return f.read(t) }, ready)
}

// pollRead returns a read for which ready holds. Between reads it waits for
// the next subscription event, or for poll when the caller cannot rely on a
// notification (a saved answer is not a state change).
func (f *voiceCorrectionStack) pollRead(t *testing.T, boundary string, poll time.Duration, fetch func() appwire.ThreadReadResponse, ready func(appwire.ThreadReadResponse) bool) appwire.ThreadReadResponse {
	t.Helper()
	for {
		read := fetch()
		if ready(read) {
			return read
		}
		var tick <-chan time.Time
		if poll > 0 {
			tick = time.After(poll)
		}
		select {
		case <-tick:
		case _, ok := <-f.client.Notifications():
			if !ok {
				t.Fatalf("notifications ended before %s", boundary)
			}
		case <-f.ctx.Done():
			t.Fatalf("no positive completion for %s: %v", boundary, f.ctx.Err())
		}
	}
}

func (f *voiceCorrectionStack) admit(t *testing.T, text string, steer bool) string {
	t.Helper()
	id := newMutationID(t)
	var receipt appwire.MutationReceipt
	if steer {
		result, err := clientRequest[appwire.TurnSteerResponse](f.ctx, f.client, appwire.MethodTurnSteer, appwire.TurnSteerParams{Ref: f.ref, ExpectedInstanceID: f.instance, ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: text}}})
		if err != nil {
			t.Fatal(err)
		}
		receipt = result.Receipt
	} else {
		result, err := clientRequest[appwire.TurnStartResponse](f.ctx, f.client, appwire.MethodTurnStart, appwire.TurnStartParams{Ref: f.ref, ExpectedInstanceID: f.instance, ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: text}}})
		if err != nil {
			t.Fatal(err)
		}
		receipt = result.Receipt
	}
	if receipt.Disposition != appwire.MutationDispositionApplied || receipt.InstanceID != f.instance || receipt.ClientMutationID != id {
		t.Fatalf("typed input lacks original-instance admission receipt: %+v", receipt)
	}
	return id
}

func (f *voiceCorrectionStack) next(t *testing.T) *fakellm.Call {
	t.Helper()
	call, err := f.provider.Next(f.ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	return call
}

func (f *voiceCorrectionStack) openSpeaker(t *testing.T) realtimePeer {
	t.Helper()
	var peer realtimePeer
	select {
	case peer = <-f.peers:
	case <-f.ctx.Done():
		t.Fatal("speech provider never connected")
	}
	peer.ctx = f.ctx
	if peer.read()["type"] != "session.update" {
		t.Fatal("missing real provider session setup")
	}
	peer.send(`{"type":"session.updated","session":{"type":"realtime","audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"turn_detection":null},"output":{"format":{"type":"audio/pcm","rate":24000},"voice":"marin"}},"tools":[],"output_modalities":["text"]}}`)
	return peer
}

func (f *voiceCorrectionStack) speechRequest(t *testing.T, peer realtimePeer, start map[string]any, canonical string) hubcore.SpeechDelivery {
	t.Helper()
	request := peer.read()
	response, _ := request["response"].(map[string]any)
	meta, _ := response["metadata"].(map[string]any)
	id, _ := meta["delivery_id"].(string)
	generation, _ := meta["generation"].(string)
	g, err := strconv.ParseUint(generation, 10, 64)
	tools, present := response["tools"].([]any)
	input, _ := response["input"].([]any)
	if err != nil || request["type"] != "response.create" || id == "" || !present || len(tools) != 0 || response["tool_choice"] != "none" || len(input) != 1 {
		t.Fatal("speech request lacks tool-free generation-scoped canonical source")
	}
	message, _ := input[0].(map[string]any)
	content, _ := message["content"].([]any)
	if len(content) != 1 {
		t.Fatal("speaker received extra context")
	}
	text, _ := content[0].(map[string]any)
	if text["text"] != canonical || text["type"] != "input_text" || message["role"] != "user" {
		t.Fatal("speaker did not receive only canonical text")
	}
	d := f.delivery(t, id)
	if d.InstanceID != f.instance || d.CanonicalText != canonical || d.PresentationGeneration != g || start["deliveryId"] != id || start["generation"] != float64(g) || start["sourceItemId"] != d.CanonicalSourceItemID || start["canonicalText"] != canonical {
		t.Fatal("device, provider and durable selected source disagree")
	}
	return d
}

func (f *voiceCorrectionStack) delivery(t *testing.T, id string) hubcore.SpeechDelivery {
	t.Helper()
	d, err := f.journal.SpeechDelivery(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (f *voiceCorrectionStack) waitDelivery(t *testing.T, id string, ready func(hubcore.SpeechDelivery) bool) {
	t.Helper()
	// The journal exposes no subscription. Poll positive durable state only.
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if ready(f.delivery(t, id)) {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("expected durable playback transition never committed")
		}
	}
}

func voiceCorrectionItem(read appwire.ThreadReadResponse, text string) appwire.ThreadItem {
	for _, turn := range read.Thread.Turns {
		for _, item := range turn.Items {
			if item.Type == "agentMessage" && item.Text == text {
				return item
			}
		}
	}
	return appwire.ThreadItem{}
}

// Resolve the returned immutable graph independently, not through the production
// eligibility/resolution helpers. The expected sets come from actual admissions
// and the captured old/new requests, never from current-state relabelling.
func voiceCorrectionFrontier(t *testing.T, state *appwire.ConversationProvenanceState, id string) map[string]bool {
	t.Helper()
	nodes := make(map[string]appwire.ConversationFrontier)
	for _, node := range state.Frontiers {
		nodes[node.ID] = node
	}
	seen := make(map[string]bool)
	var chain []appwire.ConversationFrontier
	for id != "" {
		node, ok := nodes[id]
		if !ok || seen[id] {
			t.Fatalf("unresolvable actual frontier %q", id)
		}
		seen[id] = true
		chain = append(chain, node)
		id = node.BaseID
	}
	result := make(map[string]bool)
	for _, node := range slices.Backward(chain) {
		for _, input := range node.AddedInputs {
			result[input] = true
		}
		for _, input := range node.RemovedInputs {
			delete(result, input)
		}
	}
	return result
}

func voiceCorrectionAudio(peer realtimePeer, d hubcore.SpeechDelivery, response, item, pcm string) {
	peer.send(fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"status":"in_progress","metadata":{"delivery_id":%q,"generation":%q}}}`, response, d.ID, strconv.FormatUint(d.PresentationGeneration, 10)))
	peer.send(fmt.Sprintf(`{"type":"response.output_item.added","response_id":%q,"output_index":0,"item":{"id":%q,"type":"message","role":"assistant","status":"in_progress","content":[]}}`, response, item))
	voiceCorrectionDelta(peer, response, item, pcm)
}
func voiceCorrectionDelta(peer realtimePeer, response, item, pcm string) {
	peer.send(fmt.Sprintf(`{"type":"response.output_audio.delta","response_id":%q,"item_id":%q,"content_index":0,"delta":%q}`, response, item, pcm))
}
func voiceCorrectionDone(peer realtimePeer, d hubcore.SpeechDelivery, response, item string) {
	peer.send(fmt.Sprintf(`{"type":"response.done","response":{"id":%q,"status":"completed","metadata":{"delivery_id":%q,"generation":%q},"output":[{"id":%q,"type":"message","status":"completed"}]}}`, response, d.ID, strconv.FormatUint(d.PresentationGeneration, 10), item))
}
func (f *voiceCorrectionStack) expectFinishedAudio(t *testing.T, d hubcore.SpeechDelivery, pcm string) {
	t.Helper()
	for _, kind := range []string{"audio", "speech_end", "delivery_end"} {
		event := voiceJourneyEvent(t, f.device, kind)
		if event["deliveryId"] != d.ID || event["generation"] != float64(d.PresentationGeneration) || (kind == "audio" && event["pcm"] != pcm) {
			t.Fatalf("stale audio crossed ordered fresh %s barrier: %v", kind, event)
		}
	}
}

// voiceStartSpeech waits for the next scheduled speech delivery, connects the
// speech provider peer and returns the delivery the device was asked to play.
func voiceStartSpeech(t *testing.T, f *voiceCorrectionStack, canonical string) (realtimePeer, hubcore.SpeechDelivery) {
	t.Helper()
	start := voiceJourneyEvent(t, f.device, "speech_start")
	peer := f.openSpeaker(t)
	return peer, f.speechRequest(t, peer, start, canonical)
}

func voicePresentationRetry(t *testing.T, f *voiceCorrectionStack, intent hubcore.VoiceIntent) {
	t.Helper()
	// The bridge owns platform evidence. Retry its exact immutable payload at
	// the original local daemon, not through the untrusted public hub ingress.
	entries, err := rendezvous.ListStrict(filepath.Join(f.stack.home, "state", "evener", "run"))
	if err != nil {
		t.Fatal(err)
	}
	var endpoint string
	header := http.Header{}
	for _, entry := range entries {
		if entry.InstanceID == f.instance && entry.WorkspaceRef == f.ref {
			endpoint = entry.Endpoint
			header.Set("Authorization", "Bearer "+entry.HubToken)
		}
	}
	if endpoint == "" {
		t.Fatal("original daemon rendezvous missing")
	}
	transport, err := daemonprocess.DialAppWire(f.ctx, endpoint, nil, header)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	defer client.Close()
	client.Start(f.ctx)
	if _, err := client.Initialize(f.ctx, appwire.InitializeParams{ClientInfo: appwire.ClientInfo{Name: "voice-presentation-retry", Version: "test"}}); err != nil {
		t.Fatal(err)
	}
	var replay appwire.TurnStartResponse
	if err := client.Request(f.ctx, intent.Method, intent.Params, &replay); err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("ordinary answer retry was not idempotent: %+v %v", replay.Receipt, err)
	}
}

func voiceBargeInterpret(t *testing.T, peer, device realtimePeer, turnID, text string) {
	t.Helper()
	device.send(`{"type":"audio","sequence":1,"frame":0,"pcm":"AAABAA=="}`)
	device.send(`{"type":"input_end","sequence":1}`)
	if peer.read()["type"] != "input_audio_buffer.append" || peer.read()["type"] != "input_audio_buffer.commit" {
		t.Fatal("new utterance did not reach provider input commit")
	}
	peer.send(`{"type":"input_audio_buffer.committed","item_id":"barge-input"}`)
	interpret := peer.read()
	response, _ := interpret["response"].(map[string]any)
	metadata, _ := response["metadata"].(map[string]any)
	if interpret["type"] != "response.create" || metadata["turn_id"] != turnID || metadata["input_item_id"] != "barge-input" {
		t.Fatal("new interpretation lost its durable input identity")
	}
	meta, _ := json.Marshal(metadata)
	arguments, _ := json.Marshal(map[string]string{"text": text})
	peer.send(fmt.Sprintf(`{"type":"response.created","response":{"id":"barge-interpret","status":"in_progress","metadata":%s}}`, meta))
	peer.send(fmt.Sprintf(`{"type":"response.done","response":{"id":"barge-interpret","status":"completed","metadata":%s,"output":[{"id":"barge-call-item","type":"function_call","status":"completed","name":"submit_utterance","call_id":"barge-call","arguments":%q}]}}`, meta, arguments))
}

func voiceTestPost(ctx context.Context, t *testing.T, stack hubStack, path, token string, body any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+stack.addr+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err = io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, raw
}

func voiceQuestionSelector(t *testing.T, f *voiceCorrectionStack, baseline appwire.ThreadReadResponse) (*voiceBridge, realtimePeer, realtimePeer) {
	t.Helper()
	config, peers := realtimeTestServer(t)
	conn, _, err := websocket.Dial(f.ctx, config.Endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	device := <-peers
	provider, speaker := openRealtimeTest(t)
	binding, err := f.journal.Binding(f.ctx, f.armed.BindingID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	b := &voiceBridge{ctx: ctx, cancel: cancel, conn: conn, client: f.client, journal: f.journal, binding: binding, provider: provider, generation: 100, work: make(chan voiceWorkResult)}
	b.captureSpeechBaseline(baseline)
	b.provenance = baseline.Thread.Evener.ConversationProvenance
	t.Cleanup(func() { cancel(); b.workers.Wait() })
	return b, device, speaker
}

func voiceQuestionTool(id, name string, args map[string]any) map[string]any {
	raw, _ := json.Marshal(args)
	return map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(raw)}}
}

// Everything except the queued multi-call response is served by the ordinary
// scripted LLM. This HTTP server is the external model boundary, not an Evener
// admission/history mock.
func voiceQuestionBatchProvider(t *testing.T, upstream string, batches <-chan []map[string]any) string {
	t.Helper()
	target, err := url.Parse(strings.TrimSuffix(upstream, "/v1"))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var request struct{ Tools []any }
			if json.Unmarshal(raw, &request) == nil && len(request.Tools) != 0 {
				select {
				case calls := <-batches:
					for i, call := range calls {
						call["index"] = i
					}
					w.Header().Set("Content-Type", "text/event-stream")
					for _, choice := range []map[string]any{
						{"index": 0, "delta": map[string]any{"role": "assistant", "tool_calls": calls}},
						{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"},
					} {
						chunk, _ := json.Marshal(map[string]any{"id": "voice-batch", "choices": []any{choice}})
						_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
					}
					_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
					return
				default:
				}
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/v1"
}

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
