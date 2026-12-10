package selfupdate

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// The web UI's update path is Upgrade, so the fallback must be exercised
// through it: a helper-only test would still pass if Upgrade stopped using
// the helper and the update failed before downloading the release.
func TestUpgradeInstallsWhenAmbientTempDirIsGone(t *testing.T) {
	archive := releaseArchive(t, "evener_linux_amd64")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "checksums.txt") {
			sum := sha256.Sum256(archive)
			_, _ = fmt.Fprintf(w, "%x  evener_linux_amd64.tar.gz\n", sum)
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archive)
	}))
	t.Cleanup(server.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "xdg"))
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "reclaimed", "tmp"))
	prefix := filepath.Join(t.TempDir(), ".local")
	result, err := Upgrade(t.Context(), Options{
		Requested:      "",
		CurrentChannel: "snapshot",
		Prefix:         prefix,
		GOOS:           "linux",
		GOARCH:         "amd64",
		RepoURL:        server.URL,
	})
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}

	installed := filepath.Join(prefix, "share", "evener", "bin", "evener")
	if _, err := os.Stat(installed); err != nil {
		t.Fatalf("installed binary %s: %v", installed, err)
	}
	if len(result.Installed) == 0 {
		t.Fatal("Upgrade reported no installed binaries")
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("UserCacheDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "evener", "upgrade")); err != nil {
		t.Fatalf("upgrade did not fall back to the user cache dir: %v", err)
	}
}
