package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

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
	return daemonprocess.ListenSocket(ctx, listen, runDir, serveSocketName())
}

// serveSocketName names this process's AppWire socket. Like the rendezvous
// entry it is named by PID, so a socket already in the run directory belongs
// to a daemon that died without removing it.
func serveSocketName() string {
	return strconv.Itoa(os.Getpid()) + rendezvous.SocketExt
}

// serveAllowedHost is the request Host the daemon's same-origin policy admits.
// A Unix socket is out of every browser's reach, so it admits any Host.
func serveAllowedHost(listener net.Listener) string {
	if listener.Addr().Network() == "unix" {
		return ""
	}
	return listener.Addr().String()
}
