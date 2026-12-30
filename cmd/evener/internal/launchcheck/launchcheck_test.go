package launchcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/auth/openai/oaitest"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/execsupport/valueexpr"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

// listingOnlyAdapter stands in for a protocol's live listing without a
// network: a stalled endpoint waits out its context, and a healthy one answers
// its rows immediately.
type listingOnlyAdapter struct {
	name string
	list func(context.Context) ([]registry.Model, error)
}

func (a listingOnlyAdapter) Name() string { return a.name }

func (listingOnlyAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, errors.New("listing-only adapter does not complete")
}

func (listingOnlyAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a listingOnlyAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	return a.list(ctx)
}

// launchCheckRegistry installs a client built from the given providers.toml
// body on the launchCheckLoadClient seam.
//
// The client is the real one — cmdutil.LoadRegistry over the real providers
// file, no mocks — but its environment is a fixed table rather than the
// machine's. That matters because launchCheckModels lists every visible
// instance and implicit instances are conjured from the environment: an
// ambient TOGETHER_API_KEY would otherwise put api.together.ai in the loop.
// The one variable the table answers is OLLAMA_HOST, whose instance needs no
// credential and is therefore always visible; it points at a closed port so
// its listing fails instantly instead of reaching a real daemon.
func launchCheckRegistry(t *testing.T, cfg string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "providers.toml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	stateRoot := t.TempDir()
	env := map[string]string{"OLLAMA_HOST": "127.0.0.1:1"}

	withLaunchCheckLoadClient(t, func(stateDir string) (*llm.Client, error) {
		r, _, err := cmdutil.LoadRegistry(
			registry.WithConfigPath(cfgPath),
			registry.WithStateRoot(stateRoot),
			registry.WithOffline(true), registry.WithoutCache(),
			registry.WithEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok }),
		)
		if err != nil {
			return nil, err
		}
		return cmdutil.NewRegistryClient(r, stateDir), nil
	})
}

// launchCheckGateway starts a /models endpoint answering with status and body,
// declares it as the keyed "gw" instance in an isolated providers.toml, and
// installs a client built from that file on the launchCheckLoadClient seam.
func launchCheckGateway(t *testing.T, status int, body string, gwExtra ...string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	launchCheckRegistry(t, "[providers.gw]\nbase     = \"openai-compatible\"\nbase_url = \""+srv.URL+"/v1\"\napi_key  = \"test-key\"\n"+strings.Join(gwExtra, ""))
}

// launchCheckKeylessInstance declares an explicit instance on the openai
// preset with no key in the fixture's fixed environment: an explicit instance
// stays visible without a credential, so its listing runs and fails at the
// credential check before any request can leave the process.
func launchCheckKeylessInstance(t *testing.T) {
	t.Helper()
	launchCheckRegistry(t, "[providers.gw]\nbase = \"openai\"\n")
}

// decodeDiagnostics runs the launch check for the models contract and decodes
// the diagnostics it printed to stdout.
func decodeDiagnostics(t *testing.T) []appwire.ModelListDiagnostic {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", appwire.ProtocolVersion,
		"--models",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	var out struct {
		Diagnostics []appwire.ModelListDiagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	return out.Diagnostics
}

// gwDiagnostic returns the gw row of the models contract's diagnostics,
// failing the test when the listing produced none.
func gwDiagnostic(t *testing.T) appwire.ModelListDiagnostic {
	t.Helper()
	for _, got := range decodeDiagnostics(t) {
		if got.Provider == "gw" {
			return got
		}
	}
	t.Fatalf("diagnostics missing the gw entry")
	return appwire.ModelListDiagnostic{}
}

func TestLaunchCheckReportsProtocolAndValidatedModel(t *testing.T) {
	launchCheckGateway(t, http.StatusOK, `{"data":[{"id":"glm-5"}]}`)

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", appwire.ProtocolVersion,
		"--model", "gw/glm-5",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	var out struct {
		Protocol    string   `json:"protocol"`
		Provider    string   `json:"provider"`
		Model       string   `json:"model"`
		LaunchFlags []string `json:"launch_flags"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	if out.Protocol != appwire.ProtocolVersion || out.Provider != "gw" || out.Model != "glm-5" {
		t.Fatalf("launch check output=%+v", out)
	}
	for _, flag := range []string{"api-log", "provider-availability", "peer-messaging"} {
		if !slices.Contains(out.LaunchFlags, flag) {
			t.Errorf("launch_flags=%v, want %s", out.LaunchFlags, flag)
		}
	}
	// Literal check: catches a change to the ProtocolVersion constant value.
	if out.Protocol != "evener-appwire-v7" {
		t.Fatalf("out.Protocol=%q, want \"evener-appwire-v7\"", out.Protocol)
	}
}

func TestLaunchCheckRejectsPreviousProtocolVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{"--protocol", "evener-appwire-v2", "--json"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "unsupported appwire protocol") {
		t.Fatalf("RunLaunchCheck error = %v, want previous-protocol rejection", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("RunLaunchCheck wrote a contract for an incompatible protocol: %q", stdout.String())
	}
}

func TestLaunchCheckListsLiveModelsFromConfiguredProviders(t *testing.T) {
	launchCheckGateway(t, http.StatusOK, `{"data":[{"id":"gpt-live"},{"id":"text-embedding-3-small"}]}`)

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", appwire.ProtocolVersion,
		"--models",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	var out struct {
		Models []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"models"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	gw := map[string]bool{}
	for _, m := range out.Models {
		if m.Provider == "gw" {
			gw[m.Model] = true
		}
	}
	if !gw["gpt-live"] {
		t.Fatalf("models=%+v, want the served gpt-live", out.Models)
	}
	if gw["text-embedding-3-small"] {
		t.Fatalf("models=%+v, want the embedding id filtered out", out.Models)
	}
}

func TestLaunchCheckReportsModelEnumerationDiagnostics(t *testing.T) {
	launchCheckGateway(t, http.StatusForbidden, `{"error":"forbidden"}`)

	got := gwDiagnostic(t)
	// The picker prints the message inline ("gw — <message>"), so a listing
	// failure reports its class, not the endpoint's prose.
	if got.Source != "provider" || got.Title != "Provider error" || got.Message != "HTTP 403" {
		t.Fatalf("diagnostic=%+v", got)
	}
}

// The picker prints a provider's listing diagnostic inline under the model
// list. An endpoint that answers 404 with an HTML error page must not put
// that page's content in the list: the line stops at the status.
func TestLaunchCheckDiagnosticStopsA404PageAtTheStatusLine(t *testing.T) {
	page := "<html><head><title>404 Not Found</title></head><body>nginx: no such path</body></html>"
	launchCheckGateway(t, http.StatusNotFound, page)

	if got := gwDiagnostic(t); got.Message != "HTTP 404" {
		t.Fatalf("diagnostic message=%q, want the status line without the page content", got.Message)
	}
}

// A keyless explicit instance fails its listing at the credential check. The
// diagnostic must report the class ("no credential"), not the registry's
// whole remediation warning, which the picker would print under the list.
func TestLaunchCheckDiagnosticCompactsAMissingCredential(t *testing.T) {
	launchCheckKeylessInstance(t)

	if got := gwDiagnostic(t); got.Message != "no credential" {
		t.Fatalf("diagnostic message=%q, want the compact no-credential class", got.Message)
	}
}

// The google protocol buries a classified HTTP error under a ConfigurationError
// (reclassifyGemini's regional-Vertex remap, whose message quotes the provider
// verbatim). The picker's line must still stop at the wrapped status, not the
// wrapped prose.
func TestLaunchCheckDiagnosticFindsAStatusUnderAConfigurationWrapper(t *testing.T) {
	inner := llm.ClassifyHTTPError("models.list", http.StatusNotFound, nil,
		[]byte("Publisher model `projects/p/locations/us-central1/models/gemini-x` was not found"),
		registry.Resolved{Instance: "vtx"})
	err := &llm.ConfigurationError{
		Message: "a global-only model under a regional location needs `global`; provider said: " + inner.Error(),
		Cause:   inner,
	}

	if got := launchCheckModelDiagnostic("vtx", err).Message; got != "HTTP 404" {
		t.Fatalf("diagnostic message=%q, want the wrapped HTTP 404 class", got)
	}
}

// A joined error's branches must not hide a status. The errors.Join node
// answers only Unwrap() []error — which errors.Unwrap cannot descend into —
// and errors.As stops at the first llm.Error in branch order, so a status
// behind a status-zero sibling in the join needs a branch-aware walk.
func TestLaunchCheckDiagnosticFindsAStatusBehindAJoinedSibling(t *testing.T) {
	inner := llm.ClassifyHTTPError("models.list", http.StatusNotFound, nil,
		[]byte("Publisher model `projects/p/locations/us-central1/models/gemini-x` was not found"),
		registry.Resolved{Instance: "vtx"})
	err := &llm.ConfigurationError{
		Message: "a global-only model under a regional location needs `global`; provider said: " + inner.Error(),
		Cause:   errors.Join(&llm.ConfigurationError{Message: "regional endpoint unusable"}, inner),
	}

	if got := launchCheckModelDiagnostic("vtx", err).Message; got != "HTTP 404" {
		t.Fatalf("diagnostic message=%q, want the status from the joined sibling branch", got)
	}
}

// An exhausted allowance is its own class, more specific than the status it
// arrives on (429, or a provider's 403 billing-cycle exhaustion): the line
// names the spent allowance, and the distinct title must survive the
// compaction too.
func TestLaunchCheckDiagnosticNamesAnExhaustedAllowance(t *testing.T) {
	body := []byte(`{"error":{"code":"usage_limit_reached","message":"The usage limit has been reached"}}`)
	err := llm.ClassifyHTTPError("models.list", http.StatusTooManyRequests, nil, body, registry.Resolved{Instance: "gw"})

	diag := launchCheckModelDiagnostic("gw", err)
	if diag.Message != "usage limit reached" {
		t.Fatalf("diagnostic message=%q, want the exhausted-allowance class", diag.Message)
	}
	if diag.Title != "Usage limit reached" {
		t.Fatalf("diagnostic title=%q, want the distinct usage-limit title", diag.Title)
	}
}

// The quota class must not swallow every 429: an ordinary rate limit keeps
// the bare status, or a throttled listing would read as a spent allowance.
func TestLaunchCheckDiagnosticKeepsAnOrdinaryRateLimitAtTheStatus(t *testing.T) {
	body := []byte(`{"error":{"code":"rate_limit_exceeded","message":"Rate limit reached for gpt-4o"}}`)
	err := llm.ClassifyHTTPError("models.list", http.StatusTooManyRequests, nil, body, registry.Resolved{Instance: "gw"})

	if got := launchCheckModelDiagnostic("gw", err).Message; got != "HTTP 429" {
		t.Fatalf("diagnostic message=%q, want the bare status for an ordinary rate limit", got)
	}
}

func TestLaunchCheckModelDiagnosticRedactsEnvSecrets(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	t.Setenv("OPENAI_API_KEY", "sk-launch-secret")
	diag := launchCheckModelDiagnostic("openai", errors.New("provider rejected credential sk-launch-secret in https://sk-launch-secret@example.test"))
	if strings.Contains(diag.Message, "sk-launch-secret") {
		t.Fatalf("diagnostic leaked secret: %+v", diag)
	}
	if !strings.Contains(diag.Message, "[redacted]") {
		t.Fatalf("diagnostic did not redact secret: %+v", diag)
	}
}

func TestLaunchCheckRejectsModelMissingFromLiveProviderList(t *testing.T) {
	launchCheckGateway(t, http.StatusOK, `{"data":[{"id":"gpt-live"}]}`)

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", appwire.ProtocolVersion,
		"--model", "gw/gpt-stale",
		"--json",
	}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected stale model rejection")
	}
	if !strings.Contains(err.Error(), "model gw/gpt-stale is not available") {
		t.Fatalf("error=%v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout=%q, want empty on failure", stdout.String())
	}
}

func TestLaunchCheckAcceptsModelWhenProviderCannotEnumerateModels(t *testing.T) {
	launchCheckGateway(t, http.StatusForbidden, `{"error":"forbidden"}`)

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", appwire.ProtocolVersion,
		"--model", "gw/gpt-5.5",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	var out struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	if out.Provider != "gw" || out.Model != "gpt-5.5" {
		t.Fatalf("launch check output=%+v", out)
	}
}

func TestLaunchCheckRejectsProtocolMismatch(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", "evener-appwire-v0",
		"--model", "gw/free",
		"--json",
	}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected protocol mismatch")
	}
	if !strings.Contains(err.Error(), "unsupported appwire protocol") {
		t.Fatalf("error=%v", err)
	}
}

// A model ref naming an instance the registry does not have is rejected by
// the resolver's own error.
func TestLaunchCheckRejectsUnknownInstance(t *testing.T) {
	launchCheckGateway(t, http.StatusOK, `{"data":[{"id":"glm-5"}]}`)

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", appwire.ProtocolVersion,
		"--model", "missing/some-model",
		"--json",
	}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected unknown instance error")
	}
	if !strings.Contains(err.Error(), "unknown instance") {
		t.Fatalf("error=%v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout=%q, want empty on failure", stdout.String())
	}
}

// TestLaunchCheckSeesOnlyTheDeclaredInstances pins the suite's hermeticity:
// the launch check lists every visible registry instance, and implicit
// instances are conjured from the environment, so a provider key that happens
// to be exported on the machine running the tests would put a real endpoint in
// the loop. The fixture's client must see the declared gateway and nothing
// else that could be reached over the network.
func TestLaunchCheckSeesOnlyTheDeclaredInstances(t *testing.T) {
	// A key the old hand-listed sweep did not clear.
	t.Setenv("TOGETHER_API_KEY", "sk-ambient-must-not-leak")
	launchCheckGateway(t, http.StatusOK, `{"data":[{"id":"glm-5"}]}`)

	client, err := launchCheckLoadClient("")
	if err != nil {
		t.Fatalf("launchCheckLoadClient: %v", err)
	}
	for _, inst := range client.Registry().Instances() {
		if inst.Hidden {
			continue
		}
		if inst.Name != "gw" && inst.Name != "ollama" {
			t.Errorf("visible instance %q (base URL %q) came from the ambient environment; the launch check would list it over the network",
				inst.Name, inst.BaseURL)
		}
	}
}

// TestLaunchCheckCarriesResolvedWarnings proves the resolved-row notes the
// registry attaches (a global-only Gemini under a regional Vertex location)
// survive into the launch contract's models, which is the hub picker's primary
// source. A config built on the vertex preset with models_endpoint "-" makes
// the listing registry-only: no network, but the rows resolve with warnings.
func TestLaunchCheckCarriesResolvedWarnings(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "providers.toml")
	if err := os.WriteFile(cfgPath, []byte(`
[providers.vtx]
base = "google-vertex"
models_endpoint = "-"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	stateRoot := t.TempDir()
	env := map[string]string{
		"GOOGLE_VERTEX_PROJECT":  "p",
		"GOOGLE_VERTEX_LOCATION": "us-central1",
		"OLLAMA_HOST":            "127.0.0.1:1",
	}

	old := launchCheckLoadClient
	t.Cleanup(func() { launchCheckLoadClient = old })
	launchCheckLoadClient = func(stateDir string) (*llm.Client, error) {
		r, _, err := cmdutil.LoadRegistry(
			registry.WithConfigPath(cfgPath),
			registry.WithStateRoot(stateRoot),
			registry.WithOffline(true), registry.WithoutCache(),
			registry.WithEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok }),
		)
		if err != nil {
			return nil, err
		}
		return cmdutil.NewRegistryClient(r, stateDir), nil
	}

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", appwire.ProtocolVersion,
		"--models",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	var out struct {
		Models []struct {
			Provider string   `json:"provider"`
			Model    string   `json:"model"`
			Warnings []string `json:"warnings"`
		} `json:"models"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	for _, m := range out.Models {
		if m.Provider != "vtx" || m.Model != "gemini-3.5-flash" {
			continue
		}
		if !slices.ContainsFunc(m.Warnings, func(w string) bool {
			return strings.Contains(w, "regional Vertex location")
		}) {
			t.Fatalf("gemini-3.5-flash warnings=%v, want the regional-location note", m.Warnings)
		}
		return
	}
	t.Fatalf("models=%+v, want vtx/gemini-3.5-flash", out.Models)
}

// The launch check validates that a ref resolves — a read, not a launch:
// a command-bearing credential is the child's first request to spend
// (spec §10.1), and a preflight that minted would prompt the user's
// password manager with no session launched.
func TestLaunchCheckNeverMintsCommandCredentials(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "token", nil
	}
	client := launchCheckClient(t, map[string]registry.Provider{
		"gw": {
			Base: "openai-compatible", APIKey: "$(gw-mint)",
			Transport: registry.Transport{BaseURL: "http://127.0.0.1:9/v1"},
			Models:    map[string]registry.Model{"house-model": {}},
		},
	})
	oldLoad := launchCheckLoadClient
	launchCheckLoadClient = func(string) (*llm.Client, error) { return client, nil }
	t.Cleanup(func() { launchCheckLoadClient = oldLoad })

	if err := validateLaunchCheckProfile(cmdutil.ModelRef{Provider: "gw", Model: "house-model"}); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Fatalf("the launch check executed the credential command %d time(s); the child's first request owns the mint (spec §10.1)", runs)
	}
}

// The launch contract's model list serves a command-credentialed
// instance's registry rows — every advertised fact, no credential
// materialized — and leaves its live listing to the child, mirroring the
// hub picker (spec §10.1).
func TestLaunchCheckModelsServesCommandCredentialedRowsWithoutMinting(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "token", nil
	}
	client := launchCheckClient(t, map[string]registry.Provider{
		"gw": {
			Base: "openai-compatible", APIKey: "$(gw-mint)",
			Transport:    registry.Transport{BaseURL: "http://127.0.0.1:9/v1"},
			Models:       map[string]registry.Model{"house-model": {}},
			DefaultModel: "house-model",
		},
	})
	oldLoad := launchCheckLoadClient
	launchCheckLoadClient = func(string) (*llm.Client, error) { return client, nil }
	t.Cleanup(func() { launchCheckLoadClient = oldLoad })

	models, _, err := launchCheckModels()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range models {
		if m.Provider == "gw" && m.Model == "house-model" {
			found = true
			if m.InstanceDefault {
				t.Fatal("the mint-free command-credentialed listing has no usable live listing; its rows must stay unmarked")
			}
		}
	}
	if !found {
		t.Fatalf("the launch contract's model list dropped the command-credentialed instance's registry rows: %+v", models)
	}
	if runs != 0 {
		t.Fatalf("the model list executed the credential command %d time(s); skipping the live fetch must skip the mint", runs)
	}
}

// The hub shells out `evener launch-check --model` before every spawn:
// that preflight never mints either (spec §10.1) — the child's first
// request owns the mint, so a command-credentialed launch validates
// structurally and no live listing is fetched with a credential the hub
// cannot materialize.
func TestRunLaunchCheckModelNeverMintsCommandCredentials(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "token", nil
	}
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			hits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-live"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	launchCheckRegistry(t, "[providers.gw]\nbase     = \"openai-compatible\"\nbase_url = \""+srv.URL+"/v1\"\napi_key  = '''$(gw-mint)'''\n"+
		"[providers.gw.models.\"gpt-live\"]\n")

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{"--protocol", appwire.ProtocolVersion, "--model", "gw/gpt-live", "--json"}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("RunLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	if runs != 0 {
		t.Fatalf("the preflight executed the credential command %d time(s); the child's first request owns the mint (spec §10.1)", runs)
	}
	if hits != 0 {
		t.Fatal("the preflight fetched a live listing with a credential it never materialized")
	}
}

// A disabled row refuses the launch on the command-credentialed path too:
// the structural validation the mint-free boundary substitutes must keep
// the disabled-model refusal, not just the liveness it replaces.
func TestRunLaunchCheckRejectsDisabledCommandCredentialedModel(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	valueexpr.RunCommand = func(string, []string) (string, error) {
		return "token", nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	launchCheckRegistry(t, "[providers.gw]\nbase     = \"openai-compatible\"\nbase_url = \""+srv.URL+"/v1\"\napi_key  = '''$(gw-mint)'''\n"+
		"[providers.gw.models.\"gpt-live\"]\ndisabled = true\n")

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{"--protocol", appwire.ProtocolVersion, "--model", "gw/gpt-live", "--json"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected the disabled model to refuse the launch")
	}
	if !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("error=%v, want it to name the disablement", err)
	}
}

// markedInstanceDefaults maps "provider/model" to true for every row carrying
// the instance-default marker.
func markedInstanceDefaults(rows []appwire.ModelDescriptor) map[string]bool {
	marked := map[string]bool{}
	for _, row := range rows {
		if row.InstanceDefault {
			marked[row.Provider+"/"+row.Model] = true
		}
	}
	return marked
}

// launchCheckModelServer serves the same model ids at every /models endpoint
// and fails any other path.
func launchCheckModelServer(t *testing.T, ids ...string) *httptest.Server {
	t.Helper()
	data := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		data = append(data, map[string]string{"id": id})
	}
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The picker learns each instance's configured default from the instance's own
// usable listing, never from the globally selected instance: here both
// instances share the ids first and chosen, team defaults to chosen, and the
// global default is other, whose own default is first.
func TestLaunchCheckModelsMarksUsableInstanceDefault(t *testing.T) {
	srv := launchCheckModelServer(t, "first", "chosen")
	launchCheckRegistry(t, `
default = "other"
[providers.team]
base = "openai-compatible"
base_url = "`+srv.URL+`/team/v1"
api_key = "test-key"
default_model = "chosen"
[providers.other]
base = "openai-compatible"
base_url = "`+srv.URL+`/other/v1"
api_key = "test-key"
default_model = "first"
`)

	var stdout, stderr bytes.Buffer
	if err := RunLaunchCheck([]string{"--protocol", appwire.ProtocolVersion, "--models", "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("runLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	var out struct {
		Models []appwire.ModelDescriptor `json:"models"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	rows := out.Models

	marked := markedInstanceDefaults(rows)
	want := map[string]bool{"team/chosen": true, "other/first": true}
	if !reflect.DeepEqual(marked, want) {
		t.Fatalf("instance defaults = %v, want %v", marked, want)
	}
}

// The hub decodes this contract straight into appwire.ModelDescriptor
// (listEvenerLaunchModelContract in cmd/evener-hub/spawn.go), so the marker
// must survive that exact decode: a producer-side test against
// launchCheckModel would still pass if the wire tag stopped matching the
// camelCase AppWire field.
func TestLaunchCheckInstanceDefaultSurvivesAppWireDecode(t *testing.T) {
	srv := launchCheckModelServer(t, "first", "chosen")
	launchCheckRegistry(t, `
[providers.team]
base = "openai-compatible"
base_url = "`+srv.URL+`/team/v1"
api_key = "test-key"
default_model = "chosen"
`)

	var stdout, stderr bytes.Buffer
	if err := RunLaunchCheck([]string{"--protocol", appwire.ProtocolVersion, "--models", "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("runLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	var out struct {
		Models []appwire.ModelDescriptor `json:"models"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	marked := map[string]bool{}
	for _, model := range out.Models {
		if model.InstanceDefault {
			marked[model.Provider+"/"+model.Model] = true
		}
	}
	want := map[string]bool{"team/chosen": true}
	if !reflect.DeepEqual(marked, want) {
		t.Fatalf("appwire instance defaults = %v, want %v (models: %+v)", marked, want, out.Models)
	}
}

// A default configured on the instance itself and one inherited from the
// provider catalog are both the instance's usable configured default.
func TestLaunchCheckModelsMarksInheritedAndOverriddenDefaults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/inherit/"):
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.6"}]}`))
		case strings.HasPrefix(r.URL.Path, "/override/"):
			_, _ = w.Write([]byte(`{"data":[{"id":"chosen"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	launchCheckRegistry(t, `
[providers.inherit]
base = "openai"
base_url = "`+srv.URL+`/inherit/v1"
api_key = "test-key"
[providers.override]
base = "openai"
base_url = "`+srv.URL+`/override/v1"
api_key = "test-key"
default_model = "chosen"
`)

	models, _, err := launchCheckModels()
	if err != nil {
		t.Fatal(err)
	}
	marked := markedInstanceDefaults(models)
	want := map[string]bool{"inherit/gpt-5.6": true, "override/chosen": true}
	if !reflect.DeepEqual(marked, want) {
		t.Fatalf("instance defaults = %v, want %v (models: %+v)", marked, want, models)
	}
}

// An alias default and a namespaced default are matched by the identity the
// listing emits, not by stripping or rewriting the configured id.
func TestLaunchCheckModelsMarksAliasAndNamespacedDefaults(t *testing.T) {
	srv := launchCheckModelServer(t, "first", "chosen", "vendor/chosen")
	launchCheckRegistry(t, `
[providers.aliaser]
base = "openai-compatible"
base_url = "`+srv.URL+`/aliaser/v1"
api_key = "test-key"
default_model = "house-alias"
[providers.aliaser.models.house-alias]
alias_of = "first"
[providers.aliaser.models.first]
[providers.namespaced]
base = "openai-compatible"
base_url = "`+srv.URL+`/namespaced/v1"
api_key = "test-key"
default_model = "vendor/chosen"
`)

	models, _, err := launchCheckModels()
	if err != nil {
		t.Fatal(err)
	}
	marked := markedInstanceDefaults(models)
	want := map[string]bool{"aliaser/house-alias": true, "namespaced/vendor/chosen": true}
	if !reflect.DeepEqual(marked, want) {
		t.Fatalf("instance defaults = %v, want %v (models: %+v)", marked, want, models)
	}
	if marked["aliaser/first"] {
		t.Fatalf("the alias target was marked instead of the configured default: %v", marked)
	}
}

// A default that is absent from the listing, configured as unavailable, or
// disabled authorizes no automatic selection.
func TestLaunchCheckModelsLeavesAbsentAndDisabledDefaultsUnmarked(t *testing.T) {
	srv := launchCheckModelServer(t, "first", "chosen")
	launchCheckRegistry(t, `
[providers.absent]
base = "openai-compatible"
base_url = "`+srv.URL+`/absent/v1"
api_key = "test-key"
[providers.unavailable]
base = "openai-compatible"
base_url = "`+srv.URL+`/unavailable/v1"
api_key = "test-key"
default_model = "gone"
[providers.disabled]
base = "openai-compatible"
base_url = "`+srv.URL+`/disabled/v1"
api_key = "test-key"
default_model = "chosen"
[providers.disabled.models.chosen]
disabled = true
`)

	models, _, err := launchCheckModels()
	if err != nil {
		t.Fatal(err)
	}
	if marked := markedInstanceDefaults(models); len(marked) != 0 {
		t.Fatalf("instance defaults = %v, want none (models: %+v)", marked, models)
	}
	for _, m := range models {
		if m.Provider == "disabled" && m.Model == "chosen" {
			t.Fatalf("a disabled default was listed: %+v", models)
		}
	}
}

// A static fallback is display-only: it keeps the row visible but never
// authorizes automatic selection.
func TestLaunchCheckModelsLeavesStaticFallbackDefaultsUnmarked(t *testing.T) {
	const models = `
[providers.emptylive.models.first]
[providers.emptylive.models.chosen]
`
	t.Run("empty live listing", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[]}`))
		}))
		t.Cleanup(srv.Close)
		launchCheckRegistry(t, `
[providers.emptylive]
base = "openai-compatible"
base_url = "`+srv.URL+`/v1"
api_key = "test-key"
default_model = "chosen"
`+models)

		rows, _, err := launchCheckModels()
		if err != nil {
			t.Fatal(err)
		}
		if marked := markedInstanceDefaults(rows); len(marked) != 0 {
			t.Fatalf("instance defaults = %v, want none from an unusable live listing (rows: %+v)", marked, rows)
		}
		listed := map[string]bool{}
		for _, row := range rows {
			if row.Provider == "emptylive" {
				listed[row.Model] = true
			}
		}
		if !listed["chosen"] || !listed["first"] {
			t.Fatalf("static fallback rows were not preserved for display: %+v", rows)
		}
	})

	t.Run("unsupported listing", func(t *testing.T) {
		launchCheckRegistry(t, `
[providers.emptylive]
base = "openai-compatible"
base_url = "http://127.0.0.1:9/v1"
models_endpoint = "-"
api_key = "test-key"
default_model = "chosen"
`+models)

		rows, _, err := launchCheckModels()
		if err != nil {
			t.Fatal(err)
		}
		if marked := markedInstanceDefaults(rows); len(marked) != 0 {
			t.Fatalf("instance defaults = %v, want none from an unsupported listing (rows: %+v)", marked, rows)
		}
		listed := map[string]bool{}
		for _, row := range rows {
			if row.Provider == "emptylive" {
				listed[row.Model] = true
			}
		}
		if !listed["chosen"] || !listed["first"] {
			t.Fatalf("static fallback rows were not preserved for display: %+v", rows)
		}
	})

	t.Run("failed listing", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
		}))
		t.Cleanup(srv.Close)
		launchCheckRegistry(t, `
[providers.failed]
base = "openai-compatible"
base_url = "`+srv.URL+`/v1"
api_key = "test-key"
default_model = "chosen"
`)

		rows, diagnostics, err := launchCheckModels()
		if err != nil {
			t.Fatal(err)
		}
		if marked := markedInstanceDefaults(rows); len(marked) != 0 {
			t.Fatalf("instance defaults = %v, want none from a failed listing (rows: %+v)", marked, rows)
		}
		found := false
		for _, diag := range diagnostics {
			if diag.Provider == "failed" {
				found = true
			}
		}
		if !found {
			t.Fatalf("diagnostics = %+v, want the failed listing", diagnostics)
		}
	})
}

// A default that names a genuinely hidden chat model is excluded by the
// registry's hidden policy (distinct from the non-chat identity filter): the
// hidden row is absent while its visible companion stays listed, and neither
// carries the marker.
func TestLaunchCheckModelsLeavesHiddenDefaultUnmarked(t *testing.T) {
	const (
		hiddenDefault = "amazon.nova-pro-v1:0"
		companion     = "anthropic.claude-opus-5"
	)
	srv := launchCheckModelServer(t, hiddenDefault, companion)
	launchCheckRegistry(t, `
[providers.bed]
base = "amazon-bedrock"
base_url = "`+srv.URL+`/v1"
models_endpoint = "/models"
api_key = "test-key"
default_model = "`+hiddenDefault+`"
`)

	// The fixture's precondition: a chat model the resolved catalog marks
	// Hidden, beside a visible chat companion.
	client, err := launchCheckLoadClient("")
	if err != nil {
		t.Fatal(err)
	}
	hidden, err := client.Registry().ResolveInstanceModelFacts("bed", hiddenDefault)
	if err != nil {
		t.Fatalf("resolve hidden fixture: %v", err)
	}
	if !hidden.Model.Hidden || !registry.IsChatModelID(hiddenDefault) {
		t.Fatalf("fixture precondition: %q must be a hidden chat model (hidden=%v)", hiddenDefault, hidden.Model.Hidden)
	}
	visible, err := client.Registry().ResolveInstanceModelFacts("bed", companion)
	if err != nil {
		t.Fatalf("resolve companion fixture: %v", err)
	}
	if visible.Model.Hidden || !registry.IsChatModelID(companion) {
		t.Fatalf("fixture precondition: %q must be a visible chat model (hidden=%v)", companion, visible.Model.Hidden)
	}

	rows, _, err := launchCheckModels()
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, row := range rows {
		if row.Provider == "bed" {
			listed[row.Model] = true
		}
	}
	if !listed[companion] {
		t.Fatalf("visible companion was not listed: %+v", rows)
	}
	if listed[hiddenDefault] {
		t.Fatalf("hidden default was listed: %+v", rows)
	}
	if marked := markedInstanceDefaults(rows); len(marked) != 0 {
		t.Fatalf("instance defaults = %v, want none when the default is hidden (rows: %+v)", marked, rows)
	}
}

// A default that names a non-chat row is excluded by the identity filter, not
// by the hidden policy: it stays absent and unmarked.
func TestLaunchCheckModelsLeavesNonChatDefaultUnmarked(t *testing.T) {
	srv := launchCheckModelServer(t, "first", "text-embedding-3-small")
	launchCheckRegistry(t, `
[providers.embed]
base = "openai-compatible"
base_url = "`+srv.URL+`/v1"
api_key = "test-key"
default_model = "text-embedding-3-small"
`)

	rows, _, err := launchCheckModels()
	if err != nil {
		t.Fatal(err)
	}
	if marked := markedInstanceDefaults(rows); len(marked) != 0 {
		t.Fatalf("instance defaults = %v, want none for a non-chat default (rows: %+v)", marked, rows)
	}
}

// The hub decodes the contract straight into appwire.ModelDescriptor, and the
// spawn composer builds its effort options from those fields
// (catalogEffortLevels in the web spawn pane). A live listing's per-model
// effort ladder must survive that exact decode, or the composer falls back to
// a generic ladder that omits the model's real levels — max missing at start
// while the running session's picker offers it.
func TestLaunchCheckEffortLevelsSurviveAppWireDecode(t *testing.T) {
	launchCheckGateway(t, http.StatusOK, `{"data":[
		{"id":"glm-5.3","reasoning":{"supported_efforts":["low","high","max"]}},
		{"id":"plain"},
		{"id":"no-reasoning","supported_parameters":["tools"]}
	]}`)

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", appwire.ProtocolVersion,
		"--models",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	var out struct {
		Models []appwire.ModelDescriptor `json:"models"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	rows := map[string]appwire.ModelDescriptor{}
	for _, m := range out.Models {
		if m.Provider == "gw" {
			rows[m.Model] = m
		}
	}

	glm, ok := rows["glm-5.3"]
	if !ok {
		t.Fatalf("models=%+v, want the served glm-5.3", out.Models)
	}
	if !reflect.DeepEqual(glm.ReasoningEffortLevels, []string{"low", "high", "max"}) {
		t.Fatalf("glm-5.3 reasoningEffortLevels=%v, want the ladder the listing stated", glm.ReasoningEffortLevels)
	}
	// The runtime clamps its unset medium up to the next supported tier.
	if glm.DefaultReasoningEffort != "high" {
		t.Fatalf("glm-5.3 defaultReasoningEffort=%q, want high", glm.DefaultReasoningEffort)
	}
	if glm.SupportsReasoning == nil || !*glm.SupportsReasoning {
		t.Fatalf("glm-5.3 supportsReasoning=%v, want the stated reasoning capability", glm.SupportsReasoning)
	}

	plain, ok := rows["plain"]
	if !ok {
		t.Fatalf("models=%+v, want the served plain", out.Models)
	}
	if len(plain.ReasoningEffortLevels) != 0 || plain.SupportsReasoning != nil {
		t.Fatalf("plain must carry no reasoning facts the listing did not state: %+v", plain)
	}

	noReasoning, ok := rows["no-reasoning"]
	if !ok {
		t.Fatalf("models=%+v, want the served no-reasoning", out.Models)
	}
	if noReasoning.SupportsReasoning == nil || *noReasoning.SupportsReasoning {
		t.Fatalf("no-reasoning supportsReasoning=%v, want an explicit false", noReasoning.SupportsReasoning)
	}
	if len(noReasoning.ReasoningEffortLevels) != 0 {
		t.Fatalf("no-reasoning must offer no levels: %+v", noReasoning)
	}
}

// The contract's model row is an appwire.ModelDescriptor: a capability the
// resolved row states — its context window, token limits, tools, vision,
// costs — must reach the composer through the launch contract with no
// synchronized field-by-field edit, the way the effort ladder did not before
// 52315a95de and the rest of the descriptor still does not.
func TestLaunchCheckModelsCarryEveryDescriptorCapability(t *testing.T) {
	launchCheckGateway(t, http.StatusOK, `{"data":[
		{"id":"glm-5.3","context_window":200000,"max_input_tokens":190000,"max_output_tokens":32000,
		 "supported_parameters":["tools"],
		 "architecture":{"input_modalities":["text","image"]},
		 "pricing":{"prompt":"0.000003","completion":"0.000015"}}
	]}`)

	var stdout, stderr bytes.Buffer
	err := RunLaunchCheck([]string{
		"--protocol", appwire.ProtocolVersion,
		"--models",
		"--json",
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runLaunchCheck: %v stderr=%s", err, stderr.String())
	}
	var out struct {
		Models []appwire.ModelDescriptor `json:"models"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("decode stdout %q: %v", stdout.String(), err)
	}
	var row appwire.ModelDescriptor
	for _, m := range out.Models {
		if m.Provider == "gw" && m.Model == "glm-5.3" {
			row = m
		}
	}
	if row.Model != "glm-5.3" {
		t.Fatalf("models=%+v, want the served glm-5.3", out.Models)
	}
	if row.ContextWindow == nil || *row.ContextWindow != 200000 {
		t.Fatalf("glm-5.3 contextWindow=%v, want the stated 200000", row.ContextWindow)
	}
	if row.MaxInputTokens == nil || *row.MaxInputTokens != 190000 {
		t.Fatalf("glm-5.3 maxInputTokens=%v, want the stated 190000", row.MaxInputTokens)
	}
	if row.MaxOutputTokens == nil || *row.MaxOutputTokens != 32000 {
		t.Fatalf("glm-5.3 maxOutputTokens=%v, want the stated 32000", row.MaxOutputTokens)
	}
	if row.SupportsTools == nil || !*row.SupportsTools {
		t.Fatalf("glm-5.3 supportsTools=%v, want the advertised tools support", row.SupportsTools)
	}
	if row.SupportsVision == nil || !*row.SupportsVision {
		t.Fatalf("glm-5.3 supportsVision=%v, want the advertised image modality", row.SupportsVision)
	}
	if row.InputCostPerMillion == nil || *row.InputCostPerMillion != 3 {
		t.Fatalf("glm-5.3 inputCostPerMillion=%v, want the stated prompt price per million", row.InputCostPerMillion)
	}
	if row.OutputCostPerMillion == nil || *row.OutputCostPerMillion != 15 {
		t.Fatalf("glm-5.3 outputCostPerMillion=%v, want the stated completion price per million", row.OutputCostPerMillion)
	}
}

// The mint-free rows the contract serves for a command-credentialed instance
// carry the row's authored ladder too, so the composer's effort options come
// from the same facts whichever branch listed the row.
func TestLaunchCheckModelsCarriesEffortLevelsForCommandCredentialedRows(t *testing.T) {
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	client := launchCheckClient(t, map[string]registry.Provider{
		"gw": {
			Base: "openai-compatible", APIKey: "$(gw-mint)",
			Transport: registry.Transport{BaseURL: "http://127.0.0.1:9/v1"},
			Models: map[string]registry.Model{
				"house-model": {Caps: registry.Caps{EffortValues: []string{"low", "high", "xhigh", "max"}}},
			},
		},
	})
	oldLoad := launchCheckLoadClient
	launchCheckLoadClient = func(string) (*llm.Client, error) { return client, nil }
	t.Cleanup(func() { launchCheckLoadClient = oldLoad })

	models, _, err := launchCheckModels()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		if m.Provider == "gw" && m.Model == "house-model" {
			if !reflect.DeepEqual(m.ReasoningEffortLevels, []string{"low", "high", "xhigh", "max"}) {
				t.Fatalf("house-model reasoningEffortLevels=%v, want the authored ladder", m.ReasoningEffortLevels)
			}
			return
		}
	}
	t.Fatalf("models=%+v, want gw/house-model", models)
}

// TestLaunchCheckSequentialStallsKeepHealthyRowsInChildBudget is the control
// for the shared listing budget. The hub kills a launch check at 30s. Each
// non-Copilot route gets an 8s listing budget and runs concurrently, so two
// stalled non-Copilot endpoints finish together at 8s instead of summing to
// 16s, leaving room for healthy rows inside the 30s child budget. A Copilot
// route keeps its 15s session-exchange budget.
func TestLaunchCheckSequentialStallsKeepHealthyRowsInChildBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := func() registry.Provider {
			return registry.Provider{
				Base: "openai", Protocol: registry.ProtocolOpenAIChat, Surface: registry.SurfaceGeneric,
				APIKey: "k",
				Transport: registry.Transport{
					Auth: registry.AuthBearer, BaseURL: "http://stalled.example.test",
					Endpoint: "/chat/completions", ModelsEndpoint: "/models",
					CountTokensEndpoint: registry.EndpointUnsupported,
				},
				Models: map[string]registry.Model{"m": {ID: "m"}},
			}
		}
		reg, err := registry.Load(
			registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
			registry.WithStateRoot(t.TempDir()),
			registry.WithEnv(func(string) (string, bool) { return "", false }),
			registry.WithInstances(map[string]registry.Provider{
				"stalled-a": provider(),
				"stalled-b": provider(),
				"healthy":   provider(),
			}),
		)
		if err != nil {
			t.Fatalf("registry: %v", err)
		}
		client := llm.NewClient(llm.WithRegistry(reg))
		stall := func(ctx context.Context) ([]registry.Model, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		client.Register(listingOnlyAdapter{name: "stalled-a", list: stall})
		client.Register(listingOnlyAdapter{name: "stalled-b", list: stall})
		client.Register(listingOnlyAdapter{name: "healthy", list: func(context.Context) ([]registry.Model, error) {
			return []registry.Model{{ID: "healthy-model"}}, nil
		}})
		// Ollama is always visible and needs no credential; answer its
		// listing locally so the bubble never touches a real endpoint.
		client.Register(listingOnlyAdapter{name: "ollama", list: func(context.Context) ([]registry.Model, error) {
			return nil, nil
		}})
		oldLoad := launchCheckLoadClient
		launchCheckLoadClient = func(string) (*llm.Client, error) { return client, nil }
		t.Cleanup(func() { launchCheckLoadClient = oldLoad })

		start := time.Now()
		models, diagnostics, err := launchCheckModels()
		if err != nil {
			t.Fatalf("launchCheckModels: %v", err)
		}
		if elapsed := time.Since(start); elapsed != 8*time.Second {
			t.Fatalf("two stalled non-Copilot listings took %s, want 8s of the 30s child budget", elapsed)
		}
		if len(diagnostics) != 2 {
			t.Fatalf("diagnostics = %v, want one per stalled endpoint", diagnostics)
		}
		for _, m := range models {
			if m.Provider == "healthy" && m.Model == "healthy-model" {
				return
			}
		}
		t.Fatalf("models = %+v, want the healthy provider's row after the two stalls", models)
	})
}
