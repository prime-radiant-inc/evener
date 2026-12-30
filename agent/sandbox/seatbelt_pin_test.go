package sandbox

import (
	"path/filepath"
	"strings"
	"testing"
)

// unlinkDenied reports whether the policy denies unlinking or renaming path
// itself, in every firmlink spelling it was defined under.
func unlinkDenied(text string, params []DirParam, path string) bool {
	_, rule, _ := strings.Cut(text, "(deny file-write-unlink")
	rule, _, _ = strings.Cut(rule, "\n")
	found := false
	for _, p := range params {
		if p.Path == path && strings.Contains(rule, " (literal (param "+quoteParam(p.Key)+"))") {
			found = true
		}
	}
	return found
}

// The Seatbelt profile pins each chosen writable root, the session's
// directories, and every directory between a writable root and a protected
// name, so protected names keep their place.
func TestSeatbeltPinsWritableRootsAndTheDirectoriesAboveProtectedNames(t *testing.T) {
	rp, cwd := seatbeltResolve(t, ModeWorkspaceWrite, true, MainCheckout)
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-scratch", Tmp: "/evener-session-tmp"}, identityCanon)
	for _, path := range []string{cwd, "/evener-session-scratch", "/evener-session-tmp", filepath.Join(cwd, ".git"), filepath.Join(cwd, ".git", "worktrees")} {
		if !unlinkDenied(text, params, path) {
			t.Errorf("%s is not pinned", path)
		}
	}
	if unlinkDenied(text, params, filepath.Join(cwd, ".git", "config")) {
		t.Error("a protected name is pinned rather than write-denied")
	}
}
