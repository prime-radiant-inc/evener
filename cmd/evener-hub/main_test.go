package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/hubendpoint"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
)

func TestPrintHubEnvVars(t *testing.T) {
	var buf bytes.Buffer
	printHubEnvVars(&buf)
	out := buf.String()

	// Each documented var must appear on its own line alongside a
	// non-empty Summary; otherwise dropping the description from the
	// format string would silently pass.
	wantSummary := map[string]string{
		"EVENER_PROVIDERS_CONFIG": "Path to providers.toml.",
		"EVENER_STATE_DIR":        "Overrides the per-invocation project/session state directory",
		"OPENAI_API_KEY":          "OpenAI API key.",
		"ANTHROPIC_API_KEY":       "Anthropic API key.",
		"GEMINI_API_KEY":          "Google Gemini API key; checked before GOOGLE_API_KEY.",
		"GOOGLE_API_KEY":          "Google Gemini API key fallback.",
		"OPENROUTER_API_KEY":      "OpenRouter API key.",
	}

	if !strings.Contains(out, "<ID>_API_KEY / <ID>_BASE_URL") {
		t.Fatalf("hub env help does not point at per-instance provider vars: %s", out)
	}

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for name, summary := range wantSummary {
		var line string
		for _, l := range lines {
			if strings.HasPrefix(strings.TrimSpace(l), name) {
				line = l
				break
			}
		}
		if line == "" {
			t.Errorf("output missing %q:\n%s", name, out)
			continue
		}
		if !strings.Contains(line, summary) {
			t.Errorf("line for %q missing summary %q: got %q", name, summary, line)
		}
		// The description must follow the name, not just appear somewhere
		// on the line: trimming the name must leave non-empty help text.
		_, after, _ := strings.Cut(line, name)
		rest := strings.TrimSpace(after)
		if rest == "" {
			t.Errorf("line for %q has no description text: got %q", name, line)
		}
	}
}

func TestCurrentExecutable(t *testing.T) {
	// The documented contract is to prefer os.Executable(), which always
	// returns an absolute path. Verify absoluteness so that a mutation
	// that drops the os.Executable() branch and falls back to os.Args[0]
	// (which may be relative) is detected.
	exe := currentExecutable()
	if exe == "" {
		t.Fatal("currentExecutable() returned empty string")
	}
	if !filepath.IsAbs(exe) {
		t.Fatalf("currentExecutable() = %q, want an absolute path (os.Executable() preference)", exe)
	}
}

func TestRunMainHelpReturnsNil(t *testing.T) {
	var stderr bytes.Buffer
	err := runMain([]string{"--help"}, &stderr, defaultMainDeps())
	if err != nil {
		t.Fatalf("runMain(--help) err = %v, want nil", err)
	}
	// The usage lists the hub's flags.
	if !strings.Contains(stderr.String(), "-addr") {
		t.Fatalf("help output missing usage:\n%s", stderr.String())
	}
}

func TestParseHubOptionsAcceptsAppWireTracePath(t *testing.T) {
	var stderr bytes.Buffer
	opts, err := parseHubOptions([]string{"-appwire-trace", "/tmp/hub-appwire.jsonl"}, &stderr)
	if err != nil {
		t.Fatalf("parseHubOptions: %v, stderr=%s", err, stderr.String())
	}
	if opts.appwireTrace != "/tmp/hub-appwire.jsonl" {
		t.Fatalf("appwire trace path = %q, want /tmp/hub-appwire.jsonl", opts.appwireTrace)
	}
}

func newHermeticMainDeps(ctx context.Context, cfg Config) mainDeps {
	return mainDeps{
		loadRegistry:    hermeticRegistryLoader,
		loadConfig:      func(string, bool) (Config, error) { return cfg, nil },
		ensureDirs:      func() error { return nil },
		acquireLock:     func(string) (func(), error) { return func() {}, nil },
		loadAuthToken:   func(string) (string, error) { return "auth-token", nil },
		loadCredentials: func(string) (*credentials.Store, error) { return &credentials.Store{}, nil },
		startLivePrefetch: func(context.Context, *hubcore.ProviderRegistry, *hubAuthController, func(func()), func()) {
		},
		startLaunchPrefetch: func(context.Context, *WebServer, func(func())) {},
		notifyContext: func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) {
			return ctx, func() {}
		},
		listen: func(ctx context.Context, network, addr string) (net.Listener, error) {
			var lc net.ListenConfig
			return lc.Listen(ctx, network, addr)
		},
		serve: func(context.Context, hubHTTPServer) error { return nil },
	}
}

func newTraceMainTestDeps(t *testing.T) (string, Config, mainDeps) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("EVENER_PROVIDERS_CONFIG", filepath.Join(root, "config", "evener", "providers.toml"))
	t.Setenv("EVENER_CREDENTIALS_CONFIG", filepath.Join(root, "config", "evener", "credentials.toml"))

	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.RunDir = filepath.Join(root, "run")
	cfg.StateGlob = filepath.Join(root, "projects", "*")
	cfg.PastIndexDB = filepath.Join(root, "hub", "index.db")
	cfg.HubStateRoot = filepath.Join(root, "hub")
	cfg.PluginAutoUpgrade = false
	if err := os.MkdirAll(cfg.HubStateRoot, 0o700); err != nil {
		t.Fatalf("create hub state root: %v", err)
	}

	ctx := t.Context()
	deps := newHermeticMainDeps(ctx, cfg)
	return root, cfg, deps
}

func TestRunMainCreatesAppWireTraceAndWarnsAboutRawPayloads(t *testing.T) {
	root, cfg, deps := newTraceMainTestDeps(t)

	tracePath := filepath.Join(root, "hub-appwire.jsonl")
	var stderr bytes.Buffer
	if err := runMain([]string{"-appwire-trace", tracePath, "-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	info, err := os.Stat(tracePath)
	if err != nil {
		t.Fatalf("stat AppWire trace: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("trace permissions = %04o, want 0600", got)
	}
	if output := stderr.String(); !strings.Contains(output, tracePath) || !strings.Contains(output, "raw") || !strings.Contains(output, "sensitive") {
		t.Errorf("trace startup diagnostic must name the path and warn that raw payloads are sensitive:\n%s", output)
	}
}

// The listener and token-file diagnostics reach the stderr runMain was given,
// but a redirected writer never receives the credential-bearing browser link.
func TestRunMainPrintsStartupBannersToTheGivenStderr(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	const secret = "redirected-startup-sentinel"
	deps.loadAuthToken = func(string) (string, error) { return secret, nil }

	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	output := stderr.String()
	m := hubListeningLine.FindStringSubmatch(output)
	if m == nil {
		t.Fatalf("stderr has no parseable listening address:\n%s", output)
	}
	var urls []*url.URL
	for field := range strings.FieldsSeq(output) {
		u, err := url.Parse(field)
		if err == nil && u.Scheme == "http" {
			urls = append(urls, u)
		}
	}
	if len(urls) != 1 {
		t.Fatalf("stderr has %d HTTP URLs, want the public browser URL without a private link: %v", len(urls), urls)
	}
	if urls[0].Host != m[1] {
		t.Errorf("URL host = %q, want bound address %q", urls[0].Host, m[1])
	}
	if got := strings.Count(output, "auth-token"); got != 1 {
		t.Fatalf("auth token machine value occurs %d times, want only the token-file path", got)
	}
	for _, want := range []string{cfg.Addr, cfg.RunDir, filepath.Join(cfg.HubStateRoot, "auth-token")} {
		if !strings.Contains(output, want) {
			t.Errorf("stderr missing startup value %q", want)
		}
	}
	if strings.Contains(output, secret) {
		t.Fatal("redirected startup disclosed its login credential")
	}
}

// The "past index rebuild" failure diagnostic and the "resolved evener at"
// banner are the last two startup lines that bypassed the stderr runMain was
// given, hardcoded to os.Stderr. Every other startup diagnostic already
// routes through the parameter; these must too, or a caller that redirects
// diagnostics never sees them.
func TestRunMainRoutesRemainingDiagnosticsToTheGivenStderr(t *testing.T) {
	root, cfg, deps := newTraceMainTestDeps(t)
	// An unparseable state glob makes PastIndex.Rebuild fail, so runMain
	// emits its "past index rebuild" diagnostic. newTraceMainTestDeps's
	// loadConfig closure returns its own captured cfg, so hand runMain the
	// cfg this test mutates.
	cfg.StateGlob = "["
	deps.loadConfig = func(string, bool) (Config, error) { return cfg, nil }
	// With no -evener flag runMain resolves a sibling or PATH "evener" and
	// announces where it found one; put one on PATH so resolution succeeds
	// without depending on a real install.
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "evener"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var stderr lockedBuffer
	if err := runMain([]string{"-addr", cfg.Addr}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	output := stderr.String()
	for _, want := range []string{"past index rebuild", "resolved evener at"} {
		if !strings.Contains(output, want) {
			t.Errorf("stderr missing %q diagnostic:\n%s", want, output)
		}
	}
}

func TestRunMainAppWireTraceCapturesRPCConnection(t *testing.T) {
	root, cfg, deps := newTraceMainTestDeps(t)
	ctx := t.Context()
	var web *WebServer
	var transport *appwire.WSTransport
	var rpcServer *httptest.Server
	serveErr := errors.New("serve failed")
	deps.afterWeb = func(created *WebServer) { web = created }
	deps.serve = func(context.Context, hubHTTPServer) error {
		if web == nil {
			t.Fatal("serve reached before WebServer construction")
		}
		rpcServer = httptest.NewServer(http.HandlerFunc(web.appRPC.ServeWebSocket))
		var err error
		transport, err = appwire.DialWebSocket(ctx, "ws"+rpcServer.URL[len("http"):], rpcServer.Client())
		if err != nil {
			rpcServer.Close()
			t.Fatalf("dial traced RPC: %v", err)
		}
		client := appwire.NewClient(transport)
		client.Start(ctx)
		if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			transport.Close() //nolint:errcheck // failure cleanup
			rpcServer.Close()
			t.Fatalf("initialize traced RPC: %v", err)
		}
		return serveErr
	}

	tracePath := filepath.Join(root, "hub-appwire.jsonl")
	var stderr bytes.Buffer
	if err := runMain([]string{"-appwire-trace", tracePath, "-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); !errors.Is(err, serveErr) {
		t.Fatalf("runMain error = %v, want %v; stderr=%s", err, serveErr, stderr.String())
	}
	transport.Close() //nolint:errcheck // the server-side drain may already have closed it
	rpcServer.Close()
	data, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read AppWire trace: %v", err)
	}
	output := string(data)
	for _, want := range []string{`"event":"open"`, `"event":"close"`, `"direction":"browser_to_hub"`, `"direction":"hub_to_browser"`, `initialize`} {
		if !strings.Contains(output, want) {
			t.Errorf("AppWire trace missing %q:\n%s", want, output)
		}
	}
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if got := lines[len(lines)-1]; !strings.Contains(got, `"event":"close"`) {
		t.Fatalf("final trace record = %s, want close after serve failure", got)
	}
}

func TestPrintVersionInfo(t *testing.T) {
	var buf bytes.Buffer
	err := printVersionInfo(&buf)
	if err != nil {
		t.Fatalf("printVersionInfo err = %v, want nil", err)
	}
	output := buf.String()
	if !strings.Contains(output, buildinfo.VersionLong()) {
		t.Fatalf("output missing the version: %q", output)
	}
	if hash, _ := frontendDistHash(distFS()); hash == "" || !strings.Contains(output, hash) {
		t.Fatalf("output missing the frontend hash %q: %q", hash, output)
	}
}

type failingVersionWriter struct {
	err error
}

func (w failingVersionWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestPrintVersionInfoReturnsWriteError(t *testing.T) {
	want := errors.New("write failed")
	err := printVersionInfo(failingVersionWriter{err: want})
	if !errors.Is(err, want) {
		t.Fatalf("printVersionInfo error = %v, want %v", err, want)
	}
}

func TestRunMainVersionFlag(t *testing.T) {
	var stderr bytes.Buffer
	err := runMain([]string{"--version"}, &stderr, defaultMainDeps())
	if err != nil {
		t.Fatalf("runMain(--version) err = %v, want nil", err)
	}
	output := stderr.String()
	if !strings.Contains(output, buildinfo.VersionLong()) {
		t.Fatalf("version output missing the version: %q", output)
	}
}

func TestResolveEvenerBinaryPath(t *testing.T) {
	t.Run("explicit wins", func(t *testing.T) {
		got := resolveEvenerBinaryPath("/usr/bin/evener", "", nil)
		if got != "/usr/bin/evener" {
			t.Fatalf("explicit = %q, want /usr/bin/evener", got)
		}
	})

	t.Run("sibling resolution", func(t *testing.T) {
		dir := t.TempDir()
		// resolveEvenerBinaryPath resolves symlinks in the executable's
		// directory; on macOS t.TempDir() is under /var, a symlink to
		// /private/var, so the expectation must use the resolved form.
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			dir = resolved
		}
		evenerPath := filepath.Join(dir, "evener")
		if err := os.WriteFile(evenerPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		// currentExecutable is the evener binary itself (the hub runs as
		// `evener hub`, so the running binary is `evener`).
		got := resolveEvenerBinaryPath("", evenerPath, func(string) (string, error) {
			return "", errors.New("should not call lookPath")
		})
		if got != evenerPath {
			t.Fatalf("sibling resolution = %q, want %q", got, evenerPath)
		}
	})

	t.Run("PATH resolution", func(t *testing.T) {
		got := resolveEvenerBinaryPath("", "/no/such/hub", func(name string) (string, error) {
			if name != "evener" {
				t.Fatalf("lookPath called with %q, want evener", name)
			}
			return "/usr/local/bin/evener", nil
		})
		if got != "/usr/local/bin/evener" {
			t.Fatalf("PATH resolution = %q, want /usr/local/bin/evener", got)
		}
	})

	t.Run("lookPath error returns empty", func(t *testing.T) {
		got := resolveEvenerBinaryPath("", "/no/such/hub", func(string) (string, error) {
			return "", errors.New("not found")
		})
		if got != "" {
			t.Fatalf("lookPath error = %q, want empty", got)
		}
	})

	t.Run("nil lookPath uses exec.LookPath", func(t *testing.T) {
		// Create a temp directory with a "evener" binary and put it on PATH.
		bindir := t.TempDir()
		evenerPath := filepath.Join(bindir, "evener")
		if err := os.WriteFile(evenerPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		oldPath := os.Getenv("PATH")
		defer os.Setenv("PATH", oldPath)
		os.Setenv("PATH", bindir)

		got := resolveEvenerBinaryPath("", "/no/such/hub", nil)
		if got != evenerPath {
			t.Fatalf("nil lookPath resolution = %q, want %q", got, evenerPath)
		}
	})
}

// TestRunMainLeavesAnAbsentProvidersConfigAlone pins the write side of the
// registry cut-over: the hub must not conjure a providers.toml, because the
// only schema it knew how to write is the pre-registry one its own children
// now refuse. An absent path is a valid configuration — the registry reads it
// as "user layer: none" — so the hub starts, writes nothing, and a child
// pointed at the same path builds a working client.
func TestRunMainLeavesAnAbsentProvidersConfigAlone(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))

	providersPath := filepath.Join(root, "config", "evener", "providers.toml")
	t.Setenv("EVENER_PROVIDERS_CONFIG", providersPath)
	t.Setenv("EVENER_CREDENTIALS_CONFIG", filepath.Join(root, "config", "evener", "credentials.toml"))

	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.RunDir = filepath.Join(root, "run")
	cfg.StateGlob = filepath.Join(root, "projects", "*")
	cfg.PastIndexDB = filepath.Join(root, "hub", "index.db")
	cfg.HubStateRoot = filepath.Join(root, "hub")
	cfg.PluginAutoUpgrade = false
	if err := os.MkdirAll(cfg.HubStateRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()

	served := false
	deps := newHermeticMainDeps(ctx, cfg)
	deps.serve = func(context.Context, hubHTTPServer) error { served = true; return nil }

	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	if !served {
		t.Fatalf("the hub did not reach its serve boundary: %s", stderr.String())
	}
	if _, err := os.Stat(providersPath); !os.IsNotExist(err) {
		t.Fatalf("the hub wrote %s (stat err=%v); an absent providers.toml must stay absent", providersPath, err)
	}

	// A child pointed at this same path builds a client: an absent user layer
	// is a valid configuration, not a missing one.
	client, err := cmdutil.LoadClientAt(providersPath, t.TempDir())
	if err != nil {
		t.Fatalf("LoadClientAt(%q): %v — a child spawned with EVENER_PROVIDERS_CONFIG=%s must build a client", providersPath, err, providersPath)
	}
	if _, err := client.Resolve("openai/gpt-5.2"); err != nil {
		t.Fatalf("the child's client resolves nothing: %v", err)
	}
}

// hermeticRegistryLoader is the registry loader every runMain test injects:
// cmdutil's own, with the network and the catalog cache taken away so the
// hub under test observes only the environment the test set up.
func hermeticRegistryLoader(extra ...registry.Option) (*registry.Registry, *credentials.Store, error) {
	return cmdutil.LoadRegistry(append(extra, registry.WithOffline(true), registry.WithoutCache())...)
}

// TestRunMainDegradesOnAnOldSchemaProvidersConfig is spec §14.1's flag-day
// row for the hub: an old-schema providers.toml fails to load, and the hub
// starts anyway on implicit instances alone, surfaces the pointer as a
// diagnostic, refuses instance writes, and hands every child it spawns
// no user layer plus EVENER_CREDENTIALS_CONFIG so the child computes the same
// instance set from the environment and the store.
// TestRunMainPrefetchSeamStaysOffline pins the Medium: runMain must
// route the startup live prefetch through deps.startLivePrefetch, so a
// hermetic test that stubs the seam issues no live /models requests.
// The degraded-config test below runs runMain end to end; if startup
// ever fetched live listings directly again, its stubbed seam would
// record the call and fail here.
func TestRunMainPrefetchSeamStaysOffline(t *testing.T) {
	root, cfg, deps := newTraceMainTestDeps(t)
	var calls int32
	deps.startLivePrefetch = func(context.Context, *hubcore.ProviderRegistry, *hubAuthController, func(func()), func()) {
		atomic.AddInt32(&calls, 1)
	}
	var launchCalls int32
	deps.startLaunchPrefetch = func(context.Context, *WebServer, func(func())) {
		atomic.AddInt32(&launchCalls, 1)
	}
	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	_ = root
	if calls != 1 {
		t.Fatalf("runMain invoked the prefetch seam %d times, want exactly once: startup must route its live prefetch through deps.startLivePrefetch", calls)
	}
	if launchCalls != 1 {
		t.Fatalf("runMain invoked the launch warm seam %d times, want exactly once: startup must route its launch warm through deps.startLaunchPrefetch", launchCalls)
	}
}

func TestRunMainDegradesOnAnOldSchemaProvidersConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("GROQ_API_KEY", "gk")

	providersPath := filepath.Join(root, "providers.toml")
	credentialsPath := filepath.Join(root, "credentials.toml")
	const oldSchema = "default = \"openai\"\n[instances.openai]\ntype = \"openai\"\n"
	if err := os.WriteFile(providersPath, []byte(oldSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVENER_PROVIDERS_CONFIG", providersPath)
	t.Setenv("EVENER_CREDENTIALS_CONFIG", credentialsPath)

	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.RunDir = filepath.Join(root, "run")
	cfg.StateGlob = filepath.Join(root, "projects", "*")
	cfg.PastIndexDB = filepath.Join(root, "hub", "index.db")
	cfg.HubStateRoot = filepath.Join(root, "hub")
	cfg.PluginAutoUpgrade = false
	if err := os.MkdirAll(cfg.HubStateRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	served := false
	var web *WebServer
	deps := newHermeticMainDeps(ctx, cfg)
	deps.loadCredentials = credentials.LoadStore
	deps.serve = func(context.Context, hubHTTPServer) error { served = true; return nil }
	deps.afterWeb = func(w *WebServer) { web = w }

	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	if !served {
		t.Fatalf("the hub did not reach its serve boundary: %s", stderr.String())
	}
	if !strings.Contains(stderr.String(), providersPath) {
		t.Fatalf("startup did not announce the degraded load of %s: %s", providersPath, stderr.String())
	}
	if data, err := os.ReadFile(providersPath); err != nil || string(data) != oldSchema {
		t.Fatalf("the hub rewrote the file it could not read (err=%v):\n%s", err, data)
	}

	// The instances pane reports the refusal and still lists the implicit set.
	if web == nil {
		t.Fatal("afterWeb never ran")
	}
	list, ok := hubInstanceListOverRPC(t, web)
	if !ok {
		t.Fatal("evener/instance/list is not registered")
	}
	if !list.WritesRefused {
		t.Fatalf("instance/list writesRefused = false; want the write refusal: %+v", list)
	}
	if !strings.Contains(strings.Join(list.Diagnostics, "\n"), "§14.1") {
		t.Fatalf("instance/list diagnostics carry the flag-day pointer: %v", list.Diagnostics)
	}
	found := false
	for _, inst := range list.Instances {
		if inst.Name == "groq" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the hub still launches against the implicit set: %+v", list.Instances)
	}

	// And the child it spawns is pointed at no user layer, with the hub's own
	// credentials.toml. Asked through the spawner's own env-building path, not
	// a copy of it.
	spawner, ok := web.cfg.Spawner.(*HubSpawner)
	if !ok {
		t.Fatalf("spawner = %T, want *HubSpawner", web.cfg.Spawner)
	}
	var env []string
	var childInstances []registry.Instance
	oldFn := listEvenerLaunchModelContractFn
	listEvenerLaunchModelContractFn = func(_ context.Context, _ string, childEnv []string) (appwire.ModelListResponse, error) {
		env = childEnv
		childInstances = loadChildRegistry(t, childEnv).Instances()
		return appwire.ModelListResponse{}, nil
	}
	t.Cleanup(func() { listEvenerLaunchModelContractFn = oldFn })
	if _, err := spawner.ListLaunchModelContract(ctx); err != nil {
		t.Fatalf("ListLaunchModelContract: %v", err)
	}
	for _, inst := range childInstances {
		if !inst.Implicit {
			t.Fatalf("child resolves authored instance %q, want only implicit ones", inst.Name)
		}
	}
	if !slices.ContainsFunc(childInstances, func(inst registry.Instance) bool { return inst.Name == "groq" }) {
		t.Fatalf("child instances %+v omit the implicit groq", childInstances)
	}
	if !slices.Contains(env, "EVENER_CREDENTIALS_CONFIG="+credentialsPath) {
		t.Fatalf("child env must name the hub's credentials.toml: %v", env)
	}
}

// hubInstanceListOverRPC dispatches evener/instance/list on a hub's app server.
func hubInstanceListOverRPC(t *testing.T, web *WebServer) (appwire.InstanceListResponse, bool) {
	t.Helper()
	raw, err := web.appRPC.Router().Dispatch(t.Context(), appwire.Request{
		ID:     appwire.NewIntID(1),
		Method: appwire.MethodEvenerInstanceList,
		Params: mustMarshal(t, appwire.EmptyParams{}),
	})
	if err != nil {
		t.Fatalf("evener/instance/list: %v", err)
	}
	resp, ok := raw.(appwire.InstanceListResponse)
	return resp, ok
}

func TestRunMainPreparesRuntimeDirectoryBeforeRequests(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(strconv.FormatBool(blocked), func(t *testing.T) {
			_, cfg, deps := newTraceMainTestDeps(t)
			if blocked {
				if err := os.WriteFile(cfg.RunDir, []byte("occupied"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ready := false
			deps.afterWeb = func(web *WebServer) {
				ready = true
				if err := web.cfg.Roster.RefreshAndWait(t.Context()); err != nil {
					t.Errorf("initial ownership discovery: %v", err)
				}
			}
			var stderr bytes.Buffer
			err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps)
			if blocked {
				if err == nil || ready {
					t.Fatalf("unusable runtime directory reached requests: err=%v ready=%v", err, ready)
				}
			} else if err != nil || !ready {
				t.Fatalf("fresh runtime directory: err=%v ready=%v", err, ready)
			}
		})
	}
}

func TestRemoteHostFactsUseLiveBuild(t *testing.T) {
	var handshake appwire.InitializeResponse
	if err := json.Unmarshal([]byte(`{"protocolVersion":"live-protocol","serverInfo":{"version":"package-build","buildVersion":"remote-build-a"}}`), &handshake); err != nil {
		t.Fatal(err)
	}
	client := &appwire.Client{}
	channel := stubAttachedChannel{
		client: client,
		preflight: sshconn.Preflight{
			Protocol: "disk-protocol", Version: "disk-build", OS: "linux", Arch: "amd64",
		},
		handshake: handshake,
	}
	got, err := remoteHostFactsForChannel(channel, "alpha", client)
	if err != nil {
		t.Fatal(err)
	}
	if got.HubVersion != "remote-build-a" {
		t.Errorf("live build = %q", got.HubVersion)
	}
	if got.ProtocolVersion != "live-protocol" || got.OS != "linux" || got.Arch != "amd64" {
		t.Errorf("host facts = %+v, want live protocol and disk system facts", got)
	}
	if got := remoteHostFacts(channel.preflight, handshake, appwire.FeatureSet{ThreadList: true}); !got.Features.ThreadList {
		t.Fatalf("features = %+v, want the client's advertised set", got.Features)
	}
}

func TestRemoteHostFactsUnknownBuildStaysUnknown(t *testing.T) {
	client := &appwire.Client{}
	channel := stubAttachedChannel{
		client:    client,
		preflight: sshconn.Preflight{Protocol: "disk-protocol", Version: "disk-build"},
		handshake: appwire.InitializeResponse{
			ProtocolVersion: "live-protocol",
			ServerInfo:      appwire.ServerInfo{Version: "package-build"},
		},
	}
	got, err := remoteHostFactsForChannel(channel, "alpha", client)
	if err != nil {
		t.Fatal(err)
	}
	if got.HubVersion != "" {
		t.Fatalf("invented build = %q", got.HubVersion)
	}
}

// TestHubSSHStateInvalidation covers the fleet-view invalidation gate: only the
// sshconn transitions that change Manager.Attached invalidate navigation, and a
// nil invalidate is tolerated (the hook's slot is late-bound, so it is nil until
// the WebServer exists).
func TestHubSSHStateInvalidation(t *testing.T) {
	for _, tc := range []struct {
		kind        sshconn.EventKind
		wantInvalid bool
	}{
		{sshconn.EventAttached, true},
		{sshconn.EventDetached, true},
		{sshconn.EventFailed, true},
		{sshconn.EventState, false},
	} {
		calls := 0
		hubSSHStateInvalidation(func() { calls++ }, nil)(sshconn.Event{Kind: tc.kind})
		if got := calls > 0; got != tc.wantInvalid {
			t.Fatalf("kind %q invalidated=%v, want %v", tc.kind, got, tc.wantInvalid)
		}
	}
	// A connection event before the WebServer exists must not panic.
	hubSSHStateInvalidation(nil, nil)(sshconn.Event{Kind: sshconn.EventAttached})
}

// TestHubSSHStateInvalidationPokesRemoteRefreshOnAttach pins the round-three
// finding that an explicit attach must refresh the remote-thread cache: the
// attached-only snapshot skips a dormant host, so a newly attached host's
// threads stay out of the navigation tree until the ~30s refresher tick unless
// the attach event pokes it. Only EventAttached runs onAttach; a detach or a
// terminal failure is a liveness change, which the last-known-good
// carry-forward already covers, so poking there would be pointless work.
func TestHubSSHStateInvalidationPokesRemoteRefreshOnAttach(t *testing.T) {
	for _, tc := range []struct {
		kind     sshconn.EventKind
		wantPoke bool
	}{
		{sshconn.EventAttached, true},
		{sshconn.EventDetached, false},
		{sshconn.EventFailed, false},
		{sshconn.EventState, false},
	} {
		pokes := 0
		hubSSHStateInvalidation(nil, func(string) { pokes++ })(sshconn.Event{Kind: tc.kind})
		if got := pokes > 0; got != tc.wantPoke {
			t.Fatalf("kind %q poked refresh=%v, want %v", tc.kind, got, tc.wantPoke)
		}
	}
}

// TestRunMainShutsDownAppRPCWithoutTracing pins round eight's fan-out lifecycle
// finding at the top level. The remote-admin fan-out is bound to the AppWire
// server's own lifetime handle, but the hub's ordinary run used to shut down
// only the HTTP server: appRPC.Shutdown was called on the tracing path alone,
// so a hub started without --appwire-trace never canceled that lifetime and
// left one fan-out goroutine per remote host subscribed to the sources of a
// server that was already gone (a leak, and duplicate host notifications for
// every in-process server replacement).
//
// Shutdown is now unconditional, so the hub's own exit — the deferred drain
// every return path runs, registered after the SSH manager's teardown so the
// fan-outs stop before their transports close — ends the lifetime. The second
// call covers idempotency: the tracing path and any embedder that already
// drained the server call Shutdown again, and it must stay safe and cheap.
func TestRunMainShutsDownAppRPCWithoutTracing(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	var web *WebServer
	deps.afterWeb = func(created *WebServer) { web = created }

	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	if web == nil {
		t.Fatal("afterWeb never ran")
	}
	select {
	case <-web.appRPC.Lifetime().Done():
	default:
		t.Fatal("the AppWire server outlived the hub: its lifetime was never canceled, so every fan-out bound to it stays subscribed")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := web.appRPC.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}

func TestRunMainDrainsPendingMCPOAuthRefreshesOnShutdown(t *testing.T) {
	root, cfg, deps := newTraceMainTestDeps(t)

	tokenStarted := make(chan struct{})
	releaseToken := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	unblockToken := func() { releaseOnce.Do(func() { close(releaseToken) }) }

	var srvURL, endpoint string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/prm":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"resource":"`+endpoint+`","authorization_servers":["`+srvURL+`"],"scopes_supported":["files:read"]}`)
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"issuer":"`+srvURL+`","authorization_endpoint":"`+srvURL+`/authorize","token_endpoint":"`+srvURL+`/token","code_challenge_methods_supported":["S256"]}`)
		case "/token":
			_, _ = io.Copy(io.Discard, r.Body)
			startOnce.Do(func() { close(tokenStarted) })
			select {
			case <-releaseToken:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"rotated-hub-shutdown","refresh_token":"refresh-2","token_type":"Bearer","expires_in":3600}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(unblockToken)
	srvURL = srv.URL
	endpoint = srvURL + "/mcp"

	storeRoot := mcpauth.StoreRootForStateDir(filepath.Join(root, "state", "evener"))
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	past := time.Now().Add(-time.Minute)
	lock, err := store.AcquireTokenLock(context.Background(), srvURL, endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	if err := lock.Save(mcpauth.TokenRecord{
		Version:          1,
		Issuer:           srvURL,
		Endpoint:         endpoint,
		Resource:         endpoint,
		TokenEndpoint:    srvURL + "/token",
		ClientID:         "hub-shutdown-client",
		ClientSource:     mcpauth.ClientSourceConfig,
		GrantedScopes:    []string{"files:read"},
		SignInGeneration: 1,
		SignInID:         "signin-hub-shutdown",
		AccessToken:      "expired-hub-access",
		RefreshToken:     "refresh-1",
		Expiry:           &past,
		State:            mcpauth.TokenStateOK,
	}); err != nil {
		lock.Unlock()
		t.Fatalf("Save token: %v", err)
	}
	lock.Unlock()

	var web *WebServer
	webReady := make(chan struct{})
	deps.afterWeb = func(created *WebServer) {
		web = created
		web.mcpAuth.httpClient = srv.Client()
		web.mcpAuth.tokens = mcpauth.NewTokenManager(web.mcpAuth.store, mcpauth.ManagerOptions{HTTPClient: srv.Client()})
		web.mcpAuth.auth.HTTPClient = srv.Client()
		web.mcpAuth.auth.Manager = web.mcpAuth.tokens
		close(webReady)
	}
	deps.serve = func(context.Context, hubHTTPServer) error {
		client, err := web.mcpAuth.auth.NewHTTPClient(srv.Client(), endpoint, mcpauth.Config{ClientID: "hub-shutdown-client"}, mcpauth.ClientOptions{})
		if err != nil {
			return err
		}
		reqCtx, cancelReq := context.WithCancel(context.Background())
		probeDone := make(chan error, 1)
		go func() {
			req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
			if reqErr != nil {
				probeDone <- reqErr
				return
			}
			resp, doErr := client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			probeDone <- doErr
		}()
		<-tokenStarted
		cancelReq()
		<-probeDone
		return nil
	}

	var stderr bytes.Buffer
	mainDone := make(chan error, 1)
	go func() {
		mainDone <- runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps)
	}()
	<-webReady
	<-web.appRPC.Lifetime().Done()

	select {
	case runErr := <-mainDone:
		t.Fatalf("runMain returned before detached MCP OAuth refresh settled (err=%v)", runErr)
	case <-time.After(100 * time.Millisecond):
	}

	unblockToken()
	if runErr := <-mainDone; runErr != nil {
		t.Fatalf("runMain: %v, stderr=%s", runErr, stderr.String())
	}
	stored, found, err := store.LoadToken(srvURL, endpoint)
	if err != nil || !found || stored.State != mcpauth.TokenStateOK || stored.AccessToken != "rotated-hub-shutdown" {
		t.Fatalf("stored token after hub shutdown = (%+v, found=%v, err=%v), want ok rotated-hub-shutdown", stored, found, err)
	}
}

func TestCurrentExecutableFallsBackToTheFirstProcessArg(t *testing.T) {
	previousExe, previousArgs := hubExecutable, hubProcessArgs
	t.Cleanup(func() { hubExecutable, hubProcessArgs = previousExe, previousArgs })
	hubExecutable = func() (string, error) { return "", errors.New("no executable path") }

	hubProcessArgs = func() []string { return []string{"relative-hub", "hub"} }
	if got := currentExecutable(); got != "relative-hub" {
		t.Fatalf("currentExecutable with no os.Executable = %q, want the first process arg", got)
	}
	hubProcessArgs = func() []string { return nil }
	if got := currentExecutable(); got != "" {
		t.Fatalf("currentExecutable with no os.Executable and no args = %q, want empty", got)
	}
}

// issue #1780: the hub's background plugin maintenance paths must operate on
// the store the server serves — hubcore.WebConfig.PluginRoot, reached through
// the one wired cfg.PluginManager newWebServer installs — rather than minting
// their own Manager over plugins.DefaultRoot(). The two coincide in production
// (main.go derives PluginRoot from the same DefaultRoot), so the mismatch is
// invisible there; it bites a sandbox or test that points PluginRoot inside its
// own temp root, where the background paths would write the real
// ~/.config/evener/plugins the caller deliberately contained.

func TestHubBackgroundMaintenanceUsesTheServersPluginManager(t *testing.T) {
	// The stand-in "real" root: a still-broken background path can only escape
	// into this throwaway dir, never the developer's actual plugin store.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	serverRoot := t.TempDir()

	web := NewWebServer(hubcore.WebConfig{PluginRoot: serverRoot})
	mgr := web.cfg.PluginManager
	if mgr == nil || mgr.Root != serverRoot {
		t.Fatalf("web.cfg.PluginManager = %+v, want a Manager rooted at %q", mgr, serverRoot)
	}

	// Capture the Manager each background path hands its work to, while still
	// running the real seed/GC so the store write is observable below.
	oldSeed, oldGC, oldDaemon := hubSeedDefaults, hubPluginGC, hubStartUpgradeDaemon
	t.Cleanup(func() { hubSeedDefaults, hubPluginGC, hubStartUpgradeDaemon = oldSeed, oldGC, oldDaemon })

	var seeded, collected, upgraded *plugins.Manager
	hubSeedDefaults = func(ctx context.Context, m *plugins.Manager) error {
		seeded = m
		return oldSeed(ctx, m)
	}
	hubPluginGC = func(ctx context.Context, m *plugins.Manager) ([]string, error) {
		collected = m
		return oldGC(ctx, m)
	}
	hubStartUpgradeDaemon = func(_ context.Context, m *plugins.Manager, _ time.Duration) {
		upgraded = m
	}

	seedHubMarketplaces(context.Background(), web)
	startHubPluginMaintenance(context.Background(), Config{PluginAutoUpgrade: true}, web, func(fn func()) { fn() })

	for name, got := range map[string]*plugins.Manager{
		"seedHubMarketplaces":            seeded,
		"startHubPluginMaintenance's GC": collected,
		"hubStartUpgrade's daemon":       upgraded,
	} {
		if got != mgr {
			t.Errorf("%s ran on manager %p (root %q), want the server's %p (root %q)",
				name, got, rootOf(got), mgr, serverRoot)
		}
	}

	// The seed's write must land in the store the server serves, and no
	// maintenance path may touch the default root.
	seededFile := filepath.Join(serverRoot, "known_marketplaces.json")
	if _, err := os.Stat(seededFile); err != nil {
		t.Fatalf("background seed did not write the server's store: %s missing (%v)", seededFile, err)
	}
	escapedFile := filepath.Join(plugins.DefaultRoot(), "known_marketplaces.json")
	if _, err := os.Stat(escapedFile); err == nil {
		t.Fatalf("background maintenance wrote the default plugin root %s instead of the server's store", escapedFile)
	}
}

func TestHubStartupPluginGcPreservesPublishedRevision(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	revision := filepath.Join(root, "cache", "acme", "widget", "historical")
	clone := filepath.Join(root, "marketplaces", "leftover")
	for _, dir := range []string{revision, clone} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	companion := filepath.Join(revision, "companion.bin")
	data := []byte("session selected")
	if err := os.WriteFile(companion, data, 0o644); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(hubcore.WebConfig{PluginRoot: root})
	startHubPluginMaintenance(context.Background(), Config{}, web, func(func()) {
		t.Fatal("disabled auto-upgrade started")
	})
	got, err := os.ReadFile(companion)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("startup GC changed selected companion: %q, %v", got, err)
	}
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Fatalf("startup GC did not remove leftover clone: %v", err)
	}
}

func rootOf(m *plugins.Manager) string {
	if m == nil {
		return ""
	}
	return m.Root
}

// snapshotWakeFixture wires the shared harness for tests that drive
// runHubAttention directly: a hub server with its own inputs counter, an
// archive store, a silent attention watcher, and a fresh gate. snapshot
// supplies the injected navigation snapshot; it defaults to an empty one.
type snapshotWakeFixture struct {
	web      *WebServer
	archive  *hubcore.ArchiveStore
	watcher  *hubcore.AttentionWatcher
	inputs   *hubcore.InputsVersion
	gate     *wakeRevisionGate
	now      time.Time
	builds   int
	snapshot func() navigationSnapshot
}

func newSnapshotWakeFixture(t *testing.T) *snapshotWakeFixture {
	t.Helper()
	f := &snapshotWakeFixture{
		inputs:   &hubcore.InputsVersion{},
		now:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		snapshot: func() navigationSnapshot { return navigationSnapshot{} },
	}
	f.gate = &wakeRevisionGate{now: func() time.Time { return f.now }}
	oldInputs := hubNavigationInputs
	hubNavigationInputs = func(*WebServer, context.Context) navigationSnapshot {
		f.builds++
		return f.snapshot()
	}
	t.Cleanup(func() { hubNavigationInputs = oldInputs })
	server, web := newHubRPCTestServerWithWeb(t, testWebConfig(t, hubcore.WebConfig{Inputs: f.inputs}))
	t.Cleanup(server.Close)
	f.web = web
	f.archive = newArchiveDecisionStore(t)
	f.watcher = hubcore.NewAttentionWatcher(func(appwire.AttentionChangedPayload) {})
	return f
}

// run drives one snapshot wake.
func (f *snapshotWakeFixture) run(t *testing.T) {
	t.Helper()
	runHubAttention(t.Context(), f.web, f.archive, f.watcher, f.gate)
}

// The wake rebuilds only when the navigation source revision moved. Every
// hub store the snapshot reads bumps that revision (roster, past, archive,
// favorite, remote cache), so a wake on an unchanged revision would rebuild
// the same snapshot the last completed wake already published: the idle tick
// replays instead.
func TestSnapshotWakeRebuildsOnlyWhenInputsChange(t *testing.T) {
	f := newSnapshotWakeFixture(t)

	f.run(t)
	if f.builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", f.builds)
	}
	f.run(t)
	if f.builds != 1 {
		t.Fatalf("wake on unchanged inputs built %d snapshots, want 1", f.builds)
	}
	f.inputs.Bump()
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("wake after an inputs bump built %d snapshots, want 2", f.builds)
	}
}

// A replayed wake still publishes the broker's last view: the broker confirms
// a disappeared row on its second publish of the absence
// (attention_subscriptions.go), so a wake that skipped the rebuild must
// republish, or a departed session never leaves a Manager subscriber's view
// on an otherwise idle hub.
func TestSnapshotWakeSkippedTickStillConfirmsDisappearedRosterRows(t *testing.T) {
	worker := hubcore.LiveEntry{
		Entry:     rendezvous.Entry{WorkspaceRef: "local:worker", SessionID: "worker"},
		SessionID: "worker", Status: "awaiting", PendingAsk: true,
	}
	f := newSnapshotWakeFixture(t)
	f.snapshot = func() navigationSnapshot {
		return navigationSnapshot{live: []hubcore.LiveEntry{worker}}
	}

	f.run(t)
	sub, err := f.web.navigation.roster.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	initial := testwait.Receive(t, "the initial roster snapshot", sub.Updates)
	if !initial.Initial || len(initial.Events) != 1 || initial.Events[0].Ref != "local:worker" {
		t.Fatalf("initial roster snapshot = %+v, want one local:worker row", initial)
	}

	// The worker's departure is the one change: the poke-shaped wake that
	// follows it publishes the absence once, which only marks the row
	// missing.
	f.inputs.Bump()
	f.snapshot = func() navigationSnapshot { return navigationSnapshot{} }
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("departure wake built %d snapshots, want 2", f.builds)
	}
	select {
	case update := <-sub.Updates:
		t.Fatalf("first absence publish already confirmed disappearance: %+v", update)
	default:
	}

	// The tick after has an unchanged revision: it must replay without
	// rebuilding and still republish, which is what confirms the
	// disappearance.
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("unchanged wake built %d snapshots, want the departure wake's 2", f.builds)
	}
	update := testwait.Receive(t, "the replayed wake's confirmation of the worker's disappearance", sub.Updates)
	disappeared := false
	for _, event := range update.Events {
		if event.Ref == "local:worker" && event.Kind == "disappeared" {
			disappeared = true
		}
	}
	if !disappeared {
		t.Fatalf("replayed wake's republish = %+v, want a local:worker disappeared event", update)
	}
}

// Project identity is resolved from the filesystem, and no hub store bumps
// when a checkout moves: the retained resolution is the only wake input that
// can drift on an unchanged revision. Historical non-live directories are
// skipped on 5 s ticks (zero probes when no sessions are live) and checked on
// historicalProjectDriftInterval.
func TestSnapshotWakeRebuildsWhenProjectIdentityDrifts(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	metas := []schema.SessionMeta{{ID: "s", EnvInfo: schema.EnvironmentInfo{WorkingDir: dir}}}
	f := newSnapshotWakeFixture(t)
	resolved := f.web.cfg.ProjectMapCache.ResolveProjectMap(metas, nil)
	if len(resolved) == 0 {
		t.Fatal("fixture directory did not resolve to a project identity")
	}
	f.snapshot = func() navigationSnapshot {
		return navigationSnapshot{metas: metas, resolvedProjects: resolved}
	}
	var calls []hubcore.ProjectMapInputs
	oldResolve := hubResolveProjectMapInputs
	hubResolveProjectMapInputs = func(cache *hubcore.ProjectMapCache, inputs hubcore.ProjectMapInputs) map[string]identifier.Project {
		calls = append(calls, inputs)
		return oldResolve(cache, inputs)
	}
	t.Cleanup(func() { hubResolveProjectMapInputs = oldResolve })

	f.run(t)
	if f.builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", f.builds)
	}
	// The checkout the historical session records is deleted; unchanged ticks
	// must skip probing it until historicalProjectDriftInterval elapses.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	for elapsed := snapshotInterval; elapsed < historicalProjectDriftInterval; elapsed += snapshotInterval {
		f.now = f.now.Add(snapshotInterval)
		f.run(t)
		if f.builds != 1 {
			t.Fatalf("wake at +%s rebuilt before historical backstop: builds=%d, want 1", elapsed, f.builds)
		}
		if len(calls) != 0 {
			t.Fatalf("wake at +%s probed %d historical input set(s) with no live sessions, want 0", elapsed, len(calls))
		}
	}
	f.now = f.now.Add(snapshotInterval)
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("wake after historical backstop built %d snapshots, want 2", f.builds)
	}
	if len(calls) != 1 || !slices.Equal(calls[0].Dirs, []string{dir}) || len(calls[0].Live) != 0 {
		t.Fatalf("backstop probe calls = %+v, want one historical call for %q", calls, dir)
	}
}

// On unchanged-revision wakes with both live and historical sessions, 5 s
// ticks probe only live paths (including shared live+meta paths) and skip
// non-live historical paths; backstop ticks probe historical paths once
// without double-resolving live or shared paths; live drift still rebuilds
// immediately on the next 5 s tick.
func TestSnapshotWakeProbesLiveAndHistoricalTiersSeparately(t *testing.T) {
	makeRepo := func() string {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	histDir := makeRepo()
	liveDir := makeRepo()
	sharedDir := makeRepo()
	crashedDir := makeRepo()
	metas := []schema.SessionMeta{
		{ID: "hist", EnvInfo: schema.EnvironmentInfo{WorkingDir: histDir}},
		{ID: "shared-meta", EnvInfo: schema.EnvironmentInfo{WorkingDir: sharedDir}},
	}
	live := []hubcore.LiveEntry{
		{Entry: rendezvous.Entry{WorkspaceRef: "local:live", SessionID: "live", WorkingDir: liveDir}, SessionID: "live"},
		{Entry: rendezvous.Entry{WorkspaceRef: "local:crashed", SessionID: "crashed", WorkingDir: crashedDir}, SessionID: "crashed", Crashed: true},
		{
			Entry:     rendezvous.Entry{WorkspaceRef: "local:shared", SessionID: "shared", WorkingDir: sharedDir},
			SessionID: "shared",
			Project:   identifier.Project{ID: "pcarried-012345678", CanonicalPath: sharedDir},
		},
	}
	f := newSnapshotWakeFixture(t)
	resolved := f.web.cfg.ProjectMapCache.ResolveProjectMap(metas, live)
	f.snapshot = func() navigationSnapshot {
		return navigationSnapshot{metas: metas, live: live, resolvedLive: live, resolvedProjects: resolved}
	}
	var resolveCalls int
	var probedDirs map[string]int
	resetProbes := func() {
		resolveCalls = 0
		probedDirs = make(map[string]int)
	}
	resetProbes()
	oldResolve := hubResolveProjectMapInputs
	hubResolveProjectMapInputs = func(cache *hubcore.ProjectMapCache, inputs hubcore.ProjectMapInputs) map[string]identifier.Project {
		resolveCalls++
		seen := make(map[string]struct{}, len(inputs.Dirs)+len(inputs.Live))
		for _, d := range inputs.Dirs {
			seen[d] = struct{}{}
		}
		for _, le := range inputs.Live {
			if le.WorkingDir != "" {
				seen[le.WorkingDir] = struct{}{}
			}
		}
		for d := range seen {
			probedDirs[d]++
		}
		return oldResolve(cache, inputs)
	}
	t.Cleanup(func() { hubResolveProjectMapInputs = oldResolve })

	f.run(t)
	if f.builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", f.builds)
	}

	// Remove the historical-only checkout; 5 s ticks must probe only active live
	// and shared paths, leaving historical and crashed paths untouched.
	if err := os.RemoveAll(histDir); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		resetProbes()
		f.now = f.now.Add(snapshotInterval)
		f.run(t)
		if f.builds != 1 {
			t.Fatalf("unchanged-revision tick rebuilt before backstop: builds=%d, want 1", f.builds)
		}
		if probedDirs[histDir] != 0 || probedDirs[crashedDir] != 0 {
			t.Fatalf("5 s tick probed hist=%d crashed=%d, want 0 each", probedDirs[histDir], probedDirs[crashedDir])
		}
		if probedDirs[liveDir] != 1 || probedDirs[sharedDir] != 1 {
			t.Fatalf("5 s tick probed counts = %v, want live and shared once each", probedDirs)
		}
	}

	// At the backstop interval, one full resolver call probes every path once
	// (sharing filesystem checks across all paths), and historical drift rebuilds.
	resetProbes()
	f.now = f.now.Add(historicalProjectDriftInterval - 2*snapshotInterval)
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("backstop tick built %d snapshots, want 2", f.builds)
	}
	if resolveCalls != 1 {
		t.Fatalf("backstop tick made %d resolver calls, want 1", resolveCalls)
	}
	if probedDirs[histDir] != 1 || probedDirs[crashedDir] != 1 || probedDirs[liveDir] != 1 || probedDirs[sharedDir] != 1 {
		t.Fatalf("backstop tick probed counts = %v, want hist/crashed/live/shared exactly once each", probedDirs)
	}

	// Live drift still rebuilds immediately on the next 5 s tick while
	// historical and crashed directories remain skipped.
	if err := os.RemoveAll(liveDir); err != nil {
		t.Fatal(err)
	}
	resetProbes()
	f.now = f.now.Add(snapshotInterval)
	f.run(t)
	if f.builds != 3 {
		t.Fatalf("wake after live drift built %d snapshots, want 3", f.builds)
	}
	if probedDirs[histDir] != 0 || probedDirs[crashedDir] != 0 {
		t.Fatalf("5 s live-drift tick probed hist=%d crashed=%d, want 0 each", probedDirs[histDir], probedDirs[crashedDir])
	}
}

// Live filesystem drift shapes — symlink retarget, worktree pointer rewrite,
// and pruned admin directory — must invalidate an unchanged-revision wake so
// the next tick rebuilds from fresh project identity.
func TestSnapshotWakeRebuildsWhenLiveCheckoutMoves(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, base string) (cwd string, mutate func(t *testing.T))
	}{
		{
			name: "symlink retarget",
			setup: func(t *testing.T, base string) (string, func(t *testing.T)) {
				t.Helper()
				repoA := filepath.Join(base, "repo-a")
				repoB := filepath.Join(base, "repo-b")
				for _, r := range []string{repoA, repoB} {
					if err := os.MkdirAll(filepath.Join(r, ".git"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				link := filepath.Join(base, "link")
				if err := os.Symlink(repoA, link); err != nil {
					t.Fatal(err)
				}
				return link, func(t *testing.T) {
					t.Helper()
					if err := os.Remove(link); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(repoB, link); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "worktree pointer rewrite",
			setup: func(t *testing.T, base string) (string, func(t *testing.T)) {
				t.Helper()
				repoA := filepath.Join(base, "wt-repo-a")
				repoB := filepath.Join(base, "wt-repo-b")
				lane := filepath.Join(base, "wt-lane")
				for _, r := range []string{repoA, repoB} {
					if err := os.MkdirAll(filepath.Join(r, ".git", "worktrees", "w1"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.MkdirAll(lane, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+filepath.Join(repoA, ".git", "worktrees", "w1")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return lane, func(t *testing.T) {
					t.Helper()
					if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+filepath.Join(repoB, ".git", "worktrees", "w1")+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "worktree admin dir pruned",
			setup: func(t *testing.T, base string) (string, func(t *testing.T)) {
				t.Helper()
				repo := filepath.Join(base, "prune-repo")
				admin := filepath.Join(repo, ".git", "worktrees", "w1")
				lane := filepath.Join(base, "prune-lane")
				if err := os.MkdirAll(admin, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(lane, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+admin+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return lane, func(t *testing.T) {
					t.Helper()
					if err := os.RemoveAll(admin); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cwd, mutate := tc.setup(t, t.TempDir())
			live := []hubcore.LiveEntry{{
				Entry:     rendezvous.Entry{WorkspaceRef: "local:s", SessionID: "s", WorkingDir: cwd},
				SessionID: "s",
			}}
			f := newSnapshotWakeFixture(t)
			resolved := f.web.cfg.ProjectMapCache.ResolveProjectMap(nil, live)
			if len(resolved) == 0 {
				t.Fatalf("fixture %q did not resolve to a project identity", cwd)
			}
			f.snapshot = func() navigationSnapshot {
				return navigationSnapshot{live: live, resolvedLive: live, resolvedProjects: resolved}
			}

			f.run(t)
			if f.builds != 1 {
				t.Fatalf("first wake built %d snapshots, want 1", f.builds)
			}
			f.run(t)
			if f.builds != 1 {
				t.Fatalf("unchanged wake built %d snapshots, want 1", f.builds)
			}
			mutate(t)
			f.run(t)
			if f.builds != 2 {
				t.Fatalf("wake after %s built %d snapshots, want 2", tc.name, f.builds)
			}
		})
	}
}

// Two hosts can report sessions at the same working directory with different
// canonical projects, and the capture's project merge picks one identity for
// the shared path. The drift probe must re-run the resolution over the rows
// as the resolver saw them — each host's own report — or it would compare
// the merged winner against the original report and rebuild every tick on
// inputs that never changed.
func TestSnapshotWakeReplaysWhenRemoteHostsShareAWorkingDir(t *testing.T) {
	overlap := "/work/two-hosts-same-path"
	threads := []appwire.Thread{
		{ID: "shared-a", SessionID: "shared-a", Source: "host-a", CWD: overlap, ProjectID: "pzzz-0123456789", ProjectPath: "/work/roots/host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
		{ID: "shared-b", SessionID: "shared-b", Source: "host-b", CWD: overlap, ProjectID: "paaa-abcdefghij", ProjectPath: "/work/roots/host-b", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest(threads, true), nil)

	inputs := &hubcore.InputsVersion{}
	server, web := newHubRPCTestServerWithWeb(t, testWebConfig(t, hubcore.WebConfig{Inputs: inputs, RemoteThreadCache: cache}))
	defer server.Close()
	builds := 0
	oldInputs := hubNavigationInputs
	hubNavigationInputs = func(w *WebServer, ctx context.Context) navigationSnapshot {
		builds++
		return oldInputs(w, ctx)
	}
	t.Cleanup(func() { hubNavigationInputs = oldInputs })
	archive := newArchiveDecisionStore(t)
	watcher := hubcore.NewAttentionWatcher(func(appwire.AttentionChangedPayload) {})
	gate := &wakeRevisionGate{}

	runHubAttention(t.Context(), web, archive, watcher, gate)
	if builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", builds)
	}
	runHubAttention(t.Context(), web, archive, watcher, gate)
	if builds != 1 {
		t.Fatalf("wake with unchanged inputs built %d snapshots, want the first wake's 1", builds)
	}
}

// The wake's archive reconcile is a write. A failed decisions read or
// unarchive write must not settle the gate, or the unarchive the failure
// dropped would never happen: unchanged ticks would skip the reconcile
// forever. The next wake re-runs it, as the ungated wake did.
func TestSnapshotWakeRetriesWhenArchiveReconcileFails(t *testing.T) {
	f := newSnapshotWakeFixture(t)
	brokenDB := filepath.Join(t.TempDir(), "index.db-is-a-directory")
	if err := os.MkdirAll(brokenDB, 0o755); err != nil {
		t.Fatal(err)
	}
	broken := hubcore.NewArchiveStore(brokenDB)

	f.run(t)
	if f.builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", f.builds)
	}
	// The reconcile and the decisions read both fail against the broken
	// store: the wake still publishes what it derived, but must leave the
	// gate unsettled.
	f.inputs.Bump()
	runHubAttention(t.Context(), f.web, broken, f.watcher, f.gate)
	if f.builds != 2 {
		t.Fatalf("degraded wake built %d snapshots, want 2", f.builds)
	}
	f.run(t)
	if f.builds != 3 {
		t.Fatalf("wake after a failed reconcile built %d snapshots, want 3: the failed reconcile must not settle the gate", f.builds)
	}
	// A healthy reconcile settles the gate again.
	f.run(t)
	if f.builds != 3 {
		t.Fatalf("wake after a healthy reconcile built %d snapshots, want the previous wake's 3", f.builds)
	}
}

// A failed unarchive write must not settle the gate either: the decision the
// write would have cleared stays in force, so the next wake must re-run the
// reconcile rather than replay past it. Reads stay healthy throughout — a
// second connection holding the WAL writer lock fails only the store's write,
// while its decision reads still see the archived row.
func TestSnapshotWakeRetriesWhenTheUnarchiveWriteFails(t *testing.T) {
	decided := time.Date(2026, 8, 19, 16, 51, 56, 0, time.UTC)
	// An eligible session: created after the decision, resolving into the
	// archived project. Its directory does not exist locally, so the
	// identity rides the state-dir fallback the way a real capture of a
	// moved checkout would, on both of a capture's path maps.
	snapshot := navigationSnapshot{
		metas: []schema.SessionMeta{{
			ID:        "s-new",
			CreatedAt: decided.Add(time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/proj"},
		}},
		projects:      map[string]identifier.Project{"/work/proj": {ID: "p"}},
		localProjects: map[string]identifier.Project{"/work/proj": {ID: "p"}},
	}
	dbPath := filepath.Join(t.TempDir(), "index.db")
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(dbPath))
	project := archiveProject(t, archive, "", decided)

	f := newSnapshotWakeFixture(t)
	f.snapshot = func() navigationSnapshot { return snapshot }

	// Hold the WAL writer lock from a second connection: reads proceed, the
	// store's unarchive UPDATE fails after its busy timeout.
	blocker, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(100)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { blocker.Close() })
	tx, err := blocker.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS _writer_block(x)`); err != nil {
		t.Fatal(err)
	}

	runHubAttention(t.Context(), f.web, archive, f.watcher, f.gate)
	if f.builds != 1 {
		t.Fatalf("blocked wake built %d snapshots, want 1", f.builds)
	}
	// Writes are restored with no change to the input revision: the next
	// wake must re-run the reconcile and clear the archived decision.
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	runHubAttention(t.Context(), f.web, archive, f.watcher, f.gate)
	if f.builds != 2 {
		t.Fatalf("wake after the failed write built %d snapshots, want 2: a failed unarchive write must not settle the gate", f.builds)
	}
	assertProjectUnarchived(t, archive, project)
}

// One unreadable session must not block the reconcile's other work: the
// per-session state-dir read is retried next wake (the error keeps the gate
// unsettled), while healthy sessions in other archived projects still get
// their unarchive writes this wake.
func TestSnapshotWakeReconcileContinuesPastAnUnreadableSession(t *testing.T) {
	decided := time.Date(2026, 8, 19, 16, 51, 56, 0, time.UTC)
	// A live session in archived project p1 whose state directory is
	// unreadable, and a new past session in archived project p2.
	snapshot := navigationSnapshot{
		metas: []schema.SessionMeta{{
			ID:        "s2-new",
			CreatedAt: decided.Add(time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/p2"},
		}},
		live: []hubcore.LiveEntry{{
			Entry:     rendezvous.Entry{SessionID: "s1-live", WorkingDir: "/work/p1", StateDir: "/no-such-state-dir"},
			SessionID: "s1-live", Status: "working",
			Project: identifier.Project{ID: "p1-0123456789"},
		}},
		projects: map[string]identifier.Project{
			"/work/p1": {ID: "p1-0123456789"},
			"/work/p2": {ID: "p2-0123456789"},
		},
		localProjects: map[string]identifier.Project{
			"/work/p1": {ID: "p1-0123456789"},
			"/work/p2": {ID: "p2-0123456789"},
		},
	}
	f := newSnapshotWakeFixture(t)
	f.snapshot = func() navigationSnapshot { return snapshot }
	if err := f.archive.Set("", "project", "p1-0123456789", true, decided); err != nil {
		t.Fatal(err)
	}
	if err := f.archive.Set("", "project", "p2-0123456789", true, decided); err != nil {
		t.Fatal(err)
	}

	runHubAttention(t.Context(), f.web, f.archive, f.watcher, f.gate)
	if f.builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", f.builds)
	}
	// The unreadable session keeps its own retry pending, but the healthy
	// project's unarchive must have landed this wake.
	decisions, err := f.archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if archived, ok := decisions[hubcore.ProjectDecisionKey("", "p2-0123456789")]; !ok || archived {
		t.Fatalf("healthy project's decision = (%t, present=%t), want the unarchive to have cleared it", archived, ok)
	}
}

// A wake whose ownership scan failed publishes what it could read but must
// not record its revision as settled: the failed rows would otherwise stay
// missing from the roster until some unrelated input changed. The next tick
// re-derives and self-heals, exactly as the ungated wake did.
func TestSnapshotWakeRetriesWhenOwnershipScanFailed(t *testing.T) {
	f := newSnapshotWakeFixture(t)
	f.snapshot = func() navigationSnapshot {
		return navigationSnapshot{ownershipErr: errors.New("ownership scan failed")}
	}

	f.run(t)
	if f.builds != 1 {
		t.Fatalf("degraded wake built %d snapshots, want 1", f.builds)
	}
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("wake after a degraded scan built %d snapshots, want 2: the failed scan must not settle the gate", f.builds)
	}
	// Once a scan succeeds, the wake settles again.
	f.snapshot = func() navigationSnapshot { return navigationSnapshot{} }
	f.run(t)
	f.run(t)
	if f.builds != 3 {
		t.Fatalf("wakes after a healthy scan built %d snapshots, want 3", f.builds)
	}
}

// TestRunMainConfiguresPreAuthHeaderAndIdleDeadlines pins the hub's production
// http.Server deadlines. Exact values, not merely positivity, so a silent
// widening or removal fails.
func TestRunMainConfiguresPreAuthHeaderAndIdleDeadlines(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	// runMain only closes hubListener on its early error paths; on a stubbed
	// serve success it would leak. Bind one here and own its close.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	deps.listen = func(context.Context, string, string) (net.Listener, error) { return ln, nil }
	var got *http.Server
	deps.serve = func(_ context.Context, srv hubHTTPServer) error {
		hs, ok := srv.(*listenerHTTPServer)
		if !ok {
			t.Fatalf("serve received %T, want *listenerHTTPServer", srv)
		}
		got = hs.Server
		return nil
	}
	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	if got == nil {
		t.Fatal("hub never constructed its http.Server")
	}
	if want := 10 * time.Second; got.ReadHeaderTimeout != want {
		t.Fatalf("ReadHeaderTimeout = %v, want %v", got.ReadHeaderTimeout, want)
	}
	if want := 120 * time.Second; got.IdleTimeout != want {
		t.Fatalf("IdleTimeout = %v, want %v", got.IdleTimeout, want)
	}
}

// TestRunMainHubLockDerivesFromConfiguredHubStateRoot guards against
// hub.lock's path silently reverting to a raw home-dir join: a configured
// hub_state_root (cfg.HubStateRoot) must relocate the lock alongside the
// rest of the hub's machine state (auth-token, index.db, deletions/), not
// leave it pinned under the real home directory.
func TestRunMainHubLockDerivesFromConfiguredHubStateRoot(t *testing.T) {
	root := t.TempDir()
	// HOME/XDG point somewhere hub.lock must NOT end up, so a raw home-dir
	// join would be caught rather than accidentally matching HubStateRoot.
	t.Setenv("HOME", filepath.Join(root, "unused-home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "unused-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "unused-state"))

	hubStateRoot := filepath.Join(root, "configured-hub-state-root")

	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.RunDir = filepath.Join(root, "run")
	cfg.StateGlob = filepath.Join(root, "projects", "*")
	cfg.PastIndexDB = filepath.Join(hubStateRoot, "index.db")
	cfg.HubStateRoot = hubStateRoot
	cfg.PluginAutoUpgrade = false
	if err := os.MkdirAll(cfg.HubStateRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var gotLockPath string
	deps := newHermeticMainDeps(ctx, cfg)
	deps.acquireLock = func(path string) (func(), error) { gotLockPath = path; return func() {}, nil }
	deps.serve = func(_ context.Context, srv hubHTTPServer) error { cancel(); return nil }

	if err := runMain(nil, os.Stderr, deps); err != nil {
		t.Fatalf("runMain: %v", err)
	}

	want := filepath.Join(hubStateRoot, "hub.lock")
	if gotLockPath != want {
		t.Fatalf("lockPath = %q, want %q (must derive from cfg.HubStateRoot, not a raw home-dir join)", gotLockPath, want)
	}
	for _, root := range []string{hubStateRoot, filepath.Join(root, "unused-state", "evener")} {
		if _, err := os.Lstat(filepath.Join(root, "hub-endpoint.json")); !os.IsNotExist(err) {
			t.Fatalf("stopped hub retained a live endpoint under %s: %v", root, err)
		}
	}
}

// TestRunMainFixesThePluginRegistryRootBeforeLaunchingChildren proves the
// bootstrap boundary holds one concrete registry root. A child inherits an
// environment that launch config may override, so passing an empty root here
// would let it resolve a different registry than the hub used for validation.
func TestRunMainFixesThePluginRegistryRootBeforeLaunchingChildren(t *testing.T) {
	root := t.TempDir()
	configRoot := filepath.Join(root, "config")
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))

	cfg := DefaultConfig()
	cfg.Addr = "127.0.0.1:0"
	cfg.RunDir = filepath.Join(root, "run")
	cfg.StateGlob = filepath.Join(root, "projects", "*")
	cfg.PastIndexDB = filepath.Join(root, "hub", "index.db")
	cfg.HubStateRoot = filepath.Join(root, "hub")
	cfg.PluginAutoUpgrade = false
	if err := os.MkdirAll(cfg.HubStateRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var webConfig hubcore.WebConfig
	deps := newHermeticMainDeps(ctx, cfg)
	deps.afterWeb = func(web *WebServer) { webConfig = web.cfg }

	if err := runMain(nil, os.Stderr, deps); err != nil {
		t.Fatalf("runMain: %v", err)
	}

	wantRoot := plugins.NewManager("").Root
	if webConfig.PluginRoot != wantRoot {
		t.Fatalf("WebConfig.PluginRoot = %q, want %q", webConfig.PluginRoot, wantRoot)
	}
	args := buildSpawnArgs(hubcore.SpawnRequest{PluginRoot: webConfig.PluginRoot})
	rootFlag := slices.Index(args, "--plugin-root")
	if rootFlag < 0 || rootFlag+1 == len(args) || args[rootFlag+1] != wantRoot {
		t.Fatalf("spawn args = %v, want --plugin-root %q", args, wantRoot)
	}
}

// A hub cannot start without a state home even when its config names every
// path itself: its registry cache and OAuth records live under the default
// state root. It must say so on stderr rather than exit silently.
func TestRunMainReportsDefaultPathsWithoutStateHome(t *testing.T) {
	for name, blank := range map[string]func(*Config){
		"run dir":    func(cfg *Config) { cfg.RunDir = "" },
		"state glob": func(cfg *Config) { cfg.StateGlob = "" },
		"past index": func(cfg *Config) { cfg.PastIndexDB = "" },
		"nothing":    func(*Config) {},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", "home") // relative: names no home
			t.Setenv("XDG_STATE_HOME", "")
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))

			cfg := DefaultConfig()
			cfg.Addr = "127.0.0.1:0"
			cfg.HubStateRoot = filepath.Join(root, "state")
			cfg.PluginAutoUpgrade = false
			if err := os.MkdirAll(cfg.HubStateRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			cfg.RunDir = filepath.Join(root, "run")
			cfg.StateGlob = filepath.Join(root, "projects", "*")
			cfg.PastIndexDB = filepath.Join(cfg.HubStateRoot, "index.db")
			blank(&cfg)

			deps := defaultMainDeps()
			deps.loadConfig = func(string, bool) (Config, error) { return cfg, nil }
			deps.ensureDirs = func() error { return nil }
			deps.acquireLock = func(string) (func(), error) { return func() {}, nil }
			deps.loadRegistry = hermeticRegistryLoader
			deps.loadAuthToken = func(string) (string, error) { return "auth-token", nil }
			deps.loadCredentials = func(string) (*credentials.Store, error) { return &credentials.Store{}, nil }

			var stderr bytes.Buffer
			err := runMain(nil, &stderr, deps)
			if !errors.Is(err, userdirs.ErrNoStateHome) {
				t.Fatalf("runMain error = %v, want ErrNoStateHome", err)
			}
			if stderr.Len() == 0 {
				t.Fatal("runMain returned the error without telling the operator")
			}
		})
	}
}

var hubPprofLogLine = regexp.MustCompile(`pprof listening url=(http://\S+/debug/pprof/)`)

// TestRunMainServesLivePprofWhileRunning pins the hub's wiring of
// EVENER_PPROF_ADDR: it logs the address it actually bound, the endpoint
// answers while the hub serves, and it is gone once the hub returns.
func TestRunMainServesLivePprofWhileRunning(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	t.Setenv(envvars.EVENERPprofAddr.Name, "127.0.0.1:0")

	var stderr bytes.Buffer
	var pprofURL string
	var statusWhileServing int
	deps.serve = func(context.Context, hubHTTPServer) error {
		m := hubPprofLogLine.FindStringSubmatch(stderr.String())
		if m == nil {
			return nil
		}
		pprofURL = m[1]
		resp, err := http.Get(pprofURL)
		if err != nil {
			t.Errorf("GET pprof while serving: %v", err)
			return nil
		}
		_ = resp.Body.Close()
		statusWhileServing = resp.StatusCode
		return nil
	}

	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	if pprofURL == "" {
		t.Fatalf("hub never logged a live pprof address:\n%s", stderr.String())
	}
	if strings.Contains(pprofURL, ":0/") {
		t.Fatalf("hub logged %q; want the kernel-assigned port", pprofURL)
	}
	if statusWhileServing != http.StatusOK {
		t.Fatalf("pprof index while serving = %d, want 200", statusWhileServing)
	}
	if resp, err := http.Get(pprofURL); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("pprof endpoint still answering after the hub returned (status %d)", resp.StatusCode)
	}
}

func TestRunMainRefusesNonLoopbackPprofAddr(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	t.Setenv(envvars.EVENERPprofAddr.Name, "0.0.0.0:0")
	deps.serve = func(context.Context, hubHTTPServer) error {
		t.Error("hub reached serve with a non-loopback pprof address")
		return nil
	}
	var stderr bytes.Buffer
	err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps)
	if err == nil || !strings.Contains(err.Error(), envvars.EVENERPprofAddr.Name) {
		t.Fatalf("runMain error = %v; want a refusal naming %s", err, envvars.EVENERPprofAddr.Name)
	}
}

func TestRunMainStartsNoPprofWhenUnset(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	t.Setenv(envvars.EVENERPprofAddr.Name, "")
	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	if m := hubPprofLogLine.FindStringSubmatch(stderr.String()); m != nil {
		t.Fatalf("hub started pprof on %s with %s unset", m[1], envvars.EVENERPprofAddr.Name)
	}
}

// TestRunMainStartsWithoutPprofWhenItsAddressIsTaken pins that a pprof bind
// failure is a warning: the hub still serves, just without pprof.
func TestRunMainStartsWithoutPprofWhenItsAddressIsTaken(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = taken.Close() }()
	t.Setenv(envvars.EVENERPprofAddr.Name, taken.Addr().String())
	served := false
	deps.serve = func(context.Context, hubHTTPServer) error {
		served = true
		return nil
	}
	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain with a taken pprof address: %v, stderr=%s", err, stderr.String())
	}
	if !served {
		t.Fatalf("hub never reached serve:\n%s", stderr.String())
	}
	line := stderr.String()
	if !strings.Contains(line, "[hub] running without pprof") || !strings.Contains(line, "env="+envvars.EVENERPprofAddr.Name) {
		t.Fatalf("hub did not warn that pprof is off with its env field:\n%s", line)
	}
}

// TestRunMainProbesACredentialASessionWasRefused pins the startup wiring of
// the session credential watch (#3539): runMain hooks the watch onto the
// hub's roster and hands it the background runner, so a live daemon
// whose turn the provider refused makes the hub check that instance's
// credential without anyone pressing Test.
func TestRunMainProbesACredentialASessionWasRefused(t *testing.T) {
	if got := runMainWithARefusedSession(t, generousProbeTimeout); got != 1 {
		t.Fatalf("credential checks = %d, want one for the instance the session's turn was refused on", got)
	}
}

// generousProbeTimeout is the roster probe timeout this test reads a real
// daemon under, far above any loaded runner's loopback latency.
const generousProbeTimeout = 30 * time.Second

// runMainWithARefusedSession runs the hub, with the roster probe timeout
// probeTimeout (zero is production's), against one live daemon whose root
// thread rests on a turn the provider refused (a 401 on "base"), and returns
// how many credential checks the hub ran before runMain returned. The daemon
// is a real AppWire server the hub's own status prober reads; only the
// credential check's model listing is scripted. runMain waits for its
// background runner before it returns, and the check runs there.
func runMainWithARefusedSession(t *testing.T, probeTimeout time.Duration) int {
	t.Helper()
	root, cfg, deps := newTraceMainTestDeps(t)
	deps.rosterProbeTimeout = probeTimeout
	var checks atomic.Int32
	providerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		checks.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"refused"}}`))
	}))
	t.Cleanup(providerSrv.Close)
	providers := filepath.Join(root, "config", "evener", "providers.toml")
	if err := os.MkdirAll(filepath.Dir(providers), 0o700); err != nil {
		t.Fatal(err)
	}
	providersContent := "default = \"base\"\n\n[providers.base]\nbase = \"anthropic\"\nbase_url = \"" + providerSrv.URL + "\"\napi_key = \"sk-inline\"\n"
	if err := os.WriteFile(providers, []byte(providersContent), 0o600); err != nil {
		t.Fatal(err)
	}

	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	entry := residentEntryForTest(t, os.Getpid())
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadList, func(context.Context, appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		return appwire.ThreadListResponse{Data: []appwire.Thread{{
			ID: entry.SessionID, SessionID: entry.SessionID, Source: "local",
			Status: appwire.ThreadStatus{Type: appwire.ThreadStatusSystemError},
			Evener: appwire.EvenerThread{Failure: &appwire.ThreadFailure{
				Title: "Turn failed",
				Cause: providerCause("base", http.StatusUnauthorized),
			}},
		}}}, nil
	})
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)
	entry.Endpoint = "ws" + daemonHTTP.URL[len("http"):]
	writeRendezvous(t, cfg.RunDir, entry)

	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	return int(checks.Load())
}

// shutdownProbe records, at the moment the hub closes its listener and
// releases its lock, which of the earlier shutdown steps have already happened.
// The steps are observed through their effects on real hub state: the endpoint
// record on disk, the serve context, and the AppWire server's lifetime.
type shutdownProbe struct {
	mu              sync.Mutex
	stateRoot       string
	serveCtx        context.Context
	web             *WebServer
	listenerClosed  int
	released        int
	atListenerClose *shutdownSnapshot
	atRelease       *shutdownSnapshot
	// A background worker that outlives the cancel by a beat: it records the
	// state it sees when cancelled, then finishes only after a delay, so a hub
	// that stopped waiting for background work would move on without it.
	atBackgroundCancel *shutdownSnapshot
	atWorkerFinish     *shutdownSnapshot
	workerFinished     bool
}

type shutdownSnapshot struct {
	endpointRetired     bool
	backgroundDone      bool
	appRPCShutdownBegun bool
	listenerClosed      bool
	workerFinished      bool
}

func (p *shutdownProbe) snapshot() *shutdownSnapshot {
	_, readErr := hubendpoint.Read(p.stateRoot)
	s := &shutdownSnapshot{
		endpointRetired: readErr != nil,
		listenerClosed:  p.listenerClosed > 0,
		workerFinished:  p.workerFinished,
	}
	if p.serveCtx != nil {
		s.backgroundDone = p.serveCtx.Err() != nil
	}
	if p.web != nil {
		s.appRPCShutdownBegun = p.web.appRPC.Lifetime().Err() != nil
	}
	return s
}

type recordingListener struct {
	net.Listener
	probe *shutdownProbe
}

func (l *recordingListener) Close() error {
	l.probe.mu.Lock()
	defer l.probe.mu.Unlock()
	if l.probe.atListenerClose == nil {
		l.probe.atListenerClose = l.probe.snapshot()
	}
	l.probe.listenerClosed++
	return l.Listener.Close()
}

// workerCleanupDelay is how long the probe worker keeps running after it is
// cancelled; the hub must wait it out before closing the listener.
const workerCleanupDelay = 100 * time.Millisecond

func newShutdownProbeDeps(t *testing.T) (*shutdownProbe, Config, mainDeps) {
	t.Helper()
	_, cfg, deps := newTraceMainTestDeps(t)
	probe := &shutdownProbe{stateRoot: cfg.HubStateRoot}
	deps.acquireLock = func(string) (func(), error) {
		return func() {
			probe.mu.Lock()
			defer probe.mu.Unlock()
			probe.atRelease = probe.snapshot()
			probe.released++
		}, nil
	}
	plainListen := deps.listen
	deps.listen = func(ctx context.Context, network, addr string) (net.Listener, error) {
		ln, err := plainListen(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &recordingListener{Listener: ln, probe: probe}, nil
	}
	deps.afterWeb = func(web *WebServer) { probe.web = web }
	deps.startLaunchPrefetch = func(ctx context.Context, _ *WebServer, startBackground func(func())) {
		startBackground(func() {
			<-ctx.Done()
			probe.mu.Lock()
			probe.atBackgroundCancel = probe.snapshot()
			probe.mu.Unlock()
			time.Sleep(workerCleanupDelay)
			probe.mu.Lock()
			probe.atWorkerFinish = probe.snapshot()
			probe.workerFinished = true
			probe.mu.Unlock()
		})
	}
	return probe, cfg, deps
}

func runShutdownProbe(cfg Config, deps mainDeps) error {
	var stderr bytes.Buffer
	return runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps)
}

// Leaving the hub unwinds in a fixed order: the endpoint record is retired,
// background work is cancelled and awaited, the AppWire server is shut down
// (its deferred call returns before the next step runs), the listener closes,
// and only then is the lock released. A new hub may start the
// moment the lock is released, so the record and the listener must be gone by
// then.
func TestRunMainShutsDownInDependencyOrder(t *testing.T) {
	for name, serveErr := range map[string]error{
		"serve returns cleanly":  nil,
		"serve returns an error": errors.New("serve failed"),
	} {
		t.Run(name, func(t *testing.T) {
			probe, cfg, deps := newShutdownProbeDeps(t)
			deps.serve = func(ctx context.Context, _ hubHTTPServer) error {
				probe.mu.Lock()
				probe.serveCtx = ctx
				probe.mu.Unlock()
				if _, err := hubendpoint.Read(probe.stateRoot); err != nil {
					t.Errorf("the endpoint record was not published before serving: %v", err)
				}
				return serveErr
			}
			err := runShutdownProbe(cfg, deps)
			if !errors.Is(err, serveErr) {
				t.Fatalf("runMain error = %v, want %v", err, serveErr)
			}
			assertShutdownOrder(t, probe)
		})
	}
}

// A signal ends serving first: the signal context cancels background work and
// the HTTP server's own shutdown closes the listener before runMain unwinds.
// The endpoint record is retired before that listener closes, because its port
// is anyone's afterwards. Whatever the order up to that point, the lock is still
// released last, after every shutdown step has finished.
func TestRunMainReleasesTheLockLastAfterASignal(t *testing.T) {
	probe, cfg, deps := newShutdownProbeDeps(t)
	signalCtx, signal := context.WithCancel(t.Context())
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) {
		return signalCtx, signal
	}
	deps.serve = func(ctx context.Context, srv hubHTTPServer) error {
		probe.mu.Lock()
		probe.serveCtx = ctx
		probe.mu.Unlock()
		signal()
		return serveHub(ctx, srv)
	}
	if err := runShutdownProbe(cfg, deps); err != nil {
		t.Fatalf("runMain: %v", err)
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	rel := probe.atRelease
	if rel == nil || probe.released != 1 {
		t.Fatalf("lock released %d times", probe.released)
	}
	if at := probe.atListenerClose; at == nil || !at.endpointRetired {
		t.Errorf("the listener closed while the endpoint record was still published: %+v", at)
	}
	if !rel.listenerClosed || !rel.endpointRetired || !rel.backgroundDone || !rel.appRPCShutdownBegun || !rel.workerFinished {
		t.Errorf("the lock was released with shutdown unfinished: %+v", rel)
	}
}

// A failure after the listener is bound unwinds through the same closes: the
// listener is closed and the lock released, with no endpoint ever published.
func TestRunMainReleasesListenerAndLockWhenStartupFailsAfterListening(t *testing.T) {
	probe, cfg, deps := newShutdownProbeDeps(t)
	// A recovery state file the hub cannot decode fails startup right after the
	// listener is bound.
	recoveryDir := filepath.Join(cfg.HubStateRoot, "recovery")
	if err := os.MkdirAll(recoveryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recoveryDir, "state.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	served := false
	deps.serve = func(context.Context, hubHTTPServer) error { served = true; return nil }

	if err := runShutdownProbe(cfg, deps); err == nil {
		t.Fatal("runMain accepted an undecodable recovery state")
	}
	if served {
		t.Fatal("the hub served despite failing startup")
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if probe.listenerClosed == 0 || probe.released != 1 {
		t.Fatalf("listener closed %d times, lock released %d times; want the listener closed and the lock released once", probe.listenerClosed, probe.released)
	}
	if !probe.atRelease.listenerClosed {
		t.Fatal("the lock was released before the listener closed")
	}
	if !probe.atRelease.endpointRetired {
		t.Fatal("an endpoint record was live at release")
	}
}

func assertShutdownOrder(t *testing.T, probe *shutdownProbe) {
	t.Helper()
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if probe.atListenerClose == nil || probe.atRelease == nil || probe.released != 1 {
		t.Fatalf("listener closed %d times, lock released %d times", probe.listenerClosed, probe.released)
	}
	cancelled := probe.atBackgroundCancel
	if cancelled == nil {
		t.Fatal("the background worker was never cancelled")
	}
	if !cancelled.endpointRetired {
		t.Error("background work was cancelled while the endpoint record was still published")
	}
	if cancelled.appRPCShutdownBegun || cancelled.listenerClosed {
		t.Errorf("the AppWire server began shutting down or the listener closed before background work was cancelled: %+v", cancelled)
	}
	if probe.atWorkerFinish == nil || probe.atWorkerFinish.appRPCShutdownBegun {
		t.Error("the AppWire server began shutting down before background work finished")
	}
	at := probe.atListenerClose
	if !at.workerFinished {
		t.Error("the listener closed before background work finished")
	}
	if !at.endpointRetired {
		t.Error("the listener closed while the endpoint record was still published")
	}
	if !at.backgroundDone {
		t.Error("the listener closed before background work was cancelled")
	}
	if !at.appRPCShutdownBegun {
		t.Error("the listener closed before the AppWire server began shutting down")
	}
	rel := probe.atRelease
	if !rel.listenerClosed {
		t.Error("the lock was released before the listener closed")
	}
	if !rel.endpointRetired || !rel.backgroundDone || !rel.appRPCShutdownBegun || !rel.workerFinished {
		t.Errorf("the lock was released with shutdown unfinished: %+v", rel)
	}
}
