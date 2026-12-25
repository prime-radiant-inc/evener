package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// A delegate whose files cannot be read is set aside, and nobody else is: the
// parent opens and works, its agent learns which delegate is away and that
// nothing about it is finished, and once the files are back the delegate
// returns by itself with the work it owed.
func TestDelegateStorage_UnreadableFilesSetOnlyTheirDelegateAside(t *testing.T) {
	damages := []struct {
		name   string
		damage func(t *testing.T, fixture idleDelegateRestoreInputFixture, journal string) (heal func())
	}{
		{"journal damaged inside a line", func(t *testing.T, _ idleDelegateRestoreInputFixture, journal string) func() {
			return replaceFileForTest(t, journal, zeroMiddle)
		}},
		{"transcript damaged inside a line", func(t *testing.T, fixture idleDelegateRestoreInputFixture, _ string) func() {
			return replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
		}},
		{"journal cannot be opened as a file", func(t *testing.T, _ idleDelegateRestoreInputFixture, journal string) func() {
			away := journal + ".away"
			if err := os.Rename(journal, away); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(journal, 0o700); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.Remove(journal); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(away, journal); err != nil {
					t.Fatal(err)
				}
			}
		}},
	}
	for _, tc := range damages {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newReturnableDelegateFixture(t)
			journal, attentionID := oweDelegateShellReport(t, fixture)
			heal := tc.damage(t, fixture, journal)
			damaged, _ := os.ReadFile(journal)

			// Two starts with a clean end between them: neither the start nor
			// the end may settle anything for the delegate.
			for range 2 {
				restored := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
				assertDelegateSetAside(t, restored, fixture)
				restored.Close()
				after, _ := os.ReadFile(journal)
				if !bytes.Equal(after, damaged) {
					t.Fatal("the unreadable journal was rewritten")
				}
				if got, err := os.ReadFile(fixture.storePath); err != nil || !bytes.Equal(got, fixture.storeBytes) {
					t.Fatalf("the delegate's lifecycle changed while it was away (read error %v)", err)
				}
			}

			clk := agenttest.NewFakeClock()
			restored := restoreWithDelegateStorage(t, fixture, clk)
			defer restored.Close()
			assertDelegateSetAside(t, restored, fixture)
			result := restored.createDelegate(context.Background(), delegateArgs{Task: "independent work", DelegationAllowance: new(0)})
			if result.Err != nil {
				t.Fatalf("independent work beside the unavailable delegate: %v", result.Err)
			}
			clk.Advance(2 * delegateStorageRetryMaxDelay)
			clk.Drain()
			if !restored.delegateController.storageUnavailable(fixture.delegateID) {
				t.Fatal("the delegate returned while its files were still unreadable")
			}
			told := len(delegateStorageNotices(restored, fixture.delegateID))

			heal()
			clk.Advance(2 * delegateStorageRetryMaxDelay)
			clk.Drain()
			if restored.delegateController.storageUnavailable(fixture.delegateID) {
				t.Fatal("the delegate did not return after its files could be read again")
			}
			if got := len(delegateStorageNotices(restored, fixture.delegateID)); got != told+1 {
				t.Fatalf("notices about the delegate = %d after its return, want %d", got, told+1)
			}
			if restored.delegateController.residentDelegateRuntime(fixture.delegateID) == nil {
				t.Fatal("the returned delegate has no runtime to settle what it owes")
			}
			if ids := restored.delegateController.unheldDelegateAttentionIDs(fixture.delegateID); len(ids) != 1 || ids[0] != attentionID {
				t.Fatalf("owed attention after the return = %v, want %q", ids, attentionID)
			}
		})
	}
}

// newReturnableDelegateFixture is an idle delegate that can run again.
func newReturnableDelegateFixture(t *testing.T) idleDelegateRestoreInputFixture {
	t.Helper()
	cold := newColdDelegateFixture(t, "")
	storePath := delegateResourceStorePath(cold.stateDir, cold.meta.ID)
	storeBytes, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	return idleDelegateRestoreInputFixture{
		meta:           cold.meta,
		client:         cold.client,
		profile:        cold.profile,
		stateDir:       cold.stateDir,
		rootWorkingDir: cold.workspace,
		delegateID:     cold.delegateID,
		storePath:      storePath,
		storeBytes:     storeBytes,
		transcriptPath: transcriptPath(cold.stateDir, cold.childID),
	}
}

func assertDelegateSetAside(t *testing.T, restored *Session, fixture idleDelegateRestoreInputFixture) {
	t.Helper()
	if got := delegateStorageNotices(restored, fixture.delegateID); len(got) != 1 {
		t.Fatalf("parent agent has %d notices naming the unavailable delegate, want 1", len(got))
	}
	_, err := restored.delegateController.ReserveStart(rootDelegateActor(restored.id), fixture.delegateID)
	if unavailable, ok := errors.AsType[*delegateUnavailableError](err); !ok || unavailable.delegateID != fixture.delegateID || unavailable.reason == "" {
		t.Fatalf("start of the unavailable delegate = %v, want its unavailability with a reason", err)
	}
	restored.delegateController.mu.Lock()
	defer restored.delegateController.mu.Unlock()
	aggregate := restored.delegateController.durable[fixture.delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable || aggregate.LatestOutcome != nil {
		t.Fatalf("unavailable delegate = %+v, want it idle, resumable and without an outcome", aggregate)
	}
}

// delegateStorageNotices are the messages queued for the agent that name the
// delegate.
func delegateStorageNotices(s *Session, delegateID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var notices []string
	for _, entry := range s.steeringQueue {
		if entry.Kind == events.SteeringKindNotification && strings.Contains(entry.Text, delegateID) {
			notices = append(notices, entry.Text)
		}
	}
	return notices
}

func restoreWithDelegateStorage(t *testing.T, fixture idleDelegateRestoreInputFixture, clk *agenttest.FakeClock) *Session {
	t.Helper()
	restored, err := restoreDelegateResourceBootstrapSessionWithClock(fixture.client, fixture.profile, fixture.rootWorkingDir, fixture.meta, fixture.stateDir,
		testConfig{disableRestoredDelegateNotifyDrive: true, sandboxProber: bwrapCapableProber(fixture.rootWorkingDir)}, clk)
	if err != nil {
		t.Fatalf("restore beside an unreadable delegate: %v", err)
	}
	return restored
}

// oweDelegateShellReport writes a finished command whose report the delegate
// has not received, and returns the journal and the report's attention ID.
func oweDelegateShellReport(t *testing.T, fixture idleDelegateRestoreInputFixture) (string, string) {
	t.Helper()
	childID := strings.TrimSuffix(filepath.Base(fixture.transcriptPath), ".transcript.jsonl")
	journal := filepath.Join(jobsDir(fixture.stateDir, childID), "jobs.jsonl")
	started := time.Unix(1_700_000_200, 0).UTC()
	ended := started.Add(time.Second)
	appendDelegateShellEventsAt(t, journal,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job-owed", Type: jobstore.JobShell, OwnerSessionID: childID, ParentDelegateID: fixture.delegateID, StartedAt: &started},
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: "job-owed", Status: jobstore.StatusCompleted, EndedAt: &ended, TerminalGen: "terminal-owed"},
		jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: "job-owed", TerminalGen: "terminal-owed"},
	)
	return journal, stableShellAttentionID("job-owed", "terminal-owed")
}

// zeroMiddle damages a text the way a failing disk does: its length stays, and
// a complete line stops being one.
func zeroMiddle(text []byte) []byte {
	damaged := bytes.Clone(text)
	middle := bytes.IndexByte(text, '\n') / 2
	clear(damaged[middle : middle+8])
	return damaged
}

func replaceFileForTest(t *testing.T, path string, change func([]byte) []byte) (heal func()) {
	t.Helper()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write := func(text []byte) {
		t.Helper()
		if err := os.WriteFile(path, text, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(change(before))
	return func() { write(before) }
}

// A delegate runs only under its parent, so it waits with an unavailable
// parent, while a damaged child leaves its parent free to work.
func TestDelegateStorage_BlocksBelowAndNotAbove(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 3)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_middle", "dlg_parent")
	seedDelegateControllerIdle(t, c, "dlg_leaf", "dlg_middle")
	seedDelegateControllerIdle(t, c, "dlg_sibling", "dlg_parent")
	if !c.noteStorageUnavailable("dlg_middle", os.ErrPermission) {
		t.Fatal("the delegate was not set aside")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, blocked := range map[string]bool{"dlg_parent": false, "dlg_middle": true, "dlg_leaf": true, "dlg_sibling": false} {
		unavailable, ok := errors.AsType[*delegateUnavailableError](c.storageBlockLocked(id))
		if ok != blocked {
			t.Errorf("%s blocked = %t, want %t", id, ok, blocked)
		}
		if ok && unavailable.delegateID != "dlg_middle" {
			t.Errorf("%s names %s as the cause, want dlg_middle", id, unavailable.delegateID)
		}
	}
}
