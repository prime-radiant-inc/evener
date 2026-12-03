package main

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// codexLiveListProtocol stands in for the responses protocol on a Codex
// instance: its live listing is the roster the test controls, with no HTTP.
type codexLiveListProtocol struct {
	id   string
	rows []registry.Model
	err  error
}

func (p codexLiveListProtocol) ID() string { return p.id }
func (codexLiveListProtocol) PrunablePaths() []string {
	return nil
}
func (codexLiveListProtocol) BuildBody(llm.Request, registry.Resolved) (map[string]any, error) {
	return map[string]any{}, nil
}
func (codexLiveListProtocol) Complete(context.Context, llm.Request, registry.Resolved) (llm.Response, error) {
	return llm.Response{}, nil
}
func (codexLiveListProtocol) Stream(context.Context, llm.Request, registry.Resolved) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (p codexLiveListProtocol) ListModels(context.Context, registry.Resolved) ([]registry.Model, error) {
	return p.rows, p.err
}
func (codexLiveListProtocol) CountTokens(context.Context, llm.Request, registry.Resolved) (int, error) {
	return 0, llm.ErrInputTokenCountUnsupported
}

// registerCodexLiveProtocol is idempotent: the protocol registry is
// process-global, so a repeated test run (-count>1) must not panic on an id
// it already holds.
func registerCodexLiveProtocol(p codexLiveListProtocol) {
	if _, ok := llm.ProtocolFor(p.ID()); ok {
		return
	}
	llm.RegisterProtocol(p)
}

func codexLiveClient(t *testing.T, protocolID string, extras map[string]registry.Provider) *llm.Client {
	t.Helper()
	instances := map[string]registry.Provider{
		"codex-plan": {Base: "openai-codex", Protocol: protocolID},
	}
	maps.Copy(instances, extras)
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(instances),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return llm.NewClient(llm.WithRegistry(r))
}

// TestBuildInitialProfileUsesLiveCodexRoster pins the restart path for a model
// the Codex backend serves but the bundled roster does not carry yet. A running
// session can select such a model because its client has the live listing; a
// restarted process resolves the persisted model before it ever lists, so the
// catalog-only allowlist rejected it. The build must consult the instance's
// live roster before rejecting the model the session was already using.
func TestBuildInitialProfileUsesLiveCodexRoster(t *testing.T) {
	const protocolID = "test-proto-codex-live-roster"
	registerCodexLiveProtocol(codexLiveListProtocol{id: protocolID, rows: []registry.Model{{ID: "gpt-reserve"}}})
	client := codexLiveClient(t, protocolID, nil)

	profile, startupListing, err := buildInitialProfile(context.Background(), client, cmdutil.ModelRef{Provider: "codex-plan", Model: "gpt-reserve"}, "", profileLaunch{})
	if err != nil {
		t.Fatalf("buildInitialProfile rejected a Codex model its instance lists live: %v", err)
	}
	if profile.ID() != "codex-plan" || profile.Model() != "gpt-reserve" {
		t.Fatalf("profile = %s/%s, want codex-plan/gpt-reserve", profile.ID(), profile.Model())
	}
	if startupListing == nil || startupListing.Instance != "codex-plan" || !startupListing.Listing.Usable {
		t.Fatalf("startup listing = %+v, want the usable codex-plan roster for reuse", startupListing)
	}
}

// TestBuildInitialProfileKeepsCodexRosterRejection pins the other side: a model
// the instance's live roster does not carry still fails with the registry's
// Codex sentinel.
func TestBuildInitialProfileKeepsCodexRosterRejection(t *testing.T) {
	const protocolID = "test-proto-codex-live-reject"
	registerCodexLiveProtocol(codexLiveListProtocol{id: protocolID, rows: []registry.Model{{ID: "gpt-5.6"}}})
	client := codexLiveClient(t, protocolID, nil)

	_, _, err := buildInitialProfile(context.Background(), client, cmdutil.ModelRef{Provider: "codex-plan", Model: "gpt-reserve"}, "", profileLaunch{})
	if !errors.Is(err, registry.ErrCodexModelNotListed) {
		t.Fatalf("error = %v, want the Codex roster sentinel", err)
	}
}

// TestBuildInitialProfileCodexUnreadableRosterNamesAlternatives pins the
// refusal where the Codex roster cannot be read at all (an account needing
// sign-in): the allowlist rejection still names the configured instance that
// serves the model, and both causes stay in the message.
func TestBuildInitialProfileCodexUnreadableRosterNamesAlternatives(t *testing.T) {
	const protocolID = "test-proto-codex-live-unreadable"
	registerCodexLiveProtocol(codexLiveListProtocol{id: protocolID, err: errors.New("sign-in required")})
	client := codexLiveClient(t, protocolID, map[string]registry.Provider{
		"altsrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"gpt-reserve": {}}},
	})

	_, _, err := buildInitialProfile(context.Background(), client, cmdutil.ModelRef{Provider: "codex-plan", Model: "gpt-reserve"}, "", profileLaunch{})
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
	alt := (registry.Ref{Instance: "altsrc", Model: "gpt-reserve"}).String()
	if !strings.Contains(err.Error(), alt) {
		t.Fatalf("error = %q, want it to name %s", err.Error(), alt)
	}
	if !strings.Contains(err.Error(), "sign-in required") {
		t.Fatalf("error = %q, want the listing failure to stay in the message", err.Error())
	}
}

// TestBuildInitialProfileCodexRosterRefusalNamesAlternatives pins the refusal a
// resumed Codex selection produces: it keeps the roster sentinel and names the
// other configured instance that serves the id, and a resume still adds the
// saved provider/model an omitted --model would reuse.
func TestBuildInitialProfileCodexRosterRefusalNamesAlternatives(t *testing.T) {
	const protocolID = "test-proto-codex-live-alternatives"
	registerCodexLiveProtocol(codexLiveListProtocol{id: protocolID, rows: []registry.Model{{ID: "gpt-5.6"}}})
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	client := codexLiveClient(t, protocolID, map[string]registry.Provider{
		"altsrc": {Base: "openai", APIKey: "k", Models: map[string]registry.Model{"gpt-reserve": {}}, Transport: registry.Transport{BaseURL: srv.URL + "/v1"}},
	})
	ref := cmdutil.ModelRef{Provider: "codex-plan", Model: "gpt-reserve"}

	_, _, err := buildInitialProfile(context.Background(), client, ref, "", profileLaunch{})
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
	alt := (registry.Ref{Instance: "altsrc", Model: "gpt-reserve"}).String()
	if !strings.Contains(err.Error(), alt) {
		t.Fatalf("error = %q, want it to name %s", err.Error(), alt)
	}
	if hits != 0 {
		t.Fatalf("network requests = %d, want 0", hits)
	}

	saved := cmdutil.ModelRef{Provider: "openai-codex", Model: "gpt-5.6"}
	_, _, err = buildInitialProfile(context.Background(), client, ref, "", profileLaunch{
		resuming: true, selectedModel: true,
		resumeProvider: saved.Provider, resumeModel: saved.Model,
	})
	if err == nil {
		t.Fatal("resume refusal = nil, want an error")
	}
	if !strings.Contains(err.Error(), alt) {
		t.Fatalf("resume error = %q, want it to keep naming %s", err.Error(), alt)
	}
	if !strings.Contains(err.Error(), saved.Qualified()) {
		t.Fatalf("resume error = %q, want the saved %s hint", err.Error(), saved.Qualified())
	}
}
