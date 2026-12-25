package hubcore

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

// pidProber answers only the PIDs it marks live, so a scan can mix a crashed
// predecessor with its replacement without starting real daemons.
type pidProber struct {
	sessionID string
	livePIDs  map[int]bool
	mismatch  map[int]bool
}

func (p pidProber) Probe(entry rendezvous.Entry) ProbeResult {
	if p.mismatch[entry.PID] {
		return ProbeResult{SessionID: p.sessionID, Status: appwire.ThreadStatusRestartRequired, ProtocolMismatch: true, OK: true}
	}
	if p.livePIDs[entry.PID] {
		return ProbeResult{SessionID: p.sessionID, Status: "idle", OK: true}
	}
	return ProbeResult{}
}

func rendezvousPath(dir string, pid int) string {
	return filepath.Join(dir, strconv.Itoa(pid)+".json")
}

func deadEntry(sessionID string, pid int, startedAt time.Time) rendezvous.Entry {
	return rendezvous.Entry{
		PID:       pid,
		SessionID: sessionID,
		ThreadID:  sessionID,
		Protocol:  appwire.ProtocolVersion,
		Endpoint:  "ws://daemon/rpc",
		StartedAt: startedAt,
	}
}

// A crashed predecessor stays visible while nothing replaced it, and its file
// is not reclaimed: an unrecovered crash is the operator's signal.
func TestRosterRefreshKeepsUnrecoveredCrashedEntry(t *testing.T) {
	dir := t.TempDir()
	crashed := deadEntry("01CRASHED", 100, time.Now().Add(-time.Minute).UTC())
	writeRendezvous(t, dir, crashed)

	r := NewRoster(dir, pidProber{sessionID: "01CRASHED"})
	r.SetProcessIdentity(func(rendezvous.Entry) ProcessIdentity { return ProcessNotOwner })
	r.Refresh()

	got, ok := r.Find("01CRASHED")
	if !ok || !got.Crashed || got.PID != crashed.PID {
		t.Fatalf("Find(01CRASHED) = %+v, ok=%v, want the crashed predecessor", got, ok)
	}
	if _, err := os.Stat(rendezvousPath(dir, crashed.PID)); err != nil {
		t.Fatalf("unrecovered crash file was reclaimed: %v", err)
	}
}

// A live replacement supersedes the crashed predecessor: the roster drops the
// dead PID and unlinks its file, so retiring the replacement cleanly cannot
// resurface the old crash as an error.
func TestRosterRefreshReclaimsSupersededCrashedEntry(t *testing.T) {
	dir := t.TempDir()
	crashed := deadEntry("01S", 100, time.Now().Add(-time.Minute).UTC())
	writeRendezvous(t, dir, crashed)

	r := NewRoster(dir, pidProber{sessionID: "01S"})
	r.SetProcessIdentity(func(rendezvous.Entry) ProcessIdentity { return ProcessNotOwner })
	r.Refresh()

	if got, ok := r.Find("01S"); !ok || !got.Crashed {
		t.Fatalf("Find(01S) = %+v, ok=%v, want the crashed predecessor first", got, ok)
	}

	replacement := deadEntry("01S", 200, time.Now().UTC())
	writeRendezvous(t, dir, replacement)
	r.prober = pidProber{sessionID: "01S", livePIDs: map[int]bool{replacement.PID: true}}
	r.Refresh()

	if _, err := os.Stat(rendezvousPath(dir, crashed.PID)); !os.IsNotExist(err) {
		t.Fatalf("superseded crash file still on disk: err=%v", err)
	}
	got, ok := r.Find("01S")
	if !ok || got.Crashed || got.PID != replacement.PID {
		t.Fatalf("Find(01S) = %+v, ok=%v, want the live replacement", got, ok)
	}
	if len(r.List()) != 1 {
		t.Fatalf("List() has %d rows, want only the live replacement", len(r.List()))
	}

	// A clean retirement of the replacement leaves no entry behind; the
	// reclaimed predecessor must not resurface as a crash.
	if err := rendezvous.RemoveIfOwned(dir, replacement); err != nil {
		t.Fatalf("clean retirement: %v", err)
	}
	r.Refresh()
	if got, ok := r.Find("01S"); ok {
		t.Fatalf("Find(01S) = %+v after clean retirement, want absent", got)
	}
}

// A spawned/resumed daemon confirmed through its direct read reclaims any
// crashed predecessor for its session without waiting for a full scan.
func TestPublishConfirmedEntryReclaimsSupersededCrashedEntry(t *testing.T) {
	dir := t.TempDir()
	crashed := deadEntry("01S", 100, time.Now().Add(-time.Minute).UTC())
	writeRendezvous(t, dir, crashed)

	r := NewRoster(dir, nil)
	r.byPID[crashed.PID] = LiveEntry{Entry: crashed, SessionID: "01S", Crashed: true, Status: "errored"}
	r.bySess["01S"] = r.byPID[crashed.PID]

	replacement := deadEntry("01S", 200, time.Now().UTC())
	result := ProbeResult{SessionID: "01S", Status: "idle", OK: true}
	if err := r.publishConfirmedEntry(replacement, result, 1); err != nil {
		t.Fatalf("publishConfirmedEntry: %v", err)
	}

	if _, err := os.Stat(rendezvousPath(dir, crashed.PID)); !os.IsNotExist(err) {
		t.Fatalf("superseded crash file still on disk after confirmation: err=%v", err)
	}
	if _, ok := r.byPID[crashed.PID]; ok {
		t.Fatal("confirmed daemon left the crashed predecessor in byPID")
	}
	got, ok := r.Find("01S")
	if !ok || got.Crashed || got.PID != replacement.PID {
		t.Fatalf("Find(01S) = %+v, ok=%v, want the confirmed daemon", got, ok)
	}
}

// A daemon that clears its transcript rewrites its rendezvous record under the
// same PID with a new session and workspace ref. When that process later dies,
// the retained crash row must carry the rewritten identity so a replacement's
// direct confirmation can reclaim the file.
func TestPublishConfirmedEntryReclaimsRewrittenCrashedEntry(t *testing.T) {
	dir := t.TempDir()
	owner := deadEntry("01OLD", 100, time.Now().Add(-time.Minute).UTC())
	writeRendezvous(t, dir, owner)

	r := NewRoster(dir, &runningSubagentProber{result: ProbeResult{
		SessionID: "01OLD", Status: "active", RunningSubagentIDs: []string{"01OLD-child"}, OK: true,
	}})
	r.Refresh()
	if got, ok := r.Find("01OLD"); !ok || got.Crashed || got.PID != owner.PID {
		t.Fatalf("Find(01OLD) = %+v, ok=%v, want the live owner", got, ok)
	}
	if got, _ := r.Find("01OLD"); !slices.Contains(got.RunningSubagentIDs, "01OLD-child") {
		t.Fatalf("Find(01OLD) = %+v, want the previous probe snapshot", got)
	}

	rewritten := owner
	rewritten.SessionID = "01NEW"
	rewritten.ThreadID = "01NEW"
	rewritten.WorkspaceRef = "local:01OLD"
	writeRendezvous(t, dir, rewritten)

	r.prober = pidProber{}
	r.SetProcessIdentity(func(rendezvous.Entry) ProcessIdentity { return ProcessNotOwner })
	r.Refresh()
	if got, ok := r.Find("01NEW"); !ok || !got.Crashed || got.PID != owner.PID {
		t.Fatalf("Find(01NEW) = %+v, ok=%v, want the rewritten crashed entry", got, ok)
	}
	if got, _ := r.Find("01NEW"); got.Entry.SessionID != "01NEW" || got.SessionID != "01NEW" || len(got.RunningSubagentIDs) != 0 {
		t.Fatalf("Find(01NEW) = %+v, want the on-disk identity without the predecessor's probe fields", got)
	}

	replacement := deadEntry("01NEW", 200, time.Now().UTC())
	writeRendezvous(t, dir, replacement)
	if _, err := r.ReadSpawnedThread(context.Background(), replacement, func(context.Context) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID: replacement.ThreadID, SessionID: replacement.SessionID, Source: "local",
			Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener: appwire.EvenerThread{Ref: "local:" + replacement.SessionID, InstanceID: replacement.SessionID},
		}}, nil
	}); err != nil {
		t.Fatalf("ReadSpawnedThread: %v", err)
	}

	if _, err := os.Stat(rendezvousPath(dir, owner.PID)); !os.IsNotExist(err) {
		t.Fatalf("rewritten crash file survived replacement confirmation: err=%v", err)
	}
	if got, ok := r.Find("01NEW"); !ok || got.Crashed || got.PID != replacement.PID {
		t.Fatalf("Find(01NEW) = %+v, ok=%v, want the confirmed replacement", got, ok)
	}
}

// A replacement that reused the dead PID before the reclaim ran owns the file
// now; the exact-ownership guard must refuse and leave it in place.
func TestRosterRefreshLeavesRecycledPIDReplacementIntact(t *testing.T) {
	dir := t.TempDir()
	crashed := deadEntry("01S", 100, time.Now().Add(-time.Minute).UTC())
	live := deadEntry("01S", 200, time.Now().UTC())
	writeRendezvous(t, dir, crashed)
	writeRendezvous(t, dir, live)

	replacement := deadEntry("01S", 100, crashed.StartedAt.Add(time.Second))
	prober := &racingProber{dir: dir, replacement: replacement, sessionID: "01S", livePID: live.PID}
	r := NewRoster(dir, prober)
	r.SetProcessIdentity(func(rendezvous.Entry) ProcessIdentity { return ProcessNotOwner })
	r.Refresh()

	if prober.err != nil {
		t.Fatalf("write replacement: %v", prober.err)
	}
	entries, err := rendezvous.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, entry := range entries {
		if entry.PID == crashed.PID {
			found = entry.StartedAt.Equal(replacement.StartedAt)
		}
	}
	if !found {
		t.Fatal("RemoveIfOwned deleted a recycled-PID replacement's rendezvous file")
	}
}

// A row that this scan could not confirm - a retained route whose probe
// missed - is not evidence that the session's crashed predecessor was
// superseded, so its crash record stays for the retention window.
func TestRosterRefreshKeepsCrashBesideUnconfirmedRow(t *testing.T) {
	dir := t.TempDir()
	crashed := deadEntry("01S", 100, time.Now().Add(-time.Minute).UTC())
	retained := deadEntry("01S", 200, time.Now().UTC())
	writeRendezvous(t, dir, crashed)
	writeRendezvous(t, dir, retained)

	r := NewRoster(dir, pidProber{})
	row := LiveEntry{Entry: retained, SessionID: "01S", ProbeState: appwire.ThreadProbeStateRetained}
	r.byPID[retained.PID] = row
	r.bySess["01S"] = row
	r.SetProcessIdentity(func(entry rendezvous.Entry) ProcessIdentity {
		if entry.PID == retained.PID {
			return ProcessIdentityUnknown
		}
		return ProcessNotOwner
	})
	r.Refresh()

	if _, err := os.Stat(rendezvousPath(dir, crashed.PID)); err != nil {
		t.Fatalf("unconfirmed row reclaimed a crash record: %v", err)
	}
	if _, ok := r.byPID[crashed.PID]; !ok {
		t.Fatal("unconfirmed row dropped the crash record from byPID")
	}
}

// A replacement that answers as a protocol mismatch tells the hub which session
// the file names, not that the running daemon owns it, so it cannot erase the
// predecessor's crash record.
func TestRosterRefreshKeepsCrashForProtocolMismatchedReplacement(t *testing.T) {
	dir := t.TempDir()
	crashed := deadEntry("01S", 100, time.Now().Add(-time.Minute).UTC())
	writeRendezvous(t, dir, crashed)

	r := NewRoster(dir, pidProber{sessionID: "01S"})
	r.SetProcessIdentity(func(rendezvous.Entry) ProcessIdentity { return ProcessNotOwner })
	r.Refresh()

	replacement := deadEntry("01S", 200, time.Now().UTC())
	writeRendezvous(t, dir, replacement)
	r.prober = pidProber{sessionID: "01S", mismatch: map[int]bool{replacement.PID: true}}
	r.SetProcessIdentity(func(entry rendezvous.Entry) ProcessIdentity {
		if entry.PID == replacement.PID {
			return ProcessIdentityUnknown
		}
		return ProcessNotOwner
	})
	r.Refresh()

	if _, err := os.Stat(rendezvousPath(dir, crashed.PID)); err != nil {
		t.Fatalf("protocol-mismatched replacement reclaimed the crash record: %v", err)
	}
	got, ok := r.Find("01S")
	if !ok || got.PID != replacement.PID || got.Status != appwire.ThreadStatusRestartRequired {
		t.Fatalf("Find(01S) = %+v, ok=%v, want the restart-required replacement", got, ok)
	}
}

// racingProber overwrites the crashed PID's file while the scan is running, so
// the reclaim runs against a record that is no longer the scanned one.
type racingProber struct {
	dir         string
	replacement rendezvous.Entry
	sessionID   string
	livePID     int
	err         error
}

func (p *racingProber) Probe(entry rendezvous.Entry) ProbeResult {
	if entry.PID == p.livePID {
		return ProbeResult{SessionID: p.sessionID, Status: "idle", OK: true}
	}
	_, p.err = rendezvous.Write(p.dir, p.replacement)
	return ProbeResult{}
}

// Two refreshes overlap, and the one that began later publishes first. It
// learns of a daemon's death from the file the earlier one has read as well, so
// that file has to stand until one of the two is published.
func TestRosterOverlappingRefreshesReportAnOldDaemonsCrash(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-2 * crashedFileRetention).UTC()
	writeRendezvous(t, dir, deadEntry("01CRASHED", 1001, old))
	live := map[int]bool{1001: true}
	r := NewRoster(dir, pidProber{sessionID: "01CRASHED", livePIDs: live})
	var gone []LiveEntry
	r.SetOnSessionGone(func(entry LiveEntry) { gone = append(gone, entry) })
	r.Refresh()

	live[1001] = false
	writeRendezvous(t, dir, deadEntry("01OTHER", 1002, old))
	var begun atomic.Bool
	held, release := make(chan struct{}), make(chan struct{})
	r.SetProcessIdentity(func(entry rendezvous.Entry) ProcessIdentity {
		// A refresh asks in the order of the files, so the first one stops here
		// with the crashed daemon's behind it.
		if entry.PID == 1002 && begun.CompareAndSwap(false, true) {
			close(held)
			<-release
		}
		return ProcessNotOwner
	})
	earlier := make(chan struct{})
	go func() {
		defer close(earlier)
		r.Refresh()
	}()
	<-held
	r.Refresh()
	close(release)
	<-earlier
	if len(gone) != 1 || gone[0].SessionID != "01CRASHED" || !gone[0].Crashed {
		t.Fatalf("announced gone: %+v, want the session once, as crashed", gone)
	}
}
