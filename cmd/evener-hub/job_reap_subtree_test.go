package hub

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
)

// vendorProcess is one real vendor process group, the shape a worker claims at
// spawn. Wait runs in its own goroutine so a liveness check never blocks on a
// group the code under test did not signal.
type vendorProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func startVendorGroupTestProcess(t *testing.T) *vendorProcess {
	t.Helper()
	cmd := exec.Command("sh", "-c", "sleep 300")
	cmd.SysProcAttr = procgroup.SysProcAttr()
	if err := cmd.Start(); err != nil {
		t.Fatalf("start vendor process group: %v", err)
	}
	v := &vendorProcess{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(v.done)
	}()
	t.Cleanup(func() {
		procgroup.Kill(cmd.Process.Pid)
		<-v.done
	})
	return v
}

func (v *vendorProcess) pid() int {
	return v.cmd.Process.Pid
}

func (v *vendorProcess) alive() bool {
	select {
	case <-v.done:
		return false
	default:
		return true
	}
}

// saveTestVendorGroup records the process group the started command leads.
func saveTestVendorGroup(t *testing.T, stateDir, sessionID string, v *vendorProcess) {
	t.Helper()
	started, ok := procgroup.ProcessStartTime(v.pid())
	if !ok {
		t.Fatalf("read start time of vendor group %d", v.pid())
	}
	if err := acpbridge.SaveVendorGroup(stateDir, sessionID, v.pid(), started); err != nil {
		t.Fatalf("save vendor group for %s: %v", sessionID, err)
	}
}

// requireVendorGroupEnded pins that the claim is gone and the leader exited:
// the group was actually signaled and retired.
func requireVendorGroupEnded(t *testing.T, stateDir, sessionID string, v *vendorProcess) {
	t.Helper()
	select {
	case <-v.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("vendor group %d for %s survived the reap", v.pid(), sessionID)
	}
	if _, ok := procgroup.ProcessStartTime(v.pid()); ok {
		t.Fatalf("vendor group %d for %s survived the reap", v.pid(), sessionID)
	}
	claim, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		t.Fatalf("session dir for %s: %v", sessionID, err)
	}
	if _, err := os.Stat(filepath.Join(claim, "acp-vendor-group.json")); !os.IsNotExist(err) {
		t.Fatalf("vendor claim for %s survived the reap: %v", sessionID, err)
	}
}

// requireVendorGroupLive pins that the claimed group is still running and its
// claim still names it: nobody reaped a session another worker owns.
func requireVendorGroupLive(t *testing.T, stateDir, sessionID string, v *vendorProcess) {
	t.Helper()
	if !v.alive() {
		t.Fatalf("vendor group %d for %s was signaled", v.pid(), sessionID)
	}
	dir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		t.Fatalf("session dir for %s: %v", sessionID, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "acp-vendor-group.json")); err != nil {
		t.Fatalf("vendor claim for %s was removed: %v", sessionID, err)
	}
}

// writeACPDelegateJournal records one committed ACP child descriptor in the
// root's journal. A pre-spawn-crash child has no session metadata; the journal
// is the committed ownership evidence the reap walks.
func writeACPDelegateJournal(t *testing.T, stateDir, rootID, childID, delegateID string) {
	t.Helper()
	journal := fmt.Sprintf(`{"version":1}
{"events":[{"kind":"delegate_created","seq":1,"delegate_id":%q,"created":{"descriptor":{"child_session_id":%q,"transcript_ref":%q,"owner_session_id":%q,"task":"delegated work","agent_type":"acp","acp_harness":"fixture","resumable":true,"config":{}}}}]}
`, delegateID, childID, "local:"+childID, rootID)
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create the delegate journal directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(journal), 0o600); err != nil {
		t.Fatalf("write the delegate journal: %v", err)
	}
}

// writeACPRoot opens and closes one ACP root archive: the root carries real
// metadata and a session directory, and its worker is the departed daemon.
func writeACPRoot(t *testing.T, stateDir, cwd string) string {
	t.Helper()
	rootID := identifier.MustNewSessionID()
	root, err := acpbridge.Open(stateDir, rootID, "fixture", cwd)
	if err != nil {
		t.Fatalf("open the ACP root archive: %v", err)
	}
	if err := root.Close(); err != nil {
		t.Fatalf("close the ACP root archive: %v", err)
	}
	return rootID
}

// TestReapSessionJobsReapsOwnedChildVendorGroups pins the strict subtree reap.
// A departed ACP parent's worker was killed while its delegated child's vendor
// group still runs; the reap walks the committed child IDs and ends both the
// root's group and its owned child's group, retiring both claims.
func TestReapSessionJobsReapsOwnedChildVendorGroups(t *testing.T) {
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	stateDir := t.TempDir()
	parentID := writeACPRoot(t, stateDir, t.TempDir())
	childID := identifier.MustNewSessionID()
	writeACPDelegateJournal(t, stateDir, parentID, childID, "dlg-child")

	rootVendor := startVendorGroupTestProcess(t)
	saveTestVendorGroup(t, stateDir, parentID, rootVendor)
	childVendor := startVendorGroupTestProcess(t)
	saveTestVendorGroup(t, stateDir, childID, childVendor)

	reaped := reapSessionJobs(stateDir, parentID, nil)
	if reaped != 2 {
		t.Fatalf("departed ACP parent reaped %d vendor group(s), want the root and its owned child", reaped)
	}
	requireVendorGroupEnded(t, stateDir, parentID, rootVendor)
	requireVendorGroupEnded(t, stateDir, childID, childVendor)
}

// TestReapSessionJobsResumedParentSkipsWholeSubtree pins the single gate. A
// parent that came back under a new worker owns the whole subtree again: the
// root skip check must gate the root AND every committed child, so no vendor
// group in the subtree is signaled here (the new worker reaps what it owns).
func TestReapSessionJobsResumedParentSkipsWholeSubtree(t *testing.T) {
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	stateDir := t.TempDir()
	parentID := writeACPRoot(t, stateDir, t.TempDir())
	childID := identifier.MustNewSessionID()
	writeACPDelegateJournal(t, stateDir, parentID, childID, "dlg-child")

	rootVendor := startVendorGroupTestProcess(t)
	saveTestVendorGroup(t, stateDir, parentID, rootVendor)
	childVendor := startVendorGroupTestProcess(t)
	saveTestVendorGroup(t, stateDir, childID, childVendor)

	reaped := reapSessionJobs(stateDir, parentID, func(sessionID string) bool {
		return sessionID == parentID
	})
	if reaped != 0 {
		t.Fatalf("resumed parent reaped %d vendor group(s), want none", reaped)
	}
	requireVendorGroupLive(t, stateDir, parentID, rootVendor)
	requireVendorGroupLive(t, stateDir, childID, childVendor)
}
