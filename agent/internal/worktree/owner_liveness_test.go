//go:build linux || darwin

package worktree

import (
	"os"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

func nestedLaneOwner(t *testing.T) (OwnerProbe, Marker, string) {
	t.Helper()
	probe := OwnerProbe{StateDir: t.TempDir(), RendezvousDir: t.TempDir(), SessionID: identifier.MustNewSessionID()}
	root, parent := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	for _, meta := range []schema.SessionMeta{
		{ID: root},
		{ID: parent, IsSubagent: true, ParentSessionID: root},
	} {
		if err := schema.SaveSessionMeta(probe.StateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	marker, ok := ParseMarker(FormatDelegateMarker(identifier.MustNewDelegateID(), parent))
	if !ok {
		t.Fatal("cannot parse delegate marker")
	}
	return probe, marker, root
}

func holdOwnerLock(t *testing.T, dir, id string) func() {
	t.Helper()
	release, applied, err := schema.AcquireSessionLivelock(dir, id)
	if err != nil || !applied {
		t.Fatalf("acquire livelock: applied=%v err=%v", applied, err)
	}
	return release
}

func checkOwner(t *testing.T, probe OwnerProbe, marker Marker, want ownerLiveness, withhold bool) {
	t.Helper()
	if got := probe.Liveness(marker); got != want {
		t.Errorf("reported liveness = %v, want %v", got, want)
	}
	if got := probe.ParentMayBeLive(marker); got != withhold {
		t.Errorf("withhold release = %v, want %v", got, withhold)
	}
}

func TestOwnerProbeLivelock(t *testing.T) {
	t.Parallel()
	probe, marker, root := nestedLaneOwner(t)
	checkOwner(t, probe, marker, ownerUnknown, false)
	own := probe
	own.SessionID = root
	checkOwner(t, own, marker, ownerLive, true)

	release := holdOwnerLock(t, probe.StateDir, root)
	checkOwner(t, probe, marker, ownerLive, true)
	release()
	checkOwner(t, probe, marker, ownerDeadLooking, false)

	path := schema.SessionLivelockPath(probe.StateDir, root)
	if err := os.Rename(path, path+".target"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".target", path); err != nil {
		t.Fatal(err)
	}
	checkOwner(t, probe, marker, ownerUnknown, true)

	// Missing metadata prevents attribution, but the immediate parent's
	// own lock still protects a live owner from orphan release.
	marker.SessionID = identifier.MustNewSessionID()
	release = holdOwnerLock(t, probe.StateDir, marker.SessionID)
	checkOwner(t, probe, marker, ownerUnknown, true)
	release()
	checkOwner(t, probe, marker, ownerUnknown, false)
}

func TestOwnerProbeResumedCoordinator(t *testing.T) {
	t.Parallel()
	probe, marker, root := nestedLaneOwner(t)
	holdOwnerLock(t, probe.StateDir, root)()
	resumed := identifier.MustNewSessionID()
	for _, meta := range []schema.SessionMeta{
		{ID: resumed, IsSubagent: true, ParentSessionID: root},
		{ID: probe.SessionID},
	} {
		if err := schema.SaveSessionMeta(probe.StateDir, meta); err != nil {
			t.Fatal(err)
		}
	}
	entry := rendezvous.Entry{PID: os.Getpid(), StartedAt: time.Now().UTC(), SessionID: probe.SessionID, ThreadID: resumed, InstanceID: resumed}
	register := func() {
		t.Helper()
		if _, err := rendezvous.Write(probe.RendezvousDir, entry); err != nil {
			t.Fatal(err)
		}
	}
	register()
	checkOwner(t, probe, marker, ownerDeadLooking, false)
	entry.SessionID = ""
	register()
	checkOwner(t, probe, marker, ownerLive, true)
	entry.ThreadID = ""
	register()
	checkOwner(t, probe, marker, ownerLive, true)
	entry.StartedAt = time.Unix(1, 0)
	register()
	checkOwner(t, probe, marker, ownerDeadLooking, false)
	entry.StartedAt = time.Time{}
	register()
	checkOwner(t, probe, marker, ownerUnknown, true)
	t.Cleanup(holdOwnerLock(t, probe.StateDir, root))
	checkOwner(t, probe, marker, ownerLive, true)
}
