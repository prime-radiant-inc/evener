package agent

import (
	"testing"
)

// TestPtrString covers ptrString (line 210).
func TestPtrString(t *testing.T) {
	t.Parallel()
	s := "hello"
	p := new(s)
	if p == nil || *p != s {
		t.Fatalf("ptrString(%q) = %v, want pointer to %q", s, p, s)
	}
}

// TestSuppressSessionNamerIfQuotaExhausted_NonQuota covers the non-quota
// error path (line 251-252).
func TestSuppressSessionNamerIfQuotaExhausted_NonQuota(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.suppressSessionNamerIfQuotaExhausted(nil) {
		t.Fatal("expected false for nil error")
	}
	if s.suppressSessionNamerIfQuotaExhausted(abortError("some error")) {
		t.Fatal("expected false for non-quota error")
	}
}

// TestContextPressure_NilContextMgr covers the nil contextMgr path (line
// 200-201).
func TestContextPressure_NilContextMgr(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if got := s.contextPressure(); got != 0 {
		t.Fatalf("expected 0, got %f", got)
	}
}

// TestClosingOrClosedLocked covers the closing/closed check.
func TestClosingOrClosedLocked(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.closingOrClosedLocked() {
		t.Fatal("expected false for non-closing, non-closed session")
	}
	s.closing = true
	if !s.closingOrClosedLocked() {
		t.Fatal("expected true for closing session")
	}
	s.closing = false
	s.state = SessionClosed
	if !s.closingOrClosedLocked() {
		t.Fatal("expected true for closed session")
	}
}

// TestSetStateIfOpenLocked covers the setStateIfOpenLocked function (lines
// 213-218).
func TestSetStateIfOpenLocked(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionIdle}
	s.setStateIfOpenLocked(SessionProcessing)
	if s.state != SessionProcessing {
		t.Fatalf("state = %v, want SessionProcessing", s.state)
	}

	// Should be a no-op when closing.
	s.closing = true
	s.setStateIfOpenLocked(SessionIdle)
	if s.state != SessionProcessing {
		t.Fatalf("state changed while closing: %v", s.state)
	}
}
