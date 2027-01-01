//go:build linux || darwin

package hub

import (
	"flag"
	"os"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

func TestTranscriptSurvivingServe(t *testing.T) {
	f := newTranscriptCatchupStore(t)
	dir := f.bucket(transcriptFamilyProjectA)
	root, child, idle := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
	f.idle(dir, root, schema.SessionMeta{})
	f.idle(dir, child, schema.SessionMeta{IsSubagent: true, ParentSessionID: root, JobTreeRootSessionID: root})
	f.journal(dir, root, transcriptFamilyDelegateFixture{DelegateID: "dlg-child", ChildID: child, VisibleSessionID: root})
	f.idle(dir, idle, schema.SessionMeta{})
	web := f.web()
	past := web.cfg.Past
	entries, _ := past.Installed()
	families := newTranscriptFamilyLookup(entries)
	defer families.close()
	prepareTranscriptFamilyLookup(t, families, 64)
	protected := make(map[string]bool)
	owners := transcriptOwners{legacy: map[*daemonprocess.TranscriptProcess]map[string]bool{nil: protected}}
	start := time.Now().Add(-3 * time.Hour)
	pid := os.Getpid()
	args := []string{"--addr", "unix", "--state-dir", dir}
	if !protectTranscriptServe(args, rendezvous.Entry{}, protected) {
		t.Fatal("fresh launch deferred every history")
	}
	registration, err := rendezvous.Write(web.cfg.RunDir, rendezvous.Entry{PID: pid, SessionID: root, StartedAt: start.Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if !protectTranscriptServe(args, transcriptServeEntry(web.cfg.RunDir, args, pid, start), protected) {
		t.Fatal("registered launch deferred every history")
	}
	if err := os.Remove(registration); err != nil {
		t.Fatal(err)
	}
	if !protectTranscriptServe(args, transcriptServeEntry(web.cfg.RunDir, args, pid, start), protected) {
		t.Fatal("withdrawn registration deferred every history")
	}
	for _, entry := range entries {
		if entry.Row().ID == child && !owners.protects([]hubcore.PastEntry{entry}, nil) {
			t.Fatal("resumed parent left its retained delegate unprotected")
		}
		members, err := families.resolve(t.Context(), entry)
		if err != nil || owners.protects(members, nil) != (entry.Row().ID != idle) {
			t.Fatalf("protection for %s: %v, %v", entry.Row().ID, protected, err)
		}
		if entry.Row().ID == idle && !owners.protects(members, map[string]bool{root: true}) {
			t.Fatal("a surviving owner's claim on a missing member was ignored")
		}
	}
	delete(owners.legacy, nil)
	if ok, err := owners.refresh(t.Context(), past, families, web.cfg.RunDir); err != nil || !ok || owners.protects(entries, nil) {
		t.Fatalf("refresh after exit: %t, %v", ok, err)
	}
}

func TestTranscriptServeCapabilityBelongsToCurrentProcess(t *testing.T) {
	dir, pid := t.TempDir(), os.Getpid()
	start := time.Now().Add(-3 * time.Hour)
	entry := rendezvous.Entry{PID: pid, SessionID: identifier.MustNewSessionID(), StartedAt: start.Add(time.Second), CoordinatesTranscriptWrites: true}
	if _, err := rendezvous.Write(dir, entry); err != nil {
		t.Fatal(err)
	}
	args := []string{"--run-dir", t.TempDir(), "-run-dir=" + dir}
	if !transcriptServeEntry("", args, pid, start).CoordinatesTranscriptWrites || transcriptServeEntry("", args, pid, time.Now()).CoordinatesTranscriptWrites {
		t.Fatal("writer capability did not follow the registered generation")
	}
	if relative := transcriptServeEntry(dir, []string{"--run-dir=relative"}, pid, start); relative.SessionID != "" {
		t.Fatal("relative server directory selected the hub's registration")
	}
	if unknown := transcriptServeEntry(dir, nil, pid, time.Time{}); unknown.CoordinatesTranscriptWrites || unknown.SessionID != entry.SessionID {
		t.Fatal("unverified generation must retain the session claim without trusting the capability")
	}
}

func TestTranscriptServeSelectors(t *testing.T) {
	id := identifier.MustNewSessionID()
	for _, args := range [][]string{{"--resume-last"}, {"-resume-last=true"}, {"--resume", id, "--resume-last"}, {"--resume"}, {"--resume-with", id}, {"-resume=../bad"}} {
		if protectTranscriptServe(args, rendezvous.Entry{}, make(map[string]bool)) {
			t.Fatalf("accepted ambiguous selector %q", args)
		}
	}
	protected := make(map[string]bool)
	args := []string{"--resume-last", "--resume", identifier.MustNewSessionID()}
	if !protectTranscriptServe(args, rendezvous.Entry{SessionID: id}, protected) || !protected[id] || len(protected) != 1 {
		t.Fatalf("unexpected claims for a bound implicit resume: %v", protected)
	}
	for _, args := range [][]string{{"--resume="}, {"--resume", ""}, {"--resume-last=false"}} {
		if !protectTranscriptServe(args, rendezvous.Entry{}, make(map[string]bool)) {
			t.Errorf("fresh launch deferred every history: %q", args)
		}
	}
	for _, args := range [][]string{{"-resume=" + id}, {"--resume", id, "--acp-harness", "demo"}, {"--resume-last=0", "--resume", id}} {
		protected := make(map[string]bool)
		if !protectTranscriptServe(args, rendezvous.Entry{}, protected) || !protected[id] {
			t.Fatalf("missed explicit resume %q", args)
		}
	}
}

// TestTranscriptHostSurvivors rehearses a hub restart without opening histories.
// Pass -- transcript-survivors CURRENT_HUB_PID to omit the outgoing hub only.
func TestTranscriptHostSurvivors(t *testing.T) {
	if flag.Arg(0) != "transcript-survivors" {
		t.Skip("requires an explicit host census")
	}
	pid, err := strconv.Atoi(flag.Arg(1))
	if err != nil || pid <= 1 {
		t.Fatal("expected outgoing hub PID")
	}
	processes, err := daemonprocess.TranscriptCensus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, p := range processes {
		t.Cleanup(func() { _ = p.Close() })
		if p.PID() == pid {
			found = true
		}
	}
	if !found {
		t.Fatal("outgoing hub missing")
	}
	// Without an installed index, explicit CLI resumes remain unverified.
	past := closeOnCleanup(t, hubcore.NewPastIndex(""))
	for _, p := range processes {
		if p.PID() == pid {
			continue
		}
		owners := transcriptOwners{legacy: map[*daemonprocess.TranscriptProcess]map[string]bool{p: {}}}
		ok, err := owners.refresh(t.Context(), past, nil, "")
		if !ok || err != nil {
			t.Errorf("deferred pid=%d cli=%t err=%v", p.PID(), p.IsCLI(), err)
		}
	}
	t.Logf("process candidates: %d", len(processes))
}
