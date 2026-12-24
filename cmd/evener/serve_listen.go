package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"

	"primeradiant.com/evener/rendezvous"
)

// maxUnixSocketPath is the longest socket path every supported platform can
// bind: macOS's sun_path holds 104 bytes, including the terminating NUL.
const maxUnixSocketPath = 103

// listenServe opens the daemon's AppWire listener on addr. rendezvous.UnixListenAddr
// selects a Unix socket in runDir, which is made owner-only first, so no other
// account can connect to it. When runDir is too deep for a socket address the
// socket goes in a fresh owner-only directory under /tmp instead, which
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
	name := rand.Text()[:16] + ".sock"
	if path := filepath.Join(runDir, name); len(path) <= maxUnixSocketPath {
		return listen(ctx, "unix", path)
	}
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
