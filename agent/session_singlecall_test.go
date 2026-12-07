package agent

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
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

	// A second fast call must reuse Session.cheap's refusal latch and skip cheapModel.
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
