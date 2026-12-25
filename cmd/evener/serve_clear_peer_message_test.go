//go:build unix

package main

import (
	"context"
	"io"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// A Stop leaves another session's message unread until the user returns, and
// its sender has already been told it was delivered. Clear must not drop it.
func TestRunServeClearRefusesAnUnreadPeerMessage(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	installServeScriptedProvider(t, &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			close(started)
			<-release
			return scriptedCommunicate("too late")
		},
	}})
	deps, state, args := newClearServeDeps(t)
	deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
		client, err := serveLoadClient("")
		return client, func() error { return nil }, err
	}
	state.beforeClear = func(sess *agent.Session) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, _ = sess.ProcessInput(ctx, "work to stop", nil)
		}()
		<-started
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
			ClientMutationID: "stop-before-message",
		}, func() {
			cancel()
			close(release)
			<-finished
		}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		delivery, err := sess.AcceptPeerMessage(agent.PeerMessage{
			ID: "peer-1", FromRef: "local:sender", FromName: "sender", Text: "the schema moved",
		})
		if err != nil {
			t.Fatalf("AcceptPeerMessage: %v", err)
		}
		if delivery != appwire.SessionMessageStoppedByUser {
			t.Fatalf("delivery = %q, want %q", delivery, appwire.SessionMessageStoppedByUser)
		}
	}

	obs := runClearAttempt(t, deps, state, args, nil)

	if obs.clearErr == nil {
		t.Fatal("clear replaced a session holding an unread message")
	}
	if obs.currentSessionID != obs.oldSessionID || obs.newSessionID != "" {
		t.Fatalf("current = %q, replacement = %q, want the old session %q kept", obs.currentSessionID, obs.newSessionID, obs.oldSessionID)
	}
}
