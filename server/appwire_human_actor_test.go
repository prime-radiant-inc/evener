package server

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestInputActorHumanProofIsNotManager(t *testing.T) {
	s := NewServer(ServerConfig{})
	defer s.Close()
	allowHumanActorProof(s)
	actor, manager, err := s.inputActor(context.Background(), &appwire.SessionActorProof{Actor: appwire.SessionActor{Kind: "human"}})
	if err != nil {
		t.Fatalf("inputActor: %v", err)
	}
	if manager {
		t.Fatal("a verified human actor was treated as a Manager")
	}
	if actor.Kind != "human" {
		t.Fatalf("actor kind = %q, want human", actor.Kind)
	}
}
