//go:build unix

package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/testwait"
)

// TestServeACPDelegationRestartMaterializesChildArchive pins restart
// reconciliation for a child whose admission committed but whose archive never
// reached disk: a resumed worker rebuilds the child's owner journal, meta and
// empty transcript under the bare child session id, and keeps the child
// readable.
func TestServeACPDelegationRestartMaterializesChildArchive(t *testing.T) {
	const harnessID = "child-reconcile"
	recordDir := t.TempDir()
	f := newACPMCPFixture(t)
	rootRow := func() string { return f.wireHarness("acp-wire-resumable-peer") }
	children := func() string {
		return f.delegationChildHarness(harnessID, recordDir, "block") +
			fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID)
	}
	f.writeHarnesses(rootRow() + children())
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	_ = f.startHeldTurn(client, entry)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	initializeMCPHelper(t, session)

	child := startDelegation(t, session, 10, map[string]any{
		"harness": harnessID, "name": "reconcile",
		"brief": "lose the archive", "request_id": "req-reconcile-1",
	})
	waitDelegationChildRecord(t, recordDir, "prompt-seen.json")

	childSessionID := delegationChildSessionID(t, child)
	childDir := delegationChildDir(t, f.state, child)

	// The owner exits, then the child's on-disk archive is removed: the journal
	// committed its admission, but no child files survived the crash.
	session.close()
	closeOwner()
	if err := os.RemoveAll(childDir); err != nil {
		t.Fatalf("drop the child archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(childDir, "acp.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child archive acp.json survived the simulated crash: %v", err)
	}

	f.writeHarnesses(rootRow() + children())
	client, entry, closeOwner = f.boot("--resume", entry.SessionID)
	defer closeOwner()
	held := f.startHeldTurnAs(client, entry, "mcp-hold-reconcile")
	defer f.cancelHeldTurnAs(client, entry, held.Turn, "mcp-hold-reconcile")
	stdio = requireEvenerStdio(t, f.recordedServers("session-resume-mcp.json"))
	session = launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	// The reload rebuilds the archive under the bare child session id, never
	// the dlg_ child identity. Session metadata stays in the flat canonical
	// file every reader uses.
	if _, err := os.Stat(filepath.Join(childDir, "acp.json")); err != nil {
		t.Fatalf("reconciled child acp.json: %v", err)
	}
	if _, err := os.Stat(schema.SessionMetaPath(f.state, childSessionID)); err != nil {
		t.Fatalf("reconciled child session meta: %v", err)
	}
	meta, err := schema.LoadSessionMeta(f.state, childSessionID)
	if err != nil {
		t.Fatalf("load the reconciled child session meta: %v", err)
	}
	if meta.ParentSessionID != entry.SessionID {
		t.Fatalf("reconciled child meta parent = %q, want the root session %q", meta.ParentSessionID, entry.SessionID)
	}
	profile, err := acpbridge.ProfileForSession(f.state, meta)
	if err != nil {
		t.Fatalf("profile of the reconciled child: %v", err)
	}
	if profile == "" {
		t.Fatal("reconciled child has no saved ACP profile")
	}
	if _, err := acpbridge.ReadMutationStatus(f.state, meta, nil); err != nil {
		t.Fatalf("mutation status of the reconciled child: %v", err)
	}

	transcriptPath := schema.SessionTranscriptPath(f.state, childSessionID)
	file, err := os.Open(transcriptPath)
	if err != nil {
		t.Fatalf("open the reconciled child transcript: %v", err)
	}
	header, err := transcript.ReadHeader(f.ctx, bufio.NewReader(file), 16<<20)
	if closeErr := file.Close(); closeErr != nil {
		t.Fatalf("close the reconciled child transcript: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("read the reconciled child transcript header: %v", err)
	}
	if header.ParentSessionID != entry.SessionID {
		t.Fatalf("reconciled child transcript parent = %q, want the root session %q", header.ParentSessionID, entry.SessionID)
	}

	manifest := readDelegationManifest(t, session, 20)
	if !slices.ContainsFunc(manifest.Children, func(row delegationManifestRow) bool {
		return row.ChildID == child.ChildID
	}) {
		t.Fatalf("delegate_read manifest = %+v, want the reconciled child %q", manifest.Children, child.ChildID)
	}
}

// TestACPDelegateDriverReconcileChildLeavesDeletedChildDeleted pins that a
// deleted child's tombstone outranks reconciliation: reopening the archive
// would resurrect the session directory and meta the deletion removed.
func TestACPDelegateDriverReconcileChildLeavesDeletedChildDeleted(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	child := seedReconcilableChild(t, stateDir, workingDir, true)
	if err := schema.TombstoneSessionMeta(stateDir, child.ChildSessionID); err != nil {
		t.Fatalf("tombstone the deleted child: %v", err)
	}
	sessionDir, err := schema.SessionDir(stateDir, child.ChildSessionID)
	if err != nil {
		t.Fatalf("child session dir: %v", err)
	}
	if err := os.RemoveAll(sessionDir); err != nil {
		t.Fatalf("remove the deleted child's session dir: %v", err)
	}

	driver := newACPDelegateDriver(stateDir, workingDir)
	canResume, err := driver.ReconcileChild(t.Context(), child, false)
	if err != nil {
		t.Fatalf("reconcile a deleted child: %v", err)
	}
	if canResume {
		t.Fatal("a deleted child reconciled as resumable")
	}
	if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reconciliation recreated the deleted child's session dir: %v", err)
	}
}

// TestACPDelegateResumeChildLeavesDeletedChildDeleted pins that resuming a
// deleted child refuses before reopening its archive, so a follow-up cannot
// resurrect the session directory the deletion removed.
func TestACPDelegateResumeChildLeavesDeletedChildDeleted(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	child := seedReconcilableChild(t, stateDir, workingDir, true)
	if err := schema.TombstoneSessionMeta(stateDir, child.ChildSessionID); err != nil {
		t.Fatalf("tombstone the deleted child: %v", err)
	}
	sessionDir, err := schema.SessionDir(stateDir, child.ChildSessionID)
	if err != nil {
		t.Fatalf("child session dir: %v", err)
	}
	if err := os.RemoveAll(sessionDir); err != nil {
		t.Fatalf("remove the deleted child's session dir: %v", err)
	}

	driver := newACPDelegateDriver(stateDir, workingDir)
	resumed, err := driver.ResumeChild(t.Context(), child)
	if !errors.Is(err, schema.ErrSessionDeleted) {
		t.Fatalf("resume of a deleted child = (%v, %v), want schema.ErrSessionDeleted", resumed, err)
	}
	if resumed {
		t.Fatal("a deleted child resumed")
	}
	if _, err := os.Stat(sessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume recreated the deleted child's session dir: %v", err)
	}
}

// seedDepartedVendorGroup starts a process group made of two direct children,
// records its claim for sessionID, and reaps the leader, leaving the survivor
// as the only group member. Both children are reaped by this process, so a
// container whose PID 1 does not reap orphans cannot leave a zombie that keeps
// answering the group probe.
func seedDepartedVendorGroup(t *testing.T, stateDir, sessionID string) (pgid int, survivorDone <-chan struct{}) {
	t.Helper()
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	leader := exec.Command("sleep", "300")
	leader.SysProcAttr = procgroup.SysProcAttr()
	if err := leader.Start(); err != nil {
		t.Fatalf("start the departed vendor leader: %v", err)
	}
	pgid = leader.Process.Pid
	started, ok := procgroup.ProcessStartTime(pgid)
	if !ok {
		procgroup.Kill(pgid)
		_ = leader.Wait()
		t.Fatal("the departed vendor leader has no process identity")
	}
	survivor := exec.Command("sleep", "300")
	survivor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := survivor.Start(); err != nil {
		procgroup.Kill(pgid)
		_ = leader.Wait()
		t.Fatalf("start the surviving vendor member: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = survivor.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		procgroup.Kill(pgid)
		select {
		case <-done:
		case <-time.After(testwait.Budget(t)):
			t.Errorf("the surviving vendor member did not exit")
		}
	})
	if err := acpbridge.SaveVendorGroup(stateDir, sessionID, pgid, started); err != nil {
		procgroup.Kill(pgid)
		<-done
		_ = leader.Wait()
		t.Fatalf("save the vendor group claim: %v", err)
	}
	// Reap the leader before reconciliation, leaving the survivor as the only
	// group member the claim's probe can see.
	_ = leader.Process.Kill()
	_ = leader.Wait()
	return pgid, done
}

// assertDepartedVendorGroupEnds pins that reconciliation ended the group and
// this process reaped its surviving member.
func assertDepartedVendorGroupEnds(t *testing.T, pgid int, survivorDone <-chan struct{}) {
	t.Helper()
	testwait.Until(t, "the departed vendor group to end", func() bool {
		return procgroup.GroupProbe(pgid) != nil
	})
	select {
	case <-survivorDone:
	case <-time.After(testwait.Budget(t)):
		t.Fatal("the surviving vendor member did not exit")
	}
}

// TestACPDelegateDriverReconcileChildReapsPriorVendorGroup pins that a child
// whose worker departed without teardown has its leftover vendor group ended
// at reconciliation, before the archive is reopened.
func TestACPDelegateDriverReconcileChildReapsPriorVendorGroup(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	child := seedReconcilableChild(t, stateDir, workingDir, true)

	pgid, survivorDone := seedDepartedVendorGroup(t, stateDir, child.ChildSessionID)

	driver := newACPDelegateDriver(stateDir, workingDir)
	canResume, err := driver.ReconcileChild(t.Context(), child, false)
	if err != nil {
		t.Fatalf("reconcile the child with a departed vendor group: %v", err)
	}
	if !canResume {
		t.Fatal("reconcile dropped a child whose archive supports resume")
	}
	assertDepartedVendorGroupEnds(t, pgid, survivorDone)
}

// TestACPDelegateDriverReconcileChildReapsVendorGroupForTombstonedChild pins
// that a deleted child's reconciliation ends the vendor group its departed
// worker left behind without reopening the archive or removing its files.
func TestACPDelegateDriverReconcileChildReapsVendorGroupForTombstonedChild(t *testing.T) {
	stateDir, workingDir := t.TempDir(), t.TempDir()
	child := seedReconcilableChild(t, stateDir, workingDir, true)
	if err := schema.TombstoneSessionMeta(stateDir, child.ChildSessionID); err != nil {
		t.Fatalf("tombstone the deleted child: %v", err)
	}
	pgid, survivorDone := seedDepartedVendorGroup(t, stateDir, child.ChildSessionID)
	sessionDir, err := schema.SessionDir(stateDir, child.ChildSessionID)
	if err != nil {
		t.Fatalf("child session dir: %v", err)
	}

	driver := newACPDelegateDriver(stateDir, workingDir)
	canResume, err := driver.ReconcileChild(t.Context(), child, false)
	if err != nil {
		t.Fatalf("reconcile a deleted child with a departed vendor group: %v", err)
	}
	if canResume {
		t.Fatal("a deleted child reconciled as resumable")
	}
	if _, err := os.Stat(sessionDir); err != nil {
		t.Fatalf("reconciliation removed the deleted child's session dir: %v", err)
	}
	assertDepartedVendorGroupEnds(t, pgid, survivorDone)
}
