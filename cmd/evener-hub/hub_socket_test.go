package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/hubendpoint"
	"primeradiant.com/evener/internal/testwait"
)

const hubSocketTestToken = "hub-socket-test-token"

// countingListener counts the connections its listener admits.
type countingListener struct {
	net.Listener
	accepted *atomic.Int32
}

func (l countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

func hubSocketTestDeps(ctx context.Context) mainDeps {
	deps := defaultMainDeps()
	deps.ensureDirs = func() error { return nil }
	deps.loadRegistry = hermeticRegistryLoader
	deps.loadCredentials = func(string) (*credentials.Store, error) { return &credentials.Store{}, nil }
	deps.startLivePrefetch = func(context.Context, *hubcore.ProviderRegistry, *hubAuthController, func(func()), func()) {}
	deps.startLaunchPrefetch = func(context.Context, *WebServer, func(func())) {}
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) { return ctx, func() {} }
	return deps
}

// runSocketTestHub runs the real hub on the config at path until the returned
// stop, and counts the connections its TCP listener admits.
func runSocketTestHub(t *testing.T, path, state string) (tcp *atomic.Int32, stop func()) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(state, hubedge.TokenFileName), []byte(hubSocketTestToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	tcp = &atomic.Int32{}
	served := make(chan struct{})
	deps := hubSocketTestDeps(ctx)
	listen := deps.listen
	deps.listen = func(ctx context.Context, network, addr string) (net.Listener, error) {
		listener, err := listen(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return countingListener{Listener: listener, accepted: tcp}, nil
	}
	deps.serve = func(ctx context.Context, srv hubHTTPServer) error { close(served); return serveHub(ctx, srv) }
	done := make(chan error, 1)
	go func() { done <- runMain([]string{"--config", path}, io.Discard, deps) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; err != nil {
			t.Errorf("runMain: %v", err)
		}
	}
	t.Cleanup(stop)
	select {
	case <-served:
	case <-time.After(testwait.Budget(t)):
		t.Fatal("hub did not reach serving")
	}
	return tcp, stop
}

// useHubLocally runs the endpoint, login-url and attach commands against the
// hub selected by the config at path and requires each to reach it.
func useHubLocally(t *testing.T, path string) {
	t.Helper()
	if report := endpointCommand(t, path); report.State != "running" || report.Running == nil || report.Running.BootID != hubBootID {
		t.Fatalf("endpoint report: %+v", report)
	}
	var link, stderr bytes.Buffer
	if err := runLoginURL([]string{"--config", path}, &link, &stderr, defaultMainDeps()); err != nil {
		t.Fatalf("login-url: %v", err)
	}
	if !strings.Contains(link.String(), hubedge.SignInCodePath) {
		t.Fatal("login-url printed no sign-in link")
	}
	attachToHubLocally(t, path, defaultMainDeps())
}

func attachToHubLocally(t *testing.T, path string, deps mainDeps) {
	t.Helper()
	stdin, input := io.Pipe()
	output, stdout := io.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	deps.stdin, deps.stdout = stdin, stdout
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) {
		return context.WithCancel(ctx)
	}
	done := make(chan error, 1)
	go func() {
		err := runAttach([]string{"--stdio", "--config", path}, io.Discard, deps)
		_ = stdin.Close()
		_ = stdout.Close()
		done <- err
	}()
	client := appwire.NewClient(appwire.NewStreamTransport(struct {
		io.Reader
		io.WriteCloser
	}{output, input}))
	client.Start(ctx)
	defer client.Close()
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("initialize through attach: %v", err)
	}
	// Hang up only attach's input. The hub may still send, and attach fails
	// when nobody reads its output any more.
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("attach: %v", err)
	}
}

func TestLocalCommandsReachTheHubOverItsSocket(t *testing.T) {
	for name, stateRoot := range map[string]func(t *testing.T, root string) string{
		"short state root": func(t *testing.T, _ string) string {
			dir, err := os.MkdirTemp("/tmp", "evr-test-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			return dir
		},
		"state root too deep for a socket address": func(_ *testing.T, root string) string {
			return filepath.Join(root, strings.Repeat("s", 120))
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, _ := endpointTestRoot(t)
			state := stateRoot(t, root)
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			path := endpointTestConfig(t, root, state, "127.0.0.1:0")
			tcp, stop := runSocketTestHub(t, path, state)
			useHubLocally(t, path)
			if got := tcp.Load(); got != 0 {
				t.Fatalf("local commands opened %d TCP connections, want none", got)
			}
			socket := filepath.Join(state, "hub.sock")
			target, err := filepath.EvalSymlinks(socket)
			if err != nil {
				t.Fatal(err)
			}
			stop()
			for _, p := range []string{socket, target} {
				if _, err := os.Lstat(p); !os.IsNotExist(err) {
					t.Fatalf("%s survived the hub: %v", p, err)
				}
			}
		})
	}
}

// A hub that cannot place its socket, or whose socket this process cannot
// reach, is still reached at its TCP listener.
func TestLocalCommandsReachAHubWithoutASocketOverTCP(t *testing.T) {
	t.Run("nothing can be created at the socket path", func(t *testing.T) {
		root, state := endpointTestRoot(t)
		if err := os.MkdirAll(filepath.Join(state, "hub.sock", "occupied"), 0o700); err != nil {
			t.Fatal(err)
		}
		path := endpointTestConfig(t, root, state, "127.0.0.1:0")
		tcp, _ := runSocketTestHub(t, path, state)
		useHubLocally(t, path)
		if tcp.Load() == 0 {
			t.Fatal("local commands opened no TCP connection to a hub without a socket")
		}
	})
	t.Run("the socket answers nobody", func(t *testing.T) {
		root, state := endpointTestRoot(t)
		path := endpointTestConfig(t, root, state, "127.0.0.1:0")
		tcp, _ := runSocketTestHub(t, path, state)
		socket := filepath.Join(state, "hub.sock")
		if err := os.Remove(socket); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(root, "gone.sock"), socket); err != nil {
			t.Fatal(err)
		}
		useHubLocally(t, path)
		if tcp.Load() == 0 {
			t.Fatal("local commands opened no TCP connection past an unreachable socket")
		}
	})
}

// A command that found the hub on its socket sends its credential nowhere else,
// even when another process answers health identically on the hub's old port.
func TestCredentialStaysOnTheSocketDiscoveryUsed(t *testing.T) {
	root, state := endpointTestRoot(t)
	path := endpointTestConfig(t, root, state, "127.0.0.1:0")
	_, stop := runSocketTestHub(t, path, state)
	discovered, err := resolveHubEndpoint(t.Context(), endpointOptions{configPath: path, configExplicit: true}, defaultMainDeps())
	if err != nil || discovered.Running == nil {
		t.Fatalf("discovery: %+v, %v", discovered, err)
	}
	record := *discovered.Running
	stop()

	listener, err := net.Listen("tcp", record.BoundAddr)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(hubendpoint.VerifiedHealth{BootID: record.BootID, HubAddr: record.BoundAddr, StartedAt: record.StartedAt})
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer func() { _ = server.Close(); <-done }()

	if _, err := createSignInLink(t.Context(), record, hubSocketTestToken); err == nil {
		t.Error("a hub that is gone made a sign-in link")
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("the old port received %d requests, want none", got)
	}
}

// A crashed hub leaves its record and its socket behind. The next hub to take
// the lock withdraws the record before the rest of startup, so a reader sees a
// hub that is starting; a command that needs the hub waits for it.
func TestHubWithdrawsAStaleEndpointAsSoonAsItOwnsTheLock(t *testing.T) {
	for name, useHub := range map[string]func(t *testing.T, path string, deps mainDeps){
		"attach": attachToHubLocally,
		"login-url": func(t *testing.T, path string, deps mainDeps) {
			if err := runLoginURL([]string{"--config", path}, io.Discard, io.Discard, deps); err != nil {
				t.Fatalf("login-url: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, state := endpointTestRoot(t)
			path := endpointTestConfig(t, root, state, "127.0.0.1:0")
			_, stop := runSocketTestHub(t, path, state)
			record := filepath.Join(state, "hub-endpoint.json")
			stale, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			stop()
			if err := os.WriteFile(record, stale, 0o600); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			deps := hubSocketTestDeps(ctx)
			starting, proceed := make(chan struct{}), make(chan struct{})
			finishStarting := sync.OnceFunc(func() { close(proceed) })
			loadToken := deps.loadAuthToken
			deps.loadAuthToken = func(stateRoot string) (string, error) {
				close(starting)
				<-proceed
				return loadToken(stateRoot)
			}
			done := make(chan error, 1)
			go func() { done <- runMain([]string{"--config", path}, io.Discard, deps) }()
			t.Cleanup(func() {
				cancel()
				finishStarting()
				if err := <-done; err != nil {
					t.Errorf("runMain: %v", err)
				}
			})
			select {
			case <-starting:
			case <-time.After(testwait.Budget(t)):
				t.Fatal("hub did not start")
			}
			if report := endpointCommand(t, path); report.State != "starting" {
				t.Fatalf("endpoint while the next hub starts: %+v", report)
			}

			// Every endpoint read loads the config, so a second load means the
			// command saw the starting hub and is waiting for it.
			reader := defaultMainDeps()
			loadConfig := reader.loadConfig
			var reads atomic.Int32
			reader.loadConfig = func(path string, explicit bool) (Config, error) {
				if reads.Add(1) == 2 {
					finishStarting()
				}
				return loadConfig(path, explicit)
			}
			useHub(t, path, reader)
		})
	}
}
