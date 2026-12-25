package daemonprocess

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
)

// maxUnixSocketPath is the longest socket path every supported platform can
// bind: macOS's sun_path holds 104 bytes, including the terminating NUL.
const maxUnixSocketPath = 103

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
// directory, which closing the listener removes. The directory is under /tmp
// because a socket address is length-bounded and the ambient temp dir can be
// far longer than the limit.
func ListenPrivateSocket(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), name string) (net.Listener, error) {
	dir, err := os.MkdirTemp("/tmp", "evr-")
	if err != nil {
		return nil, err
	}
	listener, err := listen(ctx, "unix", filepath.Join(dir, name))
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &socketDirListener{Listener: listener, dir: dir}, nil
}

// socketDirListener is a Unix listener that owns the private directory its
// socket sits in.
type socketDirListener struct {
	net.Listener
	dir string
}

func (l *socketDirListener) Close() error {
	return errors.Join(l.Listener.Close(), os.RemoveAll(l.dir))
}
