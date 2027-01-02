package hub

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func TestManagerModeClearColdRead(t *testing.T) {
	t.Run("global", func(t *testing.T) { checkManagerModeClearColdRead(t, false) })
	t.Run("project", func(t *testing.T) { checkManagerModeClearColdRead(t, true) })
}

func checkManagerModeClearColdRead(t *testing.T, project bool) {
	t.Helper()
	f := &daemonRetirementProcessFixture{t: t, cfg: DefaultConfig(), params: map[string]appwire.TurnStartParams{}, turnMutations: map[string]string{}}
	f.setupRoots(t)
	f.stateDir = filepath.Join(f.root, "manager-0123456789")
	if err := os.MkdirAll(f.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.installSeam()
	f.hub = f.newSpawner()
	t.Cleanup(func() {
		if err := f.cleanup(); err != nil {
			t.Error(err)
		}
	})
	before := f.handleCount()
	launchCtx, cancel := context.WithTimeout(t.Context(), f.watchdogBudget())
	defer cancel()
	base := f.launchRequest()
	plan := localSpawnPlan{resolved: base.Resolved, workingDir: base.WorkingDir}
	plan.modelRef.Provider = base.Provider
	request := spawnRequestForPlan(hubcore.WebConfig{}, appwire.ThreadStartParams{Manager: true, ProjectManager: project}, plan)
	request.StateDir, request.RunDir = base.StateDir, base.RunDir
	entry, err := f.hub.Spawn(launchCtx, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.adoptLaunch(before, entry); err != nil {
		t.Fatal(err)
	}
	if err := f.awaitStartup(); err != nil {
		t.Fatal(err)
	}
	roster := hubcore.NewRoster(f.runDir, nil)
	roster.Refresh()
	past := closeOnCleanup(t, hubcore.NewPastIndex(f.stateDir))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	cfg := hubcore.WebConfig{RunDir: f.runDir, StateDir: f.stateDir, Roster: roster, Past: past, HubID: "hub-test"}
	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)
	ref := f.entry.WorkspaceRef
	initial, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	if !initial.Thread.Evener.Manager || initial.Thread.Evener.ProjectManager != project {
		t.Fatalf("start flag absent from live projection: %+v", initial.Thread.Evener)
	}
	turn, err := f.startMutation("manager-fork-seed")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.waitTurnSettled(turn.Turn.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.awaitSettled(); err != nil {
		t.Fatal(err)
	}
	turns, err := f.transcriptTurns()
	if err != nil {
		t.Fatal(err)
	}
	divergence := 0
	for i, turn := range turns {
		if turn.Kind == schema.TurnUserInput {
			divergence = i + 1
			break
		}
	}
	if divergence == 0 {
		t.Fatal("actual turn produced no user input")
	}
	cleared, err := client.ThreadClear(t.Context(), appwire.ThreadClearParams{Ref: ref, ClientMutationID: "manager-clear", ExpectedInstanceID: initial.Thread.Evener.InstanceID})
	if err != nil {
		t.Fatal(err)
	}
	instance := cleared.Thread.Evener.InstanceID
	if instance == "" || instance == initial.Thread.Evener.InstanceID {
		t.Fatalf("Clear instance = %q, previous = %q", instance, initial.Thread.Evener.InstanceID)
	}
	if cleared.Thread.Evener.Ref != ref {
		t.Fatalf("Clear ref = %q, want %q", cleared.Thread.Evener.Ref, ref)
	}
	if !cleared.Thread.Evener.Manager || cleared.Thread.Evener.ProjectManager != project {
		t.Fatalf("Clear lost Manager: %+v", cleared.Thread.Evener)
	}
	meta, err := schema.LoadSessionMeta(f.stateDir, instance)
	if err != nil {
		t.Fatal(err)
	}
	if meta.ID != instance || !meta.Manager || meta.ProjectManager != project {
		t.Fatalf("persisted ID/role = %q/%t/%t, want %q/true/%t", meta.ID, meta.Manager, meta.ProjectManager, instance, project)
	}
	roster.Refresh()
	for _, includeTurns := range []bool{false, true} {
		live, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, IncludeTurns: includeTurns})
		if err != nil {
			t.Fatal(err)
		}
		if live.Thread.Evener.Ref != ref {
			t.Fatalf("live projection = %+v", live.Thread.Evener)
		}
		if want := hubcore.ShortID(instance); live.Thread.Name != want {
			t.Errorf("after Clear (includeTurns=%t): name=%q, want %q", includeTurns, live.Thread.Name, want)
		}
		for _, got := range live.Thread.Turns {
			if got.ID != appwire.SystemPreludeTurnID {
				t.Errorf("unexpected turn after Clear: %q", got.ID)
			}
		}
	}
	// The current instance alias still reports the live workspace ref. After
	// Clear, the same selection must report its own historical identity.
	aliasClient := dialHubRPC(t, hub)
	defer aliasClient.Close()
	mustInitializeHubClient(t, aliasClient)
	selectedBefore, err := aliasClient.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:" + instance, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	if selectedBefore.Thread.Evener.Ref != ref || selectedBefore.Thread.Evener.InstanceID != instance || !selectedBefore.Thread.Evener.Manager || selectedBefore.Thread.Evener.ProjectManager != project {
		t.Fatalf("current instance alias before second Clear = %+v", selectedBefore.Thread.Evener)
	}
	second, err := client.ThreadClear(t.Context(), appwire.ThreadClearParams{Ref: ref, ClientMutationID: "manager-clear-again", ExpectedInstanceID: instance})
	if err != nil {
		t.Fatal(err)
	}
	currentInstance := second.Thread.Evener.InstanceID
	if currentInstance == "" || currentInstance == instance || second.Thread.Evener.Ref != ref || !second.Thread.Evener.Manager || second.Thread.Evener.ProjectManager != project {
		t.Fatalf("second Clear projection = %+v, previous instance %q", second.Thread.Evener, instance)
	}
	roster.Refresh()
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	liveClient := dialHubRPC(t, hub)
	defer liveClient.Close()
	mustInitializeHubClient(t, liveClient)
	liveRead, err := liveClient.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	if liveRead.Thread.Evener.Ref != ref || liveRead.Thread.Evener.InstanceID != currentInstance || !liveRead.Thread.Evener.Manager || liveRead.Thread.Evener.ProjectManager != project {
		t.Fatalf("live alias after second Clear = %+v, want instance %s", liveRead.Thread.Evener, currentInstance)
	}
	selected, err := aliasClient.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:" + instance, Subscribe: true})
	if err != nil {
		t.Fatal(err)
	}
	if selected.Thread.Evener.Ref != "local:"+instance || selected.Thread.Evener.InstanceID != instance || !selected.Thread.Evener.Manager || selected.Thread.Evener.ProjectManager != project {
		t.Fatalf("historical sibling was rerouted after second Clear: %+v", selected.Thread.Evener)
	}
	if err := client.ThreadShutdown(t.Context(), appwire.ThreadShutdownParams{Ref: ref}); err != nil {
		t.Fatal(err)
	}
	if err := f.waitDaemonExit(); err != nil {
		t.Fatal(err)
	}
	roster.Refresh()
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	// A new human transport exercises cold source resolution without a live relay.
	cold := dialHubRPC(t, hub)
	defer cold.Close()
	mustInitializeHubClient(t, cold)
	// The newest instance keeps answering for the conversation, under either
	// name; the one between the two Clears answers for itself.
	for _, selected := range []struct{ requested, ref, instance string }{
		{"local:" + instance, "local:" + instance, instance},
		{"local:" + currentInstance, ref, currentInstance},
		{ref, ref, currentInstance},
	} {
		read, err := cold.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: selected.requested})
		if err != nil {
			t.Fatal(err)
		}
		if read.Thread.Evener.Ref != selected.ref || read.Thread.Evener.InstanceID != selected.instance || !read.Thread.Evener.Manager || read.Thread.Evener.ProjectManager != project {
			t.Errorf("cold read %s = %+v, want instance %s as %s with Manager", selected.requested, read.Thread.Evener, selected.instance, selected.ref)
		}
	}
	if _, err := cold.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	child, _, err := agent.ForkSessionAtUserTurn(f.stateDir, initial.Thread.Evener.InstanceID, divergence, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	forked, err := cold.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:" + child})
	if err != nil {
		t.Fatal(err)
	}
	if forked.Thread.Evener.Manager || forked.Thread.Evener.ProjectManager {
		t.Fatalf("fork inherited Manager: %+v", forked.Thread.Evener)
	}
	const legacyID = "02wMz5Txv1C3Hut0M8GCeB"
	writeSession(t, f.stateDir, legacyID, f.workDir)
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	legacy, err := cold.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:" + legacyID})
	if err != nil || legacy.Thread.Evener.Manager || legacy.Thread.Evener.ProjectManager {
		t.Fatalf("legacy session inherited Manager: %+v %v", legacy, err)
	}

	// Rebuild the real hub spawner and human server over the same persisted roots.
	canonicalCurrentRef := "local:" + currentInstance
	f.sessionID = currentInstance
	if err := f.restartHub(); err != nil {
		t.Fatal(err)
	}
	if err := f.ensureOwner(); err != nil {
		t.Fatal(err)
	}
	roster.Refresh()
	restarted := newHubRPCTestServer(t, cfg)
	defer restarted.Close()
	reconnected := dialHubRPC(t, restarted)
	defer reconnected.Close()
	mustInitializeHubClient(t, reconnected)
	resumed, err := reconnected.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: canonicalCurrentRef})
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Thread.Evener.Ref != ref || resumed.Thread.Evener.InstanceID != currentInstance || !resumed.Thread.Evener.Manager || resumed.Thread.Evener.ProjectManager != project {
		t.Fatalf("resumed projection = %+v", resumed.Thread.Evener)
	}
	if err := f.launchInitial(); err != nil {
		t.Fatal(err)
	}
	roster.Refresh()
	newRoot, err := reconnected.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: f.entry.WorkspaceRef})
	if err != nil {
		t.Fatal(err)
	}
	if newRoot.Thread.Evener.Ref == ref || newRoot.Thread.Evener.Manager || newRoot.Thread.Evener.ProjectManager {
		t.Fatalf("new root inherited Manager: %+v", newRoot.Thread.Evener)
	}
}
