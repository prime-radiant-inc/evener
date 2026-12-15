package server

import (
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

func newACPBindingServer(t *testing.T) (*Server, func() *runtimeHubClients) {
	t.Helper()
	s := NewServer(ServerConfig{ACPHarness: "fixture"})
	t.Cleanup(s.Close)
	setAppIdentity(t, s, "local", "instance")
	var registry *runtimeHubClients
	s.SetTestOnlySessionToolsPublished(func(r *runtimeHubClients) { registry = r })
	s.SetSessionTools(func() *agent.Session { return nil })
	return s, func() *runtimeHubClients { return registry }
}

func bindACP(t *testing.T, s *Server, hubID, bindingID string) {
	t.Helper()
	client := dialServerAppWire(t, s)
	binding := appwire.SessionBinding{Ref: "local:instance", InstanceID: "instance", HubID: hubID, BindingID: bindingID}
	var bound appwire.SessionBinding
	if err := client.Request(t.Context(), appwire.MethodRuntimeSessionBind, binding, &bound); err != nil {
		t.Fatalf("bind ACP runtime: %v", err)
	}
}

func acpHumanProof() appwire.SessionActorProof {
	return appwire.SessionActorProof{
		CallerRef: "local:instance",
		BindingID: "binding",
		Actor:     appwire.SessionActor{Kind: "human"},
	}
}

func TestACPSessionToolsBindingIsProofOnly(t *testing.T) {
	s, _ := newACPBindingServer(t)
	bindACP(t, s, "hub", "binding")
	s.mu.RLock()
	resolve := s.resolveManagerActor
	s.mu.RUnlock()
	if resolve == nil {
		t.Fatal("ACP binding installed no actor resolver")
	}
	if _, err := resolve(acpHumanProof()); err != nil {
		t.Fatalf("human proof rejected: %v", err)
	}
	manager := acpHumanProof()
	manager.Actor = appwire.SessionActor{Kind: "manager"}
	if _, err := resolve(manager); err == nil {
		t.Fatal("proof-only ACP binding admitted a Manager actor")
	}
}

func TestACPSessionToolsBindingExpiresOnIdentityChange(t *testing.T) {
	s, _ := newACPBindingServer(t)
	bindACP(t, s, "hub", "binding")
	s.mu.RLock()
	resolve := s.resolveManagerActor
	s.mu.RUnlock()
	setAppIdentity(t, s, "local", "replacement")
	if _, err := resolve(acpHumanProof()); err == nil {
		t.Fatal("binding survived an identity change")
	}
}

func TestACPSessionToolsBindingExpiresOnDisconnect(t *testing.T) {
	s, registry := newACPBindingServer(t)
	client := dialServerAppWire(t, s)
	binding := appwire.SessionBinding{Ref: "local:instance", InstanceID: "instance", HubID: "hub", BindingID: "binding"}
	var bound appwire.SessionBinding
	if err := client.Request(t.Context(), appwire.MethodRuntimeSessionBind, binding, &bound); err != nil {
		t.Fatalf("bind ACP runtime: %v", err)
	}
	if registry() == nil {
		t.Fatal("ACP binding installed no registry")
	}
	s.mu.RLock()
	resolve := s.resolveManagerActor
	s.mu.RUnlock()
	if err := client.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	testwait.Until(t, "ACP binding expiry after disconnect", func() bool {
		_, err := resolve(acpHumanProof())
		return err != nil
	})
}
