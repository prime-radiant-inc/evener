package server

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestManagerInputNeverFallsBackToHumanCallback(t *testing.T) {
	s := NewServer(ServerConfig{})
	defer s.Close()
	setAppIdentity(t, s, "local", "worker")
	s.UpdateSessionInfo("worker", "", "")
	s.SetState("idle")
	humanCalls, managerCalls := 0, 0
	s.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Start: func(appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			humanCalls++
			return appwire.TurnStartResponse{}, nil
		},
		StartAs: func(p appwire.TurnStartParams, a schema.SessionActor) (appwire.TurnStartResponse, error) {
			managerCalls++
			if a.Kind != "manager" || a.ManagerRef != "local:manager" {
				t.Fatalf("actor=%+v", a)
			}
			return appwire.TurnStartResponse{}, nil
		},
	})
	params := appwire.TurnStartParams{ThreadID: "worker", ExpectedInstanceID: "worker", ClientMutationID: "one", Input: []appwire.InputItem{{Type: "text", Text: "answer"}}}
	if _, err := s.handleAppTurnStart(withSessionActor(context.Background(), schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}), params); err != nil {
		t.Fatal(err)
	}
	if managerCalls != 1 || humanCalls != 0 {
		t.Fatalf("manager=%d human=%d", managerCalls, humanCalls)
	}
	s.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{Start: func(appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		humanCalls++
		return appwire.TurnStartResponse{}, nil
	}})
	if _, err := s.handleAppTurnStart(withSessionActor(context.Background(), schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}), params); err == nil {
		t.Fatal("manager fell back to human callback")
	}
	if humanCalls != 0 {
		t.Fatalf("human callback called %d times", humanCalls)
	}
}

func TestManagerInputProofAuthenticatesBindingButLabelsCaller(t *testing.T) {
	session := newNotesTestSession(t)
	s := NewServer(ServerConfig{})
	defer s.Close()
	setAppIdentity(t, s, "local", session.ID())
	s.SetSessionTools(func() *agent.Session { return session })
	client := dialServerAppWire(t, s)
	workerRef := "local:" + session.ID()
	binding := appwire.SessionBinding{Ref: workerRef, InstanceID: session.ID(), HubID: "hub", BindingID: "worker-binding"}
	var bound appwire.SessionBinding
	if err := client.Request(t.Context(), appwire.MethodRuntimeSessionBind, binding, &bound); err != nil {
		t.Fatal(err)
	}
	proof := appwire.SessionActorProof{BindingID: binding.BindingID, CallerRef: "local:manager-origin", Actor: appwire.SessionActor{Kind: "manager"}}
	actor, manager, err := s.inputActor(t.Context(), &proof)
	if err != nil || !manager || actor.Kind != "manager" || actor.ManagerRef != proof.CallerRef {
		t.Fatalf("valid caller proof: actor=%+v manager=%v err=%v", actor, manager, err)
	}
	for _, caller := range []string{"", "not-a-ref", workerRef} {
		bad := proof
		bad.CallerRef = caller
		if _, _, err := s.inputActor(t.Context(), &bad); err == nil {
			t.Fatalf("unauthentic caller ref %q accepted", caller)
		}
	}
	bad := proof
	bad.BindingID = "not-this-worker-binding"
	if _, _, err := s.inputActor(t.Context(), &bad); err == nil {
		t.Fatal("forged binding ID accepted")
	}
	bad = proof
	bad.Actor.ManagerRef = workerRef
	if _, _, err := s.inputActor(t.Context(), &bad); err == nil {
		t.Fatal("forged actor label accepted")
	}

	s.UpdateSessionInfo(session.ID(), "", "")
	s.SetState("idle")
	starter := proof
	starter.CallerRef = "local:parent"
	starter.Actor = appwire.SessionActor{Kind: "agent", AgentSessionID: "parent-session"}
	var got schema.SessionActor
	s.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{StartAs: func(p appwire.TurnStartParams, actor schema.SessionActor) (appwire.TurnStartResponse, error) {
		if p.ManagerProof != nil {
			t.Fatal("proof passed through to turn")
		}
		got = actor
		return appwire.TurnStartResponse{}, nil
	}})
	params := appwire.TurnStartParams{ThreadID: session.ID(), ExpectedInstanceID: session.ID(), ClientMutationID: "one", Input: []appwire.InputItem{{Type: "text", Text: "task"}}, ManagerProof: &starter}
	wantStarter := schema.SessionActor{Kind: "agent", AgentRef: "local:parent", AgentSessionID: "parent-session"}
	if _, err := s.handleAppTurnStart(t.Context(), params); err != nil || got != wantStarter {
		t.Fatalf("starter = %+v, err = %v", got, err)
	}
	if _, _, err := s.inputActor(t.Context(), &starter); err == nil {
		t.Fatal("starter gained manager authority")
	}
	starter.Actor.AgentRef = "local:forged"
	if _, err := s.handleAppTurnStart(t.Context(), params); err == nil {
		t.Fatal("forged starter label accepted")
	}
	starter.Actor.AgentRef = ""
	starter.BindingID = "unbound"
	if _, err := s.handleAppTurnStart(t.Context(), params); err == nil {
		t.Fatal("unbound starter accepted")
	}
}

func TestSessionMessageRequiresALivePeerProof(t *testing.T) {
	t.Parallel()
	session := newNotesTestSession(t)
	s := NewServer(ServerConfig{})
	defer s.Close()
	ref := "local:" + session.ID()
	setAppIdentity(t, s, "local", session.ID())
	s.SetSessionTools(func() *agent.Session { return session })
	var delivered []agent.PeerMessage
	s.SetSessionMessageFunc(func(m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
		delivered = append(delivered, m)
		return appwire.SessionMessageWoken, nil
	})
	client := dialServerAppWire(t, s)
	binding := appwire.SessionBinding{Ref: ref, InstanceID: session.ID(), HubID: "hub", BindingID: "binding"}
	if err := client.Request(t.Context(), appwire.MethodRuntimeSessionBind, binding, &appwire.SessionBinding{}); err != nil {
		t.Fatal(err)
	}

	send := func(proof *appwire.SessionActorProof) (appwire.SessionMessageResponse, error) {
		var response appwire.SessionMessageResponse
		err := client.Request(t.Context(), appwire.MethodEvenerSessionMessage, appwire.SessionMessageDeliverParams{
			Ref: ref, ExpectedInstanceID: session.ID(), ClientMutationID: "m1", Proof: proof,
			FromName: "Sender", FromProject: "evener", Text: "hello",
		}, &response)
		return response, err
	}
	proof := func(bindingID, caller, kind string) *appwire.SessionActorProof {
		return &appwire.SessionActorProof{BindingID: bindingID, CallerRef: caller, Actor: appwire.SessionActor{Kind: kind}}
	}
	for name, refused := range map[string]*appwire.SessionActorProof{
		"no proof":      nil,
		"wrong binding": proof("other", "local:sender", "peer"),
		"manager proof": proof("binding", "local:sender", "manager"),
		"itself":        proof("binding", ref, "peer"),
	} {
		if _, err := send(refused); err == nil {
			t.Errorf("%s: message accepted", name)
		}
	}
	if len(delivered) != 0 {
		t.Fatalf("refused messages were delivered: %+v", delivered)
	}

	response, err := send(proof("binding", "local:sender", "peer"))
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if response.Delivery != appwire.SessionMessageWoken || response.MessageID != "m1" {
		t.Fatalf("response = %+v", response)
	}
	want := agent.PeerMessage{ID: "m1", FromRef: "local:sender", FromName: "Sender", FromProject: "evener", Text: "hello"}
	if len(delivered) != 1 || delivered[0] != want {
		t.Fatalf("delivered = %+v, want %+v", delivered, want)
	}

	if _, _, err := s.inputActor(t.Context(), proof("binding", "local:sender", "peer")); err == nil {
		t.Fatal("a peer proof was accepted as Manager input")
	}
}

// The hub names the sending hub on a delivery it brings the daemon; the
// daemon hands that name to the session with the message, and a delivery
// without one reaches the session with none.
func TestPeerMessageFrameNamesFromHub(t *testing.T) {
	t.Parallel()
	session := newNotesTestSession(t)
	s := NewServer(ServerConfig{})
	defer s.Close()
	ref := "local:" + session.ID()
	setAppIdentity(t, s, "local", session.ID())
	s.SetSessionTools(func() *agent.Session { return session })
	var delivered []agent.PeerMessage
	s.SetSessionMessageFunc(func(m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
		delivered = append(delivered, m)
		return session.AcceptPeerMessage(m)
	})
	client := dialServerAppWire(t, s)
	binding := appwire.SessionBinding{Ref: ref, InstanceID: session.ID(), HubID: "hub", BindingID: "binding"}
	if err := client.Request(t.Context(), appwire.MethodRuntimeSessionBind, binding, &appwire.SessionBinding{}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, fromHub string
	}{{"m1", "magic-kingdom"}, {"m2", ""}} {
		var response appwire.SessionMessageResponse
		if err := client.Request(t.Context(), appwire.MethodEvenerSessionMessage, appwire.SessionMessageDeliverParams{
			Ref: ref, ExpectedInstanceID: session.ID(), ClientMutationID: tc.id,
			Proof:    &appwire.SessionActorProof{BindingID: "binding", CallerRef: "local:sender", Actor: appwire.SessionActor{Kind: "peer"}},
			FromName: "x", FromProject: "evener", FromHub: tc.fromHub, Text: "hello",
		}, &response); err != nil {
			t.Fatalf("send %s: %v", tc.id, err)
		}
	}
	if len(delivered) != 2 {
		t.Fatalf("delivered = %+v, want two messages", delivered)
	}
	if delivered[0].FromHub != "magic-kingdom" || delivered[1].FromHub != "" {
		t.Fatalf("from hubs = %q, %q; want %q then none", delivered[0].FromHub, delivered[1].FromHub, "magic-kingdom")
	}
}
