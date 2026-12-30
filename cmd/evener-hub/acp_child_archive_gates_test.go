package hub

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/rendezvous"
)

// savedACPChildThread builds one archived ACP root and one archived ACP child
// inside it, indexed together. The child is what a delegated ACP run leaves
// behind: a hosted session with its own saved meta, no daemon, and a lineage
// pointing at the root.
func savedACPChildThread(t *testing.T) (cfg hubcore.WebConfig, rootID, childID, cwd string) {
	t.Helper()
	cfg, rootID, cwd = savedACPThread(t)
	entry, ok := cfg.Past.Find(rootID)
	if !ok {
		t.Fatal("root archive is not indexed")
	}
	childID = identifier.MustNewSessionID()
	archiveACPChild(t, cfg, entry.StateDir, rootID, childID, cwd)
	return cfg, rootID, childID, cwd
}

func archiveACPChild(t *testing.T, cfg hubcore.WebConfig, stateDir, rootID, childID, cwd string) {
	t.Helper()
	child, err := acpbridge.Open(stateDir, childID, "fixture", cwd, acpbridge.WithChild(acpbridge.ChildLineage{
		ParentSessionID:      rootID,
		JobTreeRootSessionID: rootID,
		ACPHarness:           "fixture",
		Name:                 "alpha",
	}))
	if err != nil {
		t.Fatalf("open the archived child: %v", err)
	}
	if err := child.Close(); err != nil {
		t.Fatalf("close the archived child: %v", err)
	}
	indexPastTranscriptForTest(t, stateDir, childID)
	if _, err := cfg.Past.Rebuild(); err != nil {
		t.Fatalf("reindex the child archive: %v", err)
	}
}

// requireSavedACPChildCapabilities pins that one child archive carries only
// what the hub can carry out for a saved ACP thread and never asks the client
// for a native resume.
func requireSavedACPChildCapabilities(t *testing.T, label string, thread appwire.Thread) {
	t.Helper()
	if thread.Evener.Harness != "fixture" {
		t.Fatalf("%s harness = %q, want the archived ACP harness", label, thread.Evener.Harness)
	}
	if thread.Evener.ResumeRequired {
		t.Fatalf("%s requires a native resume, want saved-ACP capabilities: %+v", label, thread.Evener)
	}
	if thread.Evener.Capabilities != savedACPCapabilities() {
		t.Fatalf("%s capabilities = %+v, want %+v", label, thread.Evener.Capabilities, savedACPCapabilities())
	}
	if thread.Evener.Capabilities.ForkFromTurn {
		t.Fatalf("%s advertises a native fork: %+v", label, thread.Evener.Capabilities)
	}
}

// TestSavedACPChildArchiveListAdvertisesSavedCapabilities pins the list
// projection of an archived delegation child.
func TestSavedACPChildArchiveListAdvertisesSavedCapabilities(t *testing.T) {
	cfg, _, childID, _ := savedACPChildThread(t)
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	list, err := client.ThreadList(t.Context(), appwire.ThreadListParams{IncludeSubagents: true})
	if err != nil {
		t.Fatalf("thread/list: %v", err)
	}
	var listed *appwire.Thread
	for index := range list.Data {
		if list.Data[index].ID == childID {
			listed = &list.Data[index]
		}
	}
	if listed == nil {
		t.Fatalf("archived child %s is missing from the list: %+v", childID, list.Data)
	}
	requireSavedACPChildCapabilities(t, "list row", *listed)
}

// TestSavedACPChildArchiveReadAdvertisesSavedCapabilities pins the read
// projection of an archived delegation child.
func TestSavedACPChildArchiveReadAdvertisesSavedCapabilities(t *testing.T) {
	cfg, _, childID, _ := savedACPChildThread(t)
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:" + childID})
	if err != nil {
		t.Fatalf("thread/read of the archived child: %v", err)
	}
	requireSavedACPChildCapabilities(t, "read row", read.Thread)
	if len(read.Thread.Turns) != 0 {
		t.Fatalf("archived child read carries %d turn(s), want none", len(read.Thread.Turns))
	}
}

// TestHubThreadListKeepsLiveACPChildCapabilities pins that the merge of a live
// child alias with its saved archive does not overwrite the live row with the
// archive's resume story: the parent daemon still runs the child.
func TestHubThreadListKeepsLiveACPChildCapabilities(t *testing.T) {
	cfg, rootID, childID, _ := savedACPChildThread(t)
	cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{
		Entry: rendezvous.Entry{
			PID:       1,
			SourceID:  "local",
			ThreadID:  rootID,
			SessionID: rootID,
			Protocol:  appwire.ProtocolVersion,
		},
		SessionID:             rootID,
		Status:                appwire.ThreadStatusIdle,
		RunningSubagentIDs:    []string{childID},
		RunningSubagentStates: map[string]string{childID: appwire.ThreadStatusActive},
	})

	list, err := hubThreadList(t.Context(), cfg, appsource.NewRegistry(), appwire.ThreadListParams{IncludeSubagents: true})
	if err != nil {
		t.Fatalf("hubThreadList: %v", err)
	}
	var live *appwire.Thread
	for index := range list.Data {
		if list.Data[index].ID == childID {
			live = &list.Data[index]
		}
	}
	if live == nil {
		t.Fatalf("live child %s is missing from the list: %+v", childID, list.Data)
	}
	if live.Evener.Kind != "subagent" {
		t.Fatalf("live child kind = %q, want the live alias kind", live.Evener.Kind)
	}
	if live.Evener.ResumeRequired {
		t.Fatalf("live child requires a resume while its owner runs it: %+v", live.Evener)
	}
	if live.Evener.Capabilities != (appwire.ThreadCapabilities{}) {
		t.Fatalf("live child capabilities = %+v, want the live alias set untouched", live.Evener.Capabilities)
	}
}

// TestACPRelayChildGaveUpCarriesSavedCapabilities pins the two frames a relay
// publishes for a child whose connection is gone: the synthesized idle status
// and the daemon's own close. Both carry the saved-ACP set, never a native
// fork.
func TestACPRelayChildGaveUpCarriesSavedCapabilities(t *testing.T) {
	const childID = "02wMz5Txv2enqVTitaig6F"
	thread := appwire.Thread{
		ID:        childID,
		SessionID: childID,
		Source:    "local",
		Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
		Evener: appwire.EvenerThread{
			Ref:          "local:" + childID,
			Harness:      "fixture",
			Kind:         "subagent",
			Capabilities: appwire.ThreadCapabilities{ForkFromTurn: true, PageBefore: true},
		},
	}
	gaveUp := relayGaveUpCapabilities(hubcore.WebConfig{}, "local:"+childID, thread)
	if gaveUp == nil || *gaveUp != savedACPCapabilities() {
		t.Fatalf("relay gave-up capabilities = %+v, want %+v", gaveUp, savedACPCapabilities())
	}

	stamped := stampStatusCapabilities(appwire.Notification{
		Method: appwire.NotifyThreadStatusChanged,
		Params: testRawJSON(t, appwire.ThreadStatusChangedParams{
			ThreadID: childID,
			Ref:      thread.Evener.Ref,
			Status:   appwire.ThreadStatus{Type: appwire.ThreadStatusClosed},
		}),
	}, relayCapabilityAnswers{foreignOwner: true, pageBefore: true})
	var changed appwire.ThreadStatusChangedParams
	if err := json.Unmarshal(stamped.Params, &changed); err != nil {
		t.Fatalf("decode the stamped close: %v", err)
	}
	if changed.Capabilities == nil || *changed.Capabilities != savedACPCapabilities() {
		t.Fatalf("closed child capabilities = %+v, want %+v", changed.Capabilities, savedACPCapabilities())
	}
}

// TestSavedACPSubagentResumeRefusals pins that neither resume entry point can
// launch a native daemon for a delegated ACP child archive: the child has no
// vendor session of its own to restore, so the answer is a typed refusal.
func TestSavedACPSubagentResumeRefusals(t *testing.T) {
	t.Run("automatic resume", func(t *testing.T) {
		cfg, _, childID := savedACPChildResumeConfig(t)
		_, err := resumeThreadLocked(t.Context(), cfg, newHubSourceRegistry(cfg), appwire.ThreadResumeParams{Ref: localAppRef(childID)})
		requireInvalidParamsRefusal(t, "automatic resume", err)
	})
	t.Run("explicit resume", func(t *testing.T) {
		cfg, _, childID := savedACPChildResumeConfig(t)
		_, err := hubThreadResume(t.Context(), cfg, newHubSourceRegistry(cfg), appwire.ThreadResumeParams{Ref: localAppRef(childID)})
		requireInvalidParamsRefusal(t, "explicit resume", err)
	})
}

// savedACPChildResumeConfig builds the archived child with a spawner that must
// never start a daemon, so a launch refusal is the only way out.
func savedACPChildResumeConfig(t *testing.T) (hubcore.WebConfig, string, string) {
	t.Helper()
	cfg, rootID, childID, _ := savedACPChildThread(t)
	cfg.Spawner = &HubSpawner{EvenerBinary: filepath.Join(t.TempDir(), "must-not-spawn"), RunDir: cfg.RunDir}
	return cfg, rootID, childID
}

// requireInvalidParamsRefusal pins one typed resume refusal.
func requireInvalidParamsRefusal(t *testing.T, label string, err error) {
	t.Helper()
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("%s of the archived child answered %v, want a typed refusal", label, err)
	}
	if wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("%s of the archived child code = %d (%v), want %d", label, wire.Code, err, appwire.CodeInvalidParams)
	}
}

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
	writeACPDelegateJournal(t, entry.StateDir, rootID, childID, "dlg-child")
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
	archiveACPChild(t, cfg, entry.StateDir, rootID, childID, cwd)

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
