package main

import (
	"net"
	"testing"
)

type serveAuthTestListener struct{ addr net.Addr }

func (l serveAuthTestListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (l serveAuthTestListener) Close() error              { return nil }
func (l serveAuthTestListener) Addr() net.Addr            { return l.addr }

type serveAuthTestAddr string

func (a serveAuthTestAddr) Network() string { return "tcp" }
func (a serveAuthTestAddr) String() string  { return string(a) }

func TestResolveServeHubToken(t *testing.T) {
	loopback := serveAuthTestListener{addr: serveAuthTestAddr("127.0.0.1:9131")}
	ipv6Loopback := serveAuthTestListener{addr: serveAuthTestAddr("[::1]:9131")}
	exposed := serveAuthTestListener{addr: serveAuthTestAddr("0.0.0.0:9131")}
	wildcard := serveAuthTestListener{addr: serveAuthTestAddr(":9131")}

	if got, err := resolveServeHubToken(loopback, "secret"); err != nil || got != "secret" {
		t.Fatalf("configured token = %q, %v; want secret", got, err)
	}
	if got, err := resolveServeHubToken(exposed, "secret"); err != nil || got != "secret" {
		t.Fatalf("configured token on exposed listener = %q, %v; want secret", got, err)
	}

	minted, err := resolveServeHubToken(loopback, "   ")
	if err != nil {
		t.Fatalf("blank token on loopback: %v", err)
	}
	if minted == "" || minted == "   " {
		t.Fatalf("blank token on loopback was not replaced: %q", minted)
	}
	if again, err := resolveServeHubToken(loopback, ""); err != nil || again == "" || again == minted {
		t.Fatalf("second minted token = %q, %v; want a fresh non-empty token", again, err)
	}
	if got, err := resolveServeHubToken(ipv6Loopback, ""); err != nil || got == "" {
		t.Fatalf("IPv6 loopback token = %q, %v; want a minted token", got, err)
	}

	for name, listener := range map[string]serveAuthTestListener{"ipv4": exposed, "wildcard": wildcard} {
		if _, err := resolveServeHubToken(listener, ""); err == nil {
			t.Fatalf("%s listener with empty token started without error", name)
		}
	}
}
