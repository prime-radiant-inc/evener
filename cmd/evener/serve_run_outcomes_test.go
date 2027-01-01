package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

// serveUntilShutdown runs a real serve whose HTTP loop calls inspect once the
// daemon is up and then shuts the daemon down.
func serveUntilShutdown(t *testing.T, deps serveDeps, state *clearTestState, args []string, inspect func()) error {
	t.Helper()
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		// Deferred so that a failed inspection, which ends this goroutine, still
		// lets the daemon exit.
		defer state.srv.shutdown()
		if inspect != nil {
			inspect()
		}
		return http.ErrServerClosed
	}
	return runServeWithDeps(args, deps)
}

// The client the run loads is released through the closer it returns, and a
// client that cannot be loaded is the run's own error.
func TestServeLLMClientLoadAndRelease(t *testing.T) {
	oldLoad := serveLoadClient
	t.Cleanup(func() { serveLoadClient = oldLoad })

	loadErr := errors.New("load failed")
	serveLoadClient = func(string) (*llm.Client, error) { return nil, loadErr }
	if _, _, err := newUnloggedServeLLMClient(t.TempDir(), io.Discard); !errors.Is(err, loadErr) {
		t.Fatalf("load failure = %v, want %v", err, loadErr)
	}

	loaded := llm.NewClient()
	serveLoadClient = func(string) (*llm.Client, error) { return loaded, nil }
	client, closeClient, err := newUnloggedServeLLMClient(t.TempDir(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if client != loaded {
		t.Fatal("the run was handed a different client than the one loaded")
	}
	if err := closeClient(); err != nil {
		t.Fatalf("closing the client: %v", err)
	}
}

// --reasoning-effort reaches a fresh session's configuration, for a fixed tier
// and for a level the chosen model advertises, and is applied to a resumed one.
func TestServeAppliesReasoningEffortToFreshAndResumedSessions(t *testing.T) {
	fresh := []struct {
		name   string
		effort string
		// ladder is what the model advertises; nil leaves its catalog row.
		ladder []string
	}{
		{name: "a fixed tier", effort: "low"},
		{name: "a level the model advertises", effort: "persistent", ladder: []string{"low", "medium", "high", "persistent"}},
	}
	for _, tc := range fresh {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			deps, state, args := newClearServeDeps(t)
			deps.serveLogOut = io.Discard
			if tc.ladder != nil {
				buildProfile := deps.buildProfile
				deps.buildProfile = func(ctx context.Context, c *llm.Client, ref cmdutil.ModelRef, outputSchema string, launch profileLaunch) (*provider.Profile, *agent.StartupModelListing, error) {
					profile, listing, err := buildProfile(ctx, c, ref, outputSchema, launch)
					if err != nil {
						return nil, nil, err
					}
					res := profile.Resolved()
					res.Caps.EffortValues = tc.ladder
					return profile.WithResolved(res), listing, nil
				}
			}
			var configured string
			newSession := deps.newSession
			deps.newSession = func(c *llm.Client, p *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
				configured = cfg.ReasoningEffort
				return newSession(c, p, env, cfg)
			}
			args = append(args, "--reasoning-effort", tc.effort)
			var applied string
			if err := serveUntilShutdown(t, deps, state, args, func() { applied = state.session(0).ReasoningEffort() }); err != nil {
				t.Fatal(err)
			}
			if configured != tc.effort || applied != tc.effort {
				t.Fatalf("session configured with %q and running with %q, want %q", configured, applied, tc.effort)
			}
		})
	}

	t.Run("resumed", func(t *testing.T) {
		t.Parallel()
		deps, state, args := newClearServeDeps(t)
		deps.serveLogOut = io.Discard
		id := identifier.MustNewSessionID()
		saveMeta(t, args[slices.Index(args, "--state-dir")+1], schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-test"})
		var restored *agent.Session
		restore := deps.restoreSession
		deps.restoreSession = func(c *llm.Client, p *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
			sess, err := restore(c, p, env, meta, cfg)
			restored = sess
			return sess, err
		}
		args = append(args, "--resume", id, "--reasoning-effort", "low")
		var applied string
		if err := serveUntilShutdown(t, deps, state, args, func() { applied = restored.ReasoningEffort() }); err != nil {
			t.Fatal(err)
		}
		if applied != "low" {
			t.Fatalf("resumed session reasoning effort = %q, want low", applied)
		}
	})
}

// A hub-configured token survives a rendezvous publication failure: the daemon
// logs the failure under its own session and keeps serving.
func TestServeLogsAndSurvivesAFailedRendezvousRegistration(t *testing.T) {
	t.Setenv(envvars.EVENERHubToken.Name, "configured-token")
	deps, state, args := newClearServeDeps(t)
	var diagnostics bytes.Buffer
	deps.serveLogOut = &diagnostics
	registrationErr := errors.New("registration rejected")
	deps.register = func(*rvreg.Registration, string, rendezvous.Entry) error { return registrationErr }
	var listenAddr string
	listen := deps.listen
	deps.listen = func(ctx context.Context, network, addr string) (net.Listener, error) {
		l, err := listen(ctx, network, addr)
		if err == nil {
			listenAddr = l.Addr().String()
		}
		return l, err
	}
	served := false

	if err := serveUntilShutdown(t, deps, state, args, func() { served = true }); err != nil {
		t.Fatalf("serve = %v, want the daemon to keep serving", err)
	}

	if !served {
		t.Fatal("the daemon never reached its HTTP loop")
	}
	var listening, registration int
	sessionID := state.session(0).ID()
	for _, diagnostic := range parseServeRecords(t, diagnostics.String()) {
		if diagnostic.session != sessionID {
			t.Fatalf("diagnostic belongs to session %q, want %q", diagnostic.session, sessionID)
		}
		switch {
		case strings.HasSuffix(diagnostic.message, listenAddr):
			listening++
		case strings.HasSuffix(diagnostic.message, registrationErr.Error()):
			registration++
		}
	}
	if listening != 1 || registration != 1 {
		t.Fatalf("diagnostics = %q: %d naming the listen address, %d naming the registration failure, want one each", diagnostics.String(), listening, registration)
	}
}

// serveRecord is one parsed serve record: its message and the session and
// instant fields every record carries.
type serveRecord struct{ at, session, message string }

// parseServeRecords splits captured serve output into its records. A line
// that is not shaped like a serve record fails the test.
func parseServeRecords(t *testing.T, output string) []serveRecord {
	t.Helper()
	var diagnostics []serveRecord
	for line := range strings.SplitSeq(strings.TrimSuffix(output, "\n"), "\n") {
		if line == "" {
			continue
		}
		parsed := parseServeLine(t, line)
		diagnostics = append(diagnostics, serveRecord{at: parsed.at, session: parsed.session, message: parsed.message})
	}
	return diagnostics
}

// The default subscriber count is the AppWire subscribers of the thread the
// session runs: the session reads it to decide whether a human is watching.
func TestDefaultServeSubscriberCountCountsAThreadsSubscribers(t *testing.T) {
	srv := server.NewServer(server.ServerConfig{})
	sessionID := identifier.MustNewSessionID()
	ref := appwire.LocalRef(sessionID).String()
	prepared, err := server.PrepareAppIdentityForRef("local", sessionID, ref, "")
	if err != nil {
		t.Fatal(err)
	}
	srv.ReplaceAppIdentity(prepared, nil)
	deps := defaultServeDeps()
	if got := deps.subscriberCount(srv, sessionID); got != 0 {
		t.Fatalf("subscribers before anyone subscribed = %d, want 0", got)
	}
	host := httptest.NewServer(http.HandlerFunc(srv.AppServer().ServeWebSocket))
	defer host.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	transport, err := appwire.DialWebSocket(ctx, "ws"+host.URL[len("http"):], host.Client())
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	client.Start(ctx)
	defer client.Close()
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
		t.Fatal(err)
	}
	if got := deps.subscriberCount(srv, sessionID); got != 1 {
		t.Fatalf("subscribers after one subscribed = %d, want 1", got)
	}
	if got := deps.subscriberCount(srv, "another-thread"); got != 0 {
		t.Fatalf("subscribers of another thread = %d, want 0", got)
	}
}

// An HTTP server that fails is the run's own error, and the session it was
// serving is closed on the way out.
func TestServeReturnsTheHTTPServerFailureAfterClosingTheSession(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	deps.serveLogOut = io.Discard
	errServe := errors.New("http server failed")
	deps.serveHTTP = func(*http.Server, net.Listener) error { return errServe }

	err := runServeWithDeps(args, deps)

	if !errors.Is(err, errServe) {
		t.Fatalf("serve error = %v, want %v", err, errServe)
	}
	if got := state.session(0).State(); got != agent.SessionClosed {
		t.Fatalf("session state = %q after the HTTP server failed, want %q", got, agent.SessionClosed)
	}
}

// Without a verbose sink of its own, --verbose writes its events to the
// daemon's diagnostic stream.
func TestServeVerboseEventsGoToTheDiagnosticStreamByDefault(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	args = append(args, "--verbose")
	diagnostics := &syncBuffer{}
	deps.serveLogOut = diagnostics
	observed := make(chan func(events.SessionEvent), 1)
	deps.bridge = func(_ serveServer, _ *agent.Session, observer func(events.SessionEvent), onDrained func()) {
		observed <- observer
		onDrained()
	}
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		defer state.srv.shutdown()
		select {
		case observer := <-observed:
			observer(events.SessionEvent{Kind: events.EventWarning, SessionID: "verbose-fallback-session"})
		case <-time.After(30 * time.Second): // TRIPWIRE: the bridge is attached before the daemon serves.
			t.Error("serve never attached the event observer")
		}
		return http.ErrServerClosed
	}

	if err := runServeWithDeps(args, deps); err != nil {
		t.Fatalf("serve: %v", err)
	}

	for _, line := range nonEmptyLines(diagnostics.String()) {
		var ev events.SessionEvent
		if json.Unmarshal([]byte(line), &ev) == nil && ev.SessionID == "verbose-fallback-session" && ev.Kind == events.EventWarning {
			return
		}
	}
	t.Fatalf("the diagnostic stream carries no verbose event: %s", truncate(diagnostics.String()))
}
