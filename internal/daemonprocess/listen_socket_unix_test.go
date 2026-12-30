//go:build linux || darwin

package daemonprocess

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testperm"
)

func shortTempRoot(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestListenPrivateSocketRootSelection(t *testing.T) {
	var config net.ListenConfig

	t.Run("valid owner-only XDG_RUNTIME_DIR", func(t *testing.T) {
		xdg := shortTempRoot(t, "evr-xdg-")
		t.Setenv("XDG_RUNTIME_DIR", xdg)
		ln, err := ListenPrivateSocket(t.Context(), config.Listen, "hub.sock")
		if err != nil {
			t.Fatal(err)
		}
		entryDir := filepath.Dir(ln.Addr().String())
		wantRoot := filepath.Join(xdg, "evr")
		if filepath.Dir(entryDir) != wantRoot {
			_ = ln.Close()
			t.Fatalf("socket dir %q not under %q", entryDir, wantRoot)
		}
		if err := ln.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		if _, err := os.Lstat(entryDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("entry dir remains after close: %v", err)
		}
	})

	t.Run("overlong XDG_RUNTIME_DIR falls back", func(t *testing.T) {
		base := shortTempRoot(t, "evr-long-")
		longDir := filepath.Join(base, strings.Repeat("x", maxUnixSocketPath))
		if err := os.MkdirAll(longDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_RUNTIME_DIR", longDir)
		ln, err := ListenPrivateSocket(t.Context(), config.Listen, "hub.sock")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		entryDir := filepath.Dir(ln.Addr().String())
		if filepath.Dir(entryDir) != privateFallbackRoot() {
			t.Fatalf("socket dir %q not under fallback %q", entryDir, privateFallbackRoot())
		}
	})

	t.Run("symlinked XDG_RUNTIME_DIR falls back", func(t *testing.T) {
		target := shortTempRoot(t, "evr-tgt-")
		linkParent := shortTempRoot(t, "evr-lnk-")
		link := filepath.Join(linkParent, "run")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_RUNTIME_DIR", link)
		ln, err := ListenPrivateSocket(t.Context(), config.Listen, "hub.sock")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		entryDir := filepath.Dir(ln.Addr().String())
		if filepath.Dir(entryDir) != privateFallbackRoot() {
			t.Fatalf("socket dir %q not under fallback %q", entryDir, privateFallbackRoot())
		}
	})

	t.Run("symlinked XDG_RUNTIME_DIR with trailing slash falls back", func(t *testing.T) {
		target := shortTempRoot(t, "evr-tgt-")
		linkParent := shortTempRoot(t, "evr-lnk-")
		link := filepath.Join(linkParent, "run")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_RUNTIME_DIR", link+string(filepath.Separator))
		ln, err := ListenPrivateSocket(t.Context(), config.Listen, "hub.sock")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		entryDir := filepath.Dir(ln.Addr().String())
		if filepath.Dir(entryDir) != privateFallbackRoot() {
			t.Fatalf("socket dir %q not under fallback %q", entryDir, privateFallbackRoot())
		}
	})

	t.Run("unwritable XDG_RUNTIME_DIR/evr falls back", func(t *testing.T) {
		testperm.RequireUnwritableDirEnforced(t)
		xdg := shortTempRoot(t, "evr-ro-")
		evr := filepath.Join(xdg, "evr")
		if err := os.Mkdir(evr, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(evr, 0o700) })
		t.Setenv("XDG_RUNTIME_DIR", xdg)
		ln, err := ListenPrivateSocket(t.Context(), config.Listen, "hub.sock")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		entryDir := filepath.Dir(ln.Addr().String())
		if filepath.Dir(entryDir) != privateFallbackRoot() {
			t.Fatalf("socket dir %q not under fallback %q", entryDir, privateFallbackRoot())
		}
	})

	t.Run("permissive XDG_RUNTIME_DIR falls back", func(t *testing.T) {
		xdg := shortTempRoot(t, "evr-perm-")
		if err := os.Chmod(xdg, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_RUNTIME_DIR", xdg)
		ln, err := ListenPrivateSocket(t.Context(), config.Listen, "hub.sock")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		entryDir := filepath.Dir(ln.Addr().String())
		if filepath.Dir(entryDir) != privateFallbackRoot() {
			t.Fatalf("socket dir %q not under fallback %q", entryDir, privateFallbackRoot())
		}
	})
}

func TestListenPrivateSocketReapsStaleEntriesAndPreservesLive(t *testing.T) {
	t.Parallel()
	root := shortTempRoot(t, "evr-reap-")
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	var config net.ListenConfig

	live, err := listenPrivateSocketIn(t.Context(), config.Listen, root, "live.sock", false, func() time.Time { return now }, privateSocketReapGrace, privateSocketReapBudget)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = live.Close() })
	liveDir := filepath.Dir(live.Addr().String())
	if err := os.Chtimes(liveDir, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	makeEntry := func(name string, mtime time.Time) string {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{socketLockFileName, "hub.sock"} {
			if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(dir, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	staleDir := makeEntry("111-stale", now.Add(-time.Minute))
	freshDir := makeEntry("222-fresh", now.Add(-2*time.Second))

	next, err := listenPrivateSocketIn(t.Context(), config.Listen, root, "new.sock", true, func() time.Time { return now }, 10*time.Second, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()

	if _, err := os.Lstat(staleDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale entry still exists: %v", err)
	}
	if _, err := os.Lstat(freshDir); err != nil {
		t.Errorf("fresh entry was removed: %v", err)
	}
	if _, err := os.Lstat(liveDir); err != nil {
		t.Errorf("live entry was removed: %v", err)
	}
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "unix", live.Addr().String())
	if err != nil {
		t.Fatalf("dial live listener after reap: %v", err)
	}
	_ = conn.Close()
}

func TestListenPrivateSocketReapsPastLockedEntriesWithOffset(t *testing.T) {
	t.Parallel()
	root := shortTempRoot(t, "evr-rot-")
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	old := now.Add(-time.Minute)

	makeLocked := func(name string) func() {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		f, err := acquirePrivateSocketLock(filepath.Join(dir, socketLockFileName))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			releasePrivateSocketLock(f)
			t.Fatal(err)
		}
		return func() { releasePrivateSocketLock(f) }
	}
	t.Cleanup(makeLocked("100-a"))
	t.Cleanup(makeLocked("100-b"))

	staleDir := filepath.Join(root, "999-stale")
	if err := os.Mkdir(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, socketLockFileName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(staleDir, old, old); err != nil {
		t.Fatal(err)
	}

	reapStalePrivateSocketsFrom(root, now, 10*time.Second, 1, 0)
	if _, err := os.Lstat(staleDir); err != nil {
		t.Fatalf("budget=1 from start=0 should not have reached %s: %v", staleDir, err)
	}
	reapStalePrivateSocketsFrom(root, now, 10*time.Second, 1, 2)
	if _, err := os.Lstat(staleDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale entry past locked prefix was not reaped from rotated start: %v", err)
	}
}

func TestListenPrivateSocketReapsKilledChildSocket(t *testing.T) {
	if root := os.Getenv("EVENER_SOCKET_HELPER_ROOT"); root != "" {
		var config net.ListenConfig
		ln, err := listenPrivateSocketIn(context.Background(), config.Listen, root, "child.sock", false, time.Now, privateSocketReapGrace, privateSocketReapBudget)
		if err != nil {
			os.Exit(2)
		}
		pipeW := os.NewFile(3, "milestone")
		if _, err := pipeW.WriteString(ln.Addr().String() + "\n"); err != nil {
			os.Exit(3)
		}
		_ = pipeW.Close()
		var buf [1]byte
		_, _ = os.Stdin.Read(buf[:])
		_ = ln.Close()
		return
	}

	t.Parallel()
	root := shortTempRoot(t, "evr-kill-")
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pipeR.Close() }()

	cmd := exec.Command(os.Args[0], "-test.run=^TestListenPrivateSocketReapsKilledChildSocket$")
	cmd.Env = append(os.Environ(), "EVENER_SOCKET_HELPER_ROOT="+root)
	cmd.ExtraFiles = []*os.File{pipeW}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = pipeW.Close()
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	if err := cmd.Start(); err != nil {
		_ = pipeW.Close()
		t.Fatal(err)
	}
	_ = pipeW.Close()

	line, err := bufio.NewReader(pipeR).ReadString('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("read child socket path: %v", err)
	}
	sockPath := strings.TrimSpace(line)
	entryDir := filepath.Dir(sockPath)
	if filepath.Dir(entryDir) != root {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("child socket %q not under %q", sockPath, root)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	now := time.Now()
	if err := os.Chtimes(entryDir, now.Add(-time.Minute), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	var config net.ListenConfig
	next, err := listenPrivateSocketIn(t.Context(), config.Listen, root, "reaper.sock", true, func() time.Time { return now }, 10*time.Second, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = next.Close() }()

	if _, err := os.Lstat(entryDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("killed child's socket dir still exists after reap: %v", err)
	}
}

func TestRemovePrivateSocketRemovesSocketLockAndEmptyDirOnly(t *testing.T) {
	// Not parallel: t.Chdir changes the process working directory.
	emptyDir := t.TempDir()
	emptySock := filepath.Join(emptyDir, "hub.sock")
	if err := os.WriteFile(emptySock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyDir, socketLockFileName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	RemovePrivateSocket(emptySock)
	if _, err := os.Lstat(emptyDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("empty socket dir still exists: %v", err)
	}

	nonEmptyDir := t.TempDir()
	nonEmptySock := filepath.Join(nonEmptyDir, "hub.sock")
	keepPath := filepath.Join(nonEmptyDir, "keep")
	for _, p := range []string{nonEmptySock, filepath.Join(nonEmptyDir, socketLockFileName), keepPath} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	RemovePrivateSocket(nonEmptySock)
	if _, err := os.Lstat(nonEmptySock); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket file still exists: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(nonEmptyDir, socketLockFileName)); err != nil {
		t.Errorf("sibling lock file in non-private dir was removed: %v", err)
	}
	if _, err := os.Lstat(keepPath); err != nil {
		t.Errorf("unrelated file missing: %v", err)
	}

	relDir := t.TempDir()
	t.Chdir(relDir)
	for _, p := range []string{"hub.sock", socketLockFileName} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	RemovePrivateSocket("hub.sock")
	if _, err := os.Lstat(socketLockFileName); err != nil {
		t.Errorf("relative path removed sibling lock file: %v", err)
	}
}
