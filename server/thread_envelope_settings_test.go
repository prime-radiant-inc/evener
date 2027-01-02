package server

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func readThreadWithConfig(t *testing.T, config schema.ConfigSnapshot) appwire.Thread {
	t.Helper()
	srv := newIdentifiedTestServer(t, "local", "th_1")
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

// TestThreadEnvelopeSeedProjectsManagerFromMeta mirrors the Access half of the
// facetMeta sample: the daemon owns the start-time Manager property, persists it
// in session meta, and the envelope carries it to thread/read, so a client
// reading a live session sees Manager from the session itself, not from a
// hub-side preference.
func TestThreadEnvelopeSeedProjectsManagerFromMeta(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "th_1")
	source := &stubThreadEnvelopeSource{}
	source.meta.Manager = true
	source.meta.ProjectManager = true
	publishEnvelope(srv, source)

	thread := readThreadOverWire(t, srv, "local:th_1")
	if !thread.Evener.Manager || !thread.Evener.ProjectManager {
		t.Fatal("thread missing start-time Project Manager role")
	}
}

// TestThreadEnvelopeSeedLeavesManagerFalseWhenNotStarted mirrors the absent
// half: an ordinary session reads Manager false, never invented.
func TestThreadEnvelopeSeedLeavesManagerFalseWhenNotStarted(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "th_1")
	publishEnvelope(srv, &stubThreadEnvelopeSource{})

	thread := readThreadOverWire(t, srv, "local:th_1")
	if thread.Evener.Manager || thread.Evener.ProjectManager {
		t.Fatal("thread.Evener.Manager = true, want false for an ordinary session")
	}
}

// TestManagerMetaComesFromSessionConfig pins the production link the stub tests
// cannot see: a session constructed with the flag reports it in Meta(), which
// is what liveThreadEnvelopeSource samples, so the daemon reports Manager from
// the session itself rather than any hub-side record.
func TestManagerMetaComesFromSessionConfig(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient()
	for _, want := range []bool{true, false} {
		sess, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{
			StateDir: filepath.Join(root, "state"),
			Manager:  want,
			LLMSleep: noSleep,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := sess.Meta().Manager; got != want {
			t.Fatalf("Meta().Manager = %v, want the session's start-time %v", got, want)
		}
		sess.Close()
	}
}
