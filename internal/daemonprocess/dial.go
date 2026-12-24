package daemonprocess

import (
	"context"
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
// the socket runs as this user. Any other endpoint is the TCP listener of an
// `evener serve --addr` a user started, dialed as given.
func DialAppWire(ctx context.Context, endpoint string, client *http.Client, header http.Header) (*appwire.WSTransport, error) {
	return dialAppWireAs(ctx, endpoint, client, header, os.Getuid())
}

func dialAppWireAs(ctx context.Context, endpoint string, client *http.Client, header http.Header, uid int) (*appwire.WSTransport, error) {
	path, ok := rendezvous.UnixEndpointPath(endpoint)
	if !ok {
		return appwire.DialWebSocketWithHeaders(ctx, endpoint, client, header)
	}
	socketClient := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialOwnedSocket(ctx, path, uid)
		},
	}}
	if client != nil {
		socketClient.Timeout = client.Timeout
	}
	return appwire.DialWebSocketWithHeaders(ctx, unixAppWireURL, socketClient, header)
}

// dialOwnedSocket connects to the Unix socket at path and keeps the
// connection only when its listener runs as uid. Every refusal wraps
// ECONNREFUSED: a socket that is gone, or that no daemon of this user serves,
// is a daemon that is not running, exactly as a refused TCP connection is.
func dialOwnedSocket(ctx context.Context, path string, uid int) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("dial daemon socket: %w: %w", syscall.ECONNREFUSED, err)
	}
	peer, err := socketPeerUID(conn.(*net.UnixConn))
	if err == nil && peer != uid {
		err = fmt.Errorf("listener runs as uid %d, not uid %d", peer, uid)
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("daemon socket %s: %w: %w", path, syscall.ECONNREFUSED, err)
	}
	return conn, nil
}
