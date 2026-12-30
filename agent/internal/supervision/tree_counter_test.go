package supervision

import (
	"errors"
	"testing"
)

func TestTreeCounterReserveRelease(t *testing.T) {
	t.Parallel()
	c := NewTreeCounter(16)
	var slot *TreeReservation
	for i := range 16 {
		var ok bool
		slot, ok = c.Reserve(JobSlot)
		if !ok {
			t.Fatalf("reserve %d failed below cap 16", i+1)
		}
	}
	freed := c.NextRelease()
	if extra, ok := c.Reserve(JobSlot); ok || extra != nil {
		t.Fatal("reservation succeeded at cap 16")
	}
	slot.Release()
	select {
	case <-freed:
	default:
		t.Fatal("release did not wake waiters")
	}
	if _, ok := c.Reserve(JobSlot); !ok {
		t.Fatal("reserve failed after release")
	}
}

func TestCovTreeReservationRelease(t *testing.T) {
	t.Parallel()
	var empty *TreeReservation
	empty.Release()

	c := NewTreeCounter(1)
	slot, ok := c.Reserve(JobSlot)
	if !ok {
		t.Fatal("failed to reserve available job slot")
	}
	if total, jobs, _, _ := c.Occupancy(); total != 1 || jobs != 1 {
		t.Fatalf("occupied counter = (total=%d, jobs=%d), want (1, 1)", total, jobs)
	}
	slot.Release()
	if total, jobs, _, _ := c.Occupancy(); total != 0 || jobs != 0 {
		t.Fatalf("after release = (total=%d, jobs=%d), want (0, 0)", total, jobs)
	}

	// A stale teardown must not return a later holder's slot or wake its waiters.
	next, ok := c.Reserve(JobSlot)
	if !ok {
		t.Fatal("failed to reclaim the released slot")
	}
	freed := c.NextRelease()
	slot.Release()
	if total, jobs, _, _ := c.Occupancy(); total != 1 || jobs != 1 {
		t.Fatalf("after double release = (total=%d, jobs=%d), want (1, 1)", total, jobs)
	}
	select {
	case <-freed:
		t.Fatal("stale release woke a waiter")
	default:
	}
	next.Release()
}

func TestTreeCounterOccupancyByKind(t *testing.T) {
	t.Parallel()
	c := NewTreeCounter(4)
	job, ok := c.Reserve(JobSlot)
	if !ok {
		t.Fatal("job reserve failed")
	}
	if _, ok := c.Reserve(DriveSlot); !ok {
		t.Fatal("drive reserve failed")
	}
	total, jobs, drives, limit := c.Occupancy()
	if total != 2 || jobs != 1 || drives != 1 || limit != 4 {
		t.Fatalf("occupancy = (%d, %d, %d, %d), want (2, 1, 1, 4)", total, jobs, drives, limit)
	}
	job.Release()
	job.Release()
	if total, jobs, drives, _ := c.Occupancy(); total != 1 || jobs != 0 || drives != 1 {
		t.Fatalf("after job release = (%d, %d, %d), want (1, 0, 1)", total, jobs, drives)
	}
	c.releaseKind(JobSlot)
	if _, jobs, drives, _ := c.Occupancy(); jobs != 0 || drives != 1 {
		t.Fatalf("after stray job release = (%d, %d), want (0, 1)", jobs, drives)
	}
}

func TestTreeCounterConfigurableCapAndErrorText(t *testing.T) {
	t.Parallel()
	c := NewTreeCounter(3)
	for i := range 3 {
		if _, ok := c.Reserve(JobSlot); !ok {
			t.Fatalf("reserve %d failed below cap 3", i+1)
		}
	}
	if _, ok := c.Reserve(JobSlot); ok {
		t.Fatal("reserve succeeded at cap 3")
	}
	checkTreeCapacityError(t, c.treeCapacityErrorFor(nil), treeCapacityError{cap: 3, jobs: 3})
}

func TestTreeCapacityErrorOccupancyClause(t *testing.T) {
	t.Parallel()
	tree, drive := NewTreeCounter(0), NewTreeCounter(DefaultMaxConcurrentDriveTurns)
	for range 12 {
		tree.Reserve(JobSlot)
	}
	for range 4 {
		drive.Reserve(DriveSlot)
	}
	checkTreeCapacityError(t, tree.treeCapacityErrorFor(drive), treeCapacityError{cap: 50, jobs: 12, drives: 4})
}

func TestTreeCapacityErrorForReadsDriveBudget(t *testing.T) {
	t.Parallel()
	tree, drive := NewTreeCounter(50), NewTreeCounter(DefaultMaxConcurrentDriveTurns)
	tree.Reserve(JobSlot)
	for range 3 {
		drive.Reserve(DriveSlot)
	}
	checkTreeCapacityError(t, tree.treeCapacityErrorFor(drive), treeCapacityError{cap: 50, jobs: 1, drives: 3})
}

func checkTreeCapacityError(t *testing.T, err error, want treeCapacityError) {
	t.Helper()
	var got *treeCapacityError
	if !errors.Is(err, ErrTreeAtCapacity) || !errors.As(err, &got) || *got != want {
		t.Fatalf("capacity error = %#v, want %#v matching ErrTreeAtCapacity", err, want)
	}
}
