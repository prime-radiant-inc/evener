// Package acpclient owns one ACP v1 stdio connection and its harness process.
package acpclient

import (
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
	"sync"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/execsupport/procgroup"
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
	mu         sync.Mutex
	id         acp.SessionId
	advertised []acp.SessionConfigOption
	resume     bool
	turn       context.Context
	cancelAsks context.CancelFunc
	pgid       int
	started    time.Time
}

// The SDK serializes writes, but marshals each request before taking its
// write lock. Cancel must not overtake a prompt that is still being marshaled.
type promptPipe struct {
	io.Writer
	pending atomic.Pointer[chan struct{}]
}

func (w *promptPipe) Write(frame []byte) (int, error) {
	n, err := w.Writer.Write(frame)
	if ready := w.pending.Load(); ready != nil {
		var envelope struct{ Method string }
		if json.Unmarshal(frame, &envelope) == nil && envelope.Method == acp.AgentMethodSessionPrompt {
			w.pending.Store(nil)
			close(*ready)
		}
	}
	return n, err
}

const closeLimit = 2 * time.Second

// closeSessionForOpen closes a session whose binding failed. A test can make
// the close fail to prove Open still hands back the handle that owns teardown.
var closeSessionForOpen = func(s *Session) error { return s.Close() }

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

// Open takes ownership of an unstarted command. A supplied SysProcAttr must
// place it in its own process group. The context bounds negotiation only.
// initialConfig carries the config option values a new session should start
// with; the harness ignores values it does not know. A failed binding returns
// the session alongside the error only when its close could not confirm the
// harness exited, so the caller can finish that teardown.
func Open(ctx context.Context, cmd *exec.Cmd, cwd, resumeID string, mcpServers []acp.McpServer, observer Observer, initialConfig ...acp.InitialSessionConfigOption) (*Session, error) {
	if mcpServers == nil {
		mcpServers = []acp.McpServer{}
	}
	s, err := startHarness(ctx, cmd, cwd, resumeID, observer, true)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stopTimeout := context.AfterFunc(ctx, s.shutdown)
	err = s.bind(ctx, cwd, resumeID, mcpServers, initialConfig)
	if !stopTimeout() || err != nil {
		closeErr := closeSessionForOpen(s)
		ctxErr := ctx.Err()
		if resumeID == "" && closeErr == nil && ctxErr == nil && errors.Is(err, ErrAuthenticationRequired) {
			return nil, ErrStartAuthRequired
		}
		if closeErr != nil {
			// The close could not confirm exit, so the caller takes the handle
			// only to finish the teardown it owns.
			return s, errors.Join(err, ctxErr, closeErr)
		}
		return nil, errors.Join(err, ctxErr, closeErr)
	}
	return s, nil
}

// startHarness validates and starts an unstarted ACP harness process, connects
// the SDK client over freshly claimed stdio pipes, optionally captures the
// unreaped process-group identity for durable session claims, and starts the
// supervisor goroutine.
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
	s := &Session{observer: observer, done: make(chan struct{}), id: acp.SessionId(resumeID)}
	s.life, s.shutdown = context.WithCancel(context.Background())
	s.input.Writer = input
	var output, childOut *os.File
	s.conn, output, childOut, err = connectHarness(cmd, (*callbacks)(s), &s.input)
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	err = cmd.Start()
	_ = childOut.Close()
	if err != nil {
		_ = input.Close()
		_ = output.Close()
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
	go s.supervise(cmd, output)
	return s, nil
}

// initialize negotiates the ACP protocol version with a started harness.
func (s *Session) initialize(ctx context.Context) (acp.InitializeResponse, error) {
	init, err := s.conn.Initialize(ctx, acp.InitializeRequest{ProtocolVersion: acp.ProtocolVersionNumber})
	if err != nil {
		return acp.InitializeResponse{}, rpcError(err, "ACP initialization failed")
	}
	if init.ProtocolVersion != acp.ProtocolVersionNumber {
		return acp.InitializeResponse{}, errors.New("incompatible ACP protocol version")
	}
	return init, nil
}

// connectHarness prepares an unstarted harness command for the SDK: its own
// process group, discarded stderr, and a connection over freshly claimed
// stdio pipes. The caller starts the command and closes the child's pipe end.
func connectHarness(cmd *exec.Cmd, client acp.Client, input io.Writer) (conn *acp.ClientSideConnection, output, childOut *os.File, err error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = procgroup.SysProcAttr()
	}
	// nil connects stderr to the null device, including when a descendant inherits it.
	cmd.Stderr = nil
	output, childOut, err = os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	cmd.Stdout = childOut
	conn = acp.NewClientSideConnection(client, input, output)
	// Install before Start: the SDK's default parse diagnostics include raw frames.
	conn.SetLogger(slog.New(slog.DiscardHandler))
	return conn, output, childOut, nil
}

func (s *Session) bind(ctx context.Context, cwd, resumeID string, mcpServers []acp.McpServer, initialConfig []acp.InitialSessionConfigOption) error {
	init, err := s.initialize(ctx)
	if err != nil {
		return err
	}
	// The resume advertisement is a session-local fact: a caller decides what it
	// means for the session's resumability. Binding never changes it.
	s.mu.Lock()
	s.resume = init.AgentCapabilities.SessionCapabilities.Resume != nil
	s.mu.Unlock()
	if resumeID != "" {
		if !s.SupportsResume() {
			return errors.New("harness cannot resume ACP sessions")
		}
		_, err = s.conn.ResumeSession(ctx, acp.ResumeSessionRequest{SessionId: acp.SessionId(resumeID), Cwd: cwd, McpServers: mcpServers})
		if err != nil {
			return rpcError(err, "ACP resume failed")
		}
		return nil
	}
	r, err := s.conn.NewSession(ctx, acp.NewSessionRequest{Cwd: cwd, McpServers: mcpServers, ConfigOptions: initialConfig})
	if err != nil || r.SessionId == "" {
		return rpcError(err, "ACP new session failed")
	}
	s.mu.Lock()
	s.id = r.SessionId
	s.advertised = r.ConfigOptions
	s.mu.Unlock()
	return nil
}

func (s *Session) supervise(cmd *exec.Cmd, output *os.File) {
	go func() {
		select {
		case <-s.conn.Done():
		case <-s.life.Done():
		}
		_ = cmd.Process.Kill()
	}()
	_ = cmd.Wait() // No exec copy goroutines; descendants cannot delay the reap.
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
func (s *Session) Close() error {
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
	s.turn, s.cancelAsks = context.WithCancel(ctx)
	ready := make(chan struct{})
	s.input.pending.Store(&ready)
	completed := make(chan PromptResult, 1)
	go func() { r, err := s.prompt(ctx, text); completed <- PromptResult{r, err}; close(completed) }()
	return completed, nil
}

func (s *Session) prompt(ctx context.Context, text string) (acp.StopReason, error) {
	defer func() { s.mu.Lock(); s.cancelAsks(); s.turn = nil; s.mu.Unlock() }()
	// A timed-out RPC has no confirmed stop reason. Retire the generation rather
	// than admitting another prompt to a harness that may still be executing it.
	stopTimeout := context.AfterFunc(ctx, s.shutdown)
	defer stopTimeout()
	r, err := s.conn.Prompt(ctx, acp.PromptRequest{SessionId: s.id, Prompt: []acp.ContentBlock{acp.TextBlock(text)}})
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
