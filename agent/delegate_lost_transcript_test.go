package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
)

func coldDelegateStatus(t *testing.T, fixture coldDelegateFixture) DelegateStatusInfo {
	t.Helper()
	rows, _, err := LoadSessionDelegateStatus(t.Context(), fixture.stateDir, fixture.meta.ID, fixture.meta)
	if err != nil {
		t.Fatalf("read the saved parent's delegates: %v", err)
	}
	return requireDelegateStatusRow(t, rows, fixture.delegateID)
}

func requireDelegateStatusRow(t *testing.T, rows []DelegateStatusInfo, delegateID string) DelegateStatusInfo {
	t.Helper()
	for _, row := range rows {
		if row.DelegateID == delegateID {
			return row
		}
	}
	t.Fatalf("delegate %s is absent from %d rows", delegateID, len(rows))
	return DelegateStatusInfo{}
}

func requireLostTranscriptRow(t *testing.T, row DelegateStatusInfo) {
	t.Helper()
	if row.Phase != string(delegatestore.PhaseClosed) || row.Resumable || row.NotResumableReason != notResumableMissingChildTranscript || row.NeedsAttention {
		t.Fatalf("lost delegate row = phase:%s resumable:%t reason:%s attention:%t, want closed for its missing transcript with no attention", row.Phase, row.Resumable, row.NotResumableReason, row.NeedsAttention)
	}
}

// A start whose child transcript could not be created leaves the delegate idle
// with no transcript. The saved parent, its other delegate and its restore must
// not depend on that child.
func TestLostChildTranscript_FailedStartKeepsTheParentAndItsOtherDelegates(t *testing.T) {
	t.Parallel()
	root, client, profile := newDelegateResourceBootstrapSession(t)
	healthy := root.createDelegate(t.Context(), delegateArgs{Task: "healthy", DelegationAllowance: new(0)})
	if healthy.Err != nil {
		t.Fatalf("create healthy delegate: %v", healthy.Err)
	}
	root.cfg.testOnly.sessionInitFault = func(point string) error {
		if point == "new_transcript" {
			return syscall.EIO
		}
		return nil
	}
	lost := root.createDelegate(t.Context(), delegateArgs{Task: "lost", DelegationAllowance: new(0)})
	if lost.Err == nil {
		t.Fatal("a delegate whose transcript cannot be created started")
	}
	meta, stateDir, workspace := root.Meta(), root.stateDir, root.currentEnv().WorkingDirectory()
	root.Close()
	if _, err := os.Stat(transcriptPath(stateDir, lost.ChildSessionID)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("lost child transcript stat = %v, want absent", err)
	}

	rows, _, err := LoadSessionDelegateStatus(t.Context(), stateDir, meta.ID, meta)
	if err != nil {
		t.Fatalf("read the saved parent's delegates: %v", err)
	}
	requireLostTranscriptRow(t, requireDelegateStatusRow(t, rows, lost.DelegateID))
	if row := requireDelegateStatusRow(t, rows, healthy.DelegateID); !row.Resumable {
		t.Fatalf("healthy sibling reads as not resumable: %s", row.NotResumableReason)
	}

	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatalf("restore the parent: %v", err)
	}
	defer restored.Close()
	live := restored.DetailedStatus().Delegates
	requireLostTranscriptRow(t, requireDelegateStatusRow(t, live, lost.DelegateID))
	if row := requireDelegateStatusRow(t, live, healthy.DelegateID); !row.Resumable {
		t.Fatalf("restore closed the healthy sibling: %s", row.NotResumableReason)
	}
	if next := restored.createDelegate(t.Context(), delegateArgs{Task: "next", DelegationAllowance: new(0)}); next.Err != nil {
		t.Fatalf("restored parent cannot start a delegate: %v", next.Err)
	}
}

// Work the journals still owe a child whose transcript is gone must not refuse
// the parent's restore.
func TestLostChildTranscript_OwedChildWorkDoesNotRefuseTheParentRestore(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		seed      func(t *testing.T, fixture coldDelegateFixture)
		coldPhase delegatestore.Phase
	}{
		"interrupted run": {
			seed: func(t *testing.T, fixture coldDelegateFixture) {
				t.Helper()
				store, err := delegatestore.Open(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = store.Close() }()
				saved, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				state, err := delegatestore.Fold(saved)
				if err != nil {
					t.Fatal(err)
				}
				started := delegateControllerRunStartedEvent(fixture.delegateID, 1, delegatestore.TriggerOwnerInput, time.Unix(1_700_000_300, 0).UTC())
				if _, _, err := store.AppendBatch(state, []delegatestore.Event{started}); err != nil {
					t.Fatal(err)
				}
			},
			// The child may only now be under construction by a live owner.
			coldPhase: delegatestore.PhaseRunning,
		},
		"shell job": {
			seed: func(t *testing.T, fixture coldDelegateFixture) {
				t.Helper()
				path := filepath.Join(jobsDir(fixture.stateDir, fixture.childID), "jobs.jsonl")
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				appendLegacyBootstrapEvents(t, path, jobstore.Event{
					Kind:             jobstore.EventJobStarted,
					JobID:            "job_lost_child",
					Type:             jobstore.JobShell,
					OwnerSessionID:   fixture.childID,
					ParentDelegateID: fixture.delegateID,
				})
			},
			coldPhase: delegatestore.PhaseClosed,
		},
		"watch frame": {
			seed: func(t *testing.T, fixture coldDelegateFixture) {
				t.Helper()
				appendLegacyBootstrapEvents(t, filepath.Join(jobsDir(fixture.stateDir, fixture.meta.ID), "jobs.jsonl"), jobstore.Event{
					Kind: jobstore.EventWatchSendPending,
					WatchSend: &jobstore.WatchSendState{
						Key: jobstore.WatchSendKey{
							WatchID:                 "watch_lost_receiver",
							VisibleSessionID:        fixture.childID,
							WatchTarget:             "job_watched",
							ResolvedWatchedIdentity: "job_watched",
							ResolvedSendTo:          fixture.childID,
							WatchGeneration:         "wg_lost_receiver",
						},
						DeliveryID:         "delivery_lost_receiver",
						UpdateSeq:          1,
						Frame:              "frame",
						StableReceiver:     true,
						ReceiverSessionID:  fixture.childID,
						ReceiverDelegateID: fixture.delegateID,
					},
				})
			},
			coldPhase: delegatestore.PhaseClosed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newColdDelegateFixture(t, "")
			tc.seed(t, fixture)
			if err := os.Remove(transcriptPath(fixture.stateDir, fixture.childID)); err != nil {
				t.Fatal(err)
			}
			if row := coldDelegateStatus(t, fixture); row.Phase != string(tc.coldPhase) || row.NeedsAttention {
				t.Fatalf("saved row = phase:%s attention:%t, want %s with no attention", row.Phase, row.NeedsAttention, tc.coldPhase)
			}

			root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
			if err != nil {
				t.Fatalf("restore the parent: %v", err)
			}
			requireLostTranscriptRow(t, requireDelegateStatusRow(t, root.DetailedStatus().Delegates, fixture.delegateID))
			sends, err := root.jobManager.store.LoadWatchSends()
			if err != nil {
				t.Fatal(err)
			}
			if len(sends.Pending) != 0 {
				t.Fatalf("restore left %d watch frames owed to a delegate that can never take them", len(sends.Pending))
			}
			root.Close()
			requireLostTranscriptRow(t, coldDelegateStatus(t, fixture))
		})
	}
}

// A transcript that exists but cannot be read is no evidence of absence: the
// read fails and the same read succeeds once the fault clears.
func TestUnreadableChildTranscriptIsNotReadAsLost(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	path := transcriptPath(fixture.stateDir, fixture.childID)
	backup := path + ".readable"
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadSessionDelegateStatus(t.Context(), fixture.stateDir, fixture.meta.ID, fixture.meta); err == nil {
		t.Fatal("an unreadable child transcript read as absent")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, path); err != nil {
		t.Fatal(err)
	}
	if row := coldDelegateStatus(t, fixture); !row.Resumable || row.Phase != string(delegatestore.PhaseIdle) {
		t.Fatalf("row after the fault cleared = phase:%s resumable:%t, want idle and resumable", row.Phase, row.Resumable)
	}
}
