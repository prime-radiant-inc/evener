// Package loopbackguard holds a default test run to the machine it runs on: a
// test that dials an outside address fails its run, whatever the environment
// holds, and test setups take from here what of that environment to clear.
package loopbackguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
)

// guard refuses to dial anything but loopback and records each refused
// address.
type guard struct {
	mu      sync.Mutex
	refused []string
}

var errNonLoopbackDial = errors.New("default tests may only reach loopback servers")

func (g *guard) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		g.mu.Lock()
		g.refused = append(g.refused, address)
		g.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", errNonLoopbackDial, address)
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

// install makes every client built on http.DefaultTransport (the llm adapters
// clone it) dial through the guard. The ambient proxy settings go, because a
// request sent through a proxy on this machine would look like loopback to the
// guard.
func (g *guard) install() {
	transport := http.DefaultTransport.(*http.Transport)
	transport.Proxy = nil
	transport.DialContext = g.dial
}

// addresses lists the addresses the guard refused so far.
func (g *guard) addresses() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.refused)
}

// OptedIn reports whether the environment asks for tests that reach real
// services: EVENER_LIVE_TESTS=1, or one of the EVENER_*_E2E=1 switches.
func OptedIn(environ []string) bool {
	return slices.ContainsFunc(environ, func(entry string) bool {
		key, value, _ := strings.Cut(entry, "=")
		return value == "1" && (key == "EVENER_LIVE_TESTS" || strings.HasPrefix(key, "EVENER_") && strings.HasSuffix(key, "_E2E"))
	})
}

// ForTests installs a guard for this test process unless the environment opts
// in to real services. report, called with m.Run's exit code, returns the code
// to exit with: a refused address fails a run that passed.
func ForTests() (report func(code int) int) {
	if OptedIn(os.Environ()) {
		return func(code int) int { return code }
	}
	g := &guard{}
	g.install()
	return func(code int) int {
		refused := g.addresses()
		if len(refused) == 0 {
			return code
		}
		fmt.Fprintf(os.Stderr, "TestMain: tests dialed non-loopback hosts: %v\n", refused)
		return max(code, 1)
	}
}
