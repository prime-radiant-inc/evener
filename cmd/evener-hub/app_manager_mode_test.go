package hub

import (
	"errors"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// Manager belongs to the session's start-time metadata. A hub capability pass
// must preserve both the positive and negative projection without a store.
func TestManagerProjectionPreservesSessionProperty(t *testing.T) {
	for _, role := range []appwire.ManagerView{{}, {Manager: true}, {Manager: true, ProjectManager: true}} {
		role.Ref, role.InstanceID = "local:workspace", "instance"
		thread := appwire.Thread{Evener: appwire.EvenerThread{Ref: role.Ref, InstanceID: role.InstanceID, Manager: role.Manager, ProjectManager: role.ProjectManager}}
		projected := applyHubCapabilities(hubcore.WebConfig{}, thread)
		if projected.Evener.Manager != role.Manager || projected.Evener.ProjectManager != role.ProjectManager || projected.Evener.Ref != role.Ref || projected.Evener.InstanceID != role.InstanceID {
			t.Fatalf("hub changed session-owned projection: %+v", projected.Evener)
		}
		entry := hubcore.LiveEntry{SessionID: role.InstanceID}
		entry.WorkspaceRef, entry.InstanceID = role.Ref, role.InstanceID
		entry = hubcore.LiveEntryThreadFacts(entry, hubcore.ProbeResultFromThread(projected))
		local := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry {
			return localDaemonEntriesFromRoster([]hubcore.LiveEntry{entry})
		}, nil)
		bound := boundSessionOperations{local: local, binding: appwire.SessionBinding{Ref: role.Ref, InstanceID: role.InstanceID}}
		if got, err := bound.State(t.Context()); err != nil || got != role {
			t.Fatalf("probed caller = %+v, %v; want %+v", got, err, role)
		}
	}
}

func TestManagerHasNoToggleRPC(t *testing.T) {
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{StateDir: t.TempDir()}))
	defer hub.Close()
	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)
	for _, enabled := range []bool{false, true} {
		var response appwire.EmptyResponse
		err := client.Request(t.Context(), "evener/thread/manager/set", map[string]any{"ref": "local:workspace", "enabled": enabled}, &response)
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeMethodNotFound {
			t.Fatalf("Manager toggle remains callable: enabled=%t error=%v", enabled, err)
		}
	}
}

func TestManagerLegacySavedSessionRemainsOrdinary(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "legacy-0123456789")
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	writeSession(t, stateDir, id, root)
	past := closeOnCleanup(t, hubcore.NewPastIndex(stateDir))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	hub := newHubRPCTestServer(t, hubcore.WebConfig{StateDir: stateDir, Past: past})
	defer hub.Close()
	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)
	read, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:" + id})
	if err != nil {
		t.Fatal(err)
	}
	if read.Thread.Evener.Manager || read.Thread.Evener.ProjectManager || read.Thread.Evener.InstanceID != id {
		t.Fatalf("legacy session projection: %+v", read.Thread.Evener)
	}
}
