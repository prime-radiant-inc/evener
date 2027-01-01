package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// listingBudgetAdapter records the deadline a listing receives and answers
// with its rows, so a test can pin the caller's budget without a network.
type listingBudgetAdapter struct {
	name        string
	rows        []registry.Model
	remaining   time.Duration
	hadDeadline bool
}

func (a *listingBudgetAdapter) Name() string { return a.name }

func (*listingBudgetAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, nil
}

func (*listingBudgetAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *listingBudgetAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	deadline, ok := ctx.Deadline()
	a.hadDeadline = ok
	if ok {
		a.remaining = time.Until(deadline)
	}
	return append([]registry.Model(nil), a.rows...), nil
}

// TestResolveInitialProfileUsesSharedListingBudget proves a launch's roster
// fetch receives the one shared listing budget, not a route-specific deadline
// chosen from the instance's transport.
func TestResolveInitialProfileUsesSharedListingBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg, err := registry.Load(
			registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
			registry.WithStateRoot(t.TempDir()),
			registry.WithEnv(func(string) (string, bool) { return "", false }),
			registry.WithInstances(map[string]registry.Provider{
				"work": {
					Base: "openai", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric,
					APIKey: "k",
					Transport: registry.Transport{
						Auth: registry.AuthOAuthGitHubCopilot, BaseURL: "https://copilot.example.test",
						Endpoint: "/chat/completions", ModelsEndpoint: "/models",
						CountTokensEndpoint: registry.EndpointUnsupported,
					},
					Models: map[string]registry.Model{"m": {ID: "m"}},
				},
			}),
		)
		if err != nil {
			t.Fatalf("registry: %v", err)
		}
		client := llm.NewClient(llm.WithRegistry(reg))
		recorder := &listingBudgetAdapter{name: "work", rows: []registry.Model{{ID: "m"}}}
		client.Register(recorder)

		if _, _, err := resolveInitialProfile(context.Background(), client,
			cmdutil.ModelRef{Provider: "work", Model: "m"}, profileLaunch{}); err != nil {
			t.Fatalf("resolveInitialProfile: %v", err)
		}
		if !recorder.hadDeadline {
			t.Fatal("the startup roster fetch ran without the shared listing deadline")
		}
		if recorder.remaining != 8*time.Second {
			t.Fatalf("startup roster budget = %s, want the shared 8s listing budget", recorder.remaining)
		}
	})
}

// A launch effort the catalog row does not vouch for may be one the instance's
// live listing advertises (the Codex roster's supported_reasoning_levels is
// where gpt-6.3-astra's "persistent" arrives), so the launch consults that
// listing once and judges the level against the ladder it reports; a level
// the catalog already vouches for costs no fetch.
func TestResolveInitialProfileConsultsTheListingForAnUnvouchedEffort(t *testing.T) {
	modelsTestEnv(t)
	var listRequests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.Error(w, "unexpected path", http.StatusInternalServerError)
			return
		}
		listRequests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{
			"id": "gpt-test", "supported_reasoning_levels": []string{"low", "medium", "high", "persistent"},
		}}})
	}))
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "providers.toml")
	cfg := "[providers.gw]\nbase = \"openai\"\napi_key = \"k\"\nbase_url = \"" + srv.URL + "/v1\"\n"
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVENER_PROVIDERS_CONFIG", path)
	load := func(t *testing.T) *llm.Client {
		t.Helper()
		client, err := cmdutil.LoadClient(t.TempDir())
		if err != nil {
			t.Fatalf("LoadClient: %v", err)
		}
		return client
	}
	ref := cmdutil.ModelRef{Provider: "gw", Model: "gpt-test"}

	profile, listing, err := resolveInitialProfile(context.Background(), load(t), ref, profileLaunch{reasoningEffort: "persistent"})
	if err != nil {
		t.Fatalf("resolveInitialProfile: %v", err)
	}
	if !slices.Contains(profile.ReasoningEffortLevels(), "persistent") {
		t.Fatalf("ladder = %v, want the level the listing advertises (listing requests = %d, startup listing = %+v)", profile.ReasoningEffortLevels(), listRequests.Load(), listing)
	}
	if listing == nil || !listing.Listing.Usable {
		t.Fatalf("startup listing = %+v, want the live listing handed to the session", listing)
	}
	if got := listRequests.Load(); got != 1 {
		t.Fatalf("listing requests = %d, want 1", got)
	}

	if _, listing, err := resolveInitialProfile(context.Background(), load(t), ref, profileLaunch{reasoningEffort: "high"}); err != nil {
		t.Fatalf("resolveInitialProfile: %v", err)
	} else if listing != nil || listRequests.Load() != 1 {
		t.Fatalf("a catalog-vouched level fetched the listing: listing=%+v requests=%d", listing, listRequests.Load())
	}
}
