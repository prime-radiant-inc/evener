package singlecall_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	apilog "primeradiant.com/evener/llm/apilog"
)

type recordingAdapter struct {
	provider string
	respond  func(ctx context.Context, req llm.Request) (llm.Response, error)

	mu       sync.Mutex
	requests []llm.Request
}

func staticProfile(p *provider.Profile) func() *provider.Profile {
	return func() *provider.Profile { return p }
}

func (a *recordingAdapter) Name() string { return a.provider }

func (a *recordingAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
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

func clientWith(adapters ...llm.ProviderAdapter) *llm.Client {
	c := llm.NewClient()
	for _, a := range adapters {
		c.Register(a)
	}
	return c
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
		caller := singlecall.New(singlecall.Config{
			Client:       clientWith(openai, anthropic),
			Profile:      staticProfile(profile),
			DefaultModel: "gpt-4.1-mini",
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
