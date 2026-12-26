package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apilog "primeradiant.com/evener/llm/apilog"
	"primeradiant.com/evener/llm/registry"
)

type fakeAdapter struct {
	name string
}

// copilotTestAuthenticator stands in for the stored Copilot session so a
// listing fetch reaches the test endpoint without credential material.
type copilotTestAuthenticator struct{}

func (copilotTestAuthenticator) Apply(context.Context, *http.Request, registry.Resolved) error {
	return nil
}

func (a *fakeAdapter) Name() string { return a.name }
func (a *fakeAdapter) Complete(ctx context.Context, req Request) (Response, error) {
	_ = ctx
	return Response{Provider: a.name, Model: req.Model, Message: Assistant("ok")}, nil
}
func (a *fakeAdapter) Stream(ctx context.Context, req Request) (Stream, error) {
	_ = ctx
	_ = req
	return nil, ErrStreamUnsupported
}

type recordReqAdapter struct {
	name    string
	lastReq Request
	mu      sync.Mutex
}

func (a *recordReqAdapter) Name() string { return a.name }
func (a *recordReqAdapter) Complete(ctx context.Context, req Request) (Response, error) {
	_ = ctx
	a.mu.Lock()
	a.lastReq = req
	a.mu.Unlock()
	return Response{Provider: a.name, Model: req.Model, Message: Assistant("ok")}, nil
}
func (a *recordReqAdapter) Stream(ctx context.Context, req Request) (Stream, error) {
	a.mu.Lock()
	a.lastReq = req
	a.mu.Unlock()

	sctx, cancel := context.WithCancel(ctx)
	_ = sctx
	s := NewChanStream(cancel)
	go func() {
		defer s.CloseSend()
		s.Send(StreamEvent{Type: StreamEventStreamStart})
		s.Send(StreamEvent{Type: StreamEventFinish, Response: &Response{Provider: a.name, Model: req.Model, Message: Assistant("ok")}})
	}()
	return s, nil
}

type planReqAdapter struct {
	name          string
	lastReq       Request
	planCalls     int
	completeCalls int
	streamCalls   int
}

func (a *planReqAdapter) Name() string { return a.name }
func (a *planReqAdapter) Complete(ctx context.Context, req Request) (Response, error) {
	_ = ctx
	_ = req
	a.completeCalls++
	return Response{Provider: a.name, Model: req.Model, Message: Assistant("ok")}, nil
}
func (a *planReqAdapter) Stream(ctx context.Context, req Request) (Stream, error) {
	_ = ctx
	_ = req
	a.streamCalls++
	return nil, ErrStreamUnsupported
}
func (a *planReqAdapter) PlanResponsesContinuation(req Request) (ResponsesContinuationPlan, error) {
	a.lastReq = req
	a.planCalls++
	return PlanResponsesContinuation(ResponsesContinuationPlanInput{
		EndpointFamily: ResponsesEndpointFamilyOpenAIPublic,
		AuthScopeIdentity: AuthScopeIdentity{
			Version:        "cont-scope-v1",
			AuthSource:     "api_key",
			CredentialHash: "cont-scope-v1:credential:abc",
		},
		Request: req,
	}), nil
}

type stepAdapter struct {
	name  string
	i     int
	steps []func() (Response, error)
}

func (a *stepAdapter) Name() string { return a.name }
func (a *stepAdapter) Complete(ctx context.Context, req Request) (Response, error) {
	_ = ctx
	_ = req
	if a.i >= len(a.steps) {
		return Response{Provider: a.name, Model: req.Model, Message: Assistant("ok")}, nil
	}
	fn := a.steps[a.i]
	a.i++
	return fn()
}
func (a *stepAdapter) Stream(ctx context.Context, req Request) (Stream, error) {
	_ = ctx
	_ = req
	return nil, ErrStreamUnsupported
}

func TestClient_DefaultProviderRouting(t *testing.T) {
	t.Parallel()
	c := NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.Complete(ctx, Request{Model: "m", Messages: []Message{User("hi")}})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.Provider != "openai" {
		t.Fatalf("provider: %q", resp.Provider)
	}
}

func TestClient_DefaultAdapterTimeout_AppliedWhenNil(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &recordReqAdapter{name: "openai"}
	c.Register(a)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.Complete(ctx, Request{Model: "m", Messages: []Message{User("hi")}}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	a.mu.Lock()
	got := a.lastReq.AdapterTimeout
	a.mu.Unlock()

	if got == nil {
		t.Fatal("expected AdapterTimeout to be set by default")
	}
	want := DefaultAdapterTimeout()
	if got.Connect != want.Connect || got.Request != want.Request || got.StreamRead != want.StreamRead {
		t.Fatalf("AdapterTimeout: got=%+v want=%+v", *got, want)
	}
}

func TestClient_DefaultAdapterTimeout_DoesNotOverrideExplicit(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &recordReqAdapter{name: "openai"}
	c.Register(a)

	explicit := &AdapterTimeout{Connect: 123 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.Complete(ctx, Request{Model: "m", Messages: []Message{User("hi")}, AdapterTimeout: explicit}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	a.mu.Lock()
	got := a.lastReq.AdapterTimeout
	a.mu.Unlock()

	if got != explicit {
		t.Fatalf("expected explicit AdapterTimeout pointer to be preserved")
	}
}

// TestClient_GoogleProviderRoutes verifies that the "google" provider key routes
// to the registered "google" adapter directly. After PRI-1880, the Gemini profile
// id is "google" so req.Provider=="google" hits c.overrides["google"] without any
// rewrite. The old gemini→google alias in normalizeProviderName is removed.
func TestClient_GoogleProviderRoutes(t *testing.T) {
	t.Parallel()
	c := NewClient()
	c.Register(&fakeAdapter{name: "google"})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.Complete(ctx, Request{Provider: "google", Model: "gemini-2.5-pro", Messages: []Message{User("hi")}})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.Provider != "google" {
		t.Fatalf("provider: %q", resp.Provider)
	}
}

func TestClient_UnknownProviderError(t *testing.T) {
	t.Parallel()
	c := NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.Complete(ctx, Request{Provider: "missing", Model: "m", Messages: []Message{User("hi")}})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if _, ok := errors.AsType[*ConfigurationError](err); !ok {
		t.Fatalf("expected ConfigurationError, got %T", err)
	}
}

func TestClient_NoProviderConfiguredError(t *testing.T) {
	t.Parallel()
	c := NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.Complete(ctx, Request{Model: "m", Messages: []Message{User("hi")}})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if _, ok := errors.AsType[*ConfigurationError](err); !ok {
		t.Fatalf("expected ConfigurationError, got %T", err)
	}
}

func TestClient_PlanResponsesContinuation_RoutesExplicitProvider(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &planReqAdapter{name: "openai"}
	c.Register(a)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	plan, err := c.PlanResponsesContinuation(ctx, Request{Provider: "openai", Model: "gpt-5.4"})
	if err != nil {
		t.Fatalf("PlanResponsesContinuation: %v", err)
	}
	if plan.EndpointFamily != ResponsesEndpointFamilyOpenAIPublic {
		t.Fatalf("EndpointFamily = %q", plan.EndpointFamily)
	}
	if a.planCalls != 1 || a.completeCalls != 0 || a.streamCalls != 0 {
		t.Fatalf("calls plan/complete/stream = %d/%d/%d, want 1/0/0", a.planCalls, a.completeCalls, a.streamCalls)
	}
	if a.lastReq.Provider != "openai" || a.lastReq.Model != "gpt-5.4" {
		t.Fatalf("lastReq = %+v", a.lastReq)
	}
}

func TestClient_PlanResponsesContinuation_UsesDefaultProvider(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &planReqAdapter{name: "openai"}
	c.Register(a)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.PlanResponsesContinuation(ctx, Request{Model: "gpt-5.4"}); err != nil {
		t.Fatalf("PlanResponsesContinuation: %v", err)
	}
	if a.lastReq.Provider != "openai" {
		t.Fatalf("lastReq.Provider = %q, want openai", a.lastReq.Provider)
	}
}

func TestClient_PlanResponsesContinuation_UnknownProvider(t *testing.T) {
	t.Parallel()
	c := NewClient()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.PlanResponsesContinuation(ctx, Request{Provider: "missing", Model: "m"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if _, ok := errors.AsType[*ConfigurationError](err); !ok {
		t.Fatalf("expected ConfigurationError, got %T", err)
	}
}

func TestClient_PlanResponsesContinuation_UnsupportedProvider(t *testing.T) {
	t.Parallel()
	c := NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.PlanResponsesContinuation(ctx, Request{Provider: "openai", Model: "m"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if _, ok := errors.AsType[*ConfigurationError](err); !ok {
		t.Fatalf("expected ConfigurationError, got %T", err)
	}
}

func TestClient_Complete_DoesNotRetryAutomatically(t *testing.T) {
	t.Parallel()
	c := NewClient()
	err429 := ErrorFromHTTPStatus("openai", 429, "rate limited", nil, nil)
	a := &stepAdapter{
		name: "openai",
		steps: []func() (Response, error){
			func() (Response, error) { return Response{}, err429 },
			func() (Response, error) {
				return Response{Provider: "openai", Model: "m", Message: Assistant("ok")}, nil
			},
		},
	}
	c.Register(a)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.Complete(ctx, Request{Provider: "openai", Model: "m", Messages: []Message{User("hi")}})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if a.i != 1 {
		t.Fatalf("adapter calls: got %d want 1", a.i)
	}
}

func TestClient_MiddlewareChainOrder(t *testing.T) {
	t.Parallel()
	c := NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	var order []string
	c.Use(
		MiddlewareFunc{
			Complete: func(ctx context.Context, req Request, next CompleteFunc) (Response, error) {
				order = append(order, "mw1:req")
				resp, err := next(ctx, req)
				order = append(order, "mw1:resp")
				return resp, err
			},
		},
		MiddlewareFunc{
			Complete: func(ctx context.Context, req Request, next CompleteFunc) (Response, error) {
				order = append(order, "mw2:req")
				resp, err := next(ctx, req)
				order = append(order, "mw2:resp")
				return resp, err
			},
		},
	)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.Complete(ctx, Request{Provider: "openai", Model: "m", Messages: []Message{User("hi")}}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// Registration order on request; reverse order on response.
	want := []string{"mw1:req", "mw2:req", "mw2:resp", "mw1:resp"}
	if len(order) != len(want) {
		t.Fatalf("order: got %v want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order[%d]: got %q want %q (full=%v)", i, order[i], want[i], order)
		}
	}
}

type streamAdapter struct {
	name  string
	calls int
	fail  bool
}

func (a *streamAdapter) Name() string { return a.name }
func (a *streamAdapter) Complete(ctx context.Context, req Request) (Response, error) {
	_ = ctx
	return Response{Provider: a.name, Model: req.Model, Message: Assistant("ok")}, nil
}
func (a *streamAdapter) Stream(ctx context.Context, req Request) (Stream, error) {
	_ = req
	a.calls++
	if a.fail {
		return nil, ErrorFromHTTPStatus(a.name, 429, "rate limited", nil, nil)
	}
	sctx, cancel := context.WithCancel(ctx)
	_ = sctx
	s := NewChanStream(cancel)
	go func() {
		defer s.CloseSend()
		s.Send(StreamEvent{Type: StreamEventStreamStart})
		s.Send(StreamEvent{Type: StreamEventTextStart, TextID: "t1"})
		s.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "t1", Delta: "Hello"})
		s.Send(StreamEvent{Type: StreamEventTextEnd, TextID: "t1"})
		r := Response{Provider: a.name, Model: "m", Message: Assistant("Hello"), Finish: FinishReason{Reason: "stop"}}
		rp := r
		s.Send(StreamEvent{Type: StreamEventFinish, FinishReason: &r.Finish, Usage: &r.Usage, Response: &rp})
	}()
	return s, nil
}

type wrappedStream struct {
	inner  Stream
	events chan StreamEvent
	done   chan struct{}
	once   sync.Once
}

func wrapStream(inner Stream, onEvent func(StreamEvent)) *wrappedStream {
	w := &wrappedStream{
		inner:  inner,
		events: make(chan StreamEvent, 32),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(w.done)
		defer close(w.events)
		for ev := range inner.Events() {
			if onEvent != nil {
				onEvent(ev)
			}
			w.events <- ev
		}
	}()
	return w
}

func (s *wrappedStream) Events() <-chan StreamEvent { return s.events }
func (s *wrappedStream) Close() error {
	var err error
	s.once.Do(func() { err = s.inner.Close() })
	<-s.done
	return err
}

// nonClosingStream is an adversarial Stream whose Close() deliberately does NOT
// close its events channel. A correct wrapper must own its own shutdown rather
// than relying on the inner stream's Close() to unblock its pump.
type nonClosingStream struct{ events chan StreamEvent }

func (s *nonClosingStream) Events() <-chan StreamEvent { return s.events }
func (s *nonClosingStream) Close() error               { return nil }

// TestProviderStampStream_CloseWithoutDraining verifies that Close() on the
// provider-stamping wrapper returns promptly and that Events() closes, even when
// the consumer never drains and the inner stream never closes its events
// channel. providerStampStream wraps every provider's stream, so a consumer that
// aborts mid-stream (Close without draining) must not leak the pump goroutine.
// (Ported from the ollama rewriteStream regression after F7 folded that wrapper
// away; the robustness now lives in the canonical wrapper.)
func TestProviderStampStream_CloseWithoutDraining(t *testing.T) {
	t.Parallel()
	inner := &nonClosingStream{events: make(chan StreamEvent)}
	ps := newProviderStampStream(inner, "ollama")

	// out is buffered at 128. Sending 129 events to the unbuffered inner channel
	// fills the buffer and parks the pump on the 129th forward-to-out; when the
	// 129th send returns, the pump is deterministically blocked mid-forward.
	for range 129 {
		inner.events <- StreamEvent{Type: StreamEventTextDelta, Delta: "x"}
	}

	closed := make(chan error, 1)
	go func() { closed <- ps.Close() }()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() hung — pump did not respond to the shutdown signal")
	}

	drained := make(chan struct{})
	go func() {
		for range ps.Events() {
		}
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("Events() did not close after Close() — pump goroutine leaked")
	}
}

// TestClient_Stream_RefusesANilStreamFromAnAdapter verifies that an adapter
// returning a nil stream with no error cannot reach the stamping wrapper.
// pump reads the inner stream's channel on every iteration, so a nil inner
// dereferences it and kills the process; an adapter is a plugin, and a plugin
// that reports success with nothing to read is a broken contract, not a
// stream. The caller gets an error it can act on instead of a crash.
func TestClient_Stream_RefusesANilStreamFromAnAdapter(t *testing.T) {
	t.Parallel()
	c := NewClient()
	c.Register(&nilStreamAdapter{name: "openai"})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := c.Stream(ctx, Request{Provider: "openai", Model: "m", Messages: []Message{User("hi")}})
	if err == nil {
		t.Fatalf("Stream returned a nil stream with no error: st=%v", st)
	}
	if st != nil {
		t.Fatalf("Stream returned a stream alongside its error: %v", st)
	}
}

// nilStreamAdapter reports success with no stream, the shape a benchmark-only
// adapter has.
type nilStreamAdapter struct{ name string }

func (a *nilStreamAdapter) Name() string { return a.name }

func (a *nilStreamAdapter) Complete(context.Context, Request) (Response, error) {
	return Response{Provider: a.name, Message: Assistant("done")}, nil
}

func (a *nilStreamAdapter) Stream(context.Context, Request) (Stream, error) { return nil, nil }

// TestClient_Stream_LogsARefusedNilStreamAsAFailure verifies that the durable
// API log records the refusal, not a successful call that produced nothing.
// The refusal has to happen inside the adapter handler: middleware wraps that
// handler, and APILogger settles the call as soon as the handler returns, so a
// guard above the middleware would leave a success in the log for a call that
// never produced a stream.
func TestClient_Stream_LogsARefusedNilStreamAsAFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logger, err := NewSessionAPILogger(dir)
	if err != nil {
		t.Fatalf("NewSessionAPILogger: %v", err)
	}
	if err := logger.ReserveSession("s1"); err != nil {
		t.Fatalf("ReserveSession: %v", err)
	}
	t.Cleanup(func() {
		_ = logger.ReleaseSession("s1")
		_ = logger.Close()
	})

	c := NewClient()
	c.Register(&nilStreamAdapter{name: "openai"})
	c.Use(logger)

	ctx := WithAPILogContext(context.Background(), "s1")
	if _, err := c.Stream(ctx, Request{Provider: "openai", Model: "m", Messages: []Message{User("hi")}}); err == nil {
		t.Fatal("Stream accepted a nil stream from an adapter")
	}

	body, err := os.ReadFile(filepath.Join(dir, "sessions", "s1.api.jsonl"))
	if err != nil {
		t.Fatalf("read api log: %v", err)
	}
	var outcome string
	for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
		if line == "" {
			continue
		}
		var rec struct {
			Kind    string `json:"kind"`
			Outcome string `json:"outcome"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode api log line: %v", err)
		}
		if rec.Kind == "attempt_group_settlement" {
			outcome = rec.Outcome
		}
	}
	if outcome == "" {
		t.Fatalf("no settlement record written to the API log:\n%s", body)
	}
	if outcome == string(apilog.AttemptSuccess) {
		t.Fatalf("API log recorded a refused nil stream as %q:\n%s", outcome, body)
	}
}

func TestClient_Stream_DoesNotRetryAutomatically(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &streamAdapter{name: "openai", fail: true}
	c.Register(a)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.Stream(ctx, Request{Provider: "openai", Model: "m", Messages: []Message{User("hi")}})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if a.calls != 1 {
		t.Fatalf("adapter calls: got %d want 1", a.calls)
	}
}

// --- 9a: Optional adapter interfaces ---

type closableFakeAdapter struct {
	fakeAdapter
	closed bool
}

func (a *closableFakeAdapter) Close() error {
	a.closed = true
	return nil
}

type initializableFakeAdapter struct {
	fakeAdapter
	initialized bool
}

func (a *initializableFakeAdapter) Initialize(ctx context.Context) error {
	a.initialized = true
	return nil
}

// blockingInitAdapter's Initialize closes started the instant it begins and
// then blocks on release, letting a test synchronize on "initialization is
// in progress" without sleeping.
type blockingInitAdapter struct {
	fakeAdapter
	started chan struct{}
	release chan struct{}
}

func (a *blockingInitAdapter) Initialize(context.Context) error {
	close(a.started)
	<-a.release
	return nil
}

func TestClient_Close_CallsClosableAdapters(t *testing.T) {
	t.Parallel()
	c := NewClient()
	closable := &closableFakeAdapter{name: "closable"}
	nonClosable := &fakeAdapter{name: "nonclosable"}
	c.Register(closable)
	c.Register(nonClosable)

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !closable.closed {
		t.Fatalf("expected closable adapter to be closed")
	}
}

func TestClient_Initialize_CallsInitializableAdapters(t *testing.T) {
	t.Parallel()
	c := NewClient()
	initable := &initializableFakeAdapter{name: "initable"}
	nonInitable := &fakeAdapter{name: "plain"}
	c.Register(initable)
	c.Register(nonInitable)

	if err := c.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if !initable.initialized {
		t.Fatalf("expected initializable adapter to be initialized")
	}
}

func TestClient_Register_CallsInitialize(t *testing.T) {
	t.Parallel()
	adapter := &initializableFakeAdapter{name: "test"}
	c := NewClient()
	c.Register(adapter)
	if !adapter.initialized {
		t.Fatal("Register should call Initialize on adapters that implement Initializer")
	}
}

func TestClient_Register_NonInitializable_NoPanic(t *testing.T) {
	t.Parallel()
	// Registering a plain adapter that does not implement Initializer should not panic.
	c := NewClient()
	c.Register(&fakeAdapter{name: "plain"})
}

// TestClient_Register_DispatchCannotReachAdapterBeforeInitializeReturns pins
// the ordering Complete's dispatch depends on: an adapter is only reachable
// by name once its Initializer has returned. A blocking Initialize proves
// this deterministically — while Register is still inside Initialize,
// neither Complete nor ProviderNames may see the adapter, whatever else is
// running concurrently; once Initialize returns, both do.
func TestClient_Register_DispatchCannotReachAdapterBeforeInitializeReturns(t *testing.T) {
	t.Parallel()
	adapter := &blockingInitAdapter{
		name:    "blockinit",
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	c := NewClient()

	registerDone := make(chan struct{})
	go func() {
		c.Register(adapter)
		close(registerDone)
	}()

	<-adapter.started // Initialize is running.

	req := Request{Provider: "blockinit", Model: "m", Messages: []Message{User("hi")}}
	if _, err := c.Complete(context.Background(), req); err == nil {
		t.Fatal("Complete reached the adapter while its Initialize was still running")
	}
	if names := c.ProviderNames(); len(names) != 0 {
		t.Fatalf("ProviderNames = %v while Initialize was still running, want none", names)
	}

	close(adapter.release) // let Initialize return
	<-registerDone

	resp, err := c.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("Complete after Initialize returned: %v", err)
	}
	if resp.Provider != "blockinit" {
		t.Fatalf("Complete resp.Provider = %q, want blockinit", resp.Provider)
	}
}

// TestClient_LookupNormalizesProviderCase verifies that provider lookup
// is case-insensitive: a CLI passing --provider OLLAMA must still hit
// the registered "ollama" adapter. Without normalization, callers that
// forward unmodified user input would silently fail.
func TestClient_LookupNormalizesProviderCase(t *testing.T) {
	t.Parallel()
	c := NewClient()
	c.Register(&fakeAdapter{name: "ollama"})

	if got := normalizeProviderName("OLLAMA"); got != "ollama" {
		t.Errorf("normalizeProviderName(\"OLLAMA\") = %q, want ollama", got)
	}
	if got := normalizeProviderName("Ollama"); got != "ollama" {
		t.Errorf("normalizeProviderName(\"Ollama\") = %q, want ollama", got)
	}
	if got := normalizeProviderName("  OLLAMA  "); got != "ollama" {
		t.Errorf("normalizeProviderName whitespace-trimmed lowercase = %q", got)
	}
	if got := normalizeProviderName("Gemini"); got != "gemini" {
		t.Errorf("normalizeProviderName(\"Gemini\") = %q, want gemini (lowercase only, no rewrite)", got)
	}

	// End-to-end: a non-streaming Complete with mixed-case provider must
	// route to the registered lowercase adapter.
	resp, err := c.Complete(context.Background(), Request{
		Provider: "OLLAMA",
		Model:    "llama3.1:8b",
		Messages: []Message{User("hi")},
	})
	if err != nil {
		t.Fatalf("Complete with mixed-case provider: %v", err)
	}
	if resp.Provider != "ollama" {
		t.Errorf("resp.Provider = %q, want ollama", resp.Provider)
	}
}

// TestClient_HasProvider pins the case-insensitive "is this provider
// registered" check shared by every provider-name validation that needs one
// (--fast-cheap-model, --vision-model, and their session-side twin): a single
// Client method rather than three identical copies of this loop.
func TestClient_HasProvider(t *testing.T) {
	t.Parallel()
	var nilClient *Client
	if nilClient.HasProvider("openai") {
		t.Error("nil client should never have a provider")
	}

	c := NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	if !c.HasProvider("openai") {
		t.Error("expected registered provider to be found")
	}
	// Match is case-insensitive.
	if !c.HasProvider("OpenAI") {
		t.Error("provider match should be case-insensitive")
	}
	if c.HasProvider("anthropic") {
		t.Error("unregistered provider should not be found")
	}
}

// TestClient_ConcurrentRegisterAndSetDefaultProviderNoRace hammers Register
// and SetDefaultProvider against concurrent readers of the same state —
// ProviderNames, DefaultProvider, CanServe, and Complete's dispatch — to
// pin that a client stays safe to register providers on after it is already
// shared across goroutines. Run with -race: overrides is a plain map, so an
// unsynchronized Register racing a reader is a "concurrent map writes"
// fatal unconditionally, not just a finding the race detector reports.
func TestClient_ConcurrentRegisterAndSetDefaultProviderNoRace(t *testing.T) {
	t.Parallel()
	c := NewClient()

	const n = 64
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			c.Register(&fakeAdapter{name: fmt.Sprintf("prov%d", i)})
		})
	}
	for i := range n {
		wg.Go(func() {
			c.SetDefaultProvider(fmt.Sprintf("prov%d", i))
		})
	}
	for i := range n {
		wg.Go(func() {
			_ = c.ProviderNames()
			_ = c.DefaultProvider()
			_ = c.CanServe(fmt.Sprintf("prov%d", i), "model")
			_, _ = c.Complete(context.Background(), Request{
				Provider: fmt.Sprintf("prov%d", i),
				Model:    "model",
				Messages: []Message{User("hi")},
			})
		})
	}
	wg.Wait()

	if got := len(c.ProviderNames()); got != n {
		t.Fatalf("ProviderNames() len = %d, want %d (a lost registration under concurrent writes)", got, n)
	}
}

// TestNormalizeProviderName_GeminiNoRewrite verifies that after removing the
// gemini→google routing alias, normalizeProviderName("gemini") returns "gemini"
// unchanged. Routing now relies on the profile id being "google" (PRI-1880).
func TestNormalizeProviderName_GeminiNoRewrite(t *testing.T) {
	t.Parallel()
	if got := normalizeProviderName("gemini"); got != "gemini" {
		t.Errorf("normalizeProviderName(\"gemini\") = %q, want \"gemini\" (no rewrite after PRI-1880)", got)
	}
	if got := normalizeProviderName("Gemini"); got != "gemini" {
		t.Errorf("normalizeProviderName(\"Gemini\") = %q, want \"gemini\" (lowercase only, no rewrite)", got)
	}
	if got := normalizeProviderName("GEMINI"); got != "gemini" {
		t.Errorf("normalizeProviderName(\"GEMINI\") = %q, want \"gemini\"", got)
	}
}

type instanceAdapter struct {
	typeName    string // hardcoded type, e.g. "openaicompat"
	errToReturn error  // if set, Complete returns this error and Stream emits it
}

func (a *instanceAdapter) Name() string { return a.typeName }

func (a *instanceAdapter) Complete(_ context.Context, req Request) (Response, error) {
	if a.errToReturn != nil {
		return Response{}, a.errToReturn
	}
	return Response{Provider: a.typeName, Model: req.Model, Message: Assistant("ok")}, nil
}

func (a *instanceAdapter) Stream(_ context.Context, req Request) (Stream, error) {
	if a.errToReturn != nil {
		// Emit the error as a stream event (as real adapters do at runtime).
		sctx, cancel := context.WithCancel(context.Background())
		_ = sctx
		s := NewChanStream(cancel)
		go func() {
			defer s.CloseSend()
			s.Send(StreamEvent{Type: StreamEventError, Err: a.errToReturn})
		}()
		return s, nil //nolint:nilerr // error is surfaced via a stream event, as real adapters do
	}
	sctx, cancel := context.WithCancel(context.Background())
	_ = sctx
	s := NewChanStream(cancel)
	go func() {
		defer s.CloseSend()
		resp := Response{Provider: a.typeName, Model: req.Model, Message: Assistant("ok")}
		s.Send(StreamEvent{Type: StreamEventFinish, Response: &resp})
	}()
	return s, nil
}

func TestClient_Complete_StampsInstanceNameOnResponse(t *testing.T) {
	t.Parallel()
	c := NewClient()
	// Register adapter under instance name "work"; it hardcodes "openaicompat".
	adapter := &instanceAdapter{typeName: "openaicompat"}
	c.overrides["work"] = adapter
	c.pinnedDefault = "work"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := c.Complete(ctx, Request{Provider: "work", Model: "m", Messages: []Message{User("hi")}})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.Provider != "work" {
		t.Fatalf("resp.Provider = %q, want \"work\"", resp.Provider)
	}
}

func TestClient_Complete_StampsInstanceNameOnError(t *testing.T) {
	t.Parallel()
	c := NewClient()
	// Adapter hardcodes "openaicompat" in its error; instance name is "work".
	adapterErr := ErrorFromHTTPStatus("openaicompat", 429, "rate limited", nil, nil)
	adapter := &instanceAdapter{typeName: "openaicompat", errToReturn: adapterErr}
	c.overrides["work"] = adapter
	c.pinnedDefault = "work"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.Complete(ctx, Request{Provider: "work", Model: "m", Messages: []Message{User("hi")}})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var llmErr Error
	if !errors.As(err, &llmErr) {
		t.Fatalf("expected llm.Error, got %T: %v", err, err)
	}
	if llmErr.Provider() != "work" {
		t.Fatalf("error provider = %q, want \"work\"", llmErr.Provider())
	}
}

func TestClient_Complete_PreservesEmptyProviderError(t *testing.T) {
	t.Parallel()
	// Errors with empty Provider() (e.g. context.Canceled wrappers) must not
	// be stamped — RewriteErrorProvider no-ops on them.
	c := NewClient()
	// A ConfigurationError has Provider()==""; the client must leave it alone.
	adapter := &instanceAdapter{typeName: "openaicompat", errToReturn: &ConfigurationError{Message: "simulated"}}
	c.overrides["work"] = adapter
	c.pinnedDefault = "work"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.Complete(ctx, Request{Provider: "work", Model: "m", Messages: []Message{User("hi")}})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var llmErr Error
	if !errors.As(err, &llmErr) {
		t.Fatalf("expected llm.Error, got %T: %v", err, err)
	}
	if llmErr.Provider() != "" {
		t.Fatalf("error provider = %q, want \"\" (empty provider must not be stamped)", llmErr.Provider())
	}
}

func TestClient_Stream_StampsInstanceNameOnFinishResponse(t *testing.T) {
	t.Parallel()
	c := NewClient()
	adapter := &instanceAdapter{typeName: "openaicompat"}
	c.overrides["work"] = adapter
	c.pinnedDefault = "work"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := c.Stream(ctx, Request{Provider: "work", Model: "m", Messages: []Message{User("hi")}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer st.Close() //nolint:errcheck

	var finishResp *Response
	for ev := range st.Events() {
		if ev.Type == StreamEventFinish && ev.Response != nil {
			finishResp = ev.Response
		}
	}
	if finishResp == nil {
		t.Fatal("no StreamEventFinish with Response received")
	}
	if finishResp.Provider != "work" {
		t.Fatalf("finish response provider = %q, want \"work\"", finishResp.Provider)
	}
}

func TestClient_Stream_StampsInstanceNameOnErrorEvent(t *testing.T) {
	t.Parallel()
	c := NewClient()
	adapterErr := ErrorFromHTTPStatus("openaicompat", 500, "server error", nil, nil)
	adapter := &instanceAdapter{typeName: "openaicompat", errToReturn: adapterErr}
	c.overrides["work"] = adapter
	c.pinnedDefault = "work"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := c.Stream(ctx, Request{Provider: "work", Model: "m", Messages: []Message{User("hi")}})
	if err != nil {
		t.Fatalf("Stream open: %v", err)
	}
	defer st.Close() //nolint:errcheck

	var gotErr error
	for ev := range st.Events() {
		if ev.Type == StreamEventError {
			gotErr = ev.Err
		}
	}
	if gotErr == nil {
		t.Fatal("expected StreamEventError, got none")
	}
	var llmErr Error
	if !errors.As(gotErr, &llmErr) {
		t.Fatalf("expected llm.Error, got %T: %v", gotErr, gotErr)
	}
	if llmErr.Provider() != "work" {
		t.Fatalf("stream error provider = %q, want \"work\"", llmErr.Provider())
	}
}

func TestClient_Stream_PreservesEmptyProviderErrorEvent(t *testing.T) {
	t.Parallel()
	c := NewClient()
	// ConfigurationError has Provider()=="" — must not be stamped.
	adapter := &instanceAdapter{typeName: "openaicompat", errToReturn: &ConfigurationError{Message: "simulated"}}
	c.overrides["work"] = adapter
	c.pinnedDefault = "work"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := c.Stream(ctx, Request{Provider: "work", Model: "m", Messages: []Message{User("hi")}})
	if err != nil {
		t.Fatalf("Stream open: %v", err)
	}
	defer st.Close() //nolint:errcheck

	var gotErr error
	for ev := range st.Events() {
		if ev.Type == StreamEventError {
			gotErr = ev.Err
		}
	}
	if gotErr == nil {
		t.Fatal("expected StreamEventError, got none")
	}
	var llmErr Error
	if !errors.As(gotErr, &llmErr) {
		t.Fatalf("expected llm.Error, got %T: %v", gotErr, gotErr)
	}
	if llmErr.Provider() != "" {
		t.Fatalf("stream error provider = %q, want \"\" (empty provider must not be stamped)", llmErr.Provider())
	}
}

func TestClient_Stream_MiddlewareChainOrder(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &streamAdapter{name: "openai"}
	c.Register(a)

	var mu sync.Mutex
	var order []string
	log := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, s)
	}

	c.Use(
		MiddlewareFunc{
			Stream: func(ctx context.Context, req Request, next StreamFunc) (Stream, error) {
				log("mw1:req")
				st, err := next(ctx, req)
				if err != nil {
					return nil, err
				}
				return wrapStream(st, func(ev StreamEvent) { log("mw1:ev:" + string(ev.Type)) }), nil
			},
		},
		MiddlewareFunc{
			Stream: func(ctx context.Context, req Request, next StreamFunc) (Stream, error) {
				log("mw2:req")
				st, err := next(ctx, req)
				if err != nil {
					return nil, err
				}
				return wrapStream(st, func(ev StreamEvent) { log("mw2:ev:" + string(ev.Type)) }), nil
			},
		},
	)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := c.Stream(ctx, Request{Provider: "openai", Model: "m", Messages: []Message{User("hi")}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer st.Close() //nolint:errcheck

	for range st.Events() {
		// drain
	}

	wantPrefix := []string{"mw1:req", "mw2:req"}
	if len(order) < len(wantPrefix) {
		t.Fatalf("order: got %v want prefix %v", order, wantPrefix)
	}
	for i := range wantPrefix {
		if order[i] != wantPrefix[i] {
			t.Fatalf("order[%d]: got %q want %q (full=%v)", i, order[i], wantPrefix[i], order)
		}
	}

	// For each event, middleware sees it in reverse order.
	// Adapter emits 5 events.
	wantEvents := []StreamEventType{
		StreamEventStreamStart,
		StreamEventTextStart,
		StreamEventTextDelta,
		StreamEventTextEnd,
		StreamEventFinish,
	}

	// Each middleware should observe the full event sequence in order.
	extract := func(prefix string) []StreamEventType {
		var out []StreamEventType
		for _, it := range order {
			if !strings.HasPrefix(it, prefix) {
				continue
			}
			out = append(out, StreamEventType(strings.TrimPrefix(it, prefix)))
		}
		return out
	}
	mw2Seen := extract("mw2:ev:")
	mw1Seen := extract("mw1:ev:")
	if len(mw2Seen) != len(wantEvents) || len(mw1Seen) != len(wantEvents) {
		t.Fatalf("event counts: mw2=%v mw1=%v want=%v (order=%v)", mw2Seen, mw1Seen, wantEvents, order)
	}
	for i := range wantEvents {
		if mw2Seen[i] != wantEvents[i] || mw1Seen[i] != wantEvents[i] {
			t.Fatalf("event order: mw2=%v mw1=%v want=%v (order=%v)", mw2Seen, mw1Seen, wantEvents, order)
		}
	}

	// Reverse-order event observation constraint: for each event type, mw2 must log it before mw1.
	indexOf := func(s string) int {
		for i := range order {
			if order[i] == s {
				return i
			}
		}
		return -1
	}
	for _, ev := range wantEvents {
		i2 := indexOf("mw2:ev:" + string(ev))
		i1 := indexOf("mw1:ev:" + string(ev))
		if i2 == -1 || i1 == -1 {
			t.Fatalf("missing event logs for %s (order=%v)", ev, order)
		}
		if i2 > i1 {
			t.Fatalf("expected mw2 to observe %s before mw1; mw2=%d mw1=%d (order=%v)", ev, i2, i1, order)
		}
	}
}

// ReleaseSessionAPILog asks every middleware that routes session API logs to
// release the session, and reports what they fail with.
func TestReleaseSessionAPILogReleasesEveryMiddleware(t *testing.T) {
	t.Parallel()
	releaseErr := errors.New("release failed")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"released", nil},
		{"release fails", releaseErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient()
			var released []string
			c.Use(&sessionReleasingMiddleware{onRelease: func(id string) error {
				released = append(released, id)
				return tc.err
			}})
			if err := c.ReleaseSessionAPILog("sess-a"); !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) {
				t.Fatalf("ReleaseSessionAPILog = %v, want %v", err, tc.err)
			}
			if len(released) != 1 || released[0] != "sess-a" {
				t.Fatalf("released = %v, want [sess-a]", released)
			}
		})
	}
}

// sessionReleasingMiddleware implements Middleware and sessionAPILogReleaser.
type sessionReleasingMiddleware struct {
	onRelease func(string) error
}

func (m *sessionReleasingMiddleware) WrapComplete(next CompleteFunc) CompleteFunc { return next }
func (m *sessionReleasingMiddleware) WrapStream(next StreamFunc) StreamFunc       { return next }
func (m *sessionReleasingMiddleware) ReleaseSession(id string) error              { return m.onRelease(id) }

// A provider operation begun without a context still gets one, owning a fresh
// attempt group bound to the client's sink middleware.
func TestBeginProviderOperationOwnsAGroupForANilContext(t *testing.T) {
	t.Parallel()
	c := NewClient()
	sink := &sinkMiddleware{sink: &recordingAPIAttemptSink{}}
	c.Use(sink)
	var input context.Context
	ctx, op := c.beginProviderOperation(input)
	if ctx == nil {
		t.Fatal("beginProviderOperation(nil) should return a non-nil context")
	}
	if op == nil {
		t.Fatal("beginProviderOperation should return a non-nil operation when a sink is present")
	}
	if !op.ownsGroup || op.group == nil || apiAttemptGroupFromContext(ctx) != op.group {
		t.Fatalf("operation = %+v, context group = %p; want one owned attached group", op, apiAttemptGroupFromContext(ctx))
	}
	state, _ := ctx.Value(apiAttemptSinkContextKey{}).(apiAttemptSinkContext)
	if state.sink != sink {
		t.Fatalf("context sink = %T %p, want middleware %p", state.sink, state.sink, sink)
	}
}

type sinkMiddleware struct {
	sink *recordingAPIAttemptSink
}

func (m *sinkMiddleware) WrapComplete(next CompleteFunc) CompleteFunc { return next }
func (m *sinkMiddleware) WrapStream(next StreamFunc) StreamFunc       { return next }
func (m *sinkMiddleware) AppendAttempt(ctx context.Context, rec apilog.APIAttemptRecord) error {
	return m.sink.AppendAttempt(ctx, rec)
}
func (m *sinkMiddleware) AppendSettlement(ctx context.Context, rec apilog.APIAttemptGroupSettlement) error {
	return m.sink.AppendSettlement(ctx, rec)
}

// A nil client has no middleware to read: the snapshot helper is what every
// entry point consults, so it must answer nil rather than dereference.
func TestNilClientMiddlewareSnapshotIsEmpty(t *testing.T) {
	t.Parallel()
	var c *Client
	if got := c.middlewareSnapshot(); got != nil {
		t.Fatalf("nil client middleware = %v, want nil", got)
	}
}

// Preparation fills a parameterless tool's Parameters with the open empty
// schema and records the original parameterless declaration separately, so an
// override adapter receives and prices the same open schema the local validator
// compiled against while strict-capable built-in adapters can still close it.
func TestClient_OverrideReceivesOpenSchemaForParameterlessTools(t *testing.T) {
	// Not parallel: Generate mutates package-level seams in other tests, and this
	// drives the full preparation path.
	c := NewClient()
	a := &recordReqAdapter{name: "openai"}
	c.Register(a)

	if _, err := Generate(context.Background(), GenerateOptions{
		Client: c,
		Model:  "m",
		Prompt: new("hi"),
		Tools:  []Tool{{Definition: ToolDefinition{Name: "current_time"}}},
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	a.mu.Lock()
	tools := a.lastReq.Tools
	a.mu.Unlock()
	if len(tools) != 1 {
		t.Fatalf("tools = %d, want 1", len(tools))
	}
	params := tools[0].Parameters
	if params == nil {
		t.Fatal("parameters = nil: an override adapter marshals the definition directly, so the key must be present")
	}
	if params["type"] != "object" {
		t.Fatalf("type = %#v, want object", params["type"])
	}
	if props, ok := params["properties"].(map[string]any); !ok || len(props) != 0 {
		t.Fatalf("properties = %#v, want an empty object", params["properties"])
	}
	if _, has := params["additionalProperties"]; has {
		t.Fatalf("additionalProperties = %#v, want it absent: this is the open schema", params["additionalProperties"])
	}

	// The stamp has to describe the list the override receives, not the list
	// before the substitution: the count that omits these bytes would admit a
	// request the budget priced as smaller than it is.
	a.mu.Lock()
	stamped := a.lastReq.ToolsJSONBytes
	a.mu.Unlock()
	if want := ToolsJSONBytes(tools); stamped != want {
		t.Fatalf("ToolsJSONBytes = %d, want %d: the stamp must price the schema the override is handed", stamped, want)
	}

	// A tool that supplies its own schema keeps it untouched.
	if _, err := Generate(context.Background(), GenerateOptions{
		Client: c,
		Model:  "m",
		Prompt: new("hi"),
		Tools: []Tool{{Definition: ToolDefinition{
			Name:       "read_file",
			Parameters: map[string]any{"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}}},
		}}},
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	a.mu.Lock()
	declared := a.lastReq.Tools[0].Parameters
	a.mu.Unlock()
	if _, has := declared["additionalProperties"]; has {
		t.Fatalf("additionalProperties = %#v, want the supplied schema unchanged", declared["additionalProperties"])
	}
}

// A direct Complete or Stream call never went through preparation, so its nil
// Parameters is what the caller wrote. An adapter that reads nil as "this tool
// declares no arguments" must still see nil: rewriting it to an open object
// would hand the adapter a schema permitting arbitrary keys in its place.
func TestClient_DirectCallKeepsNilParametersForOverrides(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		send func(*Client) error
	}{
		{"Complete", func(c *Client) error {
			_, err := c.Complete(context.Background(), Request{
				Model:    "m",
				Messages: []Message{User("hi")},
				Tools:    []ToolDefinition{{Name: "current_time"}},
			})
			return err
		}},
		{"Stream", func(c *Client) error {
			st, err := c.Stream(context.Background(), Request{
				Model:    "m",
				Messages: []Message{User("hi")},
				Tools:    []ToolDefinition{{Name: "current_time"}},
			})
			if err != nil {
				return err
			}
			for range st.Events() {
			}
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := NewClient()
			a := &recordReqAdapter{name: "openai"}
			c.Register(a)
			if err := tc.send(c); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			a.mu.Lock()
			tools := a.lastReq.Tools
			a.mu.Unlock()
			if len(tools) != 1 {
				t.Fatalf("tools = %d, want 1", len(tools))
			}
			if tools[0].Parameters != nil {
				t.Fatalf("parameters = %#v, want nil: a direct call did not go through preparation, so the caller's nil is the declaration the adapter reads", tools[0].Parameters)
			}
		})
	}
}

// TestModelsAuthoritativeAccountAnswerHasNoStaticFallback pins the account
// roster rule end to end: Copilot answered, and every row it offered was
// hidden or outside the picker. The listing stays live-but-unusable with no
// models, because the bundled catalog is not this subscription's catalog.
func TestModelsAuthoritativeAccountAnswerHasNoStaticFallback(t *testing.T) {
	t.Parallel()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
		 {"id":"picker-hidden","model_picker_enabled":false,"supported_endpoints":["/chat/completions"]},
		 {"id":"policy-off","policy":{"state":"disabled"},"supported_endpoints":["/chat/completions"]},
		 {"id":"embeddings-only","supported_endpoints":["/embeddings"]}
		]}`))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "providers.toml")
	cfg := "[providers.work]\nbase = \"github-copilot\"\nbase_url = \"" + srv.URL + "/v1\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load(
		registry.WithConfigPath(cfgPath), registry.WithStateRoot(t.TempDir()),
		registry.WithOffline(true), registry.WithoutCache(),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	c := NewClient(WithRegistry(r))
	ctx := WithScopedAuthenticator(context.Background(), registry.AuthOAuthGitHubCopilot, copilotTestAuthenticator{})
	listing, err := c.Models(ctx, "work")
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if hits != 1 {
		t.Fatalf("listing fetches = %d, want 1", hits)
	}
	if !listing.Live || listing.Usable || len(listing.Models) != 0 {
		t.Fatalf("listing = %+v, want live-but-unusable with no static rows", listing)
	}
}

func TestNilClientIsInert(t *testing.T) {
	t.Parallel()
	var c *Client
	if got := c.ProviderNames(); got != nil {
		t.Fatalf("nil client ProviderNames = %v, want nil", got)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("nil client Close = %v, want nil", err)
	}
	if err := c.Initialize(context.Background()); err != nil {
		t.Fatalf("nil client Initialize = %v, want nil", err)
	}
	c.Use(nil)
}

// failingLifecycleAdapter fails both optional lifecycle hooks, so a test can
// see whether the client returns what the adapter reported.
type failingLifecycleAdapter struct {
	fakeAdapter
	closeErr error
	initErr  error
}

func (a *failingLifecycleAdapter) Close() error                     { return a.closeErr }
func (a *failingLifecycleAdapter) Initialize(context.Context) error { return a.initErr }

func TestClient_CloseAndInitializeReturnTheAdapterError(t *testing.T) {
	t.Parallel()
	closeErr := errors.New("close failed")
	initErr := errors.New("initialize failed")
	c := NewClient()
	c.Register(&failingLifecycleAdapter{name: "failing", closeErr: closeErr, initErr: initErr})

	if err := c.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("Close = %v, want the adapter's close error", err)
	}
	if err := c.Initialize(context.Background()); !errors.Is(err, initErr) {
		t.Fatalf("Initialize = %v, want the adapter's initialize error", err)
	}
}

// A request that cannot be routed fails with a ConfigurationError on every
// entry point, whether no provider is named and none is the default, or the
// default names a provider nobody registered.
func TestClient_UnroutableRequestsFailWithConfigurationError(t *testing.T) {
	t.Parallel()
	valid := Request{Model: "m", Messages: []Message{User("x")}}
	ops := map[string]func(*Client, Request) error{
		"Complete": func(c *Client, req Request) error { _, err := c.Complete(context.Background(), req); return err },
		"Stream":   func(c *Client, req Request) error { _, err := c.Stream(context.Background(), req); return err },
		"PlanResponsesContinuation": func(c *Client, req Request) error {
			_, err := c.PlanResponsesContinuation(context.Background(), req)
			return err
		},
	}
	for opName, op := range ops {
		t.Run(opName+"/no provider", func(t *testing.T) {
			t.Parallel()
			if _, ok := errors.AsType[*ConfigurationError](op(NewClient(), valid)); !ok {
				t.Fatal("want a ConfigurationError")
			}
		})
		t.Run(opName+"/unknown default", func(t *testing.T) {
			t.Parallel()
			c := NewClient()
			c.SetDefaultProvider("missing")
			if _, ok := errors.AsType[*ConfigurationError](op(c, valid)); !ok {
				t.Fatal("want a ConfigurationError")
			}
		})
	}
	for _, opName := range []string{"Complete", "Stream"} {
		t.Run(opName+"/invalid request", func(t *testing.T) {
			t.Parallel()
			// The adapter would accept this request, so only validation stops it.
			a := &planReqAdapter{name: "openai"}
			c := NewClient()
			c.Register(a)
			if err := ops[opName](c, Request{Provider: "openai"}); err == nil {
				t.Fatal("a request with no model and no messages was accepted")
			}
			if a.completeCalls+a.streamCalls != 0 {
				t.Fatalf("the adapter received the invalid request (complete %d, stream %d)", a.completeCalls, a.streamCalls)
			}
		})
	}
}

func TestMiddlewareFuncWithNilFunctionsPassesThrough(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	streamErr := errors.New("stream base")
	completeBase := CompleteFunc(func(context.Context, Request) (Response, error) { return Response{ID: "base"}, nil })
	streamBase := StreamFunc(func(context.Context, Request) (Stream, error) { return nil, streamErr })

	if got, err := (MiddlewareFunc{}).WrapComplete(completeBase)(ctx, Request{}); err != nil || got.ID != "base" {
		t.Fatalf("WrapComplete = %+v, %v, want the base response", got, err)
	}
	if _, err := (MiddlewareFunc{}).WrapStream(streamBase)(ctx, Request{}); !errors.Is(err, streamErr) {
		t.Fatalf("WrapStream error = %v, want the base error", err)
	}
}

func TestMiddlewareChainSkipsANilMiddleware(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	streamErr := errors.New("stream base")
	completeBase := CompleteFunc(func(context.Context, Request) (Response, error) { return Response{ID: "base"}, nil })
	streamBase := StreamFunc(func(context.Context, Request) (Stream, error) { return nil, streamErr })
	var sawComplete, sawStream bool
	recording := MiddlewareFunc{
		Complete: func(ctx context.Context, req Request, next CompleteFunc) (Response, error) {
			sawComplete = true
			return next(ctx, req)
		},
		Stream: func(ctx context.Context, req Request, next StreamFunc) (Stream, error) {
			sawStream = true
			return next(ctx, req)
		},
	}

	if got, err := applyMiddlewareComplete(completeBase, []Middleware{nil, recording})(ctx, Request{}); err != nil || got.ID != "base" || !sawComplete {
		t.Fatalf("complete chain = %+v, %v (middleware ran: %v)", got, err, sawComplete)
	}
	if _, err := applyMiddlewareStream(streamBase, []Middleware{nil, recording})(ctx, Request{}); !errors.Is(err, streamErr) || !sawStream {
		t.Fatalf("stream chain error = %v (middleware ran: %v)", err, sawStream)
	}
}

// Close must end the pump while it waits on an idle inner stream whose Close
// leaves its events channel open.
func TestProviderStampStream_CloseEndsAPumpWaitingOnAnIdleStream(t *testing.T) {
	t.Parallel()
	ps := newProviderStampStream(&nonClosingStream{events: make(chan StreamEvent)}, "ollama")

	closed := make(chan struct{})
	go func() {
		_ = ps.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() hung on an idle inner stream")
	}
	select {
	case _, ok := <-ps.Events():
		if ok {
			t.Fatal("Events() delivered an event after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Events() did not close after Close()")
	}
}

// A zero-value Client is usable: its default provider can be set before any
// adapter is registered, and Register creates the override table on demand.
func TestClient_ZeroValueClientRegistersAdapters(t *testing.T) {
	t.Parallel()
	c := &Client{}
	c.SetDefaultProvider("manual")
	if got := c.DefaultProvider(); got != "manual" {
		t.Fatalf("DefaultProvider = %q, want manual", got)
	}
	if got := c.ProviderNames(); got != nil {
		t.Fatalf("ProviderNames before Register = %v, want nil", got)
	}
	c.Register(&fakeAdapter{name: "edge"})
	if !c.HasProvider("edge") {
		t.Fatal("a registered adapter is not found on a zero-value client")
	}
}

func TestClient_ProviderRouting(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		adapterName  string
		reqProvider  string
		model        string
		wantProvider string
	}{
		{"default provider", "openai", "", "m", "openai"},
		{"google provider", "google", "google", "gemini-2.5-pro", "google"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := NewClient()
			c.Register(&fakeAdapter{name: tc.adapterName})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			resp, err := c.Complete(ctx, Request{Provider: tc.reqProvider, Model: tc.model, Messages: []Message{User("hi")}})
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if resp.Provider != tc.wantProvider {
				t.Fatalf("provider: %q, want %q", resp.Provider, tc.wantProvider)
			}
		})
	}
}

func TestClient_DefaultAdapterTimeout(t *testing.T) {
	t.Parallel()
	explicit := &AdapterTimeout{Connect: 123 * time.Millisecond}
	cases := []struct {
		name    string
		timeout *AdapterTimeout
		check   func(*testing.T, *AdapterTimeout)
	}{
		{
			name:    "nil applies defaults",
			timeout: nil,
			check: func(t *testing.T, got *AdapterTimeout) {
				if got == nil {
					t.Fatal("expected AdapterTimeout to be set by default")
				}
				want := DefaultAdapterTimeout()
				if got.Connect != want.Connect || got.Request != want.Request || got.StreamRead != want.StreamRead {
					t.Fatalf("AdapterTimeout: got=%+v want=%+v", *got, want)
				}
			},
		},
		{
			name:    "explicit is preserved",
			timeout: explicit,
			check: func(t *testing.T, got *AdapterTimeout) {
				if got != explicit {
					t.Fatalf("expected explicit AdapterTimeout pointer to be preserved")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := NewClient()
			a := &recordReqAdapter{name: "openai"}
			c.Register(a)

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := c.Complete(ctx, Request{Model: "m", Messages: []Message{User("hi")}, AdapterTimeout: tc.timeout}); err != nil {
				t.Fatalf("Complete: %v", err)
			}

			a.mu.Lock()
			got := a.lastReq.AdapterTimeout
			a.mu.Unlock()
			tc.check(t, got)
		})
	}
}

func TestClient_PlanResponsesContinuation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		adapter      ProviderAdapter
		req          Request
		wantErr      bool
		checkPlan    bool
		checkCalls   bool
		wantProvider string
		wantModel    string
	}{
		{
			name:         "routes explicit provider",
			adapter:      &planReqAdapter{name: "openai"},
			req:          Request{Provider: "openai", Model: "gpt-5.4"},
			checkPlan:    true,
			checkCalls:   true,
			wantProvider: "openai",
			wantModel:    "gpt-5.4",
		},
		{
			name:         "uses default provider",
			adapter:      &planReqAdapter{name: "openai"},
			req:          Request{Model: "gpt-5.4"},
			wantProvider: "openai",
		},
		{
			name:    "unknown provider",
			req:     Request{Provider: "missing", Model: "m"},
			wantErr: true,
		},
		{
			name:    "unsupported provider",
			adapter: &fakeAdapter{name: "openai"},
			req:     Request{Provider: "openai", Model: "m"},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := NewClient()
			if tc.adapter != nil {
				c.Register(tc.adapter)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			plan, err := c.PlanResponsesContinuation(ctx, tc.req)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if _, ok := errors.AsType[*ConfigurationError](err); !ok {
					t.Fatalf("expected ConfigurationError, got %T", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("PlanResponsesContinuation: %v", err)
			}
			if tc.checkPlan && plan.EndpointFamily != ResponsesEndpointFamilyOpenAIPublic {
				t.Fatalf("EndpointFamily = %q", plan.EndpointFamily)
			}
			a := tc.adapter.(*planReqAdapter)
			if tc.checkCalls && (a.planCalls != 1 || a.completeCalls != 0 || a.streamCalls != 0) {
				t.Fatalf("calls plan/complete/stream = %d/%d/%d, want 1/0/0", a.planCalls, a.completeCalls, a.streamCalls)
			}
			if a.lastReq.Provider != tc.wantProvider || (tc.wantModel != "" && a.lastReq.Model != tc.wantModel) {
				t.Fatalf("lastReq = %+v", a.lastReq)
			}
		})
	}
}

func TestClient_DoesNotRetryAutomatically(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		run  func(*testing.T)
	}{
		{
			name: "complete",
			run: func(t *testing.T) {
				c := NewClient()
				err429 := ErrorFromHTTPStatus("openai", 429, "rate limited", nil, nil)
				a := &scriptedAdapter{
					name: "openai",
					steps: []func(Request) (Response, error){
						func(Request) (Response, error) { return Response{}, err429 },
						func(Request) (Response, error) {
							return Response{Provider: "openai", Model: "m", Message: Assistant("ok")}, nil
						},
					},
				}
				c.Register(a)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, err := c.Complete(ctx, Request{Provider: "openai", Model: "m", Messages: []Message{User("hi")}})
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if len(a.reqs) != 1 {
					t.Fatalf("adapter calls: got %d want 1", len(a.reqs))
				}
			},
		},
		{
			name: "stream",
			run: func(t *testing.T) {
				c := NewClient()
				a := &streamAdapter{name: "openai", fail: true}
				c.Register(a)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, err := c.Stream(ctx, Request{Provider: "openai", Model: "m", Messages: []Message{User("hi")}})
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if a.calls != 1 {
					t.Fatalf("adapter calls: got %d want 1", a.calls)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t)
		})
	}
}

func TestClient_StampsInstanceName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		adapterErr error
		stream     bool
		want       string
	}{
		{"complete response", nil, false, "work"},
		{"complete error", ErrorFromHTTPStatus("openaicompat", 429, "rate limited", nil, nil), false, "work"},
		{"complete preserves empty provider error", &ConfigurationError{Message: "simulated"}, false, ""},
		{"stream finish response", nil, true, "work"},
		{"stream error event", ErrorFromHTTPStatus("openaicompat", 500, "server error", nil, nil), true, "work"},
		{"stream preserves empty provider error event", &ConfigurationError{Message: "simulated"}, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := NewClient()
			adapter := &instanceAdapter{typeName: "openaicompat", errToReturn: tc.adapterErr}
			c.overrides["work"] = adapter
			c.pinnedDefault = "work"

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if !tc.stream {
				resp, err := c.Complete(ctx, Request{Provider: "work", Model: "m", Messages: []Message{User("hi")}})
				if tc.adapterErr == nil {
					if err != nil {
						t.Fatalf("Complete: %v", err)
					}
					if resp.Provider != tc.want {
						t.Fatalf("resp.Provider = %q, want %q", resp.Provider, tc.want)
					}
					return
				}
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				var llmErr Error
				if !errors.As(err, &llmErr) {
					t.Fatalf("expected llm.Error, got %T: %v", err, err)
				}
				if llmErr.Provider() != tc.want {
					t.Fatalf("error provider = %q, want %q", llmErr.Provider(), tc.want)
				}
				return
			}

			st, err := c.Stream(ctx, Request{Provider: "work", Model: "m", Messages: []Message{User("hi")}})
			if err != nil {
				t.Fatalf("Stream open: %v", err)
			}
			defer st.Close() //nolint:errcheck
			if tc.adapterErr == nil {
				var finishResp *Response
				for ev := range st.Events() {
					if ev.Type == StreamEventFinish && ev.Response != nil {
						finishResp = ev.Response
					}
				}
				if finishResp == nil {
					t.Fatal("no StreamEventFinish with Response received")
				}
				if finishResp.Provider != tc.want {
					t.Fatalf("finish response provider = %q, want %q", finishResp.Provider, tc.want)
				}
				return
			}
			var gotErr error
			for ev := range st.Events() {
				if ev.Type == StreamEventError {
					gotErr = ev.Err
				}
			}
			if gotErr == nil {
				t.Fatal("expected StreamEventError, got none")
			}
			var llmErr Error
			if !errors.As(gotErr, &llmErr) {
				t.Fatalf("expected llm.Error, got %T: %v", gotErr, gotErr)
			}
			if llmErr.Provider() != tc.want {
				t.Fatalf("stream error provider = %q, want %q", llmErr.Provider(), tc.want)
			}
		})
	}
}

func TestNormalizeProviderName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"uppercase", "OLLAMA", "ollama"},
		{"mixed case", "Ollama", "ollama"},
		{"padded uppercase", "  OLLAMA  ", "ollama"},
		{"mixed case gemini", "Gemini", "gemini"},
		{"lowercase gemini", "gemini", "gemini"},
		{"uppercase gemini", "GEMINI", "gemini"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := normalizeProviderName(tc.in); got != tc.want {
				t.Errorf("normalizeProviderName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
	t.Run("mixed-case provider routes to lowercase adapter", func(t *testing.T) {
		t.Parallel()
		c := NewClient()
		c.Register(&fakeAdapter{name: "ollama"})
		resp, err := c.Complete(context.Background(), Request{
			Provider: "OLLAMA",
			Model:    "llama3.1:8b",
			Messages: []Message{User("hi")},
		})
		if err != nil {
			t.Fatalf("Complete with mixed-case provider: %v", err)
		}
		if resp.Provider != "ollama" {
			t.Errorf("resp.Provider = %q, want ollama", resp.Provider)
		}
	})
}

func TestNilClient(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		run  func(*testing.T)
	}{
		{
			name: "provider names",
			run: func(t *testing.T) {
				var c *Client
				if got := c.ProviderNames(); got != nil {
					t.Fatalf("nil client ProviderNames = %v, want nil", got)
				}
			},
		},
		{
			name: "has provider",
			run: func(t *testing.T) {
				var c *Client
				if c.HasProvider("openai") {
					t.Error("nil client should never have a provider")
				}
			},
		},
		{
			name: "close",
			run: func(t *testing.T) {
				var c *Client
				if err := c.Close(); err != nil {
					t.Fatalf("nil client Close = %v, want nil", err)
				}
			},
		},
		{
			name: "initialize",
			run: func(t *testing.T) {
				var c *Client
				if err := c.Initialize(context.Background()); err != nil {
					t.Fatalf("nil client Initialize = %v, want nil", err)
				}
			},
		},
		{
			name: "use nil",
			run: func(t *testing.T) {
				var c *Client
				c.Use(nil)
			},
		},
		{
			name: "middleware snapshot",
			run: func(t *testing.T) {
				var c *Client
				if got := c.middlewareSnapshot(); got != nil {
					t.Fatalf("nil client middleware = %v, want nil", got)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t)
		})
	}
}

// lifecycleAdapter carries the optional lifecycle hooks so a test can control
// which adapter passes initialize, close, and error propagation.
type lifecycleAdapter struct {
	fakeAdapter
	closed      bool
	initialized bool
	closeErr    error
	initErr     error
	started     chan struct{}
	release     chan struct{}
}

func (a *lifecycleAdapter) Close() error {
	a.closed = true
	return a.closeErr
}

func (a *lifecycleAdapter) Initialize(context.Context) error {
	if a.started != nil {
		close(a.started)
		<-a.release
	}
	a.initialized = true
	return a.initErr
}

func TestClient_Lifecycle(t *testing.T) {
	t.Parallel()
	closeErr := errors.New("close failed")
	initErr := errors.New("initialize failed")
	cases := []struct {
		name string
		run  func(*testing.T)
	}{
		{
			name: "Close calls closable adapters",
			run: func(t *testing.T) {
				c := NewClient()
				closable := &lifecycleAdapter{fakeAdapter: fakeAdapter{name: "closable"}}
				c.Register(closable)
				c.Register(&fakeAdapter{name: "nonclosable"})
				if err := c.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				if !closable.closed {
					t.Fatalf("expected closable adapter to be closed")
				}
			},
		},
		{
			name: "Initialize calls initializable adapters",
			run: func(t *testing.T) {
				c := NewClient()
				initable := &lifecycleAdapter{fakeAdapter: fakeAdapter{name: "initable"}}
				c.Register(initable)
				c.Register(&fakeAdapter{name: "plain"})
				if err := c.Initialize(context.Background()); err != nil {
					t.Fatalf("Initialize: %v", err)
				}
				if !initable.initialized {
					t.Fatalf("expected initializable adapter to be initialized")
				}
			},
		},
		{
			name: "Register calls Initialize",
			run: func(t *testing.T) {
				adapter := &lifecycleAdapter{fakeAdapter: fakeAdapter{name: "test"}}
				c := NewClient()
				c.Register(adapter)
				if !adapter.initialized {
					t.Fatal("Register should call Initialize on adapters that implement Initializer")
				}
			},
		},
		{
			name: "Register non-initializable adapter does not panic",
			run: func(t *testing.T) {
				c := NewClient()
				c.Register(&fakeAdapter{name: "plain"})
			},
		},
		{
			name: "dispatch cannot reach adapter before Initialize returns",
			run: func(t *testing.T) {
				adapter := &lifecycleAdapter{
					fakeAdapter: fakeAdapter{name: "blockinit"},
					started:     make(chan struct{}),
					release:     make(chan struct{}),
				}
				c := NewClient()
				registerDone := make(chan struct{})
				go func() {
					c.Register(adapter)
					close(registerDone)
				}()

				<-adapter.started
				req := Request{Provider: "blockinit", Model: "m", Messages: []Message{User("hi")}}
				if _, err := c.Complete(context.Background(), req); err == nil {
					t.Fatal("Complete reached the adapter while its Initialize was still running")
				}
				if names := c.ProviderNames(); len(names) != 0 {
					t.Fatalf("ProviderNames = %v while Initialize was still running, want none", names)
				}

				close(adapter.release)
				<-registerDone
				resp, err := c.Complete(context.Background(), req)
				if err != nil {
					t.Fatalf("Complete after Initialize returned: %v", err)
				}
				if resp.Provider != "blockinit" {
					t.Fatalf("Complete resp.Provider = %q, want blockinit", resp.Provider)
				}
			},
		},
		{
			name: "Close and Initialize return the adapter error",
			run: func(t *testing.T) {
				c := NewClient()
				c.Register(&lifecycleAdapter{fakeAdapter: fakeAdapter{name: "failing"}, closeErr: closeErr, initErr: initErr})
				if err := c.Close(); !errors.Is(err, closeErr) {
					t.Fatalf("Close = %v, want the adapter's close error", err)
				}
				if err := c.Initialize(context.Background()); !errors.Is(err, initErr) {
					t.Fatalf("Initialize = %v, want the adapter's initialize error", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t)
		})
	}
}

func TestMiddlewareFunc(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	streamErr := errors.New("stream base")
	completeBase := CompleteFunc(func(context.Context, Request) (Response, error) { return Response{ID: "base"}, nil })
	streamBase := StreamFunc(func(context.Context, Request) (Stream, error) { return nil, streamErr })

	t.Run("nil functions pass through", func(t *testing.T) {
		t.Parallel()
		if got, err := (MiddlewareFunc{}).WrapComplete(completeBase)(ctx, Request{}); err != nil || got.ID != "base" {
			t.Fatalf("WrapComplete = %+v, %v, want the base response", got, err)
		}
		if _, err := (MiddlewareFunc{}).WrapStream(streamBase)(ctx, Request{}); !errors.Is(err, streamErr) {
			t.Fatalf("WrapStream error = %v, want the base error", err)
		}
	})
	t.Run("nil middleware skipped in chain", func(t *testing.T) {
		t.Parallel()
		var sawComplete, sawStream bool
		recording := MiddlewareFunc{
			Complete: func(ctx context.Context, req Request, next CompleteFunc) (Response, error) {
				sawComplete = true
				return next(ctx, req)
			},
			Stream: func(ctx context.Context, req Request, next StreamFunc) (Stream, error) {
				sawStream = true
				return next(ctx, req)
			},
		}
		if got, err := applyMiddlewareComplete(completeBase, []Middleware{nil, recording})(ctx, Request{}); err != nil || got.ID != "base" || !sawComplete {
			t.Fatalf("complete chain = %+v, %v (middleware ran: %v)", got, err, sawComplete)
		}
		if _, err := applyMiddlewareStream(streamBase, []Middleware{nil, recording})(ctx, Request{}); !errors.Is(err, streamErr) || !sawStream {
			t.Fatalf("stream chain error = %v (middleware ran: %v)", err, sawStream)
		}
	})
}

func TestProviderStampStream_Close(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		events int
		check  func(*testing.T, *providerStampStream)
	}{
		{
			name:   "close without draining",
			events: 129,
			check: func(t *testing.T, ps *providerStampStream) {
				drained := make(chan struct{})
				go func() {
					for range ps.Events() {
					}
					close(drained)
				}()
				select {
				case <-drained:
				case <-time.After(2 * time.Second):
					t.Fatal("Events() did not close after Close() — pump goroutine leaked")
				}
			},
		},
		{
			name:   "close ends a pump waiting on an idle stream",
			events: 0,
			check: func(t *testing.T, ps *providerStampStream) {
				select {
				case _, ok := <-ps.Events():
					if ok {
						t.Fatal("Events() delivered an event after Close")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("Events() did not close after Close()")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			inner := &nonClosingStream{events: make(chan StreamEvent)}
			ps := newProviderStampStream(inner, "ollama")
			for range tc.events {
				inner.events <- StreamEvent{Type: StreamEventTextDelta, Delta: "x"}
			}
			closed := make(chan struct{})
			go func() {
				_ = ps.Close()
				close(closed)
			}()
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("Close() hung — pump did not respond to the shutdown signal")
			}
			tc.check(t, ps)
		})
	}
}

func TestClient_ConfigurationErrors(t *testing.T) {
	t.Parallel()
	valid := Request{Model: "m", Messages: []Message{User("x")}}
	ops := []struct {
		name string
		op   func(*Client, Request) error
	}{
		{"Complete", func(c *Client, req Request) error { _, err := c.Complete(context.Background(), req); return err }},
		{"Stream", func(c *Client, req Request) error { _, err := c.Stream(context.Background(), req); return err }},
		{"PlanResponsesContinuation", func(c *Client, req Request) error {
			_, err := c.PlanResponsesContinuation(context.Background(), req)
			return err
		}},
	}
	for _, op := range ops {
		t.Run(op.name+"/no provider", func(t *testing.T) {
			t.Parallel()
			if _, ok := errors.AsType[*ConfigurationError](op.op(NewClient(), valid)); !ok {
				t.Fatal("want a ConfigurationError")
			}
		})
		t.Run(op.name+"/unknown default", func(t *testing.T) {
			t.Parallel()
			c := NewClient()
			c.SetDefaultProvider("missing")
			if _, ok := errors.AsType[*ConfigurationError](op.op(c, valid)); !ok {
				t.Fatal("want a ConfigurationError")
			}
		})
	}
	for _, op := range ops[:2] {
		t.Run(op.name+"/invalid request", func(t *testing.T) {
			t.Parallel()
			a := &planReqAdapter{name: "openai"}
			c := NewClient()
			c.Register(a)
			if err := op.op(c, Request{Provider: "openai"}); err == nil {
				t.Fatal("a request with no model and no messages was accepted")
			}
			if a.completeCalls+a.streamCalls != 0 {
				t.Fatalf("the adapter received the invalid request (complete %d, stream %d)", a.completeCalls, a.streamCalls)
			}
		})
	}
	t.Run("Complete/unknown explicit provider", func(t *testing.T) {
		t.Parallel()
		c := NewClient()
		_, err := c.Complete(context.Background(), Request{Provider: "missing", Model: "m", Messages: []Message{User("hi")}})
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if _, ok := errors.AsType[*ConfigurationError](err); !ok {
			t.Fatalf("expected ConfigurationError, got %T", err)
		}
	})
	t.Run("Complete/no provider configured", func(t *testing.T) {
		t.Parallel()
		c := NewClient()
		_, err := c.Complete(context.Background(), Request{Model: "m", Messages: []Message{User("hi")}})
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if _, ok := errors.AsType[*ConfigurationError](err); !ok {
			t.Fatalf("expected ConfigurationError, got %T", err)
		}
	})
}
