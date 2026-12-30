package agent

import (
	"testing"
)

// TestHasPendingRootDelegateAttentionNilGuard covers the nil-session guard.
func TestHasPendingRootDelegateAttentionNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.hasPendingRootDelegateAttention() {
		t.Fatal("nil session should return false")
	}
}

// TestIsRootDelegateAttentionReceiverNilGuard covers the nil-session and
// nil-controller guards.
func TestIsRootDelegateAttentionReceiverNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.isRootDelegateAttentionReceiver() {
		t.Fatal("nil session should return false")
	}
	// Session without delegate controller returns false — create a bare
	// session that never initialized a delegate controller.
	s2 := &Session{}
	if s2.isRootDelegateAttentionReceiver() {
		t.Fatal("session without controller should return false")
	}
}

// TestHasPendingDelegateAttentionArmRetryNilGuard covers the nil-session guard.
func TestHasPendingDelegateAttentionArmRetryNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.hasPendingDelegateAttentionArmRetry() {
		t.Fatal("nil session should return false")
	}
}

// TestPendingDelegateAttentionIDsNilGuard covers the nil-session guard.
func TestPendingDelegateAttentionIDsNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	ids, err := s.pendingDelegateAttentionIDs()
	if err != nil || ids != nil {
		t.Fatalf("nil session: ids=%v err=%v", ids, err)
	}
}

// TestFinishRootDelegateAttentionTurnEmptyIDs covers the empty-ids early-return.
func TestFinishRootDelegateAttentionTurnEmptyIDs(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if err := s.finishRootDelegateAttentionTurn(nil, nil); err != nil {
		t.Fatalf("empty ids: %v", err)
	}
	if err := s.finishRootDelegateAttentionTurn([]string{}, nil); err != nil {
		t.Fatalf("empty slice: %v", err)
	}
}
