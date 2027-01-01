package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/supervision"
)

// TestReserveTreeSlot_NilSession covers the nil-session guard (line 176).
func TestReserveTreeSlot_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	slot, ok := s.reserveTreeSlot(supervision.SlotKindJob)
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil session")
	}
}

// TestReserveTreeSlot_NilCounter covers the nil-counter guard (line 176).
func TestReserveTreeSlot_NilCounter(t *testing.T) {
	t.Parallel()
	s := &Session{}
	slot, ok := s.reserveTreeSlot(supervision.SlotKindJob)
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil counter")
	}
}

// TestReserveDriveSlot_NilSession covers the nil-session guard (line 216).
func TestReserveDriveSlot_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil session")
	}
}

// TestReserveDriveSlot_NilCounter covers the nil-counter guard (line 216).
func TestReserveDriveSlot_NilCounter(t *testing.T) {
	t.Parallel()
	s := &Session{}
	slot, ok := s.reserveDriveSlot()
	if slot != nil || !ok {
		t.Fatal("expected nil slot and ok=true for nil counter")
	}
}
