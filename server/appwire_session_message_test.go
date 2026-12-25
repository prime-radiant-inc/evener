package server

import (
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
)

func TestSessionMessageRequiresALivePeerProof(t *testing.T) {
	t.Parallel()
	session := newNotesTestSession(t)
	s := NewServer(ServerConfig{})
	defer s.Close()
	ref := "local:" + session.ID()
	prepared, err := PrepareAppIdentityForRef("local", session.ID(), ref, "")
	if err != nil {
		t.Fatal(err)
	}
	s.ReplaceAppIdentity(prepared, nil)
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
