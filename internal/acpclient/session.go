// Package acpclient owns one ACP v1 stdio connection and its harness process.
package acpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/execsupport/tailbuf"
)

// Observer receives typed callbacks. Permission must respect ctx cancellation;
// a selected option is valid only for the request which offered it.
type Observer interface {
	Update(context.Context, acp.SessionNotification) error
	Permission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error)
}

type Session struct {
	conn       *acp.ClientSideConnection
	input      promptPipe
	observer   Observer
	life       context.Context
	shutdown   context.CancelFunc
	done       chan struct{}
	reapedAt   time.Time // written before done closes
	mu         sync.Mutex
	id         acp.SessionId
	advertised []acp.SessionConfigOption
	resume     bool
	turn       context.Context
	cancelAsks context.CancelFunc
	pgid       int
	started    time.Time
	// begin and secrets are what Open began with, kept for Ended.
	begin   time.Time
	secrets map[string]string

	// replies sees the harness's response frames during binding.
	replies *replyWatcher
	// trace is how far binding got; guarded by mu.
	trace launchTrace
	// stderrRead is drained into stderrTail until EOF or release; stderrDone
	// closes when the drain ends.
	stderrRead    *os.File
	stderrTail    *tailbuf.Buffer
	stderrDone    chan struct{}
	stderrRelease sync.Once
	// evenerCanceled is set when the command's own cancellation runs, and
	// evenerKilled before teardown kills the harness; exit is written by
	// supervise before done closes.
	evenerCanceled atomic.Bool
	evenerKilled   atomic.Bool
	exit           Exit
}

// launchTrace is what binding learned, for a LaunchError.
type launchTrace struct {
	step             Step
	sessionNew       SessionNewState
	peer             *PeerError
	protocolMismatch bool
	agentName        string
	agentVersion     string
}

// stderrTailLimit bounds the harness stderr kept for a failure report.
const stderrTailLimit = 16 << 10

// stderrDrainChunk is the read size of the stderr drain, small because every
// live session holds one.
const stderrDrainChunk = 4 << 10

// stderrWait is how long Evener waits after the reap for a reaped harness's
// stderr to end; a descendant holding it open must not delay teardown.
const stderrWait = 500 * time.Millisecond

// The SDK serializes writes, but marshals each request before taking its
// write lock. Cancel must not overtake a prompt that is still being marshaled.
type promptPipe struct {
	io.Writer
	pending      atomic.Pointer[chan struct{}]
	sessionNewID atomic.Pointer[json.RawMessage]
	// bindingID is the id of the last initialize, session/new or session/resume
	// request written: the request a peer's error reply can answer while a
	// binding is in flight.
	bindingID atomic.Pointer[json.RawMessage]
	// sessionNewUndelivered is set when a session/new write failed before the
	// request's whole JSON text reached the harness's stdin.
	sessionNewUndelivered atomic.Bool
}

// Write takes one whole frame: the SDK writes each message, newline included,
// in a single call.
func (w *promptPipe) Write(frame []byte) (int, error) {
	// Only a frame that can matter is decoded. A prompt is sent only after
	// pending is set, and a binding request names its method in plain text. A
	// binding frame missed here is neither recorded nor judged, which can only
	// leave the start uncertain, never refused.
	var method string
	var id json.RawMessage
	if w.pending.Load() != nil || namesBindingMethod(frame) {
		method, id = frameEnvelope(frame)
	}
	if slices.Contains(bindingMethods, method) {
		// Recorded before the write: the harness can answer as soon as it reads
		// the frame.
		id = bytes.TrimSpace(id)
		w.bindingID.Store(&id)
		if method == acp.AgentMethodSessionNew {
			w.sessionNewID.Store(&id)
		}
	}
	n, err := w.Writer.Write(frame)
	// frame[:n] is all the harness can have read. Without the request's whole
	// JSON text no reader can decode it; a request missing only its newline may
	// still be decoded, by a streaming reader or by a line reader at end of
	// input, so it counts as delivered.
	if err != nil && method == acp.AgentMethodSessionNew && !json.Valid(frame[:n]) {
		w.sessionNewUndelivered.Store(true)
	}
	if ready := w.pending.Load(); ready != nil && method == acp.AgentMethodSessionPrompt {
		w.pending.Store(nil)
		close(*ready)
	}
	return n, err
}

// bindingMethods are the requests that bind a session. While one is in flight,
// a peer's error reply can answer it.
var bindingMethods = []string{acp.AgentMethodInitialize, acp.AgentMethodSessionNew, acp.AgentMethodSessionResume}

// namesBindingMethod reports whether a frame may be a binding request, which
// names its method in plain text.
func namesBindingMethod(frame []byte) bool {
	return slices.ContainsFunc(bindingMethods, func(m string) bool {
		return bytes.Contains(frame, []byte(m))
	})
}

// isSessionNewID reports whether a response's id is byte for byte the
// session/new request's, as a harness echoing the SDK's id writes it.
func (w *promptPipe) isSessionNewID(id json.RawMessage) bool {
	sent := w.sessionNewID.Load()
	return sent != nil && bytes.Equal(bytes.TrimSpace(id), *sent)
}

// routesToSessionNew reports whether the SDK may deliver a response with this
// id as the session/new reply.
func (w *promptPipe) routesToSessionNew(id json.RawMessage) bool {
	return routesTo(w.sessionNewID.Load(), id)
}

// routesToBindingRequest reports whether the SDK may deliver a response with
// this id as the reply to the binding request in flight.
func (w *promptPipe) routesToBindingRequest(id json.RawMessage) bool {
	return routesTo(w.bindingID.Load(), id)
}

// routesTo reports whether the SDK may deliver a response with this id as the
// reply to the request sent under id sent. The SDK keys a response by
// canonicalJSONRPCIDKey (connection.go:201, applied at connection.go:601-609
// in the pinned fork), under which numbers of equal value, such as 2 and 2.0,
// name one request, and keys each request it sends by its plain unsigned
// integer id (prepareRequest, connection.go:782-798). Two JSON numbers of
// equal value parse to the same float64, so comparing float64 values misses
// no id the SDK matches. It can match an id the SDK does not, such as
// 2.0000000000000001, which only ends judging early and leaves the start
// uncertain.
func routesTo(sent *json.RawMessage, id json.RawMessage) bool {
	if sent == nil {
		return false
	}
	got, err := strconv.ParseFloat(string(bytes.TrimSpace(id)), 64)
	if err != nil {
		return false
	}
	want, err := strconv.ParseFloat(string(*sent), 64)
	return err == nil && got == want
}

// frameEnvelope is a frame's JSON-RPC method and id, both empty for a frame
// that does not decode.
func frameEnvelope(frame []byte) (method string, id json.RawMessage) {
	var envelope struct {
		Method string
		ID     json.RawMessage `json:"id"`
	}
	if json.Unmarshal(frame, &envelope) != nil {
		return "", nil
	}
	return envelope.Method, envelope.ID
}

const closeLimit = 2 * time.Second

// closeSessionForOpen closes a session whose binding failed. A test can make
// the close fail to prove Open still hands back the handle that owns teardown.
// It ends the process but keeps the stderr capture open for the failure report.
var closeSessionForOpen = func(s *Session) error { return s.closeProcess() }

var ErrAuthenticationRequired = errors.New("ACP authentication required: sign in to the harness on its owning host")

// ErrStartAuthRequired means a fresh binding was refused and its process was reaped.
var ErrStartAuthRequired = fmt.Errorf("new session refused: %w", ErrAuthenticationRequired)

// ErrStartFailed means the harness process never started at all, such as a
// launcher whose interpreter is missing. No protocol exchange and no session
// can have happened, so a caller treats the outcome as refused, never
// uncertain, and the harness's own start error rides along for the person.
var ErrStartFailed = errors.New("ACP harness did not start")

// Preserve the recovery action without returning the peer's error message or data.
func rpcError(err error, fallback string) error {
	var rpc *acp.RequestError
	if errors.As(err, &rpc) && rpc.Code == acp.NewAuthRequired(nil).Code {
		return ErrAuthenticationRequired
	}
	return errors.New(fallback)
}

// OpenOptions configures optional ACP protocol extensions for OpenWithOptions.
type OpenOptions struct {
	// InitialConfig carries the config option values a new session should start
	// with; the harness ignores values it does not know.
	InitialConfig []acp.InitialSessionConfigOption
	// SystemPrompt, when non-nil, overrides or appends the agent's system prompt
	// on session/new and session/resume. The harness must advertise
	// sessionCapabilities.systemPrompt (and mode.override when Mode is override).
	SystemPrompt *acp.SystemPrompt
	// SessionMeta, when non-empty, is attached as _meta on session/new and
	// session/resume.
	SessionMeta acp.Meta
	// EnableCompaction advertises clientCapabilities.session.compaction during
	// initialize so the harness may emit typed compaction_update notifications.
	EnableCompaction bool
}

// Open takes ownership of an unstarted command. A supplied SysProcAttr must
// place it in its own process group. The context bounds negotiation only.
// secrets maps a secret value to its placeholder; with the values of the MCP
// servers' env, they are replaced in the diagnostics a *LaunchError carries.
// initialConfig carries the config option values a new session should start
// with; the harness ignores values it does not know. A failed launch returns a
// *LaunchError, and the session alongside it only when its close could not
// confirm the harness exited, so the caller can finish that teardown.
func Open(ctx context.Context, cmd *exec.Cmd, cwd, resumeID string, mcpServers []acp.McpServer, observer Observer, secrets map[string]string, initialConfig ...acp.InitialSessionConfigOption) (*Session, error) {
	return OpenWithOptions(ctx, cmd, cwd, resumeID, mcpServers, observer, secrets, OpenOptions{
		InitialConfig: initialConfig,
	})
}

// OpenWithOptions opens an ACP session with explicit protocol options such as
// systemPrompt override, session _meta, and client compaction capability.
func OpenWithOptions(ctx context.Context, cmd *exec.Cmd, cwd, resumeID string, mcpServers []acp.McpServer, observer Observer, secrets map[string]string, opts OpenOptions) (*Session, error) {
	begin := time.Now()
	if mcpServers == nil {
		mcpServers = []acp.McpServer{}
	}
	s, err := startHarness(ctx, cmd, cwd, resumeID, observer, true)
	if err != nil {
		// No process exists, so nothing is left to confirm.
		return nil, &LaunchError{Step: StepSpawn, Fresh: resumeID == "", Elapsed: time.Since(begin), Exit: Exit{Confirmed: true}, cause: err}
	}
	s.begin, s.secrets = begin, mcpEnvSecrets(secrets, mcpServers)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stopTimeout := context.AfterFunc(ctx, s.shutdown)
	err = s.bind(ctx, cwd, resumeID, mcpServers, opts)
	s.replies.stop()
	if !stopTimeout() || err != nil {
		closeErr := closeSessionForOpen(s)
		ctxErr := ctx.Err()
		le := s.launchError(begin, err, ctxErr, closeErr, resumeID == "")
		le.scrub(s.secrets, s.stderrTail.Wrapped())
		if closeErr != nil {
			// The close could not confirm exit, so the caller takes the handle
			// only to finish the teardown it owns.
			return s, le
		}
		s.releaseStderr()
		return nil, le
	}
	return s, nil
}

// launchError snapshots what a failed binding learned. It first waits, bounded,
// for the harness's stderr to end so the tail holds its last output. err is the
// binding's error, ctxErr the binding context's, and closeErr the close's; a
// nil closeErr means the harness was reaped.
func (s *Session) launchError(begin time.Time, err, ctxErr, closeErr error, fresh bool) *LaunchError {
	s.awaitStderrEnd()
	s.mu.Lock()
	defer s.mu.Unlock()
	le := &LaunchError{
		Step:              s.trace.step,
		Fresh:             fresh,
		SessionNew:        s.trace.sessionNew,
		DeadlineExceeded:  errors.Is(ctxErr, context.DeadlineExceeded),
		ProtocolMismatch:  s.trace.protocolMismatch,
		Peer:              s.trace.peer,
		Stderr:            s.stderrTail.String(),
		InitializeName:    s.trace.agentName,
		InitializeVersion: s.trace.agentVersion,
		Elapsed:           time.Since(begin),
	}
	if err == nil {
		// The binding succeeded and only the deadline came late: the harness
		// returned a session, so the launch is never a refusal.
		le.SessionNew = SessionNewPending
	}
	if closeErr == nil {
		le.Exit = s.exit
		le.Exit.Confirmed = true
	}
	// Only a refused start (provably no session) is the authentication
	// refusal the worker reports as exit 80; a doubted one stays uncertain.
	if le.Refused() && ctxErr == nil && errors.Is(err, ErrAuthenticationRequired) {
		le.cause = ErrStartAuthRequired
	} else {
		le.cause = errors.Join(err, ctxErr, closeErr)
	}
	return le
}

// awaitStderrEnd waits, bounded, for the harness's stderr to end so the tail
// holds its last output. The bound is stderrWait after the reap, so a
// descendant holding the pipe open costs at most that, however many callers
// wait. A caller that runs before the reap is recorded gets stderrWait from
// now.
func (s *Session) awaitStderrEnd() {
	wait := stderrWait
	select {
	case <-s.done:
		wait = time.Until(s.reapedAt.Add(stderrWait))
	default:
	}
	select {
	case <-s.stderrDone:
	case <-time.After(wait):
	}
}

// Ended reports how a bound harness ended, scrubbed as Open scrubs a failed
// launch. It returns nil until Done has closed, and then waits at most
// stderrWait for the harness's stderr, unless Evener ended it: that end keeps
// no diagnostic, so its last output is not worth waiting for.
func (s *Session) Ended() *LaunchError {
	select {
	case <-s.done:
	default:
		return nil
	}
	if !s.exit.ByEvener {
		s.awaitStderrEnd()
	}
	s.mu.Lock()
	name, version := s.trace.agentName, s.trace.agentVersion
	s.mu.Unlock()
	le := &LaunchError{
		Step:              StepRunning,
		Elapsed:           time.Since(s.begin),
		Exit:              s.exit,
		Stderr:            s.stderrTail.String(),
		InitializeName:    name,
		InitializeVersion: version,
	}
	le.Exit.Confirmed = true
	le.scrub(s.secrets, s.stderrTail.Wrapped())
	return le
}

// startHarness validates and starts an unstarted ACP harness process, connects
// the SDK client over freshly claimed stdio pipes, optionally captures the
// unreaped process-group identity for durable session claims, and starts the
// supervisor and stderr drain goroutines.
func startHarness(ctx context.Context, cmd *exec.Cmd, cwd, resumeID string, observer Observer, claimProcessGroup bool) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cmd == nil || cmd.Process != nil || cmd.Env == nil || !filepath.IsAbs(cmd.Path) || !filepath.IsAbs(cmd.Dir) || !filepath.IsAbs(cwd) || cmd.Stdin != nil || cmd.Stdout != nil {
		return nil, errors.New("ACP requires a configured command with unclaimed stdio")
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	s := &Session{observer: observer, done: make(chan struct{}), id: acp.SessionId(resumeID), stderrTail: tailbuf.New(stderrTailLimit), stderrDone: make(chan struct{})}
	s.trace.step = StepInitialize
	s.life, s.shutdown = context.WithCancel(context.Background())
	s.input.Writer = input
	output, childEnds, err := s.connectHarness(cmd, &s.input)
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	if cancel := cmd.Cancel; cancel != nil {
		// A command built with a context kills its own process; that is still
		// Evener's doing.
		cmd.Cancel = func() error {
			s.evenerCanceled.Store(true)
			return cancel()
		}
	}
	err = cmd.Start()
	for _, end := range childEnds {
		_ = end.Close()
	}
	if err != nil {
		_ = input.Close()
		_ = output.Close()
		_ = s.stderrRead.Close()
		return nil, fmt.Errorf("%w: %w", ErrStartFailed, err)
	}
	// Capture the group's identity while the child is still unreaped: os/exec
	// holds its pid until Wait, so this read cannot land on a recycled pid, and
	// a later reap of a recorded claim never signals an unrelated group.
	if claimProcessGroup && procgroup.ProcessGroupsSupported {
		s.pgid = cmd.Process.Pid
		if started, ok := procgroup.ProcessStartTime(s.pgid); ok {
			s.started = started
		}
	}
	go s.drainStderr()
	go s.supervise(cmd, output)
	return s, nil
}

// drainStderr keeps reading so a chatty harness never blocks on a full pipe.
func (s *Session) drainStderr() {
	// Only io.Reader is visible: *os.File's WriterTo would ignore the buffer and
	// allocate a 32 KiB one per session.
	_, _ = io.CopyBuffer(s.stderrTail, struct{ io.Reader }{s.stderrRead}, make([]byte, stderrDrainChunk))
	close(s.stderrDone)
	s.releaseStderr()
}

// releaseStderr stops the drain without waiting for it.
func (s *Session) releaseStderr() {
	s.stderrRelease.Do(func() { _ = s.stderrRead.Close() })
}

// initialize negotiates the ACP protocol version with a started harness.
func (s *Session) initialize(ctx context.Context) (acp.InitializeResponse, error) {
	return s.initializeWithOptions(ctx, false)
}

func (s *Session) initializeWithOptions(ctx context.Context, enableCompaction bool) (acp.InitializeResponse, error) {
	before := s.replies.errorReplies.Load()
	req := acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber}
	if enableCompaction {
		req.ClientCapabilities.Session = &acp.ClientSessionCapabilities{
			Compaction: &acp.CompactionCapabilities{},
		}
	}
	init, err := s.conn.Initialize(ctx, req)
	if err != nil {
		s.notePeerError(err, before)
		return acp.InitializeResponse{}, rpcError(err, "ACP initialization failed")
	}
	s.mu.Lock()
	if init.AgentInfo != nil {
		s.trace.agentName, s.trace.agentVersion = init.AgentInfo.Name, init.AgentInfo.Version
	}
	s.trace.protocolMismatch = init.ProtocolVersion != acp.ProtocolVersionNumber
	s.mu.Unlock()
	if init.ProtocolVersion != acp.ProtocolVersionNumber {
		return acp.InitializeResponse{}, errors.New("incompatible ACP protocol version")
	}
	return init, nil
}

// errorReplied reports whether an error response arrived after before error
// replies were counted.
func (s *Session) errorReplied(before int64) bool {
	return s.replies.errorReplies.Load() != before
}

// notePeerError records err as the harness's own reply when an error response
// arrived after before error replies were counted. Without one, err is the
// SDK's report of a local failure such as a disconnect, an ended context or a
// result it could not decode.
func (s *Session) notePeerError(err error, before int64) {
	var rpc *acp.RequestError
	if !s.errorReplied(before) || !errors.As(err, &rpc) {
		return
	}
	peer := &PeerError{Code: rpc.Code, Message: rpc.Message}
	if len(rpc.Data) <= maxPeerErrorData {
		peer.Data = slices.Clone(rpc.Data)
	}
	s.mu.Lock()
	s.trace.peer = peer
	s.mu.Unlock()
}

// connectHarness prepares an unstarted harness command for the SDK: its own
// process group, captured stderr, and a connection over freshly claimed stdio
// pipes. The caller starts the command and closes childEnds, the child's pipe
// ends.
func (s *Session) connectHarness(cmd *exec.Cmd, input *promptPipe) (output *os.File, childEnds []*os.File, err error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = procgroup.SysProcAttr()
	}
	output, childOut, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	stderrRead, childErr, err := os.Pipe()
	if err != nil {
		_ = output.Close()
		_ = childOut.Close()
		return nil, nil, err
	}
	s.stderrRead = stderrRead
	// A file, not a writer: os/exec starts no copy goroutine that a descendant
	// holding the pipe could keep alive.
	cmd.Stdout, cmd.Stderr = childOut, childErr
	s.replies = newReplyWatcher(output, input)
	s.replies.onSessionID = func(id acp.SessionId) {
		s.mu.Lock()
		if s.id == "" {
			s.id = id
		}
		s.mu.Unlock()
	}
	s.conn = acp.NewClientSideConnection((*callbacks)(s), input, s.replies)
	// Install before Start: the SDK's default parse diagnostics include raw frames.
	s.conn.SetLogger(slog.New(slog.DiscardHandler))
	return output, []*os.File{childOut, childErr}, nil
}

func (s *Session) bind(ctx context.Context, cwd, resumeID string, mcpServers []acp.McpServer, opts OpenOptions) error {
	init, err := s.initializeWithOptions(ctx, opts.EnableCompaction)
	if err != nil {
		return err
	}
	// The resume advertisement is a session-local fact: a caller decides what it
	// means for the session's resumability. Binding never changes it.
	s.mu.Lock()
	s.resume = init.AgentCapabilities.SessionCapabilities.Resume != nil
	s.mu.Unlock()
	if opts.SystemPrompt != nil {
		spCaps := init.AgentCapabilities.SessionCapabilities.SystemPrompt
		if spCaps == nil {
			return errors.New("harness does not advertise ACP systemPrompt capability")
		}
		if opts.SystemPrompt.Mode == acp.SystemPromptModeOverride && (spCaps.Mode == nil || spCaps.Mode.Override == nil) {
			return errors.New("harness does not advertise ACP systemPrompt override capability")
		}
	}
	if resumeID != "" {
		s.setTrace(StepSessionResume, SessionNewNotSent)
		if !s.SupportsResume() {
			return errors.New("harness cannot resume ACP sessions")
		}
		before := s.replies.errorReplies.Load()
		_, err = s.conn.ResumeSession(ctx, acp.ResumeSessionRequest{
			SessionId:    acp.SessionId(resumeID),
			Cwd:          cwd,
			McpServers:   mcpServers,
			SystemPrompt: opts.SystemPrompt,
			Meta:         opts.SessionMeta,
		})
		if err != nil {
			s.notePeerError(err, before)
			return rpcError(err, "ACP resume failed")
		}
		return nil
	}
	// Pending unless the request never reached the harness, or the harness
	// answers with an error or with no session id: a request that may have
	// created a session is never reported as refused. A failed NewSession may
	// still follow such an answer, read just before the deadline, so the reply
	// watcher decides.
	s.setTrace(StepSessionNew, SessionNewPending)
	before := s.replies.errorReplies.Load()
	r, err := s.conn.NewSession(ctx, acp.NewSessionRequest{
		Cwd:           cwd,
		McpServers:    mcpServers,
		ConfigOptions: opts.InitialConfig,
		SystemPrompt:  opts.SystemPrompt,
		Meta:          opts.SessionMeta,
	})
	switch {
	case err != nil && s.input.sessionNewUndelivered.Load():
		s.setTrace(StepSessionNew, SessionNewNotSent)
	case s.replies.answeredWithoutSession():
		s.setTrace(StepSessionNew, SessionNewAnswered)
	}
	if err != nil {
		s.notePeerError(err, before)
	}
	if err != nil || r.SessionId == "" {
		return rpcError(err, "ACP new session failed")
	}
	s.mu.Lock()
	s.id = r.SessionId
	s.advertised = r.ConfigOptions
	s.mu.Unlock()
	return nil
}

func (s *Session) setTrace(step Step, sessionNew SessionNewState) {
	s.mu.Lock()
	s.trace.step, s.trace.sessionNew = step, sessionNew
	s.mu.Unlock()
}

func (s *Session) supervise(cmd *exec.Cmd, output *os.File) {
	go func() {
		select {
		case <-s.conn.Done():
		case <-s.life.Done():
			// A harness that already hung up was not killed by Evener, even
			// when both are ready.
			select {
			case <-s.conn.Done():
			default:
				s.evenerKilled.Store(true)
			}
		}
		_ = cmd.Process.Kill()
	}()
	_ = cmd.Wait() // No exec copy goroutines; descendants cannot delay the reap.
	s.exit = exitOf(cmd.ProcessState, s.evenerCanceled.Load(), s.evenerKilled.Load())
	s.reapedAt = time.Now()
	procgroup.KillGroupAfterReap(cmd.Process.Pid)
	// Drain the child's last frames without depending on escaped descendants.
	select {
	case <-s.conn.Done():
	case <-s.life.Done():
	case <-time.After(closeLimit / 2):
	}
	_ = output.Close()
	// A peer exit ends admission, but does not invalidate a received reply.
	close(s.done)
}

// exitOf describes a reaped process. An exit after the command's own
// cancellation ran is Evener's doing whatever status followed. Teardown's
// SIGKILL is Evener's doing only when the process died to it: a harness that
// had already exited on its own is reaped with its own status, however the
// race between its exit and the kill fell.
func exitOf(state *os.ProcessState, canceled, killed bool) Exit {
	if state == nil {
		return Exit{ByEvener: canceled || killed}
	}
	exit := Exit{Code: state.ExitCode(), ByEvener: canceled}
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		exit.Signal = status.Signal().String()
		exit.ByEvener = exit.ByEvener || killed && status.Signal() == syscall.SIGKILL
	}
	return exit
}
func (s *Session) Done() <-chan struct{} { return s.done }

// TransportDone reports the vendor connection's exit, which precedes Done.
func (s *Session) TransportDone() <-chan struct{} { return s.conn.Done() }

// ProcessIdentity reports the harness process group's id and its leader's
// start time. ok is false where process groups are unsupported or the start
// time could not be read; a worker that cannot claim the group cannot offer a
// reaper anything to verify, so no claim is recorded.
func (s *Session) ProcessIdentity() (pgid int, startedAt time.Time, ok bool) {
	if !procgroup.ProcessGroupsSupported || s.pgid <= 0 || s.started.IsZero() {
		return 0, time.Time{}, false
	}
	return s.pgid, s.started, true
}

// Close ends the harness and stops reading its stderr. A harness that ended on
// its own keeps its last output: Close waits at most stderrWait for the drain
// first, as Ended does. A harness Close itself ends is released at once.
func (s *Session) Close() error {
	err := s.closeProcess()
	if err == nil && !s.exit.ByEvener {
		s.awaitStderrEnd()
	}
	s.releaseStderr()
	return err
}

func (s *Session) closeProcess() error {
	s.shutdown()
	select {
	case <-s.done:
		return nil
	case <-time.After(closeLimit):
		return errors.New("ACP harness has not exited")
	}
}
func (s *Session) ID() string { s.mu.Lock(); defer s.mu.Unlock(); return string(s.id) }

// ConfigOptions reports the config options and values the session actually
// has, as the harness reported them at admission.
func (s *Session) ConfigOptions() []acp.SessionConfigOption {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.advertised)
}

// SupportsResume reports whether the harness advertised sessionCapabilities.resume
// on initialize. It is the peer's capability, not this session's resumability:
// reading it never closes or spends a resume opportunity.
func (s *Session) SupportsResume() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resume
}

type PromptResult struct {
	Reason acp.StopReason
	Err    error
}

// StartPrompt admits one turn synchronously; Cancel can target it immediately.
func (s *Session) StartPrompt(ctx context.Context, text string) (<-chan PromptResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.life.Err() != nil {
		return nil, errors.New("ACP session is closing")
	}
	select {
	case <-s.done:
		return nil, errors.New("ACP harness exited")
	default:
	}
	if s.turn != nil {
		return nil, errors.New("ACP prompt already active")
	}
	id := s.id
	s.turn, s.cancelAsks = context.WithCancel(ctx)
	ready := make(chan struct{})
	s.input.pending.Store(&ready)
	completed := make(chan PromptResult, 1)
	go func() { r, err := s.prompt(ctx, id, text); completed <- PromptResult{r, err}; close(completed) }()
	return completed, nil
}

func (s *Session) prompt(ctx context.Context, id acp.SessionId, text string) (acp.StopReason, error) {
	defer func() { s.mu.Lock(); s.cancelAsks(); s.turn = nil; s.mu.Unlock() }()
	// A timed-out RPC has no confirmed stop reason. Retire the generation rather
	// than admitting another prompt to a harness that may still be executing it.
	stopTimeout := context.AfterFunc(ctx, s.shutdown)
	defer stopTimeout()
	r, err := s.conn.Prompt(ctx, acp.PromptRequest{SessionId: id, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
	if ctx.Err() != nil {
		s.shutdown()
		return "", ctx.Err()
	}
	if err == nil && s.life.Err() == nil {
		switch r.StopReason {
		case acp.StopReasonEndTurn, acp.StopReasonCancelled, acp.StopReasonMaxTokens, acp.StopReasonMaxTurnRequests, acp.StopReasonRefusal:
			return r.StopReason, nil
		}
	}
	return "", rpcError(err, "ACP prompt failed")
}

func (s *Session) Cancel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn == nil {
		return nil
	}
	if ready := s.input.pending.Load(); ready != nil {
		select {
		case <-*ready:
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return errors.New("ACP harness exited")
		}
	}
	s.cancelAsks()
	stopTimeout := context.AfterFunc(ctx, s.shutdown)
	defer stopTimeout()
	if err := s.conn.Cancel(ctx, acp.CancelNotification{SessionId: s.id}); err != nil {
		return errors.Join(ctx.Err(), errors.New("ACP cancellation failed"))
	}
	return nil
}

type callbacks Session

func (c *callbacks) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	if n.SessionId == "" || string(n.SessionId) != (*Session)(c).ID() {
		return errors.New("ACP update for unbound session")
	}
	if c.observer != nil && c.observer.Update(ctx, n) != nil {
		c.shutdown()
		return errors.New("ACP update not admitted")
	}
	return nil
}
func (c *callbacks) RequestPermission(ctx context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	denied := acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}
	c.mu.Lock()
	turn := c.turn
	bound := r.SessionId != "" && r.SessionId == c.id
	c.mu.Unlock()
	if !bound || turn == nil || turn.Err() != nil || c.observer == nil {
		return denied, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(turn, cancel)
	defer stop()
	ans, err := c.observer.Permission(ctx, r)
	if err != nil || turn.Err() != nil || ctx.Err() != nil {
		return denied, nil
	}
	if sel := ans.Outcome.Selected; sel != nil && ans.Outcome.Cancelled == nil {
		for _, offered := range r.Options {
			if offered.OptionId == sel.OptionId {
				return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(sel.OptionId)}, nil
			}
		}
	}
	return denied, nil
}
