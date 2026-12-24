package rendezvous

import "testing"

func TestUnixEndpointNamesItsSocketPath(t *testing.T) {
	const socket = "/state/evener/run/0123456789abcdef.sock"
	path, ok := UnixEndpointPath(UnixEndpoint(socket))
	if !ok || path != socket {
		t.Fatalf("UnixEndpointPath(UnixEndpoint(%q)) = %q, %v; want the socket path back", socket, path, ok)
	}
}

func TestUnixEndpointPathRejectsOtherEndpoints(t *testing.T) {
	for _, endpoint := range []string{"", "ws://127.0.0.1:7891/rpc", "unix:", "unix:relative.sock"} {
		if path, ok := UnixEndpointPath(endpoint); ok {
			t.Fatalf("UnixEndpointPath(%q) = %q, true; want no socket path", endpoint, path)
		}
	}
}
