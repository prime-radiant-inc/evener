package main

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testwait"
)

// A harness session's reply continues the exchange it answers, so the hub can
// end a loop; its user's next turn starts afresh.
func TestACPPeerReplyCarriesTheExchangeItAnswers(t *testing.T) {
	w, _, _ := startTestCompactionWorker(t, "no-compact-cmd")
	fullHost, err := openACPFullHost(acpFullHostOptions{
		ctx: t.Context(), profile: acpprofile.Profile{ID: "claude", Agent: "claude"}, cwd: t.TempDir(),
		stateDir: t.TempDir(), sessionID: identifier.MustNewSessionID(), launch: acpFullLaunchConfig{peerMessaging: true},
	})
	if err != nil {
		t.Fatalf("openACPFullHost: %v", err)
	}
	defer fullHost.Close()
	hub := &stubManagerHubClient{}
	fullHost.session.SetHubClient(hub)
	w.mu.Lock()
	w.fullHost = fullHost
	w.mu.Unlock()

	lineageOfNextSend := func(accept func() error) int {
		t.Helper()
		if err := accept(); err != nil {
			t.Fatalf("accept input: %v", err)
		}
		w.mu.Lock()
		w.startNextLocked()
		started := w.active != nil
		w.mu.Unlock()
		if !started {
			t.Fatal("the accepted input started no turn")
		}
		res, err := fullHost.session.InvokeExternalTool(t.Context(), "send", "delegate_send", json.RawMessage(`{"to":"local:other","content":"hello"}`))
		if err != nil || res.IsError || hub.lastReq.Message == nil {
			t.Fatalf("delegate_send = %+v, %v", res, err)
		}
		testwait.Until(t, "the turn settles", func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.active == nil
		})
		return provenance.SessionMessages(hub.lastReq.Message.Provenance)
	}
	if got := lineageOfNextSend(func() error {
		_, err := w.input.AcceptPeerMessage(agent.PeerMessage{ID: "m1", FromRef: "local:other", FromName: "Other", Text: "hi", Provenance: provenance.WithSessionMessage(nil, "local:other", "m1")})
		return err
	}); got != 1 {
		t.Fatalf("a reply carries %d earlier messages, want 1", got)
	}
	if got := lineageOfNextSend(func() error {
		_, err := w.input.AcceptTurnStart(appwire.TurnStartParams{ClientMutationID: "start-1", ExpectedInstanceID: w.id, Input: []appwire.InputItem{{Type: "text", Text: "carry on"}}}, acpHumanActor(), false)
		return err
	}); got != 0 {
		t.Fatalf("a send from the user's turn carries %d earlier messages, want none", got)
	}
}
