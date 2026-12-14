package hubcore

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

// A whole input can run between probes. The completion changes navigation's
// fingerprint even though both probes see idle; its indexed history must be
// refreshed before that navigation publication, not at the next full rebuild.
func TestRosterCompletionRefreshesIndexedDormancy(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project-test-0123456789")
	const id = "02wMz5Txv2enqVTitaig6F"
	base := time.Unix(1_700_000_000, 0)
	meta := schema.SessionMeta{ID: id, UpdatedAt: base, EnvInfo: schema.EnvironmentInfo{WorkingDir: "/w"}}
	writeMeta(t, project, meta)
	past := closeOnCleanup(t, NewPastIndex(filepath.Join(root, "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeRendezvous(t, dir, rendezvous.Entry{PID: 1001, Address: "127.0.0.1:50001"})
	probe := &runningSubagentProber{result: ProbeResult{SessionID: id, Status: appwire.ThreadStatusIdle, OK: true}}
	roster := NewRoster(dir, probe)
	roster.Refresh()

	readRow := func() TreeNode {
		t.Helper()
		entry, ok := past.Find(id)
		if !ok {
			t.Fatal("session missing from real past index")
		}
		tree := buildTreeAtResolved([]schema.SessionMeta{entry.Row().Meta()}, roster.List(), nil, base.Add(time.Minute))
		if len(tree.Live) != 1 || tree.Live[0].ID != id {
			t.Fatalf("unexpected live tree: %+v", tree.Live)
		}
		return tree.Live[0]
	}
	if !readRow().Dormant {
		t.Fatal("fixture must begin with an indexed never-run session")
	}
	refreshes := 0
	roster.SetOnStatusChange(func(sessionID string) {
		refreshes++
		past.RefreshStatus(sessionID)
	})
	publications := 0
	roster.SetOnChange(func() {
		publications++
		if readRow().Dormant {
			t.Error("completion fingerprint published navigation with stale indexed dormancy")
		}
	})

	meta.AcceptedInputTurns = 1
	meta.TurnCount = 1
	meta.UpdatedAt = base.Add(time.Second)
	writeMeta(t, project, meta)
	probe.result.LastTurnEndedAt = meta.UpdatedAt
	roster.Refresh()
	if publications != 1 {
		t.Fatalf("completion must change the fingerprint once, got %d publications", publications)
	}
	if refreshes != 1 {
		t.Fatalf("completion must refresh indexed history once despite unchanged idle status, got %d", refreshes)
	}
	if readRow().Dormant {
		t.Fatal("completed input still projects as never run")
	}
	entry, _ := past.Find(id)
	if entry.Row().AcceptedInputTurns != 1 || entry.Row().TurnCount != 1 {
		t.Fatalf("index did not consume recorded input and response: %+v", entry.row)
	}
	roster.Refresh()
	if refreshes != 1 || publications != 1 {
		t.Fatalf("unchanged probe repeated work: refreshes=%d publications=%d", refreshes, publications)
	}

	// The automatic name can arrive after the turn has already ended.
	meta.Name = "late-name"
	writeMeta(t, project, meta)
	probe.result.Name = ProbeResultFromThread(appwire.Thread{Name: meta.Name}).Name
	roster.Refresh()
	if got := readRow().Title; got != meta.Name {
		t.Fatalf("idle row title = %q, want %q", got, meta.Name)
	}
	if publications != 2 {
		t.Fatal("a name change must also invalidate live rows absent from the index")
	}
}

func TestRosterOwnershipDoesNotWaitForSessionSearch(t *testing.T) {
	past, id := searchContractIndex(t, "02wMz5Txv2enqVTitaig6F", "indexed prompt")
	dir := t.TempDir()
	writeRendezvous(t, dir, rendezvous.Entry{PID: 1001, Address: "127.0.0.1:50001"})
	probe := &statusProber{sessionID: id, status: appwire.ThreadStatusActive}
	roster := NewRoster(dir, probe)
	roster.SetOnStatusChange(past.RefreshStatus)
	roster.Refresh()

	// Pause the SQLite writer independently of roster publication.
	opening, release := make(chan struct{}), make(chan struct{})
	open := past.openDB
	past.openDB = func(driver, dsn string) (*sql.DB, error) {
		close(opening)
		<-release
		return open(driver, dsn)
	}
	probe.status = appwire.ThreadStatusIdle
	done := make(chan error, 1)
	go func() { done <- roster.RefreshAndWait(t.Context()) }()
	select {
	case <-opening:
		live := roster.List()
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(live) != 1 {
			t.Fatalf("ownership waited for search with %d live sessions", len(live))
		}
		t.Fatalf("ownership waited for a search write after publishing status %v", live[0].Status)
	case err := <-done:
		close(release)
		if err != nil {
			t.Fatal(err)
		}
	}
	if live := roster.List(); len(live) != 1 || live[0].Status != probe.status {
		t.Fatalf("missing the new live state: %+v", live)
	}
}

func TestRosterHistoryRefreshTriggers(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	for _, tc := range []struct {
		name   string
		status string
		ended  time.Time
		want   int
	}{
		{name: "unchanged", status: appwire.ThreadStatusIdle, ended: base},
		{name: "completion", status: appwire.ThreadStatusIdle, ended: base.Add(time.Second), want: 1},
		{name: "status", status: appwire.ThreadStatusActive, ended: base, want: 1},
		{name: "both fire once", status: appwire.ThreadStatusActive, ended: base.Add(time.Second), want: 1},
		{name: "older completion", status: appwire.ThreadStatusIdle, ended: base.Add(-time.Second)},
		{name: "unknown completion", status: appwire.ThreadStatusIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRendezvous(t, dir, rendezvous.Entry{PID: 1001, Address: "127.0.0.1:50001"})
			probe := &runningSubagentProber{result: ProbeResult{SessionID: "02wMz5Txv2enqVTitaig6F", Status: appwire.ThreadStatusIdle, LastTurnEndedAt: base, OK: true}}
			roster := NewRoster(dir, probe)
			calls := 0
			roster.SetOnStatusChange(func(string) { calls++ })
			roster.Refresh()
			if calls != 0 {
				t.Fatal("first discovery must not report a transition")
			}
			probe.result.Status, probe.result.LastTurnEndedAt = tc.status, tc.ended
			roster.Refresh()
			if calls != tc.want {
				t.Fatalf("refresh calls = %d, want %d", calls, tc.want)
			}
			roster.Refresh()
			if calls != tc.want {
				t.Fatal("unchanged subsequent probe repeated history refresh")
			}
		})
	}
}
