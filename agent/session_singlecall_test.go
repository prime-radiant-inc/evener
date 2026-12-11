package agent

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestCompleteSingleShot_UsageAccountingAndPressureIsolation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	openai := newFakeAdapter(
		"openai",
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("```json\n{\"ok\":true}\n```"),
				Usage:    llm.Usage{InputTokens: 100, OutputTokens: 25, TotalTokens: 125},
			}
		},
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("not-json-reply"),
				Usage:    llm.Usage{InputTokens: 80, OutputTokens: 15, TotalTokens: 95},
			}
		},
	)

	client := llm.NewClient()
	client.Register(openai)
	profile := NewOpenAIProfile("gpt-5.2")
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	// Seed history and an exact input measurement on contextMgr to verify
	// CompleteSingleShot sends zero history and never perturbs RecordInputTokensFor.
	sess.mu.Lock()
	sess.history = append(sess.history, schema.NewTurn(schema.TurnUserInput, llm.User("prior session turn")))
	sess.mu.Unlock()
	if !sess.contextMgr.RecordInputTokensFor(profile, 4242, 1, "") {
		t.Fatal("failed to seed RecordInputTokensFor")
	}
	beforeMetrics, beforePct := sess.contextMgr.EstimateStatus(sess.history, 0)

	okSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"ok": map[string]any{"type": "boolean"},
		},
		"required": []any{"ok"},
	}

	res1 := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "first query",
		Schema: okSchema,
	})
	if res1.Err != nil {
		t.Fatalf("res1 error: %v", res1.Err)
	}
	if !reflect.DeepEqual(res1.Data, map[string]any{"ok": true}) {
		t.Fatalf("res1.Data = %#v, want {ok:true}", res1.Data)
	}

	// Second call fails local schema validation, yet must STILL record billed usage.
	res2 := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "second query",
		Schema: okSchema,
	})
	if _, ok := errors.AsType[*singlecall.SchemaValidationError](res2.Err); !ok {
		t.Fatalf("res2.Err = %v, want *singlecall.SchemaValidationError", res2.Err)
	}

	gotUsage := sess.contextMgr.CumulativeUsage()
	if gotUsage.InputTokens != 180 || gotUsage.OutputTokens != 40 || gotUsage.TotalTokens != 220 {
		t.Fatalf("CumulativeUsage = %+v, want Input=180 Output=40 Total=220", gotUsage)
	}
	if gotLast := sess.contextMgr.LastInputTokens(); gotLast != 4242 {
		t.Fatalf("LastInputTokens = %d, want untouched 4242", gotLast)
	}
	afterMetrics, afterPct := sess.contextMgr.EstimateStatus(sess.history, 0)
	if afterMetrics != beforeMetrics || afterPct != beforePct {
		t.Fatalf("EstimateStatus changed: before=(%+v, %v) after=(%+v, %v)", beforeMetrics, beforePct, afterMetrics, afterPct)
	}

	reqs := openai.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	for i, req := range reqs {
		if len(req.Messages) != 1 || req.Messages[0].Role != llm.RoleUser {
			t.Fatalf("req[%d].Messages = %#v, want single user message with zero session history", i, req.Messages)
		}
		if req.Tools != nil || req.ToolChoice != nil || req.WebSearch || !req.RequireNoTools {
			t.Fatalf("req[%d] violated zero-tool allowlist: tools=%v choice=%v web=%v requireNoTools=%v",
				i, req.Tools, req.ToolChoice, req.WebSearch, req.RequireNoTools)
		}
	}
}

func TestCompleteSingleShot_CrossProviderRouting(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	openai := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Provider: "openai", Model: req.Model, Message: llm.Assistant("from-openai")}
	})
	anthropic := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		return llm.Response{
			Provider: "anthropic",
			Model:    req.Model,
			Message:  llm.Assistant("from-anthropic"),
			Usage:    llm.Usage{InputTokens: 11, OutputTokens: 5, TotalTokens: 16},
		}
	})

	client := llm.NewClient()
	client.Register(openai)
	client.Register(anthropic)
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		ResolveProfile: func(ref string) (*provider.Profile, error) { return provider.Resolve(client.Registry(), ref) },
		testOnly:       testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	res := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "cross-provider",
		Model:  "anthropic/claude-haiku-4-5-20251001",
	})
	if res.Err != nil {
		t.Fatalf("CompleteSingleShot cross-provider error: %v", res.Err)
	}
	if res.Text != "from-anthropic" {
		t.Fatalf("Text = %q, want from-anthropic", res.Text)
	}
	if res.ActualRoute != "anthropic/claude-haiku-4-5-20251001" {
		t.Fatalf("ActualRoute = %q, want anthropic/claude-haiku-4-5-20251001", res.ActualRoute)
	}
	if len(openai.Requests()) != 0 {
		t.Fatalf("openai received %d calls, want 0", len(openai.Requests()))
	}
	if got := sess.contextMgr.CumulativeUsage().TotalTokens; got != 16 {
		t.Fatalf("CumulativeUsage.TotalTokens = %d, want 16", got)
	}
}

func TestCompleteSingleShot_FastRouteRefusalFallbackAndUsage(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	profile := NewOpenAIProfile("gpt-5.2")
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
			Message:  llm.Assistant("session-fallback"),
			Usage:    llm.Usage{InputTokens: 14, OutputTokens: 6, TotalTokens: 20},
		}, nil
	}

	client := llm.NewClient()
	client.Register(openai)
	sess, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	drainSessionEvents(sess)

	res := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "fast query",
		Model:  "fast",
	})
	if res.Err != nil {
		t.Fatalf("CompleteSingleShot(fast) error: %v", res.Err)
	}
	if res.RequestedRoute != cheapProv+"/"+cheapModel || res.ActualRoute != "openai/gpt-5.2" {
		t.Fatalf("routes = (%q, %q), want (%s/%s, openai/gpt-5.2)", res.RequestedRoute, res.ActualRoute, cheapProv, cheapModel)
	}
	if got := sess.contextMgr.CumulativeUsage().TotalTokens; got != 20 {
		t.Fatalf("CumulativeUsage.TotalTokens = %d, want 20", got)
	}

	// A second fast call must reuse the shared session auxiliary caller's refusal latch and skip cheapModel.
	res2 := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt: "fast query 2",
		Model:  "fast",
	})
	if res2.Err != nil {
		t.Fatalf("second CompleteSingleShot(fast) error: %v", res2.Err)
	}
	if got, want := openai.Models(), []string{cheapModel, "gpt-5.2", "gpt-5.2"}; !slices.Equal(got, want) {
		t.Fatalf("models called = %v, want %v", got, want)
	}
}

func TestCompleteSingleShot_EmitsSubLMUsageEventIncludingSchemaError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cacheRead1 := 12
	cacheRead2 := 7
	cacheWrite2 := 4
	openai := newFakeAdapter(
		"openai",
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant(`{"ok":true}`),
				Usage:    llm.Usage{InputTokens: 100, OutputTokens: 25, CacheReadTokens: &cacheRead1, TotalTokens: 137},
			}
		},
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("not-json"),
				Usage:    llm.Usage{InputTokens: 80, OutputTokens: 15, CacheReadTokens: &cacheRead2, CacheWriteTokens: &cacheWrite2, TotalTokens: 106},
			}
		},
	)

	client := llm.NewClient()
	client.Register(openai)
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	seen, stop := captureEvents(sess)
	t.Cleanup(stop)

	okSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
		"required":             []any{"ok"},
	}

	res1 := sess.completeSingleShot(tripwireCtx(t), singlecall.Request{
		Prompt:       "first",
		Schema:       okSchema,
		QueryID:      "q-ok",
		CellID:       "cell-1",
		ParentCallID: "outer-1",
	})
	if res1.Err != nil {
		t.Fatalf("res1.Err = %v", res1.Err)
	}
	res2 := sess.completeSingleShot(tripwireCtx(t), singlecall.Request{
		Prompt:       "second",
		Schema:       okSchema,
		QueryID:      "q-bad-schema",
		CellID:       "cell-1",
		ParentCallID: "outer-1",
	})
	if _, ok := errors.AsType[*singlecall.SchemaValidationError](res2.Err); !ok {
		t.Fatalf("res2.Err = %v, want *singlecall.SchemaValidationError", res2.Err)
	}
	stop()

	var subEvents []events.SubLMUsageData
	for _, ev := range *seen {
		if ev.Kind == events.EventSubLMUsage {
			if d, ok := ev.Data.(events.SubLMUsageData); ok {
				subEvents = append(subEvents, d)
			}
		}
	}
	if len(subEvents) != 2 {
		t.Fatalf("EventSubLMUsage count = %d, want 2", len(subEvents))
	}
	if subEvents[0].QueryID != "q-ok" || subEvents[0].OuterCallID != "outer-1" || subEvents[0].CellID != "cell-1" || subEvents[0].Status != "ok" || subEvents[0].Usage.TotalTokens != 137 {
		t.Fatalf("subEvents[0] = %+v", subEvents[0])
	}
	if subEvents[1].QueryID != "q-bad-schema" || subEvents[1].Status != "schema_error" || subEvents[1].Usage.TotalTokens != 106 {
		t.Fatalf("subEvents[1] = %+v", subEvents[1])
	}

	// Verify codeCallsAndUsageFromResults rolls LLMCalls usage onto TurnToolResults
	// and withEntryModel preserves empty Model on TurnToolResults carrying CodeCalls.
	codeCalls, usage, _ := codeCallsAndUsageFromResults([]tool.ExecResult{{
		ToolName: "run_code",
		CallID:   "outer-1",
		CodeCallEvidence: &schema.CodeCallEvidence{
			OuterCallID: "outer-1",
			LLMCalls: []schema.CodeLLMCallRecord{
				{QueryID: "q-ok", InputTokens: 100, OutputTokens: 25, CacheReadTokens: 12, TotalTokens: 137},
				{QueryID: "q-bad-schema", InputTokens: 80, OutputTokens: 15, CacheReadTokens: 7, CacheWriteTokens: 4, TotalTokens: 106},
			},
		},
	}})
	if usage.InputTokens != 180 || usage.OutputTokens != 40 || usage.TotalTokens != 243 ||
		usage.CacheReadTokens == nil || *usage.CacheReadTokens != 19 ||
		usage.CacheWriteTokens == nil || *usage.CacheWriteTokens != 4 {
		t.Fatalf("rolled sub-LM usage = %+v, want in=180 out=40 cr=19 cw=4 total=243", usage)
	}
	turn := sess.withEntryModel(schema.Turn{
		Kind:      schema.TurnToolResults,
		CodeCalls: schema.NewCodeCalls(codeCalls),
		Usage:     usage,
	})
	if turn.Model != "" {
		t.Fatalf("withEntryModel stamped Model=%q on TurnToolResults carrying CodeCalls, want empty", turn.Model)
	}
}

type blockingListModelsProtocol struct {
	id         string
	mu         sync.Mutex
	armBlock   bool
	listedCh   chan struct{}
	canceledCh chan struct{}
	listErrCh  chan error
	once       sync.Once
}

func (p *blockingListModelsProtocol) ID() string            { return p.id }
func (*blockingListModelsProtocol) PrunablePaths() []string { return nil }
func (*blockingListModelsProtocol) BuildBody(llm.Request, registry.Resolved) (map[string]any, error) {
	return map[string]any{}, nil
}
func (*blockingListModelsProtocol) Complete(_ context.Context, req llm.Request, _ registry.Resolved) (llm.Response, error) {
	return llm.Response{Provider: req.Provider, Model: req.Model, Message: llm.Assistant("ok")}, nil
}
func (*blockingListModelsProtocol) Stream(context.Context, llm.Request, registry.Resolved) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (*blockingListModelsProtocol) CountTokens(context.Context, llm.Request, registry.Resolved) (int, error) {
	return 0, llm.ErrInputTokenCountUnsupported
}
func (p *blockingListModelsProtocol) ListModels(ctx context.Context, _ registry.Resolved) ([]registry.Model, error) {
	p.mu.Lock()
	block := p.armBlock
	p.mu.Unlock()
	if !block {
		return []registry.Model{{ID: "gpt-5.6"}}, nil
	}
	p.once.Do(func() { close(p.listedCh) })
	<-ctx.Done()
	if p.listErrCh != nil {
		select {
		case p.listErrCh <- ctx.Err():
		default:
		}
	}
	close(p.canceledCh)
	return nil, ctx.Err()
}

func TestCompleteSingleShot_CancelsLiveModelListingPromptlyOnContextCancel(t *testing.T) {
	const protoID = "test-proto-singlecall-blocking-list"
	proto := &blockingListModelsProtocol{
		id:         protoID,
		listedCh:   make(chan struct{}),
		canceledCh: make(chan struct{}),
		listErrCh:  make(chan error, 1),
	}
	if existing, ok := llm.ProtocolFor(protoID); ok {
		p := existing.(*blockingListModelsProtocol)
		p.mu.Lock()
		p.armBlock = false
		p.listedCh = make(chan struct{})
		p.canceledCh = make(chan struct{})
		p.listErrCh = make(chan error, 1)
		p.once = sync.Once{}
		p.mu.Unlock()
		proto = p
	} else {
		llm.RegisterProtocol(proto)
	}

	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"sc-home":   {Base: "openai-codex", Protocol: protoID},
			"sc-target": {Base: "openai-codex", Protocol: protoID},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name != "sc-home" && inst.Name != "sc-target" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	prof, err := provider.Resolve(r, "sc-home/gpt-5.6")
	if err != nil {
		t.Fatalf("provider.Resolve: %v", err)
	}
	dir := t.TempDir()
	sess, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	proto.mu.Lock()
	proto.armBlock = true
	proto.mu.Unlock()

	callCtx, cancel := context.WithCancel(tripwireCtx(t))
	defer cancel()

	done := make(chan singlecall.Result, 1)
	go func() {
		done <- sess.completeSingleShot(callCtx, singlecall.Request{
			Prompt: "hello",
			Model:  "sc-target/gpt-5.6",
		})
	}()

	hangGuard := tripwireCtx(t)
	select {
	case <-proto.listedCh:
	case <-hangGuard.Done():
		t.Fatal("timed out waiting for ListModels to start")
	}
	cancel()

	select {
	case listErr := <-proto.listErrCh:
		if !errors.Is(listErr, context.Canceled) {
			t.Fatalf("ListModels observed %v, want context.Canceled (not the enumeration deadline)", listErr)
		}
		if errors.Is(listErr, context.DeadlineExceeded) {
			t.Fatalf("ListModels observed %v, want caller cancellation, not context.DeadlineExceeded", listErr)
		}
	case <-hangGuard.Done():
		t.Fatal("ListModels did not observe its context canceled")
	}
	select {
	case <-proto.canceledCh:
	case <-hangGuard.Done():
		t.Fatal("ListModels context was not canceled promptly when cell context canceled")
	}
	res := <-done
	if !errors.Is(res.Err, context.Canceled) {
		t.Fatalf("completeSingleShot err after cancel = %v, want context.Canceled", res.Err)
	}
}
