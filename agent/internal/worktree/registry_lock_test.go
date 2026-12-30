package worktree

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
)

// Git creates the registry and reports the effective marker after each edit.
func newLockedLane(t *testing.T, reason string) (main, lane string, files *execenv.LocalExecutionEnvironment) {
	t.Helper()
	main, lane = gittest.NewLinkedWorktree(t)
	gittest.Run(t, main, "worktree", "lock", "--reason", reason, lane)
	files = execenv.NewLocalExecutionEnvironment(main)
	t.Cleanup(files.Cleanup)
	return main, lane, files
}

func requireLaneMarker(t *testing.T, lane, want string) {
	t.Helper()
	out := gittest.Run(t, lane, "worktree", "list", "--porcelain")
	entry, ok := EntryAt(ParsePorcelain(out), lane)
	if !ok || entry.Locked != (want != "") || entry.LockReason != want {
		t.Fatalf("lane %q: listed=%v, locked=%v reason=%q, want marker %q", lane, ok, entry.Locked, entry.LockReason, want)
	}
}

// Releasing a marker needs the same write authority as the sandboxed
// `git worktree remove` that follows. Without it the marker stays put.
func TestReleaseStrandedOwnMarker_HonorsTheControlPolicy(t *testing.T) {
	t.Parallel()
	own := FormatSessionMarker("owner")
	main, lane, files := newLockedLane(t, own)
	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly}, sandbox.HostFacts{
		OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true,
	}, main)
	if err != nil {
		t.Fatal(err)
	}
	files.Sandbox = &policy
	if err := files.UseControlPolicy(main); err != nil {
		t.Fatal(err)
	}
	unexpected := func(s string) { t.Fatalf("unexpected handoff or warning: %s", s) }
	if released, err := ReleaseClaimedLock(files, lane, Marker{SessionID: "other"}, unexpected, nil, unexpected); released || err != nil {
		t.Fatalf("foreign marker reached the write probe: released=%v, err=%v", released, err)
	}
	var denied *sandbox.DeniedError
	if released, err := ReleaseClaimedLock(files, lane, Marker{SessionID: "owner"}, unexpected, nil, unexpected); released || !errors.As(err, &denied) {
		t.Fatalf("release = (%v, %v), want a control policy refusal", released, err)
	}
	if err := RewriteLaneLock(files, lane, own, FormatSessionMarker("replacement"), unexpected); !errors.As(err, &denied) {
		t.Fatalf("transfer = %v, want a control policy refusal", err)
	}
	requireLaneMarker(t, lane, own)
}

func TestClaimedLockRollback(t *testing.T) {
	t.Parallel()
	expected := Marker{SessionID: "parent", DelegateID: "delegate"}
	reason := FormatDelegateMarker(expected.DelegateID, expected.SessionID)
	lockedLane := func(t *testing.T) (lane, dir string, files *execenv.LocalExecutionEnvironment) {
		t.Helper()
		main, lane, files := newLockedLane(t, reason)
		dir, ok := RegistryEntry(main, CanonicalOrClean(lane))
		if !ok {
			t.Fatal("missing registry entry")
		}
		return lane, dir, files
	}
	for _, tc := range []struct {
		name, replacement string
		readError         bool
	}{
		{"different parent", FormatDelegateMarker(expected.DelegateID, "other") + "\n", false},
		{"different delegate", FormatDelegateMarker("other", expected.SessionID) + "\n", false},
		{"unreadable replacement", strings.Repeat("x", 1<<20), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lane, dir, files := lockedLane(t)
			locked := filepath.Join(dir, "locked")
			before := func(string) {
				if err := os.WriteFile(locked, []byte(tc.replacement), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			recheck := func() bool {
				t.Fatal("rechecked a replacement lock")
				return false
			}
			released, err := ReleaseClaimedLock(files, lane, expected, before, recheck, func(s string) { t.Error(s) })
			if released || (err != nil) != tc.readError {
				t.Fatalf("release = (%v, %v), want rollback with read error=%v", released, err, tc.readError)
			}
			if got, err := os.ReadFile(locked); err != nil || string(got) != tc.replacement {
				t.Fatalf("restored %d bytes: %v", len(got), err)
			}
		})
	}
	t.Run("a lock taken during recheck wins", func(t *testing.T) {
		main, lane, files := newLockedLane(t, reason)
		other := FormatSessionMarker("other")
		recheck := func() bool {
			gittest.Run(t, main, "worktree", "lock", "--reason", other, lane)
			return false
		}
		if released, err := ReleaseClaimedLock(files, lane, expected, nil, recheck, func(s string) { t.Error(s) }); released || err != nil {
			t.Fatalf("release = (%v, %v), want an abandoned release", released, err)
		}
		requireLaneMarker(t, lane, other)
	})
	for _, allow := range []bool{false, true} {
		name := "a missing claim prevents rollback"
		if allow {
			name = "a missing claim only warns after release"
		}
		t.Run(name, func(t *testing.T) {
			lane, dir, files := lockedLane(t)
			recheck := func() bool {
				claims, err := fs.Glob(os.DirFS(dir), "locked.orphan-release-*")
				if err != nil || len(claims) != 1 {
					t.Fatalf("claims = %v, %v", claims, err)
				}
				if err := os.Remove(filepath.Join(dir, claims[0])); err != nil {
					t.Fatal(err)
				}
				return allow
			}
			warnings := 0
			released, err := ReleaseClaimedLock(files, lane, expected, nil, recheck, func(string) { warnings++ })
			if allow {
				if !released || err != nil || warnings != 1 {
					t.Fatalf("release = (%v, %v), warnings = %d", released, err, warnings)
				}
			} else if released || !errors.Is(err, fs.ErrNotExist) || warnings != 0 {
				t.Fatalf("rollback = (%v, %v), warnings = %d", released, err, warnings)
			}
			requireLaneMarker(t, lane, "")
		})
	}
}

func TestRestoreLockMarkerAfterCollectionFailure(t *testing.T) {
	t.Parallel()
	owner := Marker{SessionID: "owner"}
	reason := FormatSessionMarker(owner.SessionID)
	main, lane, files := newLockedLane(t, reason)
	warn := func(s string) { t.Error(s) }
	if released, err := ReleaseClaimedLock(files, lane, owner, nil, nil, warn); !released || err != nil {
		t.Fatalf("release = (%v, %v)", released, err)
	}
	requireLaneMarker(t, lane, "")
	RestoreLockMarker(files, lane, reason, "stranded own", warn)
	requireLaneMarker(t, lane, reason)
	RestoreLockMarker(files, lane, FormatSessionMarker("older"), "stranded own", warn)
	requireLaneMarker(t, lane, reason)
	gittest.Run(t, main, "worktree", "unlock", lane)
	gittest.Run(t, main, "worktree", "remove", lane)
	RestoreLockMarker(files, lane, reason, "stranded own", warn)
	warnings := 0
	RestoreLockMarker(files, main, reason, "stranded own", func(string) { warnings++ })
	if warnings != 1 {
		t.Fatalf("invalid registry pointer produced %d warnings, want one", warnings)
	}
}
