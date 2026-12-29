package worktree

import "testing"

func TestLockStateSeparatesBareAndAbsentLocks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		entry PorcelainEntry
		dlg   string
		want  LockState
	}{
		{PorcelainEntry{}, "", Unlocked},
		{PorcelainEntry{Locked: true}, "", Foreign},
		{PorcelainEntry{Locked: true, LockReason: FormatSessionMarker("s")}, "", OwnSession},
		{PorcelainEntry{Locked: true, LockReason: FormatDelegateMarker("d", "s")}, "", Foreign},
		{PorcelainEntry{Locked: true, LockReason: FormatDelegateMarker("d", "prior")}, "d", OwnDelegate},
	} {
		if got := tc.entry.LockState("s", tc.dlg); got != tc.want {
			t.Errorf("entry %+v, acting delegate %q: got %v, want %v", tc.entry, tc.dlg, got, tc.want)
		}
	}
}

func TestOccupancyAcquiresAdoptsAndReleasesOnlyItsOwnLock(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	path := addWorktree(t, root, "topic", base)
	run := makeGitRunner(t, root)
	observe := func() PorcelainEntry {
		t.Helper()
		entry, err := ReadEntry(run, path)
		if err != nil || entry.Path == "" {
			t.Fatalf("checkout: entry=%+v err=%v", entry, err)
		}
		return entry
	}
	free := observe().Occupancy(path, "s")
	if free.CheckCurrent() == nil {
		t.Fatal("accepted unlocked current checkout")
	}
	if taken, err := free.Enter(run); err != nil || !taken {
		t.Fatalf("first switch: taken=%v, err=%v", taken, err)
	}
	if taken, err := free.Enter(run); err == nil || taken {
		t.Fatalf("stale unlocked observation won a second lock: taken=%v, err=%v", taken, err)
	}
	own := observe().Occupancy(path, "s")
	if err := own.CheckCurrent(); err != nil {
		t.Fatal(err)
	}
	if taken, err := own.Enter(run); err != nil || taken {
		t.Fatalf("adopted lock must survive a failed switch: taken=%v, err=%v", taken, err)
	}
	foreign := observe().Occupancy(path, "other")
	if taken, err := foreign.Enter(run); err == nil || taken {
		t.Fatalf("foreign switch: taken=%v, err=%v", taken, err)
	}
	if warning, err := foreign.Restore(run); err != nil || warning == "" {
		t.Fatalf("foreign restore: warning=%q, err=%v", warning, err)
	}
	if err := foreign.Leave(run); err != nil || observe().LockState("s", "") != OwnSession {
		t.Fatalf("another session's leave disturbed the marker: %v", err)
	}
	if later, err := foreign.BeforeRemoval(run, false); err == nil || later {
		t.Fatalf("accepted foreign marker: unlock at restore=%v, err=%v", later, err)
	}
	if later, err := own.BeforeRemoval(run, true); err != nil || !later || !observe().Locked {
		t.Fatalf("current marker must stay until restore: unlock at restore=%v, err=%v", later, err)
	}
	if later, err := own.BeforeRemoval(run, false); err != nil || later || observe().Locked {
		t.Fatalf("stale marker: unlock at restore=%v, err=%v", later, err)
	}
	if warning, err := observe().Occupancy(path, "s").Restore(run); err != nil || warning != "" || observe().LockState("s", "") != OwnSession {
		t.Fatalf("restore: warning=%q, err=%v", warning, err)
	}
	if err := observe().Occupancy(path, "s").Leave(run); err != nil || observe().Locked {
		t.Fatalf("leave: %v", err)
	}
}
