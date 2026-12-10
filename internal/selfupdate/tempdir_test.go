package selfupdate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUpgradeTempDirUsesAmbientTempDir(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	dir, err := upgradeTempDir()
	if err != nil {
		t.Fatalf("upgradeTempDir: %v", err)
	}
	if filepath.Dir(dir) != tmp {
		t.Fatalf("temp dir = %q; want a child of TMPDIR %q", dir, tmp)
	}
}

func TestUpgradeTempDirFallsBackWhenAmbientTempDirIsGone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "xdg"))
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "reclaimed", "tmp"))
	dir, err := upgradeTempDir()
	if err != nil {
		t.Fatalf("upgradeTempDir: %v", err)
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("UserCacheDir: %v", err)
	}
	wantBase := filepath.Join(cacheDir, "evener", "upgrade")
	if filepath.Dir(dir) != wantBase {
		t.Fatalf("temp dir = %q; want a child of %q", dir, wantBase)
	}
}

func TestUpgradeTempDirRejectsUnusableAmbientTempDir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", file)
	if _, err := upgradeTempDir(); err == nil {
		t.Fatal("expected an error when TMPDIR is not a directory")
	}
}
