package hubcore

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestTreeNodeWakePendingNamesEveryWakeSource pins the row-level wake fact:
// a row carries WakePending while its session's live entry owns anything
// that can wake it — wakeSourceArmed, the one predicate the waiting
// attention level already reads — and never otherwise. The fact is raw,
// beside State: a working session carries it too, so a client derives its
// own resting presentation from the flag without re-deriving the sources.
// The same session's Live row and its project row must agree, because every
// builder resolves live-derived fields through fieldsFor.
func TestTreeNodeWakePendingNamesEveryWakeSource(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	meta := func(id string) schema.SessionMeta {
		return schema.SessionMeta{ID: id, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
			EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}}
	}
	cases := []struct {
		name string
		live LiveEntry
		want bool
	}{
		{"a running job", LiveEntry{Status: appwire.ThreadStatusIdle, RunningJobs: waitingJob}, true},
		{"a managed background shell", LiveEntry{Status: appwire.ThreadStatusIdle, RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_bg", JobType: "shell", Status: "running", Background: true}}}, true},
		{"a running subagent tally", LiveEntry{Status: appwire.ThreadStatusIdle, Subagents: appwire.SubagentTally{Running: 1}}, true},
		{"an ordinary subagent listed with an active state", LiveEntry{Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"01KID"}, RunningSubagentStates: map[string]string{"01KID": appwire.ThreadStatusActive}}, true},
		{"an ordinary subagent listed with an awaiting state", LiveEntry{Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"01KID"}, RunningSubagentStates: map[string]string{"01KID": appwire.ThreadStatusAwaiting}}, true},
		{"an armed watch", LiveEntry{Status: appwire.ThreadStatusIdle, Watches: []appwire.EvenerWatchInfo{{ID: "watch", Active: true}}}, true},
		{"a working session with a running job", LiveEntry{Status: appwire.ThreadStatusActive, RunningJobs: waitingJob}, true},
		{"no wake source", LiveEntry{Status: appwire.ThreadStatusIdle}, false},
		{"a listed child with no state", LiveEntry{Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"01KID"}}, false},
		{"an idle child state", LiveEntry{Status: appwire.ThreadStatusIdle, RunningSubagentStates: map[string]string{"01KID": appwire.ThreadStatusIdle}}, false},
		{"a terminal job", LiveEntry{Status: appwire.ThreadStatusIdle, RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_done", JobType: "shell", Status: "completed"}}}, false},
		{"a delegate job", LiveEntry{Status: appwire.ThreadStatusIdle, RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_dlg", JobType: "delegate", Status: "running"}}}, false},
		{"a spent watch", LiveEntry{Status: appwire.ThreadStatusIdle, Watches: []appwire.EvenerWatchInfo{{ID: "watch", Active: false}}}, false},
		{"only a child's watches", LiveEntry{Status: appwire.ThreadStatusIdle, ChildWatches: map[string][]appwire.EvenerWatchInfo{"01KID": {{ID: "watch", Active: true}}}}, false},
	}
	var metas []schema.SessionMeta
	entries := make([]LiveEntry, 0, len(cases))
	for index, tc := range cases {
		entry := tc.live
		entry.SessionID = sessionIDForWakeCase(index)
		entries = append(entries, entry)
		metas = append(metas, meta(entry.SessionID))
	}
	// An ended session (meta, no live entry) rests for good: no live entry,
	// so no source, so no wake fact.
	ended := meta("01ENDED")
	metas = append(metas, ended)

	tree := buildTreeAtResolved(metas, entries, nil, now)
	liveRows := map[string]TreeNode{}
	for _, row := range tree.Live {
		liveRows[row.ID] = row
	}
	if len(tree.Projects) != 1 {
		t.Fatalf("projects = %d, want the one working dir every case shares", len(tree.Projects))
	}
	projectRows := map[string]TreeNode{}
	for _, row := range allSessions(tree.Projects[0]) {
		projectRows[row.ID] = row
	}
	for index, tc := range cases {
		id := sessionIDForWakeCase(index)
		t.Run(tc.name, func(t *testing.T) {
			live, inLive := liveRows[id]
			if !inLive {
				t.Fatalf("session %s has no Live row", id)
			}
			if live.WakePending != tc.want {
				t.Errorf("Live row wake_pending = %v, want %v", live.WakePending, tc.want)
			}
			project, inProject := projectRows[id]
			if !inProject {
				t.Fatalf("session %s has no project row", id)
			}
			if project.WakePending != tc.want {
				t.Errorf("project row wake_pending = %v, want %v (Live row says %v)", project.WakePending, tc.want, live.WakePending)
			}
		})
	}
	if ended, still := liveRows["01ENDED"]; still {
		t.Fatalf("an ended session has a Live row: %+v", ended)
	}
	if row, listed := projectRows["01ENDED"]; !listed || row.WakePending {
		t.Fatalf("ended session row = %+v (listed %v), want a project row without the wake fact", row, listed)
	}
}

// sessionIDForWakeCase gives every case a distinct, readable session ID so a
// failure names the row it is about.
func sessionIDForWakeCase(index int) string {
	return "01WAKE" + string(rune('A'+index))
}
