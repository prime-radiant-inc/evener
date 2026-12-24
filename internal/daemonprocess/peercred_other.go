//go:build !linux && !darwin

package daemonprocess

import (
	"errors"
	"net"
)

// socketPeerUID has no peer credential source off the supported platforms, so
// no daemon socket there is ever trusted.
func socketPeerUID(*net.UnixConn) (int, error) {
	return 0, errors.New("socket peer credentials are unsupported on this platform")
}
