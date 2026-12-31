//go:build linux || darwin

package hub

import (
	"flag"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/daemonprocess"
)

func TestTranscriptSurvivingServe(t *testing.T) {
	f := newTranscriptCatchupStore(t)
	dir := f.bucket(transcriptFamilyProjectA)
	root, child, idle := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
	f.idle(dir, root, schema.SessionMeta{})
	f.idle(dir, child, schema.SessionMeta{IsSubagent: true, ParentSessionID: root, JobTreeRootSessionID: root})
	f.journal(dir, root, transcriptFamilyDelegateFixture{DelegateID: "dlg-child", ChildID: child, VisibleSessionID: root})
	f.idle(dir, idle, schema.SessionMeta{})
	past := f.web().cfg.Past
	entries, _ := past.Installed()
	families := newTranscriptFamilyLookup(entries)
	defer families.close()
	prepareTranscriptFamilyLookup(t, families, 64)
	protected := make(map[string]bool)
	owners := transcriptOwners{legacy: map[*daemonprocess.TranscriptProcess]map[string]bool{nil: protected}}
	start := time.Now().Add(-3 * time.Hour)
	if !owners.serve([]string{"--addr", "unix", "--state-dir", dir}, start, protected) {
		t.Fatal("fresh launch deferred every history")
	}
	path := schema.SessionTranscriptPath(dir, idle)
	if ok, err := transcript.IdleCandidate(path, owners.before(time.Now())); err != nil || ok {
		t.Fatalf("history younger than writer: %t, %v", ok, err)
	}
	if !owners.serve([]string{"--resume", root}, time.Now(), protected) || owners.before(time.Now()) != start {
		t.Fatal("later launch displaced oldest cutoff")
	}
	for _, entry := range entries {
		if entry.Row().ID == child && !owners.protects([]hubcore.PastEntry{entry}) {
			t.Fatal("resumed parent left its retained delegate unprotected")
		}
		members, err := families.resolve(t.Context(), entry)
		if err != nil || owners.protects(members) != (entry.Row().ID != idle) {
			t.Fatalf("protection for %s: %v, %v", entry.Row().ID, protected, err)
		}
	}
	delete(owners.legacy, nil)
	if ok, err := owners.refresh(t.Context(), past, families); err != nil || !ok {
		t.Fatalf("refresh after exit: %t, %v", ok, err)
	}
	if ok, err := transcript.IdleCandidate(path, owners.before(time.Now())); err != nil || !ok {
		t.Fatalf("released history: %t, %v", ok, err)
	}
}

func TestTranscriptServeSelectors(t *testing.T) {
	id := identifier.MustNewSessionID()
	for _, args := range [][]string{{"--resume-last"}, {"-resume-last=true"}, {"--resume"}, {"--resume-with", id}, {"-resume=../bad"}} {
		var owners transcriptOwners
		if owners.serve(args, time.Now(), make(map[string]bool)) {
			t.Fatalf("accepted ambiguous selector %q", args)
		}
	}
	for _, args := range [][]string{{"-resume=" + id}, {"--resume", id, "--acp-harness", "demo"}} {
		var owners transcriptOwners
		protected := make(map[string]bool)
		if !owners.serve(args, time.Now(), protected) || !protected[id] {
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
		ok, err := owners.refresh(t.Context(), past, nil)
		if !ok || err != nil {
			t.Errorf("deferred pid=%d cli=%t err=%v", p.PID(), p.IsCLI(), err)
		}
	}
	t.Logf("process candidates: %d", len(processes))
}
