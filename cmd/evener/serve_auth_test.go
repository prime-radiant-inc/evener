package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/rendezvous"
)

func TestResolveServeHubToken(t *testing.T) {
	if got := resolveServeHubToken(" secret "); got != "secret" {
		t.Fatalf("configured token = %q, want secret", got)
	}
	minted := resolveServeHubToken("   ")
	if strings.TrimSpace(minted) == "" {
		t.Fatalf("blank token was not replaced: %q", minted)
	}
	if again := resolveServeHubToken(""); again == "" || again == minted {
		t.Fatalf("second minted token = %q; want a fresh non-empty token", again)
	}
}

// A daemon started without a token on an address other machines can reach
// serves there, requires the token it minted, and publishes that token.
func TestServeWithoutATokenBeyondLoopbackRequiresItsMintedToken(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	t.Setenv(envvars.EVENERHubToken.Name, "")
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	// The daemon asks for every interface; the fixture keeps it on loopback.
	var requested string
	deps.listen = func(ctx context.Context, network, addr string) (net.Listener, error) {
		requested = addr
		return listenForTest(ctx, network, "127.0.0.1:0")
	}
	runDir := t.TempDir()
	done := make(chan error, 1)
	go func() {
		done <- runServeWithDeps([]string{
			"--model", "openai/gpt-test",
			"--addr", "0.0.0.0:0",
			"--dir", t.TempDir(),
			"--state-dir", t.TempDir(),
			"--run-dir", runDir,
		}, deps)
	}()
	entry := waitForServeTestRendezvous(t, runDir)
	if requested != "0.0.0.0:0" {
		t.Fatalf("listen address = %q, want the one given", requested)
	}
	if entry.HubToken == "" {
		t.Fatal("rendezvous entry has no minted token")
	}
	anonymous := entry
	anonymous.HubToken = ""
	if err := shutdownServeTestDaemon(t.Context(), anonymous); err == nil {
		t.Fatal("daemon served a request without its token")
	}
	if err := shutdownServeTestDaemon(t.Context(), entry); err != nil {
		t.Fatalf("daemon refused its published token: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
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
