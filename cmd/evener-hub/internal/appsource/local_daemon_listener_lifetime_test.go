//go:build linux || darwin

package appsource

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

func listenerLifetimeEntry(stateDir, sessionID, endpoint string) rendezvous.Entry {
	return rendezvous.Entry{
		Protocol:     appwire.ProtocolVersion,
		Endpoint:     endpoint,
		SourceID:     "local",
		ThreadID:     sessionID,
		SessionID:    sessionID,
		InstanceID:   sessionID,
		WorkspaceRef: "local:" + sessionID,
		StateDir:     stateDir,
	}
}

func TestLocalDaemonDialHoldsListenerLifetimeLease(t *testing.T) {
	const sessionID = "listener-dial-thread"
	stateDir := t.TempDir()
	if err := daemonprocess.PrepareListenerDialLock(stateDir, sessionID); err != nil {
		t.Fatal(err)
	}
	entry := listenerLifetimeEntry(stateDir, sessionID, "ws://daemon")
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry, Status: appwire.ThreadStatusIdle}}
	}, nil)
	var exclusiveErr error
	source.dial = func(context.Context, string, *http.Client, http.Header) (appwire.Transport, error) {
		path := filepath.Join(schema.SessionsDir(stateDir), sessionID+".listener.lock")
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			exclusiveErr = err
		} else {
			exclusiveErr = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			_ = f.Close()
		}
		return respondingTransport(func(method string) (any, error) {
			switch method {
			case appwire.MethodInitialize:
				return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion}, nil
			case appwire.MethodThreadRead:
				return appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID:     sessionID,
					Source: "local",
					Evener: appwire.EvenerThread{Ref: "local:" + sessionID},
				}}, nil
			default:
				return nil, errors.New("unexpected method")
			}
		}), nil
	}
	if _, err := source.ReadThread(t.Context(), appwire.ThreadReadParams{Ref: "local:" + sessionID}); err != nil {
		t.Fatalf("ReadThread: %v", err)
	}
	if !errors.Is(exclusiveErr, syscall.EWOULDBLOCK) && !errors.Is(exclusiveErr, syscall.EAGAIN) {
		t.Fatalf("exclusive listener lock during dial = %v, want blocked by the dial lease", exclusiveErr)
	}
}

func TestLocalDaemonDialDuringListenerShutdownIsRetryableUnavailable(t *testing.T) {
	const sessionID = "listener-shutdown-thread"
	stateDir := t.TempDir()
	if err := daemonprocess.PrepareListenerDialLock(stateDir, sessionID); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	entry := listenerLifetimeEntry(stateDir, sessionID, "ws://"+addr+"/rpc")
	source := NewLocalDaemonSourceWithEntries("local", func() []LocalDaemonEntry {
		return []LocalDaemonEntry{{Entry: entry, Status: appwire.ThreadStatusIdle}}
	}, nil)
	var dials atomic.Int32
	source.dial = func(context.Context, string, *http.Client, http.Header) (appwire.Transport, error) {
		dials.Add(1)
		return nil, errors.New("dial must not run while listener shutdown is held")
	}

	releaseShutdown := daemonprocess.BeginListenerShutdown(stateDir, sessionID)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	replacement, err := net.Listen("tcp", addr)
	if err != nil {
		releaseShutdown()
		t.Fatalf("bind replacement listener: %v", err)
	}
	defer func() { _ = replacement.Close() }()

	_, err = source.ReadThread(t.Context(), appwire.ThreadReadParams{Ref: "local:" + sessionID})
	releaseShutdown()
	if err == nil {
		t.Fatal("ReadThread during closed listener succeeded")
	}
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("ReadThread error = %T (%v), want WireError", err, err)
	}
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok || wire.Code != appwire.CodeUnavailable || data.EvenerErrorInfo != appwire.ErrorSessionUnavailable || data.RetryDisposition != appwire.RetryDispositionAutomatic {
		t.Fatalf("ReadThread refusal = %+v data=%#v, want retryable session unavailable", wire, wire.Data)
	}
	if dials.Load() != 0 {
		t.Fatalf("dialed stale endpoint %d time(s) while shutdown held", dials.Load())
	}
}
