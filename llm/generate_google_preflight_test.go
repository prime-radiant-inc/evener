package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

type preflightSpyAdapter struct {
	name   string
	called bool
}

func (a *preflightSpyAdapter) Name() string { return a.name }
func (a *preflightSpyAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	a.called = true
	return llm.Response{Message: llm.Assistant("ok"), Finish: llm.FinishReason{Reason: llm.FinishReasonStop}}, nil
}
func (a *preflightSpyAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	a.called = true
	s := llm.NewChanStream(func() {})
	s.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
	s.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
	s.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "ok"})
	s.Send(llm.StreamEvent{Type: llm.StreamEventTextEnd, TextID: "t0"})
	s.Send(llm.StreamEvent{
		Type:         llm.StreamEventFinish,
		FinishReason: &llm.FinishReason{Reason: llm.FinishReasonStop},
		Response:     &llm.Response{Message: llm.Assistant("ok"), Finish: llm.FinishReason{Reason: llm.FinishReasonStop}},
	})
	s.CloseSend()
	return s, nil
}

func newGooglePreflightTestServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"int_ok","model":"gemini-3.8-flash","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func loadGooglePreflightRegistry(t *testing.T, srvURL string, mod func(*registry.Provider)) *registry.Registry {
	t.Helper()
	prov := registry.Provider{
		Base:      "google",
		APIKey:    "test-key",
		Caps:      registry.Caps{WebSearch: new(true)},
		Transport: registry.Transport{BaseURL: srvURL},
	}
	if mod != nil {
		mod(&prov)
	}
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{"google": prov}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	return r
}

func TestGenerateGooglePreflightSkipsCommandCredentialAndIgnoresNilAnchor(t *testing.T) {
	t.Parallel()
	srv, hits := newGooglePreflightTestServer(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "cred-ran")
	cfgPath := filepath.Join(dir, "providers.toml")
	cfg := fmt.Sprintf(
		"[providers.google-cmd]\nbase = \"google\"\nbase_url = %q\napi_key = '''$(sh -c 'printf x >> %q; printf test-key')'''\nweb_search = true\n",
		srv.URL, marker,
	)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithConfigPath(cfgPath),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}

	activeTool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "ping", Parameters: map[string]any{"type": "object"}},
		Execute:    func(context.Context, any) (any, error) { return "pong", nil },
	}
	credRuns := func() int {
		b, err := os.ReadFile(marker)
		if err != nil {
			return 0
		}
		return len(b)
	}

	// 1. Preflight rejection must run the credential command 0 times.
	c := llm.NewClient(llm.WithRegistry(r))
	_, err = llm.Generate(context.Background(), llm.GenerateOptions{
		Client:             c,
		Provider:           "google-cmd",
		Model:              "gemini-3.8-flash",
		Prompt:             new("hi"),
		PreviousResponseID: "int_prev",
		Tools:              []llm.Tool{activeTool},
	})
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok || hits.Load() != 0 {
		t.Fatalf("expected preflight ConfigurationError before dispatch; err=%v hits=%d", err, hits.Load())
	}
	if runs := credRuns(); runs != 0 {
		t.Fatalf("preflight rejection executed credential command %d times, want 0", runs)
	}
	_, err = llm.Generate(context.Background(), llm.GenerateOptions{
		Client:   c,
		Provider: "google-cmd",
		Model:    "gemini-3.8-flash",
		Prompt:   new("search"),
		Tools:    []llm.Tool{activeTool},
		ProviderOptions: map[string]any{
			"google": map[string]any{"tools": []map[string]any{{"type": "google_search"}, {"type": "function", "name": "ping", "parameters": map[string]any{"type": "object"}}}},
		},
	})
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok || hits.Load() != 0 {
		t.Fatalf("expected combined replacement preflight ConfigurationError; err=%v hits=%d", err, hits.Load())
	}
	if runs := credRuns(); runs != 0 {
		t.Fatalf("preflight rejection executed credential command %d times, want 0", runs)
	}

	// 2. Allowed dispatch with nil previous_interaction_id succeeds and runs credential command once.
	_, err = llm.Generate(context.Background(), llm.GenerateOptions{
		Client:   c,
		Provider: "google-cmd",
		Model:    "gemini-3.8-flash",
		Prompt:   new("hi"),
		Tools:    []llm.Tool{activeTool},
		ProviderOptions: map[string]any{
			"google": map[string]any{"previous_interaction_id": nil},
		},
	})
	if err != nil {
		t.Fatalf("nil previous_interaction_id unexpectedly failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("allowed dispatch HTTP hits = %d, want 1", hits.Load())
	}
	if runs := credRuns(); runs != 1 {
		t.Fatalf("allowed dispatch executed credential command %d times, want 1", runs)
	}
}

func TestGenerateGooglePreflightRejectsBeforeTurn1(t *testing.T) {
	t.Parallel()
	srv, hits := newGooglePreflightTestServer(t)
	activeToolExecRan := false
	activeTool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "ping", Parameters: map[string]any{"type": "object"}},
		Execute: func(context.Context, any) (any, error) {
			activeToolExecRan = true
			return "pong", nil
		},
	}
	statefulCaps := func(p *registry.Provider) {
		p.Caps.Fields = map[string]bool{"previous_interaction_id": true}
	}
	providerOption := func(key string, value any) map[string]any {
		return map[string]any{"google": map[string]any{key: value}}
	}
	combinedSlice := []map[string]any{
		{"type": "google_search"},
		{"type": "function", "name": "ping", "description": "d", "parameters": map[string]any{"type": "object"}},
	}
	combinedRaw := json.RawMessage(`[{"type":"google_search"},{"type":"function","name":"ping","description":"d","parameters":{"type":"object"}}]`)
	rawSearchSlice := []map[string]any{
		{"type": json.RawMessage(`"google_search"`)},
		{"type": "function", "name": "ping", "description": "d", "parameters": map[string]any{"type": "object"}},
	}
	rawSearchAny := []any{
		map[string]any{"type": json.RawMessage(`"google_search"`)},
		map[string]any{"type": "function", "name": "ping", "description": "d", "parameters": map[string]any{"type": "object"}},
	}
	cases := []struct {
		name         string
		prompt       string
		stream       bool
		previousID   string
		webSearch    bool
		store        bool
		providerOpts map[string]any
		mod          func(*registry.Provider)
		checkExec    bool
	}{
		{name: "anchored PreviousResponseID rejected before HTTP", prompt: "hi", previousID: "int_prev", checkExec: true},
		{name: "anchored provider_options rejected on StreamGenerate before HTTP", prompt: "hi", stream: true, providerOpts: providerOption("previous_interaction_id", "int_prev")},
		{name: "non-string previous_interaction_id rejected before HTTP", prompt: "hi", providerOpts: providerOption("previous_interaction_id", 123)},
		{name: "combined web_search and active tools rejected before HTTP", prompt: "search and call tool", webSearch: true},
		{name: "combined replacement slice rejected before HTTP", prompt: "search", providerOpts: providerOption("tools", combinedSlice), checkExec: true},
		{name: "combined replacement json.RawMessage rejected before HTTP", prompt: "search", stream: true, providerOpts: providerOption("tools", combinedRaw), checkExec: true},
		{name: "combined replacement in Transport.Body rejected before HTTP", prompt: "search", mod: func(p *registry.Provider) {
			p.Transport.Body = map[string]any{"tools": combinedSlice}
		}},
		{name: "combined replacement []map raw message type rejected before HTTP", prompt: "search", store: true, mod: statefulCaps, providerOpts: providerOption("tools", rawSearchSlice), checkExec: true},
		{name: "combined replacement []any raw message type rejected before HTTP", prompt: "search", store: true, mod: statefulCaps, providerOpts: providerOption("tools", rawSearchAny), checkExec: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := loadGooglePreflightRegistry(t, srv.URL, tc.mod)
			c := llm.NewClient(llm.WithRegistry(r))
			before := hits.Load()
			opts := llm.GenerateOptions{
				Client:             c,
				Provider:           "google",
				Model:              "gemini-3.8-flash",
				Prompt:             new(tc.prompt),
				PreviousResponseID: tc.previousID,
				WebSearch:          tc.webSearch,
				Tools:              []llm.Tool{activeTool},
				ProviderOptions:    tc.providerOpts,
			}
			if tc.store {
				opts.Store = new(true)
			}
			var err error
			if tc.stream {
				_, err = llm.StreamGenerate(context.Background(), opts)
			} else {
				_, err = llm.Generate(context.Background(), opts)
			}
			if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok || hits.Load() != before || (tc.checkExec && activeToolExecRan) {
				t.Fatalf("expected ConfigurationError before Turn 1; err=%v hits=%d exec=%v", err, hits.Load()-before, activeToolExecRan)
			}
		})
	}
}

func TestGenerateGooglePreflightAllows(t *testing.T) {
	t.Parallel()
	srv, hits := newGooglePreflightTestServer(t)
	activeTool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "ping", Parameters: map[string]any{"type": "object"}},
		Execute:    func(context.Context, any) (any, error) { return "pong", nil },
	}
	passiveTool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "ping", Parameters: map[string]any{"type": "object"}},
	}
	statefulCaps := func(p *registry.Provider) {
		p.Caps.Fields = map[string]bool{"previous_interaction_id": true}
	}
	providerOption := func(key string, value any) map[string]any {
		return map[string]any{"google": map[string]any{key: value}}
	}
	zero := 0
	rawSearchSlice := []map[string]any{
		{"type": json.RawMessage(`"google_search"`)},
		{"type": "function", "name": "ping", "description": "d", "parameters": map[string]any{"type": "object"}},
	}
	funcOnly := []map[string]any{{"type": "function", "name": "ping", "description": "d", "parameters": map[string]any{"type": "object"}}}
	rawFuncOnly := []map[string]any{{"type": json.RawMessage(`"function"`), "name": "ping", "description": "d", "parameters": map[string]any{"type": "object"}}}
	cases := []struct {
		name          string
		prompt        string
		mod           func(*registry.Provider)
		provider      string
		stream        bool
		previousID    string
		webSearch     bool
		store         bool
		maxToolRounds *int
		passive       bool
		providerOpts  map[string]any
		override      bool
	}{
		{name: "MaxToolRounds=0 with json.RawMessage combined list", prompt: "search", mod: statefulCaps, store: true, maxToolRounds: &zero, providerOpts: providerOption("tools", rawSearchSlice)},
		{name: "function-only replacement slice", prompt: "hi", webSearch: true, providerOpts: providerOption("tools", funcOnly)},
		{name: "function-only replacement json.RawMessage", prompt: "hi", webSearch: true, providerOpts: providerOption("tools", rawFuncOnly)},
		{name: "MaxToolRounds=0 anchored", prompt: "hi", mod: statefulCaps, previousID: "int_prev", store: true, maxToolRounds: &zero},
		{name: "passive tools", prompt: "hi", mod: statefulCaps, previousID: "int_prev", store: true, passive: true},
		{name: "unanchored function loop", prompt: "hi"},
		{name: "Generate explicit google override", prompt: "hi", provider: "google", previousID: "int_prev", webSearch: true, override: true},
		{name: "StreamGenerate explicit google override", prompt: "hi", provider: "google", stream: true, previousID: "int_prev", webSearch: true, override: true},
		{name: "Generate default-provider google override", prompt: "hi", previousID: "int_prev", webSearch: true, override: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := loadGooglePreflightRegistry(t, srv.URL, tc.mod)
			c := llm.NewClient(llm.WithRegistry(r))
			tool := activeTool
			if tc.passive {
				tool = passiveTool
			}
			var spy *preflightSpyAdapter
			if tc.override {
				spy = &preflightSpyAdapter{name: "google"}
				c.SetDefaultProvider("google")
				c.Register(spy)
			}
			provider := tc.provider
			if provider == "" && !tc.override {
				provider = "google"
			}
			opts := llm.GenerateOptions{
				Client:             c,
				Provider:           provider,
				Model:              "gemini-3.8-flash",
				Prompt:             new(tc.prompt),
				PreviousResponseID: tc.previousID,
				WebSearch:          tc.webSearch,
				Tools:              []llm.Tool{tool},
				ProviderOptions:    tc.providerOpts,
			}
			if tc.store {
				opts.Store = new(true)
			}
			if tc.maxToolRounds != nil {
				opts.MaxToolRounds = tc.maxToolRounds
			}
			before := hits.Load()
			if tc.stream {
				sr, err := llm.StreamGenerate(context.Background(), opts)
				if err != nil {
					t.Fatalf("StreamGenerate failed: %v", err)
				}
				for range sr.Events() {
				}
			} else if _, err := llm.Generate(context.Background(), opts); err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			if tc.override {
				if !spy.called || hits.Load() != before {
					t.Fatalf("override called=%v httpHits=%d, want called=true httpHits=0", spy.called, hits.Load()-before)
				}
				return
			}
			if hits.Load() != before+1 {
				t.Fatalf("%s hits = %d, want 1", tc.name, hits.Load()-before)
			}
		})
	}
}
