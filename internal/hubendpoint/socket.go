package hubendpoint

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/daemonprocess"
)

func socketPath(stateRoot string) string {
	return filepath.Join(stateRoot, userdirs.HubSocketFileName)
}

// ListenSocket opens the socket this machine's commands reach the hub at,
// while the caller owns hub.lock. When the state root cannot hold a socket,
// the socket is elsewhere and the state root holds a symlink to it. The caller
// closes the listener before releasing the lock.
func ListenSocket(ctx context.Context, stateRoot string) (net.Listener, error) {
	link := socketPath(stateRoot)
	// A predecessor that crashed or was replaced in place left its socket.
	replaced, err := os.Readlink(link)
	if err != nil || !filepath.IsAbs(replaced) || filepath.Base(replaced) != userdirs.HubSocketFileName {
		replaced = ""
	}
	var config net.ListenConfig
	listener, err := daemonprocess.ListenSocket(ctx, config.Listen, stateRoot, userdirs.HubSocketFileName)
	if err != nil {
		return nil, err
	}
	if replaced != "" && !samePathOrFile(replaced, listener.Addr().String()) {
		daemonprocess.RemovePrivateSocket(replaced)
	}
	if listener.Addr().String() == link {
		return listener, nil
	}
	// A path that cannot be cleared fails the link below.
	_ = os.Remove(link)
	if err := os.Symlink(listener.Addr().String(), link); err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	return &linkedListener{Listener: listener, closeAll: sync.OnceValue(func() error {
		return errors.Join(os.Remove(link), listener.Close())
	})}, nil
}

func samePathOrFile(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ia, errA := os.Lstat(a)
	ib, errB := os.Lstat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// linkedListener is a Unix listener with a symlink to its socket. It closes
// once: a later close could remove the link of the next hub.
type linkedListener struct {
	net.Listener
	closeAll func() error
}

func (l *linkedListener) Close() error { return l.closeAll() }

// dialSocket connects to the socket of the hub that owns stateRoot, after the
// kernel reports that its listener runs as this user.
func dialSocket(ctx context.Context, stateRoot string) (net.Conn, error) {
	path := socketPath(stateRoot)
	// The link's own path can be too long for a socket address.
	if target, err := os.Readlink(path); err == nil {
		path = target
	}
	return daemonprocess.DialOwnedSocket(ctx, path)
}
