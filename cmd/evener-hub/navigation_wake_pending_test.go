package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
)

// wakePendingRows projects one live entry per wake source through the whole
// pipeline — live entry, tree, projection, wire — and returns the Live rows
// by session ID, after proving the section passes the hub's own schema.
func wakePendingRows(t *testing.T, live []hubcore.LiveEntry, now time.Time) map[string]hubapi.NavigationSessionSummary {
	t.Helper()
	metas := make([]schema.SessionMeta, 0, len(live))
	liveIDs := map[string]bool{}
	for _, entry := range live {
		liveIDs[entry.SessionID] = true
		metas = append(metas, schema.SessionMeta{ID: entry.SessionID, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}})
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Revision: 1, Tree: buildTreeAtResolved(metas, live, nil, now), Live: liveIDs})
	if err != nil {
		t.Fatal(err)
	}
	key := navigationResourceKey{Kind: navigationResourceLive, Limit: 50, Generation: "generation", Revision: 1}
	section := projection.LivePage(0, 50)
	snapshot, err := normalizeNavigationResource(key, section)
	if err != nil {
		t.Fatalf("live section rejected by the hub schema: %v", err)
	}
	if err := validateNavigationResourceSnapshot(key, "generation", 1, snapshot); err != nil {
		t.Fatalf("live section rejected by the hub schema: %v", err)
	}
	rows := map[string]hubapi.NavigationSessionSummary{}
	for _, row := range section.Sessions {
		rows[row.SessionID] = row
	}
	if len(rows) != len(live) {
		t.Fatalf("rows = %d, want one per live entry (%d)", len(rows), len(live))
	}
	return rows
}

// TestNavigationRowsCarryWakePending: the wire row carries the session's wake
// fact for every wake source — a running job, the subagent tally, an ordinary
// subagent represented only by RunningSubagentIDs/RunningSubagentStates, and
// an armed watch — beside its real State, so a working session carries it
// too. A row that owns nothing that can wake it omits the field, so an older
// client's row is byte-identical to what this hub produced before the field.
func TestNavigationRowsCarryWakePending(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	entry := func(id string, e hubcore.LiveEntry) hubcore.LiveEntry {
		e.SessionID = id
		if e.Status == "" {
			e.Status = appwire.ThreadStatusIdle
		}
		return e
	}
	runningJob := hubcore.LiveEntry{RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_shell", JobType: "shell", Status: "running"}}}
	rows := wakePendingRows(t, []hubcore.LiveEntry{
		entry("01JOB", runningJob),
		entry("01TALLY", hubcore.LiveEntry{Subagents: appwire.SubagentTally{Running: 1}}),
		entry("01CHILD", hubcore.LiveEntry{RunningSubagentIDs: []string{"01KID"}, RunningSubagentStates: map[string]string{"01KID": appwire.ThreadStatusActive}}),
		entry("01WATCH", hubcore.LiveEntry{Watches: []appwire.EvenerWatchInfo{{ID: "watch", Active: true}}}),
		entry("01WORKING", hubcore.LiveEntry{Status: appwire.ThreadStatusActive, RunningJobs: runningJob.RunningJobs}),
		entry("01QUIET", hubcore.LiveEntry{}),
		entry("01SPENT", hubcore.LiveEntry{Watches: []appwire.EvenerWatchInfo{{ID: "watch", Active: false}}}),
	}, now)
	for id, want := range map[string]bool{
		"01JOB":     true,
		"01TALLY":   true,
		"01CHILD":   true,
		"01WATCH":   true,
		"01WORKING": true,
		"01QUIET":   false,
		"01SPENT":   false,
	} {
		row, listed := rows[id]
		if !listed {
			t.Fatalf("session %s has no row", id)
		}
		if row.WakePending != want {
			t.Errorf("%s wake_pending = %v, want %v", id, row.WakePending, want)
		}
		raw, carried := navigationSummaryJSONFields(t, row)["wake_pending"]
		if want {
			if string(raw) != "true" {
				t.Errorf("%s wake_pending on the wire = %s, want true", id, raw)
			}
		} else if carried {
			t.Errorf("%s carries wake_pending %s on the wire, want the field omitted", id, raw)
		}
	}
}

// TestNavigationSessionDecodesRowsWithoutWakePending: the field is additive.
// A row an older hub produced — the same JSON this hub emitted before the
// field — still passes the hub's strict schema and decodes with the fact
// clear, and a row that carries it decodes it.
func TestNavigationSessionDecodesRowsWithoutWakePending(t *testing.T) {
	key := navigationResourceKey{Kind: navigationResourceLive}
	older := navigationSchemaSession("local:01OLD", "01OLD")
	raw, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, carried := fields["wake_pending"]; carried {
		t.Fatalf("a row without the fact carries wake_pending: %s", raw)
	}
	entity := hubapi.NavigationEntityRecord{Key: navigationEntityKey(key, "session", "01OLD"), Kind: "session", Value: raw}
	if _, _, err := validateNavigationEntity(key, nil, entity); err != nil {
		t.Fatalf("an older hub's row was refused: %v", err)
	}
	var decoded hubapi.NavigationSessionSummary
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.WakePending {
		t.Fatalf("a row without the fact decodes wake_pending = %v", decoded.WakePending)
	}

	armed := navigationSchemaSession("local:01ARMED", "01ARMED")
	armed.WakePending = true
	raw, err = json.Marshal(armed)
	if err != nil {
		t.Fatal(err)
	}
	entity = hubapi.NavigationEntityRecord{Key: navigationEntityKey(key, "session", "01ARMED"), Kind: "session", Value: raw}
	if _, _, err := validateNavigationEntity(key, nil, entity); err != nil {
		t.Fatalf("a row carrying the fact was refused: %v", err)
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.WakePending {
		t.Fatalf("a row carrying the fact decodes wake_pending = %v, want true", decoded.WakePending)
	}
}

// TestNavigationLivePageRanksWaitingWithWorking: a waiting row is in flight,
// so the hub's Live page order puts it on the same early page as the working
// rows. An older waiting session must not fall behind a newer idle one onto a
// later page.
func TestNavigationLivePageRanksWaitingWithWorking(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	meta := func(id string, updated time.Time) schema.SessionMeta {
		return schema.SessionMeta{
			ID:        id,
			CreatedAt: updated.Add(-time.Hour),
			UpdatedAt: updated,
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/projects/evener"},
		}
	}
	live := []hubcore.LiveEntry{
		{PID: 1, SessionID: "01WORK", Status: appwire.ThreadStatusActive},
		{PID: 2, SessionID: "01WAIT", Status: appwire.ThreadStatusIdle,
			RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_shell", JobType: "shell", Status: "running"}}},
		{PID: 3, SessionID: "01IDLE", Status: appwire.ThreadStatusIdle},
	}
	metas := []schema.SessionMeta{
		meta("01WAIT", now.Add(-4*time.Hour)),
		meta("01WORK", now.Add(-time.Hour)),
		meta("01IDLE", now.Add(-30*time.Minute)),
	}
	liveIDs := map[string]bool{}
	for _, entry := range live {
		liveIDs[entry.SessionID] = true
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation", Revision: 1,
		Tree: buildTreeAtResolved(metas, live, nil, now), Live: liveIDs,
	})
	if err != nil {
		t.Fatal(err)
	}
	first := projection.LivePage(0, 2)
	got := make([]string, 0, len(first.Sessions))
	for _, row := range first.Sessions {
		got = append(got, row.SessionID)
	}
	if strings.Join(got, ",") != "01WORK,01WAIT" {
		t.Fatalf("first Live page = %v, want [01WORK 01WAIT]", got)
	}
	second := projection.LivePage(2, 2)
	if len(second.Sessions) != 1 || second.Sessions[0].SessionID != "01IDLE" {
		t.Fatalf("second Live page = %+v, want only 01IDLE", second.Sessions)
	}
}
