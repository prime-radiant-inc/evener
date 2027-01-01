package supervision

import "testing"

// TestTreeCounterReserveRelease verifies the atomic check-and-reserve logic:
// 16 reservations succeed at cap 16, the 17th fails, releasing one allows
// another to succeed.
func TestTreeCounterReserveRelease(t *testing.T) {
	t.Parallel()
	c := NewTreeCounter(16)

	// Reserve up to cap (16) — all must succeed.
	held := make([]*TreeReservation, 0, 16)
	for i := range 16 {
		reservation := c.Reserve(SlotKindJob)
		if reservation == nil {
			t.Fatalf("reserve %d: expected a reservation (under cap), got nil", i+1)
		}
		held = append(held, reservation)
	}

	// 17th reservation must fail — at cap.
	if reservation := c.Reserve(SlotKindJob); reservation != nil {
		t.Fatal("reserve 17: expected nil (at cap), got a reservation")
	}

	// Release one slot.
	held[0].Release()

	// Now one reservation should succeed again.
	if reservation := c.Reserve(SlotKindJob); reservation == nil {
		t.Fatal("reserve after release: expected a reservation, got nil")
	}
}

// TestTreeCounterOccupancyByKind pins the per-kind occupancy accounting: job
// and drive reservations are counted separately, release decrements only its
// own kind, and release stays idempotent.
func TestTreeCounterOccupancyByKind(t *testing.T) {
	t.Parallel()
	c := NewTreeCounter(4)
	job := c.Reserve(SlotKindJob)
	if job == nil {
		t.Fatal("job reserve failed")
	}
	drive := c.Reserve(SlotKindDrive)
	if drive == nil {
		t.Fatal("drive reserve failed")
	}
	total, jobs, drives, limit := c.Occupancy()
	if total != 2 || jobs != 1 || drives != 1 || limit != 4 {
		t.Fatalf("occupancy = (%d, %d, %d, %d), want (2, 1, 1, 4)", total, jobs, drives, limit)
	}
	job.Release()
	job.Release() // a stray double release must not drive jobs negative
	total, jobs, drives, _ = c.Occupancy()
	if total != 1 {
		t.Fatalf("total = %d after job release, want 1", total)
	}
	if jobs != 0 {
		t.Fatalf("jobs = %d after release, want 0", jobs)
	}
	if drives != 1 {
		t.Fatalf("drives = %d after job release, want 1", drives)
	}
}

// TestCovTreeReservationRelease covers treeReservation.Release: nil receiver
// and double-release.
func TestCovTreeReservationRelease(t *testing.T) {
	t.Parallel()
	// nil receiver — no panic.
	var r *TreeReservation
	r.Release()

	// Normal release.
	counter := NewTreeCounter(1)
	held := counter.Reserve(SlotKindJob)
	if held == nil {
		t.Fatal("failed to reserve available job slot")
	}
	total, jobs, _, _ := counter.Occupancy()
	if total != 1 || jobs != 1 {
		t.Fatalf("occupied counter = (total=%d, jobs=%d), want (1, 1)", total, jobs)
	}
	held.Release()
	// The slot should have been released (counter back to available).
	total, jobs, _, _ = counter.Occupancy()
	if total != 0 || jobs != 0 {
		t.Fatalf("after release = (total=%d, jobs=%d), want (0, 0)", total, jobs)
	}

	// Double release — should not release twice.
	held.Release()
	total, jobs, _, _ = counter.Occupancy()
	if total != 0 || jobs != 0 {
		t.Fatalf("after double release = (total=%d, jobs=%d), want (0, 0)", total, jobs)
	}
}

// TestTreeCounterNextReleaseClosesOnRelease pins the wake-on-release ordering:
// a channel read before a refused reserve closes only when a release follows,
// after the occupancy is returned, and the next read gets a fresh channel.
func TestTreeCounterNextReleaseClosesOnRelease(t *testing.T) {
	t.Parallel()
	c := NewTreeCounter(1)
	held := c.Reserve(SlotKindJob)
	if held == nil {
		t.Fatal("reserve failed below cap")
	}
	if c.Reserve(SlotKindJob) != nil {
		t.Fatal("reserve succeeded at cap")
	}
	released := c.NextRelease()
	select {
	case <-released:
		t.Fatal("next-release channel closed before a release")
	default:
	}
	held.Release()
	select {
	case <-released:
	default:
		t.Fatal("next-release channel did not close on release")
	}
	if total, _, _, _ := c.Occupancy(); total != 0 {
		t.Fatalf("occupancy after release = %d, want 0", total)
	}
	if next := c.NextRelease(); next == released {
		t.Fatal("NextRelease reused a channel already closed by release")
	}
}
