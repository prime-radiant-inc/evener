package agent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// TestModelSwitchRefusalNamesConfiguredAlternatives pins that a switch-time
// membership refusal names another configured, credentialed instance that
// serves the model, without issuing an HTTP request.
func TestModelSwitchRefusalNamesConfiguredAlternatives(t *testing.T) {
	t.Parallel()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	r := mustTestRegistry(map[string]registry.Provider{
		"anthropic": {APIKey: "k", Transport: registry.Transport{BaseURL: srv.URL + "/v1"}},
		"altsrc":    {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"rejected-model": {}}, Transport: registry.Transport{BaseURL: srv.URL + "/v1"}},
	})
	client := llm.NewClient(llm.WithRegistry(r))
	profile := resolveClientProfile(t, client, "anthropic/rejected-model")

	listing := llm.ModelListing{Live: true, Usable: true, Models: []registry.Resolved{{ModelID: "claude-opus-4-6"}}}
	err := validateModelSwitchMembership(client, profile, listing)
	if err == nil {
		t.Fatal("membership refusal = nil, want an error")
	}
	if want := (registry.Ref{Instance: "altsrc", Model: "rejected-model"}).String(); !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want it to name %s", err.Error(), want)
	}
	if hits != 0 {
		t.Fatalf("network requests = %d, want 0", hits)
	}
}
