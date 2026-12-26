package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

// fixtureRegistry injects an openai (responses) and a work (chat) instance
// that both point at srvURL, with no environment and no user layer.
func fixtureRegistry(t *testing.T, srvURL string, extra map[string]registry.Provider) *registry.Registry {
	t.Helper()
	instances := map[string]registry.Provider{
		"openai": {Base: "openai", APIKey: "test-key", Transport: registry.Transport{BaseURL: srvURL}},
		"work":   {Base: "openai", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric, APIKey: "work-key", Transport: registry.Transport{BaseURL: srvURL}},
	}
	maps.Copy(instances, extra)
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(instances),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return r
}

type recordedRequest struct {
	Path string
	Auth string
	Body map[string]any
}

// responsesServer answers /responses with one assistant message and
// /chat/completions with one choice, and records every request.
func responsesServer(t *testing.T) (*httptest.Server, func() []recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, recordedRequest{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
		mu.Unlock()
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n" +
				"data: {\"id\":\"chatcmpl-1\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n" +
				"data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/responses":
			_, _ = w.Write([]byte(`{"id":"resp_1","model":"gpt-5.5","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
		case "/chat/completions":
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","model":"glm-5","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		case "/responses/input_tokens":
			_, _ = w.Write([]byte(`{"input_tokens":42}`))
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.5"},{"id":"live-only-model"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedRequest { mu.Lock(); defer mu.Unlock(); return append([]recordedRequest(nil), seen...) }
}

type recordingAdapter struct {
	name string
	mu   sync.Mutex
	reqs []llm.Request
}

func (a *recordingAdapter) Name() string { return a.name }
func (a *recordingAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reqs = append(a.reqs, req)
	return llm.Response{Provider: a.name, Model: req.Model, Message: llm.Assistant("ok")}, nil
}
func (a *recordingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (a *recordingAdapter) last() llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reqs[len(a.reqs)-1]
}

func userRequest(provider, model string) llm.Request {
	return llm.Request{Provider: provider, Model: model, Messages: []llm.Message{llm.User("hello")}}
}

func TestClientDispatchesByProtocolWithCredential(t *testing.T) {
	t.Parallel()
	srv, seen := responsesServer(t)
	c := llm.NewClient(llm.WithRegistry(fixtureRegistry(t, srv.URL, nil)))
	resp, err := c.Complete(context.Background(), userRequest("openai", "gpt-5.5"))
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.Provider != "openai" || resp.Message.Text() != "hi" {
		t.Fatalf("response: %+v", resp)
	}
	reqs := seen()
	if len(reqs) != 1 || reqs[0].Path != "/responses" || reqs[0].Auth != "Bearer test-key" {
		t.Fatalf("wire: %+v", reqs)
	}
	resp, err = c.Complete(context.Background(), userRequest("work", "glm-5"))
	if err != nil || resp.Provider != "work" {
		t.Fatalf("chat instance: %v %+v", err, resp)
	}
	if reqs := seen(); reqs[1].Path != "/chat/completions" || reqs[1].Auth != "Bearer work-key" {
		t.Fatalf("chat wire: %+v", reqs[1])
	}
}

// TestClientStreamsThroughTheProtocol is Complete's twin: Stream reaches the
// same resolved record, and providerStampStream puts the instance name on the
// terminal response.
func TestClientStreamsThroughTheProtocol(t *testing.T) {
	t.Parallel()
	srv, seen := responsesServer(t)
	c := llm.NewClient(llm.WithRegistry(fixtureRegistry(t, srv.URL, nil)))
	st, err := c.Stream(context.Background(), userRequest("work", "glm-5"))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = st.Close() }()
	var text strings.Builder
	var final *llm.Response
	for ev := range st.Events() {
		switch ev.Type {
		case llm.StreamEventTextDelta:
			text.WriteString(ev.Delta)
		case llm.StreamEventError:
			t.Fatalf("stream error: %v", ev.Err)
		case llm.StreamEventFinish:
			final = ev.Response
		}
	}
	if text.String() != "hi" || final == nil || final.Provider != "work" {
		t.Fatalf("stream text=%q final=%+v", text.String(), final)
	}
	if reqs := seen(); len(reqs) != 1 || reqs[0].Path != "/chat/completions" || reqs[0].Auth != "Bearer work-key" {
		t.Fatalf("stream wire: %+v", reqs)
	}
}

// TestRetryStreamRetriesGatewayErrorFrame pins the whole path a lunaroute
// empty-stream failure takes: the gateway answers 200 with a bare error frame,
// the Responses decoder reports it as a retryable provider error, and the
// retry chain reissues the request instead of failing the turn. Reading that
// frame as an endpoint mismatch (permanent) skipped the retry entirely.
func TestRetryStreamRetriesGatewayErrorFrame(t *testing.T) {
	t.Parallel()
	const errorFrame = "data: {\"error\":{\"code\":null,\"message\":\"upstream returned status 400\",\"type\":\"server_error\"}}\n\n"
	const successFrame = "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"model\":\"gpt-5.5\"}}\n\n" +
		"event: response.output_text.delta\n" +
		"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"delta\":\"recovered\"}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.5\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"recovered\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n"

	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		if calls == 1 {
			_, _ = w.Write([]byte(errorFrame))
			return
		}
		_, _ = w.Write([]byte(successFrame))
	}))
	t.Cleanup(srv.Close)

	c := llm.NewClient(llm.WithRegistry(fixtureRegistry(t, srv.URL, nil)))
	var text strings.Builder
	err := llm.RetryStream(context.Background(), llm.RetryStreamOptions{
		Policy:            llm.RetryPolicy{MaxRetries: 2},
		Sleep:             func(context.Context, time.Duration) error { return nil },
		RetryAfterPartial: true,
	}, func(ctx context.Context) (llm.AttemptReport, error) {
		st, err := c.Stream(ctx, userRequest("openai", "gpt-5.5"))
		if err != nil {
			return llm.AttemptReport{Phase: llm.PhaseOpen}, err
		}
		defer func() { _ = st.Close() }()
		text.Reset()
		var attemptErr error
		for ev := range st.Events() {
			switch ev.Type {
			case llm.StreamEventTextDelta:
				text.WriteString(ev.Delta)
			case llm.StreamEventError:
				attemptErr = ev.Err
			}
		}
		return llm.AttemptReport{Phase: llm.PhaseFastReject}, attemptErr
	})
	if err != nil {
		t.Fatalf("RetryStream: %v", err)
	}
	if calls != 2 {
		t.Fatalf("wire calls = %d, want 2 — the error frame must earn a retry", calls)
	}
	if text.String() != "recovered" {
		t.Fatalf("final text = %q, want the retried attempt's output", text.String())
	}
}

func TestClientOverrideUnderResolvableNameSeesShapedRequest(t *testing.T) {
	t.Parallel()
	srv, _ := responsesServer(t)
	r := fixtureRegistry(t, srv.URL, map[string]registry.Provider{
		"capped": {Base: "openai", APIKey: "k", Transport: registry.Transport{BaseURL: srv.URL}, Caps: registry.Caps{MaxOutputTokens: new(123), Sampling: new(false)}},
	})
	c := llm.NewClient(llm.WithRegistry(r))
	fake := &recordingAdapter{name: "capped"}
	c.Register(fake)
	req := userRequest("capped", "gpt-5.5")
	req.Temperature = new(0.5)
	if _, err := c.Complete(context.Background(), req); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	got := fake.last()
	if got.MaxTokens == nil || *got.MaxTokens != 123 {
		t.Fatalf("ShapeRequest must apply MaxOutputTokens before the override sees the request: %+v", got.MaxTokens)
	}
	if got.Temperature != nil {
		t.Fatal("ShapeRequest must drop sampling the row turned off")
	}
}

func TestClientOverrideUnderUnresolvableNamePassesThrough(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	fake := &recordingAdapter{name: "fake"}
	c.Register(fake)
	req := userRequest("fake", "anything")
	req.Temperature = new(0.5)
	resp, err := c.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("an unresolvable override must not error: %v", err)
	}
	if resp.Provider != "fake" {
		t.Fatalf("provider stamp: %q", resp.Provider)
	}
	got := fake.last()
	if got.MaxTokens != nil || got.Temperature == nil {
		t.Fatalf("request must pass through untouched: %+v", got)
	}
	if c.DefaultProvider() != "fake" {
		t.Fatalf("the first override is the default when the registry has none: %q", c.DefaultProvider())
	}
}

// TestClientCountInputTokensThroughTheProtocol covers both halves of the
// resolved counting path: an instance whose transport has a count-tokens
// endpoint answers exactly, and one whose endpoint is "-" falls back to the
// local estimate rather than failing.
func TestClientCountInputTokensThroughTheProtocol(t *testing.T) {
	t.Parallel()
	srv, seen := responsesServer(t)
	c := llm.NewClient(llm.WithRegistry(fixtureRegistry(t, srv.URL, nil)))
	got, err := c.CountInputTokens(context.Background(), userRequest("openai", "gpt-5.5"))
	if err != nil {
		t.Fatalf("CountInputTokens: %v", err)
	}
	if got.Tokens != 42 || !got.Exact || got.Source != llm.TokenCountSourceProvider || got.Provider != "openai" {
		t.Fatalf("exact count: %+v", got)
	}
	if reqs := seen(); len(reqs) != 1 || reqs[0].Path != "/responses/input_tokens" {
		t.Fatalf("count wire: %+v", reqs)
	}
	got, err = c.CountInputTokens(context.Background(), userRequest("work", "glm-5"))
	if err != nil {
		t.Fatalf("an instance without a count-tokens endpoint estimates: %v", err)
	}
	if got.Exact || got.Source != llm.TokenCountSourceLocalEstimate || got.Provider != "work" || got.Tokens == 0 {
		t.Fatalf("estimated count: %+v", got)
	}
}

func TestClientCountInputTokensRemainsAvailableWhenCompletionAdmissionRejects(t *testing.T) {
	t.Parallel()
	srv, seen := responsesServer(t)
	r := fixtureRegistry(t, srv.URL, map[string]registry.Provider{
		"count-capped": {
			Base:      "openai",
			APIKey:    "test-key",
			Transport: registry.Transport{BaseURL: srv.URL},
			Caps:      registry.Caps{ContextWindow: new(50)},
		},
	})
	c := llm.NewClient(llm.WithRegistry(r))
	req := userRequest("count-capped", "gpt-5.5")
	req.InputTokensEstimate = 100
	req.MaxTokens = new(1)

	if _, err := c.Complete(context.Background(), req); err == nil {
		t.Fatal("Complete accepted a request over the context-window cap")
	}
	if got := len(seen()); got != 0 {
		t.Fatalf("completion admission dispatched %d requests, want 0", got)
	}
	count, err := c.CountInputTokens(context.Background(), req)
	if err != nil {
		t.Fatalf("CountInputTokens: %v", err)
	}
	if count.Tokens != 42 || !count.Exact || count.Source != llm.TokenCountSourceProvider {
		t.Fatalf("CountInputTokens = %+v, want exact provider count 42", count)
	}
	if requests := seen(); len(requests) != 1 || requests[0].Path != "/responses/input_tokens" {
		t.Fatalf("count wire requests = %+v", requests)
	}
}

func TestClientUnknownInstanceNamesAvailableOnes(t *testing.T) {
	t.Parallel()
	srv, _ := responsesServer(t)
	c := llm.NewClient(llm.WithRegistry(fixtureRegistry(t, srv.URL, nil)))
	_, err := c.Complete(context.Background(), userRequest("nope", "gpt-5.5"))
	var cfgErr *llm.ConfigurationError
	if !errors.As(err, &cfgErr) || !strings.Contains(err.Error(), `unknown instance "nope"`) || !strings.Contains(err.Error(), "openai") {
		t.Fatalf("want ConfigurationError naming the available instances, got %v", err)
	}
}

func TestClientEmbeddedRegistryIsHermetic(t *testing.T) {
	// Not parallel: uses t.Setenv.
	t.Setenv("OPENAI_API_KEY", "leak")
	c := llm.NewClient()
	res, err := c.Resolve("openai/gpt-5.5")
	if err != nil {
		t.Fatalf("a curated implicit id resolves without a credential (spec §5.2): %v", err)
	}
	if res.Credential.Value != "" || res.Credential.Source != "none" {
		t.Fatalf("the lazy registry must not read the process environment: %+v", res.Credential)
	}
	if c.DefaultProvider() != "" {
		t.Fatalf("no instances, no default: %q", c.DefaultProvider())
	}
}

func TestClientModelsAppliesLiveListingAndHidesToolLessRows(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"tools-ok","supported_parameters":["tools","temperature"]},{"id":"no-tools","supported_parameters":["temperature"]}]}`))
	}))
	t.Cleanup(srv.Close)
	r := fixtureRegistry(t, srv.URL, map[string]registry.Provider{
		// work, plus a catalog row that says tools = false. Only the live
		// layer's verdict hides a row (spec §5, §7.5), so this one stays.
		"work": {Base: "openai", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric, APIKey: "work-key",
			Transport: registry.Transport{BaseURL: srv.URL},
			Models: map[string]registry.Model{
				"catalog-no-tools": {Caps: registry.Caps{Tools: new(false)}},
				"hidden-row":       {Hidden: true},
			}},
	})
	c := llm.NewClient(llm.WithRegistry(r))
	listing, err := c.Models(context.Background(), "work")
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if !listing.Live {
		t.Fatal("a transport with a models endpoint yields a live listing")
	}
	ids := map[string]bool{}
	for _, m := range listing.Models {
		ids[m.ModelID] = true
		if m.Instance != "work" {
			t.Fatalf("every row is resolved on the instance: %+v", m)
		}
	}
	if !ids["tools-ok"] || ids["no-tools"] {
		t.Fatalf("live Tools=false hides the row (spec §5, §7.5): %v", ids)
	}
	if !ids["catalog-no-tools"] {
		t.Fatalf("a catalog row's tools = false is not the live verdict and must not hide it: %v", ids)
	}
	if ids["hidden-row"] {
		t.Fatalf("a hidden row is never listed (spec §5): %v", ids)
	}
	res, err := c.Resolve("work/tools-ok")
	if err != nil || res.Provenance["model"] != "live" {
		t.Fatalf("the live row must be resolvable afterwards: %v %v", err, res.Provenance["model"])
	}
}

func TestClientModelsRegistryOnlyWhenUnsupported(t *testing.T) {
	t.Parallel()
	r := fixtureRegistry(t, "http://127.0.0.1:9", map[string]registry.Provider{
		"nolist": {Base: "openai", APIKey: "k", Transport: registry.Transport{BaseURL: "http://127.0.0.1:9", ModelsEndpoint: registry.EndpointUnsupported}},
	})
	c := llm.NewClient(llm.WithRegistry(r))
	listing, err := c.Models(context.Background(), "nolist")
	if err != nil {
		t.Fatalf("an unsupported models endpoint is not a failure: %v", err)
	}
	if listing.Live || len(listing.Models) == 0 {
		t.Fatalf("registry-only listing must return the catalog rows: live=%v n=%d", listing.Live, len(listing.Models))
	}
}

func TestClientModelsOverrideLister(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	// An override's listing is its own live truth, so the §5 visibility rule
	// applies to it exactly as it does on the registry path.
	lister := &listingAdapter{models: []registry.Model{
		{ID: "m1"}, {ID: "m0"},
		{ID: "hidden-row", Hidden: true},
		{ID: "no-tools", Caps: registry.Caps{Tools: new(false)}},
	}}
	lister.name = "fake"
	c.Register(lister)
	listing, err := c.Models(context.Background(), "fake")
	if err != nil || !listing.Live || len(listing.Models) != 2 || listing.Models[0].ModelID != "m0" {
		t.Fatalf("override listing: %v %+v", err, listing)
	}
	for _, row := range listing.Models {
		if row.ModelID == "hidden-row" || row.ModelID == "no-tools" {
			t.Fatalf("a hidden or tool-less override row must not be listed (spec §5): %+v", listing.Models)
		}
	}
	c.Register(&recordingAdapter{name: "mute"})
	if _, err := c.Models(context.Background(), "mute"); err == nil {
		t.Fatal("an unresolvable override without LiveModels cannot list")
	}
}

func TestClientModelsOverrideWithOnlyNonChatRowsIsUnusable(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	lister := &listingAdapter{models: []registry.Model{{ID: "text-embedding-3-small"}}}
	lister.name = "fake"
	c.Register(lister)

	listing, err := c.Models(context.Background(), "fake")
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if !listing.Live {
		t.Fatal("listing not marked live: the adapter answered")
	}
	if listing.Usable {
		t.Fatal("listing with only non-chat rows marked usable")
	}
	if len(listing.Models) != 0 {
		t.Fatalf("Models = %+v, want no chat models", listing.Models)
	}
}

// TestClientModelsOverrideListingStaysOutOfTheRegistry pins that an override's
// rows are the override's own. A bare client shares one process-wide registry
// with every other bare client, so a listing that did not come from the
// instance's own transport must never become a live layer there.
func TestClientModelsOverrideListingStaysOutOfTheRegistry(t *testing.T) {
	t.Parallel()
	srv, _ := responsesServer(t)
	r := fixtureRegistry(t, srv.URL, nil)
	c := llm.NewClient(llm.WithRegistry(r))
	lister := &listingAdapter{models: []registry.Model{{ID: "override-only"}}}
	lister.name = "openai"
	c.Register(lister)
	listing, err := c.Models(context.Background(), "openai")
	if err != nil || !listing.Live || len(listing.Models) != 1 || listing.Models[0].ModelID != "override-only" {
		t.Fatalf("override listing: %v %+v", err, listing)
	}
	res, err := r.Resolve("openai/override-only")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !res.Synthesized || res.Provenance["model"] == "live" {
		t.Fatalf("the registry learned the override's row: synthesized=%v provenance=%q", res.Synthesized, res.Provenance["model"])
	}
}

// TestClientModelsResolvableOverrideWithoutListerCannotList pins the rule that
// an override owns its instance name for listing too: a registered adapter
// that cannot list models never falls through to a registry-only listing,
// even when the registry knows the name.
func TestClientModelsResolvableOverrideWithoutListerCannotList(t *testing.T) {
	t.Parallel()
	srv, _ := responsesServer(t)
	c := llm.NewClient(llm.WithRegistry(fixtureRegistry(t, srv.URL, nil)))
	c.Register(&recordingAdapter{name: "openai"})
	_, err := c.Models(context.Background(), "openai")
	var cfgErr *llm.ConfigurationError
	if !errors.As(err, &cfgErr) || !errors.Is(err, llm.ErrModelListingUnsupported) {
		t.Fatalf("want a ConfigurationError from the override, got %v", err)
	}
}

type listingAdapter struct {
	recordingAdapter
	models []registry.Model
}

func (a *listingAdapter) LiveModels(context.Context) ([]registry.Model, error) { return a.models, nil }

// An instance whose registry record cannot resolve (a base that names no
// provider, a pseudo-provider with no protocol) is not served: CanServe says
// no and every dispatching entry point fails with a ConfigurationError rather
// than reaching the network. A record that does resolve is served.
func TestClientServesOnlyInstancesTheRegistryResolves(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		provider registry.Provider
		serves   bool
	}{
		{"base names no provider", registry.Provider{Base: "no-such-provider", APIKey: "k"}, false},
		{"no protocol and no base", registry.Provider{APIKey: "k"}, false},
		{"empty key env list", registry.Provider{Base: "openai", APIKeyEnv: []string{}}, true},
		{"literal key", registry.Provider{Base: "openai", APIKey: "k"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, err := registry.Load(
				registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
				registry.WithStateRoot(t.TempDir()),
				registry.WithEnv(func(string) (string, bool) { return "", false }),
				registry.WithInstances(map[string]registry.Provider{"edge": tc.provider}),
			)
			if err != nil {
				t.Fatalf("registry: %v", err)
			}
			c := llm.NewClient(llm.WithRegistry(r))
			if got := c.CanServe("edge", "gpt-5.5"); got != tc.serves {
				t.Fatalf("CanServe = %v, want %v", got, tc.serves)
			}
			if c.CanServe("not-an-instance", "gpt-5.5") {
				t.Fatal("CanServe claimed an instance nobody configured")
			}
			if tc.serves {
				return
			}
			req := llm.Request{Provider: "edge", Model: "gpt-5.5", Messages: []llm.Message{llm.User("hi")}}
			ctx := context.Background()
			var cfgErr *llm.ConfigurationError
			if _, err := c.Complete(ctx, req); !errors.As(err, &cfgErr) {
				t.Fatalf("Complete error = %v, want a ConfigurationError", err)
			}
			if _, err := c.Stream(ctx, req); !errors.As(err, &cfgErr) {
				t.Fatalf("Stream error = %v, want a ConfigurationError", err)
			}
			if _, err := c.Models(ctx, "edge"); !errors.As(err, &cfgErr) {
				t.Fatalf("Models error = %v, want a ConfigurationError", err)
			}
		})
	}
}

func TestClientProviderNamesUnionsOverridesAndInstances(t *testing.T) {
	t.Parallel()
	srv, _ := responsesServer(t)
	c := llm.NewClient(llm.WithRegistry(fixtureRegistry(t, srv.URL, nil)))
	c.Register(&recordingAdapter{name: "fake"})
	names := strings.Join(c.ProviderNames(), ",")
	for _, want := range []string{"fake", "openai", "work"} {
		if !strings.Contains(names, want) {
			t.Fatalf("missing %s in %s", want, names)
		}
	}
	if c.DefaultProvider() != "openai" {
		t.Fatalf("the registry ranks openai first (spec §5.1): %q", c.DefaultProvider())
	}
}

func TestClientCanServe(t *testing.T) {
	t.Parallel()
	srv, _ := responsesServer(t)
	c := llm.NewClient(llm.WithRegistry(fixtureRegistry(t, srv.URL, nil)))
	c.Register(&recordingAdapter{name: "fake"})
	if !c.CanServe("fake", "anything") || !c.CanServe("openai", "never-heard-of-it") {
		t.Fatal("overrides and synthesized rows are served")
	}
	if c.CanServe("nope", "x") || c.CanServe("openai-codex", "not-on-the-allowlist") {
		t.Fatal("unknown instances and Codex ids off the allowlist are not (spec §7.3)")
	}
}

// TestClientWebSearchGatedInstanceSendsNoHostedTool traces the registry's
// web_search endpoint gate end to end, through the one seam it cannot test
// alone: the protocol builders treat Caps.WebSearch == nil as permissive
// (each protocol's *_WebSearchNilCapsIsFailOpen test), so the registry must
// resolve a non-first-party endpoint to an explicit false even when no
// layer ever granted web_search (azure grants it nowhere). With that false
// in the resolved record, a caller setting req.WebSearch = true directly -
// never consulting registry.Caps - still produces a wire request with no
// hosted tool, closing issue #738's crash path.
func TestClientWebSearchGatedInstanceSendsNoHostedTool(t *testing.T) {
	t.Parallel()
	srv, seen := responsesServer(t)
	r := fixtureRegistry(t, srv.URL, map[string]registry.Provider{
		"azuregw": {Base: "azure", APIKey: "k", Transport: registry.Transport{BaseURL: srv.URL}},
	})
	res, err := r.Resolve("azuregw/gpt-5.5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Caps.WebSearch == nil || *res.Caps.WebSearch {
		t.Fatalf("the gate must resolve a nil-capped non-first-party instance to an explicit false, got %v", res.Caps.WebSearch)
	}
	c := llm.NewClient(llm.WithRegistry(r))
	req := userRequest("azuregw", "gpt-5.5")
	req.WebSearch = true
	if _, err := c.Complete(context.Background(), req); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	reqs := seen()
	if len(reqs) != 1 || reqs[0].Path != "/responses" {
		t.Fatalf("wire: %+v", reqs)
	}
	if tools, has := reqs[0].Body["tools"]; has {
		t.Fatalf("the hosted web_search tool must not reach a gated endpoint: %v", tools)
	}
}

// A registry row speaking a protocol nothing registered fails dispatch with
// the configuration error naming it, on the completion path and the listing
// path alike: an unregistered protocol is a setup defect, never a wire call.
func TestClientRejectsAnUnregisteredProtocol(t *testing.T) {
	t.Parallel()
	r := fixtureRegistry(t, "http://127.0.0.1:9", map[string]registry.Provider{
		"weird": {
			Base: "openai", APIKey: "k", Protocol: "not-a-registered-protocol",
			Transport: registry.Transport{BaseURL: "http://127.0.0.1:9"},
		},
	})
	c := llm.NewClient(llm.WithRegistry(r))
	var cfgErr *llm.ConfigurationError
	if _, err := c.Complete(context.Background(), userRequest("weird", "m")); !errors.As(err, &cfgErr) {
		t.Fatalf("Complete err = %v, want a ConfigurationError naming the unregistered protocol", err)
	}
	if _, _, err := c.ListLive(context.Background(), "weird"); !errors.As(err, &cfgErr) {
		t.Fatalf("ListLive err = %v, want a ConfigurationError naming the unregistered protocol", err)
	}
}

// LiveListingUsable decides from the advertised facts alone when the row has
// no static record: a live-only row that declares nothing about tools is
// usable (the permissive default), one that declares Tools=false is not, and
// a row whose static record is hidden never resurrects through the live path.
func TestLiveListingUsableDecidesFromTheAdvertisedFacts(t *testing.T) {
	t.Parallel()
	r := fixtureRegistry(t, "http://127.0.0.1:9", map[string]registry.Provider{
		"catalog": {
			Base: "openai", APIKey: "k",
			Transport: registry.Transport{BaseURL: "http://127.0.0.1:9"},
			Models:    map[string]registry.Model{"secretly-hidden": {Hidden: true}},
		},
	})
	c := llm.NewClient(llm.WithRegistry(r))

	if !c.LiveListingUsable("catalog", []registry.Model{{ID: "live-new"}}) {
		t.Fatal("a live-only row with no tools fact is usable: the advertised facts default permissive")
	}
	if c.LiveListingUsable("catalog", []registry.Model{{ID: "live-new", Caps: registry.Caps{Tools: new(false)}}}) {
		t.Fatal("a live-only row that declares Tools=false is not usable")
	}
	if c.LiveListingUsable("catalog", []registry.Model{{ID: "secretly-hidden"}}) {
		t.Fatal("a row whose static record is hidden is not usable")
	}
}

func TestClientDispatchesByProtocol(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		stream   bool
		provider string
		model    string
		wantAuth string
		wantPath string
	}{
		{"complete openai responses", false, "openai", "gpt-5.5", "Bearer test-key", "/responses"},
		{"complete work chat", false, "work", "glm-5", "Bearer work-key", "/chat/completions"},
		{"stream work chat", true, "work", "glm-5", "Bearer work-key", "/chat/completions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, seen := responsesServer(t)
			c := llm.NewClient(llm.WithRegistry(fixtureRegistry(t, srv.URL, nil)))
			req := userRequest(tc.provider, tc.model)
			var text string
			var provider string
			if tc.stream {
				st, err := c.Stream(context.Background(), req)
				if err != nil {
					t.Fatalf("Stream: %v", err)
				}
				defer func() { _ = st.Close() }()
				var b strings.Builder
				var final *llm.Response
				for ev := range st.Events() {
					switch ev.Type {
					case llm.StreamEventTextDelta:
						b.WriteString(ev.Delta)
					case llm.StreamEventError:
						t.Fatalf("stream error: %v", ev.Err)
					case llm.StreamEventFinish:
						final = ev.Response
					}
				}
				if final == nil {
					t.Fatalf("stream response = %+v, want finish response", final)
				}
				text = b.String()
				provider = final.Provider
			} else {
				resp, err := c.Complete(context.Background(), req)
				if err != nil {
					t.Fatalf("Complete: %v", err)
				}
				text = resp.Message.Text()
				provider = resp.Provider
			}
			if provider != tc.provider || text != "hi" {
				t.Fatalf("response: provider=%q text=%q", provider, text)
			}
			reqs := seen()
			if len(reqs) != 1 || reqs[0].Path != tc.wantPath || reqs[0].Auth != tc.wantAuth {
				t.Fatalf("wire: %+v", reqs)
			}
		})
	}
}

func TestClientOverrideRequestShaping(t *testing.T) {
	t.Parallel()
	srv, _ := responsesServer(t)
	cases := []struct {
		name         string
		client       func(*testing.T) *llm.Client
		provider     string
		model        string
		wantMax      *int
		wantProvider string
		wantDefault  string
	}{
		{
			name: "resolvable instance is shaped",
			client: func(t *testing.T) *llm.Client {
				r := fixtureRegistry(t, srv.URL, map[string]registry.Provider{
					"capped": {Base: "openai", APIKey: "k", Transport: registry.Transport{BaseURL: srv.URL}, Caps: registry.Caps{MaxOutputTokens: new(123), Sampling: new(false)}},
				})
				return llm.NewClient(llm.WithRegistry(r))
			},
			provider: "capped",
			model:    "gpt-5.5",
			wantMax:  new(123),
		},
		{
			name:         "unresolvable override passes through",
			client:       func(*testing.T) *llm.Client { return llm.NewClient() },
			provider:     "fake",
			model:        "anything",
			wantProvider: "fake",
			wantDefault:  "fake",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := tc.client(t)
			fake := &recordingAdapter{name: tc.provider}
			c.Register(fake)
			req := userRequest(tc.provider, tc.model)
			req.Temperature = new(0.5)
			resp, err := c.Complete(context.Background(), req)
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if tc.wantProvider != "" && resp.Provider != tc.wantProvider {
				t.Fatalf("provider stamp: %q", resp.Provider)
			}
			got := fake.last()
			if tc.wantMax != nil {
				if got.MaxTokens == nil || *got.MaxTokens != *tc.wantMax {
					t.Fatalf("ShapeRequest must apply MaxOutputTokens before the override sees the request: %+v", got.MaxTokens)
				}
				if got.Temperature != nil {
					t.Fatal("ShapeRequest must drop sampling the row turned off")
				}
			} else {
				if got.MaxTokens != nil || got.Temperature == nil {
					t.Fatalf("request must pass through untouched: %+v", got)
				}
			}
			if tc.wantDefault != "" && c.DefaultProvider() != tc.wantDefault {
				t.Fatalf("the first override is the default when the registry has none: %q", c.DefaultProvider())
			}
		})
	}
}
