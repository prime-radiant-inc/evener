package retirement

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testperm"
)

func coldJournalPath(t *testing.T, stateDir, sessionID string) string {
	t.Helper()
	dir := schema.SessionWorkDir(stateDir, sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "jobs.jsonl")
}

// TestRetirementColdEvidenceValidatesRestoreCriticalStores proves a cold
// member's retirement evidence rejects the same malformed durable stores its
// next restore would fail on. The cold path folds the job journal, but a
// restore also opens the client-mutation snapshot and the task store, so a
// corrupt one must block retirement here rather than fail the later restore.
func TestRetirementColdEvidenceValidatesRestoreCriticalStores(t *testing.T) {
	t.Parallel()
	const (
		sessionID  = "cold-restore-critical"
		delegateID = "dlg_cold_restore_critical"
	)
	withJournal := func(t *testing.T) string {
		t.Helper()
		stateDir := t.TempDir()
		if err := os.WriteFile(coldJournalPath(t, stateDir, sessionID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return stateDir
	}
	corrupt := func(t *testing.T, stateDir, rel string) {
		t.Helper()
		path := filepath.Join(stateDir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{not valid json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("healthy cold member passes", func(t *testing.T) {
		blockers, err := ColdEvidence(withJournal(t), sessionID, delegateID)
		if err != nil {
			t.Fatalf("ColdEvidence rejected a healthy cold member: %v", err)
		}
		if len(blockers) != 0 {
			t.Fatalf("blockers = %+v, want none", blockers)
		}
	})

	for _, tc := range []struct {
		name string
		rel  string
	}{
		{"client mutation snapshot", mutationstore.FilePath("", sessionID)},
		{"task store", filepath.Join("tasks", sessionID+".json")},
	} {
		t.Run("malformed "+tc.name+" blocks", func(t *testing.T) {
			stateDir := withJournal(t)
			corrupt(t, stateDir, tc.rel)
			blockers, err := ColdEvidence(stateDir, sessionID, delegateID)
			if err == nil {
				t.Fatalf("ColdEvidence accepted a malformed %s: blockers=%+v", tc.name, blockers)
			}
			if !slices.Contains(blockers, Blocker{Category: "unsupported", SessionID: sessionID, DelegateID: delegateID}) {
				t.Fatalf("blockers = %+v, want an unsupported blocker for %s/%s", blockers, sessionID, delegateID)
			}
		})
	}
}

// A missing cold journal is empty only if the member never materialized a
// job manager. The output directory proves it once had a journal.
func TestRetirementColdEvidenceMissingJobJournalIsEligible(t *testing.T) {
	const (
		sessionID  = "cold-missing-journal"
		delegateID = "dlg_cold_missing_journal"
	)
	unsupported := Blocker{Category: "unsupported", SessionID: sessionID, DelegateID: delegateID}
	requireUnsupported := func(t *testing.T, stateDir string) {
		t.Helper()
		blockers, err := ColdEvidence(stateDir, sessionID, delegateID)
		if err == nil || !slices.Contains(blockers, unsupported) {
			t.Fatalf("ColdEvidence = %+v, %v; want %v and an error", blockers, err, unsupported)
		}
	}
	t.Run("no journal is eligible", func(t *testing.T) {
		stateDir := t.TempDir()
		blockers, err := ColdEvidence(stateDir, sessionID, delegateID)
		if err != nil {
			t.Fatalf("ColdEvidence rejected a cold member with no job journal: %v", err)
		}
		if len(blockers) != 0 {
			t.Fatalf("blockers = %+v, want none for a member that never ran a job", blockers)
		}
		if _, err := os.Stat(schema.SessionWorkDir(stateDir, sessionID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat work directory after read = %v, want no directory", err)
		}
	})

	t.Run("non-terminal job still blocks", func(t *testing.T) {
		stateDir := t.TempDir()
		store, err := jobstore.OpenNoSync(coldJournalPath(t, stateDir, sessionID))
		if err != nil {
			t.Fatalf("open job journal: %v", err)
		}
		defer store.Close()
		if err := store.Append(jobstore.Event{
			Kind:           jobstore.EventJobStarted,
			JobID:          "job_cold_missing_journal",
			OwnerSessionID: sessionID,
			Status:         jobstore.StatusRunning,
		}); err != nil {
			t.Fatalf("append job_started: %v", err)
		}
		blockers, err := ColdEvidence(stateDir, sessionID, delegateID)
		if err != nil {
			t.Fatalf("ColdEvidence failed on a real journal: %v", err)
		}
		if !slices.Contains(blockers, Blocker{Category: "job", SessionID: sessionID, DelegateID: delegateID}) {
			t.Fatalf("blockers = %+v, want a job blocker for the member's non-terminal job", blockers)
		}
		if slices.Contains(blockers, unsupported) {
			t.Fatalf("blockers = %+v, want no unsupported blocker for a decodable journal", blockers)
		}
	})

	t.Run("malformed journal is still unsupported", func(t *testing.T) {
		stateDir := t.TempDir()
		// A newline-terminated invalid record is durable corruption, not an
		// in-flight append the scanner is allowed to tolerate.
		if err := os.WriteFile(coldJournalPath(t, stateDir, sessionID), []byte("{not valid json}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		requireUnsupported(t, stateDir)
	})

	t.Run("unreadable journal is still unsupported", func(t *testing.T) {
		testperm.RequireUnreadablePathEnforced(t)
		stateDir := t.TempDir()
		path := coldJournalPath(t, stateDir, sessionID)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// Without search permission the journal cannot be stat'ed at all: this is
		// a permission failure, not an absent journal, and must stay unsupported.
		journalDir := filepath.Dir(path)
		if err := os.Chmod(journalDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(journalDir, 0o755) })
		requireUnsupported(t, stateDir)
	})

	t.Run("journal lost after materializing is still unsupported", func(t *testing.T) {
		stateDir := t.TempDir()
		journalDir := schema.SessionWorkDir(stateDir, sessionID)
		if err := os.MkdirAll(filepath.Join(journalDir, "jobs"), 0o755); err != nil {
			t.Fatal(err)
		}
		requireUnsupported(t, stateDir)
	})
}

// TestRetirementNonBlockingJournalPendingBoundedRead pins the bounded journal
// read itself: it sees only this session's complete Pending records, and an
// empty, incomplete or oversized journal contributes no evidence, keeping the
// retire's wait.
func TestRetirementNonBlockingJournalPendingBoundedRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	if BoundedPendingNotification(dir, sessionID) {
		t.Fatal("missing journal reported evidence")
	}
	if pending, err := PendingNotification(dir, sessionID); pending || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("required missing journal = %t, %v", pending, err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if BoundedPendingNotification(dir, sessionID) {
		t.Fatal("empty journal reported evidence")
	}

	store, err := jobstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	startedAt := now
	for _, event := range []jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: now, JobID: "job-bounded", Type: jobstore.JobShell, OwnerSessionID: sessionID, StartedAt: &startedAt},
		{Kind: jobstore.EventJobFinished, TS: now, JobID: "job-bounded", Status: jobstore.StatusCompleted, TerminalGen: "gen-bounded"},
		{Kind: jobstore.EventJobNotificationPending, TS: now, JobID: "job-bounded", TerminalGen: "gen-bounded"},
	} {
		if err := store.Append(event); err != nil {
			t.Fatalf("append journal event %s: %v", event.Kind, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if !BoundedPendingNotification(dir, sessionID) {
		t.Fatal("journal-only Pending record was not read")
	}
	if BoundedPendingNotification(dir, "another-session") {
		t.Fatal("another session's Pending record counted as evidence")
	}

	complete, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	torn := slices.Concat(complete, []byte(`{"kind":"job_notification_delivered","job_id":"job-bounded","terminal_generation":"gen-bounded"`))
	if err := os.WriteFile(path, torn, 0o644); err != nil {
		t.Fatal(err)
	}
	if BoundedPendingNotification(dir, sessionID) {
		t.Fatal("an incomplete trailing line was read as a settled journal")
	}
	if pending, err := PendingNotification(dir, sessionID); pending || err == nil {
		t.Fatalf("required torn journal = %t, %v", pending, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, torn) {
		t.Fatalf("evidence read changed torn journal: %q, %v", got, err)
	}

	// Pad a valid journal with JSON whitespace so only its size changes.
	oversized := append(bytes.Repeat([]byte(" "), boundedJournalMaxBytes+1-len(complete)), complete...)
	if err := os.WriteFile(path, oversized[1:], 0o644); err != nil {
		t.Fatal(err)
	}
	if !BoundedPendingNotification(dir, sessionID) {
		t.Fatal("pending record at the byte limit was not read")
	}
	if err := os.WriteFile(path, oversized, 0o644); err != nil {
		t.Fatal(err)
	}
	if BoundedPendingNotification(dir, sessionID) {
		t.Fatal("an oversized journal reported evidence")
	}
	if pending, err := PendingNotification(dir, sessionID); !pending || err != nil {
		t.Fatalf("required oversized journal = %t, %v", pending, err)
	}
}
