package main

import (
	"crypto/rand"
	"errors"
	"net"
	"strings"
)

// resolveServeHubToken returns the bearer token a daemon requires on every
// request. A configured token wins. Without one, a loopback listener gets a
// fresh token that serve publishes in its rendezvous entry, while a listener
// reachable beyond this host refuses to start: an empty token must never
// authorize a request.
func resolveServeHubToken(listener net.Listener, configured string) (string, error) {
	if token := strings.TrimSpace(configured); token != "" {
		return token, nil
	}
	if serveListenerExposed(listener) {
		return "", errors.New("evener serve: refusing to listen beyond loopback without EVENER_HUB_TOKEN")
	}
	return rand.Text(), nil
}

// serveListenerExposed reports whether listener accepts connections from
// another host. A non-TCP or unparseable address is treated as local; the
// caller still mints and requires a token, so it cannot authorize anonymously.
func serveListenerExposed(listener net.Listener) bool {
	if listener == nil {
		return false
	}
	addr := listener.Addr()
	if addr == nil {
		return false
	}
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return !tcp.IP.IsLoopback()
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return false
	}
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && !ip.IsLoopback()
}
