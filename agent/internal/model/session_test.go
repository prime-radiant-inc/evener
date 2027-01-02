package model_test

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/valueexpr"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// A session prices the row resolved by its own registry.
func TestSessionCostFor_ResolvesTheRowsCost(t *testing.T) {
	t.Parallel()
	sess := selectionSession(t, modelClient(t, nil), "openai/gpt-5.2")

	cost := sess.CostFor("anthropic/claude-opus-4-5")
	if cost == nil {
		t.Fatal("CostFor(anthropic/claude-opus-4-5) = nil, want the curated row's cost")
	}
	if cost.Input <= 0 || cost.Output <= 0 {
		t.Fatalf("CostFor = %+v, want positive input and output rates", cost)
	}

	res, err := sess.Client().Resolve("anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !reflect.DeepEqual(cost, res.Caps.Cost) {
		t.Fatalf("CostFor = %+v, want the resolved row's cost %+v", cost, res.Caps.Cost)
	}
}

// Both unresolved and unpriced references leave the dollar amount unset.
func TestSessionCostFor_UnpricedReferenceIsNil(t *testing.T) {
	t.Parallel()
	sess := selectionSession(t, modelClient(t, nil), "openai/gpt-5.2")

	for _, ref := range []string{
		"no-such-instance/whatever", // unknown instance: an error
		"",                          // empty reference: an error
		"anthropic/totally-unknown", // synthesized row, no cost
		"/claude-opus-4-5",          // a pre-registry meta with no instance
	} {
		if cost := sess.CostFor(ref); cost != nil {
			t.Errorf("CostFor(%q) = %+v, want nil", ref, cost)
		}
	}
}

func TestSession_ContextManager_AccumulatesUsage(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient(func(llm.Request) llm.Response {
		resp := agenttest.FinalResponse("ok")
		resp.Usage = llm.Usage{InputTokens: 100, OutputTokens: 50, TotalTokens: 150, ReasoningTokens: new(10)}
		return resp
	})
	sess := turnSession(t, client, "gpt-5.2", agent.SessionConfig{})
	if _, err := sess.ProcessInput(t.Context(), "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	usage := sess.CumulativeUsageSnapshot()
	if usage.InputTokens != 100 || usage.OutputTokens != 50 || usage.TotalTokens != 150 || usage.ReasoningTokens == nil || *usage.ReasoningTokens != 10 {
		t.Fatalf("cumulative usage = %+v, want 100 input, 50 output, 150 total and 10 reasoning tokens", usage)
	}
}

// The setter publishes before returning. Drain past the initial session
// event so a rejected pick cannot hide a later announcement behind it.
func pendingEvents(s *agent.Session) []events.SessionEvent {
	var pending []events.SessionEvent
	for len(s.Events()) > 0 {
		pending = append(pending, <-s.Events())
	}
	return pending
}

func lastChange[T any](t *testing.T, s *agent.Session) T {
	t.Helper()
	for _, ev := range slices.Backward(pendingEvents(s)) {
		if data, ok := ev.Data.(T); ok {
			return data
		}
	}
	var zero T
	t.Fatalf("no event carrying %T", zero)
	return zero
}

func TestSetModel_EmitsModelChangedEvent(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	switchModel(t, s, "", "gpt-4.1-mini", "openai", "gpt-4.1-mini")

	found := lastChange[events.ModelChangedData](t, s)
	if found.OldProvider != "openai" || found.OldModel != "gpt-5.4" {
		t.Fatalf("old provider/model = %s/%s, want openai/gpt-5.4", found.OldProvider, found.OldModel)
	}
	if found.NewProvider != "openai" || found.NewModel != "gpt-4.1-mini" {
		t.Fatalf("new provider/model = %s/%s, want openai/gpt-4.1-mini", found.NewProvider, found.NewModel)
	}
	profile := s.Profile()
	if found.SupportsReasoning != profile.SupportsReasoning() {
		t.Fatalf("SupportsReasoning = %v, want %v", found.SupportsReasoning, profile.SupportsReasoning())
	}
	if want := profile.ReasoningEffortLevels(); !slices.Equal(found.ReasoningEffortLevels, want) {
		t.Fatalf("ReasoningEffortLevels = %v, want %v", found.ReasoningEffortLevels, want)
	}
}

// With no explicit effort, the event should report the new model's default.
func TestSetModel_ModelChangedEventCarriesNewDefaultEffort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model string
		want  string
	}{
		{model: "stated-model", want: "max"},
		{model: "thinker-model", want: "high"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			t.Parallel()
			client := modelClient(t, map[string]registry.Provider{"lunaroute": {
				Base: "openai-compatible", APIKey: "test",
				Transport: registry.Transport{BaseURL: "https://lunaroute.example.com/v1"},
				Models: map[string]registry.Model{
					"plain-model":   {Caps: registry.Caps{Reasoning: new(true), EffortValues: []string{"low", "medium", "high"}}},
					"stated-model":  {Caps: registry.Caps{Reasoning: new(true), EffortValues: []string{"low", "medium", "high", "max"}, DefaultEffort: new("max")}},
					"thinker-model": {Caps: registry.Caps{Reasoning: new(true), EffortValues: []string{"high", "max"}}},
				},
			}})
			s := selectionSession(t, client, "lunaroute/plain-model")
			switchModel(t, s, "", tc.model, "lunaroute", tc.model)
			found := lastChange[events.ModelChangedData](t, s)
			if found.NewModel != tc.model || found.DefaultReasoningEffort != tc.want {
				t.Fatalf("model %q default effort %q, want %q %q", found.NewModel, found.DefaultReasoningEffort, tc.model, tc.want)
			}
		})
	}
}

func TestSetModel_FailedSwitch_DoesNotEmitModelChangedEvent(t *testing.T) {
	t.Parallel()
	s := selectionSession(t, modelClient(t, nil), "openai/gpt-5.4")
	if err := s.SetModel("", "bogus/some-model"); err == nil {
		t.Fatal("expected error from unknown instance ref")
	}
	for _, ev := range pendingEvents(s) {
		switch ev.Data.(type) {
		case events.ModelChangedData, events.NextModelChangedData:
			t.Fatalf("event %T emitted for a failed SetModel", ev.Data)
		}
	}
}

func TestSetReasoningEffort_EmitsReasoningEffortChangedEvent(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	s.SetReasoningEffort("high")

	found := lastChange[events.ReasoningEffortChangedData](t, s)
	if found.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want %q", found.ReasoningEffort, "high")
	}
}

// namedOpenAIProfile is a profile on an openai-backed instance under a
// user-assigned name: the instance identity a fallback resolver hands back.
func namedOpenAIProfile(t *testing.T, name, model string) *provider.Profile {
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

// withEffortLevels returns a copy of p whose row advertises the given ladder,
// standing in for what a live listing does to a profile.
func withEffortLevels(p *provider.Profile, levels ...string) *provider.Profile {
	res := p.Resolved()
	res.Caps.EffortValues = levels
	res.Caps.Reasoning = new(true)
	return p.WithResolved(res)
}

const fallbackTestNamerProvider = "fallback-test-namer"

func withFallbackTestNamer(client *llm.Client, profile *provider.Profile) *provider.Profile {
	client.Register(&agenttest.ScriptedAdapter{Provider: fallbackTestNamerProvider, Responder: func(request llm.Request) llm.Response {
		return llm.Response{
			Provider: fallbackTestNamerProvider,
			Model:    request.Model,
			Message:  llm.Assistant(`{"name":"Fallback Test"}`),
		}
	}})
	return provider.WithCheapModel(profile, fallbackTestNamerProvider+"/namer")
}

// openFallbackSession builds the session over the test's workspace directory.
func openFallbackSession(t *testing.T, dir string, client *llm.Client, profile *provider.Profile, cfg agent.SessionConfig) *agent.Session {
	t.Helper()
	sess, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

// kata cxw8: when the primary model returns a Permanent class error
// (403/404/...) and ModelFallbacks is configured, the session must try each
// fallback in order before giving up.

// TestFallbackChain_PermanentErrorTriesNextModel: primary returns 403, the
// first fallback succeeds, the second fallback is never called.
func TestFallbackChain_PermanentErrorTriesNextModel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	permErr := llm.ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				return llm.Response{}, permErr
			case "fallback-b":
				return agenttest.FinalResponse("fallback B answered"), nil
			case "fallback-c":
				t.Errorf("fallback-c must not be invoked once fallback-b succeeds")
				return agenttest.FinalResponse("c"), nil
			}
			t.Errorf("unexpected model %q", req.Model)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := openFallbackSession(t, dir, c, withFallbackTestNamer(c, provider.NewOpenAIProfile("primary")), agent.SessionConfig{
		LLMRetryPolicy: &policy,
		ModelFallbacks: []string{"fallback-b", "fallback-c"},
	})
	defer sess.Close()
	go func() {
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: got error %v, want nil (fallback should succeed)", err)
	}
	if !strings.Contains(out, "fallback B answered") {
		t.Errorf("output: got %q, want substring 'fallback B answered'", out)
	}

	got := f.Models()
	want := []string{"primary", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("attempted models: got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("attempt %d: got %q want %q", i, got[i], want[i])
		}
	}
}

// TestFallbackChain_SkipsEntryWhoseResolverFails: the surface rule keeps a
// cross-instance model_fallbacks entry whose surface matches, so this loop is
// the first place the session resolver runs for it. A resolver that fails
// there must skip the entry and try the next one — before this was handled the
// discarded error left a nil *provider.Profile that the next line dereferenced,
// panicking inside the model-call fallback chain.
func TestFallbackChain_SkipsEntryWhoseResolverFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	permErr := llm.ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil)
	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				return llm.Response{}, permErr
			case "gpt-4o-mini":
				return agenttest.FinalResponse("same-instance fallback answered"), nil
			}
			t.Errorf("unexpected model %q", req.Model)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	// The resolver answers while the session validates its fallbacks at init,
	// then starts failing, standing in for an instance that becomes
	// unresolvable between launch and the round that needs it.
	var resolverFails atomic.Bool
	resolver := func(ref string) (*provider.Profile, error) {
		if resolverFails.Load() {
			return nil, errors.New("work instance is unavailable")
		}
		instance, model, _ := strings.Cut(ref, "/")
		if instance != "work" {
			return nil, nil
		}
		return namedOpenAIProfile(t, "work", model), nil
	}

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := openFallbackSession(t, dir, c, provider.NewOpenAIProfile("primary"), agent.SessionConfig{
		LLMRetryPolicy: &policy,
		ResolveProfile: resolver,
		ModelFallbacks: []string{"work/gpt-4.1-mini", "gpt-4o-mini"},
	})
	defer sess.Close()
	go func() {
		for range sess.Events() {
		}
	}()
	resolverFails.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: got error %v, want nil (the resolvable fallback should answer)", err)
	}
	if !strings.Contains(out, "same-instance fallback answered") {
		t.Errorf("output: got %q, want substring 'same-instance fallback answered'", out)
	}
	got := f.Models()
	want := []string{"primary", "gpt-4o-mini"}
	if len(got) != len(want) {
		t.Fatalf("attempted models: got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("attempt %d: got %q want %q", i, got[i], want[i])
		}
	}
}

func TestFallbackChain_EndpointFallbackErrorTriesNextModel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	endpointFallbackErr := llm.ErrorFromHTTPStatus("openai", 404, "responses.create(stream) failed: model not found", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				return llm.Response{}, endpointFallbackErr
			case "fallback-b":
				return agenttest.FinalResponse("fallback B answered"), nil
			}
			t.Errorf("unexpected model %q", req.Model)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := openFallbackSession(t, dir, c, withFallbackTestNamer(c, provider.NewOpenAIProfile("primary")), agent.SessionConfig{
		LLMRetryPolicy: &policy,
		ModelFallbacks: []string{"fallback-b"},
	})
	defer sess.Close()
	go func() {
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: got error %v, want nil (fallback should succeed)", err)
	}
	if !strings.Contains(out, "fallback B answered") {
		t.Errorf("output: got %q, want substring 'fallback B answered'", out)
	}

	got := f.Models()
	want := []string{"primary", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("attempted models: got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("attempt %d: got %q want %q", i, got[i], want[i])
		}
	}
}

// TestFallbackChain_UsesSnapshotEffortClampedToFallback: the fallback request's
// reasoning effort comes from the snapshot taken before the primary call (clamped
// to the fallback model's levels), NOT from a runtime effort change that races in
// during the primary call.
func TestFallbackChain_UsesSnapshotEffortClampedToFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var sess *agent.Session
	var fbEffort string
	fbInvoked := false
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				// Mutate runtime effort mid-call; the fallback must ignore this and
				// use the pre-call snapshot ("high").
				if sess != nil {
					sess.SetReasoningEffort("low")
				}
				return llm.Response{}, permErr
			case "fallback-b":
				fbInvoked = true
				if req.ReasoningEffort != nil {
					fbEffort = *req.ReasoningEffort
				}
				return agenttest.FinalResponse("fallback answered"), nil
			}
			t.Errorf("unexpected model %q", req.Model)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	profile := withEffortLevels(provider.NewOpenAIProfile("primary"), "low", "medium", "high")
	sess = openFallbackSession(t, dir, c, withFallbackTestNamer(c, profile), agent.SessionConfig{
		StateDir:        dir,
		LLMRetryPolicy:  &policy,
		ModelFallbacks:  []string{"fallback-b"},
		ReasoningEffort: "high",
	})
	defer sess.Close()
	go func() {
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v (fallback should succeed)", err)
	}
	if !fbInvoked {
		t.Fatal("fallback model was not invoked")
	}
	if fbEffort != "high" {
		t.Fatalf("fallback effort = %q, want high (pre-call snapshot, not the mid-call 'low')", fbEffort)
	}
}

// TestFallbackChain_ExhaustionReturnsLastError: primary + all fallbacks return
// 403; the error returned to the caller is the LAST attempt's error.
func TestFallbackChain_ExhaustionReturnsLastError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	errPrimary := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	errB := llm.ErrorFromHTTPStatus("openai", 403, "fallback-b denied", nil, nil)
	errC := llm.ErrorFromHTTPStatus("openai", 403, "fallback-c denied", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				return llm.Response{}, errPrimary
			case "fallback-b":
				return llm.Response{}, errB
			case "fallback-c":
				return llm.Response{}, errC
			}
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := openFallbackSession(t, dir, c, withFallbackTestNamer(c, provider.NewOpenAIProfile("primary")), agent.SessionConfig{
		LLMRetryPolicy: &policy,
		ModelFallbacks: []string{"fallback-b", "fallback-c"},
	})
	defer sess.Close()
	go func() {
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := sess.ProcessInput(ctx, "hi", nil)
	if err == nil {
		t.Fatal("ProcessInput: got nil error, want last-attempt error")
	}
	if !strings.Contains(err.Error(), "fallback-c denied") {
		t.Errorf("error should carry the LAST attempt (fallback-c) message; got %q", err.Error())
	}
	if strings.Contains(err.Error(), "primary denied") {
		t.Errorf("error should not be from the primary attempt; got %q", err.Error())
	}

	got := f.Models()
	want := []string{"primary", "fallback-b", "fallback-c"}
	if len(got) != len(want) {
		t.Fatalf("attempted models: got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("attempt %d: got %q want %q", i, got[i], want[i])
		}
	}
}

// TestFallbackChain_RetryableSkipsFallback: primary returns 429 (Retryable).
// The retry budget is burned on the primary; fallbacks are never touched.
func TestFallbackChain_RetryableSkipsFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	rateLimit := llm.ErrorFromHTTPStatus("openai", 429, "rate limited", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			if req.Model == "fallback-b" {
				t.Errorf("fallback-b must not be invoked when primary returns a Retryable error")
			}
			return llm.Response{}, rateLimit
		},
	}
	c.Register(f)

	// Burn budget quickly: 1 retry = 2 primary attempts total, no sleeps.
	policy := llm.RetryPolicy{MaxRetries: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}
	sleep := func(ctx context.Context, d time.Duration) error { return nil }
	sess := openFallbackSession(t, dir, c, withFallbackTestNamer(c, provider.NewOpenAIProfile("primary")), agent.SessionConfig{
		LLMRetryPolicy: &policy,
		LLMSleep:       sleep,
		ModelFallbacks: []string{"fallback-b"},
	})
	defer sess.Close()
	go func() {
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("ProcessInput: got nil error, want retry-exhausted error")
	}

	got := f.Models()
	// All attempts should be against "primary" — fallback-b is never visited.
	for i, m := range got {
		if m != "primary" {
			t.Errorf("attempt %d: got model %q, want all attempts on 'primary'", i, m)
		}
	}
	if len(got) < 2 {
		t.Errorf("primary should have been retried at least twice (got %d attempts)", len(got))
	}
}

func TestFallbackChain_RejectsCrossSurfaceFallbacks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	openaiAdapter := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			t.Errorf("adapter should not be called for invalid cross-surface fallback config")
			return llm.Response{}, nil
		},
	}
	c.Register(openaiAdapter)

	policy := llm.RetryPolicy{MaxRetries: 0}
	_, err := agent.NewSession(c, withFallbackTestNamer(c, provider.NewOpenAIProfile("primary")), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{
		LLMRetryPolicy: &policy,
		ModelFallbacks: []string{"anthropic/claude-test", "fallback-b"},
	})
	if err == nil {
		t.Fatal("NewSession succeeded with cross-surface fallback, want error")
	}
	if !strings.Contains(err.Error(), "cross-surface fallbacks are not supported") {
		t.Fatalf("error=%v, want cross-surface rejection", err)
	}
}

// TestFallbackChain_EmptyFallbacksNoEffect: primary returns 403, fallbacks
// empty — behavior matches today: single attempt, error returned.
func TestFallbackChain_EmptyFallbacksNoEffect(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	permErr := llm.ErrorFromHTTPStatus("openai", 403, "denied", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			return llm.Response{}, permErr
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := openFallbackSession(t, dir, c, withFallbackTestNamer(c, provider.NewOpenAIProfile("primary")), agent.SessionConfig{
		LLMRetryPolicy: &policy,
		// ModelFallbacks left nil — empty chain.
	})
	defer sess.Close()
	go func() {
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("ProcessInput: got nil error, want 403")
	}

	got := f.Models()
	if len(got) != 1 || got[0] != "primary" {
		t.Errorf("attempted models: got %v, want exactly [primary]", got)
	}
}

// A 429 whose Retry-After exceeds the policy's MaxDelay is a different animal
// from an ordinary rate limit. Per unified-llm-spec.md ("If Retry-After exceeds
// max_delay, do NOT retry. Raise the error immediately with retry_after set on
// the exception"), the retry loop declines it outright — zero retries. It then
// lands in a dead zone: too retryable for the fallback chain, already refused by
// the retry chain, so nothing handles it and the turn hard-fails on the first
// attempt. When the retry path has explicitly given up on this model, trying
// the next one is exactly what the fallback chain is for.
func TestFallbackChain_RetryAfterBeyondMaxDelayFallsBack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// The server asks for 90s; the policy's cap is 60s, so Retry is not allowed
	// to wait it out.
	longWait := 90 * time.Second
	rateLimit := llm.ErrorFromHTTPStatus("openai", 429, "rate limited", nil, &longWait)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			if req.Model == "fallback-b" {
				return agenttest.FinalResponse("fallback B answered"), nil
			}
			return llm.Response{}, rateLimit
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 5, BaseDelay: time.Millisecond, MaxDelay: 60 * time.Second}
	sleep := func(ctx context.Context, d time.Duration) error { return nil }
	sess := openFallbackSession(t, dir, c, withFallbackTestNamer(c, provider.NewOpenAIProfile("primary")), agent.SessionConfig{
		LLMRetryPolicy: &policy,
		LLMSleep:       sleep,
		ModelFallbacks: []string{"fallback-b"},
	})
	defer sess.Close()
	go func() {
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v, want the fallback to answer", err)
	}

	got := f.Models()
	if len(got) == 0 {
		t.Fatal("no model attempts recorded")
	}
	// The spec's "do NOT retry" still holds: exactly one attempt on the primary,
	// not a burned budget.
	primaryAttempts := 0
	for _, m := range got {
		if m == "primary" {
			primaryAttempts++
		}
	}
	if primaryAttempts != 1 {
		t.Errorf("primary attempts = %d, want 1 (spec: a Retry-After past max_delay is not retried)", primaryAttempts)
	}
	if got[len(got)-1] != "fallback-b" {
		t.Errorf("final attempt = %q, want the fallback to have been tried", got[len(got)-1])
	}
}

func TestMain(m *testing.M) { sessiontest.Main(m) }

// The session also enumerates instances other than the selected one. Keep
// every listing at the provider boundary, including implicit local instances.
func modelClient(t *testing.T, extra map[string]registry.Provider) *llm.Client {
	t.Helper()
	instances := map[string]registry.Provider{
		"openai":     {APIKey: "test"},
		"anthropic":  {APIKey: "test"},
		"openrouter": {APIKey: "test"},
		"minimax":    {APIKey: "test"},
		"ollama":     {},
	}
	maps.Copy(instances, extra)
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()), registry.WithInstances(instances),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		client.Register(&agenttest.FakeAdapter{Provider: inst.Name})
	}
	return client
}

func resolveProfile(client *llm.Client) func(string) (*provider.Profile, error) {
	return func(ref string) (*provider.Profile, error) {
		return provider.Resolve(client.Registry(), ref)
	}
}

func newSession(t *testing.T, client *llm.Client, profile *provider.Profile, cfg agent.SessionConfig) *agent.Session {
	t.Helper()
	s, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func selectionSession(t *testing.T, client *llm.Client, ref string) *agent.Session {
	t.Helper()
	resolve := resolveProfile(client)
	profile, err := resolve(ref)
	if err != nil {
		t.Fatalf("resolve %q: %v", ref, err)
	}
	return newSession(t, client, profile, agent.SessionConfig{ResolveProfile: resolve, MaxSubagentDepth: 1})
}

func switchModel(t *testing.T, s *agent.Session, instance, model, wantID, wantModel string) {
	t.Helper()
	if err := s.SetModel(instance, model); err != nil {
		t.Fatalf("SetModel(%q, %q): %v", instance, model, err)
	}
	if got := s.Profile(); got.ID() != wantID || got.Model() != wantModel {
		t.Fatalf("profile = %s/%s, want %s/%s", got.ID(), got.Model(), wantID, wantModel)
	}
}

func registerListing(client *llm.Client, instance string, ids ...string) (*agenttest.FakeAdapter, *atomic.Int64) {
	var calls atomic.Int64
	adapter := &agenttest.FakeAdapter{Provider: instance, LiveModelsFunc: func(context.Context) ([]registry.Model, error) {
		calls.Add(1)
		models := make([]registry.Model, len(ids))
		for i, id := range ids {
			models[i] = registry.Model{ID: id}
		}
		return models, nil
	}}
	client.Register(adapter)
	return adapter, &calls
}

// Background naming must not consume a turn's scripted provider response.
func turnSession(t *testing.T, client *llm.Client, model string, cfg agent.SessionConfig) *agent.Session {
	t.Helper()
	profile := provider.WithCheapModel(provider.NewOpenAIProfile(model), agenttest.RegisterSessionNamer(client))
	return newSession(t, client, profile, cfg)
}

// Resolve the saved selection the way the caller does before restoring.
func restoreSession(t *testing.T, client *llm.Client, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) *agent.Session {
	t.Helper()
	profile, err := provider.Resolve(client.Registry(), meta.ProfileID+"/"+meta.Model)
	if err != nil {
		t.Fatalf("resolve saved model: %v", err)
	}
	s, err := agent.RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, cfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

func savedMeta(t *testing.T, s *agent.Session, dir string) schema.SessionMeta {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, s.ID())
	if err != nil {
		t.Errorf("LoadSessionMeta: %v", err)
	}
	return meta
}

func modelRefusal(t *testing.T, err error, instance, model string) *llm.ModelNotAvailableError {
	t.Helper()
	var refusal *llm.ModelNotAvailableError
	if !errors.As(err, &refusal) || refusal.Instance != instance || refusal.Model != model {
		t.Fatalf("error = %T %v, want a refusal for %s/%s", err, err, instance, model)
	}
	return refusal
}

func TestSetModel_UnknownModelOnEnumerableInstance_Rejected(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	registerListing(client, "anthropic", "claude-opus-4-6")
	s := selectionSession(t, client, "openai/gpt-5.4")
	refusal := modelRefusal(t, s.SetModel("", "anthropic/not-a-real-model"), "anthropic", "not-a-real-model")
	if !slices.Contains(refusal.Available, "claude-opus-4-6") {
		t.Fatalf("available models = %v, want the live alternative claude-opus-4-6", refusal.Available)
	}
}

func TestSetModel_NonEnumerableInstance_AcceptsUnlistedModel(t *testing.T) {
	t.Parallel()
	s := selectionSession(t, modelClient(t, nil), "openai/gpt-5.4")
	switchModel(t, s, "", "anthropic/whatever-unlisted-model", "anthropic", "whatever-unlisted-model")
}

func TestSetModel_UnusableListing_AcceptsUnlistedModel(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	registerListing(client, "anthropic", "text-embedding-3-small")
	s := selectionSession(t, client, "openai/gpt-5.4")
	switchModel(t, s, "", "anthropic/whatever-unlisted-model", "anthropic", "whatever-unlisted-model")
}

func TestSetModel_EnumerationFailure_FailsOpenUnconditionally(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	client.Register(&agenttest.FakeAdapter{Provider: "anthropic", LiveModelsFunc: func(context.Context) ([]registry.Model, error) {
		return nil, errors.New("401 unauthorized: invalid api key")
	}})
	s := selectionSession(t, client, "openai/gpt-5.4")
	switchModel(t, s, "", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6")
}

// A roster miss must suggest the configured alternative without going back
// to that provider for a listing, even for a refusal during early resolution.
func checkCodexSwitch(t *testing.T, instance, model string) {
	t.Helper()
	client := modelClient(t, map[string]registry.Provider{
		"altsrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"altsrc-only-model": {}}},
	})
	var calls atomic.Int64
	client.Register(&agenttest.FakeAdapter{Provider: "altsrc", LiveModelsFunc: func(context.Context) ([]registry.Model, error) {
		calls.Add(1)
		return nil, errors.New("no listing")
	}})
	s := selectionSession(t, client, "anthropic/claude-opus-4-6")
	baseline := calls.Load()
	err := s.SetModel(instance, model)
	if !errors.Is(err, registry.ErrCodexModelNotListed) {
		t.Fatalf("error = %v, want the Codex roster sentinel", err)
	}
	refusal := modelRefusal(t, err, "openai-codex", "altsrc-only-model")
	if want := []string{"altsrc"}; !slices.Equal(refusal.Alternatives, want) {
		t.Fatalf("alternatives = %v, want %v", refusal.Alternatives, want)
	}
	if got := calls.Load() - baseline; got != 0 {
		t.Fatalf("switch listing attempts = %d, want 0", got)
	}
}

func TestSetModelCodexRosterMissNamesAlternatives(t *testing.T) {
	t.Parallel()
	checkCodexSwitch(t, "openai-codex", "altsrc-only-model")
}

func TestSetModelQualifiedRefCodexRosterMissNamesAlternatives(t *testing.T) {
	t.Parallel()
	checkCodexSwitch(t, "", "openai-codex/altsrc-only-model")
}

// Both metadata and membership must use the same listing, even if the
// provider's catalog changes during the switch.
func TestSessionSetModelListsExactlyOnce(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	_, calls := registerListing(client, "openai", "gpt-5.4", "gpt-5.5")
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	baseline := calls.Load()
	switchModel(t, s, "", "gpt-5.5", "openai", "gpt-5.5")
	if got := calls.Load() - baseline; got != 1 {
		t.Fatalf("live listings during SetModel = %d, want 1", got)
	}
}

func TestNewSession_RejectsModelAbsentFromEnumerableInstance(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	registerListing(client, "openai", "gpt-5.5")
	s, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.9-does-not-exist"), execenv.NewLocalExecutionEnvironment(t.TempDir()), agent.SessionConfig{})
	if s != nil {
		s.Close()
		t.Fatal("NewSession accepted a model absent from the live list")
	}
	refusal := modelRefusal(t, err, "openai", "gpt-5.9-does-not-exist")
	if !slices.Contains(refusal.Available, "gpt-5.5") {
		t.Fatalf("available models = %v, want the live alternative gpt-5.5", refusal.Available)
	}
}

func TestNewSession_EnumerationFailure_FailsOpen(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.9-does-not-exist"), agent.SessionConfig{})
	if got := s.Profile().Model(); got != "gpt-5.9-does-not-exist" {
		t.Fatalf("model = %q, want the unlisted launch model", got)
	}
}

// Applying the queued pick must reuse the listing from the pick-time preflight.
func TestQueuedMidTurnSwitchEnumeratesTheLiveListingOnce(t *testing.T) {
	client := modelClient(t, nil)
	adapter, calls := registerListing(client, "openai", "gpt-5.2", "gpt-5.4")
	s := turnSession(t, client, "gpt-5.2", agent.SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1})
	adapter.SetSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		if err := s.SetModel("", "gpt-5.4"); err != nil {
			t.Errorf("mid-turn SetModel: %v", err)
		}
		return agenttest.FinalResponse("first turn done")
	}})
	baseline := calls.Load()
	if _, err := s.ProcessInput(t.Context(), "run one turn and pick mid-turn", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := calls.Load() - baseline; got != 1 {
		t.Fatalf("live listings for the queued switch = %d, want 1", got)
	}
	if got := s.Profile().Model(); got != "gpt-5.4" {
		t.Fatalf("model after the boundary = %q, want gpt-5.4", got)
	}
}

func TestSetModel_UnknownInstance_ReturnsErrorAndLeavesProfileUnchanged(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	var refusal error
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			p, err := provider.Resolve(client.Registry(), ref)
			refusal = err
			return p, err
		},
	})
	before := s.Profile()
	// Return the registry's own refusal, including its configured choices.
	if err := s.SetModel("", "bogus/some-model"); !errors.Is(err, registry.ErrUnknownInstance) || !errors.Is(err, refusal) {
		t.Fatalf("SetModel = %v, want registry refusal %v", err, refusal)
	}
	if after := s.Profile(); after.ID() != before.ID() || after.Model() != before.Model() {
		t.Fatalf("profile changed after failed SetModel: before=%s/%s after=%s/%s",
			before.ID(), before.Model(), after.ID(), after.Model())
	}
}

func TestSetModel_SameProvider_ReturnsNilAndChangesModel(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	switchModel(t, s, "", "gpt-4.1-mini", "openai", "gpt-4.1-mini")
}

func TestSetModel_CrossProvider_ReturnsNilAndSwapsProfileID(t *testing.T) {
	t.Parallel()
	s := selectionSession(t, modelClient(t, nil), "openai/gpt-5.4")
	switchModel(t, s, "", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6")
}

func TestSetModel_CrossProvider_SwapsProfileAndPreservesOverride(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	profile, err := provider.WithCommunicateOutputSchema(provider.NewOpenAIProfile("gpt-5.4"), map[string]any{
		"type":       "object",
		"properties": map[string]any{"my_field": map[string]any{"type": "string"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(t, client, profile, agent.SessionConfig{ResolveProfile: resolveProfile(client)})
	if got := s.Profile().ID(); got != "openai" {
		t.Fatalf("initial profile ID = %q, want openai", got)
	}
	switchModel(t, s, "", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6")
	if got := s.Profile().Surface(); got != registry.SurfaceAnthropic {
		t.Fatalf("Surface = %q, want anthropic", got)
	}
	for _, tool := range s.Profile().ToolDefinitions() {
		if tool.Name != "communicate" {
			continue
		}
		props, _ := tool.Parameters["properties"].(map[string]any)
		output, _ := props["output"].(map[string]any)
		outProps, _ := output["properties"].(map[string]any)
		if _, ok := outProps["my_field"]; !ok {
			t.Error("custom output schema missing after switch")
		}
		return
	}
	t.Fatal("communicate tool not found in switched profile")
}

func TestSetModel_CrossProvider_PreservesConfiguredCheapRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, cheapRef, wantProvider string
	}{
		{"relative route", "gpt-5-mini", "anthropic"},
		{"qualified route", "openai/gpt-5-mini", "openai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			client := modelClient(t, nil)
			resolve := resolveProfile(client)
			profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.4"), tc.cheapRef)
			s := newSession(t, client, profile, agent.SessionConfig{ResolveProfile: resolve, StateDir: stateDir})
			switchModel(t, s, "", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6")
			if got := s.Profile().CheapModelRefString(); got != tc.cheapRef {
				t.Fatalf("CheapModelRefString() = %q, want %q", got, tc.cheapRef)
			}
			if id, model := s.Profile().CheapModelRef(); id != tc.wantProvider || model != "gpt-5-mini" {
				t.Fatalf("CheapModelRef() = %s/%s, want %s/gpt-5-mini", id, model, tc.wantProvider)
			}
			meta := savedMeta(t, s, stateDir)
			if meta.CheapModel != tc.cheapRef {
				t.Fatalf("persisted CheapModel = %q, want %q", meta.CheapModel, tc.cheapRef)
			}
			s.Close()
			restored := restoreSession(t, client, meta, agent.RestoreSessionConfig{StateDir: stateDir, ResolveProfile: resolve})
			if id, model := restored.Profile().CheapModelRef(); id != tc.wantProvider || model != "gpt-5-mini" {
				t.Fatalf("restored CheapModelRef() = %s/%s, want %s/gpt-5-mini", id, model, tc.wantProvider)
			}
		})
	}
}

func TestSetModel_CrossProvider_WithoutResolver_NoSwap(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	switchModel(t, s, "", "openai/gpt-4.1-mini", "openai", "gpt-4.1-mini")
}

func TestSetModel_SameProvider_WithResolver_UsesWithModel(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			t.Errorf("unexpected resolver call for %q", ref)
			return provider.Resolve(client.Registry(), ref)
		},
	})
	switchModel(t, s, "", "openai/gpt-4.1-mini", "openai", "gpt-4.1-mini")
}

func TestSetModel_CrossProvider(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, base, ref, wantID, wantModel string
	}{
		{"ToOllama", "openai/gpt-5.4", "ollama/llama3.1:8b", "ollama", "llama3.1:8b"},
		{"FromAnthropicToOllama", "anthropic/claude-opus-4-6", "ollama/qwen2.5-coder:7b", "ollama", "qwen2.5-coder:7b"},
		{"ToMiniMax", "openai/gpt-5.2", "minimax/MiniMax-M2.7", "minimax", "MiniMax-M2.7"},
		{"FromMiniMax", "minimax/MiniMax-M2.7", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6"},
		{"FromOpenRouterToOllama", "openrouter/anthropic/claude-3-haiku-20240307", "ollama/llama3.1", "ollama", "llama3.1"},
		{"ToAnthropicFromOpenAI", "openai/gpt-5.4", "anthropic/claude-opus-4-6", "anthropic", "claude-opus-4-6"},
		{"FromAnthropicToOpenAI", "anthropic/claude-opus-4-6", "openai/gpt-5.4-mini", "openai", "gpt-5.4-mini"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := selectionSession(t, modelClient(t, nil), tc.base)
			switchModel(t, s, "", tc.ref, tc.wantID, tc.wantModel)
		})
	}
}

func TestSetModel_CrossProvider_ToOllama_WithCatalog(t *testing.T) {
	t.Parallel()
	client := modelClient(t, nil)
	s := selectionSession(t, client, "openai/gpt-5.4")
	switchModel(t, s, "", "ollama/llama3.1", "ollama", "llama3.1")
	row, err := provider.Resolve(client.Registry(), "ollama/llama3.1")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := s.Profile().ContextWindowSize(), row.ContextWindowSize(); got != want {
		t.Fatalf("ContextWindowSize() = %d, want the registry's %d", got, want)
	}
}

func TestSetModel_CrossProvider_ToOpenRouter_PreservesSlashModel(t *testing.T) {
	t.Parallel()
	s := selectionSession(t, modelClient(t, nil), "openai/gpt-5.4")
	switchModel(t, s, "", "openrouter/anthropic/claude-3-haiku-20240307", "openrouter", "anthropic/claude-3-haiku-20240307")
	if got := s.Profile().ContextWindowSize(); got != 200000 {
		t.Fatalf("ContextWindowSize() = %d, want 200000", got)
	}
}

// The joined ref cannot distinguish the direct Anthropic row from an
// OpenRouter id. Passing a provider explicitly must settle that ambiguity.
func TestSetModel_ExplicitProviderDecidesTheInstance(t *testing.T) {
	t.Parallel()
	const (
		anthropicModel  = "claude-opus-5"
		openRouterModel = "anthropic/claude-opus-5"
	)
	for _, tc := range []struct {
		name, base, instance, model, wantID string
	}{
		{"explicit Anthropic leaves OpenRouter for the direct row", "openrouter/" + openRouterModel, "anthropic", anthropicModel, "anthropic"},
		{"explicit OpenRouter leaves Anthropic for the namespaced row", "anthropic/" + anthropicModel, "openrouter", openRouterModel, "openrouter"},
		{"omitted provider keeps the namespaced id on the current instance", "openrouter/openai/gpt-5.2", "", openRouterModel, "openrouter"},
		{"omitted provider keeps an unnamespaced id on the current instance", "anthropic/claude-sonnet-5", "", anthropicModel, "anthropic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := selectionSession(t, modelClient(t, nil), tc.base)
			switchModel(t, s, tc.instance, tc.model, tc.wantID, tc.model)
		})
	}
}

// Priming a namespaced OpenRouter id must not resolve a cold credential
// command for the instance whose name happens to match its first segment.
func TestSetModel_NamespacedModelDoesNotMintAnotherInstance(t *testing.T) {
	oldRunCommand := valueexpr.RunCommand
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "minted", nil
	}
	t.Cleanup(func() { valueexpr.RunCommand = oldRunCommand })

	client := modelClient(t, map[string]registry.Provider{
		"openrouter": {
			Base: "openai-compatible", Protocol: registry.ProtocolOpenAIChat,
			Models: map[string]registry.Model{"anthropic/claude-opus-5": {}},
		},
		"anthropic": {Base: "anthropic", APIKey: "$(anthropic-mint)"},
	})
	registerListing(client, "openrouter", "anthropic/claude-opus-5")
	s := selectionSession(t, client, "openrouter/anthropic/claude-opus-5")
	switchModel(t, s, "", "anthropic/claude-opus-5", "openrouter", "anthropic/claude-opus-5")
	if runs != 0 {
		t.Fatalf("the switch minted %d credential command(s) from another instance", runs)
	}
}

func TestSetModel_CrashRestore_SwitchedModelSurvives(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := modelClient(t, nil)
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{StateDir: dir})
	switchModel(t, s, "", "gpt-4.1-mini", "openai", "gpt-4.1-mini")
	s.Close()
	meta := savedMeta(t, s, dir)
	if meta.Model != "gpt-4.1-mini" {
		t.Fatalf("flushed meta.Model = %q, want gpt-4.1-mini", meta.Model)
	}
	restored := restoreSession(t, client, meta, agent.RestoreSessionConfig{StateDir: dir})
	if got := restored.Profile().Model(); got != "gpt-4.1-mini" {
		t.Fatalf("restored profile Model() = %q, want gpt-4.1-mini", got)
	}
}

// A daemon can crash between SetModel and the next autosave.
func TestSession_SetModel_FlushesMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.2"), agent.SessionConfig{StateDir: dir})
	switchModel(t, s, "", "gpt-5.3", "openai", "gpt-5.3")
	if got := savedMeta(t, s, dir).Model; got != "gpt-5.3" {
		t.Fatalf("meta.Model: got %q want gpt-5.3", got)
	}
}

func TestSession_SetModel_NoOpAfterClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.2"), agent.SessionConfig{StateDir: dir})
	s.Close()
	before := savedMeta(t, s, dir)
	s.SetModel("", "gpt-5.3")
	if after := savedMeta(t, s, dir); after.Model != before.Model {
		t.Fatalf("closed SetModel changed meta model: got %q want %q", after.Model, before.Model)
	}
	if got := s.Meta().Model; got != before.Model {
		t.Fatalf("closed SetModel changed in-memory model: got %q want %q", got, before.Model)
	}
}

func TestSession_SetModel_TakesEffectOnNextCall(t *testing.T) {
	t.Parallel()
	step := func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") }
	client, adapter := agenttest.OpenAIClient(agenttest.RepeatSteps(step, 2)...)
	s := turnSession(t, client, "test-model", agent.SessionConfig{})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := s.ProcessInput(ctx, "first", nil); err != nil {
		t.Fatal(err)
	}
	if first := adapter.Requests(); len(first) != 1 || first[0].Provider != "openai" || first[0].Model != "test-model" {
		t.Fatal("expected one request on openai/test-model before the switch")
	}
	switchModel(t, s, "", "new-model", "openai", "new-model")
	if _, err := s.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatal(err)
	}
	if requests := adapter.Requests(); len(requests) != 2 || requests[1].Provider != "openai" || requests[1].Model != "new-model" {
		t.Fatal("expected the second request on openai/new-model")
	}
}

func pickSession(t *testing.T, dir string, step func(llm.Request) llm.Response) *agent.Session {
	t.Helper()
	client := modelClient(t, nil)
	adapter := &agenttest.FakeAdapter{Provider: "openai"}
	adapter.SetSteps([]func(llm.Request) llm.Response{step})
	client.Register(adapter)
	return turnSession(t, client, "gpt-5.4", agent.SessionConfig{
		StateDir: dir, MaxSubagentDepth: 1, ResolveProfile: resolveProfile(client),
		ModelFallbacks: []string{"openai/gpt-4.1-mini"},
	})
}

// Saving an accepted pick must not change what the in-flight turn reports.
func TestAcceptedMidTurnPickIsSavedBeforeItsBoundary(t *testing.T) {
	dir := t.TempDir()
	var s *agent.Session
	var atCrash schema.SessionMeta
	s = pickSession(t, dir, func(llm.Request) llm.Response {
		if err := s.SetModel("anthropic", "claude-opus-4-6"); err != nil {
			t.Errorf("mid-turn SetModel: %v", err)
		}
		atCrash = savedMeta(t, s, dir)
		if atCrash.ProfileID != "anthropic" || atCrash.Model != "claude-opus-4-6" {
			t.Errorf("saved model after the accepted pick = %s/%s", atCrash.ProfileID, atCrash.Model)
		}
		if got := s.Profile().Model(); got != "gpt-5.4" {
			t.Errorf("the running turn's model became %q", got)
		}
		if got := s.Meta().Model; got != "gpt-5.4" {
			t.Errorf("live metadata names %q while gpt-5.4 runs", got)
		}
		return agenttest.FinalResponse("done")
	})
	if _, err := s.ProcessInput(t.Context(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	picked, err := provider.Resolve(s.Client().Registry(), "anthropic/claude-opus-4-6")
	if err != nil {
		t.Fatal(err)
	}
	if window := picked.ContextWindowSize(); atCrash.ContextWindow != window {
		t.Errorf("saved context window = %d, want the picked model's %d", atCrash.ContextWindow, window)
	}
	// A fallback from the previous surface would prevent this restore.
	restored := restoreSession(t, s.Client(), atCrash, agent.RestoreSessionConfig{
		StateDir: t.TempDir(), ResolveProfile: resolveProfile(s.Client()),
	})
	if got := restored.Profile().Model(); got != "claude-opus-4-6" {
		t.Fatalf("restored model = %q", got)
	}
}

// The newest pick owns the saved model, the running one included.
func TestReturnToTheRunningModelBeforeTheBoundaryIsSaved(t *testing.T) {
	dir := t.TempDir()
	var s *agent.Session
	s = pickSession(t, dir, func(llm.Request) llm.Response {
		if err := s.SetModel("anthropic", "claude-opus-4-6"); err != nil {
			t.Errorf("mid-turn SetModel: %v", err)
		}
		if err := s.SetModel("openai", "gpt-5.4"); err != nil {
			t.Errorf("return to the running model: %v", err)
		}
		meta := savedMeta(t, s, dir)
		if meta.ProfileID != "openai" || meta.Model != "gpt-5.4" || !slices.Equal(meta.Config.ModelFallbacks, []string{"openai/gpt-4.1-mini"}) {
			t.Errorf("saved %s/%s with fallbacks %v after returning to the running model", meta.ProfileID, meta.Model, meta.Config.ModelFallbacks)
		}
		return agenttest.FinalResponse("done")
	})
	if _, err := s.ProcessInput(t.Context(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if meta := savedMeta(t, s, dir); meta.ProfileID != "openai" || meta.Model != "gpt-5.4" {
		t.Fatalf("saved model after the boundary = %s/%s", meta.ProfileID, meta.Model)
	}
}
