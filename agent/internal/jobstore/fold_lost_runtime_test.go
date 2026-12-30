package jobstore

import (
	"slices"
	"testing"
	"time"
)

// runtime_lost says that nobody saw the end. The end that was seen is the job's
// end, wherever the journal's numbers put it.
func TestFoldTakesTheEndThatWasSeen(t *testing.T) {
	started, ended := time.Unix(1, 0).UTC(), time.Unix(3, 0).UTC()
	code := 0
	start := Event{Kind: EventJobStarted, Seq: 1, JobID: "job", Type: JobShell, StartedAt: &started}
	lost := Reconcile(map[string]*JobRecord{"job": {JobID: "job", Status: StatusRunning}}, nil, time.Unix(2, 0).UTC())[0]
	lostNotice := Event{Kind: EventJobNotificationPending, JobID: "job", TerminalGen: lost.TerminalGen}
	seen := Event{Kind: EventJobFinished, JobID: "job", Status: StatusCompleted, Reason: "exit_zero", ExitCode: &code, EndedAt: &ended, OutputBytes: 7, TerminalGen: "seen"}
	seenNotice := Event{Kind: EventJobNotificationPending, JobID: "job", TerminalGen: "seen"}
	number := func(seq int64, e Event) Event { e.Seq = seq; return e }

	for _, test := range []struct {
		name   string
		events []Event
		notify NotifyState
	}{
		{"after the lost one", []Event{start, number(2, lost), number(3, lostNotice), number(4, seen)}, NotifyNotArmed},
		{"with its notice", []Event{start, number(2, lost), number(3, lostNotice), number(4, seen), number(5, seenNotice)}, NotifyPending},
		{"with a repeated number", []Event{start, number(2, lost), number(3, lostNotice), number(2, seen), number(3, seenNotice)}, NotifyPending},
		{"with a lower number", []Event{start, number(4, lost), number(5, lostNotice), number(2, seen), number(3, seenNotice)}, NotifyPending},
	} {
		t.Run(test.name, func(t *testing.T) {
			for name, record := range map[string]*JobRecord{
				"whole journal": Fold(test.events)["job"],
				"in file order": foldOrderedEvents(slices.Clone(test.events))["job"],
			} {
				if record.Status != StatusCompleted || record.Reason != "exit_zero" || record.ExitCode == nil || *record.ExitCode != 0 ||
					record.OutputBytes != 7 || !record.EndedAt.Equal(ended) || record.TerminalGen != "seen" {
					t.Errorf("%s: record = %+v, want the end that was seen", name, record)
				}
				if record.NotifyState != test.notify {
					t.Errorf("%s: notice is %q, want %q", name, record.NotifyState, test.notify)
				}
			}
		})
	}
}

func TestFoldKeepsTheEndThatWasSeen(t *testing.T) {
	first := Event{Kind: EventJobFinished, Seq: 2, JobID: "job", Status: StatusStopped, Reason: "cancelled", TerminalGen: "first"}
	for name, later := range map[string]Event{
		"a second end":     {Kind: EventJobFinished, Seq: 3, JobID: "job", Status: StatusCompleted, Reason: "exit_zero", TerminalGen: "second"},
		"a lost one":       Reconcile(map[string]*JobRecord{"job": {JobID: "job", Status: StatusRunning}}, nil, time.Unix(2, 0).UTC())[0],
		"an end of no use": {Kind: EventJobFinished, Seq: 3, JobID: "job", Status: StatusRunning, TerminalGen: "second"},
	} {
		t.Run(name, func(t *testing.T) {
			later.Seq = 3
			start := Event{Kind: EventJobStarted, Seq: 1, JobID: "job", Type: JobShell}
			if record := Fold([]Event{start, first, later})["job"]; record.TerminalGen != "first" || record.Status != StatusStopped {
				t.Fatalf("record = %+v, want the first end", record)
			}
		})
	}
	lost := Reconcile(map[string]*JobRecord{"job": {JobID: "job", Status: StatusRunning}}, nil, time.Unix(2, 0).UTC())[0]
	unfinished := Event{Kind: EventJobFinished, JobID: "job", Status: StatusRunning, TerminalGen: "second"}
	if record := foldOrderedEvents([]Event{lost, unfinished})["job"]; record.TerminalGen != lost.TerminalGen || record.Status != StatusStopped {
		t.Fatalf("record = %+v, want the lost end over one that names no end", record)
	}
}
