package daemonprocess

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// maxUnixSocketPath is the longest socket path every supported platform can
	// bind: macOS's sun_path holds 104 bytes, including the terminating NUL.
	maxUnixSocketPath = 103

	socketLockFileName       = "lock"
	privateSocketReapGrace   = 10 * time.Second
	privateSocketReapBudget  = 64
	privateSocketEntryBudget = 24
)

// ListenSocket opens a Unix socket called name in dir, replacing one a dead
// process left there. When dir cannot hold the socket, because its path is too
// long for a socket address or its filesystem has no Unix sockets, the socket
// goes in a private directory instead; the listener's address names it.
func ListenSocket(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), dir, name string) (net.Listener, error) {
	if path := filepath.Join(dir, name); len(path) <= maxUnixSocketPath {
		// A socket that cannot be removed fails the bind below.
		_ = os.Remove(path)
		if listener, err := listen(ctx, "unix", path); err == nil {
			return listener, nil
		}
	}
	return ListenPrivateSocket(ctx, listen, name)
}

// ListenPrivateSocket opens a Unix socket called name in a fresh owner-only
// directory under a single owner-only socket root ($XDG_RUNTIME_DIR/evr when
// usable, else /tmp/evr-<euid>). Each entry holds a kernel-released flock so
// later callers can reap directories left by crashed processes without racing
// live listeners. When neither shared root can be used, it falls back to a
// fresh directory under /tmp without shared-root reaping.
func ListenPrivateSocket(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), name string) (net.Listener, error) {
	var lastErr error
	for _, root := range privateSocketBaseDirs(name) {
		ln, err := listenPrivateSocketIn(ctx, listen, root, name, true, time.Now, privateSocketReapGrace, privateSocketReapBudget)
		if err == nil {
			return ln, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		lastErr = err
	}
	ln, err := listenPrivateSocketFallback(ctx, listen, name)
	if err == nil {
		return ln, nil
	}
	if lastErr != nil {
		return nil, errors.Join(lastErr, err)
	}
	return nil, err
}

// RemovePrivateSocket removes a socket created by ListenPrivateSocket along
// with its lock file and directory. If socketPath is not absolute, its parent
// is not a real directory, or the directory contains anything besides the
// socket and its lock file, only socketPath itself is removed (for absolute
// paths), leaving unrelated files and directories untouched.
func RemovePrivateSocket(socketPath string) {
	if socketPath == "" || !filepath.IsAbs(socketPath) {
		return
	}
	dir := filepath.Dir(socketPath)
	base := filepath.Base(socketPath)
	if info, err := os.Lstat(dir); err == nil && info.Mode().IsDir() {
		if entries, err := os.ReadDir(dir); err == nil && onlyPrivateSocketEntries(entries, base) {
			_ = os.Remove(socketPath)
			_ = os.Remove(filepath.Join(dir, socketLockFileName))
			_ = os.Remove(dir)
			return
		}
	}
	_ = os.Remove(socketPath)
}

func onlyPrivateSocketEntries(entries []os.DirEntry, socketName string) bool {
	for _, entry := range entries {
		name := entry.Name()
		if name != socketName && name != socketLockFileName {
			return false
		}
	}
	return true
}

func privateSocketRootFits(root, name string) bool {
	return len(root)+1+privateSocketEntryBudget+1+len(name) <= maxUnixSocketPath
}

func privateSocketBaseDirs(name string) []string {
	var roots []string
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" && filepath.IsAbs(xdg) {
		xdg = filepath.Clean(xdg)
		if isOwnerOnlyDir(xdg) {
			candidate := filepath.Join(xdg, "evr")
			if privateSocketRootFits(candidate, name) && ensurePrivateSocketRoot(candidate) == nil {
				roots = append(roots, candidate)
			}
		}
	}
	if fallback := privateFallbackRoot(); fallback != "" && privateSocketRootFits(fallback, name) && ensurePrivateSocketRoot(fallback) == nil {
		if len(roots) == 0 || roots[0] != fallback {
			roots = append(roots, fallback)
		}
	}
	return roots
}

func listenPrivateSocketIn(
	ctx context.Context,
	listen func(context.Context, string, string) (net.Listener, error),
	root, name string,
	reap bool,
	now func() time.Time,
	grace time.Duration,
	budget int,
) (net.Listener, error) {
	if reap {
		reapStalePrivateSockets(root, now(), grace, budget)
	}
	dir, err := os.MkdirTemp(root, fmt.Sprintf("%d-", os.Getpid()))
	if err != nil {
		return nil, err
	}
	lockFile, err := acquirePrivateSocketLock(filepath.Join(dir, socketLockFileName))
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	listener, err := listen(ctx, "unix", filepath.Join(dir, name))
	if err != nil {
		_ = os.RemoveAll(dir)
		releasePrivateSocketLock(lockFile)
		return nil, err
	}
	return &socketDirListener{
		Listener: listener,
		closeOnce: sync.OnceValue(func() error {
			closeErr := listener.Close()
			removeErr := os.RemoveAll(dir)
			// Release the lock after RemoveAll so no reaper observes an unlocked
			// entry while teardown is still removing it.
			releasePrivateSocketLock(lockFile)
			return errors.Join(closeErr, removeErr)
		}),
	}, nil
}

func listenPrivateSocketFallback(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), name string) (net.Listener, error) {
	dir, err := os.MkdirTemp("/tmp", "evr-")
	if err != nil {
		return nil, err
	}
	listener, err := listen(ctx, "unix", filepath.Join(dir, name))
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &socketDirListener{
		Listener: listener,
		closeOnce: sync.OnceValue(func() error {
			return errors.Join(listener.Close(), os.RemoveAll(dir))
		}),
	}, nil
}

func reapStalePrivateSockets(root string, now time.Time, grace time.Duration, budget int) {
	reapStalePrivateSocketsFrom(root, now, grace, budget, -1)
}

func reapStalePrivateSocketsFrom(root string, now time.Time, grace time.Duration, budget int, start int) {
	if budget <= 0 {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) == 0 {
		return
	}
	if start < 0 {
		start = rand.IntN(len(entries))
	} else {
		start %= len(entries)
	}
	checked := 0
	for i := range entries {
		if checked >= budget {
			return
		}
		entry := entries[(start+i)%len(entries)]
		if !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < grace {
			continue
		}
		checked++
		reapPrivateSocketDir(filepath.Join(root, entry.Name()))
	}
}

func reapPrivateSocketDir(entryDir string) {
	lockFile, locked, missing := tryLockExistingFile(filepath.Join(entryDir, socketLockFileName))
	if missing {
		// Never RemoveAll a directory that lacks our lock file.
		_ = os.Remove(entryDir)
		return
	}
	if !locked {
		return
	}
	defer releasePrivateSocketLock(lockFile)
	_ = os.RemoveAll(entryDir)
}

// socketDirListener is a Unix listener that owns the private directory its
// socket sits in.
type socketDirListener struct {
	net.Listener
	closeOnce func() error
}

func (l *socketDirListener) Close() error {
	return l.closeOnce()
}
