package main

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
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

// blockSessionMetaWrites makes one session's metadata refuse every save until
// restore runs: a directory stands where its lock file belongs.
func blockSessionMetaWrites(t *testing.T, stateDir, sessionID string) (restore func()) {
	t.Helper()
	lock := filepath.Join(schema.SessionsDir(stateDir), sessionID+schema.SessionMetaLockSuffix)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
	}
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

// Every session a conversation moved through stays recorded as part of it. The
// newest claim says which one answers.
func TestRunServeEveryClearKeepsItsSessionInTheConversation(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	stateDir := serveFlagValue(t, args, "--state-dir")
	var conversation string
	runClearAttempt(t, deps, state, args, func(obs *clearObservation) {
		if obs.clearErr != nil {
			t.Fatalf("first clear: %v", obs.clearErr)
		}
		conversation = "local:" + obs.oldSessionID
		for _, mutation := range []string{"clear-2", "clear-3"} {
			current := state.srv.GetStatus().SessionID
			if err := state.srv.clear(t.Context(), appwire.ThreadClearParams{
				Ref: conversation, ClientMutationID: mutation, ExpectedInstanceID: current,
			}); err != nil {
				t.Fatalf("%s: %v", mutation, err)
			}
		}
	})
	if got := claimedWorkspaceRef(t, stateDir, state.session(0).ID()); got != "" {
		t.Errorf("the session that opened the conversation claims %q", got)
	}
	var newest schema.SessionMeta
	for i := 1; i <= 3; i++ {
		meta, err := schema.LoadSessionMeta(stateDir, state.session(i).ID())
		if err != nil {
			t.Fatal(err)
		}
		if meta.WorkspaceRef != conversation {
			t.Errorf("session %d claims %q, want %q", i, meta.WorkspaceRef, conversation)
		}
		if i > 1 && !schema.ConversationClaimOutranks(meta, newest) {
			t.Errorf("session %d does not outrank the one it replaced", i)
		}
		newest = meta
	}
}

// A daemon that dies after the replacement recorded its claim and before the
// swap leaves the old session as the one that is resumed. What is written there
// afterwards has to be what the conversation shows, so its daemon takes the
// claims back; a session it replaced earlier keeps its own.
func TestRunServeResumedSessionTakesTheConversationBack(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	stateDir := serveFlagValue(t, args, "--state-dir")
	cleared := runClearAttempt(t, deps, state, args, func(obs *clearObservation) {
		if err := state.srv.clear(t.Context(), appwire.ThreadClearParams{
			Ref: "local:" + obs.oldSessionID, ClientMutationID: "clear-again", ExpectedInstanceID: obs.newSessionID,
		}); err != nil {
			t.Fatalf("second clear: %v", err)
		}
	})
	opened, first, second := cleared.oldSessionID, cleared.newSessionID, state.session(2).ID()
	conversation := "local:" + opened

	for _, step := range []struct {
		resumed string
		claims  map[string]string
	}{
		{second, map[string]string{first: conversation, second: conversation}},
		{first, map[string]string{first: conversation, second: ""}},
		{opened, map[string]string{first: "", second: ""}},
	} {
		resumed, resumedState, _ := newClearServeDeps(t)
		resumed.serveHTTP = func(*http.Server, net.Listener) error {
			// The claims are right while the daemon runs: it may never get to stop.
			for id, want := range step.claims {
				if got := claimedWorkspaceRef(t, stateDir, id); got != want {
					t.Errorf("with %s resumed, %s claims %q, want %q", step.resumed, id, got, want)
				}
			}
			resumedState.srv.shutdown()
			return http.ErrServerClosed
		}
		if err := runServeWithDeps(append(args, "--resume", step.resumed), resumed); err != nil {
			t.Fatalf("resume %s: %v", step.resumed, err)
		}
	}
}

// A clear can fail on a disk that also refuses to undo it. The old session
// serves on, and the conversation is its own again by the time its daemon ends.
func TestRunServeFailedClearWithdrawsItsClaimOnceTheDiskAllows(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	stateDir := serveFlagValue(t, args, "--state-dir")
	updateIdentity := deps.updateIdentity
	var restore func()
	deps.updateIdentity = func(reg *rvreg.Registration, id, workingDir string) error {
		// From here on the replacement's record cannot be written: its lock file
		// is a directory. Every other session's still can.
		restore = blockSessionMetaWrites(t, stateDir, id)
		return updateIdentity(reg, id, workingDir)
	}
	state.failRendezvous = true
	obs := runClearAttempt(t, deps, state, args, func(obs *clearObservation) {
		if got := claimedWorkspaceRef(t, stateDir, obs.newSessionID); got == "" {
			t.Fatal("the withdrawal was saved, so the fixture proves nothing")
		}
		restore()
	})
	if obs.clearErr == nil {
		t.Fatal("clear succeeded without its rendezvous update")
	}
	if got := claimedWorkspaceRef(t, stateDir, obs.newSessionID); got != "" {
		t.Errorf("abandoned replacement still claims %q", got)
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
