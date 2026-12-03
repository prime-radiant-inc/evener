package llm

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/auth/githubcopilot"
	"primeradiant.com/evener/llm/registry"
)

// alternativesRegistry is the static-only registry the helper test reads: one
// credentialed instance whose catalog serves the model, one excluded by name,
// one with no credential, one whose row disables the model, and an implicit
// local instance that synthesizes any id it is asked about.
func alternativesRegistry(t *testing.T, baseURL string) *registry.Registry {
	t.Helper()
	disabled := true
	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"altsrc":      {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"model": {}}, Transport: registry.Transport{BaseURL: baseURL}},
			"excluded":    {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"model": {}}, Transport: registry.Transport{BaseURL: baseURL}},
			"nocred":      {Base: "openai", Models: map[string]registry.Model{"model": {}}, Transport: registry.Transport{BaseURL: baseURL}},
			"disabledsrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"model": {Disabled: &disabled}}, Transport: registry.Transport{BaseURL: baseURL}},
			"ollama":      {Base: "ollama"},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	return r
}

// TestAlternativeInstancesForModelStaticOnly pins the offline lookup: it names
// other configured, credentialed instances whose catalog serves the model,
// never touches the network, skips the excluded, credential-less, and disabled
// instances, and never treats a synthesized row as evidence that an instance
// serves the id.
func TestAlternativeInstancesForModelStaticOnly(t *testing.T) {
	t.Parallel()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	client := NewClient(WithRegistry(alternativesRegistry(t, srv.URL+"/v1")))
	got := client.AlternativeInstancesForModel("model", "excluded")

	if !slices.Contains(got, "altsrc") {
		t.Fatalf("alternatives = %v, want the configured credentialed altsrc", got)
	}
	for _, unwanted := range []string{"excluded", "nocred", "disabledsrc"} {
		if slices.Contains(got, unwanted) {
			t.Fatalf("alternatives = %v, must not name %s", got, unwanted)
		}
	}
	if !slices.IsSorted(got) {
		t.Fatalf("alternatives = %v, want sorted", got)
	}
	if hits != 0 {
		t.Fatalf("network requests = %d, want 0", hits)
	}
	if got := client.AlternativeInstancesForModel("unknown-model", "excluded"); len(got) != 0 {
		t.Fatalf("alternatives for an id no catalog lists = %v, want none", got)
	}
}

// TestModelNotAvailableErrorNamesAlternatives pins that the typed error
// carries the alternatives structurally and renders each as <instance>/<model>.
func TestModelNotAvailableErrorNamesAlternatives(t *testing.T) {
	t.Parallel()
	err := &ModelNotAvailableError{
		Instance: "primary", Model: "model", Available: []string{"other"},
		Alternatives: []string{"altsrc", "second"},
	}
	msg := err.Error()
	// The instance/model token is the retry the user copies; assert it through
	// the same renderer the registry uses for every qualified reference.
	for _, alt := range []string{"altsrc", "second"} {
		want := registry.Ref{Instance: alt, Model: "model"}.String()
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not name %q", msg, want)
		}
	}
	plain := (&ModelNotAvailableError{Instance: "primary", Model: "model", Available: []string{"other"}}).Error()
	for _, unwanted := range []string{"altsrc", "second"} {
		if strings.Contains(plain, unwanted) {
			t.Fatalf("error without alternatives %q names %q", plain, unwanted)
		}
	}
}

// TestAlternativeInstancesForModelModelRouteCredential pins that the candidate
// model's own route decides credential presence: an instance whose default
// route carries a key but whose model override needs a sign-in it lacks is not
// an alternative, even though its catalog lists the id.
func TestAlternativeInstancesForModelModelRouteCredential(t *testing.T) {
	t.Parallel()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"gw": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{
				"model": {Transport: &registry.Transport{Auth: registry.AuthOAuthOpenAICodex}},
			}, Transport: registry.Transport{BaseURL: srv.URL + "/v1"}},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := NewClient(WithRegistry(r))
	if got := client.AlternativeInstancesForModel("model", ""); len(got) != 0 {
		t.Fatalf("alternatives = %v, want none for a model route without credentials", got)
	}
	if hits != 0 {
		t.Fatalf("network requests = %d, want 0", hits)
	}
}

// TestAlternativeInstancesForModelSkipsSingleRegionVertex pins that a route
// whose location-derived endpoint cannot serve Gemini Interactions requests is
// not offered: following that suggestion would fail the same way.
func TestAlternativeInstancesForModelSkipsSingleRegionVertex(t *testing.T) {
	t.Parallel()
	vertex := func(location string) registry.Provider {
		return registry.Provider{
			Base: "google", APIKey: "k",
			Models: map[string]registry.Model{"gemini-3.8-flash": {}},
			Transport: registry.Transport{
				BaseURL:  "https://{GOOGLE_VERTEX_HOST}/v1",
				HostRule: registry.HostRuleVertexLocation,
				Vars: map[string]string{
					"GOOGLE_VERTEX_PROJECT":  "p",
					"GOOGLE_VERTEX_LOCATION": location,
				},
			},
		}
	}
	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"vertex-regional": vertex("us-central1"),
			"vertex-global":   vertex("global"),
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := NewClient(WithRegistry(r))

	got := client.AlternativeInstancesForModel("gemini-3.8-flash", "primary")
	if slices.Contains(got, "vertex-regional") {
		t.Fatalf("alternatives = %v, must not offer a single-region Vertex endpoint", got)
	}
	if !slices.Contains(got, "vertex-global") {
		t.Fatalf("alternatives = %v, want the globally routed Vertex endpoint", got)
	}
}

// TestAlternativeInstancesForModelAuthoritativeRoster pins that an
// account-owned roster decides membership: an instance whose cached roster
// leaves the id out is not an alternative, even though its bundled catalog
// still carries a row for it. A cached roster is required evidence, so an
// authoritative instance without one is not suggested either.
func TestAlternativeInstancesForModelAuthoritativeRoster(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	for _, instance := range []string{"work", "nolist"} {
		if err := githubcopilot.SaveAuth(state, instance, githubcopilot.AuthRecord{
			Instance: instance, Scheme: githubcopilot.AuthScheme, Version: 1,
			AccessToken: "access", CopilotToken: "copilot", AccountID: "account-1",
			ObtainedAt: time.Now().Add(-time.Hour), CopilotExpiry: time.Now().Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("SaveAuth: %v", err)
		}
	}
	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithNoUserLayer(),
		registry.WithStateRoot(state),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"work":   {Base: "github-copilot", Models: map[string]registry.Model{"hidden-model": {}}},
			"other":  {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"hidden-model": {}}},
			"nolist": {Base: "github-copilot", Models: map[string]registry.Model{"hidden-model": {}}},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	r.ApplyLive("work", []registry.Model{{ID: "visible-model"}})

	client := NewClient(WithRegistry(r))
	if got, want := client.AlternativeInstancesForModel("hidden-model", ""), []string{"other"}; !slices.Equal(got, want) {
		t.Fatalf("alternatives = %v, want %v", got, want)
	}
}

// TestAlternativeInstancesForModelAuthoritativeRosterHonorsVisibility pins that
// the roster match reads the same rows a caller's listing would. An account
// roster that carries the id while §5 hides it (the live layer says the row has
// no tools) is not evidence that the account serves it.
func TestAlternativeInstancesForModelAuthoritativeRosterHonorsVisibility(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	if err := githubcopilot.SaveAuth(state, "work", githubcopilot.AuthRecord{
		Instance: "work", Scheme: githubcopilot.AuthScheme, Version: 1,
		AccessToken: "access", CopilotToken: "copilot", AccountID: "account-1",
		ObtainedAt: time.Now().Add(-time.Hour), CopilotExpiry: time.Now().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithNoUserLayer(),
		registry.WithStateRoot(state),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"work": {Base: "github-copilot", Models: map[string]registry.Model{"no-tools-model": {}}},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	noTools := false
	r.ApplyLive("work", []registry.Model{{ID: "no-tools-model", Caps: registry.Caps{Tools: &noTools}}})

	client := NewClient(WithRegistry(r))
	if got := client.AlternativeInstancesForModel("no-tools-model", ""); len(got) != 0 {
		t.Fatalf("alternatives = %v, want none for a roster row the listing hides", got)
	}
}

// TestAlternativeInstancesForModelSkipsHiddenRows pins the candidate row's own
// visibility: a catalog row the provider hides is not a launchable route, so an
// instance that carries it hidden must not be offered as an alternative.
func TestAlternativeInstancesForModelSkipsHiddenRows(t *testing.T) {
	t.Parallel()
	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"hiddensrc":  {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"model": {Hidden: true}}},
			"visiblesrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"model": {}}},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := NewClient(WithRegistry(r))
	if got, want := client.AlternativeInstancesForModel("model", ""), []string{"visiblesrc"}; !slices.Equal(got, want) {
		t.Fatalf("alternatives = %v, want %v", got, want)
	}
}

// TestCodexRosterRefusalNamesAlternatives pins the Codex allowlist miss: the
// refusal keeps the registry's sentinel and allowlist text, and gains the other
// configured, credentialed instance that serves the id.
func TestCodexRosterRefusalNamesAlternatives(t *testing.T) {
	t.Parallel()
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"plan":   {Base: "openai-codex", Models: map[string]registry.Model{"allowed-model": {}}},
			"altsrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"wanted-model": {}}, Transport: registry.Transport{BaseURL: srv.URL + "/v1"}},
		}),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	client := NewClient(WithRegistry(r))

	_, cause := client.Resolve("plan/wanted-model")
	if !errors.Is(cause, registry.ErrCodexModelNotListed) {
		t.Fatalf("resolve = %v, want the Codex roster sentinel", cause)
	}
	err = client.CodexRosterRefusal("plan", "wanted-model", cause)
	if !errors.Is(err, registry.ErrCodexModelNotListed) {
		t.Fatalf("error = %v, want it to keep the Codex sentinel", err)
	}
	var notAvailable *ModelNotAvailableError
	if !errors.As(err, &notAvailable) {
		t.Fatalf("error = %T, want the typed model refusal", err)
	}
	if want := []string{"altsrc"}; !slices.Equal(notAvailable.Alternatives, want) {
		t.Fatalf("alternatives = %v, want %v", notAvailable.Alternatives, want)
	}
	if want := (registry.Ref{Instance: "altsrc", Model: "wanted-model"}).String(); !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not name %q", err.Error(), want)
	}
	other := errors.New("not a roster miss")
	if got := client.CodexRosterRefusal("plan", "wanted-model", other); got == nil || got.Error() != other.Error() {
		t.Fatalf("unrelated error = %v, want it returned unchanged", got)
	}
	if hits != 0 {
		t.Fatalf("network requests = %d, want 0", hits)
	}
}
