// Package fakellm serves a scriptable OpenAI chat-completions-compatible
// provider so a live stack — a real evener-hub, a real evener daemon child, a
// real session loop — can be driven one model round at a time with no
// provider credential, no network, and no wall-clock guessing about when a
// turn is "still busy". It is the deterministic half of the boundary
// AGENTS.md draws: evener plumbing (appwire RPC, daemon queues, session loops)
// gets a scripted provider; only model behaviour itself stays live.
//
// A test holds a turn open simply by not answering. Example (in
// example_test.go) is that sequence end to end; it is a compiled example
// rather than a snippet in this comment so it cannot drift away from the
// signatures it calls.
//
// Requests carrying no tools — the background session namer's structured
// GenerateObject call — are answered automatically and never surface on
// Next, so a test only ever sees the session's own loop.
package fakellm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ModelID is the model the fake advertises on /models. Point a providers.toml
// instance at BaseURL and spawn against "<instance>/" + ModelID.
const ModelID = "fake-test-model"

// SwitchTargetID is a second id AdvertiseModels can list alongside ModelID, so
// a test can drive a genuine mid-session switch (thread/model/set) against a
// target the live membership preflight accepts.
const SwitchTargetID = "fake-switch-target"

// autoNameJSON answers the session namer's structured-output call. The namer
// runs on a detached goroutine the moment a turn starts, so every live-stack
// test would otherwise have to know about it.
const autoNameJSON = `{"name":"Fake Session"}`

// Server is a running fake provider. The zero value is not usable; call New.
type Server struct {
	listener net.Listener
	http     *http.Server
	calls    chan *Call

	closeOnce sync.Once
	closed    chan struct{}

	// modelsMu guards advertised; the /models handler runs on the HTTP
	// goroutine while a test configures the list from the test goroutine.
	modelsMu   sync.Mutex
	advertised []string
	namerMu    sync.Mutex
	namerHold  chan struct{}

	// heldMu guards held, the channel every reply HoldFinish keeps open waits
	// on. finishHeld closes it and starts another for later replies.
	heldMu sync.Mutex
	held   chan struct{}
}

// Call is one model request from the session loop, paused until the test
// answers it. While a Call is outstanding the session's turn is in flight,
// which is exactly the window steer, queue, and interrupt act on.
type Call struct {
	// Body is the decoded chat-completions request.
	Body map[string]any

	toolCallID     string
	affinityHeader string
	holdFinish     bool
	cancelled      <-chan struct{}
	once           sync.Once
	reply          chan reply
}

// Cancelled is closed when the requester has given up on this round -- a Stop
// cancels the in-flight model request. An answer sent after that is
// discarded, so a driver holding the round should stop holding, and must not
// commit per-session side effects for a round the session will never record.
func (c *Call) Cancelled() <-chan struct{} { return c.cancelled }

// AffinityHeader is the session-affinity header value from the request, if present.
// It may be one of session_id, x-client-request-id, or x-session-affinity headers
// sent by evener when session_affinity_headers is configured. Empty if absent.
func (c *Call) AffinityHeader() string { return c.affinityHeader }

type reply struct {
	status     int
	errorCode  string
	text       string
	pieces     []string // text, as the deltas to stream it in; none means one
	next       <-chan struct{}
	toolName   string
	toolArgs   map[string]any
	toolID     string
	holdFinish bool
}

// toolCallSeq mints tool-call ids. The id is the key a transcript pairs a
// result to its call by (internal/appprojector), so reusing one drops or
// misattributes later results and any assertion about tool rows would be
// measuring that collision. It counts across servers: a session only needs
// its own ids to be distinct, and one counter gives more than that.
var toolCallSeq atomic.Uint64

func mintToolCallID() string { return fmt.Sprintf("call_fakellm_%d", toolCallSeq.Add(1)) }

// New starts a fake provider on a kernel-assigned loopback port.
func New() (*Server, error) { return NewOn("127.0.0.1:0") }

// NewOn starts a fake provider on an explicit host:port. Pass "127.0.0.1:0"
// to let the kernel assign the port and read it back from Addr.
func NewOn(addr string) (*Server, error) {
	var config net.ListenConfig
	listener, err := config.Listen(context.Background(), "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("fakellm: listen on %s: %w", addr, err)
	}
	s := &Server{
		listener: listener,
		calls:    make(chan *Call),
		closed:   make(chan struct{}),
		held:     make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", s.handleModels)
	mux.HandleFunc("/v1/chat/completions", s.handleChat)
	mux.HandleFunc("POST /held-replies/finish", s.finishHeld)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "fakellm: unexpected path "+r.URL.Path, http.StatusNotFound)
	})
	s.http = &http.Server{Handler: mux, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		// A held round keeps its HTTP handler parked, so Serve returns only
		// once Close shuts the listener down.
		_ = s.http.Serve(listener)
	}()
	return s, nil
}

// Addr is the fake's real listen address, host:port.
func (s *Server) Addr() string { return s.listener.Addr().String() }

// BaseURL is the value to put in a providers.toml instance's base_url.
func (s *Server) BaseURL() string { return "http://" + s.Addr() + "/v1" }

// FinishHeldURL finishes every reply HoldFinish is keeping open, on a POST.
// It is a URL because the driver that sees the live reply can be a browser
// test in another process.
func (s *Server) FinishHeldURL() string { return "http://" + s.Addr() + "/held-replies/finish" }

// Close releases every paused call and shuts the listener down.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.closed)
		_ = s.http.Close()
	})
}

// HoldNamer parks every session-namer reply until release runs, so a test can
// keep the namer's background work in flight past the session's own turn, as a
// slow provider can. release is safe to call more than once.
func (s *Server) HoldNamer() (release func()) {
	hold := make(chan struct{})
	s.namerMu.Lock()
	s.namerHold = hold
	s.namerMu.Unlock()
	return sync.OnceFunc(func() { close(hold) })
}

// Next returns the next model request from the session loop, blocking until
// one arrives. done cancels the wait; a closed Server reports an error rather
// than blocking forever.
func (s *Server) Next(done <-chan struct{}) (*Call, error) {
	select {
	case call := <-s.calls:
		return call, nil
	case <-s.closed:
		return nil, errors.New("fakellm: server closed while waiting for a model request")
	case <-done:
		return nil, errors.New("fakellm: timed out waiting for a model request")
	}
}

// RespondText finishes the round with an assistant message and finish_reason
// "stop", which ends the turn.
func (c *Call) RespondText(text string) {
	c.respond(reply{text: text})
}

// RespondTextInPieces is RespondText with the text in several deltas, for a
// test that watches it grow. Each delta after the first, and the finish, waits
// for a value from next. Closing next lets the rest go.
//
// Only a stream that waits receives from next: not one whose requester has gone
// (see Cancelled), nor a reply to a request that doesn't stream, which gets the
// whole text at once.
func (c *Call) RespondTextInPieces(next <-chan struct{}, pieces ...string) {
	c.respond(reply{text: strings.Join(pieces, ""), pieces: pieces, next: next})
}

// RespondHTTPError returns an external provider failure before streaming begins.
func (c *Call) RespondHTTPError(status int, code string) {
	c.respond(reply{status: status, errorCode: code})
}

// RespondToolCall finishes the round with a single tool call, so the session
// runs the tool and comes back for another round — the seam where queued
// steering is injected (agent/session_tool_round.go).
func (c *Call) RespondToolCall(name string, args map[string]any) {
	c.respond(reply{toolName: name, toolArgs: args, toolID: c.toolCallID})
}

// HoldFinish keeps this call's streamed answer open after its content, until
// a POST to FinishHeldURL. The requester then has the whole text or tool call
// in a round that cannot settle, which is the only time a reader is certain
// to see it live: once a round's reply is recorded, the daemon drops the live
// events it has yet to publish for it. Call it before answering.
func (c *Call) HoldFinish() { c.holdFinish = true }

// ToolCallID is the id a tool-call answer to this request will carry. It is
// minted when the request arrives, so a caller can record it before it
// answers.
func (c *Call) ToolCallID() string { return c.toolCallID }

func (c *Call) respond(r reply) {
	r.holdFinish = c.holdFinish
	c.once.Do(func() {
		c.reply <- r
		close(c.reply)
	})
}

// Texts returns every message's text content in wire order, as
// "<role>: <text>" lines. Tests assert on it to prove a steered or queued
// message actually reached the model request.
func (c *Call) Texts() []string {
	raw, _ := c.Body["messages"].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		out = append(out, role+": "+contentText(msg["content"]))
	}
	return out
}

// PreviousToolCallID is the id of the last tool call the conversation in this
// request replays — the id this fake gave the same session's previous round.
// It is empty on a session's first round.
//
// It is the one stable per-session handle a request carries. Two sessions can
// be started from the same prompt, model and working directory, so nothing in
// the messages tells them apart; the ids do, because every one is unique
// (ToolCallID) and a session replays its own.
//
// Both forms of the id count: the assistant message that made the call, and
// the tool message that answered it. A context compaction keeps the most
// recent turns verbatim and folds the rest into a user-role checkpoint
// (contextmgr.checkpoint, PreserveRecentTurns), and its cut can land between
// an assistant call and its result — measured against a live hub, where the
// newest assistant message was gone and its result, carrying the same id, was
// not. Reading either keeps the handle across that.
func (c *Call) PreviousToolCallID() string {
	raw, _ := c.Body["messages"].([]any)
	previous := ""
	for _, item := range raw {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := msg["tool_call_id"].(string); id != "" {
			previous = id
		}
		calls, _ := msg["tool_calls"].([]any)
		for _, entry := range calls {
			call, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if id, _ := call["id"].(string); id != "" {
				previous = id
			}
		}
	}
	return previous
}

// Contains reports whether any message in the request carries the substring.
func (c *Call) Contains(substr string) bool {
	for _, line := range c.Texts() {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

// contentText flattens both content shapes the adapter emits: a bare string,
// or an array of {"type":"text","text":...} parts.
func contentText(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, part := range v {
			piece, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := piece["text"].(string); ok {
				b.WriteString(text)
			}
		}
		return b.String()
	default:
		return ""
	}
}

// AdvertiseModels replaces the ids /models lists. The default is ModelID
// alone; a mid-session switch test lists SwitchTargetID beside it so the
// daemon's live membership validation accepts the switch target. Must be
// called before the session resolves its model list.
func (s *Server) AdvertiseModels(ids ...string) {
	s.modelsMu.Lock()
	s.advertised = slices.Clone(ids)
	s.modelsMu.Unlock()
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	s.modelsMu.Lock()
	ids := s.advertised
	s.modelsMu.Unlock()
	if len(ids) == 0 {
		ids = []string{ModelID}
	}
	type listedModel struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	models := make([]listedModel, len(ids))
	for i, id := range ids {
		models[i] = listedModel{ID: id, Object: "model"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Object string        `json:"object"`
		Data   []listedModel `json:"data"`
	}{Object: "list", Data: models})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "fakellm: decode request: "+err.Error(), http.StatusBadRequest)
		return
	}
	stream, _ := body["stream"].(bool)

	// No tools means this is not the session loop: it is the background
	// namer's GenerateObject call. Answer it inline so it never steals a
	// round from the test's script.
	if tools, ok := body["tools"].([]any); !ok || len(tools) == 0 {
		s.namerMu.Lock()
		hold := s.namerHold
		s.namerMu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			case <-s.closed:
				http.Error(w, "fakellm: server closed", http.StatusServiceUnavailable)
				return
			}
		}
		s.writeReply(w, r, stream, reply{text: autoNameJSON})
		return
	}

	// Extract affinity header if present. Prefer session_id, then x-client-request-id, then x-session-affinity.
	// All three should have the same value when present, but we prioritize in this order.
	affinityHeader := r.Header.Get("session_id")
	if affinityHeader == "" {
		affinityHeader = r.Header.Get("x-client-request-id")
	}
	if affinityHeader == "" {
		affinityHeader = r.Header.Get("x-session-affinity")
	}

	call := &Call{Body: body, toolCallID: mintToolCallID(), affinityHeader: affinityHeader, cancelled: r.Context().Done(), reply: make(chan reply, 1)}
	select {
	case s.calls <- call:
	case <-r.Context().Done():
		return
	case <-s.closed:
		http.Error(w, "fakellm: server closed", http.StatusServiceUnavailable)
		return
	}

	select {
	case rep := <-call.reply:
		s.writeReply(w, r, stream, rep)
	case <-r.Context().Done():
		// The daemon gave up (interrupt cancels the in-flight model call).
	case <-s.closed:
	}
}

func (s *Server) finishHeld(w http.ResponseWriter, _ *http.Request) {
	s.heldMu.Lock()
	close(s.held)
	s.held = make(chan struct{})
	s.heldMu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeReply(w http.ResponseWriter, r *http.Request, stream bool, rep reply) {
	if rep.status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
			"code": rep.errorCode, "type": "invalid_request_error", "message": rep.errorCode,
		}})
		return
	}
	if stream {
		s.writeSSE(w, r, rep)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(nonStreamBody(rep))
}

func nonStreamBody(rep reply) []byte {
	message := map[string]any{"role": "assistant"}
	finish := "stop"
	if rep.toolName != "" {
		finish = "tool_calls"
		message["tool_calls"] = []any{toolCallJSON(rep)}
	} else {
		message["content"] = rep.text
	}
	payload := map[string]any{
		"id":      "fakellm-1",
		"model":   ModelID,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	}
	out, err := json.Marshal(payload)
	if err != nil {
		// The payload is built from plain maps of strings; marshalling it
		// cannot fail, but a silent empty body would be a mystery to debug.
		return []byte(`{"error":{"message":"fakellm: marshal response"}}`)
	}
	return out
}

func (s *Server) writeSSE(w http.ResponseWriter, r *http.Request, rep reply) {
	// Taken before any content is sent, so a finish that answers that content
	// always reaches this reply.
	s.heldMu.Lock()
	held := s.held
	s.heldMu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}

	var chunks []map[string]any
	add := func(delta map[string]any) {
		chunks = append(chunks, map[string]any{
			"id": "fakellm-1", "model": ModelID, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}},
		})
	}
	finish := "stop"
	if rep.toolName != "" {
		finish = "tool_calls"
		add(map[string]any{"tool_calls": []any{toolCallJSON(rep)}})
	} else {
		pieces := rep.pieces
		if len(pieces) == 0 {
			pieces = []string{rep.text}
		}
		for _, piece := range pieces {
			add(map[string]any{"role": "assistant", "content": piece})
		}
	}
	chunks = append(chunks, map[string]any{
		"id":      "fakellm-1",
		"model":   ModelID,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
	})
	// wait reports whether the requester is still there once gate lets go.
	wait := func(gate <-chan struct{}) bool {
		select {
		case <-gate:
			return true
		case <-r.Context().Done():
			return false
		case <-s.closed:
			return false
		}
	}
	for i, chunk := range chunks {
		if i > 0 && rep.next != nil && !wait(rep.next) {
			return
		}
		if i == len(chunks)-1 && rep.holdFinish && !wait(held) {
			return
		}
		encoded, err := json.Marshal(chunk)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", encoded)
		flush()
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flush()
}

func toolCallJSON(rep reply) map[string]any {
	args, err := json.Marshal(rep.toolArgs)
	if err != nil {
		args = []byte("{}")
	}
	return map[string]any{
		"index":    0,
		"id":       rep.toolID,
		"type":     "function",
		"function": map[string]any{"name": rep.toolName, "arguments": string(args)},
	}
}
