package main

import (
	"crypto/rand"
	"errors"
	"net"
	"strings"
)

var errServeTokenRequired = errors.New("evener serve: refusing to listen beyond loopback without EVENER_HUB_TOKEN")

// checkServeTokenAddress refuses a tokenless non-loopback configured address
// before startup creates or saves a session. The bound address is validated
// again after listen, which also covers hostnames.
func checkServeTokenAddress(addr, configured string) error {
	if strings.TrimSpace(configured) != "" {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	if serveHostExposed(host) {
		return errServeTokenRequired
	}
	return nil
}

// serveHostExposed reports whether host is a wildcard or non-loopback IP
// literal. A hostname is left to the bound-address check.
func serveHostExposed(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && !ip.IsLoopback()
}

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
		return "", errServeTokenRequired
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
	return serveHostExposed(host)
}
