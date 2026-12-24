package doctor

import (
	"errors"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/envvars/userdirs"
)

func TestResolveStateBase_Precedence(t *testing.T) {
	t.Setenv("EVENER_STATE_DIR", "/env/evenerstate")
	t.Setenv("XDG_STATE_HOME", "/env/xdg")

	if got, err := ResolveStateBase("/flag/dir"); err != nil || got != "/flag/dir" {
		t.Errorf("flag should win: got %q, %v", got, err)
	}
	if got, err := ResolveStateBase(""); err != nil || got != "/env/evenerstate" {
		t.Errorf("EVENER_STATE_DIR should win over XDG: got %q, %v", got, err)
	}

	t.Setenv("EVENER_STATE_DIR", "")
	if got, err := ResolveStateBase(""); err != nil || got != "/env/xdg" {
		t.Errorf("XDG_STATE_HOME should be used when EVENER_STATE_DIR empty: got %q, %v", got, err)
	}
}

func TestResolveStateBase_NoStateHomeIsAnError(t *testing.T) {
	t.Setenv("EVENER_STATE_DIR", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no home

	if got, err := ResolveStateBase(""); !errors.Is(err, userdirs.ErrNoStateHome) || got != "" {
		t.Errorf("got %q, %v, want ErrNoStateHome", got, err)
	}
	if got, err := ResolveStateBase("/flag/dir"); err != nil || got != "/flag/dir" {
		t.Errorf("an explicit --state-dir needs no home: got %q, %v", got, err)
	}
}

// With no flag and neither env knob set, the state base falls back to
// ~/.local/state.
func TestResolveStateBase_DefaultFallback(t *testing.T) {
	t.Setenv("EVENER_STATE_DIR", "")
	t.Setenv("XDG_STATE_HOME", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	got, err := ResolveStateBase("")
	if want := filepath.Join(home, ".local", "state"); err != nil || got != want {
		t.Errorf("default = %q, %v, want %q", got, err, want)
	}
}
