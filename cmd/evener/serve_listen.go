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
// the socket goes in a fresh owner-only directory under /tmp instead, which
// closing the listener removes. Any other addr is a TCP address.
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
	if path := serveSocketPath(runDir); len(path) <= maxUnixSocketPath {
		// A socket that cannot be removed fails the bind below.
		_ = os.Remove(path)
		if listener, err := listen(ctx, "unix", path); err == nil {
			return listener, nil
		}
	}
	dir, err := os.MkdirTemp("/tmp", "evr-")
	if err != nil {
		return nil, err
	}
	listener, err := listen(ctx, "unix", serveSocketPath(dir))
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &socketDirListener{Listener: listener, dir: dir}, nil
}

// serveSocketPath is this process's AppWire socket in dir. Like the rendezvous
// entry it is named by PID, so a socket already there belongs to a daemon that
// died without removing it.
func serveSocketPath(dir string) string {
	return filepath.Join(dir, strconv.Itoa(os.Getpid())+rendezvous.SocketExt)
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
