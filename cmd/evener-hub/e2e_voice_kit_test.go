package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/appwire"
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
