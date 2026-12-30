//go:build unix

package main

import (
	"bytes"
	"os"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
)

// confineScratchWorldBases keeps the startup reclaim from walking the machine's
// real /tmp and /var/tmp. The reclaim takes its bases from
// sandbox.SweepCrashedSessionScratch, which also walks the world-usable host temps a
// session temp directory may live in — bases these tests cannot redirect with
// TMPDIR. A stale temp directory there that this process can lock but not fully
// remove (a foreign nested 0700 subtree in the world-writable directory) would make the reclaim report a warning and turn every
// "no warnings" assertion below red, which AGENTS.md's determinism rule forbids.
func confineScratchWorldBases(t *testing.T) {
	t.Helper()
	t.Cleanup(sandbox.SetWorldTempBasesForTesting(nil))
}

// TestReclaimCrashedSessionScratchRemovesOnlyAbandonedScratch drives the startup
// reclaim over the temp dir a real session allocates in (TMPDIR here) with three
// real scratch directories: one retained past the reclaim window with no owner
// left, one whose owner still holds its lease, and one retained just now. Only
// the first belongs to nobody.
func TestReclaimCrashedSessionScratchRemovesOnlyAbandonedScratch(t *testing.T) {
	confineScratchWorldBases(t)
	base := t.TempDir()
	t.Setenv("TMPDIR", base)

	abandoned := newRetainedSessionScratch(t, base)
	fresh := newRetainedSessionScratch(t, base)
	live, err := sandbox.NewSessionScratch(base)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = live.Cleanup() })

	age(t, abandoned, live.Dir)

	var warnings bytes.Buffer
	reclaimCrashedSessionScratch(&warnings)

	if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
		t.Errorf("abandoned session scratch %q survived startup reclaim: %v", abandoned, err)
	}
	for _, dir := range []string{live.Dir, fresh} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("startup reclaim removed %q: %v", dir, err)
		}
	}
	if warnings.Len() != 0 {
		t.Errorf("startup reclaim reported a failure: %s", warnings.String())
	}
}

// age moves directories past the reclaim window.
func age(t *testing.T, dirs ...string) {
	t.Helper()
	stale := time.Now().Add(-48 * time.Hour)
	for _, dir := range dirs {
		if err := os.Chtimes(dir, stale, stale); err != nil {
			t.Fatalf("age %q: %v", dir, err)
		}
	}
}

// newRetainedSessionScratch allocates a session scratch directory and retains it
// exactly as session teardown does: the lease is released and the directory is
// left on disk for the reclaim to find.
func newRetainedSessionScratch(t *testing.T, base string) string {
	t.Helper()
	scratch, err := sandbox.NewSessionScratch(base)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	if err := scratch.Retain(); err != nil {
		t.Fatalf("Retain: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch.Dir) })
	return scratch.Dir
}
