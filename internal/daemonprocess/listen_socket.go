package daemonprocess

import (
	"context"
	"errors"
	"fmt"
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
	if root, ok := privateSocketBaseDir(name); ok {
		return listenPrivateSocketIn(ctx, listen, root, name, true, time.Now, privateSocketReapGrace, privateSocketReapBudget)
	}
	return listenPrivateSocketFallback(ctx, listen, name)
}

// RemovePrivateSocket removes a socket created by ListenPrivateSocket along
// with its lock file and directory, leaving the directory in place if anything
// else sits in it.
func RemovePrivateSocket(socketPath string) {
	if socketPath == "" {
		return
	}
	dir := filepath.Dir(socketPath)
	_ = os.Remove(socketPath)
	_ = os.Remove(filepath.Join(dir, socketLockFileName))
	_ = os.Remove(dir)
}

func privateSocketRootFits(root, name string) bool {
	return len(root)+1+privateSocketEntryBudget+1+len(name) <= maxUnixSocketPath
}

func privateSocketBaseDir(name string) (string, bool) {
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" && filepath.IsAbs(xdg) && isOwnerOnlyDir(xdg) {
		candidate := filepath.Join(xdg, "evr")
		if privateSocketRootFits(candidate, name) && ensurePrivateSocketRoot(candidate) == nil {
			return candidate, true
		}
	}
	if fallback := privateFallbackRoot(); fallback != "" && privateSocketRootFits(fallback, name) && ensurePrivateSocketRoot(fallback) == nil {
		return fallback, true
	}
	return "", false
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
	if budget <= 0 {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	checked := 0
	for _, entry := range entries {
		if checked >= budget {
			return
		}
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
