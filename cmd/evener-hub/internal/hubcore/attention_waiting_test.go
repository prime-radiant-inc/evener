package hubcore

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

// waitingJob is one managed background shell: non-terminal, non-agent, the
// job case of a wake source.
var waitingJob = []appwire.EvenerJobInfo{{JobID: "job_shell", JobType: "shell", Status: "running"}}

// TestDeriveAttention_WaitingLevel covers the waiting level's whole rule: a
// session whose turn ended (resting idle, or bare awaiting) reads waiting
// while any wake source is armed, every level that outranks waiting keeps its
// own level beside the same sources, and a source that cannot wake the
// session leaves it resting where it was.
func TestDeriveAttention_WaitingLevel(t *testing.T) {
	cases := []struct {
		name string
		live LiveEntry
		want string
	}{
		{"idle with a running job", LiveEntry{Status: appwire.ThreadStatusIdle, RunningJobs: waitingJob}, "waiting"},
		{"idle with an active child", LiveEntry{Status: appwire.ThreadStatusIdle, RunningSubagentStates: map[string]string{"01CHILD": appwire.ThreadStatusActive}}, "waiting"},
		{"idle with an awaiting child", LiveEntry{Status: appwire.ThreadStatusIdle, RunningSubagentStates: map[string]string{"01CHILD": appwire.ThreadStatusAwaiting}}, "waiting"},
		{"idle with a running subagent tally", LiveEntry{Status: appwire.ThreadStatusIdle, Subagents: appwire.SubagentTally{Running: 1}}, "waiting"},
		{"idle with an armed watch", LiveEntry{Status: appwire.ThreadStatusIdle, Watches: []appwire.EvenerWatchInfo{{ID: "watch", Active: true}}}, "waiting"},
		{"idle with a managed background shell", LiveEntry{Status: appwire.ThreadStatusIdle, RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_bg", JobType: "shell", Status: "running", Background: true}}}, "waiting"},
		{"bare awaiting with a running job", LiveEntry{Status: appwire.ThreadStatusAwaiting, RunningJobs: waitingJob}, "waiting"},
		{"active with a running job", LiveEntry{Status: appwire.ThreadStatusActive, RunningJobs: waitingJob}, "working"},
		{"active with an active child", LiveEntry{Status: appwire.ThreadStatusActive, RunningSubagentStates: map[string]string{"01CHILD": appwire.ThreadStatusActive}}, "working"},
		{"active with a running subagent tally", LiveEntry{Status: appwire.ThreadStatusActive, Subagents: appwire.SubagentTally{Running: 1}}, "working"},
		{"active with an armed watch", LiveEntry{Status: appwire.ThreadStatusActive, Watches: []appwire.EvenerWatchInfo{{ID: "watch", Active: true}}}, "working"},
		{"pending question with a running job", LiveEntry{Status: appwire.ThreadStatusAwaiting, PendingAsk: true, RunningJobs: waitingJob}, "needs_you"},
		{"awaited answer with a running job", LiveEntry{Status: appwire.ThreadStatusAwaiting, AwaitingAnswer: true, RunningJobs: waitingJob}, "needs_you"},
		{"pending approval with a running job", LiveEntry{Status: appwire.ThreadStatusAwaiting, PendingEscalation: true, RunningJobs: waitingJob}, "needs_you"},
		{"warning with a running job", LiveEntry{Status: appwire.ThreadStatusWarning, RunningJobs: waitingJob}, "needs_you"},
		{"restart required with a running job", LiveEntry{Status: appwire.ThreadStatusRestartRequired, RunningJobs: waitingJob}, "needs_you"},
		{"errored with a running job", LiveEntry{Status: appwire.ThreadStatusSystemError, RunningJobs: waitingJob}, "error"},
		{"ended with a stale job", LiveEntry{Status: appwire.ThreadStatusClosed, RunningJobs: waitingJob}, "idle"},
		{"notLoaded with a stale job", LiveEntry{Status: appwire.ThreadStatusNotLoaded, RunningJobs: waitingJob}, "idle"},
		{"idle with an idle child only", LiveEntry{Status: appwire.ThreadStatusIdle, RunningSubagentStates: map[string]string{"01CHILD": appwire.ThreadStatusIdle}}, "idle"},
		{"idle with an unknown child state only", LiveEntry{Status: appwire.ThreadStatusIdle, RunningSubagentStates: map[string]string{"01CHILD": ""}}, "idle"},
		{"idle with a listed child but no state", LiveEntry{Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"01CHILD"}}, "idle"},
		{"idle with a spent watch only", LiveEntry{Status: appwire.ThreadStatusIdle, Watches: []appwire.EvenerWatchInfo{{ID: "watch", Active: false}}}, "idle"},
		{"idle with terminal jobs only", LiveEntry{Status: appwire.ThreadStatusIdle, RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_done", JobType: "shell", Status: "completed"}}}, "idle"},
		{"idle with a delegate job only", LiveEntry{Status: appwire.ThreadStatusIdle, RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_dlg", JobType: "delegate", Status: "running"}}}, "idle"},
		{"idle with child watches only", LiveEntry{Status: appwire.ThreadStatusIdle, ChildWatches: map[string][]appwire.EvenerWatchInfo{"01CHILD": {{ID: "watch", Active: true}}}}, "idle"},
		{"idle with no source", LiveEntry{Status: appwire.ThreadStatusIdle}, "idle"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			live := tc.live
			live.SessionID = "01WAIT"
			entries, sum := DeriveAttention(nil, []LiveEntry{live}, nil)
			if got := entries["01WAIT"].Level; got != tc.want {
				t.Fatalf("level = %q, want %q (summary %+v)", got, tc.want, sum)
			}
			wantSummary := appwire.AttentionSummary{}
			switch tc.want {
			case "needs_you":
				wantSummary.NeedsYou = 1
			case "error":
				wantSummary.Error = 1
			case "working":
				wantSummary.Working = 1
			case "waiting":
				wantSummary.Waiting = 1
			}
			if sum != wantSummary {
				t.Fatalf("summary = %+v, want %+v (only the %q count)", sum, wantSummary, tc.want)
			}
		})
	}
}

// TestDeriveAttention_WaitingKeepsNeedsResponse: bare awaiting plus a wake
// source becomes waiting without losing the legacy needs-response rest, so a
// client still sees the row as one whose turn ended asking for a reply.
func TestDeriveAttention_WaitingKeepsNeedsResponse(t *testing.T) {
	live := LiveEntry{SessionID: "01WAIT", Status: appwire.ThreadStatusAwaiting, RunningJobs: waitingJob}
	entries, _ := DeriveAttention(nil, []LiveEntry{live}, nil)
	if e := entries["01WAIT"]; e.Level != "waiting" || !e.NeedsResponse {
		t.Fatalf("entry = %+v, want waiting that keeps NeedsResponse", e)
	}
}

// TestDeriveAttention_WaitingSummaryCounts: one waiting, one working and one
// dead-idle session count once each — Working keeps counting only working,
// and a waiting rest never lands in Working.
func TestDeriveAttention_WaitingSummaryCounts(t *testing.T) {
	live := []LiveEntry{
		{SessionID: "01WAIT", Status: appwire.ThreadStatusIdle, RunningJobs: waitingJob},
		{SessionID: "01WORK", Status: appwire.ThreadStatusActive},
		{SessionID: "01DEAD", Status: appwire.ThreadStatusIdle},
	}
	_, sum := DeriveAttention(nil, live, nil)
	if want := (appwire.AttentionSummary{Working: 1, Waiting: 1}); sum != want {
		t.Fatalf("summary = %+v, want %+v", sum, want)
	}
}

// TestAttentionWatcher_EmitsWaitingTransition: a row whose session arms a
// wake source transitions through evener/attention/changed with the new
// level, and the spent source settles it back to idle the same way.
func TestAttentionWatcher_EmitsWaitingTransition(t *testing.T) {
	var emitted []appwire.AttentionChangedPayload
	w := NewAttentionWatcher(func(p appwire.AttentionChangedPayload) { emitted = append(emitted, p) })
	idle, idleSum := DeriveAttention(nil, []LiveEntry{{SessionID: "01WAIT", Status: appwire.ThreadStatusIdle}}, nil)
	w.Tick(idle, idleSum) // seeds silently
	waiting, waitingSum := DeriveAttention(nil, []LiveEntry{{SessionID: "01WAIT", Status: appwire.ThreadStatusIdle, RunningJobs: waitingJob}}, nil)
	w.Tick(waiting, waitingSum)
	if len(emitted) != 1 || len(emitted[0].Changed) != 1 {
		t.Fatalf("emitted = %+v, want one waiting transition", emitted)
	}
	if change := emitted[0].Changed[0]; change.Level != "waiting" || change.PrevLevel != "idle" {
		t.Fatalf("transition = %+v, want idle to waiting", change)
	}
	if emitted[0].Summary.Waiting != 1 || emitted[0].Summary.Working != 0 {
		t.Fatalf("summary = %+v, want one waiting and no working", emitted[0].Summary)
	}
	w.Tick(idle, idleSum)
	if len(emitted) != 2 || emitted[1].Changed[0].Level != "idle" || emitted[1].Changed[0].PrevLevel != "waiting" {
		t.Fatalf("emitted = %+v, want the return to idle carrying PrevLevel waiting", emitted)
	}
}
