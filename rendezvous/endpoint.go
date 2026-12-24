package rendezvous

import (
	"path/filepath"
	"strings"
)

// UnixListenAddr is the `evener serve --addr` value that serves AppWire on an
// owner-only Unix socket in the run directory and publishes its UnixEndpoint.
// The hub spawns every daemon with it.
const UnixListenAddr = "unix"

// SocketExt ends the name of every daemon socket in the run directory.
const SocketExt = ".sock"

// unixEndpointPrefix starts the Endpoint of a daemon whose AppWire listener
// is a Unix socket; the rest of the Endpoint is the socket's absolute path.
const unixEndpointPrefix = "unix:"

// UnixEndpoint is the Endpoint a daemon listening on the Unix socket at
// socketPath publishes.
func UnixEndpoint(socketPath string) string {
	return unixEndpointPrefix + socketPath
}

// UnixEndpointPath returns the socket path a Unix socket Endpoint names, or
// false for any other Endpoint.
func UnixEndpointPath(endpoint string) (string, bool) {
	path, ok := strings.CutPrefix(endpoint, unixEndpointPrefix)
	if !ok || !filepath.IsAbs(path) {
		return "", false
	}
	return path, true
}
