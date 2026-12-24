package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"primeradiant.com/evener/rendezvous"
)

// maxUnixSocketPath is the longest socket path every supported platform can
// bind: macOS's sun_path holds 104 bytes, including the terminating NUL.
const maxUnixSocketPath = 103

// listenServe opens the daemon's AppWire listener on addr. rendezvous.UnixListenAddr
// selects a Unix socket in runDir, which is made owner-only first, so no other
// account can connect to it. When runDir cannot hold the socket, because its
// path is too long for a socket address or its filesystem has no Unix sockets,
// the socket goes in a private directory instead. Any other addr is a TCP
// address.
func listenServe(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), addr, runDir string) (net.Listener, error) {
	if addr != rendezvous.UnixListenAddr {
		return listen(ctx, "tcp", addr)
	}
	runDir, err := filepath.Abs(runDir)
	if err != nil {
		return nil, err
	}
	if err := rendezvous.EnsureDir(runDir); err != nil {
		return nil, err
	}
	name := serveSocketName()
	if path := filepath.Join(runDir, name); len(path) <= maxUnixSocketPath {
		// A socket that cannot be removed fails the bind below.
		_ = os.Remove(path)
		if listener, err := listen(ctx, "unix", path); err == nil {
			return listener, nil
		}
	}
	return listenPrivateSocket(ctx, listen, name)
}

// serveSocketName names this process's AppWire socket. Like the rendezvous
// entry it is named by PID, so a socket already in the run directory belongs
// to a daemon that died without removing it.
func serveSocketName() string {
	return strconv.Itoa(os.Getpid()) + rendezvous.SocketExt
}

// listenPrivateSocket opens a Unix socket called name in a fresh owner-only
// directory, which closing the listener removes. The directory is under /tmp
// because a socket address is length-bounded and the ambient temp dir can be
// far longer than the limit.
func listenPrivateSocket(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), name string) (net.Listener, error) {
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

// serveAllowedHost is the request Host the daemon's same-origin policy admits.
// A Unix socket is out of every browser's reach, so it admits any Host.
func serveAllowedHost(listener net.Listener) string {
	if listener.Addr().Network() == "unix" {
		return ""
	}
	return listener.Addr().String()
}
