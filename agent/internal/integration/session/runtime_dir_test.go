package session_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

func TestRuntimeDir_ProjectIdentity(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdg)

	workDir := t.TempDir()
	wantProject, err := identifier.ResolveProject(workDir)
	if err != nil {
		t.Fatal(err)
	}
	gotProject, got, err := agent.RuntimeDir(workDir, "")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(xdg, "evener", "projects", wantProject.ID)
	if gotProject != wantProject || got != want {
		t.Fatalf("RuntimeDir project/path = %#v, %q; want project and %q", gotProject, got, want)
	}
}

func TestRuntimeDir_NonexistentPathReturnsError(t *testing.T) {
	t.Parallel()
	if _, _, err := agent.RuntimeDir(filepath.Join(t.TempDir(), "missing"), ""); err == nil {
		t.Fatal("RuntimeDir(nonexistent) returned nil error")
	}
}

func TestRuntimeDir_Override(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/should/not/use/this")

	override := "/custom/state/dir"
	project, got, err := agent.RuntimeDir(filepath.Join(t.TempDir(), "missing"), override)
	if err != nil || got != override || project != (identifier.Project{}) {
		t.Fatalf("RuntimeDir with override = %#v, %q, %v; want zero project, %q, nil", project, got, err, override)
	}
}

func TestCacheDir_WithXDG(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", xdg)

	got := agent.CacheDir()
	want := filepath.Join(xdg, "evener")
	if got != want {
		t.Fatalf("CacheDir with XDG:\n  got  %q\n  want %q", got, want)
	}
}

func TestCacheDir_Default(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "")

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	got := agent.CacheDir()
	want := filepath.Join(home, ".cache", "evener")
	if got != want {
		t.Fatalf("CacheDir default:\n  got  %q\n  want %q", got, want)
	}
}

// With no state home and no home directory the project state directory is an
// error rather than a temp-dir guess; an explicit override still needs neither,
// and the directory resolves again once a home exists.
func TestRuntimeDir_NoStateHomeIsAnError(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no home
	workDir := t.TempDir()

	if _, dir, err := agent.RuntimeDir(workDir, ""); !errors.Is(err, userdirs.ErrNoStateHome) || dir != "" {
		t.Fatalf("RuntimeDir = %q, %v, want ErrNoStateHome", dir, err)
	}
	if _, err := agent.RuntimeDirForProjectWithStateHome(identifier.Project{ID: "p"}, ""); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("RuntimeDirForProjectWithStateHome error = %v, want ErrNoStateHome", err)
	}
	if _, dir, err := agent.RuntimeDir(workDir, "/override"); err != nil || dir != "/override" {
		t.Fatalf("RuntimeDir override = %q, %v", dir, err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	project, dir, err := agent.RuntimeDir(workDir, "")
	if want := filepath.Join(home, ".local", "state", "evener", "projects", project.ID); err != nil || dir != want {
		t.Fatalf("RuntimeDir after the home returned = %q, %v, want %q", dir, err, want)
	}
}

// An explicit state home names the state tree, whatever $XDG_STATE_HOME holds.
func TestRuntimeDirWithStateHome_ExplicitStateHomeWinsOverTheEnvironment(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	explicit := t.TempDir()

	project, got, err := agent.RuntimeDirWithStateHome(t.TempDir(), "", explicit)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(explicit, "evener", "projects", project.ID); got != want {
		t.Fatalf("RuntimeDirWithStateHome = %q, want %q", got, want)
	}
}

// A daemon with no home directory still gets a cache directory, under the OS
// temp directory.
func TestCacheDir_NoHomeFallsBackToTempDir(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "")

	got := agent.CacheDir()
	if want := filepath.Join(os.TempDir(), ".cache", "evener"); got != want {
		t.Fatalf("CacheDir without a home = %q, want %q", got, want)
	}
}
