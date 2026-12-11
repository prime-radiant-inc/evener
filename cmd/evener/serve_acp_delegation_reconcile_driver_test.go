//go:build unix

package main

import (
	"testing"

	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
)

// seedReconcilableChild writes one child archive that records whether its
// harness advertised session resume, plus the vendor session a resumed worker
// must reopen. It answers the child the driver reconciles.
func seedReconcilableChild(t *testing.T, stateDir, workingDir string, resumeCapable bool) acpdelegate.Child {
	t.Helper()
	parentID := identifier.MustNewSessionID()
	childSessionID := identifier.MustNewSessionID()
	lineage := acpbridge.ChildLineage{
		ParentSessionID:      parentID,
		JobTreeRootSessionID: parentID,
		ACPHarness:           "fixture",
		Name:                 "reconciled-child",
	}
	store, err := acpbridge.Open(stateDir, childSessionID, "fixture", workingDir, acpbridge.WithChild(lineage))
	if err != nil {
		t.Fatalf("seed the child archive: %v", err)
	}
	if resumeCapable {
		if err := store.SetVendorID("child-vendor-id"); err != nil {
			_ = store.Close()
			t.Fatalf("record the child's vendor session: %v", err)
		}
	}
	if err := store.SetSupportsResume(resumeCapable); err != nil {
		_ = store.Close()
		t.Fatalf("record the child's resume advertisement: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the seeded archive: %v", err)
	}
	return acpdelegate.Child{
		ChildID:              identifier.MustNewDelegateID(),
		ChildSessionID:       childSessionID,
		Harness:              "fixture",
		Name:                 "reconciled-child",
		ParentSessionID:      parentID,
		JobTreeRootSessionID: parentID,
		WorkingDir:           workingDir,
	}
}

// TestACPDelegateDriverReconcileChildAnswersRecordedResumability pins what a
// settled, idle child's archive says about a follow-up: a resume-capable
// harness that recorded its vendor session is re-enterable, a harness that
// never offered resume is not, and the answer does not depend on the child
// having an open run at reload time.
func TestACPDelegateDriverReconcileChildAnswersRecordedResumability(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	driver := newACPDelegateDriver(stateDir, workingDir)

	resumable := seedReconcilableChild(t, stateDir, workingDir, true)
	canResume, err := driver.ReconcileChild(t.Context(), resumable, false)
	if err != nil {
		t.Fatalf("reconcile the resume-capable child: %v", err)
	}
	if !canResume {
		t.Fatalf("settled idle child with a recorded vendor session reconciled as not resumable, want resumable")
	}

	fixed := seedReconcilableChild(t, stateDir, workingDir, false)
	canResume, err = driver.ReconcileChild(t.Context(), fixed, false)
	if err != nil {
		t.Fatalf("reconcile the non-resumable child: %v", err)
	}
	if canResume {
		t.Fatalf("settled idle child whose harness never offered resume reconciled as resumable, want not resumable")
	}
}
