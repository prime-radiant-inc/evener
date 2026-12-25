package hubendpoint

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func serveHealth(t *testing.T, ln net.Listener, health VerifiedHealth) {
	t.Helper()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(health)
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close(); <-done })
}

// The hub's own socket is authoritative about which instance is running, so
// its answer is never second-guessed at the TCP listener.
func TestSocketAnsweringAsAnotherInstanceIsFinal(t *testing.T) {
	record := testRecord(t.TempDir())
	var tcpRequests atomic.Int32
	tcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tcpRequests.Add(1)
		_ = json.NewEncoder(w).Encode(VerifiedHealth{BootID: record.BootID, HubAddr: record.BoundAddr, StartedAt: record.StartedAt})
	}))
	defer tcp.Close()
	record.BoundAddr = tcp.Listener.Addr().String()
	record.LocalURL = tcp.URL
	socket, err := ListenSocket(t.Context(), record.HubStateRoot)
	if err != nil {
		t.Fatal(err)
	}
	serveHealth(t, socket, VerifiedHealth{BootID: "successor", HubAddr: record.BoundAddr, StartedAt: record.StartedAt})
	origin, err := ParseOrigin(record.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := HTTPClientWithBearer(nil, "socket-sentinel", origin, &record)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(origin.String() + "/rpc")
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrIdentityMismatch) {
		t.Errorf("request error = %v, want an identity mismatch", err)
	}
	if got := tcpRequests.Load(); got != 0 {
		t.Errorf("TCP listener received %d requests, want none", got)
	}
}

// A hub retires its record before its port is free, so an answer that arrives
// once the record is gone may be another process's.
func TestTCPAnswerAfterTheRecordIsRetiredIsRefused(t *testing.T) {
	record := testRecord(t.TempDir())
	retire := func() error { return nil }
	var authorized atomic.Int32
	tcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			authorized.Add(1)
		}
		if err := retire(); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(VerifiedHealth{BootID: record.BootID, HubAddr: record.BoundAddr, StartedAt: record.StartedAt})
	}))
	defer tcp.Close()
	record.BoundAddr = tcp.Listener.Addr().String()
	record.LocalURL = tcp.URL
	record.LoopbackURL = tcp.URL
	var err error
	if retire, err = Publish(record.HubStateRoot, record); err != nil {
		t.Fatal(err)
	}
	origin, err := ParseOrigin(record.LocalURL)
	if err != nil {
		t.Fatal(err)
	}
	client, err := HTTPClientWithBearer(nil, "retired-sentinel", origin, &record)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(origin.String() + "/rpc")
	if err == nil {
		_ = resp.Body.Close()
		t.Error("a request reached the port of a retired record")
	}
	if got := authorized.Load(); got != 0 {
		t.Errorf("the port received %d credentials, want none", got)
	}
}

// An in-place restart execs without closing its listeners.
func TestListenSocketReplacesAnUnclosedPredecessorOutsideTheStateRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), strings.Repeat("s", 120))
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	predecessor, err := ListenSocket(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = predecessor.Close() })
	successor, err := ListenSocket(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = successor.Close() })
	if _, err := os.Lstat(filepath.Dir(predecessor.Addr().String())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("predecessor's socket directory remains: %v", err)
	}
	conn, err := dialSocket(t.Context(), root)
	if err != nil {
		t.Fatalf("dial successor: %v", err)
	}
	_ = conn.Close()
}
