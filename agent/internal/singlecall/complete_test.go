package singlecall_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	apilog "primeradiant.com/evener/llm/apilog"
	"primeradiant.com/evener/llm/registry"
)

// namedOpenAIInstanceProfile is a profile on an openai-backed instance under a
// user-assigned name: side calls route on the instance name, and the cheap
// model still comes from the provider behind it.
func namedOpenAIInstanceProfile(t *testing.T, name, model string) *provider.Profile {
	t.Helper()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{name: {Base: "openai", APIKey: "test"}}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	p, err := provider.Resolve(r, name+"/"+model)
	if err != nil {
		t.Fatalf("resolve %s/%s: %v", name, model, err)
	}
	return p
}

func refusal(status int, message string) func(string, string) error {
	return func(prov, _ string) error {
		return llm.ErrorFromHTTPStatus(prov, status, message, nil, nil)
	}
}

func servesOnly(name, served string, reject func(string, string) error) *agenttest.ModelTrackingAdapter {
	a := &agenttest.ModelTrackingAdapter{Provider: name}
	a.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model != served {
			return llm.Response{}, reject(name, req.Model)
		}
		return llm.Response{Message: llm.Assistant("answered")}, nil
	}
	return a
}

func completeAux(t *testing.T, caller *singlecall.Caller, profile *provider.Profile) (llm.Response, error) {
	t.Helper()
	completion, err := caller.Complete(context.Background(), profile, singlecall.CompleteRequest{
		Provider: "ignored",
		Model:    "ignored",
		Messages: []llm.Message{llm.User("hi")},
	})
	return completion.Response, err
}

func TestCallerFallsBackAndRemembersObservedRefusals(t *testing.T) {
	tests := []struct {
		name    string
		message string
	}{
		{"codex", "The 'gpt-4.1-nano' model is not supported when using Codex with a ChatGPT account"},
		{"bedrock", "The provided model identifier is invalid."},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adapter := servesOnly("openai", "main", refusal(400, test.message))
			caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
			profile := provider.NewOpenAIProfile("main")

			for range 2 {
				resp, err := completeAux(t, caller, profile)
				if err != nil || strings.TrimSpace(resp.Text()) != "answered" {
					t.Fatalf("Complete = (%q, %v), want answered", resp.Text(), err)
				}
			}
			if got, want := adapter.Models(), []string{"gpt-4.1-nano", "main", "main"}; !slices.Equal(got, want) {
				t.Fatalf("models = %v, want %v", got, want)
			}
		})
	}
}

func TestCallerDeduplicatesConcurrentCheapRefusalProbes(t *testing.T) {
	const callers = 16
	adapter := servesOnly("openai", "main", refusal(400, "The provided model identifier is invalid."))
	var cheapCalls atomic.Int32
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model == "gpt-4.1-nano" {
			cheapCalls.Add(1)
			runtime.Gosched()
			return llm.Response{}, refusal(400, "The provided model identifier is invalid.")("openai", req.Model)
		}
		return llm.Response{Message: llm.Assistant("answered")}, nil
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("main")
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Go(func() {
			<-start
			resp, err := completeAux(t, caller, profile)
			if err != nil || strings.TrimSpace(resp.Text()) != "answered" {
				errs <- fmt.Errorf("Complete = (%q, %w), want answered", resp.Text(), err)
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := cheapCalls.Load(); got != 1 {
		t.Fatalf("cheap probe calls = %d, want 1 for %d concurrent callers; models = %v", got, callers, adapter.Models())
	}
	if got, want := len(adapter.Models()), callers+1; got != want {
		t.Fatalf("provider calls = %d, want %d (one cheap probe plus one fallback per caller)", got, want)
	}
}

// TestCallerRunsConcurrentSuccessfulCheapRequestsIndependently pins that callers
// who waited on a probe that succeeded then issue their own cheap requests at the
// same time, each getting its own answer, rather than probing one after another.
// Only a refusal is a route property worth sharing.
func TestCallerRunsConcurrentSuccessfulCheapRequestsIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const waiters = 7
		probing, answerProbe := make(chan struct{}), make(chan struct{})
		var together sync.WaitGroup
		together.Add(waiters)
		adapter := &contextTrackingAdapter{Provider: "openai"}
		adapter.Respond = func(_ context.Context, req llm.Request) (llm.Response, error) {
			prompt := req.Messages[0].Text()
			if prompt == "probe" {
				close(probing)
				<-answerProbe
			} else {
				// Every waiter's request is held until all of them are in flight.
				together.Done()
				together.Wait()
			}
			return llm.Response{Message: llm.Assistant(prompt)}, nil
		}
		caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
		profile := provider.NewOpenAIProfile("main")
		var calls sync.WaitGroup
		complete := func(prompt string) {
			calls.Go(func() {
				completion, err := caller.Complete(t.Context(), profile, singlecall.CompleteRequest{
					Messages: []llm.Message{llm.User(prompt)},
				})
				if err != nil || completion.Response.Text() != prompt {
					t.Errorf("Complete(%q) = (%q, %v), want its own answer", prompt, completion.Response.Text(), err)
				}
			})
		}
		complete("probe")
		<-probing
		for i := range waiters {
			complete(fmt.Sprintf("request-%d", i))
		}
		synctest.Wait()
		if got := adapter.Models(); len(got) != 1 {
			t.Fatalf("models while the probe is unanswered = %v, want only the probe", got)
		}
		close(answerProbe)
		calls.Wait()

		models := adapter.Models()
		if len(models) != waiters+1 {
			t.Fatalf("provider calls = %d, want one cheap call per caller (%d): %v", len(models), waiters+1, models)
		}
		for _, model := range models {
			if model != "gpt-4.1-nano" {
				t.Fatalf("provider calls = %v, want every one on the cheap model", models)
			}
		}
	})
}

func TestCallerDoesNotGeneralizeRequestErrorsIntoModelRefusals(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		message string
	}{
		{"invalid request", 400, "invalid field: response_format"},
		{"access denied", 403, "request forbidden by organization policy"},
		{"not found", 404, "requested resource not found"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			adapter := servesOnly("openai", "main", refusal(test.status, test.message))
			caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
			profile := provider.NewOpenAIProfile("main")

			for range 2 {
				if _, err := completeAux(t, caller, profile); err == nil {
					t.Fatal("Complete succeeded, want request error")
				}
			}
			if got, want := adapter.Models(), []string{"gpt-4.1-nano", "gpt-4.1-nano"}; !slices.Equal(got, want) {
				t.Fatalf("models = %v, want %v", got, want)
			}
		})
	}
}

func TestCallerCheapRefusalClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		status     int
		message    string
		wantAnswer bool
		wantModels []string
	}{
		{
			name:       "codex refusal falls back and latches",
			status:     400,
			message:    "The 'gpt-4.1-nano' model is not supported when using Codex with a ChatGPT account",
			wantAnswer: true,
			wantModels: []string{"gpt-4.1-nano", "main", "main"},
		},
		{
			name:       "bedrock refusal falls back and latches",
			status:     400,
			message:    "The provided model identifier is invalid.",
			wantAnswer: true,
			wantModels: []string{"gpt-4.1-nano", "main", "main"},
		},
		{
			name:       "invalid request is not a model refusal",
			status:     400,
			message:    "invalid field: response_format",
			wantModels: []string{"gpt-4.1-nano", "gpt-4.1-nano"},
		},
		{
			name:       "access denied is not a model refusal",
			status:     403,
			message:    "request forbidden by organization policy",
			wantModels: []string{"gpt-4.1-nano", "gpt-4.1-nano"},
		},
		{
			name:       "not found is not a model refusal",
			status:     404,
			message:    "requested resource not found",
			wantModels: []string{"gpt-4.1-nano", "gpt-4.1-nano"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := servesOnly("openai", "main", refusal(tc.status, tc.message))
			caller := newCaller(nil, adapter)
			profile := provider.NewOpenAIProfile("main")

			for attempt := range 2 {
				resp, err := completeAux(t, caller, profile)
				if tc.wantAnswer {
					if err != nil || strings.TrimSpace(resp.Text()) != "answered" {
						t.Fatalf("call %d Complete = (%q, %v), want answered", attempt+1, resp.Text(), err)
					}
				} else if err == nil {
					t.Fatalf("call %d Complete succeeded, want request error", attempt+1)
				}
			}
			if got := adapter.Models(); !slices.Equal(got, tc.wantModels) {
				t.Fatalf("models = %v, want %v", got, tc.wantModels)
			}
		})
	}
}

func newAttemptRecordingCaller(inner *agenttest.ModelTrackingAdapter) (*singlecall.Caller, *recordingSink) {
	adapter := &completeAttemptAdapter{ModelTrackingAdapter: inner}
	sink := &recordingSink{}
	client := llm.NewClient()
	client.Register(adapter)
	client.Use(sink)
	return singlecall.New(singlecall.Config{Client: client}), sink
}

// TestCallerIgnoresRefusalWordingOnARetryableError pins the permanence gate in
// refusesModel: a transient failure that happens to carry refusal wording (a 429
// whose body echoes the model-identifier complaint) is a "try again later", not
// "this provider will never serve this model". Falling back on it would abandon
// the cheap model over a blip, and latching it would make that abandonment
// permanent for the session.
func TestCallerIgnoresRefusalWordingOnARetryableError(t *testing.T) {
	adapter := servesOnly("openai", "main", refusal(429, "The provided model identifier is invalid."))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("main")

	for range 2 {
		_, err := completeAux(t, caller, profile)
		if err == nil {
			t.Fatal("Complete succeeded, want the rate-limit error")
		}
		if llm.Classify(err) != llm.ErrorClassRetryable {
			t.Fatalf("error class = %v, want retryable", llm.Classify(err))
		}
	}
	// Two cheap attempts and no session-model attempt: no fallback, no latch.
	if got, want := adapter.Models(), []string{"gpt-4.1-nano", "gpt-4.1-nano"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
}

// TestCallerDoesNotRetryWhenTheCheapModelIsTheSessionModel pins the cheap ==
// active guard: with the cheap ref pointing at the session's own model there is
// nothing to fall back to, so a refusal must surface after a single request
// rather than repeating the identical call.
func TestCallerDoesNotRetryWhenTheCheapModelIsTheSessionModel(t *testing.T) {
	adapter := servesOnly("openai", "unreachable", refusal(400, "The provided model identifier is invalid."))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("main"), "main")

	_, err := completeAux(t, caller, profile)
	if err == nil || !strings.Contains(err.Error(), "model identifier") {
		t.Fatalf("Complete error = %v, want the refusal", err)
	}
	if got, want := adapter.Models(), []string{"main"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want %v (no identical retry)", got, want)
	}
}

// TestCallerSkipsARouteTheClientCannotServe pins the proactive half of the
// pair: a cheap route the client refuses outright (spec §7.3 — an id off the
// Codex allowlist is the only reference that fails to resolve) is never
// probed, and the request runs on the session model instead.
func TestCallerSkipsARouteTheClientCannotServe(t *testing.T) {
	tracker := servesOnly("openai", "main", refusal(400, "unexpected model"))
	caller := singlecall.New(singlecall.Config{Client: clientWith(tracker)})
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("main"), "openai-codex/not-on-the-allowlist")

	if _, err := completeAux(t, caller, profile); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got, want := tracker.Models(), []string{"main"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want %v (the unservable cheap route is never probed)", got, want)
	}
}

func TestCallerReturnsBothErrorsWhenFallbackFails(t *testing.T) {
	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model == "gpt-4.1-nano" {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400,
				"The provided model identifier is invalid.", nil, nil)
		}
		return llm.Response{}, context.DeadlineExceeded
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})

	_, err := completeAux(t, caller, provider.NewOpenAIProfile("main"))
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "model identifier") {
		t.Fatalf("Complete error = %v, want refusal and deadline", err)
	}
	if got := llm.Kind(err); got != llm.KindTimeout {
		t.Fatalf("error kind = %s, want fallback kind %s", got, llm.KindTimeout)
	}
}

// TestCompleteConfiguredPrefersTheSessionModelOverAProviderDefault covers the
// entry point summarization uses: with no cheap model configured it runs the
// session's own model rather than the provider's default cheap one, and it says
// so, so a caller layering its own routes does not repeat the session model.
func TestCompleteConfiguredPrefersTheSessionModelOverAProviderDefault(t *testing.T) {
	adapter := servesOnly("openai", "main", refusal(400, "unexpected model"))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})

	completion, err := caller.Complete(context.Background(), provider.NewOpenAIProfile("main"), singlecall.CompleteRequest{
		Messages:       []llm.Message{llm.User("hi")},
		ConfiguredFast: true,
	})
	if err != nil || strings.TrimSpace(completion.Response.Text()) != "answered" {
		t.Fatalf("Complete = (%q, %v), want answered", completion.Response.Text(), err)
	}
	if !completion.RanSessionModel {
		t.Fatal("ranSessionModel = false, want true")
	}
	if got, want := adapter.Models(), []string{"main"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
}

// TestCompleteConfiguredReportsTheRoutesItRan covers the configured-cheap
// branch: the cheap model runs first and the session model is reported only
// once the caller has actually fallen back onto it.
func TestCompleteConfiguredReportsTheRoutesItRan(t *testing.T) {
	adapter := servesOnly("openai", "main", refusal(400, "The provided model identifier is invalid."))
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		switch req.Model {
		case "cheap":
			return llm.Response{Message: llm.Assistant("cheap answered")}, nil
		case "main":
			return llm.Response{Message: llm.Assistant("main answered")}, nil
		}
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "The provided model identifier is invalid.", nil, nil)
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("main"), "cheap")

	completion, err := caller.Complete(context.Background(), profile, singlecall.CompleteRequest{
		Messages:       []llm.Message{llm.User("hi")},
		ConfiguredFast: true,
	})
	if err != nil || strings.TrimSpace(completion.Response.Text()) != "cheap answered" {
		t.Fatalf("Complete = (%q, %v), want the cheap model's answer", completion.Response.Text(), err)
	}
	if completion.RanSessionModel {
		t.Fatal("ranSessionModel = true after a cheap success, want false")
	}

	refusedProfile := provider.WithCheapModel(provider.NewOpenAIProfile("main"), "refused")
	completion, err = caller.Complete(context.Background(), refusedProfile, singlecall.CompleteRequest{
		Messages:       []llm.Message{llm.User("hi")},
		ConfiguredFast: true,
	})
	if err != nil || strings.TrimSpace(completion.Response.Text()) != "main answered" {
		t.Fatalf("Complete = (%q, %v), want the session model's answer", completion.Response.Text(), err)
	}
	if !completion.RanSessionModel {
		t.Fatal("ranSessionModel = false after falling back, want true")
	}
}

func TestCallerKeepsRefusalsAcrossModelSwitchButNotProviderSwitch(t *testing.T) {
	openAI := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	openAI.Respond = func(req llm.Request) (llm.Response, error) {
		if req.Model == "gpt-4.1-nano" {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "The provided model identifier is invalid.", nil, nil)
		}
		return llm.Response{Message: llm.Assistant("answered")}, nil
	}
	bedrock := servesOnly("bedrock", "bedrock-main", refusal(400, "The provided model identifier is invalid."))
	caller := singlecall.New(singlecall.Config{Client: clientWith(openAI, bedrock)})

	if _, err := completeAux(t, caller, provider.NewOpenAIProfile("main")); err != nil {
		t.Fatalf("openai Complete: %v", err)
	}
	if _, err := completeAux(t, caller, provider.NewOpenAIProfile("main-2")); err != nil {
		t.Fatalf("switched Complete: %v", err)
	}
	if got, want := openAI.Models(), []string{"gpt-4.1-nano", "main", "main-2"}; !slices.Equal(got, want) {
		t.Fatalf("openai models = %v, want %v", got, want)
	}
	bedrockProfile := namedOpenAIInstanceProfile(t, "bedrock", "bedrock-main")
	if _, err := completeAux(t, caller, bedrockProfile); err != nil {
		t.Fatalf("bedrock Complete: %v", err)
	}
	if got, want := bedrock.Models(), []string{"gpt-4.1-nano", "bedrock-main"}; !slices.Equal(got, want) {
		t.Fatalf("bedrock models = %v, want %v", got, want)
	}
}

type contextTrackingAdapter struct {
	Provider string
	Respond  func(context.Context, llm.Request) (llm.Response, error)

	mu     sync.Mutex
	models []string
}

func (a *contextTrackingAdapter) Name() string { return a.Provider }

func (a *contextTrackingAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.models = append(a.models, req.Model)
	a.mu.Unlock()
	resp, err := a.Respond(ctx, req)
	if err != nil {
		return resp, err
	}
	resp.Provider = a.Provider
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, nil
}

func (a *contextTrackingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *contextTrackingAdapter) Models() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.models)
}

// A caller cancelled while it waits on another caller's probe returns at once,
// and the probe goes on for the caller that started it.
func TestCallerWaiterHonorsItsOwnContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releaseCheap := make(chan struct{})
		adapter := &contextTrackingAdapter{Provider: "openai"}
		adapter.Respond = func(_ context.Context, req llm.Request) (llm.Response, error) {
			if req.Model == "gpt-4.1-nano" {
				<-releaseCheap
				return llm.Response{}, refusal(400, "The provided model identifier is invalid.")("openai", req.Model)
			}
			return llm.Response{Message: llm.Assistant("answered")}, nil
		}
		caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
		profile := provider.NewOpenAIProfile("main")
		complete := func(ctx context.Context, prompt string) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := caller.Complete(ctx, profile, singlecall.CompleteRequest{
					Messages: []llm.Message{llm.User(prompt)},
				})
				done <- err
			}()
			// Both callers end up blocked: the leader in its request, the waiter
			// on the leader's probe.
			synctest.Wait()
			return done
		}
		leaderDone := complete(t.Context(), "leader")
		waiterCtx, cancelWaiter := context.WithCancel(t.Context())
		waiterDone := complete(waiterCtx, "waiter")

		cancelWaiter()
		synctest.Wait()
		select {
		case err := <-waiterDone:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("waiter error = %v, want context.Canceled", err)
			}
		default:
			t.Error("the canceled waiter is still waiting on the probe")
		}

		close(releaseCheap)
		if err := <-leaderDone; err != nil {
			t.Fatalf("leader error = %v", err)
		}
		if got, want := adapter.Models(), []string{"gpt-4.1-nano", "main"}; !slices.Equal(got, want) {
			t.Fatalf("models = %v, want one shared cheap probe and leader fallback", got)
		}
	})
}

func TestCallerRetriesAfterCanceledProbe(t *testing.T) {
	cheapStarted := make(chan struct{})
	var started sync.Once
	var cheapCalls atomic.Int32
	adapter := &contextTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(ctx context.Context, req llm.Request) (llm.Response, error) {
		if req.Model == "gpt-4.1-nano" {
			if cheapCalls.Add(1) == 1 {
				started.Do(func() { close(cheapStarted) })
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			}
			return llm.Response{}, refusal(400, "The provided model identifier is invalid.")("openai", req.Model)
		}
		return llm.Response{Message: llm.Assistant("answered")}, nil
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("main")
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := caller.Complete(leaderCtx, profile, singlecall.CompleteRequest{
			Messages: []llm.Message{llm.User("leader")},
		})
		leaderDone <- err
	}()
	<-cheapStarted
	cancelLeader()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled leader error = %v, want context.Canceled", err)
	}

	resp, err := completeAux(t, caller, profile)
	if err != nil || strings.TrimSpace(resp.Text()) != "answered" {
		t.Fatalf("retry Complete = (%q, %v), want answered", resp.Text(), err)
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano", "gpt-4.1-nano", "main"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want canceled probe removed before retry", got)
	}
}

func TestCallerKeepsRefusalFlightUntilAllFallbacksSettle(t *testing.T) {
	cheapStarted := make(chan struct{})
	releaseCheap := make(chan struct{})
	leaderFallbackStarted := make(chan struct{})
	siblingFallbackStarted := make(chan struct{})
	thirdFallbackStarted := make(chan struct{})
	releaseFallbacks := make(chan struct{})
	var cheapOnce sync.Once
	var leaderOnce sync.Once
	var siblingOnce sync.Once
	var thirdOnce sync.Once
	var cheapCalls atomic.Int32
	adapter := &contextTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(ctx context.Context, req llm.Request) (llm.Response, error) {
		if req.Model == "gpt-4.1-nano" {
			cheapCalls.Add(1)
			cheapOnce.Do(func() { close(cheapStarted) })
			select {
			case <-releaseCheap:
				return llm.Response{}, refusal(400, "The provided model identifier is invalid.")("openai", req.Model)
			case <-ctx.Done():
				return llm.Response{}, ctx.Err()
			}
		}
		switch req.Messages[0].Text() {
		case "leader":
			leaderOnce.Do(func() { close(leaderFallbackStarted) })
			<-ctx.Done()
			return llm.Response{}, ctx.Err()
		case "sibling":
			siblingOnce.Do(func() { close(siblingFallbackStarted) })
			<-releaseFallbacks
			return llm.Response{Message: llm.Assistant("sibling answered")}, nil
		case "third":
			thirdOnce.Do(func() { close(thirdFallbackStarted) })
			<-releaseFallbacks
			return llm.Response{Message: llm.Assistant("third answered")}, nil
		default:
			return llm.Response{}, fmt.Errorf("unexpected prompt %q", req.Messages[0].Text())
		}
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("main")

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := caller.Complete(leaderCtx, profile, singlecall.CompleteRequest{
			Messages: []llm.Message{llm.User("leader")},
		})
		leaderDone <- err
	}()
	<-cheapStarted
	close(releaseCheap)
	<-leaderFallbackStarted

	siblingDone := make(chan error, 1)
	go func() {
		_, err := caller.Complete(context.Background(), profile, singlecall.CompleteRequest{
			Messages: []llm.Message{llm.User("sibling")},
		})
		siblingDone <- err
	}()
	<-siblingFallbackStarted

	cancelLeader()
	if err := <-leaderDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context.Canceled", err)
	}

	thirdDone := make(chan error, 1)
	go func() {
		_, err := caller.Complete(context.Background(), profile, singlecall.CompleteRequest{
			Messages: []llm.Message{llm.User("third")},
		})
		thirdDone <- err
	}()
	<-thirdFallbackStarted
	if got := cheapCalls.Load(); got != 1 {
		t.Fatalf("cheap probe calls = %d, want one while sibling fallback remains active; models = %v", got, adapter.Models())
	}

	close(releaseFallbacks)
	if err := <-siblingDone; err != nil {
		t.Fatalf("sibling error = %v, want success", err)
	}
	if err := <-thirdDone; err != nil {
		t.Fatalf("third error = %v, want success", err)
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano", "main", "main", "main"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want one cheap probe and three fallbacks", got)
	}
}

func TestCallerRetriesAfterFallbackFailure(t *testing.T) {
	var fallbackCalls atomic.Int32
	adapter := &contextTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(_ context.Context, req llm.Request) (llm.Response, error) {
		if req.Model == "gpt-4.1-nano" {
			return llm.Response{}, refusal(400, "The provided model identifier is invalid.")("openai", req.Model)
		}
		if fallbackCalls.Add(1) == 1 {
			return llm.Response{}, errors.New("fallback unavailable")
		}
		return llm.Response{Message: llm.Assistant("answered")}, nil
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("main")
	if _, err := completeAux(t, caller, profile); err == nil || !strings.Contains(err.Error(), "fallback unavailable") {
		t.Fatalf("first Complete error = %v, want fallback failure", err)
	}
	resp, err := completeAux(t, caller, profile)
	if err != nil || strings.TrimSpace(resp.Text()) != "answered" {
		t.Fatalf("retry Complete = (%q, %v), want answered", resp.Text(), err)
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano", "main", "gpt-4.1-nano", "main"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want failed fallback not to latch", got)
	}
}

func TestCallerDoesNotShareSuccessfulResponsesAcrossRequests(t *testing.T) {
	adapter := &contextTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(_ context.Context, req llm.Request) (llm.Response, error) {
		return llm.Response{Message: llm.Assistant(req.Messages[0].Text())}, nil
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("main"), "cheap")
	first, err := caller.Complete(context.Background(), profile, singlecall.CompleteRequest{
		Messages: []llm.Message{llm.User("first")},
	})
	if err != nil {
		t.Fatalf("first Complete: %v", err)
	}
	second, err := caller.Complete(context.Background(), profile, singlecall.CompleteRequest{
		Messages: []llm.Message{llm.User("second")},
	})
	if err != nil {
		t.Fatalf("second Complete: %v", err)
	}
	if got, want := []string{first.Response.Text(), second.Response.Text()}, []string{"first", "second"}; !slices.Equal(got, want) {
		t.Fatalf("response texts = %v, want %v", got, want)
	}
	if got, want := adapter.Models(), []string{"cheap", "cheap"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want two independent successful requests", got)
	}
}

// completeAttemptSink is an APIAttemptSink that also satisfies Middleware so it
// can be registered on a client. It records attempts and settlements without
// durable storage so tests can assert group/attempt/settlement counts.
type completeAttemptSink struct {
	mu          sync.Mutex
	attempts    []apilog.APIAttemptRecord
	settlements []apilog.APIAttemptGroupSettlement
}

func (s *completeAttemptSink) AppendAttempt(_ context.Context, rec apilog.APIAttemptRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts = append(s.attempts, rec)
	return nil
}

func (s *completeAttemptSink) AppendSettlement(_ context.Context, rec apilog.APIAttemptGroupSettlement) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settlements = append(s.settlements, rec)
	return nil
}

func (s *completeAttemptSink) WrapComplete(next llm.CompleteFunc) llm.CompleteFunc {
	return func(ctx context.Context, req llm.Request) (llm.Response, error) {
		return next(ctx, req)
	}
}

func (s *completeAttemptSink) WrapStream(next llm.StreamFunc) llm.StreamFunc {
	return func(ctx context.Context, req llm.Request) (llm.Stream, error) {
		return next(ctx, req)
	}
}

func (s *completeAttemptSink) snapshot() ([]apilog.APIAttemptRecord, []apilog.APIAttemptGroupSettlement) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.attempts), slices.Clone(s.settlements)
}

// completeAttemptAdapter wraps ModelTrackingAdapter and emits a canonical API
// attempt for each Complete call so a sink can observe attempts. Real HTTP
// transports do this in the transport layer; fake adapters must do it
// explicitly.
type completeAttemptAdapter struct {
	*agenttest.ModelTrackingAdapter
}

func (a *completeAttemptAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	resp, err := a.ModelTrackingAdapter.Complete(ctx, req)
	startedAt := time.Now()
	meta := llm.APIAttemptMeta{
		ProviderInstance: a.Provider,
		RequestModel:     req.Model,
		Method:           "POST",
		Endpoint:         "https://" + a.Provider + ".invalid/v1/complete",
		RequestBody:      []byte(`{"input":"test"}`),
		StartedAt:        startedAt,
	}
	attempt := llm.BeginAPIAttempt(ctx, meta)
	result := llm.APIAttemptResult{
		StatusCode:   http.StatusOK,
		ResponseBody: []byte(`{"output":"ok"}`),
		Response:     &resp,
		Outcome:      apilog.AttemptSuccess,
		FinishedAt:   startedAt.Add(time.Millisecond),
	}
	if err != nil {
		result.StatusCode = http.StatusBadRequest
		result.Response = nil
		result.Outcome = apilog.AttemptProviderReject
		result.Err = err
	}
	attempt.Complete(result)
	return resp, err
}

// TestCallerEmitsOneAttemptGroupForCheapAndFallback asserts that a fallback
// resolution produces one shared API-attempt group: two attempts (cheap then
// fallback) with the same group ID, and exactly one settlement.
func TestCallerEmitsOneAttemptGroupForCheapAndFallback(t *testing.T) {
	inner := servesOnly("openai", "main", refusal(400, "The provided model identifier is invalid."))
	adapter := &completeAttemptAdapter{ModelTrackingAdapter: inner}
	sink := &completeAttemptSink{}
	client := llm.NewClient()
	client.Register(adapter)
	client.Use(sink)
	caller := singlecall.New(singlecall.Config{Client: client})

	resp, err := completeAux(t, caller, provider.NewOpenAIProfile("main"))
	if err != nil || strings.TrimSpace(resp.Text()) != "answered" {
		t.Fatalf("Complete = (%q, %v), want answered", resp.Text(), err)
	}

	attempts, settlements := sink.snapshot()
	if len(attempts) != 2 {
		t.Fatalf("attempt count = %d, want 2 (cheap + fallback)", len(attempts))
	}
	if len(settlements) != 1 {
		t.Fatalf("settlement count = %d, want 1", len(settlements))
	}
	groupID := attempts[0].AttemptGroupID
	for i, a := range attempts {
		if a.AttemptGroupID != groupID {
			t.Fatalf("attempt %d group = %q, want %q (one shared group)", i+1, a.AttemptGroupID, groupID)
		}
	}
	if settlements[0].AttemptGroupID != groupID {
		t.Fatalf("settlement group = %q, want %q", settlements[0].AttemptGroupID, groupID)
	}
	if settlements[0].FinalAttemptCount != 2 {
		t.Fatalf("settlement final attempt count = %d, want 2", settlements[0].FinalAttemptCount)
	}
}

// TestCompleteReusesCallerOwnedAttemptGroup pins that a caller that already
// opened a logical group (the summarizer's whole-resolution group) keeps it:
// Complete adds attempts without settling a second group.
func TestCompleteReusesCallerOwnedAttemptGroup(t *testing.T) {
	inner := servesOnly("openai", "main", refusal(400, "The provided model identifier is invalid."))
	adapter := &completeAttemptAdapter{ModelTrackingAdapter: inner}
	sink := &completeAttemptSink{}
	client := llm.NewClient()
	client.Register(adapter)
	client.Use(sink)
	caller := singlecall.New(singlecall.Config{Client: client})

	ctx, scope := llm.BeginAPIAttemptGroupScope(llm.WithAPIAttemptSink(context.Background(), sink))
	_, err := caller.Complete(ctx, provider.NewOpenAIProfile("main"), singlecall.CompleteRequest{
		Messages: []llm.Message{llm.User("hi")},
	})
	scope.SettleResult(err)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	attempts, settlements := sink.snapshot()
	if len(attempts) != 2 {
		t.Fatalf("attempt count = %d, want 2", len(attempts))
	}
	if len(settlements) != 1 {
		t.Fatalf("settlement count = %d, want only the caller's settlement", len(settlements))
	}
}

func TestCompleteRoutedUsesTheExplicitRoute(t *testing.T) {
	adapter := servesOnly("openai", "main", refusal(400, "The provided model identifier is invalid."))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("main")
	req := singlecall.CompleteRequest{
		Messages: []llm.Message{llm.User("hi")},
		Route:    "openai/gpt-4.1-nano",
	}

	completion, err := caller.Complete(context.Background(), profile, req)
	if err != nil || strings.TrimSpace(completion.Response.Text()) != "answered" {
		t.Fatalf("Complete = (%q, %v), want answered via fallback", completion.Response.Text(), err)
	}
	if !completion.RanSessionModel {
		t.Fatal("Complete did not report the refusal fallback as a session-model run")
	}
	// Refusal of the routed model is learned: the second call goes straight to
	// the session model instead of re-probing.
	if _, err := caller.Complete(context.Background(), profile, req); err != nil {
		t.Fatalf("second Complete: %v", err)
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano", "main", "main"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
}

// A media-bearing request never reaches a session model that cannot see
// media, whichever refusal path would put it there: the live refusal
// fallback, or the reroute of a latched refusal. The caller's own choice of
// the session route stays ungated — that is the "always try the session
// model" default, not a fallback.
func TestCompleteRoutedMediaRequestNeverFallsBackToABlindSessionModel(t *testing.T) {
	t.Parallel()
	adapter := servesOnly("openai", "main", refusal(400, "The provided model identifier is invalid."))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("m")
	req := singlecall.CompleteRequest{
		Route: "openai/gpt-4.1-nano",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "describe"},
			{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png"), MediaType: "image/png"}},
		}}},
	}

	completion, err := caller.Complete(context.Background(), profile, req)
	if !errors.Is(err, singlecall.ErrSessionModelCannotTakeMedia) {
		t.Fatalf("first call error = %v, want ErrSessionModelCannotTakeMedia", err)
	}
	if completion.RanSessionModel {
		t.Fatal("first call reported a session-model run that must not have happened")
	}
	// The refusal is learned, so the second call must not re-probe either.
	if _, err := caller.Complete(context.Background(), profile, req); !errors.Is(err, singlecall.ErrSessionModelCannotTakeMedia) {
		t.Fatalf("second (latched) call error = %v, want ErrSessionModelCannotTakeMedia", err)
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want exactly one routed probe and no session call", got)
	}
}

// An image-only row never receives a document through a fallback: pdf input
// is not declared on the row, so the gate blocks the fallback regardless of
// what the protocol could represent.
func TestCompleteRoutedDocumentStaysBlockedForAnImageOnlySessionModel(t *testing.T) {
	t.Parallel()
	adapter := servesOnly("openai", "main", refusal(400, "The provided model identifier is invalid."))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("gpt-5.2") // image-capable row
	req := singlecall.CompleteRequest{
		Route: "openai/gpt-4.1-nano",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "describe"},
			{Kind: llm.ContentDocument, Document: &llm.DocumentData{Data: []byte("%PDF-1.4"), MediaType: "application/pdf"}},
		}}},
	}

	if _, err := caller.Complete(context.Background(), profile, req); !errors.Is(err, singlecall.ErrSessionModelCannotTakeMedia) {
		t.Fatalf("document fallback error = %v, want ErrSessionModelCannotTakeMedia", err)
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want exactly the routed probe and no session call", got)
	}
}

// A document falls back to a session model that can actually see it: the row
// declares pdf input and the Responses builder represents a user-message
// document as input_file. The routed model refused, so the session model is
// the description's remaining chance.
func TestCompleteRoutedDocumentFallsBackToADocumentCapableSessionModel(t *testing.T) {
	t.Parallel()
	adapter := servesOnly("openai", "gpt-5.4", refusal(400, "The provided model identifier is invalid."))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("gpt-5.4") // pdf input on the Responses protocol
	req := singlecall.CompleteRequest{
		Route: "openai/gpt-4.1-nano",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "describe"},
			{Kind: llm.ContentDocument, Document: &llm.DocumentData{Data: []byte("%PDF-1.4"), MediaType: "application/pdf"}},
		}}},
	}

	completion, err := caller.Complete(context.Background(), profile, req)
	if err != nil {
		t.Fatalf("document fallback error = %v, want success", err)
	}
	if !completion.RanSessionModel {
		t.Fatal("document fallback was not reported as a session-model run")
	}
	if got := completion.Response.Text(); got != "answered" {
		t.Fatalf("document fallback response = %q, want the session model's answer", got)
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano", "gpt-5.4"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want the routed probe then the session call", got)
	}
}

// Declaring pdf input is not enough: the row's protocol must also represent a
// user-message document. Once the row's protocol represents one — the
// Anthropic builder writes a document content block — a document falls back to
// the pdf-declaring session model instead of reporting the request unservable.
func TestCompleteRoutedDocumentFallsBackToADocumentCapableAnthropicSessionModel(t *testing.T) {
	t.Parallel()
	adapter := servesOnly("anthropic", "claude-mythos-preview", refusal(400, "The provided model identifier is invalid."))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile, err := provider.Resolve(provider.EmbeddedRegistry(), "anthropic/claude-mythos-preview")
	if err != nil {
		t.Fatalf("resolve anthropic pdf row: %v", err)
	}
	req := singlecall.CompleteRequest{
		Route: "anthropic/claude-x",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "describe"},
			{Kind: llm.ContentDocument, Document: &llm.DocumentData{Data: []byte("%PDF-1.4"), MediaType: "application/pdf"}},
		}}},
	}

	completion, err := caller.Complete(context.Background(), profile, req)
	if err != nil {
		t.Fatalf("document fallback error = %v, want success", err)
	}
	if !completion.RanSessionModel {
		t.Fatal("document fallback was not reported as a session-model run")
	}
	if got := completion.Response.Text(); got != "answered" {
		t.Fatalf("document fallback response = %q, want the session model's answer", got)
	}
	if got, want := adapter.Models(), []string{"claude-x", "claude-mythos-preview"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want the routed probe then the session call", got)
	}
}

// An unservable route with a media-blind session model never reroutes the
// request there: the early gate reports the session model cannot take the
// media before any adapter is asked.
func TestCompleteRoutedUnservableRouteNeverReroutesMediaOntoABlindSessionModel(t *testing.T) {
	t.Parallel()
	adapter := servesOnly("openai", "main", refusal(400, "unexpected model"))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("m") // text-only row
	req := singlecall.CompleteRequest{
		Route: "nosuchprov/vision-missing",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "describe"},
			{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png"), MediaType: "image/png"}},
		}}},
	}

	completion, err := caller.Complete(context.Background(), profile, req)
	if !errors.Is(err, singlecall.ErrSessionModelCannotTakeMedia) {
		t.Fatalf("unservable-route media error = %v, want ErrSessionModelCannotTakeMedia", err)
	}
	if completion.RanSessionModel {
		t.Fatal("unservable-route reroute reported a session-model run")
	}
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("adapter calls = %d, want none", got)
	}
}

// The client dispatches provider names case-insensitively, so a route naming
// the session's own provider and model in different case is the session route:
// it must be reported as the session model, not probed as a separate route
// that would duplicate the caller's retry and split the refusal cache.
func TestCompleteRoutedCaseVariantOfTheSessionRouteIsTheSessionRoute(t *testing.T) {
	t.Parallel()
	adapter := servesOnly("openai", "gpt-5.2", refusal(400, "unexpected model"))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("gpt-5.2")

	completion, err := caller.Complete(context.Background(), profile, singlecall.CompleteRequest{
		Route:    "OPENAI/gpt-5.2",
		Messages: []llm.Message{llm.User("hi")},
	})
	if err != nil {
		t.Fatalf("case-variant route error = %v, want success", err)
	}
	if !completion.RanSessionModel {
		t.Fatal("case-variant session route was not reported as the session model")
	}
	if got := completion.Response.Text(); got != "answered" {
		t.Fatalf("case-variant route response = %q, want the session model's answer", got)
	}
	if got, want := adapter.Models(), []string{"gpt-5.2"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want exactly the session call", got)
	}
}

// A profile renamed through WithModel inherits its source row's input
// modalities; inherited image input is not evidence the named model sees
// media, so the refusal fallback never hands it the image.
func TestCompleteRoutedMediaNeverFallsBackToAnInheritedRowProfile(t *testing.T) {
	t.Parallel()
	adapter := servesOnly("openai", "main", refusal(400, "The provided model identifier is invalid."))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("gpt-5.2").WithModel("anthropic/claude-x")
	req := singlecall.CompleteRequest{
		Route: "openai/gpt-4.1-nano",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "describe"},
			{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png"), MediaType: "image/png"}},
		}}},
	}

	if _, err := caller.Complete(context.Background(), profile, req); !errors.Is(err, singlecall.ErrSessionModelCannotTakeMedia) {
		t.Fatalf("inherited-row media fallback error = %v, want ErrSessionModelCannotTakeMedia", err)
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want exactly the routed probe and no session call", got)
	}
}

func TestCompleteRouted(t *testing.T) {
	t.Parallel()
	imageMessages := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "describe"},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png"), MediaType: "image/png"}},
	}}}
	documentMessages := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "describe"},
		{Kind: llm.ContentDocument, Document: &llm.DocumentData{Data: []byte("%PDF-1.4"), MediaType: "application/pdf"}},
	}}}
	invalidModel := refusal(400, "The provided model identifier is invalid.")
	cases := []struct {
		name            string
		profile         func(t *testing.T) *provider.Profile
		adapterProvider string
		servedModel     string
		reject          func(string, string) error
		route           string
		messages        []llm.Message
		wantMediaErr    bool
		wantRanSession  bool
		wantModels      []string
		repeat          bool
	}{
		{
			name:            "media request never falls back to a blind session model",
			profile:         func(*testing.T) *provider.Profile { return provider.NewOpenAIProfile("m") },
			adapterProvider: "openai",
			servedModel:     "main",
			reject:          invalidModel,
			route:           "openai/gpt-4.1-nano",
			messages:        imageMessages,
			wantMediaErr:    true,
			wantModels:      []string{"gpt-4.1-nano"},
			repeat:          true,
		},
		{
			name:            "document stays blocked for an image-only session model",
			profile:         func(*testing.T) *provider.Profile { return provider.NewOpenAIProfile("gpt-5.2") },
			adapterProvider: "openai",
			servedModel:     "main",
			reject:          invalidModel,
			route:           "openai/gpt-4.1-nano",
			messages:        documentMessages,
			wantMediaErr:    true,
			wantModels:      []string{"gpt-4.1-nano"},
		},
		{
			name:            "document falls back to a document capable session model",
			profile:         func(*testing.T) *provider.Profile { return provider.NewOpenAIProfile("gpt-5.4") },
			adapterProvider: "openai",
			servedModel:     "gpt-5.4",
			reject:          invalidModel,
			route:           "openai/gpt-4.1-nano",
			messages:        documentMessages,
			wantRanSession:  true,
			wantModels:      []string{"gpt-4.1-nano", "gpt-5.4"},
		},
		{
			name: "document falls back to a document capable anthropic session model",
			profile: func(t *testing.T) *provider.Profile {
				p, err := provider.Resolve(provider.EmbeddedRegistry(), "anthropic/claude-mythos-preview")
				if err != nil {
					t.Fatalf("resolve anthropic pdf row: %v", err)
				}
				return p
			},
			adapterProvider: "anthropic",
			servedModel:     "claude-mythos-preview",
			reject:          invalidModel,
			route:           "anthropic/claude-x",
			messages:        documentMessages,
			wantRanSession:  true,
			wantModels:      []string{"claude-x", "claude-mythos-preview"},
		},
		{
			name:            "unservable route never reroutes media onto a blind session model",
			profile:         func(*testing.T) *provider.Profile { return provider.NewOpenAIProfile("m") },
			adapterProvider: "openai",
			servedModel:     "main",
			reject:          refusal(400, "unexpected model"),
			route:           "nosuchprov/vision-missing",
			messages:        imageMessages,
			wantMediaErr:    true,
			wantModels:      []string{},
		},
		{
			name:            "case variant of the session route is the session route",
			profile:         func(*testing.T) *provider.Profile { return provider.NewOpenAIProfile("gpt-5.2") },
			adapterProvider: "openai",
			servedModel:     "gpt-5.2",
			reject:          refusal(400, "unexpected model"),
			route:           "OPENAI/gpt-5.2",
			messages:        []llm.Message{llm.User("hi")},
			wantRanSession:  true,
			wantModels:      []string{"gpt-5.2"},
		},
		{
			name: "media never falls back to an inherited row profile",
			profile: func(*testing.T) *provider.Profile {
				return provider.NewOpenAIProfile("gpt-5.2").WithModel("anthropic/claude-x")
			},
			adapterProvider: "openai",
			servedModel:     "main",
			reject:          invalidModel,
			route:           "openai/gpt-4.1-nano",
			messages:        imageMessages,
			wantMediaErr:    true,
			wantModels:      []string{"gpt-4.1-nano"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := servesOnly(tc.adapterProvider, tc.servedModel, tc.reject)
			caller := newCaller(nil, adapter)
			profile := tc.profile(t)
			req := singlecall.CompleteRequest{Route: tc.route, Messages: tc.messages}

			completion, err := caller.Complete(context.Background(), profile, req)
			if tc.wantMediaErr {
				if !errors.Is(err, singlecall.ErrSessionModelCannotTakeMedia) {
					t.Fatalf("Complete error = %v, want ErrSessionModelCannotTakeMedia", err)
				}
				if completion.RanSessionModel {
					t.Fatal("Complete reported a session-model run that must not have happened")
				}
				if tc.repeat {
					if _, err := caller.Complete(context.Background(), profile, req); !errors.Is(err, singlecall.ErrSessionModelCannotTakeMedia) {
						t.Fatalf("latched call error = %v, want ErrSessionModelCannotTakeMedia", err)
					}
				}
			} else {
				if err != nil {
					t.Fatalf("Complete error = %v, want success", err)
				}
				if completion.RanSessionModel != tc.wantRanSession {
					t.Fatalf("RanSessionModel = %v, want %v", completion.RanSessionModel, tc.wantRanSession)
				}
				if got := completion.Response.Text(); got != "answered" {
					t.Fatalf("response = %q, want answered", got)
				}
			}
			if got := len(adapter.Requests()); got != len(tc.wantModels) {
				t.Fatalf("adapter calls = %d, want %d", got, len(tc.wantModels))
			}
			if got := adapter.Models(); !slices.Equal(got, tc.wantModels) {
				t.Fatalf("models = %v, want %v", got, tc.wantModels)
			}
		})
	}
}

func TestCompleteStripsCallerToolsAndRequiresNoToolsOnEveryAttempt(t *testing.T) {
	t.Parallel()
	var seen []llm.Request
	var mu sync.Mutex
	adapter := &contextTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(_ context.Context, req llm.Request) (llm.Response, error) {
		mu.Lock()
		seen = append(seen, req)
		mu.Unlock()
		if req.Model == "gpt-4.1-nano" {
			return llm.Response{}, refusal(400, "The provided model identifier is invalid.")("openai", req.Model)
		}
		return llm.Response{Message: llm.Assistant("answered")}, nil
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("main")
	req := singlecall.CompleteRequest{
		Messages:   []llm.Message{llm.User("summarize")},
		Tools:      []llm.ToolDefinition{{Name: "shell"}},
		ToolChoice: &llm.ToolChoice{Mode: "required", Name: "shell"},
		WebSearch:  true,
	}
	if _, err := caller.Complete(context.Background(), profile, req); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("saw %d requests, want 2 (cheap probe + session fallback)", len(seen))
	}
	for i, got := range seen {
		if !got.RequireNoTools || len(got.Tools) != 0 || got.ToolChoice != nil || got.WebSearch {
			t.Fatalf("request %d kept caller tools: RequireNoTools=%v Tools=%d ToolChoice=%v WebSearch=%v",
				i, got.RequireNoTools, len(got.Tools), got.ToolChoice, got.WebSearch)
		}
	}
}

func TestCompleteOmitsToolsWhenTheCallerBringsNone(t *testing.T) {
	t.Parallel()
	var seen []llm.Request
	var mu sync.Mutex
	adapter := &contextTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(_ context.Context, req llm.Request) (llm.Response, error) {
		mu.Lock()
		seen = append(seen, req)
		mu.Unlock()
		return llm.Response{Message: llm.Assistant("answered")}, nil
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})

	if _, err := caller.Complete(context.Background(), provider.NewOpenAIProfile("main"), singlecall.CompleteRequest{
		Messages: []llm.Message{llm.User("summarize")},
	}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(seen) != 1 {
		t.Fatalf("requests = %d, want 1", len(seen))
	}
	got := seen[0]
	if !got.RequireNoTools || len(got.Tools) != 0 || got.ToolChoice != nil || got.WebSearch {
		t.Fatalf("request did not enforce zero-tool boundary: RequireNoTools=%v Tools=%d ToolChoice=%v WebSearch=%v",
			got.RequireNoTools, len(got.Tools), got.ToolChoice, got.WebSearch)
	}
}

func TestCallerFallsBackToSessionOnToolsForbiddenWithoutCachingRefusal(t *testing.T) {
	t.Parallel()
	var seen []llm.Request
	var mu sync.Mutex
	adapter := &contextTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(_ context.Context, req llm.Request) (llm.Response, error) {
		mu.Lock()
		seen = append(seen, req)
		mu.Unlock()
		if req.Model == "gpt-4.1-nano" {
			return llm.Response{}, &llm.ConfigurationError{
				ProviderInstance: "google-cheap",
				Message:          `request forbids tools, but wire body carries "google_search"`,
				Cause:            llm.ErrToolsForbidden,
			}
		}
		return llm.Response{Message: llm.Assistant("session-answered")}, nil
	}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.NewOpenAIProfile("main")

	for attempt := range 2 {
		completion, err := caller.Complete(context.Background(), profile, singlecall.CompleteRequest{
			Messages: []llm.Message{llm.User("summarize")},
		})
		if err != nil {
			t.Fatalf("attempt %d Complete: %v", attempt, err)
		}
		if completion.Response.Text() != "session-answered" {
			t.Fatalf("attempt %d text = %q, want session-answered", attempt, completion.Response.Text())
		}
	}
	// ErrToolsForbidden must fall back to session without latching the route as a provider refusal.
	if got, want := adapter.Models(), []string{"gpt-4.1-nano", "main", "gpt-4.1-nano", "main"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
	for i, req := range seen {
		if !req.RequireNoTools {
			t.Fatalf("request %d (%s) RequireNoTools = false, want true", i, req.Model)
		}
	}
}

func TestCompleteSessionTierRunsTheSessionModel(t *testing.T) {
	t.Parallel()
	adapter := servesOnly("openai", "main", refusal(400, "unexpected model"))
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("main"), "cheap")

	completion, err := caller.Complete(context.Background(), profile, singlecall.CompleteRequest{
		Route:    singlecall.RouteSession,
		Messages: []llm.Message{llm.User("hi")},
	})
	if err != nil || completion.Response.Text() != "answered" {
		t.Fatalf("Complete(session) = (%q, %v), want answered", completion.Response.Text(), err)
	}
	if !completion.RanSessionModel {
		t.Fatal("session tier did not report the session model")
	}
	if got, want := adapter.Models(), []string{"main"}; !slices.Equal(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
}

func TestCompleteInvalidExplicitRoute(t *testing.T) {
	t.Parallel()
	adapter := &recordingAdapter{provider: "openai"}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	for _, route := range []string{"gpt-5.2", "openai/", "/gpt-5.2"} {
		_, err := caller.Complete(context.Background(), provider.NewOpenAIProfile("main"), singlecall.CompleteRequest{
			Route:    route,
			Messages: []llm.Message{llm.User("hi")},
		})
		if !errors.Is(err, singlecall.ErrInvalidRoute) {
			t.Fatalf("route %q error = %v, want ErrInvalidRoute", route, err)
		}
	}
	if calls := len(adapter.Requests()); calls != 0 {
		t.Fatalf("provider calls = %d, want 0", calls)
	}
}

// The aggregate keeps its existing classification, but diagnostics need the
// last route's own failure: an earlier refusal must not hide a terminal 503.
func TestResolutionErrorPreservesTerminalRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		cheap        string
		cheapStatus  int
		activeStatus int
		wantModel    string
		wantKind     llm.ErrorKind
		wantClass    llm.ErrorClass
		wantPrevious int
		wantSession  bool
		wantCalls    []string
	}{
		{"cheap rate limit", "cheap-fixture", 429, 0, "cheap-fixture", llm.KindRateLimit, llm.ErrorClassRetryable, 0, false, []string{"cheap-fixture"}},
		{"no configured cheap", "", 0, 503, "active-fixture", llm.KindServer, llm.ErrorClassRetryable, 0, true, []string{"active-fixture"}},
		{"unservable cheap", "absent/cheap-fixture", 0, 503, "active-fixture", llm.KindServer, llm.ErrorClassRetryable, 0, true, []string{"active-fixture"}},
		{"refusal then server failure", "cheap-fixture", 400, 503, "active-fixture", llm.KindServer, llm.ErrorClassRetryable, 1, true, []string{"cheap-fixture", "active-fixture"}},
		{"both refused", "cheap-fixture", 400, 400, "active-fixture", llm.KindInvalidRequest, llm.ErrorClassPermanent, 1, true, []string{"cheap-fixture", "active-fixture"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cheapErr := llm.ErrorFromHTTPStatus("openai", tc.cheapStatus, "The provided model identifier is invalid.", nil, nil)
			activeErr := llm.ErrorFromHTTPStatus("openai", tc.activeStatus, "The provided model identifier is invalid.", nil, nil)
			adapter := &agenttest.ModelTrackingAdapter{Provider: "openai", Respond: func(req llm.Request) (llm.Response, error) {
				if req.Model == "cheap-fixture" {
					return llm.Response{}, cheapErr
				}
				return llm.Response{}, activeErr
			}}
			profile := provider.WithCheapModel(provider.NewOpenAIProfile("active-fixture"), tc.cheap)
			completion, err := singlecall.New(singlecall.Config{Client: clientWith(adapter)}).Complete(
				context.Background(), profile, singlecall.CompleteRequest{
					Messages:       []llm.Message{llm.User("route-fixture")},
					ConfiguredFast: true,
				})
			ranSession := completion.RanSessionModel
			if ranSession != tc.wantSession || !slices.Equal(adapter.Models(), tc.wantCalls) {
				t.Fatalf("session route = %t, calls = %v; want %t, %v", ranSession, adapter.Models(), tc.wantSession, tc.wantCalls)
			}
			var failure *singlecall.ResolutionError
			if !errors.As(err, &failure) {
				t.Fatalf("missing route evidence for %T", err)
			}
			if failure.Terminal.Provider != "openai" || failure.Terminal.Model != tc.wantModel || llm.Kind(failure.Terminal.Err) != tc.wantKind {
				t.Fatalf("terminal = %s/%s, kind %s; want openai/%s, %s", failure.Terminal.Provider, failure.Terminal.Model, llm.Kind(failure.Terminal.Err), tc.wantModel, tc.wantKind)
			}
			if len(failure.Previous) != tc.wantPrevious {
				t.Fatalf("previous routes = %d, want %d", len(failure.Previous), tc.wantPrevious)
			}
			if tc.wantPrevious != 0 {
				previous := failure.Previous[0]
				if previous.Provider != "openai" || previous.Model != "cheap-fixture" || !errors.Is(previous.Err, cheapErr) || !errors.Is(err, cheapErr) {
					t.Fatal("lost cheap route cause")
				}
				if llm.Kind(err) != llm.KindInvalidRequest {
					t.Fatalf("aggregate kind = %s, want invalid_request", llm.Kind(err))
				}
			}
			if llm.Classify(err) != tc.wantClass {
				t.Fatalf("aggregate class = %s, want %s", llm.Classify(err), tc.wantClass)
			}
			terminalErr := cheapErr
			if tc.wantSession {
				terminalErr = activeErr
			}
			if !errors.Is(err, terminalErr) || !errors.Is(failure.Terminal.Err, terminalErr) {
				t.Fatal("lost terminal cause")
			}
			if errors.Is(err, singlecall.ErrAllModelsRefused) != (tc.wantPrevious == 1 && tc.activeStatus == 400) {
				t.Fatal("changed all-models-refused marker")
			}
		})
	}
}

func TestResolutionErrorOmitsLatchedRoute(t *testing.T) {
	t.Parallel()
	activeErr := llm.ErrorFromHTTPStatus("openai", 503, "opaque-fixture", nil, nil)
	var failActive bool
	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai", Respond: func(req llm.Request) (llm.Response, error) {
		if req.Model == "cheap-fixture" {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "The provided model identifier is invalid.", nil, nil)
		}
		if failActive {
			return llm.Response{}, activeErr
		}
		return llm.Response{Message: llm.Assistant("success-fixture")}, nil
	}}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("active-fixture"), "cheap-fixture")
	req := singlecall.CompleteRequest{
		Messages:       []llm.Message{llm.User("route-fixture")},
		ConfiguredFast: true,
	}
	if completion, err := caller.Complete(context.Background(), profile, req); err != nil || !completion.RanSessionModel {
		t.Fatalf("initial fallback: ranSession=%t, err=%v", completion.RanSessionModel, err)
	}
	failActive = true
	completion, err := caller.Complete(context.Background(), profile, req)
	var failure *singlecall.ResolutionError
	if !errors.As(err, &failure) || failure.Terminal.Model != "active-fixture" || len(failure.Previous) != 0 || !errors.Is(err, activeErr) {
		t.Fatal("latched route attributed as a new failure, or active failure lost")
	}
	if !completion.RanSessionModel {
		t.Fatal("failed resolution did not report the session-model attempt it ran")
	}
	if want := []string{"cheap-fixture", "active-fixture", "active-fixture"}; !slices.Equal(adapter.Models(), want) {
		t.Fatalf("calls = %v, want %v", adapter.Models(), want)
	}
}

func TestResolutionErrorProbeWaitCancellation(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai", Respond: func(llm.Request) (llm.Response, error) {
		close(entered)
		<-release
		return llm.Response{Message: llm.Assistant("success-fixture")}, nil
	}}
	caller := singlecall.New(singlecall.Config{Client: clientWith(adapter)})
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("active-fixture"), "cheap-fixture")
	req := singlecall.CompleteRequest{
		Messages:       []llm.Message{llm.User("route-fixture")},
		ConfiguredFast: true,
	}
	done := make(chan error, 1)
	go func() {
		_, err := caller.Complete(context.Background(), profile, req)
		done <- err
	}()
	<-entered
	t.Cleanup(func() {
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("probe leader failed: %v", err)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	completion, err := caller.Complete(ctx, profile, req)
	var failure *singlecall.ResolutionError
	if !errors.As(err, &failure) || !errors.Is(failure.Terminal.Err, context.Canceled) || !errors.Is(err, context.Canceled) || len(failure.Previous) != 0 {
		t.Fatal("lost cancellation or attributed another request's result")
	}
	if completion.RanSessionModel || !slices.Equal(adapter.Models(), []string{"cheap-fixture"}) {
		t.Fatalf("cancelled waiter made a request: session=%t, calls=%v", completion.RanSessionModel, adapter.Models())
	}
}
