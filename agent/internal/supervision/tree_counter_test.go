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
		reservation := c.Reserve()
		if reservation == nil {
			t.Fatalf("reserve %d: expected a reservation (under cap), got nil", i+1)
		}
		held = append(held, reservation)
	}

	// 17th reservation must fail — at cap.
	if reservation := c.Reserve(); reservation != nil {
		t.Fatal("reserve 17: expected nil (at cap), got a reservation")
	}

	// Release one slot.
	held[0].Release()

	// Now one reservation should succeed again.
	if reservation := c.Reserve(); reservation == nil {
		t.Fatal("reserve after release: expected a reservation, got nil")
	}
}

// TestTreeCounterOccupancyByKind pins the resident occupancy accounting:
// reservations are counted, release decrements only its own reservation, and
// release stays idempotent.
func TestTreeCounterOccupancyByKind(t *testing.T) {
	t.Parallel()
	c := NewTreeCounter(4)
	first := c.Reserve()
	if first == nil {
		t.Fatal("first reserve failed")
	}
	second := c.Reserve()
	if second == nil {
		t.Fatal("second reserve failed")
	}
	inUse, limit := c.Occupancy()
	if inUse != 2 || limit != 4 {
		t.Fatalf("occupancy = (%d, %d), want (2, 4)", inUse, limit)
	}
	first.Release()
	first.Release() // a stray double release must not drive occupancy negative
	inUse, limit = c.Occupancy()
	if inUse != 1 {
		t.Fatalf("in use = %d after release, want 1", inUse)
	}
	if limit != 4 {
		t.Fatalf("limit = %d after release, want 4", limit)
	}
	second.Release()
	inUse, _ = c.Occupancy()
	if inUse != 0 {
		t.Fatalf("in use = %d after final release, want 0", inUse)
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
	held := counter.Reserve()
	if held == nil {
		t.Fatal("failed to reserve available job slot")
	}
	inUse, limit := counter.Occupancy()
	if inUse != 1 || limit != 1 {
		t.Fatalf("occupied counter = (inUse=%d, limit=%d), want (1, 1)", inUse, limit)
	}
	held.Release()
	// The slot should have been released (counter back to available).
	inUse, _ = counter.Occupancy()
	if inUse != 0 {
		t.Fatalf("after release inUse = %d, want 0", inUse)
	}

	// Double release — should not release twice.
	held.Release()
	inUse, _ = counter.Occupancy()
	if inUse != 0 {
		t.Fatalf("after double release inUse = %d, want 0", inUse)
	}
}

// TestTreeCounterNextReleaseClosesOnRelease pins the wake-on-release ordering:
// a channel read before a refused reserve closes only when a release follows,
// after the occupancy is returned, and the next read gets a fresh channel.
func TestTreeCounterNextReleaseClosesOnRelease(t *testing.T) {
	t.Parallel()
	c := NewTreeCounter(1)
	held := c.Reserve()
	if held == nil {
		t.Fatal("reserve failed below cap")
	}
	if c.Reserve() != nil {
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
	if inUse, _ := c.Occupancy(); inUse != 0 {
		t.Fatalf("occupancy after release = %d, want 0", inUse)
	}
	if next := c.NextRelease(); next == released {
		t.Fatal("NextRelease reused a channel already closed by release")
	}
}
