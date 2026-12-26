package singlecall_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	apilog "primeradiant.com/evener/llm/apilog"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

type recordingAdapter struct {
	provider  string
	respond   func(ctx context.Context, req llm.Request) (llm.Response, error)
	buildBody func(req llm.Request, res registry.Resolved) (map[string]any, error)

	mu       sync.Mutex
	requests []llm.Request
	bodies   []map[string]any
}

func staticProfile(p *provider.Profile) func() *provider.Profile {
	return func() *provider.Profile { return p }
}

func (a *recordingAdapter) Name() string { return a.provider }

func (a *recordingAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if a.buildBody != nil {
		res, err := llm.EmbeddedRegistry().Resolve(a.provider + "/" + req.Model)
		if err != nil {
			return llm.Response{}, err
		}
		body, err := a.buildBody(req, res)
		if err != nil {
			return llm.Response{}, err
		}
		a.mu.Lock()
		a.requests = append(a.requests, req)
		a.bodies = append(a.bodies, body)
		fn := a.respond
		a.mu.Unlock()
		if fn != nil {
			return fn(ctx, req)
		}
		return llm.Response{Provider: a.provider, Model: req.Model, Message: llm.Assistant("ok")}, nil
	}
	a.mu.Lock()
	a.requests = append(a.requests, req)
	fn := a.respond
	a.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return llm.Response{
		Provider: a.provider,
		Model:    req.Model,
		Message:  llm.Assistant("ok"),
	}, nil
}

func (a *recordingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *recordingAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

func (a *recordingAdapter) Bodies() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]map[string]any(nil), a.bodies...)
}

func chatBody(req llm.Request, res registry.Resolved) (map[string]any, error) {
	return chatcompletions.DefaultProtocol.BuildBody(req, res)
}

func responsesBody(req llm.Request, res registry.Resolved) (map[string]any, error) {
	return responses.DefaultProtocol.BuildBody(llm.ShapeRequest(req, res), res)
}

// chatBodyAdapter dispatches through the real Chat Completions request builder
// for the route it serves, so a request the wire adapter cannot emit fails
// before any canned reply is returned.
type chatBodyAdapter struct {
	provider string
	respond  func(ctx context.Context, req llm.Request) (llm.Response, error)

	mu       sync.Mutex
	requests []llm.Request
	bodies   []map[string]any
}

func (a *chatBodyAdapter) Name() string { return a.provider }

func (a *chatBodyAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	res, err := llm.EmbeddedRegistry().Resolve(a.provider + "/" + req.Model)
	if err != nil {
		return llm.Response{}, err
	}
	body, err := chatcompletions.DefaultProtocol.BuildBody(req, res)
	if err != nil {
		return llm.Response{}, err
	}
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.bodies = append(a.bodies, body)
	fn := a.respond
	a.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return llm.Response{Provider: a.provider, Model: req.Model, Message: llm.Assistant("ok")}, nil
}

func (a *chatBodyAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *chatBodyAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

func (a *chatBodyAdapter) Bodies() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]map[string]any(nil), a.bodies...)
}

// responsesBodyAdapter dispatches through the real Responses request builder
// for the route it serves, so a request the wire adapter cannot emit fails
// before any canned reply is returned.
type responsesBodyAdapter struct {
	provider string
	respond  func(ctx context.Context, req llm.Request) (llm.Response, error)

	mu       sync.Mutex
	requests []llm.Request
	bodies   []map[string]any
}

func (a *responsesBodyAdapter) Name() string { return a.provider }

func (a *responsesBodyAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	res, err := llm.EmbeddedRegistry().Resolve(a.provider + "/" + req.Model)
	if err != nil {
		return llm.Response{}, err
	}
	body, err := responses.DefaultProtocol.BuildBody(llm.ShapeRequest(req, res), res)
	if err != nil {
		return llm.Response{}, err
	}
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.bodies = append(a.bodies, body)
	fn := a.respond
	a.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return llm.Response{Provider: a.provider, Model: req.Model, Message: llm.Assistant("ok")}, nil
}

func (a *responsesBodyAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *responsesBodyAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

func (a *responsesBodyAdapter) Bodies() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]map[string]any(nil), a.bodies...)
}

type recordingSink struct {
	mu          sync.Mutex
	attempts    []apilog.APIAttemptRecord
	settlements []apilog.APIAttemptGroupSettlement
}

func (s *recordingSink) AppendAttempt(_ context.Context, rec apilog.APIAttemptRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts = append(s.attempts, rec)
	return nil
}

func (s *recordingSink) AppendSettlement(_ context.Context, rec apilog.APIAttemptGroupSettlement) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settlements = append(s.settlements, rec)
	return nil
}

func (s *recordingSink) WrapComplete(next llm.CompleteFunc) llm.CompleteFunc {
	return func(ctx context.Context, req llm.Request) (llm.Response, error) {
		return next(ctx, req)
	}
}

func (s *recordingSink) WrapStream(next llm.StreamFunc) llm.StreamFunc {
	return func(ctx context.Context, req llm.Request) (llm.Stream, error) {
		return next(ctx, req)
	}
}

func (s *recordingSink) snapshot() ([]apilog.APIAttemptRecord, []apilog.APIAttemptGroupSettlement) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.attempts), slices.Clone(s.settlements)
}

func clientWith(adapters ...llm.ProviderAdapter) *llm.Client {
	c := llm.NewClient()
	for _, a := range adapters {
		c.Register(a)
	}
	return c
}

func newCaller(profile *provider.Profile, adapters ...llm.ProviderAdapter) *singlecall.Caller {
	cfg := singlecall.Config{Client: clientWith(adapters...)}
	if profile != nil {
		cfg.Profile = staticProfile(profile)
	}
	return singlecall.New(cfg)
}

// testResolveRoute mirrors production route resolution closely enough for the
// explicit-model unit tests: a cross-provider ref resolves through the registry,
// a bare model resolves on the active provider.
func testResolveRoute(client *llm.Client) singlecall.RouteResolver {
	return func(_ context.Context, base *provider.Profile, ref string) (*provider.Profile, error) {
		if prov, model, ok := strings.Cut(ref, "/"); ok && prov != "" && model != "" {
			res, err := client.Resolve(ref)
			if err != nil {
				return nil, fmt.Errorf("%w: %q", singlecall.ErrInvalidRoute, ref)
			}
			return provider.FromResolved(res, client.Registry()), nil
		}
		resolved := base.WithModel(ref)
		if !client.CanServe(resolved.ID(), resolved.Model()) {
			return nil, fmt.Errorf("%w: %q", singlecall.ErrInvalidRoute, resolved.ID()+"/"+resolved.Model())
		}
		return resolved, nil
	}
}

func TestCallerRouting(t *testing.T) {
	t.Parallel()

	t.Run("default and session routes use active session model", func(t *testing.T) {
		t.Parallel()
		openai := &recordingAdapter{provider: "openai"}
		profile := provider.NewOpenAIProfile("gpt-5.2")
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(openai),
			Profile: staticProfile(profile),
		})

		for _, model := range []string{"", "session"} {
			res := caller.Query(context.Background(), singlecall.Request{
				Prompt: "ping",
				Model:  model,
			})
			if res.Err != nil {
				t.Fatalf("Query(model=%q) error: %v", model, res.Err)
			}
			if res.RequestedRoute != "openai/gpt-5.2" || res.ActualRoute != "openai/gpt-5.2" {
				t.Fatalf("Query(model=%q) routes = (%q, %q), want openai/gpt-5.2", model, res.RequestedRoute, res.ActualRoute)
			}
		}
		reqs := openai.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		for i, req := range reqs {
			if req.Model != "gpt-5.2" {
				t.Fatalf("req[%d].Model = %q, want gpt-5.2 (not cheap model)", i, req.Model)
			}
		}
	})

	t.Run("DefaultModel overrides empty and session routes but not explicit route", func(t *testing.T) {
		t.Parallel()
		openai := &recordingAdapter{provider: "openai"}
		anthropic := &recordingAdapter{provider: "anthropic"}
		profile := provider.NewOpenAIProfile("gpt-5.2")
		client := clientWith(openai, anthropic)
		caller := singlecall.New(singlecall.Config{
			Client:       client,
			Profile:      staticProfile(profile),
			DefaultModel: "gpt-4.1-mini",
			ResolveRoute: testResolveRoute(client),
		})

		for _, model := range []string{"", "session"} {
			res := caller.Query(context.Background(), singlecall.Request{
				Prompt: "ping",
				Model:  model,
			})
			if res.Err != nil {
				t.Fatalf("Query(model=%q) error: %v", model, res.Err)
			}
			if res.ActualRoute != "openai/gpt-4.1-mini" {
				t.Fatalf("Query(model=%q) ActualRoute = %q, want openai/gpt-4.1-mini", model, res.ActualRoute)
			}
		}

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "ping",
			Model:  "anthropic/claude-haiku-4-5-20251001",
		})
		if res.Err != nil {
			t.Fatalf("explicit cross-provider Query error: %v", res.Err)
		}
		if res.RequestedRoute != "anthropic/claude-haiku-4-5-20251001" || res.ActualRoute != "anthropic/claude-haiku-4-5-20251001" {
			t.Fatalf("cross-provider routes = (%q, %q)", res.RequestedRoute, res.ActualRoute)
		}
		if len(anthropic.Requests()) != 1 || anthropic.Requests()[0].Model != "claude-haiku-4-5-20251001" {
			t.Fatalf("anthropic requests = %#v, want 1 call for claude-haiku-4-5-20251001", anthropic.Requests())
		}

		bare := caller.Query(context.Background(), singlecall.Request{
			Prompt: "ping",
			Model:  "gpt-4.1",
		})
		if bare.Err != nil {
			t.Fatalf("bare model Query error: %v", bare.Err)
		}
		if bare.RequestedRoute != "openai/gpt-4.1" || bare.ActualRoute != "openai/gpt-4.1" {
			t.Fatalf("bare model routes = (%q, %q), want openai/gpt-4.1", bare.RequestedRoute, bare.ActualRoute)
		}
	})

	t.Run("explicit model ref without ResolveRoute is invalid", func(t *testing.T) {
		t.Parallel()
		adapter := &recordingAdapter{provider: "openai"}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "ping",
			Model:  "openai/gpt-5.2",
		})
		if !errors.Is(res.Err, singlecall.ErrInvalidRoute) {
			t.Fatalf("Err = %v, want ErrInvalidRoute", res.Err)
		}
		if calls := len(adapter.Requests()); calls != 0 {
			t.Fatalf("provider calls = %d, want 0", calls)
		}
	})

	t.Run("fast routes to CheapModelRef and falls back to session model on refusal", func(t *testing.T) {
		t.Parallel()
		profile := provider.NewOpenAIProfile("gpt-5.2")
		cheapProv, cheapModel := profile.CheapModelRef()
		if cheapProv != "openai" || cheapModel == "gpt-5.2" {
			t.Fatalf("unexpected fixture CheapModelRef = (%q, %q)", cheapProv, cheapModel)
		}

		openai := &agenttest.ModelTrackingAdapter{Provider: "openai"}
		openai.Respond = func(req llm.Request) (llm.Response, error) {
			if req.Model == cheapModel {
				return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "The provided model identifier is invalid.", nil, nil)
			}
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("fallback-ok"),
				Usage:    llm.Usage{InputTokens: 12, OutputTokens: 4, TotalTokens: 16},
			}, nil
		}

		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(openai),
			Profile: staticProfile(profile),
		})

		first := caller.Query(context.Background(), singlecall.Request{
			Prompt: "classify",
			Model:  "fast",
		})
		if first.Err != nil {
			t.Fatalf("first fast Query error: %v", first.Err)
		}
		if first.Text != "fallback-ok" {
			t.Fatalf("first Text = %q, want fallback-ok", first.Text)
		}
		if first.RequestedRoute != cheapProv+"/"+cheapModel {
			t.Fatalf("first RequestedRoute = %q, want %s/%s", first.RequestedRoute, cheapProv, cheapModel)
		}
		if first.ActualRoute != "openai/gpt-5.2" {
			t.Fatalf("first ActualRoute = %q, want openai/gpt-5.2", first.ActualRoute)
		}

		second := caller.Query(context.Background(), singlecall.Request{
			Prompt: "classify again",
			Model:  "fast",
		})
		if second.Err != nil {
			t.Fatalf("second fast Query error: %v", second.Err)
		}
		if second.ActualRoute != "openai/gpt-5.2" {
			t.Fatalf("second ActualRoute = %q, want openai/gpt-5.2", second.ActualRoute)
		}
		wantModels := []string{cheapModel, "gpt-5.2", "gpt-5.2"}
		if got := openai.Models(); !slices.Equal(got, wantModels) {
			t.Fatalf("models called = %v, want %v (refusal latched)", got, wantModels)
		}
	})

	t.Run("fast succeeds on CheapModelRef when accepted", func(t *testing.T) {
		t.Parallel()
		profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), "anthropic/claude-haiku-4-5-20251001")
		openai := &recordingAdapter{provider: "openai"}
		anthropic := &recordingAdapter{provider: "anthropic"}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(openai, anthropic),
			Profile: staticProfile(profile),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "quick",
			Model:  "fast",
		})
		if res.Err != nil {
			t.Fatalf("fast Query error: %v", res.Err)
		}
		if res.RequestedRoute != "anthropic/claude-haiku-4-5-20251001" || res.ActualRoute != "anthropic/claude-haiku-4-5-20251001" {
			t.Fatalf("routes = (%q, %q), want anthropic/claude-haiku-4-5-20251001", res.RequestedRoute, res.ActualRoute)
		}
		if len(openai.Requests()) != 0 {
			t.Fatalf("openai should not be called when fast route succeeds")
		}
	})
}

func TestCallerAllowlistZeroToolsAndClamping(t *testing.T) {
	t.Parallel()

	profile := provider.NewOpenAIProfile("gpt-5.2")
	if !profile.SupportsWebSearch() {
		t.Fatal("fixture precondition failed: openai/gpt-5.2 must have SupportsWebSearch() == true")
	}

	// Build a custom low-max-output profile for route max-output clamping.
	lowCapRes := profile.Resolved()
	lowCapMax := 2048
	lowCapRes.Caps.MaxOutputTokens = &lowCapMax
	lowCapRes.Caps.EffortValues = []string{"low", "medium"}
	lowCapProfile := provider.FromResolved(lowCapRes, profile.Registry())

	openai := &recordingAdapter{provider: "openai"}
	caller := singlecall.New(singlecall.Config{
		Client:  clientWith(openai),
		Profile: staticProfile(profile),
	})

	res := caller.Query(context.Background(), singlecall.Request{
		System:          "be brief",
		Prompt:          "hello",
		MaxTokens:       99_999,
		ReasoningEffort: "high",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ok": map[string]any{"type": "boolean"},
			},
			"required": []string{"ok"},
		},
	})
	// Response is "ok" which fails JSON parse, but outbound request must already satisfy the allowlist.
	if _, ok := errors.AsType[*singlecall.SchemaValidationError](res.Err); !ok {
		t.Fatalf("expected SchemaValidationError for non-JSON reply, got %v", res.Err)
	}

	reqs := openai.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	got := reqs[0]
	if got.Tools != nil {
		t.Fatalf("Tools = %#v, want nil", got.Tools)
	}
	if got.ToolChoice != nil {
		t.Fatalf("ToolChoice = %#v, want nil", got.ToolChoice)
	}
	if got.WebSearch {
		t.Fatal("WebSearch = true, want false")
	}
	if !got.RequireNoTools {
		t.Fatal("RequireNoTools = false, want true")
	}
	if got.PreviousResponseID != "" || got.ConversationID != "" {
		t.Fatalf("continuation anchors must be empty, got prev=%q conv=%q", got.PreviousResponseID, got.ConversationID)
	}
	if len(got.Messages) != 2 || got.Messages[0].Role != llm.RoleSystem || got.Messages[1].Role != llm.RoleUser {
		t.Fatalf("Messages = %#v, want [system, user] with zero session history", got.Messages)
	}
	if got.MaxTokens == nil || *got.MaxTokens != singlecall.MaxOutputTokensCap {
		t.Fatalf("MaxTokens = %v, want %d", got.MaxTokens, singlecall.MaxOutputTokensCap)
	}
	if got.ResponseFormat == nil || got.ResponseFormat.Type != "json_schema" || !got.ResponseFormat.NegotiateStrict {
		t.Fatalf("ResponseFormat = %#v, want json_schema with NegotiateStrict=true", got.ResponseFormat)
	}

	// Verify clamping against route max output and effort ladder.
	openaiLow := &recordingAdapter{provider: "openai"}
	lowCaller := singlecall.New(singlecall.Config{
		Client:  clientWith(openaiLow),
		Profile: staticProfile(lowCapProfile),
	})
	lowRes := lowCaller.Query(context.Background(), singlecall.Request{
		Prompt:          "hello",
		MaxTokens:       10_000,
		ReasoningEffort: "xhigh",
	})
	if lowRes.Err != nil {
		t.Fatalf("lowCaller Query error: %v", lowRes.Err)
	}
	lowReq := openaiLow.Requests()[0]
	if lowReq.MaxTokens == nil || *lowReq.MaxTokens != lowCapMax {
		t.Fatalf("lowCap MaxTokens = %v, want %d", lowReq.MaxTokens, lowCapMax)
	}
	if lowReq.ReasoningEffort == nil || *lowReq.ReasoningEffort != "medium" {
		t.Fatalf("lowCap ReasoningEffort = %v, want medium", lowReq.ReasoningEffort)
	}
	if len(lowReq.Messages) != 1 || lowReq.Messages[0].Role != llm.RoleUser {
		t.Fatalf("Messages without System = %#v, want single user message", lowReq.Messages)
	}

	// Verify caller-supplied MaxTokens below both MaxOutputTokensCap and route max output is preserved verbatim.
	floorRes := lowCaller.Query(context.Background(), singlecall.Request{
		Prompt:    "hello",
		MaxTokens: 500,
	})
	if floorRes.Err != nil {
		t.Fatalf("floor Query error: %v", floorRes.Err)
	}
	floorReq := openaiLow.Requests()[1]
	if floorReq.MaxTokens == nil || *floorReq.MaxTokens != 500 {
		t.Fatalf("floor MaxTokens = %v, want 500", floorReq.MaxTokens)
	}
}

func TestCallerDetachesAPIAttemptGroupPerConcurrentQuery(t *testing.T) {
	t.Parallel()

	const workers = 8
	sink := &recordingSink{}
	adapter := &recordingAdapter{
		provider: "openai",
		respond: func(ctx context.Context, req llm.Request) (llm.Response, error) {
			attempt := llm.BeginAPIAttempt(ctx, llm.APIAttemptMeta{
				ProviderInstance: "openai",
				RequestModel:     req.Model,
				StartedAt:        time.Now().UTC(),
			})
			resp := llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("done"),
			}
			attempt.Complete(llm.APIAttemptResult{
				Response:   &resp,
				Outcome:    apilog.AttemptSuccess,
				FinishedAt: time.Now().UTC(),
			})
			return resp, nil
		},
	}

	caller := singlecall.New(singlecall.Config{
		Client:  clientWith(adapter),
		Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
	})

	parentGroup := llm.NewAPIAttemptGroup("ag_parent_turn")
	parentCtx := llm.WithAPIAttemptSink(llm.WithAPIAttemptGroup(context.Background(), parentGroup), sink)

	start := make(chan struct{})
	results := make([]singlecall.Result, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			results[i] = caller.Query(parentCtx, singlecall.Request{
				Prompt:  fmt.Sprintf("item-%d", i),
				QueryID: fmt.Sprintf("q-%d", i),
			})
		})
	}
	close(start)
	wg.Wait()

	seenIDs := make(map[string]struct{}, workers)
	for i, res := range results {
		if res.Err != nil {
			t.Fatalf("worker %d error: %v", i, res.Err)
		}
		if res.AttemptGroupID == "" {
			t.Fatalf("worker %d returned empty AttemptGroupID", i)
		}
		if res.AttemptGroupID == parentGroup.ID {
			t.Fatalf("worker %d reused parent AttemptGroupID %q", i, parentGroup.ID)
		}
		if _, dup := seenIDs[res.AttemptGroupID]; dup {
			t.Fatalf("duplicate AttemptGroupID %q across concurrent queries", res.AttemptGroupID)
		}
		seenIDs[res.AttemptGroupID] = struct{}{}
	}

	if len(sink.attempts) != workers {
		t.Fatalf("recorded attempts = %d, want %d", len(sink.attempts), workers)
	}
	for _, rec := range sink.attempts {
		if rec.AttemptGroupID == parentGroup.ID {
			t.Fatalf("attempt leaked onto parent group %q", parentGroup.ID)
		}
		if _, ok := seenIDs[rec.AttemptGroupID]; !ok {
			t.Fatalf("attempt recorded unknown group %q", rec.AttemptGroupID)
		}
	}
	if len(sink.settlements) != workers {
		t.Fatalf("recorded settlements = %d, want %d", len(sink.settlements), workers)
	}
	for _, st := range sink.settlements {
		if st.AttemptGroupID == parentGroup.ID {
			t.Fatalf("settlement leaked onto parent group %q", parentGroup.ID)
		}
		if _, ok := seenIDs[st.AttemptGroupID]; !ok {
			t.Fatalf("settlement recorded unknown group %q", st.AttemptGroupID)
		}
	}
}

func TestCallerSchemaValidation(t *testing.T) {
	t.Parallel()

	okSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"ok": map[string]any{"type": "boolean"},
		},
		"required": []any{"ok"},
	}

	t.Run("fenced json parses and validates into Data", func(t *testing.T) {
		t.Parallel()
		adapter := &recordingAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant("```json\n{\"ok\":true}\n```"),
					Usage:    llm.Usage{InputTokens: 20, OutputTokens: 10, TotalTokens: 30},
				}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "return json",
			Schema: okSchema,
		})
		if res.Err != nil {
			t.Fatalf("Query error: %v", res.Err)
		}
		want := map[string]any{"ok": true}
		if !reflect.DeepEqual(res.Data, want) {
			t.Fatalf("Data = %#v, want %#v", res.Data, want)
		}
		if res.Usage.InputTokens != 20 || res.Usage.OutputTokens != 10 || res.Usage.TotalTokens != 30 {
			t.Fatalf("Usage = %+v, want 20/10/30", res.Usage)
		}
	})

	t.Run("invalid json returns SchemaValidationError and preserves billed Usage", func(t *testing.T) {
		t.Parallel()
		adapter := &recordingAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant("not valid json"),
					Usage:    llm.Usage{InputTokens: 45, OutputTokens: 15, TotalTokens: 60},
				}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "return json",
			Schema: okSchema,
		})
		if _, ok := errors.AsType[*singlecall.SchemaValidationError](res.Err); !ok {
			t.Fatalf("Err = %v, want *singlecall.SchemaValidationError", res.Err)
		}
		if res.Data != nil {
			t.Fatalf("Data = %#v, want nil on validation failure", res.Data)
		}
		if res.Usage.InputTokens != 45 || res.Usage.OutputTokens != 15 || res.Usage.TotalTokens != 60 {
			t.Fatalf("Usage = %+v, want preserved billed usage 45/15/60", res.Usage)
		}
	})

	t.Run("schema mismatch returns SchemaValidationError and preserves billed Usage", func(t *testing.T) {
		t.Parallel()
		adapter := &recordingAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"ok":"not-a-bool"}`),
					Usage:    llm.Usage{InputTokens: 33, OutputTokens: 7, TotalTokens: 40},
				}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "return json",
			Schema: okSchema,
		})
		if _, ok := errors.AsType[*singlecall.SchemaValidationError](res.Err); !ok {
			t.Fatalf("Err = %v, want *singlecall.SchemaValidationError", res.Err)
		}
		if res.Data != nil {
			t.Fatalf("Data = %#v, want nil on schema mismatch", res.Data)
		}
		if res.Usage.TotalTokens != 40 {
			t.Fatalf("Usage = %+v, want TotalTokens=40", res.Usage)
		}
	})

	t.Run("validation failures return SchemaValidationError and preserve billed Usage", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name               string
			reply              string
			input, output, all int
		}{
			{name: "invalid json", reply: "not valid json", input: 45, output: 15, all: 60},
			{name: "schema mismatch", reply: `{"ok":"not-a-bool"}`, input: 33, output: 7, all: 40},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				adapter := &recordingAdapter{
					provider: "openai",
					respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
						return llm.Response{
							Provider: "openai",
							Model:    req.Model,
							Message:  llm.Assistant(tc.reply),
							Usage:    llm.Usage{InputTokens: tc.input, OutputTokens: tc.output, TotalTokens: tc.all},
						}, nil
					},
				}
				res := newCaller(provider.NewOpenAIProfile("gpt-5.2"), adapter).Query(context.Background(), singlecall.Request{
					Prompt: "return json",
					Schema: okSchema,
				})
				if _, ok := errors.AsType[*singlecall.SchemaValidationError](res.Err); !ok {
					t.Fatalf("Err = %v, want *singlecall.SchemaValidationError", res.Err)
				}
				if res.Data != nil {
					t.Fatalf("Data = %#v, want nil on validation failure", res.Data)
				}
				if res.Usage.InputTokens != tc.input || res.Usage.OutputTokens != tc.output || res.Usage.TotalTokens != tc.all {
					t.Fatalf("Usage = %+v, want preserved billed usage %d/%d/%d", res.Usage, tc.input, tc.output, tc.all)
				}
			})
		}
	})

	t.Run("external file ref schema fails before any provider call", func(t *testing.T) {
		t.Parallel()
		adapter := &recordingAdapter{provider: "openai"}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "return json",
			Schema: map[string]any{"$ref": "file:///etc/passwd"},
		})
		if _, ok := errors.AsType[*singlecall.SchemaValidationError](res.Err); !ok {
			t.Fatalf("Err = %v, want *singlecall.SchemaValidationError", res.Err)
		}
		if !errors.Is(res.Err, llm.ErrExternalSchemaRef) {
			t.Fatalf("Err = %v, want wrapped llm.ErrExternalSchemaRef", res.Err)
		}
		if len(adapter.Requests()) != 0 {
			t.Fatalf("provider received %d requests, want 0", len(adapter.Requests()))
		}
	})

	t.Run("fence stripping edge cases", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name   string
			reply  string
			wantOK bool
		}{
			{name: "bare fence", reply: "```\n{\"ok\":true}\n```", wantOK: true},
			{name: "uppercase JSON fence with CRLF", reply: "```JSON\r\n{\"ok\":true}\r\n```", wantOK: true},
			{name: "trailing prose rejected", reply: "```json\n{\"ok\":true}\n```\nextra", wantOK: false},
			{name: "multiple fences rejected", reply: "```json\n{\"ok\":true}\n```\n```json\n{\"ok\":false}\n```", wantOK: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				adapter := &recordingAdapter{
					provider: "openai",
					respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
						return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant(tc.reply)}, nil
					},
				}
				caller := singlecall.New(singlecall.Config{
					Client:  clientWith(adapter),
					Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
				})
				res := caller.Query(context.Background(), singlecall.Request{Prompt: "json", Schema: okSchema})
				if tc.wantOK {
					if res.Err != nil {
						t.Fatalf("expected valid JSON, got error: %v", res.Err)
					}
					if !reflect.DeepEqual(res.Data, map[string]any{"ok": true}) {
						t.Fatalf("Data = %#v, want {ok:true}", res.Data)
					}
					return
				}
				if _, ok := errors.AsType[*singlecall.SchemaValidationError](res.Err); !ok {
					t.Fatalf("expected *SchemaValidationError, got %v", res.Err)
				}
			})
		}
	})
}

func TestCallerNonReasoningRouteOmitsEffort(t *testing.T) {
	t.Parallel()

	base := provider.NewOpenAIProfile("gpt-5.2")
	noReasonRes := base.Resolved()
	disabled := false
	noReasonRes.Caps.Reasoning = &disabled
	noReasonRes.Caps.EffortValues = nil
	noReasonProfile := provider.FromResolved(noReasonRes, base.Registry())

	adapter := &recordingAdapter{provider: "openai"}
	caller := singlecall.New(singlecall.Config{
		Client:  clientWith(adapter),
		Profile: staticProfile(noReasonProfile),
	})

	res := caller.Query(context.Background(), singlecall.Request{
		Prompt:          "hello",
		ReasoningEffort: "high",
	})
	if res.Err != nil {
		t.Fatalf("Query error: %v", res.Err)
	}
	if req := adapter.Requests()[0]; req.ReasoningEffort != nil {
		t.Fatalf("ReasoningEffort = %v, want nil on non-reasoning route", *req.ReasoningEffort)
	}
}

func TestCallerDefaultLowEffortWithoutUpscaling(t *testing.T) {
	t.Parallel()

	makeProfile := func(reasoning bool, levels []string) *provider.Profile {
		base := provider.NewOpenAIProfile("custom-effort-probe")
		res := base.Resolved()
		res.Caps.Reasoning = &reasoning
		res.Caps.EffortValues = levels
		return provider.FromResolved(res, base.Registry())
	}

	cases := []struct {
		name      string
		reasoning bool
		levels    []string
		explicit  string
		want      string // "" means nil
	}{
		{name: "picks low when supported", reasoning: true, levels: []string{"low", "medium", "high"}, want: "low"},
		{name: "falls back to minimal when low absent", reasoning: true, levels: []string{"minimal", "medium", "high"}, want: "minimal"},
		{name: "omits effort instead of rounding up to medium", reasoning: true, levels: []string{"medium", "high"}, want: ""},
		{name: "picks low when reasoning route lists no ladder", reasoning: true, levels: nil, want: "low"},
		{name: "omits effort on non-reasoning route", reasoning: false, levels: nil, want: ""},
		{name: "explicit effort overrides DefaultLowEffort", reasoning: true, levels: []string{"low", "medium", "high"}, explicit: "high", want: "high"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := &recordingAdapter{provider: "openai"}
			caller := singlecall.New(singlecall.Config{
				Client:  clientWith(adapter),
				Profile: staticProfile(makeProfile(tc.reasoning, tc.levels)),
			})
			res := caller.Query(context.Background(), singlecall.Request{
				Prompt:           "classify",
				ReasoningEffort:  tc.explicit,
				DefaultLowEffort: tc.explicit == "",
			})
			if res.Err != nil {
				t.Fatalf("Query error: %v", res.Err)
			}
			got := adapter.Requests()[0].ReasoningEffort
			if tc.want == "" {
				if got != nil {
					t.Fatalf("ReasoningEffort = %q, want nil", *got)
				}
				return
			}
			if got == nil || *got != tc.want {
				gotStr := "<nil>"
				if got != nil {
					gotStr = *got
				}
				t.Fatalf("ReasoningEffort = %q, want %q", gotStr, tc.want)
			}
		})
	}
}

func TestCallerScalarSchemaOnJSONObjectFallbackRoute(t *testing.T) {
	t.Parallel()

	res, err := llm.EmbeddedRegistry().Resolve("moonshotai/kimi-k3")
	if err != nil {
		t.Fatalf("resolve moonshotai/kimi-k3: %v", err)
	}
	profile := provider.FromResolved(res, llm.EmbeddedRegistry())

	firstSystemText := func(t *testing.T, req llm.Request) string {
		t.Helper()
		for _, msg := range req.Messages {
			if msg.Role == llm.RoleSystem {
				return msg.Text()
			}
		}
		t.Fatalf("request has no system message: %#v", req.Messages)
		return ""
	}

	t.Run("boolean schema omits response_format and carries the schema in the system prompt", func(t *testing.T) {
		t.Parallel()
		adapter := &chatBodyAdapter{
			provider: "moonshotai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{Provider: "moonshotai", Model: req.Model, Message: llm.Assistant("true")}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(profile),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "answer yes or no",
			Schema: map[string]any{"type": "boolean"},
		})
		if res.Err != nil {
			t.Fatalf("Query error: %v", res.Err)
		}
		if res.Data != true {
			t.Fatalf("Data = %#v, want true", res.Data)
		}
		reqs := adapter.Requests()
		if len(reqs) != 1 {
			t.Fatalf("requests = %d, want 1", len(reqs))
		}
		if reqs[0].ResponseFormat != nil {
			t.Fatalf("ResponseFormat = %#v, want nil on a json_object fallback route with a scalar schema", reqs[0].ResponseFormat)
		}
		if system := firstSystemText(t, reqs[0]); !strings.Contains(system, `"boolean"`) {
			t.Fatalf("system prompt lost the JSON schema: %q", system)
		}
		if bodies := adapter.Bodies(); len(bodies) != 1 {
			t.Fatalf("built bodies = %d, want 1", len(bodies))
		}
	})

	t.Run("string enum schema repairs one invalid reply with response_format still omitted", func(t *testing.T) {
		t.Parallel()
		var calls int
		adapter := &chatBodyAdapter{
			provider: "moonshotai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				calls++
				if calls == 1 {
					return llm.Response{Provider: "moonshotai", Model: req.Model, Message: llm.Assistant("not-json")}, nil
				}
				return llm.Response{Provider: "moonshotai", Model: req.Model, Message: llm.Assistant(`"a"`)}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(profile),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt:           "pick one",
			Schema:           map[string]any{"type": "string", "enum": []any{"a", "b"}},
			MaxSchemaRepairs: 1,
		})
		if res.Err != nil {
			t.Fatalf("Query error: %v", res.Err)
		}
		if res.Data != "a" {
			t.Fatalf("Data = %#v, want %q", res.Data, "a")
		}
		reqs := adapter.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2 (query plus one repair)", len(reqs))
		}
		for i, req := range reqs {
			if req.ResponseFormat != nil {
				t.Fatalf("request %d ResponseFormat = %#v, want nil", i, req.ResponseFormat)
			}
			if system := firstSystemText(t, req); !strings.Contains(system, `"enum"`) {
				t.Fatalf("request %d system prompt lost the JSON schema: %q", i, system)
			}
		}
	})

	t.Run("object schema keeps native json_schema so the adapter's json_object fallback still applies", func(t *testing.T) {
		t.Parallel()
		adapter := &chatBodyAdapter{
			provider: "moonshotai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{Provider: "moonshotai", Model: req.Model, Message: llm.Assistant(`{"ok":true}`)}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(profile),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "return an object",
			Schema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required":             []any{"ok"},
			},
		})
		if res.Err != nil {
			t.Fatalf("Query error: %v", res.Err)
		}
		reqs := adapter.Requests()
		if len(reqs) != 1 {
			t.Fatalf("requests = %d, want 1", len(reqs))
		}
		if reqs[0].ResponseFormat == nil || reqs[0].ResponseFormat.Type != "json_schema" {
			t.Fatalf("ResponseFormat = %#v, want json_schema preserved", reqs[0].ResponseFormat)
		}
		bodies := adapter.Bodies()
		if len(bodies) != 1 {
			t.Fatalf("built bodies = %d, want 1", len(bodies))
		}
		format, _ := bodies[0]["response_format"].(map[string]any)
		if format["type"] != "json_object" {
			t.Fatalf("wire response_format = %#v, want the json_object fallback", format)
		}
	})

	t.Run("scalar schema on a native structured-output route keeps json_schema", func(t *testing.T) {
		t.Parallel()
		adapter := &recordingAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant("true")}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "answer yes or no",
			Schema: map[string]any{"type": "boolean"},
		})
		if res.Err != nil {
			t.Fatalf("Query error: %v", res.Err)
		}
		reqs := adapter.Requests()
		if len(reqs) != 1 {
			t.Fatalf("requests = %d, want 1", len(reqs))
		}
		if reqs[0].ResponseFormat == nil || reqs[0].ResponseFormat.Type != "json_schema" {
			t.Fatalf("ResponseFormat = %#v, want json_schema on a native structured-output route", reqs[0].ResponseFormat)
		}
	})

	t.Run("root compatibility follows refs, unions, and object-allowing types", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name       string
			schema     map[string]any
			reply      string
			wantFormat bool
		}{
			{
				name: "local ref to a scalar definition omits",
				schema: map[string]any{
					"$ref":  "#/$defs/flag",
					"$defs": map[string]any{"flag": map[string]any{"type": "boolean"}},
				},
				reply:      "true",
				wantFormat: false,
			},
			{
				name:       "scalar union omits",
				schema:     map[string]any{"anyOf": []any{map[string]any{"type": "boolean"}, map[string]any{"type": "string"}}},
				reply:      "true",
				wantFormat: false,
			},
			{
				name:       "object-or-null type keeps schema",
				schema:     map[string]any{"type": []any{"object", "null"}},
				reply:      "{}",
				wantFormat: true,
			},
			{
				name:       "union with an object branch keeps schema",
				schema:     map[string]any{"anyOf": []any{map[string]any{"type": "object"}, map[string]any{"type": "string"}}},
				reply:      "{}",
				wantFormat: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				adapter := &chatBodyAdapter{
					provider: "moonshotai",
					respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
						return llm.Response{Provider: "moonshotai", Model: req.Model, Message: llm.Assistant(tc.reply)}, nil
					},
				}
				caller := singlecall.New(singlecall.Config{
					Client:  clientWith(adapter),
					Profile: staticProfile(profile),
				})
				res := caller.Query(context.Background(), singlecall.Request{
					Prompt: "answer",
					Schema: tc.schema,
				})
				if res.Err != nil {
					t.Fatalf("Query error: %v", res.Err)
				}
				reqs := adapter.Requests()
				if len(reqs) != 1 {
					t.Fatalf("requests = %d, want 1", len(reqs))
				}
				if gotFormat := reqs[0].ResponseFormat != nil; gotFormat != tc.wantFormat {
					t.Fatalf("ResponseFormat present = %v, want %v (%#v)", gotFormat, tc.wantFormat, reqs[0].ResponseFormat)
				}
			})
		}
	})

	t.Run("responses route without structured output carries a scalar schema in the system prompt", func(t *testing.T) {
		t.Parallel()
		routeRes, err := llm.EmbeddedRegistry().Resolve("openai/gpt-5.4-pro")
		if err != nil {
			t.Fatalf("resolve openai/gpt-5.4-pro: %v", err)
		}
		if routeRes.Protocol != registry.ProtocolOpenAIResponses {
			t.Fatalf("openai/gpt-5.4-pro protocol = %q, want %q", routeRes.Protocol, registry.ProtocolOpenAIResponses)
		}
		adapter := &responsesBodyAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant("true")}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.FromResolved(routeRes, llm.EmbeddedRegistry())),
		})

		schema := map[string]any{"type": "boolean"}
		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "answer yes or no",
			Schema: schema,
		})
		if res.Err != nil {
			t.Fatalf("Query error: %v", res.Err)
		}
		if res.Data != true {
			t.Fatalf("Data = %#v, want true", res.Data)
		}
		reqs := adapter.Requests()
		if len(reqs) != 1 {
			t.Fatalf("requests = %d, want 1", len(reqs))
		}
		if reqs[0].ResponseFormat != nil {
			t.Fatalf("ResponseFormat = %#v, want nil on a Responses json_object fallback route with a scalar schema", reqs[0].ResponseFormat)
		}
		rawSchema, err := json.Marshal(schema)
		if err != nil {
			t.Fatalf("marshal schema: %v", err)
		}
		if system := firstSystemText(t, reqs[0]); !strings.Contains(system, string(rawSchema)) {
			t.Fatalf("system prompt does not carry the JSON schema %s: %q", rawSchema, system)
		}
		bodies := adapter.Bodies()
		if len(bodies) != 1 {
			t.Fatalf("built bodies = %d, want 1", len(bodies))
		}
		if _, ok := bodies[0]["text"]; ok {
			t.Fatalf("wire body carries a text format for an omitted response_format: %#v", bodies[0]["text"])
		}
	})

	t.Run("responses route without structured output keeps json_schema for object schemas", func(t *testing.T) {
		t.Parallel()
		routeRes, err := llm.EmbeddedRegistry().Resolve("openai/gpt-5.4-pro")
		if err != nil {
			t.Fatalf("resolve openai/gpt-5.4-pro: %v", err)
		}
		adapter := &responsesBodyAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant(`{"ok":true}`)}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.FromResolved(routeRes, llm.EmbeddedRegistry())),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "return an object",
			Schema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required":             []any{"ok"},
			},
		})
		if res.Err != nil {
			t.Fatalf("Query error: %v", res.Err)
		}
		reqs := adapter.Requests()
		if len(reqs) != 1 {
			t.Fatalf("requests = %d, want 1", len(reqs))
		}
		if reqs[0].ResponseFormat == nil || reqs[0].ResponseFormat.Type != "json_schema" {
			t.Fatalf("ResponseFormat = %#v, want json_schema preserved", reqs[0].ResponseFormat)
		}
		bodies := adapter.Bodies()
		if len(bodies) != 1 {
			t.Fatalf("built bodies = %d, want 1", len(bodies))
		}
		text, _ := bodies[0]["text"].(map[string]any)
		format, _ := text["format"].(map[string]any)
		if format["type"] != "json_object" {
			t.Fatalf("wire text.format = %#v, want the json_object fallback", format)
		}
	})

	t.Run("native responses structured-output route keeps json_schema for scalar schemas", func(t *testing.T) {
		t.Parallel()
		routeRes, err := llm.EmbeddedRegistry().Resolve("openai/gpt-5.2")
		if err != nil {
			t.Fatalf("resolve openai/gpt-5.2: %v", err)
		}
		adapter := &responsesBodyAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant("true")}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.FromResolved(routeRes, llm.EmbeddedRegistry())),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "answer yes or no",
			Schema: map[string]any{"type": "boolean"},
		})
		if res.Err != nil {
			t.Fatalf("Query error: %v", res.Err)
		}
		reqs := adapter.Requests()
		if len(reqs) != 1 {
			t.Fatalf("requests = %d, want 1", len(reqs))
		}
		if reqs[0].ResponseFormat == nil || reqs[0].ResponseFormat.Type != "json_schema" {
			t.Fatalf("ResponseFormat = %#v, want json_schema on a native structured-output Responses route", reqs[0].ResponseFormat)
		}
		bodies := adapter.Bodies()
		if len(bodies) != 1 {
			t.Fatalf("built bodies = %d, want 1", len(bodies))
		}
		text, _ := bodies[0]["text"].(map[string]any)
		format, _ := text["format"].(map[string]any)
		if format["type"] != "json_schema" {
			t.Fatalf("wire text.format = %#v, want json_schema", format)
		}
	})
}

func TestCallerOutputTruncation(t *testing.T) {
	t.Parallel()

	t.Run("text-only completion reports truncation with its partial text and billed usage", func(t *testing.T) {
		t.Parallel()
		adapter := &recordingAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant("partial answer"),
					Finish:   llm.FinishReason{Reason: llm.FinishReasonLength},
					Usage:    llm.Usage{InputTokens: 30, OutputTokens: 4, TotalTokens: 34},
				}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})

		res := caller.Query(context.Background(), singlecall.Request{Prompt: "write an essay"})
		if !errors.Is(res.Err, singlecall.ErrOutputTruncated) {
			t.Fatalf("Err = %v, want singlecall.ErrOutputTruncated", res.Err)
		}
		if res.Text != "partial answer" {
			t.Fatalf("Text = %q, want the partial reply", res.Text)
		}
		if res.Usage.InputTokens != 30 || res.Usage.OutputTokens != 4 || res.Usage.TotalTokens != 34 {
			t.Fatalf("Usage = %+v, want billed 30/4/34", res.Usage)
		}
		if res.ActualRoute != "openai/gpt-5.2" || res.AttemptGroupID == "" {
			t.Fatalf("route provenance = (%q, %q), want openai/gpt-5.2 and a group id", res.ActualRoute, res.AttemptGroupID)
		}
	})

	t.Run("schema completion still repairs a truncated reply", func(t *testing.T) {
		t.Parallel()
		var calls int
		adapter := &recordingAdapter{
			provider: "openai",
			respond: func(_ context.Context, req llm.Request) (llm.Response, error) {
				calls++
				if calls == 1 {
					return llm.Response{
						Provider: "openai",
						Model:    req.Model,
						Message:  llm.Assistant(`{"score":`),
						Finish:   llm.FinishReason{Reason: llm.FinishReasonLength},
						Usage:    llm.Usage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12},
					}, nil
				}
				return llm.Response{
					Provider: "openai",
					Model:    req.Model,
					Message:  llm.Assistant(`{"score":7}`),
					Usage:    llm.Usage{InputTokens: 12, OutputTokens: 4, TotalTokens: 16},
				}, nil
			},
		}
		caller := singlecall.New(singlecall.Config{
			Client:  clientWith(adapter),
			Profile: staticProfile(provider.NewOpenAIProfile("gpt-5.2")),
		})

		res := caller.Query(context.Background(), singlecall.Request{
			Prompt: "return a score",
			Schema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"score": map[string]any{"type": "integer"}},
				"required":             []any{"score"},
			},
			MaxSchemaRepairs: 1,
		})
		if res.Err != nil {
			t.Fatalf("Query error = %v, want the repaired schema reply", res.Err)
		}
		data, ok := res.Data.(map[string]any)
		if !ok || data["score"] != float64(7) {
			t.Fatalf("Data = %#v, want repaired {score:7}", res.Data)
		}
		if calls != 2 {
			t.Fatalf("outbound calls = %d, want 2 (query plus repair)", calls)
		}
		if res.Usage.InputTokens != 22 || res.Usage.OutputTokens != 6 || res.Usage.TotalTokens != 28 {
			t.Fatalf("Usage = %+v, want both attempts summed to 22/6/28", res.Usage)
		}
	})
}
