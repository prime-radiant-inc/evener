//go:build unix

package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

// A session started by a command of another session inherits that session's temp
// directory, which goes when that session ends. New named scratch goes in a base
// that stays, when one can be used. Scratch the session already has stays where
// it is.
func TestScratchBaseOfANestedSessionOutlivesTheOuterOne(t *testing.T) {
	outer := filepath.Join(UserTempDir(canonicalTempDir(t)), tmpTreeName, "OUTER")
	if err := os.MkdirAll(outer, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := sessionScratchTempDir
	sessionScratchTempDir = func() string { return outer }
	t.Cleanup(func() { sessionScratchTempDir = previous })
	parent := canonicalTempDir(t)
	if IsSessionScopedPath(parent) {
		// Only the lasting control must escape the inherited session tree.
		// Seatbelt can allow the checkout but deny writes to the host /tmp.
		dir, err := os.MkdirTemp("/tmp", "evener-lasting-")
		if err != nil {
			dir, err = os.MkdirTemp(".", ".evener-lasting-")
			if err != nil {
				t.Fatal(err)
			}
		}
		parent = CanonicalPath(dir)
		t.Cleanup(func() {
			if err := os.RemoveAll(parent); err != nil {
				t.Error(err)
			}
		})
	}
	lasting := worldDirUnder(t, parent, "world", 0o755)
	var unsandboxed *ResolvedPolicy
	for _, tc := range []struct {
		name  string
		world []string
		want  string
	}{
		{"another base serves", []string{lasting}, lasting},
		{"no other base", nil, outer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(SetWorldTempBasesForTesting(tc.world))
			got, err := unsandboxed.ScratchBase("", "", "ROOT", "NEW")
			if err != nil || got != tc.want {
				t.Errorf("new scratch goes in %s (%v), want %s", got, err, tc.want)
			}
		})
	}
	t.Cleanup(SetWorldTempBasesForTesting([]string{lasting}))
	s, err := OpenSessionScratch(outer, "ROOT", "KEPT")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Retain(); err != nil {
		t.Fatal(err)
	}
	if got, err := unsandboxed.ScratchBase("", "", "ROOT", "KEPT"); err != nil || got != outer {
		t.Errorf("the session's scratch is in %s, but it starts in %s (%v)", outer, got, err)
	}
}
