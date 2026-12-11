//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
)

// TestACPDelegateRetirePeer answers ACP initialize and session/new, then exits
// when the controller closes its transport. It is a real process, so a retired
// session's liveness is decided by the same signals production reads.
func TestACPDelegateRetirePeer(t *testing.T) {
	if os.Args[len(os.Args)-1] != "retire-peer" {
		return
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var request struct {
			ID     json.RawMessage
			Method string
		}
		if err := in.Decode(&request); err != nil {
			os.Exit(0)
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}
		case "session/new":
			result = acp.NewSessionResponse{SessionId: "vendor"}
		case "session/shutdown":
			return
		default:
			os.Exit(3)
		}
		if err := out.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}); err != nil {
			os.Exit(2)
		}
	}
}

// openRetiredPeerSession opens a real fixture session and closes it, so the
// returned handle names a harness that has exited.
func openRetiredPeerSession(t *testing.T, cwd string) *acpclient.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.Command(os.Args[0], "-test.run=^TestACPDelegateRetirePeer$", "--", "retire-peer")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	session, err := acpclient.Open(ctx, cmd, cwd, "", nil, nil)
	if err != nil {
		t.Fatalf("open the fixture ACP session: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("close the fixture ACP session: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !exited(session.TransportDone()) || !exited(session.Done()) {
		if time.Now().After(deadline) {
			t.Fatalf("the fixture ACP session did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return session
}

// TestACPDelegateRetireRetriesAFailedSessionClose pins the retry contract a
// stop depends on: a close that cannot confirm the harness exited keeps the
// resident handle and the vendor-group claim, so the next stop retries the
// close instead of answering a close that never happened.
func TestACPDelegateRetireRetriesAFailedSessionClose(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	const (
		childID   = "dlg_retire_retry"
		sessionID = "child-retire-retry"
	)
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", workingDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	live := &acpDelegateChild{sessionID: sessionID, store: store}
	driver := newACPDelegateDriver(stateDir, workingDir)
	driver.mu.Lock()
	driver.children[childID] = live
	driver.mu.Unlock()
	if err := acpbridge.SaveVendorGroup(stateDir, sessionID, 1<<30, time.Now()); err != nil {
		t.Fatalf("SaveVendorGroup: %v", err)
	}
	sessionDir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		t.Fatalf("schema.SessionDir: %v", err)
	}
	claimPath := filepath.Join(sessionDir, "acp-vendor-group.json")

	restore := closeACPDelegateSession
	t.Cleanup(func() { closeACPDelegateSession = restore })
	attempts := 0
	closeACPDelegateSession = func(*acpclient.Session) error {
		attempts++
		if attempts == 1 {
			return errors.New("probe harness has not exited")
		}
		return nil
	}

	if err := driver.retire(childID, live); err == nil {
		t.Fatalf("retire(%s) reported success while the harness had not exited", childID)
	}
	if attempts != 1 {
		t.Fatalf("retire(%s) made %d close attempts, want 1", childID, attempts)
	}
	if driver.child(childID) != live {
		t.Fatalf("failed close dropped the resident child; a later stop would find no handle to close")
	}
	if _, statErr := os.Stat(claimPath); statErr != nil {
		t.Fatalf("failed close spent the vendor-group claim: %v", statErr)
	}
	if err := live.store.SetVendorID("probe"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("failed close left the archive store open: %v", err)
	}

	if err := driver.retire(childID, live); err != nil {
		t.Fatalf("retried retire(%s): %v", childID, err)
	}
	if attempts != 2 {
		t.Fatalf("retried retire(%s) made %d close attempts, want 2", childID, attempts)
	}
	if driver.child(childID) != nil {
		t.Fatalf("successful close kept the resident child")
	}
	if _, statErr := os.Stat(claimPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("successful close kept the vendor-group claim: %v", statErr)
	}
}

// TestACPDelegateResumeRetiresADeadResidentHandle pins the resume decision: a
// handle whose harness already exited can never answer a follow-up, so resume
// must retire it instead of reporting the child reachable.
func TestACPDelegateResumeRetiresADeadResidentHandle(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	const (
		childID   = "dlg_retire_dead_resume"
		sessionID = "child-retire-dead-resume"
	)
	session := openRetiredPeerSession(t, workingDir)
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", workingDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	driver := newACPDelegateDriver(stateDir, workingDir)
	live := &acpDelegateChild{sessionID: sessionID, session: session, store: store}
	driver.mu.Lock()
	driver.children[childID] = live
	driver.mu.Unlock()
	child := acpdelegate.Child{ChildID: childID, ChildSessionID: sessionID, Harness: "fixture", WorkingDir: workingDir}

	resumed, err := driver.ResumeChild(t.Context(), child)
	if resumed || err == nil {
		t.Fatalf("ResumeChild reported the dead handle reachable: resumed=%v err=%v", resumed, err)
	}
	if driver.child(childID) != nil {
		t.Fatalf("ResumeChild kept the dead resident handle")
	}
	if resumed, err := driver.ResumeChild(t.Context(), child); resumed || err == nil {
		t.Fatalf("second ResumeChild reported the child reachable: resumed=%v err=%v", resumed, err)
	}
}

// TestACPDelegateSendRefusesADeadResidentHandle pins the send decision: a
// handle whose harness exited must be refused before the driver records a run,
// never handed to the prompt path.
func TestACPDelegateSendRefusesADeadResidentHandle(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	const (
		childID   = "dlg_retire_dead_send"
		sessionID = "child-retire-dead-send"
	)
	session := openRetiredPeerSession(t, workingDir)
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", workingDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	driver := newACPDelegateDriver(stateDir, workingDir)
	live := &acpDelegateChild{sessionID: sessionID, session: session, store: store, observer: &acpDelegateObserver{store: store}}
	driver.mu.Lock()
	driver.children[childID] = live
	driver.mu.Unlock()
	child := acpdelegate.Child{ChildID: childID, ChildSessionID: sessionID, Harness: "fixture", WorkingDir: workingDir, Generation: 1}

	ending, err := driver.Send(t.Context(), child)
	if err == nil {
		t.Fatalf("Send reported %+v on a dead handle", ending)
	}
	if ending.Status != acpdelegate.OutcomeFailed || ending.Reason != "unavailable" {
		t.Fatalf("Send ending = %+v, want an unavailable failure", ending)
	}
	if _, recorded := store.Lookup(childID + "-run-1"); recorded {
		t.Fatalf("Send started a run on a dead handle")
	}
	_ = store.Close()
}

// bindAbortFixture assembles one bind-aborted child: a real harness session, an
// archive store and the vendor-group claim bindChild records before it notices
// the spawn was cancelled.
func bindAbortFixture(t *testing.T, sessionID string) (*acpDelegateDriver, *acpDelegateChild, string) {
	t.Helper()
	stateDir, workingDir := t.TempDir(), t.TempDir()
	session := openRetiredPeerSession(t, workingDir)
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", workingDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	if err := acpbridge.SaveVendorGroup(stateDir, sessionID, 1<<30, time.Now()); err != nil {
		t.Fatalf("SaveVendorGroup: %v", err)
	}
	sessionDir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		t.Fatalf("schema.SessionDir: %v", err)
	}
	restore := closeACPDelegateSession
	t.Cleanup(func() { closeACPDelegateSession = restore })
	return newACPDelegateDriver(stateDir, workingDir), &acpDelegateChild{sessionID: sessionID, session: session, store: store}, filepath.Join(sessionDir, "acp-vendor-group.json")
}

// TestACPDelegateBindAbortRetainsAFailedClose pins the bind-abort contract: a
// close that cannot confirm the aborted harness exited keeps a resident handle,
// so the controller's stop can retry it instead of reporting a clean closure.
func TestACPDelegateBindAbortRetainsAFailedClose(t *testing.T) {
	const (
		childID   = "dlg_bind_abort"
		sessionID = "child-bind-abort"
	)
	driver, live, claimPath := bindAbortFixture(t, sessionID)
	attempts := 0
	closeACPDelegateSession = func(*acpclient.Session) error {
		attempts++
		if attempts == 1 {
			return errors.New("probe harness has not exited")
		}
		return nil
	}

	driver.retainBindAbort(childID, live)
	if attempts != 1 {
		t.Fatalf("bind abort made %d close attempts, want 1", attempts)
	}
	if driver.child(childID) != live {
		t.Fatalf("a bind abort whose close failed left no resident handle; a later stop would find nothing to close")
	}
	if _, statErr := os.Stat(claimPath); statErr != nil {
		t.Fatalf("a bind abort whose close failed spent the vendor-group claim: %v", statErr)
	}

	if err := driver.Close(context.Background(), childID); err != nil {
		t.Fatalf("Close after a bind abort: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("Close after a bind abort made %d close attempts, want 2", attempts)
	}
	if driver.child(childID) != nil {
		t.Fatalf("Close after a bind abort kept the resident handle")
	}
	if _, statErr := os.Stat(claimPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Close after a bind abort kept the vendor-group claim: %v", statErr)
	}
}

// TestACPDelegateCloseRetriesAHandleABindAbortKept pins the close that arrives
// while the binding still owns the process: it waits for the binding's exit and
// then retries the close of whatever handle the abort kept.
func TestACPDelegateCloseRetriesAHandleABindAbortKept(t *testing.T) {
	const (
		childID   = "dlg_bind_abort_spawn"
		sessionID = "child-bind-abort-spawn"
	)
	driver, live, claimPath := bindAbortFixture(t, sessionID)
	attempts := 0
	closeACPDelegateSession = func(*acpclient.Session) error {
		attempts++
		if attempts == 1 {
			return errors.New("probe harness has not exited")
		}
		return nil
	}
	cancelled := make(chan struct{})
	spawn := &acpDelegateSpawn{cancel: func() { close(cancelled) }, done: make(chan struct{})}
	driver.mu.Lock()
	driver.spawning[childID] = spawn
	driver.mu.Unlock()
	closed := make(chan error, 1)
	go func() { closed <- driver.Close(context.Background(), childID) }()
	<-cancelled // Close has read the registry and is waiting on the binding.
	driver.retainBindAbort(childID, live)
	close(spawn.done)

	if err := <-closed; err != nil {
		t.Fatalf("Close after a bind abort: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("Close after a bind abort made %d close attempts, want 2", attempts)
	}
	if driver.child(childID) != nil {
		t.Fatalf("Close after a bind abort kept the resident handle")
	}
	if _, statErr := os.Stat(claimPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Close after a bind abort kept the vendor-group claim: %v", statErr)
	}
}
