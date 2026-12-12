package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
)

// preSpawnCrashACPChild records one delegated ACP child the root never got to
// spawn: the journal holds its creation descriptor, and no child session files
// exist yet. That is the state a restart reconciles from.
func preSpawnCrashACPChild(t *testing.T) (cfg hubcore.WebConfig, rootID, childID, cwd string) {
	t.Helper()
	cfg, rootID, cwd = savedACPThread(t)
	entry, ok := cfg.Past.Find(rootID)
	if !ok {
		t.Fatal("root archive is not indexed")
	}
	childID = identifier.MustNewSessionID()
	journal := fmt.Sprintf(`{"version":1}
{"events":[{"kind":"delegate_created","seq":1,"delegate_id":"dlg-child","created":{"descriptor":{"child_session_id":%q,"transcript_ref":%q,"owner_session_id":%q,"task":"delegated work","agent_type":"acp","acp_harness":"fixture","resumable":true,"config":{}}}}]}
`, childID, "local:"+childID, rootID)
	path := schema.SessionDelegateJournalPath(entry.StateDir, rootID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create the delegate journal directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(journal), 0o600); err != nil {
		t.Fatalf("write the delegate journal: %v", err)
	}
	if _, err := os.Stat(schema.SessionTranscriptPath(entry.StateDir, childID)); !os.IsNotExist(err) {
		t.Fatalf("pre-spawn-crash child already has a transcript: %v", err)
	}
	return cfg, rootID, childID, cwd
}

// requireDelegateRow pins the one delegate row a parent read carries.
func requireDelegateRow(t *testing.T, thread appwire.Thread, delegateID string) {
	t.Helper()
	if thread.Evener.Diagnostics == nil {
		t.Fatalf("parent read carries no delegate diagnostics for %s: %+v", delegateID, thread.Evener)
	}
	found := 0
	for _, delegate := range thread.Evener.Diagnostics.Delegates {
		if delegate.DelegateID == delegateID {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("parent read carries %d row(s) for %s, want exactly 1: %+v", found, delegateID, thread.Evener.Diagnostics.Delegates)
	}
}

// TestSavedACPParentColdReadToleratesPreSpawnCrashChild pins that a parent
// whose delegated ACP child crashed before its session was created still reads
// cold: the missing child transcript is the expected shape, not a read failure.
func TestSavedACPParentColdReadToleratesPreSpawnCrashChild(t *testing.T) {
	cfg, rootID, childID, _ := preSpawnCrashACPChild(t)
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: localAppRef(rootID)})
	if err != nil {
		t.Fatalf("cold read of the parent whose ACP child crashed before spawn: %v", err)
	}
	requireDelegateRow(t, read.Thread, "dlg-child")
	if got := read.Thread.Evener.Diagnostics.Delegates[0].ChildRef; got != "local:"+childID {
		t.Fatalf("pre-spawn-crash delegate child ref = %q, want %q", got, "local:"+childID)
	}
}

// TestSavedACPColdReadReconciledPreSpawnCrashChild pins the child side: once the
// restart has reconciled the archive, the child's own ref reads as an empty
// saved ACP transcript instead of a native one to resume.
func TestSavedACPColdReadReconciledPreSpawnCrashChild(t *testing.T) {
	cfg, rootID, childID, cwd := preSpawnCrashACPChild(t)
	entry, ok := cfg.Past.Find(rootID)
	if !ok {
		t.Fatal("root archive is not indexed")
	}
	child, err := acpbridge.Open(entry.StateDir, childID, "fixture", cwd, acpbridge.WithChild(acpbridge.ChildLineage{
		ParentSessionID:      rootID,
		JobTreeRootSessionID: rootID,
		ACPHarness:           "fixture",
		Name:                 "alpha",
	}))
	if err != nil {
		t.Fatalf("reconcile the pre-spawn-crash child archive: %v", err)
	}
	if err := child.Close(); err != nil {
		t.Fatalf("close the reconciled child archive: %v", err)
	}
	indexPastTranscriptForTest(t, entry.StateDir, childID)
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatalf("reindex the reconciled child: %v", err)
	}

	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:" + childID, IncludeTurns: true})
	if err != nil {
		t.Fatalf("cold read of the reconciled child ref: %v", err)
	}
	if len(read.Thread.Turns) != 0 {
		t.Fatalf("reconciled child read carries %d turn(s), want none: %+v", len(read.Thread.Turns), read.Thread.Turns)
	}
	if read.Thread.Evener.ResumeRequired {
		t.Fatalf("reconciled child requires a native resume: %+v", read.Thread.Evener)
	}
	if read.Thread.Evener.Capabilities != savedACPCapabilities() {
		t.Fatalf("reconciled child capabilities = %+v, want %+v", read.Thread.Evener.Capabilities, savedACPCapabilities())
	}
}
