package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

type serveAuthTestListener struct{ addr net.Addr }

func (l serveAuthTestListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (l serveAuthTestListener) Close() error              { return nil }
func (l serveAuthTestListener) Addr() net.Addr            { return l.addr }

func TestResolveServeHubToken(t *testing.T) {
	loopback := serveAuthTestListener{addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9131}}
	ipv6Loopback := serveAuthTestListener{addr: &net.TCPAddr{IP: net.ParseIP("::1"), Port: 9131}}
	exposed := serveAuthTestListener{addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 9131}}
	wildcard := serveAuthTestListener{addr: &net.TCPAddr{IP: net.IPv6unspecified, Port: 9131}}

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

func TestServeRefusesTokenlessNonLoopbackBeforeSession(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	t.Setenv(envvars.EVENERHubToken.Name, "")
	args := []string{
		"--model", "openai/gpt-test",
		"--addr", "0.0.0.0:0",
		"--dir", t.TempDir(),
		"--state-dir", t.TempDir(),
		"--run-dir", t.TempDir(),
	}

	t.Run("native", func(t *testing.T) {
		sessionCalled := false
		deps := defaultServeDeps()
		deps.ensureConfigDirs = func() error { return nil }
		deps.seedMarketplaces = func(context.Context) error { return nil }
		deps.newSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, agent.SessionConfig) (*agent.Session, error) {
			sessionCalled = true
			return nil, errors.New("session creation must not run")
		}
		err := runServeWithDeps(args, deps)
		if !errors.Is(err, errServeTokenRequired) {
			t.Fatalf("error = %v, want token refusal", err)
		}
		if sessionCalled {
			t.Fatal("session creation ran before the token refusal")
		}
	})

	t.Run("acp", func(t *testing.T) {
		listenCalled := false
		deps := defaultServeDeps()
		deps.listen = func(context.Context, string, string) (net.Listener, error) {
			listenCalled = true
			return nil, errors.New("listen must not run")
		}
		err := runServeWithDeps(append([]string{"--acp-harness", "fixture"}, args...), deps)
		if !errors.Is(err, errServeTokenRequired) {
			t.Fatalf("error = %v, want token refusal", err)
		}
		if listenCalled {
			t.Fatal("ACP listener started before the token refusal")
		}
	})
}

func TestServeRendezvousRegistrationFailure(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	errRegister := errors.New("register failed")
	for _, tc := range []struct {
		name    string
		token   string
		wantErr bool
	}{
		{name: "generated token cannot be published", token: "", wantErr: true},
		{name: "configured token survives publication failure", token: "secret", wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envvars.EVENERHubToken.Name, tc.token)
			deps := defaultServeDeps()
			deps.ensureConfigDirs = func() error { return nil }
			deps.seedMarketplaces = func(context.Context) error { return nil }
			var cancel context.CancelFunc
			deps.notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
				next, stop := context.WithCancel(ctx)
				cancel = stop
				return next, stop
			}
			serveHTTPCalled := false
			deps.serveHTTP = func(*http.Server, net.Listener) error {
				serveHTTPCalled = true
				cancel()
				return http.ErrServerClosed
			}
			deps.register = func(_ *rvreg.Registration, _ string, _ rendezvous.Entry) error {
				return errRegister
			}
			err := runServeWithDeps([]string{
				"--model", "openai/gpt-test",
				"--addr", "127.0.0.1:0",
				"--dir", t.TempDir(),
				"--state-dir", t.TempDir(),
				"--run-dir", t.TempDir(),
			}, deps)
			if tc.wantErr {
				if !errors.Is(err, errRegister) {
					t.Fatalf("error = %v, want registration failure", err)
				}
				if serveHTTPCalled {
					t.Fatal("HTTP serving started with an unpublished generated token")
				}
				return
			}
			if err != nil {
				t.Fatalf("configured token should survive registration failure: %v", err)
			}
			if !serveHTTPCalled {
				t.Fatal("configured token did not continue serving")
			}
		})
	}
}
