//go:build unix

package mcpauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

const (
	tokenLockInitialBackoff = 10 * time.Millisecond
	tokenLockMaxBackoff     = 100 * time.Millisecond
)

// acquireTokenLockFile takes an exclusive advisory lock with LOCK_EX|LOCK_NB,
// retrying with bounded backoff while observing ctx and the finite wait
// deadline. A blocking flock would strand a refresh past every timeout.
func acquireTokenLockFile(ctx context.Context, path string, waitTimeout time.Duration, onContention func()) (func(), error) {
	return acquireFlockFile(ctx, path, syscall.LOCK_EX, waitTimeout, onContention)
}

func acquireSharedLockFile(ctx context.Context, path string, waitTimeout time.Duration, onContention func()) (func(), error) {
	return acquireFlockFile(ctx, path, syscall.LOCK_SH, waitTimeout, onContention)
}

func openLockFile(path string) (*os.File, error) {
	for {
		fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EISDIR) {
				return nil, &unsafeStoreFileError{
					msg:        fmt.Sprintf("mcpauth: lock file %s is not a regular file", path),
					safeDetail: safeStoreEntryName(path, "lock file") + " is not a regular file",
					err:        err,
				}
			}
			return nil, fmt.Errorf("mcpauth: open token lock: %w", err)
		}
		f := os.NewFile(uintptr(fd), path)
		info, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return nil, fmt.Errorf("mcpauth: stat token lock: %w", statErr)
		}
		if err := validateOwnerOnlyRegularFile(info, path, "lock file"); err != nil {
			_ = f.Close()
			return nil, err
		}
		return f, nil
	}
}

func openReadOnlyNoFollow(path string) (*os.File, error) {
	for {
		fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.ENOENT) {
				return nil, os.ErrNotExist
			}
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
		return os.NewFile(uintptr(fd), path), nil
	}
}

func isSymlinkOpenError(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}

func acquireFlockFile(ctx context.Context, path string, mode int, waitTimeout time.Duration, onContention func()) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	release := func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
	if waitTimeout <= 0 {
		waitTimeout = tokenLockWaitTimeout
	}
	deadline := time.Now().Add(waitTimeout)
	backoff := tokenLockInitialBackoff
	notified := false
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}
		flockErr := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if flockErr == nil {
			if err := ctx.Err(); err != nil {
				release()
				return nil, err
			}
			return release, nil
		}
		contended := errors.Is(flockErr, syscall.EWOULDBLOCK) || errors.Is(flockErr, syscall.EAGAIN)
		if !contended && !errors.Is(flockErr, syscall.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("mcpauth: flock token lock: %w", flockErr)
		}
		if !notified {
			if onContention != nil {
				onContention()
			}
			notified = true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_ = f.Close()
			return nil, fmt.Errorf("mcpauth: token lock wait timed out after %s: %w", waitTimeout, context.DeadlineExceeded)
		}
		wait := min(backoff, remaining)
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		backoff *= 2
		if backoff > tokenLockMaxBackoff {
			backoff = tokenLockMaxBackoff
		}
	}
}

// tryTokenLockFile makes one non-blocking attempt at the exclusive advisory
// lock, reporting contention as acquired=false with a nil error.
func tryTokenLockFile(path string) (func(), bool, error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, false, err
	}
	for {
		flockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if flockErr == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, true, nil
		}
		if errors.Is(flockErr, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		if errors.Is(flockErr, syscall.EWOULDBLOCK) || errors.Is(flockErr, syscall.EAGAIN) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("mcpauth: flock token lock: %w", flockErr)
	}
}

func ownedByCurrentUser(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}
