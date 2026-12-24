package main

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

func listenForTest(ctx context.Context, network, address string) (net.Listener, error) {
	var lc net.ListenConfig
	return lc.Listen(ctx, network, address)
}

// shortRunDir is a run directory whose path fits a socket address on every
// supported platform; t.TempDir can be too deep on macOS.
func shortRunDir(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "evr-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return filepath.Join(root, "run")
}

// deepRunDir is the run directory of a home directory too deep for any socket
// path inside it to fit a socket address.
func deepRunDir(t *testing.T) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), strings.Repeat("h", 120))
	return filepath.Join(home, ".local", "state", "evener", "run")
}

func socketPath(t *testing.T, listener net.Listener) string {
	t.Helper()
	if listener.Addr().Network() != "unix" {
		t.Fatalf("listener network = %q, want a Unix socket", listener.Addr().Network())
	}
	return listener.Addr().String()
}

func TestServeUnixListenerSitsInTheOwnerOnlyRunDirectory(t *testing.T) {
	runDir := shortRunDir(t)
	listener, err := listenServe(t.Context(), listenForTest, rendezvous.UnixListenAddr, runDir)
	if err != nil {
		t.Fatal(err)
	}
	path := socketPath(t, listener)
	if filepath.Dir(path) != runDir {
		t.Fatalf("socket %s is outside the run directory %s", path, runDir)
	}
	info, err := os.Stat(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("run directory mode = %o, want 0700", perm)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("socket survived its listener: %v", err)
	}
}

func TestServeUnixListenerFitsASocketAddressUnderADeepHome(t *testing.T) {
	runDir := deepRunDir(t)
	listener, err := listenServe(t.Context(), listenForTest, rendezvous.UnixListenAddr, runDir)
	if err != nil {
		t.Fatalf("listen under a deep run directory: %v", err)
	}
	path := socketPath(t, listener)
	if len(path) > maxUnixSocketPath {
		t.Fatalf("socket path is %d bytes, beyond the %d a socket address holds", len(path), maxUnixSocketPath)
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("socket directory mode = %o, want 0700", perm)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("socket is not reachable: %v", err)
	}
	_ = conn.Close()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("private socket directory survived its listener: %v", err)
	}
}

func TestServeUnixListenerReplacesASocketACrashLeftBehind(t *testing.T) {
	runDir := shortRunDir(t)
	first, err := listenServe(t.Context(), listenForTest, rendezvous.UnixListenAddr, runDir)
	if err != nil {
		t.Fatal(err)
	}
	path := socketPath(t, first)
	// A killed daemon never unlinks its socket.
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("no socket left behind: %v", err)
	}
	second, err := listenServe(t.Context(), listenForTest, rendezvous.UnixListenAddr, runDir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close() //nolint:errcheck // test cleanup
	if got := socketPath(t, second); got != path {
		t.Fatalf("socket moved from %s to %s, leaving the dead one behind", path, got)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("replacement socket is not reachable: %v", err)
	}
	_ = conn.Close()
}

func TestServeUnixListenerMovesWhenTheRunDirectoryCannotHoldASocket(t *testing.T) {
	runDir := shortRunDir(t)
	// A populated directory at the socket's name refuses the bind on every
	// filesystem, as one without Unix socket support does.
	if err := os.MkdirAll(filepath.Join(runDir, serveSocketName(), "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := listenServe(t.Context(), listenForTest, rendezvous.UnixListenAddr, runDir)
	if err != nil {
		t.Fatalf("listen beside an unusable run directory: %v", err)
	}
	defer listener.Close() //nolint:errcheck // test cleanup
	path := socketPath(t, listener)
	if filepath.Dir(path) == runDir {
		t.Fatalf("socket %s is in the unusable run directory", path)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("socket is not reachable: %v", err)
	}
	_ = conn.Close()
}

func TestServeTCPListenerKeepsItsAddress(t *testing.T) {
	listener, err := listenServe(t.Context(), listenForTest, "127.0.0.1:0", shortRunDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close() //nolint:errcheck // test cleanup
	if listener.Addr().Network() != "tcp" {
		t.Fatalf("listener network = %q, want tcp", listener.Addr().Network())
	}
}

func TestRunServeOnAUnixSocketPublishesAReachableEndpoint(t *testing.T) {
	for name, runDir := range map[string]func(*testing.T) string{"short home": shortRunDir, "deep home": deepRunDir} {
		t.Run(name, func(t *testing.T) {
			runDir := runDir(t)
			args := []string{"--model", "openai/test", "--addr", rendezvous.UnixListenAddr, "--dir", t.TempDir(), "--state-dir", t.TempDir(), "--run-dir", runDir}
			deps := defaultServeDeps()
			deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
				client := llm.NewClient()
				client.Register(serveLoggingAdapter{})
				return client, func() error { return nil }, nil
			}
			done := make(chan error, 1)
			go func() { done <- runServeWithDeps(args, deps) }()
			entry := waitForServeTestRendezvous(t, runDir)
			path, ok := rendezvous.UnixEndpointPath(entry.Endpoint)
			if !ok {
				t.Fatalf("endpoint %q does not name a Unix socket", entry.Endpoint)
			}
			if err := shutdownServeTestDaemon(t.Context(), entry); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("serve failed to shut down")
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("socket survived the daemon: %v", err)
			}
		})
	}
}
