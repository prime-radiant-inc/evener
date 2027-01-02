package retirement

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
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

func TestColdDelegateTimerEvidence(t *testing.T) {
	const sessionID = "cold-timer"
	now := time.Now()
	for _, tc := range []struct {
		name       string
		registered time.Time
		blocked    bool
	}{
		{"elapsed", now.Add(-time.Hour), false},
		{"future", now, true},
		{"unknown", time.Time{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := jobstore.OpenNoSync(coldJournalPath(t, dir, sessionID))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := store.Append(jobstore.Event{
				Kind: jobstore.EventWatchRegistered, TS: tc.registered, WatchID: "watch_timer",
				Watch: &jobstore.WatchEvent{
					Generation: "gen", OwnerSessionID: sessionID, VisibleSessionID: sessionID,
					Target: "self", ConfigHash: "timer",
					Config: &jobstore.WatchConfigSnapshot{Target: "self", Source: "self", AfterSeconds: 600},
				},
			}); err != nil {
				t.Fatal(err)
			}
			blockers, err := ColdEvidence(dir, sessionID, "dlg_timer")
			var want []Blocker
			if tc.blocked {
				want = []Blocker{{Category: "watch", SessionID: sessionID, DelegateID: "dlg_timer"}}
			}
			if err != nil || !slices.Equal(blockers, want) {
				t.Fatalf("cold timer: %+v %v, want watch blocker=%t", blockers, err, tc.blocked)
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

// The wait pre-check needs one positive source. Diagnostics include every
// readable source and a caution if the manager's counters were unavailable.
func TestRetirementNonBlockingJournalPendingBoundedRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	idle := JobObservation{Dir: dir}
	active := JobObservation{Dir: dir, Running: true, WatchPending: true}
	busy := JobObservation{Dir: dir, Busy: true}
	job := Blocker{Category: "job", SessionID: sessionID}
	watch := Blocker{Category: "watch", SessionID: sessionID}
	notification := Blocker{Category: "notification", SessionID: sessionID}
	unsupported := Blocker{Category: "unsupported", SessionID: sessionID}
	if got := idle.NonBlockingEvidence(sessionID, false); got != nil {
		t.Fatalf("missing journal reported evidence: %+v", got)
	}
	if got, err := active.Evidence(sessionID); !errors.Is(err, os.ErrNotExist) || !slices.Equal(got, []Blocker{job, watch, unsupported}) {
		t.Fatalf("required missing journal = %+v, %v", got, err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := idle.Evidence(sessionID); got != nil || err != nil {
		t.Fatalf("empty journal = %+v, %v", got, err)
	}
	if got := busy.NonBlockingEvidence(sessionID, false); got != nil {
		t.Fatalf("busy manager skipped the wait: %+v", got)
	}
	if got := busy.NonBlockingEvidence(sessionID, true); !slices.Equal(got, []Blocker{job}) {
		t.Fatalf("busy manager diagnostic = %+v", got)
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
	if got := busy.NonBlockingEvidence(sessionID, false); !slices.Equal(got, []Blocker{notification}) {
		t.Fatalf("busy manager pre-check missed journal evidence: %+v", got)
	}
	if got := busy.NonBlockingEvidence(sessionID, true); !slices.Equal(got, []Blocker{job, notification}) {
		t.Fatalf("busy manager diagnostic with pending journal = %+v", got)
	}
	if got := active.NonBlockingEvidence(sessionID, false); !slices.Equal(got, []Blocker{job, watch}) {
		t.Fatalf("pre-check scanned past live blockers: %+v", got)
	}
	if got := active.NonBlockingEvidence(sessionID, true); !slices.Equal(got, []Blocker{job, watch, notification}) {
		t.Fatalf("active manager diagnostic = %+v", got)
	}
	if got, err := active.Evidence(sessionID); err != nil || !slices.Equal(got, []Blocker{job, watch, notification}) {
		t.Fatalf("active manager evidence = %+v, %v", got, err)
	}
	if idle.NonBlockingEvidence("another-session", false) != nil {
		t.Fatal("another session's Pending record counted as evidence")
	}
	child := JobObservation{Dir: dir, ChildCompletions: []delivery.AwaitedNotificationKey{{JobID: "job-bounded", TerminalGen: "other-generation"}}}
	if got, err := child.Evidence(sessionID); err != nil || !slices.Equal(got, []Blocker{notification}) {
		t.Fatalf("unrecoverable child notice = %+v, %v", got, err)
	}
	child.ChildCompletions[0].TerminalGen = "gen-bounded"
	if got, err := child.Evidence(sessionID); err != nil || got != nil {
		t.Fatalf("recoverable child notice = %+v, %v", got, err)
	}

	complete, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	torn := slices.Concat(complete, []byte(`{"kind":"job_notification_delivered","job_id":"job-bounded","terminal_generation":"gen-bounded"`))
	if err := os.WriteFile(path, torn, 0o644); err != nil {
		t.Fatal(err)
	}
	if idle.NonBlockingEvidence(sessionID, true) != nil {
		t.Fatal("an incomplete trailing line was read as a settled journal")
	}
	if got, err := idle.Evidence(sessionID); err == nil || !slices.Equal(got, []Blocker{unsupported}) {
		t.Fatalf("required torn journal = %+v, %v", got, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, torn) {
		t.Fatalf("evidence read changed torn journal: %q, %v", got, err)
	}

	// Pad a valid journal with JSON whitespace so only its size changes.
	oversized := append(bytes.Repeat([]byte(" "), boundedJournalMaxBytes+1-len(complete)), complete...)
	if err := os.WriteFile(path, oversized[1:], 0o644); err != nil {
		t.Fatal(err)
	}
	if got := idle.NonBlockingEvidence(sessionID, false); !slices.Equal(got, []Blocker{notification}) {
		t.Fatalf("pending record at the byte limit = %+v", got)
	}
	if err := os.WriteFile(path, oversized, 0o644); err != nil {
		t.Fatal(err)
	}
	if idle.NonBlockingEvidence(sessionID, false) != nil {
		t.Fatal("an oversized journal reported evidence")
	}
	if got, err := idle.Evidence(sessionID); err != nil || !slices.Equal(got, []Blocker{notification}) {
		t.Fatalf("required oversized journal = %+v, %v", got, err)
	}
}
