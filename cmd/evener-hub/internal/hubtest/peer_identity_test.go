package hubtest

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
)

func requireSessionLivelockOwner(t *testing.T, stateDir, sessionID string, wantHeld bool) {
	t.Helper()
	held, exists, err := schema.SessionLivelockHeld(stateDir, sessionID)
	if err != nil {
		t.Fatalf("SessionLivelockHeld(%q, %q): %v", stateDir, sessionID, err)
	}
	if !exists {
		t.Fatalf("SessionLivelockHeld(%q, %q): lock file missing", stateDir, sessionID)
	}
	if held != wantHeld {
		t.Fatalf("SessionLivelockHeld(%q, %q) held=%v, want %v", stateDir, sessionID, held, wantHeld)
	}
}

func TestPeerIdentitySlotReleaseAndReuse(t *testing.T) {
	stateDir := t.TempDir()
	const sessionID = "peer-identity-slot-reuse"
	const slot = 90
	t.Cleanup(func() { ReleasePeerIdentitySlot(slot) })

	firstPID, firstStarted := PeerIdentitySlot(stateDir, sessionID, slot)
	if firstPID <= 0 || firstStarted.IsZero() {
		t.Fatalf("first identity = pid %d started %v", firstPID, firstStarted)
	}
	requireSessionLivelockOwner(t, stateDir, sessionID, true)

	againPID, againStarted := PeerIdentitySlot(stateDir, sessionID, slot)
	if againPID != firstPID || !againStarted.Equal(firstStarted) {
		t.Fatalf("repeated key in one live slot = pid %d started %v, want pid %d started %v", againPID, againStarted, firstPID, firstStarted)
	}

	ReleasePeerIdentitySlot(slot)
	requireSessionLivelockOwner(t, stateDir, sessionID, false)

	secondPID, _ := PeerIdentitySlot(stateDir, sessionID, slot)
	if secondPID == firstPID {
		t.Fatalf("reused slot kept released child pid %d", secondPID)
	}
	requireSessionLivelockOwner(t, stateDir, sessionID, true)

	ReleasePeerIdentitySlot(slot)
	requireSessionLivelockOwner(t, stateDir, sessionID, false)

	thirdPID, _ := PeerIdentitySlot(stateDir, sessionID, slot)
	if thirdPID == secondPID {
		t.Fatalf("second reuse kept released child pid %d", thirdPID)
	}
	requireSessionLivelockOwner(t, stateDir, sessionID, true)
}

func TestPeerIdentitySlotRecoversClosedChild(t *testing.T) {
	stateDir := t.TempDir()
	const sessionID = "peer-identity-closed-child"
	const slot = 91
	t.Cleanup(func() { ReleasePeerIdentitySlot(slot) })

	firstPID, _ := PeerIdentitySlot(stateDir, sessionID, slot)
	requireSessionLivelockOwner(t, stateDir, sessionID, true)

	peerState.Lock()
	child := peerState.slots[slot].child
	peerState.Unlock()
	if child == nil {
		t.Fatal("slot has no helper child")
	}
	// Close the child's stdin behind the fixture's back, simulating a slot
	// whose helper went away without ReleasePeerIdentitySlot.
	if err := child.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	<-child.done

	secondPID, _ := PeerIdentitySlot(stateDir, sessionID, slot)
	if secondPID == firstPID {
		t.Fatalf("closed child pid %d was still cached", secondPID)
	}
	requireSessionLivelockOwner(t, stateDir, sessionID, true)
}
