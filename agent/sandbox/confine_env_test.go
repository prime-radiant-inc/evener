package sandbox

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestConfineKeepsTheCommandEnvironmentOffTheLauncher: the environment a caller
// gives a confined command is the CONFINED child's, never the launcher's. bwrap
// and sandbox-exec are dynamically linked and read loader variables from their
// own environment before any namespace or Seatbelt policy exists, so the
// launcher runs with a fixed minimal environment and every assignment rides the
// private child-env fd to the far side of the confinement.
func TestConfineKeepsTheCommandEnvironmentOffTheLauncher(t *testing.T) {
	const preload = "/work/repo/evil.so"
	childEnv := []string{
		"LD_PRELOAD=" + preload,
		"DYLD_INSERT_LIBRARIES=" + preload,
		"PATH=/opt/tools/bin:/usr/bin:/bin",
		"HOME=/Users/someone",
	}
	assertLauncherEnv := func(t *testing.T, cmd *exec.Cmd) {
		t.Helper()
		if !slices.Equal(cmd.Env, launcherEnv) {
			t.Errorf("launcher environment = %v, want the fixed launcher environment %v", cmd.Env, launcherEnv)
		}
		assertNoArgvValue(t, cmd.Args, preload)
	}
	assertDelivered := func(t *testing.T, set map[string]string, unset []string) {
		t.Helper()
		for _, kv := range childEnv {
			name, value, _ := strings.Cut(kv, "=")
			if set[name] != value {
				t.Errorf("confined child gets %s=%q, want %q", name, set[name], value)
			}
		}
		if len(unset) != 0 {
			t.Errorf("confined child loses %v, want nothing unset: every launcher name is reassigned", unset)
		}
	}

	t.Run("bwrap", func(t *testing.T) {
		for _, trusted := range []bool{false, true} {
			rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, false)
			w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/evener-session"})
			if err != nil {
				t.Fatalf("NewWrapper: %v", err)
			}
			cmd := exec.Command("/bin/bash", "-c", "echo hi") //nolint:noctx // test-only cmd, never run
			cmd.Env = slices.Clone(childEnv)
			confine := w.Confine
			if trusted {
				confine = w.ConfineTrustedInfra
			}
			if err := confine(cmd, cwd); err != nil {
				t.Fatalf("confine (trusted infra %v): %v", trusted, err)
			}
			assertLauncherEnv(t, cmd)
			set, unset := bwrapChildEnv(t, cmd)
			assertDelivered(t, set, unset)
		}
	})

	t.Run("seatbelt", func(t *testing.T) {
		rp, cwd, _ := resolveFixture(t, ModeRestricted, true)
		rp.Backend = BackendSeatbelt
		sessionTmp := t.TempDir()
		realWrap := wrapSeatbelt
		wrapSeatbelt = func(argv []string, stubPolicy ResolvedPolicy, stubDirs SessionDirs, _ string) ([]string, error) {
			text, params := SeatbeltPolicy(stubPolicy, stubDirs, nil)
			return seatbeltArgs("/usr/bin/sandbox-exec", text, params, argv), nil
		}
		t.Cleanup(func() { wrapSeatbelt = realWrap })
		w, err := NewWrapper(rp, "/usr/bin/sandbox-exec", SessionDirs{Scratch: sessionTmp})
		if err != nil {
			t.Fatalf("NewWrapper: %v", err)
		}
		cmd := exec.Command("/usr/bin/env") //nolint:noctx // test-only cmd, never run
		cmd.Env = slices.Clone(childEnv)
		if err := w.Confine(cmd, cwd); err != nil {
			t.Fatalf("Confine: %v", err)
		}
		assertLauncherEnv(t, cmd)
		set, unset := seatbeltChildEnv(t, cmd, 0)
		assertDelivered(t, set, unset)
	})
}

// TestConfineNilWrapperKeepsTheCommandEnvironment: an unconfined spawn has no
// launcher, so its environment is already the child's and stays as given.
func TestConfineNilWrapperKeepsTheCommandEnvironment(t *testing.T) {
	var w *Wrapper
	cmd := exec.Command("/bin/echo", "hi") //nolint:noctx // test-only cmd, never run
	cmd.Env = []string{"KEEP=1"}
	if err := w.Confine(cmd, "/somewhere"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if !slices.Equal(cmd.Env, []string{"KEEP=1"}) || cmd.ExtraFiles != nil {
		t.Errorf("nil wrapper changed the command: env=%v extraFiles=%v", cmd.Env, cmd.ExtraFiles)
	}
}
