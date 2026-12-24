package main

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm/registry"
)

// providersTestEnv isolates `evener providers` from the developer's machine: a
// temp config root the commands read and write, a temp state root, and a
// registry whose environment holds only what the case sets. It returns the
// config root (the directory holding providers.toml and credentials.toml).
func providersTestEnv(t *testing.T, env map[string]string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, name := range curatedProviderEnvVars(t) {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
	root := filepath.Join(home, "evener")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// curatedProviderEnvVars is every environment variable the curated registry
// reads for a provider: each provider's api_key_env list and the {VAR}
// placeholders its transport substitutes. The list is enumerated from the
// registry itself rather than hand-written, so a provider added to the
// overlay is isolated here with no edit — and the isolation is the real
// process environment the CLI reads, not a lookup function injected past it.
func curatedProviderEnvVars(t *testing.T) []string {
	t.Helper()
	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithNoUserLayer(),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatalf("enumerate curated provider variables: %v", err)
	}
	seen := map[string]bool{}
	var names []string
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		names = append(names, name)
	}
	for _, id := range r.ProviderIDs() {
		p, ok := r.Provider(id)
		if !ok {
			continue
		}
		for _, name := range p.APIKeyEnv {
			add(name)
		}
		for _, name := range p.Transport.VarsEnv {
			add(name)
		}
	}
	if len(names) == 0 {
		t.Fatal("the curated registry declares no provider variables; the isolation below would be vacuous")
	}
	return names
}

func writeProvidersToml(t *testing.T, root, body string) string {
	t.Helper()
	path := filepath.Join(root, "providers.toml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// openAIProbeServer answers the three endpoints spec §11.2's probe touches:
// the model listing, Chat Completions (accepted), and Responses (a 400 that
// names the max-tokens field, which is inconclusive rather than unsupported).
func openAIProbeServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
		case "/chat/completions":
			_, _ = w.Write([]byte(`{"id":"c","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		case "/responses":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Unsupported parameter: 'max_output_tokens'","type":"invalid_request_error","param":"max_output_tokens"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// unreachableEndpoint returns an http:// address that answers every connection
// with a network error and keeps its port bound for the whole test.
//
// The obvious way to fake "nothing is listening" — bind an ephemeral port, note
// the address, close the listener — frees the port, and another test's server
// can be handed it before the probe connects. When that happened the probe got
// a real HTTP answer and read the endpoint as "unsupported" for one protocol
// while the others saw a refused connection. Holding the listener open keeps
// the port out of the pool; closing each accepted connection without a reply
// gives the probe an immediate network error instead of a protocol verdict, so
// the probe never waits out its request timeout.
func unreachableEndpoint(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for unreachable endpoint: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return "http://" + ln.Addr().String()
}

func TestProvidersListShowsInstancesCredentialSourcesAndStrayEntries(t *testing.T) {
	const envKey = "credential-sentinel:groq:unprinted"
	const storedKey = "credential-sentinel:work:unprinted"
	const brokenKey = "credential-sentinel:broken:unprinted"
	root := providersTestEnv(t, map[string]string{"GROQ_API_KEY": envKey})
	path := writeProvidersToml(t, root, "[providers.work]\nbase = \"openai\"\nbase_url = \"https://gw.example.com/v1\"\n\n[providers.broken_kimi]\nbase = \"missing-registry-id\"\n")
	creds := "schema = 1\n[providers.kimi]\napi_key = \"old\"\n[providers.broken_kimi]\napi_key = \"" + brokenKey + "\"\n[providers.work]\napi_key = \"" + storedKey + "\"\n"
	if err := os.WriteFile(filepath.Join(root, "credentials.toml"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"list"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("list: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"groq", "openai-chat", "env:GROQ_API_KEY", "work", "store", "https://gw.example.com/v1", path} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, envKey) || strings.Contains(out, storedKey) || strings.Contains(out, brokenKey) ||
		strings.Contains(stderr.String(), envKey) || strings.Contains(stderr.String(), storedKey) || strings.Contains(stderr.String(), brokenKey) {
		t.Fatalf("list prints credential sources, never values (spec §11.2):\n%s", out)
	}
	if !strings.Contains(stderr.String(), `"kimi"`) {
		t.Fatalf("stray entries are reported (spec §14.1):\n%s", stderr.String())
	}
	// An isolated broken provider keeps its stored key without being flagged as
	// stray, while an undeclared entry ("kimi") is still flagged.
	r, _, err := loadCLIRegistry()
	if err != nil {
		t.Fatalf("loadCLIRegistry: %v", err)
	}
	var strayOut bytes.Buffer
	reportStrayCredentials(r, []string{"broken_kimi", "kimi", "work"}, r.Instances(), &strayOut)
	if !strings.Contains(strayOut.String(), `"kimi"`) {
		t.Fatalf("undeclared entry missing from stray report:\n%s", strayOut.String())
	}
	if strings.Contains(strayOut.String(), `"broken_kimi"`) {
		t.Fatalf("isolated broken provider flagged as stray:\n%s", strayOut.String())
	}
}

// TestProvidersListReportsShadowedEnvVar covers the shadow relation
// CredentialSource cannot express on its own: WORK_API_KEY set in the
// environment while a stored key outranks it (spec §10). Before this note,
// `evener providers list` gave no sign the exported variable was doing
// nothing (issue #712).
func TestProvidersListReportsShadowedEnvVar(t *testing.T) {
	root := providersTestEnv(t, map[string]string{"WORK_API_KEY": "env-secret-val"})
	writeProvidersToml(t, root, "[providers.work]\nbase = \"openai\"\nbase_url = \"https://gw.example.com/v1\"\n")
	creds := "schema = 1\n[providers.work]\napi_key = \"store-secret-val\"\n"
	if err := os.WriteFile(filepath.Join(root, "credentials.toml"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"list"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("list: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "WORK_API_KEY") {
		t.Fatalf("missing shadowed env var note in\n%s", out)
	}
	if strings.Contains(out, "env-secret-val") || strings.Contains(out, "store-secret-val") {
		t.Fatalf("list prints credential sources, never values (spec §11.2):\n%s", out)
	}
}

// The tri-state's third state is visible, not silent (spec §14.1).
func TestProvidersListReportsAnEmptyProvidersConfigAsNoUserLayer(t *testing.T) {
	providersTestEnv(t, map[string]string{"EVENER_PROVIDERS_CONFIG": ""})
	t.Setenv("EVENER_PROVIDERS_CONFIG", "")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"list"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("list: %v\n%s", err, stderr.String())
	}
	if note, _, _ := strings.Cut(stdout.String(), "\n"); !strings.Contains(note, envvars.EVENERProvidersConfig.Name) {
		t.Fatalf("the empty tri-state must name %s in the user-layer line:\n%s", envvars.EVENERProvidersConfig.Name, stdout.String())
	}
}

// Flag day (spec §14.1): the CLI exits with the pointer rather than starting
// against an implicit-only registry the user did not ask for.
func TestProvidersListOnAnOldSchemaFileIsTheFlagDayError(t *testing.T) {
	root := providersTestEnv(t, nil)
	path := writeProvidersToml(t, root, "[instances.openai]\ntype = \"openai\"\n")

	var stdout, stderr bytes.Buffer
	err := runProviders([]string{"list"}, nil, &stdout, &stderr)
	if err == nil {
		t.Fatalf("an old-schema providers.toml must fail the command; stdout:\n%s", stdout.String())
	}
	if !errors.Is(err, registry.ErrOldSchema) || !strings.Contains(err.Error(), path) {
		t.Fatalf("error must be the §14.1 pointer naming the file: %v", err)
	}
}

func TestProvidersListCheckReportsLiveReachability(t *testing.T) {
	srv := openAIProbeServer(t)
	// Every instance is checked, so the one implicit instance that needs no
	// credential (ollama) is pointed at the same server rather than the
	// developer's machine.
	root := providersTestEnv(t, map[string]string{"OLLAMA_HOST": srv.URL})
	writeProvidersToml(t, root, "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \""+srv.URL+"\"\n")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"list", "--check"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("list --check: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "LIVE") || !strings.Contains(out, "ok (1 models)") {
		t.Fatalf("--check must report live reachability:\n%s", out)
	}
	// An instance whose endpoint answers badly is a row, not a failed command:
	// ollama's URL carries the /v1 the test server does not serve.
	if !strings.Contains(out, "error: ") {
		t.Fatalf("--check must report an unreachable instance in its own row:\n%s", out)
	}
}

func TestProvidersProbeReportsProtocols(t *testing.T) {
	srv := openAIProbeServer(t)
	root := providersTestEnv(t, nil)
	writeProvidersToml(t, root, "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \""+srv.URL+"\"\n")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"probe", "gw"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("probe: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "openai-chat: ok") || !strings.Contains(out, "openai-responses: inconclusive") || !strings.Contains(out, "m1") {
		t.Fatalf("report:\n%s", out)
	}
	// Discovered models are printed, never written (spec §11.2).
	l, _, err := registry.ReadConfigFile(filepath.Join(root, "providers.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Providers["gw"].Models) != 0 || l.Providers["gw"].Protocol != "" {
		t.Fatalf("a probe without --write changed the entry: %+v", l.Providers["gw"])
	}
}

// An endpoint that never answered says nothing about the protocol: a refused
// connection is an error, not a verdict that the protocol is unsupported.
func TestProvidersProbeReportsAnUnreachableEndpointAsAnError(t *testing.T) {
	// An address that refuses every connection while the test runs, so no other
	// test's server can be handed its port between the probes.
	addr := unreachableEndpoint(t)

	root := providersTestEnv(t, nil)
	writeProvidersToml(t, root, "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \""+addr+"\"\ndefault_model = \"m1\"\n")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"probe", "gw"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("probe: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "openai-chat: error") || !strings.Contains(out, "openai-responses: error") {
		t.Fatalf("an unreachable endpoint must be reported as an error:\n%s", out)
	}
	if strings.Contains(out, "unsupported") {
		t.Fatalf("unsupported is for provider-side rejections only:\n%s", out)
	}
}

// A 200 that carries no Responses events is the provider saying the model does
// not speak this protocol (llm.UnsupportedEndpointError), not a network
// failure: it is a verdict the endpoint gave, so it reads as unsupported.
func TestProvidersProbeReportsAnEndpointThatServedNoEventsAsUnsupported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.6"}]}`))
			return
		}
		// 200 OK on the stream endpoint, and not one event.
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	providersTestEnv(t, map[string]string{"OPENAI_CODEX_BASE_URL": srv.URL})
	codexRecord(t, filepath.Join(os.Getenv("XDG_STATE_HOME"), "evener"), "openai-codex")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"probe", "openai-codex"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("probe: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "openai-responses: unsupported") {
		t.Fatalf("an endpoint that answered 200 with no events gave a verdict, not a network failure:\n%s", out)
	}
	// The same server breaks the Chat Completions stream a different way — it
	// ends without completing — and that really is the probe's own error. The
	// verdict is only for the endpoint's own "I serve nothing here".
	if !strings.Contains(out, "openai-chat: error") {
		t.Fatalf("a stream that ended without completion is not a protocol verdict:\n%s", out)
	}
}

// Only the two OpenAI protocols are interchangeable: every other protocol is
// probed as itself alone (spec §11.2).
func TestProvidersProbeOnANonOpenAIProtocolProbesOnlyItsOwn(t *testing.T) {
	srv := openAIProbeServer(t)
	root := providersTestEnv(t, map[string]string{"ANTHROPIC_API_KEY": "sk"})
	writeProvidersToml(t, root, "[providers.anth]\nbase = \"anthropic\"\nbase_url = \""+srv.URL+"\"\n")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"probe", "anth"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("probe: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "anthropic: ") {
		t.Fatalf("the instance's own protocol must be probed:\n%s", out)
	}
	if strings.Contains(out, "openai-chat") || strings.Contains(out, "openai-responses") {
		t.Fatalf("an anthropic instance must not be probed on the OpenAI protocols:\n%s", out)
	}
}

// The probe judges the instance the way its own requests resolve: a default
// model row that pins a protocol is the shape the listing and every probe
// request speak, so the probe tries that protocol as itself, not the
// provider head's pair (spec §11.2).
func TestProvidersProbeUsesTheDefaultRowProtocol(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
		case "/messages":
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	root := providersTestEnv(t, nil)
	writeProvidersToml(t, root, "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \""+srv.URL+"\"\ndefault_model = \"m1\"\n\n[providers.gw.models.\"m1\"]\nprotocol = \"anthropic\"\n")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"probe", "gw"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("probe: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "anthropic: ok") {
		t.Fatalf("the default row's protocol must be the probe's own candidate:\n%s", out)
	}
	if strings.Contains(out, "openai-chat") || strings.Contains(out, "openai-responses") {
		t.Fatalf("a default row pinning anthropic must not be probed on the OpenAI protocols:\n%s", out)
	}
}

func TestProvidersProbeWriteRecordsTheOneProtocolThatSucceeded(t *testing.T) {
	srv := openAIProbeServer(t)
	root := providersTestEnv(t, nil)
	path := writeProvidersToml(t, root, "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \""+srv.URL+"\"\n")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"probe", "gw", "--write"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("probe --write: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "wrote protocol = openai-chat to "+path) {
		t.Fatalf("probe --write must say what it wrote:\n%s", stdout.String())
	}
	l, exists, err := registry.ReadConfigFile(path)
	if err != nil || !exists || l.Providers["gw"].Protocol != "openai-chat" {
		t.Fatalf("written entry: %v %v %+v", err, exists, l.Providers["gw"])
	}
}

// Both protocols working is not a discovery: the registry's own choice
// stands, and providers.toml is left alone (spec §11.2).
func TestProvidersProbeWriteKeepsTheRegistryChoiceWhenBothProtocolsWork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
		case "/chat/completions":
			_, _ = w.Write([]byte(`{"id":"c","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		case "/responses":
			_, _ = w.Write([]byte(`{"id":"resp_1","model":"m1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"pong"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	root := providersTestEnv(t, nil)
	body := "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \"" + srv.URL + "\"\n"
	path := writeProvidersToml(t, root, body)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"probe", "gw", "--write"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("probe --write: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "openai-chat: ok") || !strings.Contains(out, "openai-responses: ok") {
		t.Fatalf("both protocols must be reported working:\n%s", out)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("providers.toml must be untouched: %v\n%s", err, after)
	}
}

// No protocol working records nothing either — a probe writes only what it
// learned (spec §11.2).
func TestProvidersProbeWriteRecordsNothingWhenNoProtocolWorks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	root := providersTestEnv(t, nil)
	path := writeProvidersToml(t, root, "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \""+srv.URL+"\"\n")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"probe", "gw", "--write"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("probe --write: %v\n%s", err, stderr.String())
	}
	l, _, err := registry.ReadConfigFile(path)
	if err != nil || l.Providers["gw"].Protocol != "" {
		t.Fatalf("providers.toml must be untouched: %v %+v", err, l.Providers["gw"])
	}
}

// An implicit instance is authored nowhere, so the probe reloads it from the
// curated record of the same id (spec §5.1).
func TestProvidersProbeAnImplicitInstanceWithNoAuthoredEntry(t *testing.T) {
	srv := openAIProbeServer(t)
	providersTestEnv(t, map[string]string{"GROQ_API_KEY": "gk", "GROQ_BASE_URL": srv.URL})

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"probe", "groq"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("probe: %v\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "openai-chat: ok") {
		t.Fatalf("an implicit instance must be probed through its curated record:\n%s", stdout.String())
	}
}

// Flag day (spec §14.1): a write command reads the file first, so an
// old-schema providers.toml stops it before anything is written.
func TestProvidersWriteCommandsRefuseAnOldSchemaFileBeforeWriting(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"add", []string{"add", "gw", "--base", "openai", "--base-url", "https://gw.example.com/v1"}},
		{"probe --write", []string{"probe", "openai", "--write"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The base URL is pinned at a dead local port: the command must
			// exit before it probes anything, and a regression that got past
			// that must still not reach the real endpoint.
			root := providersTestEnv(t, map[string]string{"OPENAI_API_KEY": "sk", "OPENAI_BASE_URL": "http://127.0.0.1:1/v1"})
			body := "[instances.openai]\ntype = \"openai\"\n"
			path := writeProvidersToml(t, root, body)

			var stdout, stderr bytes.Buffer
			err := runProviders(tt.args, nil, &stdout, &stderr)
			if err == nil {
				t.Fatalf("an old-schema providers.toml must stop the command; stdout:\n%s", stdout.String())
			}
			if !errors.Is(err, registry.ErrOldSchema) {
				t.Fatalf("error must be the §14.1 flag-day error: %v", err)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil || string(after) != body {
				t.Fatalf("the file must be untouched: %v\n%s", readErr, after)
			}
		})
	}
}

func TestProvidersAddWritesEntryAndSkipsProbeWithoutCredential(t *testing.T) {
	root := providersTestEnv(t, nil)
	endpoint, requests := countingEndpoint(t)

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"add", "gw", "--base", "openai", "--base-url", endpoint,
		"--protocol", "openai-chat", "--surface", "generic",
		"--credential-header", "Authorization=Bearer $PORTKEY_KEY"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("add: %v\n%s", err, stderr.String())
	}
	l, exists, err := registry.ReadConfigFile(filepath.Join(root, "providers.toml"))
	if err != nil || !exists || l.Providers["gw"].CredentialHeaders["Authorization"] != "Bearer $PORTKEY_KEY" || l.Providers["gw"].Protocol != "openai-chat" {
		t.Fatalf("written entry: %v %v %+v", err, exists, l.Providers["gw"])
	}
	out := stdout.String()
	if !strings.Contains(out, "PORTKEY_KEY") {
		t.Fatalf("add prints what to set when no credential resolves:\n%s", out)
	}
	if got := requests.Load(); got != 0 || reportsProbeVerdicts(out) {
		t.Fatalf("add probed an instance no credential resolves (%d requests):\n%s", got, out)
	}
	// An entry carrying credential_headers never reaches the store or the
	// environment (spec §10 resolution order), so suggesting them would send
	// the user down a dead end — only PORTKEY_KEY resolves this instance.
	if strings.Contains(out, "GW_API_KEY") || strings.Contains(out, "--api-key-env") {
		t.Fatalf("the pointer must not suggest layers this entry can never reach:\n%s", out)
	}
}

func TestProvidersAddConfigRootAvailability(t *testing.T) {
	clearConfigEnv := func(t *testing.T) {
		t.Helper()
		for _, name := range []string{"XDG_STATE_HOME", "EVENER_PROVIDERS_CONFIG", "EVENER_CREDENTIALS_CONFIG"} {
			t.Setenv(name, "")
			os.Unsetenv(name)
		}
		// Relative bases name no config root.
		t.Setenv("HOME", "home")
		t.Setenv("XDG_CONFIG_HOME", "xdg")
	}
	t.Run("no config root refuses the write", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		clearConfigEnv(t)
		var stdout, stderr bytes.Buffer
		err := runProviders([]string{"add", "gw", "--base", "openai", "--base-url", "https://gw.example.com/v1", "--no-probe"}, nil, &stdout, &stderr)
		if err == nil {
			t.Fatal("add succeeded without a config location")
		}
		if _, err := os.Stat(filepath.Join(dir, ".config", "evener", "providers.toml")); !os.IsNotExist(err) {
			t.Fatalf("add wrote a cwd config file: %v", err)
		}
	})
	t.Run("home config root writes and reloads", func(t *testing.T) {
		home := t.TempDir()
		t.Chdir(t.TempDir())
		clearConfigEnv(t)
		t.Setenv("HOME", home)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		var stdout, stderr bytes.Buffer
		if err := runProviders([]string{"add", "gw", "--base", "openai", "--base-url", "https://gw.example.com/v1", "--no-probe"}, nil, &stdout, &stderr); err != nil {
			t.Fatalf("add: %v\n%s", err, stderr.String())
		}
		if _, err := os.Stat(filepath.Join(home, ".config", "evener", "providers.toml")); err != nil {
			t.Fatalf("providers.toml was not written under HOME: %v", err)
		}
		r, _, err := loadCLIRegistry()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.ResolveInstance("gw"); err != nil {
			t.Fatalf("the reloaded registry does not resolve the added instance: %v", err)
		}
	})
}

// The pointer is printed when it is the truth: an entry with no api_key and
// no credential_headers really is resolved by the store or the environment.
func TestProvidersAddPrintsTheCredentialPointerWhenItHelps(t *testing.T) {
	providersTestEnv(t, nil)
	endpoint, requests := countingEndpoint(t)
	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"add", "gw", "--base", "openai", "--base-url", endpoint}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("add: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"GW_API_KEY", "--api-key-env", "credentials.toml [providers.gw]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
	if got := requests.Load(); got != 0 || reportsProbeVerdicts(out) {
		t.Fatalf("add probed an instance no credential resolves (%d requests):\n%s", got, out)
	}
}

// The pointer names the store, --api-key-env, and the hub's credentials pane:
// the layers a key-based scheme resolves from. An instance that signs in some
// other way resolves from none of them, and its own warning already names the
// real fix, so the pointer must stay out of its way (spec §5.1, §9.5).
func TestProvidersAddSkipsTheCredentialPointerForSchemesItCannotHelp(t *testing.T) {
	for _, tt := range []struct {
		name string
		base string
	}{
		{name: "oauth-openai-codex", base: "openai-codex"},
		{name: "gcp-adc", base: "google-vertex"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			providersTestEnv(t, nil)
			var stdout, stderr bytes.Buffer
			if err := runProviders([]string{"add", "work", "--base", tt.base}, nil, &stdout, &stderr); err != nil {
				t.Fatalf("add: %v\n%s", err, stderr.String())
			}
			out := stdout.String()
			if strings.Contains(out, "WORK_API_KEY") || strings.Contains(out, "--api-key-env") {
				t.Fatalf("the pointer must not suggest layers this scheme can never reach:\n%s", out)
			}
		})
	}
}

// A probe that cannot run is a report, not a failed add: providers.toml
// changed, so a script must not see the command fail.
func TestProvidersAddExitsZeroWhenTheProbeCannotRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	root := providersTestEnv(t, nil)

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"add", "gw", "--base", "openai-compatible", "--base-url", srv.URL}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("the entry was written, so add succeeded: %v", err)
	}
	if !strings.Contains(stdout.String(), filepath.Join(root, "providers.toml")) {
		t.Fatalf("the write must still be reported:\n%s", stdout.String())
	}
	if stderr.Len() == 0 {
		t.Fatal("the probe failure must be reported on stderr")
	}
	l, exists, err := registry.ReadConfigFile(filepath.Join(root, "providers.toml"))
	if err != nil || !exists || l.Providers["gw"].Base != "openai-compatible" {
		t.Fatalf("the entry must survive a failed probe: %v %v %+v", err, exists, l.Providers["gw"])
	}
}

// The NAME half of a credential header is an HTTP header token on this
// surface as on the pane, so neither authors a header the other would refuse.
func TestProvidersAddRefusesACredentialHeaderNameThatIsNotAToken(t *testing.T) {
	root := providersTestEnv(t, nil)
	var stdout, stderr bytes.Buffer
	err := runProviders([]string{"add", "bad", "--base", "openai", "--credential-header", "Bad Name=Bearer $PORTKEY_KEY"}, nil, &stdout, &stderr)
	if err == nil {
		t.Fatal("a credential header name that is not an HTTP token is refused")
	}
	if _, statErr := os.Stat(filepath.Join(root, "providers.toml")); !os.IsNotExist(statErr) {
		t.Fatalf("a refused add wrote providers.toml (stat err = %v)", statErr)
	}
}

// --api-key-env names the environment variable holding the key, so a key
// typed there is refused on this surface as on the pane. The accepted shape
// (`GW_KEY`) is pinned by
// TestProvidersAddNoProbeWritesWithoutTouchingTheEndpoint.
func TestProvidersAddRefusesAnAPIKeyEnvThatIsNotAVariableName(t *testing.T) {
	root := providersTestEnv(t, nil)
	var stdout, stderr bytes.Buffer
	err := runProviders([]string{"add", "bad", "--base", "openai", "--api-key-env", "sk-live-abc"}, nil, &stdout, &stderr)
	if err == nil {
		t.Fatal("an --api-key-env that is not an environment variable name is refused")
	}
	if strings.Contains(err.Error(), "sk-live-abc") {
		t.Fatalf("the refusal must not echo the value: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "providers.toml")); !os.IsNotExist(statErr) {
		t.Fatalf("a refused add wrote providers.toml (stat err = %v)", statErr)
	}
}

// Secrets never appear on the command line (spec §11.2): a credential header
// carries $VARIABLE references, never the key itself. The accepted shape
// (`Bearer $PORTKEY_KEY`) is pinned by
// TestProvidersAddWritesEntryAndSkipsProbeWithoutCredential.
func TestProvidersAddRefusesALiteralCredentialHeader(t *testing.T) {
	for _, tt := range []struct {
		name   string
		header string
		secret string
	}{
		{"no reference at all", "Authorization=Bearer literal-secret", "literal-secret"},
		{"a literal key smuggled beside a reference", "Authorization=Bearer sk-live-abc$X", "sk-live-abc"},
		{"a literal key as its own word", "Authorization=Bearer sk-live-abc $X", "sk-live-abc"},
		{"an unterminated reference", "Authorization=Bearer ${PORTKEY", "${PORTKEY"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := providersTestEnv(t, nil)
			var stdout, stderr bytes.Buffer
			err := runProviders([]string{"add", "bad", "--base", "openai", "--credential-header", tt.header}, nil, &stdout, &stderr)
			if err == nil {
				t.Fatal("a credential header that is not a $VARIABLE reference is refused")
			}
			if strings.Contains(err.Error(), tt.secret) || strings.Contains(stdout.String(), tt.secret) || strings.Contains(stderr.String(), tt.secret) {
				t.Fatalf("the refusal must not echo the value: %v %q %q", err, stdout.String(), stderr.String())
			}
			if _, statErr := os.Stat(filepath.Join(root, "providers.toml")); !os.IsNotExist(statErr) {
				t.Fatalf("a refused add wrote providers.toml (stat err = %v)", statErr)
			}
		})
	}
}

func TestProvidersAddRefusesABadNameAnUnknownBaseAndADuplicate(t *testing.T) {
	root := providersTestEnv(t, nil)
	writeProvidersToml(t, root, "[providers.gw]\nbase = \"openai\"\nbase_url = \"https://gw.example.com/v1\"\n")

	for _, tt := range []struct {
		name string
		args []string
		want error
	}{
		{"invalid name", []string{"add", "Work", "--base", "openai"}, errInvalidInstanceName},
		{"missing base", []string{"add", "work"}, errBaseRequired},
		{"unknown base", []string{"add", "work", "--base", "nope"}, errUnknownBaseProvider},
		{"duplicate", []string{"add", "gw", "--base", "openai"}, errInstanceExists},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runProviders(tt.args, nil, &stdout, &stderr)
			if !errors.Is(err, tt.want) {
				t.Fatalf("add = %v, want %v", err, tt.want)
			}
		})
	}
}

// A no-probe add still writes and still says what resolved (spec §11.2).
func TestProvidersAddNoProbeWritesWithoutTouchingTheEndpoint(t *testing.T) {
	root := providersTestEnv(t, map[string]string{"GW_KEY": "k"})
	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"add", "gw", "--base", "openai", "--base-url", "http://127.0.0.1:1/v1",
		"--api-key-env", "GW_KEY", "--var", "REGION=eu", "--no-probe"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("add --no-probe: %v\n%s", err, stderr.String())
	}
	l, _, err := registry.ReadConfigFile(filepath.Join(root, "providers.toml"))
	if err != nil {
		t.Fatal(err)
	}
	gw := l.Providers["gw"]
	if len(gw.APIKeyEnv) != 1 || gw.APIKeyEnv[0] != "GW_KEY" || gw.Transport.Vars["REGION"] != "eu" {
		t.Fatalf("written entry: %+v", gw)
	}
	if strings.Contains(stdout.String(), registry.InstanceKeyEnvVar("gw")) {
		t.Fatalf("GW_KEY resolves the credential, so add must not point at %s:\n%s", registry.InstanceKeyEnvVar("gw"), stdout.String())
	}
}

func TestProvidersUsageAndUnknownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := runProviders(nil, nil, &stdout, &stderr); err != nil {
		t.Fatalf("no arguments prints usage: %v", err)
	}
	for _, want := range []string{"list", "probe", "add"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("usage must list %q:\n%s", want, stderr.String())
		}
	}
	stderr.Reset()
	err := runProviders([]string{"nope"}, nil, &stdout, &stderr)
	if unknown, ok := errors.AsType[*unknownSubcommandError](err); !ok || unknown.name != "nope" {
		t.Fatalf("unknown command = %v, want an unknownSubcommandError naming nope", err)
	}
}

func TestProvidersDispatchesFromTopLevel(t *testing.T) {
	providersTestEnv(t, nil)
	var stdout, stderr bytes.Buffer
	handled, label, err := dispatchCLICommand([]string{"providers", "list"}, strings.NewReader(""), &stdout, &stderr)
	if !handled || label != "evener providers" || err != nil {
		t.Fatalf("dispatch = %v %q %v", handled, label, err)
	}
	if !strings.Contains(stdout.String(), "NAME") {
		t.Fatalf("list ran through the dispatcher:\n%s", stdout.String())
	}
}

// TestProvidersListAndModelsInspectRedactBaseURLUserinfo: a base_url may carry
// userinfo, and commit 0c027c23a already classified that as credential
// material for the API log. `models inspect` output is what gets pasted into a
// bug report, so neither the record nor the request skeleton may echo it.
func TestProvidersListAndModelsInspectRedactBaseURLUserinfo(t *testing.T) {
	root := providersTestEnv(t, nil)
	// The endpoint is a local server: inspect lists the instance's models.
	host := strings.TrimSuffix(strings.TrimPrefix(gatewayModelsServer(t, 0), "http://"), "/v1")
	writeProvidersToml(t, root, "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \"http://user:hunter2@"+host+"/v1\"\nauth = \"none\"\n")

	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"list"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("providers list: %v\n%s", err, stderr.String())
	}
	if strings.Contains(stdout.String(), "hunter2") {
		t.Fatalf("providers list echoed base_url userinfo:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), host) {
		t.Fatalf("providers list dropped the endpoint host entirely:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := runModels([]string{"inspect", "gw/anything"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("models inspect: %v\n%s", err, stderr.String())
	}
	if strings.Contains(stdout.String(), "hunter2") {
		t.Fatalf("models inspect echoed base_url userinfo:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), host) {
		t.Fatalf("models inspect dropped the endpoint host entirely:\n%s", stdout.String())
	}
}

// Adding an instance without --protocol resolves the base's default silently;
// the report must say which protocol the instance ended up on and that
// --protocol can pick another, so the choice is visible at the moment it is
// made (the groq3 case: base = "groq" landed on openai-chat with nothing
// saying openai-responses existed).
func TestProvidersAddNamesTheDefaultedProtocol(t *testing.T) {
	providersTestEnv(t, nil)
	var stdout, stderr bytes.Buffer
	if err := runProviders([]string{"add", "g3", "--base", "groq"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("add: %v\n%s", err, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"g3: protocol openai-chat", "--protocol", "openai-responses"} {
		if !strings.Contains(out, want) {
			t.Fatalf("defaulted add must name the protocol and the override:\nmissing %q in\n%s", want, out)
		}
	}

	stdout.Reset()
	stderr.Reset()
	if err := runProviders([]string{"add", "g4", "--base", "groq", "--protocol", "openai-responses"}, nil, &stdout, &stderr); err != nil {
		t.Fatalf("add with protocol: %v\n%s", err, stderr.String())
	}
	out = stdout.String()
	if !strings.Contains(out, "g4: protocol openai-responses") {
		t.Fatalf("chosen protocol must still be confirmed:\n%s", out)
	}
	if strings.Contains(out, "--protocol") {
		t.Fatalf("no override hint when the user already chose:\n%s", out)
	}
}

// countingEndpoint is an endpoint that answers nothing useful and counts the
// requests it receives, so a test can tell whether a command probed it.
func countingEndpoint(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1", &requests
}

// reportsProbeVerdicts reports whether `evener providers` output carries a
// probe's per-protocol "<protocol>: <verdict>" lines.
func reportsProbeVerdicts(out string) bool {
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "openai-chat:") || strings.HasPrefix(line, "openai-responses:") {
			return true
		}
	}
	return false
}
