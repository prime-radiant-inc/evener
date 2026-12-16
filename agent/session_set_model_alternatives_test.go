package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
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

// codexSwitchSession builds a session whose Codex instance refuses a model only
// altsrc serves, with a scripted adapter counting altsrc listing attempts so the
// switch cannot reach the network.
func codexSwitchSession(t *testing.T) (*Session, *int) {
	t.Helper()
	hits := new(int)
	r := mustTestRegistry(map[string]registry.Provider{
		"altsrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"altsrc-only-model": {}}},
	})
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name == "altsrc" {
			client.Register(&fakeAdapter{name: inst.Name, liveModels: func(context.Context) ([]registry.Model, error) {
				*hits++
				return nil, errors.New("no listing")
			}})
			continue
		}
		client.Register(&fakeAdapter{name: inst.Name})
	}
	sess, err := NewSession(client, newAnthropicProfile("claude-opus-4-6"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		ResolveProfile: func(ref string) (*provider.Profile, error) {
			return provider.Resolve(r, ref)
		},
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess, hits
}

// assertCodexRosterRefusalNamesAlternatives pins the structured refusal a switch
// reports for a model the Codex roster omits: the sentinel stays reachable and
// the response names the other configured instance that serves the model.
func assertCodexRosterRefusalNamesAlternatives(t *testing.T, err error) {
	t.Helper()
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
}

// TestSetModelCodexRosterMissNamesAlternatives pins the switch path the picker
// takes when the instance is passed separately: SetModel resolves it before the
// membership handler, and that early refusal must name the alternative.
func TestSetModelCodexRosterMissNamesAlternatives(t *testing.T) {
	t.Parallel()
	sess, hits := codexSwitchSession(t)
	defer sess.Close()
	// Session construction enumerates the configured instances once; the
	// switch itself must not add a listing attempt.
	baseline := *hits
	assertCodexRosterRefusalNamesAlternatives(t, sess.SetModel("openai-codex", "altsrc-only-model"))
	if *hits != baseline {
		t.Fatalf("switch listing attempts = %d, want 0", *hits-baseline)
	}
}

// TestSetModelQualifiedRefCodexRosterMissNamesAlternatives pins the qualified-ref
// form the protocol accepts: the ref carries its instance, and the refusal still
// names the alternative.
func TestSetModelQualifiedRefCodexRosterMissNamesAlternatives(t *testing.T) {
	t.Parallel()
	sess, hits := codexSwitchSession(t)
	defer sess.Close()
	baseline := *hits
	assertCodexRosterRefusalNamesAlternatives(t, sess.SetModel("", "openai-codex/altsrc-only-model"))
	if *hits != baseline {
		t.Fatalf("switch listing attempts = %d, want 0", *hits-baseline)
	}
}

// TestModelSwitchVertexUnsupportedModelCarriesTypedRefusal pins the Vertex
// Interactions refusal: it is the typed model refusal whose cause is the
// validator's own explanation, so a resumed session can add the saved-model
// hint on top of it.
func TestModelSwitchVertexUnsupportedModelCarriesTypedRefusal(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(k string) (string, bool) {
			switch k {
			case "GOOGLE_VERTEX_PROJECT":
				return "p", true
			case "GOOGLE_VERTEX_LOCATION":
				return "global", true
			}
			return "", false
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	res, err := r.Resolve("google-vertex/gemini-3-flash-preview")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	profile := provider.FromResolved(res, r)

	err = validateModelSwitchMembership(client, profile, llm.ModelListing{Usable: false})
	var notAvailable *llm.ModelNotAvailableError
	if !errors.As(err, &notAvailable) {
		t.Fatalf("error = %T, want the typed model refusal", err)
	}
	if notAvailable.Instance != profile.ID() || notAvailable.Model != profile.Model() {
		t.Fatalf("refusal = %s/%s, want %s/%s", notAvailable.Instance, notAvailable.Model, profile.ID(), profile.Model())
	}
	if notAvailable.Cause == nil {
		t.Fatal("refusal has no cause, want the Vertex explanation preserved")
	}
	if want := notAvailable.Cause.Error(); !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %q, want the cause %q kept in the message", err.Error(), want)
	}
}

// TestGoogleMigrationTargetErrorCarriesTypedRefusal pins that retired or
// unsupported migration targets use the typed model refusal, preserving the
// migration cause.
func TestGoogleMigrationTargetErrorCarriesTypedRefusal(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(k string) (string, bool) {
			switch k {
			case "GOOGLE_VERTEX_PROJECT":
				return "p", true
			case "GOOGLE_VERTEX_LOCATION":
				return "global", true
			}
			return "", false
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))

	for _, tc := range []struct {
		name     string
		provider string
		model    string
		wantErr  bool
	}{
		{name: "retired google-vertex-express", provider: "google-vertex-express", model: "gemini-2.5-flash", wantErr: true},
		{name: "unsupported Vertex Gemini", provider: "google-vertex", model: "gemini-2.5-flash", wantErr: true},
		{name: "served Vertex Gemini", provider: "google-vertex", model: "gemini-3.8-flash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := googleMigrationTargetError(client, r, tc.provider, tc.model)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("googleMigrationTargetError = %v, want nil", err)
				}
				return
			}
			var notAvailable *llm.ModelNotAvailableError
			if !errors.As(err, &notAvailable) {
				t.Fatalf("error = %T, want the typed model refusal", err)
			}
			if notAvailable.Instance != tc.provider || notAvailable.Model != tc.model {
				t.Fatalf("refusal = %s/%s, want %s/%s", notAvailable.Instance, notAvailable.Model, tc.provider, tc.model)
			}
			if notAvailable.Cause == nil {
				t.Fatal("refusal has no cause, want the migration explanation preserved")
			}
			if want := notAvailable.Cause.Error(); !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %q, want the cause %q kept in the message", err.Error(), want)
			}
		})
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
