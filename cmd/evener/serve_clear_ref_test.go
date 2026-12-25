package main

import (
	"net"
	"net/http"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

// claimedWorkspaceRef is the conversation ref a session's saved metadata claims
// beyond its own.
func claimedWorkspaceRef(t *testing.T, stateDir, sessionID string) string {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load session %s: %v", sessionID, err)
	}
	return meta.WorkspaceRef
}

func serveFlagValue(t *testing.T, args []string, flag string) string {
	t.Helper()
	for i, arg := range args[:len(args)-1] {
		if arg == flag {
			return args[i+1]
		}
	}
	t.Fatalf("serve arguments %v carry no %s", args, flag)
	return ""
}

// The daemon that installed a replacement is not the only one that ever serves
// it: after an exit or a crash the replacement is resumed by its own ID. That
// daemon must answer for the conversation the replacement took over, or the
// conversation falls back to the session that was cleared.
func TestRunServeResumedReplacementServesTheConversationItTookOver(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	runDir := serveFlagValue(t, args, "--run-dir")
	cleared := runClearAttempt(t, deps, state, args, nil)
	if cleared.clearErr != nil {
		t.Fatalf("clear: %v", cleared.clearErr)
	}
	conversation := "local:" + cleared.oldSessionID

	resumed, resumedState, _ := newClearServeDeps(t)
	var entries []rendezvous.Entry
	var servedRef, servedID string
	resumed.serveHTTP = func(*http.Server, net.Listener) error {
		read := readServerThread(t, resumedState.srv.Server)
		servedRef, servedID = read.Thread.Evener.Ref, read.Thread.ID
		var err error
		if entries, err = rendezvous.List(runDir); err != nil {
			t.Errorf("list rendezvous: %v", err)
		}
		resumedState.srv.shutdown()
		return http.ErrServerClosed
	}
	if err := runServeWithDeps(append(args, "--resume", cleared.newSessionID), resumed); err != nil {
		t.Fatalf("resume the replacement: %v", err)
	}
	if servedID != cleared.newSessionID || servedRef != conversation {
		t.Errorf("resumed daemon serves thread %q as %q, want %q as %q", servedID, servedRef, cleared.newSessionID, conversation)
	}
	if len(entries) != 1 || entries[0].SessionID != cleared.newSessionID || entries[0].WorkspaceRef != conversation {
		t.Errorf("resumed daemon registered %+v, want session %q for %q", entries, cleared.newSessionID, conversation)
	}
}

// One conversation has one current session. A replacement that is itself cleared
// stops answering for the conversation, so a later resume of it cannot take the
// conversation back.
func TestRunServeSecondClearMovesTheConversationToTheNewestSession(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	stateDir := serveFlagValue(t, args, "--state-dir")
	first := runClearAttempt(t, deps, state, args, func(obs *clearObservation) {
		if obs.clearErr != nil {
			t.Fatalf("first clear: %v", obs.clearErr)
		}
		if err := state.srv.clear(t.Context(), appwire.ThreadClearParams{
			Ref: "local:" + obs.oldSessionID, ClientMutationID: "clear-again", ExpectedInstanceID: obs.newSessionID,
		}); err != nil {
			t.Fatalf("second clear: %v", err)
		}
	})
	newest := state.session(2)
	if newest == nil {
		t.Fatal("the second clear installed no session")
	}
	conversation := "local:" + first.oldSessionID
	if got := claimedWorkspaceRef(t, stateDir, newest.ID()); got != conversation {
		t.Errorf("newest session claims %q, want %q", got, conversation)
	}
	for _, id := range []string{first.oldSessionID, first.newSessionID} {
		if got := claimedWorkspaceRef(t, stateDir, id); got != "" {
			t.Errorf("cleared session %s still claims %q", id, got)
		}
	}
}

// A clear that fails leaves the old session current, so the session it built
// must not keep a claim on the conversation.
func TestRunServeFailedClearLeavesTheConversationToTheOldSession(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	state.failRendezvous = true
	obs := runClearAttempt(t, deps, state, args, nil)
	if obs.clearErr == nil {
		t.Fatal("clear succeeded without its rendezvous update")
	}
	if got := claimedWorkspaceRef(t, serveFlagValue(t, args, "--state-dir"), obs.newSessionID); got != "" {
		t.Errorf("abandoned replacement claims %q", got)
	}
}
