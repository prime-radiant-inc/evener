//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

func TestServeOwnerAdvertisesCoordinatedTranscriptWrites(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	entry := serveOwnerEntry(listener, "session", "", "", t.TempDir(), "")
	if !entry.CoordinatesTranscriptWrites {
		t.Fatal("serve owner did not advertise transcript coordination")
	}
}

func TestServeOwnerHTTPHoldsListenerLockThroughDrain(t *testing.T) {
	const sessionID = "serve-owner-lifetime"
	stateDir := t.TempDir()
	lifetime, err := daemonprocess.PrepareListenerLifetime(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(schema.SessionsDir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	var lockPath string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), daemonprocess.ListenerDialsSuffix) {
			lockPath = filepath.Join(schema.SessionsDir(stateDir), entry.Name())
		}
	}
	if lockPath == "" {
		t.Fatal("listener lifetime lock file was not prepared")
	}
	ctx, cancel := context.WithCancel(t.Context())
	deps := defaultServeDeps()
	deps.serveHTTP = func(*http.Server, net.Listener) error { return http.ErrServerClosed }
	drainEntered := make(chan struct{})
	releaseDrain := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- serveOwnerHTTP(ctx, cancel, deps, http.NewServeMux(), nil, lifetime, func() error {
			close(drainEntered)
			<-releaseDrain
			return nil
		})
	}()
	cancel()
	<-drainEntered
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("dial lease during drain = %v, want blocked by the shutdown lock", err)
	}
	close(releaseDrain)
	if err := <-done; err != nil {
		t.Fatalf("serveOwnerHTTP: %v", err)
	}
	release, err := daemonprocess.AcquireListenerDial(context.Background(), rendezvous.Entry{
		StateDir:     stateDir,
		SessionID:    sessionID,
		InstanceID:   sessionID,
		WorkspaceRef: "local:" + sessionID,
	})
	if err != nil {
		t.Fatalf("dial lease after shutdown: %v", err)
	}
	release()
}

func TestACPShutdownDrainClosesStoreBeforeListenerLeaseRelease(t *testing.T) {
	const sessionID = "serve-owner-acp-lifetime"
	stateDir, cwd := t.TempDir(), t.TempDir()
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatal(err)
	}
	worker := &acpWorker{ctx: t.Context(), id: sessionID, stateDir: stateDir, profile: "fixture", store: store}
	lifetime, err := daemonprocess.PrepareListenerLifetime(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	deps := defaultServeDeps()
	deps.serveHTTP = func(*http.Server, net.Listener) error { return http.ErrServerClosed }
	done := make(chan error, 1)
	go func() {
		done <- serveOwnerHTTP(ctx, cancel, deps, http.NewServeMux(), nil, lifetime, func() error {
			err := worker.closeAndReleaseStore()
			release, leaseErr := daemonprocess.AcquireListenerDial(context.Background(), rendezvous.Entry{
				StateDir:     stateDir,
				SessionID:    sessionID,
				InstanceID:   sessionID,
				WorkspaceRef: "local:" + sessionID,
			})
			if leaseErr == nil {
				release()
				t.Error("listener lease released before the ACP shutdown drain returned")
			} else if !errors.Is(leaseErr, daemonprocess.ErrListenerShuttingDown) {
				t.Errorf("dial lease during ACP drain = %v, want ErrListenerShuttingDown", leaseErr)
			}
			return err
		})
	}()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serveOwnerHTTP: %v", err)
	}
	held, exists, err := schema.SessionLivelockHeld(stateDir, sessionID)
	if err != nil || !exists || held {
		t.Fatalf("store livelock after shutdown = exists:%t held:%t err:%v, want released", exists, held, err)
	}
	release, err := daemonprocess.AcquireListenerDial(context.Background(), rendezvous.Entry{
		StateDir:     stateDir,
		SessionID:    sessionID,
		InstanceID:   sessionID,
		WorkspaceRef: "local:" + sessionID,
	})
	if err != nil {
		t.Fatalf("dial lease after shutdown: %v", err)
	}
	release()
}
