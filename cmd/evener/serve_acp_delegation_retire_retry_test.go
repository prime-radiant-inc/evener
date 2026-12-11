//go:build unix

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
)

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
