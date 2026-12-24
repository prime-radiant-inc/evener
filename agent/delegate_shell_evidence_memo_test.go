package agent

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// countJournalDecodes counts every journal line decoded until the test ends. The
// seam is package-level, so a test that uses it must not run in parallel.
func countJournalDecodes(t *testing.T) *atomic.Int64 {
	t.Helper()
	var decoded atomic.Int64
	original := jobstore.DecodeJournalEvent
	jobstore.DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return original(data, v)
	}
	t.Cleanup(func() { jobstore.DecodeJournalEvent = original })
	return &decoded
}

func seedSettledShellJournal(t *testing.T, c *delegateTreeController, delegateID string) string {
	t.Helper()
	path := filepath.Join(jobsDir(c.stateDir, "child-"+delegateID), "jobs.jsonl")
	started, ended := time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC()
	jobID, terminal := "job-"+delegateID, "terminal-"+delegateID
	appendDelegateShellEventsAt(t, path,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: "child-" + delegateID, StartedAt: &started},
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID, Status: jobstore.StatusCompleted, EndedAt: &ended, TerminalGen: terminal},
		jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: jobID, TerminalGen: terminal},
		jobstore.Event{Kind: jobstore.EventJobNotificationDelivered, TS: ended, JobID: jobID, TerminalGen: terminal},
	)
	return path
}

// Closing a tree stops each root delegate in turn, and every stop collects the
// whole tree's shell evidence. A journal nobody wrote to must be decoded once,
// not once per stop, or closing costs the square of the delegate count.
func TestDelegateCloseDecodesEachUnchangedShellJournalOnce(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 6, 1)
	ids := []string{"dlg_a", "dlg_b", "dlg_c", "dlg_d", "dlg_e", "dlg_f"}
	for _, id := range ids {
		seedDelegateControllerIdle(t, c, id, "")
		seedSettledShellJournal(t, c, id)
	}
	const eventsPerJournal = 4
	decoded := countJournalDecodes(t)
	if err := c.closeRuntimeTree(context.Background()); err != nil {
		t.Fatalf("closeRuntimeTree: %v", err)
	}
	if got, want := decoded.Load(), int64(len(ids)*eventsPerJournal); got != want {
		t.Fatalf("closing %d roots decoded %d journal events, want each of the %d read once", len(ids), got, want)
	}
}

// The memo stands for a journal's bytes, so a journal that changed in any way a
// stat can show is read again.
func TestDelegateShellEvidenceFollowsJournalChanges(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := seedSettledShellJournal(t, c, "dlg_target")
	running := func() []string {
		t.Helper()
		evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
		if err != nil {
			t.Fatalf("collectDelegateReconcileEvidence: %v", err)
		}
		return evidence.shells["dlg_target"].runningJobIDs
	}
	if got := running(); len(got) != 0 {
		t.Fatalf("settled journal reports running jobs %v", got)
	}
	settled, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Unix(30, 0).UTC()
	appendDelegateShellEventsAt(t, path, jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job-late", Type: jobstore.JobShell, StartedAt: &started})
	if got := running(); !slices.Equal(got, []string{"job-late"}) {
		t.Fatalf("after an append running jobs = %v, want job-late", got)
	}
	if err := os.WriteFile(path, settled, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := running(); len(got) != 0 {
		t.Fatalf("after a truncating rewrite running jobs = %v, want none", got)
	}
	if err := os.WriteFile(path, []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements()); err == nil {
			t.Fatal("a corrupt journal was served from the memo")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := running(); len(got) != 0 {
		t.Fatalf("a removed journal reports running jobs %v", got)
	}
}

// Nothing else repairs the journal of a delegate that is closed for good, and
// retirement refuses a tree whose journals do not read to their end.
func TestBootstrapWatchRepairRepairsATornIdleJournal(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_a", "")
	path := seedSettledShellJournal(t, c, "dlg_a")
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(slices.Clone(whole), `{"kind":"job_st`...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := repairStableWatchStoreForBootstrap(c.stableWatchBootstrapSnapshot(), path); err != nil {
		t.Fatal(err)
	}
	repaired, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(repaired, whole) {
		t.Fatalf("journal after repair ends %q, want the torn record gone", repaired[len(whole)-1:])
	}
}

// Every resume runs the watch repair over every journal in the tree, and nearly
// all of them hold no watch delivery to repair.
func TestBootstrapWatchRepairDecodesAnIdleJournalOnce(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_a", "")
	path := seedSettledShellJournal(t, c, "dlg_a")
	const eventsPerJournal = 4
	decoded := countJournalDecodes(t)
	if err := repairStableWatchStoreForBootstrap(c.stableWatchBootstrapSnapshot(), path); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Load(); got != eventsPerJournal {
		t.Fatalf("repairing an idle journal of %d events decoded %d", eventsPerJournal, got)
	}
}
