package server

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// setAppIdentity prepares and installs an empty-history AppWire identity for
// srv, failing the test if PrepareAppIdentityForRef rejects the inputs.
func setAppIdentity(t testing.TB, srv *Server, sourceID, threadID string) {
	t.Helper()
	if sourceID == "" {
		sourceID = appwire.LocalSourceID
	}
	ref := appwire.Ref{SourceID: sourceID, ThreadID: threadID}.String()
	prepared, err := PrepareAppIdentityForRef(sourceID, threadID, ref, "")
	if err != nil {
		t.Fatalf("PrepareAppIdentityForRef(%q, %q, %q): %v", sourceID, threadID, ref, err)
	}
	srv.ReplaceAppIdentity(prepared, nil)
}

// allowHumanActorProof installs a resolver that accepts a human actor proof and
// rejects a Manager proof. Handler tests use it to exercise the human path
// without a live session-tools binding.
func allowHumanActorProof(srv *Server) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.resolveManagerActor = func(proof appwire.SessionActorProof) (schema.SessionActor, error) {
		if proof.Actor.Kind == "human" && proof.Actor.ManagerRef == "" {
			return schema.SessionActor{Kind: "human"}, nil
		}
		return schema.SessionActor{}, appwire.InvalidRequest("not a human proof")
	}
}
