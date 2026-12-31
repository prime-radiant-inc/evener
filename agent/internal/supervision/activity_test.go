package supervision

import "testing"

func TestNewJobActivityClock_EmptyRoot(t *testing.T) {
	t.Parallel()
	if got := NewJobActivityClock(""); got != nil {
		t.Fatal("expected nil for empty rootSessionID")
	}
	if got := NewJobActivityClock("   "); got != nil {
		t.Fatal("expected nil for whitespace rootSessionID")
	}
}

func TestNewJobActivityClock_Valid(t *testing.T) {
	t.Parallel()
	c := NewJobActivityClock("root1")
	if c == nil {
		t.Fatal("expected non-nil for valid rootSessionID")
	}
	if got := c.RootID("fallback"); got != "root1" {
		t.Fatalf("rootSessionID = %q, want root1", got)
	}
}

func TestJobActivityClock_NextRevision_NilClock(t *testing.T) {
	t.Parallel()
	var c *JobActivityClock
	if id, rev, ok := c.NextRevision(); id != "" || rev != 0 || ok {
		t.Fatalf("nil clock returned (%q, %d, %v)", id, rev, ok)
	}
}

func TestJobActivityClock_EnsureAtLeast_NilClock(t *testing.T) {
	t.Parallel()
	var c *JobActivityClock
	if got := c.EnsureAtLeast(100); got != 0 {
		t.Fatalf("expected 0 for nil clock, got %d", got)
	}
}

func TestActivityCurrentRootRevision(t *testing.T) {
	t.Parallel()
	var c *JobActivityClock
	if got := c.Revision(); got != 0 {
		t.Fatalf("nil clock: %d, want 0", got)
	}
	c = NewJobActivityClock("root")
	if got := c.EnsureAtLeast(7); got != 7 {
		t.Fatalf("restored revision = %d, want 7", got)
	}
	if id, rev, ok := c.NextRevision(); !ok || id != "root" || rev != 8 {
		t.Fatalf("next revision = (%q, %d, %v)", id, rev, ok)
	}
	if got := c.EnsureAtLeast(4); got != 8 || c.Revision() != 8 {
		t.Fatalf("stale restore returned %d, clock at %d", got, c.Revision())
	}
}

func TestActivityCurrentRootID(t *testing.T) {
	t.Parallel()
	var c *JobActivityClock
	if got := c.RootID(" fallback "); got != "fallback" {
		t.Fatalf("nil clock: %q, want fallback", got)
	}
	if got := c.RootID(""); got != "" {
		t.Fatalf("nil clock empty fallback: %q", got)
	}
}
