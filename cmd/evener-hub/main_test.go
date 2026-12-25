package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm/registry"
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
	deps := mainDeps{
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
	deps := mainDeps{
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
		serve: func(context.Context, hubHTTPServer) error {
			served = true
			return nil
		},
	}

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
	deps := mainDeps{
		loadRegistry:    hermeticRegistryLoader,
		loadConfig:      func(string, bool) (Config, error) { return cfg, nil },
		ensureDirs:      func() error { return nil },
		acquireLock:     func(string) (func(), error) { return func() {}, nil },
		loadAuthToken:   func(string) (string, error) { return "auth-token", nil },
		loadCredentials: credentials.LoadStore,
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
		serve: func(context.Context, hubHTTPServer) error {
			served = true
			return nil
		},
		afterWeb: func(w *WebServer) { web = w },
	}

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
