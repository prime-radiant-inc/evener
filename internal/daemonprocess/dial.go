package daemonprocess

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

// unixAppWireURL is the request URL for an AppWire WebSocket carried over a
// daemon's Unix socket. Only its path selects anything; the daemon serves
// AppWire at /rpc and admits any Host on a socket no browser can reach.
const unixAppWireURL = "ws://localhost/rpc"

// DialAppWire opens an AppWire WebSocket to a local daemon's rendezvous
// endpoint. A Unix socket endpoint carries the request, and the Authorization
// header in it, only after the kernel reports that the process listening on
// the socket runs as this user. A TCP endpoint, which `evener serve` publishes
// for any other --addr, is dialed as given through client: TCP offers no peer
// identity, so the request goes to whatever listens there. ctx bounds the dial
// of either kind.
func DialAppWire(ctx context.Context, endpoint string, client *http.Client, header http.Header) (*appwire.WSTransport, error) {
	return dialAppWireAs(ctx, endpoint, client, header, os.Getuid())
}

func dialAppWireAs(ctx context.Context, endpoint string, client *http.Client, header http.Header, uid int) (*appwire.WSTransport, error) {
	path, ok := rendezvous.UnixEndpointPath(endpoint)
	if !ok {
		return appwire.DialWebSocketWithHeaders(ctx, endpoint, client, header)
	}
	// Each dial has its own transport, so a connection it kept idle after a
	// refused handshake would never be reused or closed.
	socketClient := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialOwnedSocket(ctx, path, uid)
		},
	}}
	return appwire.DialWebSocketWithHeaders(ctx, unixAppWireURL, socketClient, header)
}

// DialOwnedSocket connects to the Unix socket at path and keeps the
// connection only when its listener runs as this user. A socket that is gone,
// or that no process of this user serves, wraps ECONNREFUSED: its server is
// not running, exactly as a refused TCP connection is.
func DialOwnedSocket(ctx context.Context, path string) (net.Conn, error) {
	return dialOwnedSocket(ctx, path, os.Getuid())
}

func dialOwnedSocket(ctx context.Context, path string, uid int) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("dial socket: %w: %w", syscall.ECONNREFUSED, err)
	}
	if err != nil {
		return nil, fmt.Errorf("dial socket: %w", err)
	}
	peer, err := socketPeerUID(conn.(*net.UnixConn))
	if err == nil && peer != uid {
		err = fmt.Errorf("listener runs as uid %d, not uid %d", peer, uid)
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socket %s: %w: %w", path, syscall.ECONNREFUSED, err)
	}
	return conn, nil
}

// socketPeerUID reports the uid the kernel recorded for the process on the
// other end of conn.
func socketPeerUID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid int
	var uidErr error
	if err := raw.Control(func(fd uintptr) { uid, uidErr = peerUID(int(fd)) }); err != nil {
		return 0, err
	}
	return uid, uidErr
}
