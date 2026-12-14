package agent

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// legacySessionOriginEnv is the retired launch marker's variable name. It is
// spelled literally because the envvars registry no longer declares it.
const legacySessionOriginEnv = "EVENER_SESSION_ORIGIN"

// TestSessionOriginRetiredFromFreshSessions proves a fresh session ignores the
// retired EVENER_SESSION_ORIGIN marker, so the hub no longer groups a project
// by how its sessions began.
func TestSessionOriginRetiredFromFreshSessions(t *testing.T) {
	t.Setenv(legacySessionOriginEnv, "test")
	sess := newTestSession(t)
	if got := sess.Meta().Origin; got != "" {
		t.Fatalf("fresh Origin = %q, want empty: the retired launch marker must not classify new sessions", got)
	}
}

// restoreSessionWithOrigin restores a session from a persisted meta whose
// Origin field is set to origin. It follows the minimal
// RestoreSessionFromMetaWithConfig harness used by
// TestAskUser_RestoredSubagentStaysInvisible (session_ask_test.go): no
// StateDir is needed since RestoreSessionFromMetaWithConfig takes the meta
// value directly rather than reading it from disk.
func restoreSessionWithOrigin(t *testing.T, origin string) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	meta := schema.SessionMeta{
		ID:        "restored-origin-session",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Origin:    origin,
		Config:    (SessionConfig{}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	return restored
}

// TestSessionOriginResumeNotClobberedByEnv pins the resume-preservation
// invariant: restoring a session whose persisted meta.Origin is empty must NOT
// pick up whatever EVENER_SESSION_ORIGIN happens to be set in the ambient
// environment at restore time. Resume takes the origin from the saved meta
// alone.
func TestSessionOriginResumeNotClobberedByEnv(t *testing.T) {
	t.Setenv(legacySessionOriginEnv, "test")
	restored := restoreSessionWithOrigin(t, "")
	if got := restored.Meta().Origin; got != "" {
		t.Fatalf("resumed Origin = %q, want \"\" (persisted empty Origin must not be clobbered by ambient EVENER_SESSION_ORIGIN)", got)
	}
}

// TestSessionOriginResumePreservesPersistedValue is the symmetric positive
// case: a saved meta.Origin of "test" survives resume unchanged, so old records
// remain readable after the launch marker's retirement.
func TestSessionOriginResumePreservesPersistedValue(t *testing.T) {
	t.Parallel()
	restored := restoreSessionWithOrigin(t, "test")
	if got := restored.Meta().Origin; got != "test" {
		t.Fatalf("resumed Origin = %q, want \"test\" (persisted Origin must survive resume)", got)
	}
}
