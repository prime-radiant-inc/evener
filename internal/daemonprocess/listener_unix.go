//go:build linux || darwin

package daemonprocess

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/rendezvous"
)

// ListenerDialsSuffix names the advisory-lock file that coordinates a local
// daemon's listener shutdown with dials admitted by the hub. It sits beside the
// session meta so a session deletion's flat sweep removes it with the rest of
// the session's files.
const ListenerDialsSuffix = ".listener.lock"

// ListenerLifetime is one daemon listener's coordination handle. The daemon
// creates the lock file before publishing its rendezvous entry and closes the
// listener only while holding the exclusive shutdown lock.
type ListenerLifetime struct {
	stateDir  string
	sessionID string
}

// PrepareListenerLifetime creates the listener coordination file and returns
// the handle its shutdown path takes.
func PrepareListenerLifetime(stateDir, sessionID string) (*ListenerLifetime, error) {
	if err := PrepareListenerDialLock(stateDir, sessionID); err != nil {
		return nil, err
	}
	return &ListenerLifetime{stateDir: stateDir, sessionID: sessionID}, nil
}

// BeginShutdown takes the exclusive listener lock: new dials wait, and the call
// blocks until every admitted dial has established its connection and released
// its shared lease. The returned release must run after the listener closes and
// the session's ownership proof is released, so a waiting dial wakes to a
// closed listener and a retryable session-unavailable answer.
func (l *ListenerLifetime) BeginShutdown() func() {
	if l == nil {
		return func() {}
	}
	return BeginListenerShutdown(l.stateDir, l.sessionID)
}

func listenerDialLockPath(stateDir, sessionID string) string {
	if strings.TrimSpace(stateDir) == "" || schema.ValidateSessionID(sessionID) != nil {
		return ""
	}
	return filepath.Join(schema.SessionsDir(stateDir), sessionID+ListenerDialsSuffix)
}

// PrepareListenerDialLock creates the coordination file before a daemon
// publishes its rendezvous entry. A caller that cannot derive a session-scoped
// state path gets a no-op lock.
func PrepareListenerDialLock(stateDir, sessionID string) error {
	path := listenerDialLockPath(stateDir, sessionID)
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// listenerEntrySessionID resolves the root session whose listener serves an
// entry: the workspace ref survives Clear, and a read-only child alias shares
// its root's listener.
func listenerEntrySessionID(entry rendezvous.Entry) string {
	if ref, err := appwire.ParseRef(strings.TrimSpace(entry.WorkspaceRef)); err == nil && ref.ThreadID != "" {
		return ref.ThreadID
	}
	return envvars.FirstNonEmpty(entry.InstanceID, entry.SessionID, entry.ThreadID)
}

// AcquireListenerDial takes the shared lifetime lease for one dial. The lease
// spans process identity verification and connection establishment. A missing
// coordination file belongs to a daemon from before this guarantee or to a
// synthetic entry, so it dials without one.
func AcquireListenerDial(ctx context.Context, entry rendezvous.Entry) (func(), error) {
	path := listenerDialLockPath(entry.StateDir, listenerEntrySessionID(entry))
	if path == "" {
		return func() {}, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := flockShared(ctx, f); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			_ = f.Close()
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// flockShared takes a shared flock, honoring ctx while waiting. On context
// cancellation the returned cleanup goroutine owns f until the pending flock
// returns, then unlocks and closes it.
func flockShared(ctx context.Context, f *os.File) error {
	if ctx == nil || ctx.Done() == nil {
		return syscall.Flock(int(f.Fd()), syscall.LOCK_SH)
	}
	done := make(chan error, 1)
	go func() { done <- syscall.Flock(int(f.Fd()), syscall.LOCK_SH) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		go func() {
			if err := <-done; err == nil {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			}
			_ = f.Close()
		}()
		return ctx.Err()
	}
}

// BeginListenerShutdown takes the exclusive listener lock and returns its
// release. While held, new dials block and in-flight dials already hold the
// shared lease the exclusive flock waits for.
func BeginListenerShutdown(stateDir, sessionID string) func() {
	path := listenerDialLockPath(stateDir, sessionID)
	if path == "" {
		return func() {}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return func() {}
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}
