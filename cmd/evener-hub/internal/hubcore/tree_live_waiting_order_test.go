package hubcore

import (
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestLiveTierRanksWaitingWithWorking pins the hub's Live order for a waiting
// rest: a session whose turn ended with an armed wake source pages alongside
// the working sessions instead of falling into the idle tail. The waiting row
// here is older than the idle row, so only the rank can put it first.
func TestLiveTierRanksWaitingWithWorking(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	meta := func(id string, updated time.Time) schema.SessionMeta {
		return schema.SessionMeta{
			ID:        id,
			UpdatedAt: updated,
			CreatedAt: updated.Add(-time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/projects/evener"},
		}
	}
	waiting := LiveEntry{
		PID: 2, SessionID: "01WAIT", Status: appwire.ThreadStatusIdle,
		RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_shell", JobType: "shell", Status: "running"}},
	}
	metas := []schema.SessionMeta{
		meta("01WAIT", now.Add(-4*time.Hour)),
		meta("01WORK", now.Add(-1*time.Hour)),
		meta("01WARN", now.Add(-2*time.Hour)),
		meta("01IDLE", now.Add(-30*time.Minute)),
		meta("01AWAIT", now.Add(-3*time.Hour)),
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "01WORK", Status: appwire.ThreadStatusActive},
		waiting,
		{PID: 3, SessionID: "01WARN", Status: appwire.ThreadStatusWarning},
		{PID: 4, SessionID: "01IDLE", Status: appwire.ThreadStatusIdle},
		{PID: 5, SessionID: "01AWAIT", Status: appwire.ThreadStatusAwaiting},
	}

	tree := buildTreeAtResolved(metas, live, nil, now)
	got := make([]string, 0, len(tree.Live))
	for _, node := range tree.Live {
		got = append(got, node.ID)
	}
	// Working rows share the top rank among non-needs-you rows (newest
	// activity first); warning, then the idle/awaiting rest, follow.
	want := []string{"01WORK", "01WAIT", "01WARN", "01IDLE", "01AWAIT"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Live order = %v, want %v", got, want)
	}
}
