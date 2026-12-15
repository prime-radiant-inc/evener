package main

import (
	"crypto/rand"
	"errors"
	"net"
	"strings"
)

var errServeTokenRequired = errors.New("evener serve: refusing to listen beyond loopback without EVENER_HUB_TOKEN")

// serveTCPAddrResolver selects the concrete TCP address a hostname binds.
type serveTCPAddrResolver func(network, address string) (*net.TCPAddr, error)

// checkServeTokenAddress returns the address a tokenless serve must bind so
// the address validated before session creation is the one the listener uses.
// A configured token needs no early resolution. A malformed address is left
// for listen to report.
func checkServeTokenAddress(addr, configured string, resolve serveTCPAddrResolver) (string, error) {
	if strings.TrimSpace(configured) != "" {
		return addr, nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err == nil {
		if host == "" {
			return "", errServeTokenRequired
		}
		if ip := net.ParseIP(host); ip != nil {
			if !ip.IsLoopback() {
				return "", errServeTokenRequired
			}
			return addr, nil
		}
		resolved, err := resolve("tcp", addr)
		if err != nil {
			return "", err
		}
		if resolved == nil || resolved.IP == nil || !resolved.IP.IsLoopback() {
			return "", errServeTokenRequired
		}
		return resolved.String(), nil
	}
	return addr, nil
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
