package sandbox

import (
	"testing"
)

// TestSessionScratchRetain_Nil covers the nil-receiver path in Retain
// (line 75-76).
func TestSessionScratchRetain_Nil(t *testing.T) {
	var s *SessionScratch
	if err := s.Retain(); err != nil {
		t.Errorf("Retain on nil SessionScratch = %v, want nil", err)
	}
}

// TestSessionScratchRetain_NilLease covers the nil-lease path in Retain
// (line 75-76): a non-nil SessionScratch with a nil lease returns nil.
func TestSessionScratchRetain_NilLease(t *testing.T) {
	s := &SessionScratch{lease: nil}
	if err := s.Retain(); err != nil {
		t.Errorf("Retain with nil lease = %v, want nil", err)
	}
}
