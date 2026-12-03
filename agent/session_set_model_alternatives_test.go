package agent

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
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

// TestModelSwitchCodexRosterMissNamesAlternatives pins the other refusal shape:
// an id off the Codex allowlist keeps the registry's sentinel and names the
// other configured, credentialed instance that serves it, without an HTTP
// request.
func TestModelSwitchCodexRosterMissNamesAlternatives(t *testing.T) {
	t.Parallel()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	r := mustTestRegistry(map[string]registry.Provider{
		"altsrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"altsrc-only-model": {}}, Transport: registry.Transport{BaseURL: srv.URL + "/v1"}},
	})
	client := llm.NewClient(llm.WithRegistry(r))
	profile := codexProfile(t, "altsrc-only-model")

	listing := llm.ModelListing{Live: true, Usable: true, Models: []registry.Resolved{{ModelID: "gpt-5.6"}}}
	err := validateModelSwitchMembership(client, profile, listing)
	if !errors.Is(err, registry.ErrCodexModelNotListed) {
		t.Fatalf("error = %v, want the Codex roster sentinel", err)
	}
	var notAvailable *llm.ModelNotAvailableError
	if !errors.As(err, &notAvailable) {
		t.Fatalf("error = %T, want the typed model refusal", err)
	}
	if want := []string{"altsrc"}; !slices.Equal(notAvailable.Alternatives, want) {
		t.Fatalf("alternatives = %v, want %v", notAvailable.Alternatives, want)
	}
	if want := (registry.Ref{Instance: "altsrc", Model: "altsrc-only-model"}).String(); !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want it to name %s", err.Error(), want)
	}
	if hits != 0 {
		t.Fatalf("network requests = %d, want 0", hits)
	}
}
