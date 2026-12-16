//go:build linux || darwin

package daemonprocess

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

func tryListenerLock(t *testing.T, dir, sessionID string, how int) error {
	t.Helper()
	path := listenerDialLockPath(dir, sessionID)
	if path == "" {
		t.Fatal("listener lock path is empty")
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	return syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
}

func listenerDialEntry(dir, sessionID, endpoint string) rendezvous.Entry {
	return rendezvous.Entry{
		Protocol:     appwire.ProtocolVersion,
		Endpoint:     endpoint,
		SourceID:     "local",
		ThreadID:     sessionID,
		SessionID:    sessionID,
		InstanceID:   sessionID,
		WorkspaceRef: "local:" + sessionID,
		StateDir:     dir,
	}
}

func TestListenerDialLifetimeCoordinatesShutdownWithReconnect(t *testing.T) {
	const sessionID = "listener-thread"
	dir := t.TempDir()
	if err := PrepareListenerDialLock(dir, sessionID); err != nil {
		t.Fatalf("prepare listener lock: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	entry := listenerDialEntry(dir, sessionID, "ws://"+addr+"/rpc")

	releaseDial, err := AcquireListenerDial(context.Background(), entry)
	if err != nil {
		t.Fatalf("acquire dial lease: %v", err)
	}
	if err := tryListenerLock(t, dir, sessionID, syscall.LOCK_EX); !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("shutdown exclusive lock = %v while a dial lease is held, want blocked", err)
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial while lease held: %v", err)
	}
	<-accepted
	_ = conn.Close()
	releaseDial()

	// Once the admitted dial finishes, shutdown takes the exclusive lock,
	// closes the listener, and releases it only after the listener is gone.
	releaseShutdown := BeginListenerShutdown(dir, sessionID)
	if err := tryListenerLock(t, dir, sessionID, syscall.LOCK_SH); !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("shared dial lock = %v while listener shutdown is exclusive, want blocked", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := net.Dial("tcp", addr); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("dial after listener close = %v, want connection refused", err)
	}
	releaseShutdown()

	// A later listener on the same address reconnects normally once the
	// shutdown lock is released.
	replacement, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("reopen listener: %v", err)
	}
	defer func() { _ = replacement.Close() }()
	releaseReconnect, err := AcquireListenerDial(context.Background(), entry)
	if err != nil {
		t.Fatalf("acquire reconnect lease: %v", err)
	}
	reconnectAccepted := make(chan net.Conn, 1)
	go func() {
		conn, err := replacement.Accept()
		if err == nil {
			reconnectAccepted <- conn
		}
	}()
	reconnected, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("reconnect dial: %v", err)
	}
	<-reconnectAccepted
	_ = reconnected.Close()
	releaseReconnect()
}

func TestListenerDialRefusesDuringShutdownAndRecovers(t *testing.T) {
	const sessionID = "listener-shutdown-thread"
	dir := t.TempDir()
	if err := PrepareListenerDialLock(dir, sessionID); err != nil {
		t.Fatal(err)
	}
	entry := listenerDialEntry(dir, sessionID, "ws://127.0.0.1:1/rpc")
	releaseShutdown := BeginListenerShutdown(dir, sessionID)
	if _, err := AcquireListenerDial(context.Background(), entry); !errors.Is(err, ErrListenerShuttingDown) {
		t.Fatalf("dial during shutdown = %v, want ErrListenerShuttingDown", err)
	}
	releaseShutdown()
	release, err := AcquireListenerDial(context.Background(), entry)
	if err != nil {
		t.Fatalf("dial after shutdown: %v", err)
	}
	release()
}
