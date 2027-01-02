package hub

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostlock"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/hubendpoint"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/test/e2e/fakellm"
)

func endpointTestRoot(t *testing.T) (string, string) {
	t.Helper()
	// Endpoint reports name the config file by its canonical path, so the
	// fixture root is canonical for the path comparisons built from it.
	root := testfs.CanonicalTempDir(t)
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "EVENER_") && key != "EVENER_HOST_TEMP_BASES" && key != "EVENER_OFFLINE" && key != liveStackWarmEnv {
			t.Setenv(key, "")
			_ = os.Unsetenv(key)
		}
	}
	state := filepath.Join(root, "hub-state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	return root, state
}
func endpointTestConfig(t *testing.T, root, state, addr string) string {
	t.Helper()
	path := filepath.Join(root, "hub.toml")
	data := "addr = " + strconv.Quote(addr) + "\nhub_state_root = " + strconv.Quote(state) + "\nrun_dir = " + strconv.Quote(filepath.Join(root, "run")) + "\npast_index_db = " + strconv.Quote(filepath.Join(state, "index.db")) + "\nstate_glob = " + strconv.Quote(filepath.Join(root, "projects", "*")) + "\nplugin_auto_upgrade = false\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
func endpointCommand(t *testing.T, path string) hubendpoint.Report {
	t.Helper()
	var out, errOut bytes.Buffer
	if err := runEndpoint([]string{"--json", "--config", path}, &out, &errOut, defaultMainDeps()); err != nil {
		t.Fatalf("endpoint: %v (stderr %s)", err, errOut.String())
	}
	report, err := hubendpoint.DecodeReport(&out)
	if err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	return report
}

func TestEndpointConfigFileIdentity(t *testing.T) {
	root, state := endpointTestRoot(t)
	config := endpointTestConfig(t, root, state, "127.0.0.1:0")
	if err := os.MkdirAll(filepath.Join(root, "physical", "inner"), 0700); err != nil {
		t.Fatal(err)
	}
	other := endpointTestConfig(t, filepath.Join(root, "physical"), state, "127.0.0.1:0")
	if err := os.Symlink(config, filepath.Join(root, "alias.toml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "physical", "inner"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root) // Relative selections belong to the hub process, not its controller.
	for _, tc := range []struct{ name, cwd, selected, want string }{
		{"absolute", "", config, config},
		{"relative", "", "hub.toml", config},
		{"symlink", "", "alias.toml", config},
		{"dotdot", "", "physical/../hub.toml", config},
		{"symlink-dotdot-equivalent", "", "link/../../hub.toml", config},
		{"symlink-dotdot-different", "", "link/../hub.toml", other},
		// The kernel resolves .. from the physical cwd (physical/inner), while
		// $PWD still spells the cwd through link.
		{"symlinked-cwd-dotdot", "link", "../hub.toml", other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cwd != "" {
				t.Chdir(filepath.Join(root, tc.cwd))
			}
			report := endpointCommand(t, tc.selected)
			want, err := filepath.EvalSymlinks(tc.want)
			if err != nil {
				t.Fatal(err)
			}
			if report.ConfigPath != want || !filepath.IsAbs(report.ConfigPath) || report.SchemaVersion != 1 {
				t.Fatalf("report config=%q schema=%d, want config=%q schema=1", report.ConfigPath, report.SchemaVersion, want)
			}
			selectedFile, err := os.Stat(tc.selected)
			if err != nil {
				t.Fatal(err)
			}
			reportedFile, err := os.Stat(report.ConfigPath)
			if err != nil || !os.SameFile(selectedFile, reportedFile) {
				t.Fatalf("report changed the kernel-selected file: %v", err)
			}
		})
	}
}

func TestEndpointReadOnly(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	report := endpointCommand(t, path)
	if report.State != "stopped" || report.Running != nil || report.ConfiguredListenAddr != "127.0.0.1:0" || report.ListenSource != "config" || !report.ConfigExists {
		t.Fatalf("stopped report: %+v", report)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("endpoint rewrote config")
	}
	for _, name := range []string{"hub.lock", "hub-endpoint.json", "auth-token"} {
		if _, err := os.Lstat(filepath.Join(state, name)); !os.IsNotExist(err) {
			t.Fatalf("created %s: %v", name, err)
		}
	}
	tokenPath := filepath.Join(state, "auth-token")
	const sentinel = "disposable-credential-sentinel"
	if err := os.WriteFile(tokenPath, []byte(sentinel), 0600); err != nil {
		t.Fatal(err)
	}
	beforeToken, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := runEndpoint([]string{"--json", "--config", path}, &stdout, &stderr, defaultMainDeps()); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stdout.Bytes(), []byte(sentinel)) || bytes.Contains(stderr.Bytes(), []byte(sentinel)) {
		t.Fatal("credential leaked during discovery")
	}
	afterToken, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(contents) != sentinel || !beforeToken.ModTime().Equal(afterToken.ModTime()) {
		t.Fatal("discovery modified token file")
	}
}
func TestEndpointBoundPortZero(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	release, err := hostlock.AcquireLock(filepath.Join(state, "hub.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			_ = json.NewEncoder(w).Encode(map[string]any{"boot_id": "boot-1", "hub_addr": ln.Addr().String(), "started_at": "2026-10-15T00:00:00Z", "version": "v", "backend_git_sha": "sha"})
			return
		}
		http.NotFound(w, r)
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	defer func() { _ = server.Close(); <-done }()
	record := hubendpoint.Record{SchemaVersion: 1, BootID: "boot-1", PID: os.Getpid(), StartedAt: time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC), ConfigPath: path, HubStateRoot: state, RequestedListenAddr: "127.0.0.1:0", ListenSource: "config", BoundAddr: ln.Addr().String(), LocalURL: "http://" + ln.Addr().String()}
	remove, err := hubendpoint.Publish(state, record)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := remove(); err != nil {
			t.Error(err)
		}
	}()
	report := endpointCommand(t, path)
	if report.State != "running" || report.Running == nil {
		t.Fatalf("expected verified running: %+v", report)
	}
	if report.ConfiguredListenAddr != "127.0.0.1:0" || report.Running.BoundAddr != ln.Addr().String() || report.Running.BootID != "boot-1" || report.Running.Version != "v" {
		t.Fatalf("configured vs bound: %+v", report)
	}
	_, port, _ := net.SplitHostPort(report.Running.BoundAddr)
	if port == "0" {
		t.Fatal("record reported port zero")
	}
	info, err := os.Stat(filepath.Join(state, "hub-endpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("record mode %v", info.Mode())
	}
}
func TestEndpointLifecycle(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	if got := endpointCommand(t, path); got.State != "stopped" {
		t.Fatalf("before lock: %+v", got)
	}
	release, err := hostlock.AcquireLock(filepath.Join(state, "hub.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if got := endpointCommand(t, path); got.State != "starting" || got.Reason != "lock_held_without_record" {
		t.Fatalf("lock before publish: %+v", got)
	}
	release()
	if got := endpointCommand(t, path); got.State != "stopped" {
		t.Fatalf("after release: %+v", got)
	}
}
func TestEndpointRejectsReusedPort(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	release, err := hostlock.AcquireLock(filepath.Join(state, "hub.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	old, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	oldAddr := old.Addr().String()
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", oldAddr)
	if err != nil {
		t.Fatalf("rebind old port: %v", err)
	}
	defer ln.Close()
	requests := make(chan http.Header, 2)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Clone()
		_ = json.NewEncoder(w).Encode(map[string]any{"boot_id": "other-boot", "hub_addr": ln.Addr().String(), "started_at": "2026-10-15T00:00:00Z"})
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	defer func() { _ = server.Close(); <-done }()
	record := hubendpoint.Record{SchemaVersion: 1, BootID: "old-boot", PID: os.Getpid(), StartedAt: time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC), ConfigPath: path, HubStateRoot: state, RequestedListenAddr: "127.0.0.1:0", ListenSource: "config", BoundAddr: ln.Addr().String(), LocalURL: "http://" + ln.Addr().String()}
	remove, err := hubendpoint.Publish(state, record)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remove() }()
	report := endpointCommand(t, path)
	if report.State == "running" || report.Running != nil {
		t.Fatalf("accepted old identity: %+v", report)
	}
	h := testwait.Receive(t, "the replacement probe request", requests)
	if h.Get("Authorization") != "" {
		t.Fatal("sent token on probe")
	}
}
func TestEndpointConfigChangedWhileRunning(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	release, err := hostlock.AcquireLock(filepath.Join(state, "hub.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	started := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"boot_id": "boot-unchanged", "hub_addr": ln.Addr().String(), "started_at": started})
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	defer func() { _ = server.Close(); <-done }()
	record := hubendpoint.Record{SchemaVersion: 1, BootID: "boot-unchanged", PID: os.Getpid(), StartedAt: started, ConfigPath: path, HubStateRoot: state, RequestedListenAddr: "127.0.0.1:0", ListenSource: "config", BoundAddr: ln.Addr().String(), LocalURL: "http://" + ln.Addr().String()}
	remove, err := hubendpoint.Publish(state, record)
	if err != nil {
		t.Fatal(err)
	}
	endpointTestConfig(t, root, state, "127.0.0.1:9999")
	report := endpointCommand(t, path)
	if report.State != "running" || report.Running == nil || report.Running.BoundAddr != ln.Addr().String() || report.ConfiguredListenAddr != "127.0.0.1:9999" {
		t.Fatalf("edited listener displaced actual instance: %+v", report)
	}
	otherRoot := filepath.Join(root, "other-owner")
	if err := os.MkdirAll(otherRoot, 0700); err != nil {
		t.Fatal(err)
	}
	endpointTestConfig(t, root, otherRoot, "127.0.0.1:9999")
	if got := endpointCommand(t, path); got.State != "stopped" || got.Running != nil || got.HubStateRoot != otherRoot {
		t.Fatalf("changed state root reused old owner: %+v", got)
	}
	endpointTestConfig(t, root, state, "127.0.0.1:9999")
	replacement := record
	replacement.BootID = "new-boot"
	newer, err := hubendpoint.Publish(state, replacement)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = newer() }()
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	got, err := hubendpoint.Read(state)
	if err != nil || got.BootID != "new-boot" {
		t.Fatalf("old cleanup removed replacement: %+v, %v", got, err)
	}
}
func TestEndpointInvalidFlagDoesNotCreateState(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	var stdout, stderr bytes.Buffer
	err := runEndpoint([]string{"--json", "--config", path, "--addr="}, &stdout, &stderr, defaultMainDeps())
	var invalid *EndpointValidationError
	if !errors.As(err, &invalid) || invalid.Source != "flag" {
		t.Fatalf("invalid flag source: %T %+v", err, invalid)
	}
	if stdout.Len() != 0 {
		t.Fatal("partial report emitted")
	}
	if _, err := os.Lstat(filepath.Join(state, "hub.lock")); !os.IsNotExist(err) {
		t.Fatalf("invalid flag touched lock: %v", err)
	}
}

func TestEndpointCommandListenerPrecedence(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:9180")
	t.Setenv("EVENER_HUB_LISTEN_ADDR", "127.0.0.1:9181")
	if got := endpointCommand(t, path); got.ListenSource != "env" || got.ConfiguredListenAddr != "127.0.0.1:9181" {
		t.Fatalf("environment precedence: %+v", got)
	}
	var stdout, stderr bytes.Buffer
	if err := runEndpoint([]string{"--json", "--config", path, "--addr", "127.0.0.1:0"}, &stdout, &stderr, defaultMainDeps()); err != nil {
		t.Fatal(err)
	}
	got, err := hubendpoint.DecodeReport(&stdout)
	if err != nil || got.ListenSource != "flag" || got.ConfiguredListenAddr != "127.0.0.1:0" || got.Running != nil {
		t.Fatalf("flag precedence: %+v, %v", got, err)
	}
}

func TestEndpointActualHubLifecycle(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan struct{})
	deps := defaultMainDeps()
	deps.ensureDirs = func() error { return nil }
	deps.loadRegistry = hermeticRegistryLoader
	deps.loadAuthToken = func(string) (string, error) { return "auth-sentinel", nil }
	deps.loadCredentials = func(string) (*credentials.Store, error) { return &credentials.Store{}, nil }
	deps.startLivePrefetch = func(context.Context, *hubcore.ProviderRegistry, *hubAuthController, func(func()), func()) {}
	deps.startLaunchPrefetch = func(context.Context, *WebServer, func(func())) {}
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) { return ctx, func() {} }
	deps.serve = func(ctx context.Context, srv hubHTTPServer) error { close(served); return serveHub(ctx, srv) }
	done := make(chan error, 1)
	go func() {
		done <- runMain([]string{"--config", path}, io.Discard, deps)
		close(done)
	}()
	// The deferred cancel above has run by cleanup time; runMain must also
	// be gone before this test ends. A boot whose serve wait expired is
	// still working through startup, which does not watch ctx, and left
	// running it keeps writing this package's launch, client-version, and
	// bind-address globals with no edge the race detector can see. Closing
	// done after the buffered send means this receive never blocks a body
	// that already read the result, and holds cleanup until the goroutine
	// returns — the binary's deadline backstops a worker that never does.
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Errorf("runMain: %v", err)
		}
	})
	select {
	case <-served:
	case err := <-done:
		t.Fatalf("hub did not reach serving: %v", err)
	case <-time.After(testwait.Budget(t)):
		t.Fatal("hub did not reach serving")
	}
	report := endpointCommand(t, path)
	if report.State != "running" || report.Running == nil || report.Running.BootID != hubBootID || report.ConfiguredListenAddr != "127.0.0.1:0" || report.Running.RequestedListenAddr != "127.0.0.1:0" {
		t.Fatalf("real hub endpoint: %+v", report)
	}
	_, port, err := net.SplitHostPort(report.Running.BoundAddr)
	if err != nil || port == "0" || report.Running.StartedAt.IsZero() || report.Running.PID != os.Getpid() {
		t.Fatalf("real hub binding: %+v, %v", report.Running, err)
	}
	if report.Running.Version == "" {
		t.Fatal("health did not supply running version")
	}
	if _, err := os.Stat(filepath.Join(state, "hub-endpoint.json")); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(testwait.Budget(t)):
		t.Fatal("hub shutdown did not complete")
	}
	if _, err := os.Lstat(filepath.Join(state, "hub-endpoint.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hub did not retire record before lock release: %v", err)
	}
	if got := endpointCommand(t, path); got.State != "stopped" {
		t.Fatalf("after shutdown: %+v", got)
	}
}

func TestEndpointBindFailureAndConcurrentStarter(t *testing.T) {
	root, state := endpointTestRoot(t)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	path := endpointTestConfig(t, root, state, occupied.Addr().String())
	deps := defaultMainDeps()
	deps.ensureDirs = func() error { return nil }
	deps.loadRegistry = hermeticRegistryLoader
	deps.loadAuthToken = func(string) (string, error) { return "auth-sentinel", nil }
	deps.loadCredentials = func(string) (*credentials.Store, error) { return &credentials.Store{}, nil }
	if err := runMain([]string{"--config", path}, io.Discard, deps); err == nil {
		t.Fatal("occupied bind unexpectedly succeeded")
	}
	if _, err := os.Lstat(filepath.Join(state, "hub-endpoint.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bind failure published record: %v", err)
	}
	release, err := hostlock.AcquireLock(filepath.Join(state, "hub.lock"))
	if err != nil {
		t.Fatalf("failed boot retained lock: %v", err)
	}
	defer release()
	if _, err := hostlock.AcquireLock(filepath.Join(state, "hub.lock")); err == nil {
		t.Fatal("concurrent starter acquired held lock")
	}
	if got := endpointCommand(t, path); got.State != "starting" {
		t.Fatalf("lock winner before record: %+v", got)
	}
	if err := os.WriteFile(filepath.Join(state, "hub-endpoint.json"), []byte("not JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := endpointCommand(t, path); got.State != "unavailable" || got.Running != nil {
		t.Fatalf("corrupt held metadata: %+v", got)
	}
}

func TestEndpointCommandDispatch(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	var stdout, stderr bytes.Buffer
	if got := Run([]string{"endpoint", "--json", "--config", path}, nil, &stdout, &stderr); got != 0 {
		t.Fatalf("command exit = %d, stderr %s", got, stderr.String())
	}
	report, err := hubendpoint.DecodeReport(&stdout)
	if err != nil || report.State != "stopped" {
		t.Fatalf("dispatched report: %+v, %v", report, err)
	}
	if _, err := os.Lstat(filepath.Join(state, "hub.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dispatch created lock: %v", err)
	}
}

// This process publishes one genuine socket while holding the real flock; its
// parent uses SIGKILL to simulate a crash and waits for process exit.
func TestEndpointCrashChild(t *testing.T) {
	if os.Getenv("ENDPOINT_CRASH_CHILD") != "1" {
		return
	}
	root := os.Getenv("ENDPOINT_CRASH_ROOT")
	state := filepath.Join(root, "hub-state")
	path := filepath.Join(root, "hub.toml")
	release, err := hostlock.AcquireLock(filepath.Join(state, "hub.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	started := time.Now().UTC()
	boot := "crash-boot-" + strconv.Itoa(os.Getpid())
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"boot_id": boot, "hub_addr": ln.Addr().String(), "started_at": started})
	})}
	go func() { _ = server.Serve(ln) }()
	record := hubendpoint.Record{SchemaVersion: 1, BootID: boot, PID: os.Getpid(), StartedAt: started, ConfigPath: path, HubStateRoot: state, RequestedListenAddr: "127.0.0.1:0", ListenSource: "config", BoundAddr: ln.Addr().String(), LocalURL: "http://" + ln.Addr().String()}
	remove, err := hubendpoint.Publish(state, record)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remove() }()
	_, _ = fmt.Fprintln(os.Stdout, "READY")
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	defer signal.Stop(sig)
	<-sig
}

func endpointCrashEnv(root string) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.HasPrefix(key, "EVENER_") || key == "EVENER_HOST_TEMP_BASES" || key == liveStackWarmEnv {
			env = append(env, entry)
		}
	}
	env = append(env, "ENDPOINT_CRASH_CHILD=1", "ENDPOINT_CRASH_ROOT="+root)
	return env
}

func TestEndpointCrashLeavesStaleRecordForNextOwner(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	cmd := exec.Command(os.Args[0], "-test.run=^TestEndpointCrashChild$")
	cmd.Env = endpointCrashEnv(root)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	ready := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(pipe).ReadString('\n')
		if err == nil && line != "READY\n" {
			err = errors.New("child readiness marker mismatch")
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("child did not publish: %v, stderr %s", err, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child publication timeout")
	}
	if got := endpointCommand(t, path); got.State != "running" || got.Running == nil || got.Running.PID != cmd.Process.Pid {
		t.Fatalf("live child: %+v", got)
	}
	if _, err := hostlock.AcquireLock(filepath.Join(state, "hub.lock")); err == nil {
		t.Fatal("concurrent starter acquired child's lock")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("killed child returned success")
	}
	if _, err := hubendpoint.Read(state); err != nil {
		t.Fatalf("crash lost stale record: %v", err)
	}
	if got := endpointCommand(t, path); got.State != "stopped" || got.Running != nil {
		t.Fatalf("stale record after process exit: %+v", got)
	}
	release, err := hostlock.AcquireLock(filepath.Join(state, "hub.lock"))
	if err != nil {
		t.Fatal(err)
	}
	replacement := hubendpoint.Record{SchemaVersion: 1, BootID: "next-owner", PID: os.Getpid(), StartedAt: time.Now().UTC(), ConfigPath: path, HubStateRoot: state, RequestedListenAddr: "127.0.0.1:0", ListenSource: "config", BoundAddr: "127.0.0.1:8181", LocalURL: "http://127.0.0.1:8181"}
	remove, err := hubendpoint.Publish(state, replacement)
	if err != nil {
		release()
		t.Fatal(err)
	}
	got, err := hubendpoint.Read(state)
	if err != nil || got.BootID != "next-owner" {
		t.Fatalf("next owner did not replace stale record: %+v, %v", got, err)
	}
	if err := remove(); err != nil {
		t.Error(err)
	}
	release()
}

// Wrong source ordering, absent-versus-empty handling, or lost source metadata
// makes this table fail against the shared resolver.
func TestEndpointConfigPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name              string
		flag, env, config EndpointInput
		want, source      string
	}{
		{"default", EndpointInput{}, EndpointInput{}, EndpointInput{}, "127.0.0.1:9180", "default"},
		{"config", EndpointInput{}, EndpointInput{}, EndpointInput{"0.0.0.0:9222", true}, "0.0.0.0:9222", "config"},
		{"env", EndpointInput{}, EndpointInput{"[::1]:9223", true}, EndpointInput{"0.0.0.0:9222", true}, "[::1]:9223", "env"},
		{"flag", EndpointInput{" :0 ", true}, EndpointInput{"[::1]:9223", true}, EndpointInput{"0.0.0.0:9222", true}, ":0", "flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveEndpointConfig(tc.flag, tc.env, tc.config, "https://Example.COM:443/")
			if err != nil {
				t.Fatal(err)
			}
			if got.ListenAddr.String() != tc.want || got.ListenSource != tc.source || got.PublicURL == nil || got.PublicURL.String() != "https://example.com" {
				t.Fatalf("resolved = %+v, want listener %q from %q and canonical public origin", got, tc.want, tc.source)
			}
		})
	}
}

func TestEndpointConfigExplicitEmpty(t *testing.T) {
	for _, tc := range []struct {
		name              string
		flag, env, config EndpointInput
	}{
		{"flag", EndpointInput{"", true}, EndpointInput{"localhost:1234", true}, EndpointInput{}},
		{"env", EndpointInput{}, EndpointInput{"", true}, EndpointInput{"localhost:1234", true}},
		{"config", EndpointInput{}, EndpointInput{}, EndpointInput{"", true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveEndpointConfig(tc.flag, tc.env, tc.config, "")
			var invalid *hubendpoint.ValidationError
			if !errors.As(err, &invalid) || invalid.Code != "empty" || invalid.Field != "listen_addr" {
				t.Fatalf("error = %v, want empty listen_addr", err)
			}
		})
	}
}

func TestEndpointConfigValidationErrorSources(t *testing.T) {
	bad := "https://user:sentinel-secret@localhost"
	for _, tc := range []struct {
		name              string
		flag, env, config EndpointInput
		publicURL         string
		source, field     string
	}{
		{"flag", EndpointInput{bad, true}, EndpointInput{"localhost:9230", true}, EndpointInput{"localhost:9240", true}, "", "flag", "listen_addr"},
		{"env", EndpointInput{}, EndpointInput{bad, true}, EndpointInput{"localhost:9240", true}, "", "env", "listen_addr"},
		{"config", EndpointInput{}, EndpointInput{}, EndpointInput{bad, true}, "", "config", "listen_addr"},
		{"public URL", EndpointInput{"localhost:9230", true}, EndpointInput{}, EndpointInput{}, bad, "config", "userinfo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveEndpointConfig(tc.flag, tc.env, tc.config, tc.publicURL)
			assertEndpointErrorSource(t, err, tc.source, tc.field)
		})
	}
}

func TestEndpointConfigLoadedPublicURLValidationSource(t *testing.T) {
	_, err := decodeConfig("hub.toml", "public_url = \"https://user:sentinel-secret@localhost\"\n")
	assertEndpointErrorSource(t, err, "config", "userinfo")
}

func assertEndpointErrorSource(t *testing.T, err error, wantSource, wantField string) {
	t.Helper()
	var sourced *EndpointValidationError
	var invalid *hubendpoint.ValidationError
	if !errors.As(err, &sourced) || sourced.Source != wantSource || !errors.As(err, &invalid) || invalid.Field != wantField {
		t.Fatalf("error = %T %v, want typed source %q and validation field %q", err, err, wantSource, wantField)
	}
	if strings.Contains(err.Error(), "sentinel-secret") {
		t.Fatal("validation error leaked supplied credential")
	}
}

func TestEndpointConfigLoadedInputsAndMetadata(t *testing.T) {
	t.Setenv("EVENER_HUB_ADDR", "")
	if err := os.Unsetenv("EVENER_HUB_ADDR"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVENER_HUB_LISTEN_ADDR", "")
	if err := os.Unsetenv("EVENER_HUB_LISTEN_ADDR"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hub.toml")
	_, missing, err := loadResolvedConfig(path, false, EndpointInput{})
	if err != nil || missing.ConfigPath != path || missing.ConfigExists || missing.ListenSource != "default" || missing.ListenAddr.String() != "127.0.0.1:9180" {
		t.Fatalf("missing config: %+v, %v", missing, err)
	}
	if err := os.WriteFile(path, []byte("addr = \"0.0.0.0:9340\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name              string
		args              []string
		env, want, source string
	}{
		{"TOML", nil, "", "0.0.0.0:9340", "config"},
		{"environment", nil, "127.0.0.1:9341", "127.0.0.1:9341", "env"},
		{"long equals", []string{"--addr=127.0.0.1:9342"}, "127.0.0.1:9341", "127.0.0.1:9342", "flag"},
		{"short equals", []string{"-addr=127.0.0.1:9343"}, "127.0.0.1:9341", "127.0.0.1:9343", "flag"},
		{"separated", []string{"--addr", "127.0.0.1:9344"}, "127.0.0.1:9341", "127.0.0.1:9344", "flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv("EVENER_HUB_LISTEN_ADDR", tc.env)
			}
			var stderr bytes.Buffer
			opts, err := parseHubOptions(tc.args, &stderr)
			if err != nil {
				t.Fatal(err)
			}
			cfg, endpoint, err := loadResolvedConfig(path, false, EndpointInput{opts.addr, opts.addrPresent})
			if err != nil || cfg.Addr != tc.want || endpoint.ListenAddr.String() != tc.want || endpoint.ListenSource != tc.source || !endpoint.ConfigExists || endpoint.ConfigPath != path {
				t.Fatalf("cfg=%+v endpoint=%+v err=%v, want %q from %s", cfg, endpoint, err, tc.want, tc.source)
			}
		})
	}
	if err := os.WriteFile(path, []byte("addr = \"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = loadResolvedConfig(path, false, EndpointInput{})
	var invalid *hubendpoint.ValidationError
	if !errors.As(err, &invalid) || invalid.Code != "empty" {
		t.Fatalf("explicit empty TOML: %v", err)
	}
	if err := os.WriteFile(path, []byte("addr = \"localhost:9340\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVENER_HUB_LISTEN_ADDR", "")
	_, _, err = loadResolvedConfig(path, false, EndpointInput{})
	invalid = nil
	if !errors.As(err, &invalid) || invalid.Code != "empty" {
		t.Fatalf("explicit empty env: %v", err)
	}
}

func TestEndpointConfigKeepsRequestedListenerAfterBind(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	var requested, bound string
	deps.afterWeb = func(web *WebServer) {
		bound = web.cfg.HubAddr
		spawner, ok := web.cfg.Spawner.(*HubSpawner)
		if !ok {
			t.Fatalf("spawner = %T", web.cfg.Spawner)
		}
		requested = spawner.Cfg.Addr
	}
	var stderr bytes.Buffer
	if err := runMain([]string{"--addr", cfg.Addr, "--evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatal(err)
	}
	if requested != "127.0.0.1:0" || bound == requested {
		t.Fatalf("configured = %q, bound = %q", requested, bound)
	}
	_, port, err := net.SplitHostPort(bound)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n == 0 {
		t.Fatalf("bound port = %q, %v", port, err)
	}
}

func TestEndpointConfigRetiredSettings(t *testing.T) {
	for _, tc := range []struct{ name, document, envName, replacement string }{
		{"old TOML with new TOML", "public_url = \"https://example.test\"\nmobile_base_url = \"https://user:sentinel-secret@example.test/path\"\n", "mobile_base_url", "public_url"},
		{"old environment with new environment", "addr = \"localhost:9123\"\n", "EVENER_HUB_ADDR", "EVENER_HUB_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EVENER_HUB_ADDR", "")
			if err := os.Unsetenv("EVENER_HUB_ADDR"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("EVENER_HUB_LISTEN_ADDR", "localhost:9300")
			if tc.envName == "EVENER_HUB_ADDR" {
				t.Setenv("EVENER_HUB_ADDR", "https://user:sentinel-secret@example.test/path")
			}
			path := filepath.Join(t.TempDir(), "hub.toml")
			if err := os.WriteFile(path, []byte(tc.document), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, err := loadResolvedConfig(path, true, EndpointInput{"localhost:9400", true})
			var migration *EndpointMigrationError
			if !errors.As(err, &migration) || migration.Retired != tc.envName || migration.Replacement != tc.replacement {
				t.Fatalf("error = %T %v, want typed migration %s -> %s", err, err, tc.envName, tc.replacement)
			}
			if strings.Contains(err.Error(), "sentinel-secret") {
				t.Fatal("migration error leaked supplied credential")
			}
		})
	}
}

func TestEndpointConfigRetiredKeyDoesNotHideTypeError(t *testing.T) {
	_, err := decodeConfig("hub.toml", "mobile_base_url = \"https://example.test\"\naddr = 42\n")
	var migration *EndpointMigrationError
	if err == nil || errors.As(err, &migration) || errors.Unwrap(err) == nil {
		t.Fatalf("decode error = %T %v, want wrapped TOML type failure, not migration", err, err)
	}
}

func TestEndpointConfigValidationBeforeEffects(t *testing.T) {
	t.Setenv("EVENER_HUB_ADDR", "") // cleared below: an empty retired env is still a migration error
	if err := os.Unsetenv("EVENER_HUB_ADDR"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVENER_HUB_LISTEN_ADDR", "localhost:9230")
	path := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(path, []byte("addr = \"localhost:9240\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--addr=https://user:sentinel-secret@localhost"}, {"-addr=https://user:sentinel-secret@localhost"}, {"--addr", "https://user:sentinel-secret@localhost"}} {
		var effects []string
		deps := defaultMainDeps()
		deps.ensureDirs = func() error { effects = append(effects, "dirs"); return nil }
		deps.acquireLock = func(string) (func(), error) { effects = append(effects, "lock"); return func() {}, nil }
		deps.listen = func(context.Context, string, string) (net.Listener, error) {
			effects = append(effects, "bind")
			return nil, errors.New("unexpected bind")
		}
		var stderr bytes.Buffer
		err := runMain(append([]string{"--config", path}, args...), &stderr, deps)
		var invalid *hubendpoint.ValidationError
		if !errors.As(err, &invalid) || invalid.Field != "listen_addr" || len(effects) != 0 {
			t.Fatalf("args %v: error=%v effects=%v", args, err, effects)
		}
		if strings.Contains(err.Error(), "sentinel-secret") || strings.Contains(stderr.String(), "sentinel-secret") {
			t.Fatal("invalid endpoint leaked credential")
		}
	}
	for _, tc := range []struct {
		name, document, envValue, field string
	}{
		{"env listener", "addr = \"localhost:9240\"\n", "https://user:sentinel-secret@localhost", "listen_addr"},
		{"TOML listener", "addr = \"https://user:sentinel-secret@localhost\"\n", "", "listen_addr"},
		{"public origin", "addr = \"localhost:9240\"\npublic_url = \"https://user:sentinel-secret@localhost\"\n", "", "userinfo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EVENER_HUB_LISTEN_ADDR", tc.envValue)
			if tc.envValue == "" {
				if err := os.Unsetenv("EVENER_HUB_LISTEN_ADDR"); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, []byte(tc.document), 0o600); err != nil {
				t.Fatal(err)
			}
			var effects []string
			deps := defaultMainDeps()
			deps.ensureDirs = func() error { effects = append(effects, "dirs"); return nil }
			deps.acquireLock = func(string) (func(), error) { effects = append(effects, "lock"); return func() {}, nil }
			deps.listen = func(context.Context, string, string) (net.Listener, error) {
				effects = append(effects, "bind")
				return nil, errors.New("unexpected bind")
			}
			var stderr bytes.Buffer
			err := runMain([]string{"--config", path}, &stderr, deps)
			var invalid *hubendpoint.ValidationError
			if !errors.As(err, &invalid) || invalid.Field != tc.field || len(effects) != 0 {
				t.Fatalf("error=%v effects=%v", err, effects)
			}
			if strings.Contains(err.Error(), "sentinel-secret") || strings.Contains(stderr.String(), "sentinel-secret") {
				t.Fatal("invalid endpoint leaked credential")
			}
		})
	}
}

func TestEndpointConfigPreservesOperatorKeys(t *testing.T) {
	// A machine-managed host rewrite must not erase operator TOML or host entries.
	path := filepath.Join(t.TempDir(), "hub.toml")
	contents := "addr = \"0.0.0.0:9180\"\npublic_url = \"https://example.test\"\noperator_custom = \"kept\"\n\n[[hosts]]\nname = \"alpha\"\nssh = \"alpha.example\"\naddr = \"127.0.0.1:0\"\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	m := bootHostManager(t, path)
	if _, err := m.Add(context.Background(), appwire.HostAddParams{Entry: appwire.HostEntry{Name: "beta", Address: "beta.example"}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "operator_custom = \"kept\"") || !strings.Contains(string(data), "public_url = \"https://example.test\"") {
		t.Fatalf("operator keys lost on rewrite: %s", data)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Addr != "0.0.0.0:9180" || len(cfg.Hosts) != 2 || cfg.Hosts[0].Name != "alpha" || cfg.Hosts[0].Addr != "127.0.0.1:0" || cfg.Hosts[1].Name != "beta" {
		t.Fatalf("host rewrite changed existing host: %+v", cfg.Hosts)
	}
}

func TestEndpointConfigEmptyAndRetiredStartupEffects(t *testing.T) {
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	for _, tc := range []struct {
		name, document, env string
		args                []string
		migration           bool
	}{
		{name: "empty flag", args: []string{"--addr="}},
		{name: "empty environment", env: "EVENER_HUB_LISTEN_ADDR"},
		{name: "empty TOML", document: "addr = \"\"\n"},
		{name: "retired empty environment", env: "EVENER_HUB_ADDR", migration: true},
		{name: "retired populated environment", env: "EVENER_HUB_ADDR=TASK8_RETIRED_72c9", migration: true},
		{name: "retired TOML beside replacement", document: "addr = \"127.0.0.1:0\"\npublic_url = \"https://example.test\"\nmobile_base_url = \"https://retired.test\"\n", migration: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, state := endpointTestRoot(t)
			config := endpointTestConfig(t, root, state, "127.0.0.1:0")
			if tc.document != "" {
				data, err := os.ReadFile(config)
				if err != nil {
					t.Fatal(err)
				}
				_, rest, _ := strings.Cut(string(data), "\n")
				if err := os.WriteFile(config, []byte(tc.document+rest), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.env != "" {
				key, value, _ := strings.Cut(tc.env, "=")
				t.Setenv(key, value)
			}
			before, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			var effects []string
			deps := defaultMainDeps()
			deps.ensureDirs = func() error { effects = append(effects, "dirs"); return nil }
			deps.acquireLock = func(string) (func(), error) { effects = append(effects, "lock"); return func() {}, nil }
			deps.loadAuthToken = func(string) (string, error) { effects = append(effects, "token"); return "", nil }
			deps.listen = func(context.Context, string, string) (net.Listener, error) {
				effects = append(effects, "listen")
				return nil, errors.New("unexpected listener")
			}
			args := append([]string{"--config", config}, tc.args...)
			var stderr bytes.Buffer
			err = runMain(args, &stderr, deps)
			var invalid *hubendpoint.ValidationError
			var migration *EndpointMigrationError
			if (tc.migration && !errors.As(err, &migration)) || (!tc.migration && (!errors.As(err, &invalid) || invalid.Code != "empty")) || len(effects) != 0 {
				t.Fatalf("error=%v effects=%v", err, effects)
			}
			// Repeat through the shipped entrypoint with real filesystem dependencies.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			cmd := exec.CommandContext(ctx, bin, append([]string{"hub"}, args...)...)
			err = cmd.Run()
			cancel()
			var exited *exec.ExitError
			if !errors.As(err, &exited) || exited.ExitCode() != 1 {
				t.Fatalf("startup exit=%v", err)
			}
			entries, err := os.ReadDir(state)
			if err != nil || len(entries) != 0 {
				t.Fatalf("invalid startup mutated state: %v %v", entries, err)
			}
			after, err := os.ReadFile(config)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("invalid startup rewrote config")
			}
		})
	}
}

// No TUI or autostart client participates: every hub and restart is explicitly
// owned by this test, while discovery and attachment run as the shipped CLI.
func TestEndpointJourneyDefaultConfigRestart(t *testing.T) {
	root, state := endpointTestRoot(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	config := endpointTestConfig(t, root, state, "0.0.0.0:0")
	contents, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	contents = append(contents, []byte("operator_marker = \"TASK8_CONFIG_72c9\"\n")...)
	config = DefaultConfigPath()
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, contents, 0600); err != nil {
		t.Fatal(err)
	}
	provider, err := fakellm.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	providers := fmt.Sprintf("default = \"fake\"\n[providers.fake]\nbase = \"openai-compatible\"\nbase_url = %q\napi_key = \"fixture-only\"\n", provider.BaseURL())
	if err := os.WriteFile(filepath.Join(filepath.Dir(config), "providers.toml"), []byte(providers), 0600); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "projects", "endpoint-journey-0000000000")
	if err := os.MkdirAll(filepath.Join(project, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	id := hubtest.SessionID(t)
	const marker = "TASK8_SESSION_72c9"
	now := time.Unix(1700000000, 0).UTC()
	if err := schema.SaveSessionMeta(project, schema.SessionMeta{ID: id, Name: marker, ProfileID: "fake", Model: fakellm.ModelID, CreatedAt: now, UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: root}}); err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(project, "sessions", id+".meta.json")
	meta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}

	start := func(generation string) *exec.Cmd {
		t.Helper()
		logPath := filepath.Join(root, generation+".log")
		log, err := os.Create(logPath)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "hub", "--evener", bin)
		cmd.Env = os.Environ() // Includes the TestMain warm marker and pinned Go caches.
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			_ = log.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stopProcessGracefully(cmd)
			_ = log.Close()
		})
		_ = awaitHubListening(t, logPath)
		return cmd
	}
	discover := func() hubendpoint.Report {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		rawReport, err := exec.CommandContext(ctx, bin, "hub", "endpoint", "--json").Output()
		if err != nil {
			t.Fatalf("endpoint subprocess: %v", err)
		}
		report, err := hubendpoint.DecodeReport(bytes.NewReader(rawReport))
		if err != nil {
			t.Fatal(err)
		}
		if report.State != "running" || report.Running == nil {
			t.Fatalf("discovery did not find live generation: %+v", report)
		}
		if report.ConfigPath != config || report.HubStateRoot != state || report.ConfiguredListenAddr != "0.0.0.0:0" || report.ListenSource != "config" || report.Running.RequestedListenAddr != "0.0.0.0:0" {
			t.Fatalf("selection changed: %+v", report)
		}
		_, port, err := net.SplitHostPort(report.Running.BoundAddr)
		if err != nil || port == "0" {
			t.Fatalf("actual binding=%q err=%v", report.Running.BoundAddr, err)
		}
		return report
	}
	read := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "hub", "attach", "--stdio")
		input, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		output, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		client := appwire.NewClient(appwire.NewStreamTransport(&endpointJourneyStdio{ReadCloser: output, WriteCloser: input}))
		defer func() { _ = client.Close(); stopProcessGracefully(cmd) }()
		client.Start(ctx)
		if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			t.Fatalf("attach initialize: %v", err)
		}
		result, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: "local:" + id})
		if err != nil {
			t.Fatalf("persisted read through attach: %v", err)
		}
		if result.Thread.SessionID != id || result.Thread.Name != marker {
			t.Fatalf("wrong persisted session: %+v", result.Thread)
		}
		_ = client.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("attach exit: %v", err)
		}
	}
	first := start("first")
	before := discover()
	if before.Running.PID != first.Process.Pid {
		t.Fatal("discovered unowned PID")
	}
	read()
	token, err := os.ReadFile(filepath.Join(state, "auth-token"))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err != nil {
		t.Fatalf("selected shutdown: %v", err)
	}
	// Occupy the retired port, making stale-address reuse impossible.
	_, oldPort, _ := net.SplitHostPort(before.Running.BoundAddr)
	holder, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", oldPort))
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	second := start("second")
	after := discover()
	if after.Running.PID != second.Process.Pid || after.Running.PID == before.Running.PID || after.Running.BootID == before.Running.BootID || after.Running.BoundAddr == before.Running.BoundAddr {
		t.Fatal("restart did not rediscover a fresh process and socket")
	}
	read()
	for path, want := range map[string][]byte{config: contents, metaPath: meta, filepath.Join(state, "auth-token"): token} {
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("restart changed preserved file %s: %v", path, err)
		}
	}
	t.Logf("actual CLI journey: requested=0.0.0.0:0, bound=%s -> %s, authenticated seeded reads=2, config/session/token preserved", before.Running.BoundAddr, after.Running.BoundAddr)
}

type endpointJourneyStdio struct {
	io.ReadCloser
	io.WriteCloser
}

func (s *endpointJourneyStdio) Close() error { return s.WriteCloser.Close() }

func TestEndpointJourneyExplicitOriginIsolation(t *testing.T) {
	root, state := endpointTestRoot(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	config := endpointTestConfig(t, root, state, "127.0.0.1:0")
	const token = "TASK8_LOCAL_TOKEN_72c9"
	if err := os.WriteFile(filepath.Join(state, "auth-token"), []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(http.StatusNoContent) }))
	defer target.Close()
	for _, origin := range []string{target.URL, strings.Replace(target.URL, "http:", "https:", 1)} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		cmd := exec.CommandContext(ctx, bin, "hub", "attach", "--stdio", "--config", config, "--hub-url", origin)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		cancel()
		if err == nil || stdout.Len() != 0 {
			t.Fatalf("explicit origin unexpectedly attached: %s", origin)
		}
		if strings.Contains(stderr.String(), token) {
			t.Fatal("credential disclosed")
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("unselected origin received %d requests", requests.Load())
	}
	// A stopped selection must not start a child or mutate state to satisfy attach.
	for _, name := range []string{"hub.lock", "hub-endpoint.json"} {
		if _, err := os.Stat(filepath.Join(state, name)); !os.IsNotExist(err) {
			t.Fatalf("attach created %s: %v", name, err)
		}
	}
	got, err := os.ReadFile(filepath.Join(state, "auth-token"))
	if err != nil || string(got) != token {
		t.Fatal("attach changed selected token")
	}
}

func TestEndpointJourneyBearerOriginIsolation(t *testing.T) {
	const token = "TASK8_REMOTE_TOKEN_72c9"
	var selected, other, downgrade atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downgrade.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer plain.Close()
	unselected := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer unselected.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+token {
			selected.Add(1)
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, plain.URL, http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	origin, err := hubendpoint.ParseOrigin(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := hubendpoint.HTTPClientWithBearer(server.Client(), token, origin, nil)
	if err != nil {
		t.Fatal(err)
	}
	client.Timeout = 5 * time.Second
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || selected.Load() != 1 {
		t.Fatal("selected origin did not authenticate")
	}
	if resp, err = client.Get(unselected.URL); err == nil {
		_ = resp.Body.Close()
		t.Error("unselected origin was contacted")
	}
	if resp, err = client.Get(server.URL + "/redirect"); err == nil {
		_ = resp.Body.Close()
		t.Error("authenticated TLS downgrade was followed")
	}
	if selected.Load() != 2 || other.Load() != 0 || downgrade.Load() != 0 {
		t.Fatalf("request effects selected=%d other=%d downgrade=%d", selected.Load(), other.Load(), downgrade.Load())
	}
}

// Both subprocesses run the real startup path. Only the registry's network
// access and background model prefetch are disabled; neither owns the endpoint.
func TestEndpointOverlappingStarterChild(t *testing.T) {
	role := os.Getenv("ENDPOINT_OVERLAP_ROLE")
	if role == "" {
		return
	}
	root := os.Getenv("ENDPOINT_OVERLAP_ROOT")
	state := filepath.Join(root, "hub-state")
	deps := defaultMainDeps()
	deps.loadRegistry = hermeticRegistryLoader
	deps.startLivePrefetch = func(context.Context, *hubcore.ProviderRegistry, *hubAuthController, func(func()), func()) {}
	deps.startLaunchPrefetch = func(context.Context, *WebServer, func(func())) {}
	switch role {
	case "loser":
		loadToken := deps.loadAuthToken
		deps.loadAuthToken = func(stateRoot string) (string, error) {
			if err := os.WriteFile(filepath.Join(root, "loser-reached-credentials"), []byte("reached"), 0600); err != nil {
				return "", err
			}
			return loadToken(stateRoot)
		}
	case "winner":
		deps.serve = func(ctx context.Context, srv hubHTTPServer) error {
			serving := make(chan error, 1)
			go func() { serving <- serveHub(ctx, srv) }()
			record, err := hubendpoint.Read(state)
			if err != nil {
				return err
			}
			origin, err := hubendpoint.ParseOrigin(record.LocalURL)
			if err != nil {
				return err
			}
			conn, _, err := hubendpoint.DialLocal(ctx, origin, record)
			if err != nil {
				return err
			}
			_ = conn.Close()
			_, _ = fmt.Fprintln(os.Stdout, "READY")
			return <-serving
		}
	default:
		t.Fatalf("unexpected child role %q", role)
	}
	// Startup output includes an auth URL; never copy it into test output.
	err := runMain([]string{"--config", filepath.Join(root, "hub.toml")}, io.Discard, deps)
	if role == "loser" {
		if err == nil || !strings.Contains(err.Error(), "flock "+filepath.Join(state, "hub.lock")) {
			t.Fatalf("second startup was not rejected by the held lock: %v", err)
		}
		// A nonzero child exit is the expected refusal, not a fake success.
		t.Fatal("second startup refused by the held flock")
	}
	if err != nil {
		t.Fatalf("winner stopped: %v", err)
	}
}

func endpointOverlapEnv(root, role string) []string {
	env := []string{
		"HOME=" + filepath.Join(root, "home"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
		"XDG_STATE_HOME=" + filepath.Join(root, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(root, "cache"),
		"TMPDIR=" + filepath.Join(root, "tmp"),
		"PATH=" + os.Getenv("PATH"),
		"ENDPOINT_OVERLAP_ROLE=" + role,
		"ENDPOINT_OVERLAP_ROOT=" + root,
	}
	// TestMain already warmed the binaries. Keep that evidence and the pinned
	// Go paths rather than rebuilding or downloading modules under fixture HOME.
	for _, key := range []string{"EVENER_HOST_TEMP_BASES", liveStackWarmEnv, "GOCACHE", "GOPATH", "GOMODCACHE", "GOROOT", "GOTOOLCHAIN"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func TestEndpointChildEnvironmentsPreserveWarmCaches(t *testing.T) {
	values := map[string]string{
		liveStackWarmEnv: "already-warmed",
		"GOCACHE":        filepath.Join(t.TempDir(), "build-cache"),
		"GOPATH":         filepath.Join(t.TempDir(), "go"),
		"GOMODCACHE":     filepath.Join(t.TempDir(), "module-cache"),
		"GOROOT":         filepath.Join(t.TempDir(), "toolchain"),
		"GOTOOLCHAIN":    "local",
	}
	for key, value := range values {
		t.Setenv(key, value)
	}
	t.Run("fixture", func(t *testing.T) {
		endpointTestRoot(t)
		for key, want := range values {
			if got := os.Getenv(key); got != want {
				t.Errorf("fixture %s = %q, want %q", key, got, want)
			}
		}
		if got := os.Getenv("EVENER_OFFLINE"); got != "1" {
			t.Errorf("fixture EVENER_OFFLINE = %q: a hub started here would fetch the model catalog", got)
		}
	})
	for name, build := range map[string]func(string) []string{
		"overlap": func(root string) []string { return endpointOverlapEnv(root, "winner") },
		"crash":   endpointCrashEnv,
	} {
		t.Run(name, func(t *testing.T) {
			env := envMap(build(t.TempDir()))
			for key, want := range values {
				if got := env[key]; got != want {
					t.Errorf("child %s = %q, want %q", key, got, want)
				}
			}
		})
	}
}

func TestEndpointOverlappingRealStarters(t *testing.T) {
	root, state := endpointTestRoot(t)
	t.Cleanup(func() {
		if _, err := os.Lstat(filepath.Join(root, "home", "go", "pkg", "mod")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("child created a fixture module cache: %v", err)
		}
	})
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	if err := os.MkdirAll(filepath.Join(root, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	const disposableToken = "disposable-overlap-test-token"
	tokenPath := filepath.Join(state, "auth-token")
	if err := os.WriteFile(tokenPath, []byte(disposableToken+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	winner := exec.Command(os.Args[0], "-test.run=^TestEndpointOverlappingStarterChild$")
	winner.Env = endpointOverlapEnv(root, "winner")
	winner.Stderr = io.Discard // The real startup log contains a disposable auth URL.
	pipe, err := winner.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := winner.Start(); err != nil {
		t.Fatal(err)
	}
	winnerDone := make(chan error, 1)
	go func() { winnerDone <- winner.Wait() }()
	winnerReaped := false
	t.Cleanup(func() {
		if !winnerReaped {
			_ = winner.Process.Kill()
			<-winnerDone
		}
	})
	ready := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(pipe).ReadString('\n')
		if err == nil && line != "READY\n" {
			err = fmt.Errorf("unexpected readiness marker %q", line)
		}
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("winner never served verified health: %v", err)
		}
	case err := <-winnerDone:
		winnerReaped = true
		t.Fatalf("winner exited before serving: %v", err)
	case <-time.After(testwait.Budget(t)):
		t.Fatal("winner readiness timed out")
	}

	initial := endpointCommand(t, path)
	if initial.State != "running" || initial.Running == nil || initial.Running.PID != winner.Process.Pid {
		t.Fatalf("first process does not own the running endpoint: %+v", initial)
	}
	before, err := os.ReadFile(filepath.Join(state, "hub-endpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Lstat(filepath.Join(state, "hub-endpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	beforeToken, err := os.ReadFile(tokenPath)
	if err != nil || string(beforeToken) != disposableToken+"\n" {
		t.Fatalf("winner did not retain the disposable token: %v", err)
	}
	beforeTokenInfo, err := os.Lstat(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	// The loser is launched only after the first child's real listener answered
	// health, and the winner remains alive until the loser has exited. The loser
	// passes no --wait-lock, so it takes the nonblocking lock path and its time
	// to the refusal is its own startup work. The shared hang guard only bounds a
	// hang.
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Budget(t))
	defer cancel()
	loser := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEndpointOverlappingStarterChild$")
	loser.Env = endpointOverlapEnv(root, "loser")
	output, err := loser.CombinedOutput()
	if _, statErr := os.Lstat(filepath.Join(root, "loser-reached-credentials")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("loser reached credential loading: %v", statErr)
	}
	if ctx.Err() != nil {
		t.Fatalf("second real startup did not exit while first owner held the lock: %v", ctx.Err())
	}
	if err == nil || !strings.Contains(string(output), "second startup refused by the held flock") {
		t.Fatalf("second startup did not lose at the lock: exit %v, output %q", err, output)
	}
	current, err := os.ReadFile(filepath.Join(state, "hub-endpoint.json"))
	if err != nil || !bytes.Equal(before, current) {
		t.Fatalf("loser changed winner's published generation: %v", err)
	}
	currentInfo, err := os.Lstat(filepath.Join(state, "hub-endpoint.json"))
	if err != nil || !os.SameFile(beforeInfo, currentInfo) {
		t.Fatalf("loser replaced winner's record inode: %v", err)
	}
	currentToken, err := os.ReadFile(tokenPath)
	if err != nil || !bytes.Equal(beforeToken, currentToken) {
		t.Fatalf("loser changed winner's credential file: %v", err)
	}
	currentTokenInfo, err := os.Lstat(tokenPath)
	if err != nil || !os.SameFile(beforeTokenInfo, currentTokenInfo) {
		t.Fatalf("loser replaced winner's credential inode: %v", err)
	}
	select {
	case err := <-winnerDone:
		winnerReaped = true
		t.Fatalf("winner exited while competing startup ran: %v", err)
	default:
	}
	// Independently check the actual HTTP handler after the competing process
	// exited, not just the discovery command's interpretation of metadata.
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 2 * time.Second}
	response, err := client.Get(initial.Running.LocalURL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var health struct {
		BootID  string `json:"boot_id"`
		HubAddr string `json:"hub_addr"`
	}
	if err := json.NewDecoder(response.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || health.BootID != initial.Running.BootID || health.HubAddr != initial.Running.BoundAddr {
		t.Fatalf("winner no longer serves its original identity: status=%d health=%+v", response.StatusCode, health)
	}
	if err := winner.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-winnerDone:
		winnerReaped = true
		if err != nil {
			t.Fatalf("winner graceful exit: %v", err)
		}
	case <-time.After(testwait.Budget(t)):
		t.Fatal("winner shutdown timed out")
	}
	if _, err := os.Lstat(filepath.Join(state, "hub-endpoint.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("winner did not retire record on shutdown: %v", err)
	}
}

const publicationToken = "disposable-publication-token"

// A wrong public-origin branch must never turn an HTTPS advertisement into a TLS listener.
func TestPublicURLDoesNotChangeListener(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("public_url = \"https://hub.example.test:9443\"\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	report, stop := startPublicationHub(t, path, state, io.Discard)
	defer stop()
	if report.ConfiguredListenAddr != "127.0.0.1:0" || report.Running.RequestedListenAddr != "127.0.0.1:0" || report.Running.PublicURL != "https://hub.example.test:9443" || report.PublicURL != "https://hub.example.test:9443" {
		t.Fatalf("wrong configured/runtime publication: %+v", report)
	}
	var endpointJSON, endpointErrors bytes.Buffer
	if code := Run([]string{"endpoint", "--json", "--config", path}, nil, &endpointJSON, &endpointErrors); code != 0 {
		t.Fatalf("endpoint JSON exited %d", code)
	}
	if bytes.Contains(endpointJSON.Bytes(), []byte(publicationToken)) || bytes.Contains(endpointErrors.Bytes(), []byte(publicationToken)) {
		t.Fatal("token leaked in endpoint JSON or diagnostics")
	}
	host, port, err := net.SplitHostPort(report.Running.BoundAddr)
	if err != nil || host != "127.0.0.1" || port == "0" {
		t.Fatalf("wrong actual listener: %q, %v", report.Running.BoundAddr, err)
	}
	response, err := http.Get(report.Running.LocalURL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("local HTTP status %d", response.StatusCode)
	}
}

// Removing publication from either output or the invitation must break this assertion.
func TestPublicURLSharedByStartupAndPairing(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("public_url = \"https://hub.example.test:9443\"\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(root, "hub.log")
	logs, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var web *WebServer
	report, stop := startPublicationHubWithWeb(t, path, state, logs, &web)
	invite, err := pairingRPC[appwire.DevicePairingInvitation](t, web, appwire.MethodEvenerDevicePairingCreate, appwire.DevicePairingCreateParams{})
	if err != nil || invite.Origin != "https://hub.example.test:9443" {
		stop()
		t.Fatalf("default invitation: %+v, %v", invite, err)
	}
	stop()
	if err := logs.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(publicationToken)) || !bytes.Contains(data, []byte(report.Running.PublicURL)) {
		t.Fatal("background output either disclosed credential or missed advertised origin")
	}
}

func TestInvitationOverrideWinsPublicURL(t *testing.T) {
	p := newDevicePairings(hubcore.WebConfig{PublicURL: "https://hub.example.test:9443"}, pairingUnused)
	invite, err := p.create(appwire.DevicePairingCreateParams{Origin: "http://192.0.2.20:9180"})
	if err != nil || invite.Origin != "http://192.0.2.20:9180" {
		t.Fatalf("explicit invitation: %+v, %v", invite, err)
	}
}

func TestStartupLoginOutput(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	report, stop := startPublicationHub(t, path, state, writer)
	stop()
	writer.Close()
	data, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(publicationToken)) || !bytes.Contains(data, []byte(report.Running.LocalURL)) {
		t.Fatal("child capture leaked token or omitted plain connection URL")
	}
	if isTerminalWriter(writer) || isTerminalWriter(&bytes.Buffer{}) || isTerminalWriter(io.Discard) {
		t.Fatal("noninteractive writer classified as terminal")
	}
	file, err := os.Create(filepath.Join(root, "redirected.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if isTerminalWriter(file) {
		t.Fatal("regular file classified as terminal")
	}
}

func TestLoginURLCommand(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	tokenPath := filepath.Join(state, hubedge.TokenFileName)
	if err := os.WriteFile(tokenPath, []byte(publicationToken+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	beforeConfig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	report, stop := startPublicationHub(t, path, state, io.Discard)
	defer stop()
	// The currently edited origin cannot replace the one this process published.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("public_url = \"https://other.example.test\"\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := Run([]string{"login-url", "--config", path}, nil, &out, &stderr); code != 0 {
		t.Fatalf("CLI exit %d", code)
	}
	if !strings.HasPrefix(out.String(), report.Running.LocalURL+hubedge.SignInCodePath) || strings.Contains(out.String()+stderr.String(), publicationToken) {
		t.Fatal("command did not return actual running instance's URL safely")
	}
	// Follow the deliberate link against the actual HTTP listener with a fresh cookie jar.
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	login, err := url.Parse(strings.TrimSpace(out.String()))
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Post(login.String(), "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusSeeOther || len(jar.Cookies(login)) == 0 {
		t.Fatalf("browser login status %d", response.StatusCode)
	}
	api, err := client.Get(report.Running.LocalURL + "/api/debug/subscriptions")
	if err != nil {
		t.Fatal(err)
	}
	api.Body.Close()
	if api.StatusCode != http.StatusOK {
		t.Fatalf("cookie did not authenticate subsequent API access: status %d", api.StatusCode)
	}
	withoutCookie, err := http.Get(report.Running.LocalURL + "/api/debug/subscriptions")
	if err != nil {
		t.Fatal(err)
	}
	withoutCookie.Body.Close()
	if withoutCookie.StatusCode != http.StatusUnauthorized {
		t.Fatalf("protected API without cookie: status %d", withoutCookie.StatusCode)
	}
	token, err := os.ReadFile(tokenPath)
	if err != nil || string(token) != publicationToken+"\n" {
		t.Fatalf("token changed: %v", err)
	}
	config, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(config, beforeConfig) {
		t.Fatalf("config changed by command: %v", err)
	}
	if report.Running.BoundAddr == "127.0.0.1:0" {
		t.Fatal("command used unbound port")
	}
}

func TestLoginURLCommandStopped(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	var out, stderr bytes.Buffer
	err := runLoginURL([]string{"--config", path}, &out, &stderr, defaultMainDeps())
	if !errors.Is(err, ErrLoginURLUnavailable) || out.Len() != 0 {
		t.Fatalf("stopped: err=%v stdout=%q", err, out.String())
	}
	for _, name := range []string{"hub.lock", "auth-token", "hub-endpoint.json"} {
		if _, err := os.Lstat(filepath.Join(state, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("created %s: %v", name, err)
		}
	}
}

func startPublicationHub(t *testing.T, path, state string, stderr io.Writer) (hubendpoint.Report, func()) {
	return startPublicationHubWithWeb(t, path, state, stderr, nil)
}

func startPublicationHubWithWeb(t *testing.T, path, state string, stderr io.Writer, webOut **WebServer) (hubendpoint.Report, func()) {
	t.Helper()
	deps := defaultMainDeps()
	deps.ensureDirs = func() error { return nil }
	deps.loadRegistry = hermeticRegistryLoader
	deps.loadAuthToken = func(root string) (string, error) {
		if root != state {
			return "", errors.New("wrong state root")
		}
		return publicationToken, nil
	}
	deps.loadCredentials = func(string) (*credentials.Store, error) { return &credentials.Store{}, nil }
	deps.startLivePrefetch = func(context.Context, *hubcore.ProviderRegistry, *hubAuthController, func(func()), func()) {}
	deps.startLaunchPrefetch = func(context.Context, *WebServer, func(func())) {}
	if webOut != nil {
		deps.afterWeb = func(web *WebServer) { *webOut = web }
	}
	return startPublicationHubWithDeps(t, path, stderr, deps)
}

func startPublicationHubWithDeps(t *testing.T, path string, stderr io.Writer, deps mainDeps) (hubendpoint.Report, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) { return ctx, func() {} }
	served := make(chan struct{})
	deps.serve = func(ctx context.Context, srv hubHTTPServer) error { close(served); return serveHub(ctx, srv) }
	done := make(chan error, 1)
	go func() {
		done <- runMain([]string{"--config", path}, stderr, deps)
		close(done)
	}()
	// Cancel before joining, in this one cleanup: cleanups run last
	// registered first, so this must free the goroutine itself — the
	// t.Cleanup(cancel) above would otherwise run after the join. A boot
	// whose serve wait expired is still working through startup, which
	// does not watch ctx, and left running it keeps writing this
	// package's launch, client-version, and bind-address globals with no
	// edge the race detector can see. Closing done after the buffered
	// send means the receive never blocks a body that already read the
	// result, and holds cleanup until the goroutine returns — the
	// binary's deadline backstops a worker that never does.
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	select {
	case <-served:
	case err := <-done:
		t.Fatalf("hub failed startup: %v", err)
	case <-time.After(testwait.Budget(t)):
		t.Fatal("hub startup timed out")
	}
	report := endpointCommand(t, path)
	if report.State != "running" || report.Running == nil {
		t.Fatalf("not a verified live instance: %+v", report)
	}
	return report, func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(testwait.Budget(t)):
			t.Error("hub shutdown timed out")
		}
	}
}

func TestEndpointConfigRelativeStateRoot(t *testing.T) {
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	physical := filepath.Join(root, "physical")
	for _, dir := range []string{"hub-state", "hub-state ", "physical/inner", "physical/hub-state"} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(physical, "inner"), "link"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, configured, want string
	}{
		{"relative", "hub-state", filepath.Join(root, "hub-state")},
		{"missing", "fresh/nested", filepath.Join(root, "fresh", "nested")},
		{"trailing-space", "hub-state ", filepath.Join(root, "hub-state ")},
		{"symlink-dotdot", "link/../hub-state", filepath.Join(physical, "hub-state")},
		{"symlink-dotdot-missing", "link/../fresh/nested", filepath.Join(physical, "fresh", "nested")},
		{"absolute-unchanged", root + "/link/../hub-state", root + "/link/../hub-state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.HubStateRoot = tc.configured
			resolved, _, err := resolveLoadedEndpointConfig(cfg, "absent.toml", EndpointInput{})
			if err != nil || !filepath.IsAbs(resolved.HubStateRoot) || resolved.HubStateRoot != tc.want {
				t.Fatalf("effective hub_state_root=%q err=%v, want %q", resolved.HubStateRoot, err, tc.want)
			}
			if cfg.HubStateRoot != tc.configured {
				t.Fatal("effective resolution changed configured input")
			}
			if roots := runningStateRoots(resolved.HubStateRoot, ""); len(roots) != 1 || roots[0] != resolved.HubStateRoot {
				t.Fatalf("health changed effective root bytes: %q, want %q", roots, resolved.HubStateRoot)
			}
		})
	}
	for _, path := range []string{"fresh", "physical/fresh"} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read-only resolution created %q: %v", path, err)
		}
	}
}
