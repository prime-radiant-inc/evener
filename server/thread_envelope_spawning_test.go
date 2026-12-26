package server

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// The daemon reports its own start-time SessionSpawning property from its
// persisted metadata, so a hub reader sees the session's authority rather than
// a hub-side preference.
func TestThreadEnvelopeMetaProjectsSessionSpawning(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	publishEnvelope(srv, &stubThreadEnvelopeSource{meta: schema.SessionMeta{
		ID:     "th_1",
		Config: schema.ConfigSnapshot{SessionSpawning: true},
	}})

	thread := readThreadOverWire(t, srv, "local:th_1")
	if !thread.Evener.SessionSpawning {
		t.Fatal("thread.Evener.SessionSpawning = false, want the meta's start-time property")
	}
}

func TestThreadEnvelopeMetaLeavesSessionSpawningFalseWhenNotStarted(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	publishEnvelope(srv, &stubThreadEnvelopeSource{meta: schema.SessionMeta{ID: "th_1"}})

	thread := readThreadOverWire(t, srv, "local:th_1")
	if thread.Evener.SessionSpawning {
		t.Fatal("thread.Evener.SessionSpawning = true, want false for an ordinary session")
	}
}
