package server

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestACPPermissionPendingSurvivesDeniedActor(t *testing.T) {
	s := NewServer(ServerConfig{})
	defer s.Close()
	allowHumanActorProof(s)
	setAppIdentity(t, s, "local", "root")
	card := appwire.ACPPermission{
		RequestID: "req-1",
		Options:   []appwire.ACPPermissionOption{{OptionID: "yes", Name: "Allow", Kind: "allow_once"}},
	}
	s.SetACPPermissions([]appwire.ACPPermission{card})
	resolved := false
	s.SetACPPermissionResolver(func(string, string) error {
		resolved = true
		s.SetACPPermissions(nil)
		return nil
	})

	denied := appwire.ACPPermissionResolveParams{
		ActorProof: &appwire.SessionActorProof{Actor: appwire.SessionActor{Kind: "manager"}},
		Ref:        "local:root",
		RequestID:  card.RequestID,
		OptionID:   "yes",
	}
	if _, err := s.handleAppACPPermissionResolve(context.Background(), denied); err == nil {
		t.Fatal("a non-human actor decided the permission")
	}
	if resolved {
		t.Fatal("the denied actor reached the resolver")
	}
	if pending := s.appThread().Evener.PendingACPPermissions; len(pending) != 1 || pending[0].RequestID != card.RequestID {
		t.Fatalf("pending permissions after denial = %+v, want the original card", pending)
	}

	human := denied
	human.ActorProof = &appwire.SessionActorProof{Actor: appwire.SessionActor{Kind: "human"}}
	if _, err := s.handleAppACPPermissionResolve(context.Background(), human); err != nil {
		t.Fatalf("human decision refused: %v", err)
	}
	if !resolved {
		t.Fatal("the human decision did not reach the resolver")
	}
	if pending := s.appThread().Evener.PendingACPPermissions; len(pending) != 0 {
		t.Fatalf("pending permissions after human decision = %+v, want none", pending)
	}
}
