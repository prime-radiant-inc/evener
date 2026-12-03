package testperm

import (
	"errors"
	"testing"
)

// TestSkipUnlessEnforced pins the verdict the probes hand the skip decision: an
// access that succeeded means the host bypasses POSIX mode bits and the test
// must skip; an access the host denied must run the test in full.
func TestSkipUnlessEnforced(t *testing.T) {
	var skips int
	skipf := func(string, ...any) { skips++ }

	skipUnlessEnforced(skipf, "probe", errors.New("permission denied"))
	if skips != 0 {
		t.Fatalf("skips = %d after a denied access, want 0", skips)
	}

	skipUnlessEnforced(skipf, "probe", nil)
	if skips != 1 {
		t.Fatalf("skips = %d after an allowed access, want 1", skips)
	}
}

// TestRequireUnwritableDirEnforced exercises the write probe on this host: it
// runs to completion where the host enforces directory write denial and skips
// where it bypasses it.
func TestRequireUnwritableDirEnforced(t *testing.T) {
	RequireUnwritableDirEnforced(t)
}

// TestRequireUnreadablePathEnforced exercises the read probes on this host: it
// runs to completion where the host enforces read/traverse denial and skips
// where it bypasses it.
func TestRequireUnreadablePathEnforced(t *testing.T) {
	RequireUnreadablePathEnforced(t)
}
