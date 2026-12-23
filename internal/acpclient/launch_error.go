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
	// StepRunning is a harness that bound and later ended.
	StepRunning Step = "running"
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
	Code   int
	Signal string
	// ByEvener means Evener killed the process: its teardown, its context, or
	// its command's own cancellation.
	ByEvener bool
	// Confirmed means the process was reaped.
	Confirmed bool
}

// maxPeerErrorData bounds the peer's error message and data kept for diagnosis.
const maxPeerErrorData = 4 << 10

// PeerError is the JSON-RPC error the harness itself replied with.
type PeerError struct {
	Code    int
	Message string
	// Data is the peer's error data, omitted when larger than 4 KiB.
	Data json.RawMessage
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
// counts error replies to the binding request in flight, and judges the
// response to session/new. The SDK reports its own local failures (a
// disconnect, a context end, a result it cannot decode) as the same error type
// as a peer's reply, and reports a context end even for a reply it already
// read, so only the wire tells a harness that answered from one that did not.
// It decodes each frame as the SDK does, so a frame the SDK drops is never
// counted and never becomes the verdict. Judging refuses only what it can
// prove: a frame the SDK drops may still have reported a session the SDK never
// delivered, so once session/new is sent, each of these ends judging without a
// verdict:
//   - a line it cannot read an id from (not JSON, or a JSON value that is
//     neither an object nor null);
//   - the newline ending a line longer than maxWatchedLine;
//   - a malformed or differently spelled frame naming session/new's id;
//   - a dropped frame whose result carries a session id, whatever its id.
//
// A null line decodes as a message with no id, which the SDK also ignores.
type replyWatcher struct {
	r       io.Reader
	partial []byte
	// overlong is set from dropping the start of a line longer than
	// maxWatchedLine until that line's newline, which then ends judging: the
	// watcher cannot tell whether the dropped line was the answer.
	overlong bool
	active   atomic.Bool
	// requests names the session/new request whose response is judged.
	requests     *promptPipe
	errorReplies atomic.Int64
	// judgingEnded is set once the session/new verdict can no longer change: at
	// the first response the SDK may route to session/new, or by doubt(). Only
	// the reader goroutine touches it.
	judgingEnded bool
	// sessionNewDeclined means the response routed to session/new was an error
	// or a result without a session id.
	sessionNewDeclined atomic.Bool
	// sessionIDRecorded tracks whether onSessionID has already run for the
	// exact session/new request ID, independent of judgingEnded.
	sessionIDRecorded bool
	// onSessionID, when non-nil, records the sessionId from the session/new
	// response before the SDK reads any immediately-following session/update
	// notification (such as available_commands_update) on the same stream.
	onSessionID func(acp.SessionId)
}

// maxWatchedLine bounds the bytes kept while waiting for a newline. A longer
// line is not read, and ends judging without a verdict.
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
				w.partial, w.overlong = nil, true
			}
			return
		}
		if w.overlong || end > maxWatchedLine {
			w.doubt()
		} else {
			w.judge(w.partial[:end])
		}
		w.overlong = false
		w.partial = w.partial[end+1:]
	}
}

// doubt ends judging without a verdict once session/new was sent: a line the
// watcher cannot read may have been the harness's answer, perhaps carrying a
// session id, so no later reply proves that no session exists. A line read
// before session/new was sent cannot answer it.
func (w *replyWatcher) doubt() {
	if w.requests.sessionNewID.Load() != nil {
		w.judgingEnded = true
	}
}

// judge reads one whole line.
func (w *replyWatcher) judge(line []byte) {
	// The SDK skips blank lines, so one is no answer.
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	var f replyFrame
	if json.Unmarshal(line, &f) != nil {
		// The SDK drops a frame it cannot decode. If its id still names
		// session/new, no id can be read from it at all, or its result carries
		// a session id, it may be the answer or may have reported a session.
		var named struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(line, &named) != nil || w.requests.routesToSessionNew(named.ID) || !carriesNoSessionID(named.Result) {
			w.doubt()
		}
		return
	}
	if f.Method != "" {
		return
	}
	// A response carrying a session id that the SDK cannot route to
	// session/new (no id, a null id, or an id spelled as another type) may
	// have reported a session the SDK dropped, so a later error reply proves
	// nothing.
	if !w.requests.routesToSessionNew(f.ID) && !carriesNoSessionID(f.Result) {
		w.doubt()
	}
	if !isJSONValue(f.ID) {
		return
	}
	// Only an error reply routed to the binding request in flight is the
	// peer's. The SDK's own local failures are not replies, and a reply to any
	// other id answers nothing the binding asked.
	if f.Error != nil && w.requests.routesToBindingRequest(f.ID) {
		w.errorReplies.Add(1)
	}
	// The SDK delivers only the first response it routes to a request, so a
	// later duplicate never changes the verdict. A response routed to
	// session/new under an id spelled another way, such as 2.0, ends judging
	// without a verdict, which leaves the start uncertain.
	if !w.judgingEnded && w.requests.routesToSessionNew(f.ID) {
		w.judgingEnded = true
		if w.requests.isSessionNewID(f.ID) {
			w.sessionNewDeclined.Store(f.Error != nil || carriesNoSessionID(f.Result))
		}
	}
	if !w.sessionIDRecorded && w.requests.isSessionNewID(f.ID) {
		w.sessionIDRecorded = true
		if f.Error == nil && w.onSessionID != nil && len(f.Result) > 0 {
			var r acp.NewSessionResponse
			if json.Unmarshal(f.Result, &r) == nil && r.SessionId != "" {
				w.onSessionID(r.SessionId)
			}
		}
	}
}

// replyFrame has the field types of the SDK's own message (anyMessage,
// connection.go:24-31 in the pinned fork), decoded by the same encoding/json.
// The SDK drops a line that does not decode into it (connection.go:438-442),
// such as a "jsonrpc" that is not a string or an "error" that is not an error
// object, so such a line fails here too. Params is left out: as raw JSON it
// accepts every value.
type replyFrame struct {
	JSONRPC string            `json:"jsonrpc"`
	ID      json.RawMessage   `json:"id"`
	Method  string            `json:"method"`
	Error   *acp.RequestError `json:"error"`
	Result  json.RawMessage   `json:"result"`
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
// reads a null "id" as no reply to any request.
func isJSONValue(raw json.RawMessage) bool {
	v := bytes.TrimSpace(raw)
	return len(v) > 0 && !bytes.Equal(v, []byte("null"))
}

// stop ends watching; frames after a binding are not parsed.
func (w *replyWatcher) stop() {
	w.active.Store(false)
}
