package server

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func readThreadWithConfig(t *testing.T, config schema.ConfigSnapshot) appwire.Thread {
	t.Helper()
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	publishEnvelope(srv, &stubThreadEnvelopeSource{meta: schema.SessionMeta{
		ID:     "th_1",
		Config: config,
	}})
	return readThreadOverWire(t, srv, "local:th_1")
}

// The daemon reports the session's persisted memory and non-interactive
// choices from its own metadata, so a reader constraining a child launch uses
// the parent's actual settings rather than any hub-side assumption.
func TestThreadEnvelopeMetaProjectsMemoryAndNonInteractive(t *testing.T) {
	thread := readThreadWithConfig(t, schema.ConfigSnapshot{
		DisableMemory:  true,
		NonInteractive: true,
	})
	if !thread.Evener.DisableMemory {
		t.Fatal("thread.Evener.DisableMemory = false, want the meta's memory opt-out")
	}
	if !thread.Evener.NonInteractive {
		t.Fatal("thread.Evener.NonInteractive = false, want the meta's non-interactive setting")
	}
}

func TestThreadEnvelopeMetaLeavesMemoryAndNonInteractiveOffByDefault(t *testing.T) {
	thread := readThreadWithConfig(t, schema.ConfigSnapshot{})
	if thread.Evener.DisableMemory {
		t.Fatal("thread.Evener.DisableMemory = true, want false for an ordinary session")
	}
	if thread.Evener.NonInteractive {
		t.Fatal("thread.Evener.NonInteractive = true, want false for an ordinary session")
	}
}

// The daemon reports its own start-time SessionSpawning property from its
// persisted metadata, so a hub reader sees the session's authority rather than
// a hub-side preference.
func TestThreadEnvelopeMetaProjectsSessionSpawning(t *testing.T) {
	thread := readThreadWithConfig(t, schema.ConfigSnapshot{SessionSpawning: true})
	if !thread.Evener.SessionSpawning {
		t.Fatal("thread.Evener.SessionSpawning = false, want the meta's start-time property")
	}
}

func TestThreadEnvelopeMetaLeavesSessionSpawningFalseWhenNotStarted(t *testing.T) {
	thread := readThreadWithConfig(t, schema.ConfigSnapshot{})
	if thread.Evener.SessionSpawning {
		t.Fatal("thread.Evener.SessionSpawning = true, want false for an ordinary session")
	}
}
