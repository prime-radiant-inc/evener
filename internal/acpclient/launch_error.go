package acpclient

import (
	"bytes"
	"encoding/json"
	"io"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// Step is how far a launch got.
type Step string

const (
	StepSpawn         Step = "spawn"
	StepInitialize    Step = "initialize"
	StepSessionNew    Step = "session_new"
	StepSessionResume Step = "session_resume"
)

// SessionNewState says whether the harness may have created a session.
type SessionNewState int

const (
	// SessionNewNotSent means no session/new request reached the harness: none
	// was sent, or its write failed before the request's whole JSON text was on
	// the harness's stdin.
	SessionNewNotSent SessionNewState = iota
	// SessionNewPending means the request was sent and no reply arrived, so the
	// harness may have created a session.
	SessionNewPending
	// SessionNewAnswered means the harness replied with an error, or with a
	// result that carries no session id, whether the SDK delivered that reply
	// or it was read just before the binding's deadline. A result followed by a
	// local failure stays Pending: the harness may have created the session.
	SessionNewAnswered
)

// Exit describes how the harness process ended. Code and Signal are valid only
// when Confirmed.
type Exit struct {
	Code   int    `json:"code"`
	Signal string `json:"signal"`
	// ByEvener means Evener killed the process: its teardown, its context, or
	// its command's own cancellation.
	ByEvener bool `json:"by_evener"`
	// Confirmed means the process was reaped.
	Confirmed bool `json:"confirmed"`
}

// maxPeerErrorData bounds the peer's error message and data kept for diagnosis.
const maxPeerErrorData = 4 << 10

// PeerError is the JSON-RPC error the harness itself replied with.
type PeerError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	// Data is the peer's error data, omitted when larger than 4 KiB.
	Data json.RawMessage `json:"data,omitempty"`
}

// LaunchError reports a failed launch of an ACP harness. Its Error text carries
// no peer or stderr text: those reach logs, wire messages and a delegating
// parent's transcript, and are for callers that scrub them first.
type LaunchError struct {
	Step    Step
	Fresh   bool
	Elapsed time.Duration
	Exit    Exit
	// SessionNew is NotSent for a resume binding.
	SessionNew       SessionNewState
	DeadlineExceeded bool
	ProtocolMismatch bool
	Peer             *PeerError
	Stderr           string
	// InitializeName and InitializeVersion are the agentInfo of a successful
	// initialize: whatever speaks ACP, a connector or a native harness.
	InitializeName    string
	InitializeVersion string

	// cause is the Evener-side error: a sentinel, the exec error, the context
	// error and the close error.
	cause error
}

func (e *LaunchError) Error() string {
	text := "ACP harness failed at " + string(e.Step)
	if e.cause != nil {
		text += ": " + e.cause.Error()
	}
	return text
}

func (e *LaunchError) Unwrap() error { return e.cause }

// Refused reports that no session can have been created: a fresh binding whose
// harness is confirmed gone and whose session/new either never reached it or
// was answered with an error or without a session id.
func (e *LaunchError) Refused() bool {
	return e.Fresh && e.Exit.Confirmed && e.SessionNew != SessionNewPending
}

// replyWatcher reads the harness's responses while a binding is in flight. It
// counts error replies to any request, and judges the response to session/new.
// The SDK reports its own local failures (a disconnect, a context end, a result
// it cannot decode) as the same error type as a peer's reply, and reports a
// context end even for a reply it already read, so only the wire tells a
// harness that answered from one that did not.
type replyWatcher struct {
	r       io.Reader
	partial []byte
	active  atomic.Bool
	// requests names the session/new request whose response is judged.
	requests     *promptPipe
	errorReplies atomic.Int64
	// sessionNewReplied is set by the first response to session/new; only the
	// reader goroutine touches it.
	sessionNewReplied bool
	// sessionNewDeclined means that response was an error or a result without a
	// session id.
	sessionNewDeclined atomic.Bool
}

// maxWatchedLine bounds the bytes kept while waiting for a newline.
const maxWatchedLine = 1 << 20

func newReplyWatcher(r io.Reader, requests *promptPipe) *replyWatcher {
	w := &replyWatcher{r: r, requests: requests}
	w.active.Store(true)
	return w
}

func (w *replyWatcher) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	if n > 0 && w.active.Load() {
		w.scan(p[:n])
	}
	return n, err
}

// scan runs on the connection's single reader goroutine.
func (w *replyWatcher) scan(chunk []byte) {
	w.partial = append(w.partial, chunk...)
	for {
		end := bytes.IndexByte(w.partial, '\n')
		if end < 0 {
			if len(w.partial) > maxWatchedLine {
				w.partial = nil
			}
			return
		}
		var f struct {
			Method string
			ID     json.RawMessage `json:"id"`
			Error  json.RawMessage
			Result json.RawMessage
		}
		if json.Unmarshal(w.partial[:end], &f) == nil && f.Method == "" && isJSONValue(f.ID) {
			if isJSONValue(f.Error) {
				w.errorReplies.Add(1)
			}
			// The SDK delivers only the first response to a request, so a later
			// duplicate never changes the verdict.
			if !w.sessionNewReplied && w.requests.isSessionNewID(f.ID) {
				w.sessionNewReplied = true
				w.sessionNewDeclined.Store(isJSONValue(f.Error) || carriesNoSessionID(f.Result))
			}
		}
		w.partial = w.partial[end+1:]
	}
}

// carriesNoSessionID reports whether a success reply's result, decoded as
// SendRequest decodes a session/new result, has no session id. An absent result
// decodes as the zero response. An undecodable result is not counted: delivered,
// it leaves the binding uncertain, and read before the deadline it must too.
func carriesNoSessionID(result json.RawMessage) bool {
	var r acp.NewSessionResponse
	if len(result) > 0 && json.Unmarshal(result, &r) != nil {
		return false
	}
	return r.SessionId == ""
}

// answeredWithoutSession reports whether the response to session/new was an
// error reply or a result without a session id.
func (w *replyWatcher) answeredWithoutSession() bool {
	return w.sessionNewDeclined.Load()
}

// isJSONValue reports whether a field is present and not JSON null. The SDK
// reads a null "error" as absent and a null "id" as no reply to any request,
// so neither makes a frame an error reply.
func isJSONValue(raw json.RawMessage) bool {
	v := bytes.TrimSpace(raw)
	return len(v) > 0 && !bytes.Equal(v, []byte("null"))
}

// stop ends watching; frames after a binding are not parsed.
func (w *replyWatcher) stop() {
	w.active.Store(false)
}
