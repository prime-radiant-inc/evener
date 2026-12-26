package server

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// The daemon reports the session's persisted memory and non-interactive
// choices from its own metadata, so a reader constraining a child launch uses
// the parent's actual settings rather than any hub-side assumption.
func TestThreadEnvelopeMetaProjectsMemoryAndNonInteractive(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	publishEnvelope(srv, &stubThreadEnvelopeSource{meta: schema.SessionMeta{
		ID: "th_1",
		Config: schema.ConfigSnapshot{
			DisableMemory:  true,
			NonInteractive: true,
		},
	}})

	thread := readThreadOverWire(t, srv, "local:th_1")
	if !thread.Evener.DisableMemory {
		t.Fatal("thread.Evener.DisableMemory = false, want the meta's memory opt-out")
	}
	if !thread.Evener.NonInteractive {
		t.Fatal("thread.Evener.NonInteractive = false, want the meta's non-interactive setting")
	}
}

func TestThreadEnvelopeMetaLeavesMemoryAndNonInteractiveOffByDefault(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	publishEnvelope(srv, &stubThreadEnvelopeSource{meta: schema.SessionMeta{ID: "th_1"}})

	thread := readThreadOverWire(t, srv, "local:th_1")
	if thread.Evener.DisableMemory {
		t.Fatal("thread.Evener.DisableMemory = true, want false for an ordinary session")
	}
	if thread.Evener.NonInteractive {
		t.Fatal("thread.Evener.NonInteractive = true, want false for an ordinary session")
	}
}
