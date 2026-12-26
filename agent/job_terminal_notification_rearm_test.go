package agent

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// Restore re-arms only records that ended with a terminal status and carry the
// terminal generation the notification is keyed by. The records here are folded
// from journal events, so they have the shape the store hands to restore: a
// journal written before terminal generations existed folds to a terminal
// record with no generation, and a finish that names no end folds to a
// non-terminal record that still carries one.
func TestRearmTerminalNotificationDecisionSkipsRecordsWithoutATerminalEndAndGeneration(t *testing.T) {
	t.Parallel()
	const sessionID = "sess_1"
	at := time.Unix(1, 0).UTC()
	started := jobstore.Event{Kind: jobstore.EventJobStarted, Seq: 1, TS: at, JobID: "job_1", Type: jobstore.JobShell}
	finish := func(status jobstore.Status, terminalGen string) jobstore.Event {
		return jobstore.Event{Kind: jobstore.EventJobFinished, Seq: 2, TS: at, JobID: "job_1", Status: status, TerminalGen: terminalGen}
	}
	tests := []struct {
		name   string
		finish jobstore.Event
	}{
		{"terminal status without a generation", finish(jobstore.StatusCompleted, "")},
		{"generation without a terminal status", finish(jobstore.StatusRunning, "gen_1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := jobstore.ApplyJob(jobstore.ApplyJob(nil, started), tt.finish)
			if rec.NotifyState != jobstore.NotifyNotArmed {
				t.Fatalf("folded NotifyState = %q, want not_armed so only the guards under test can refuse", rec.NotifyState)
			}
			rearm, appendEvent := rearmTerminalNotificationDecision(rec, sessionID)
			if rearm || appendEvent {
				t.Fatalf("rearmTerminalNotificationDecision = (%v, %v), want (false, false)", rearm, appendEvent)
			}
		})
	}
}
