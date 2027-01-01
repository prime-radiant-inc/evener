package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/installid"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Session identity is saved in the session's metadata and state directory and
// must survive restore without being re-derived from ambient launch state.
// These cases pin that persistence contract for the retired origin marker and
// the installation ID.

// legacySessionOriginEnv is the retired launch marker's variable name. It is
// spelled literally because the envvars registry no longer declares it.
const legacySessionOriginEnv = "EVENER_SESSION_ORIGIN"

// restoredOriginMeta is the persisted metadata the origin resume cases restore.
// RestoreSessionFromMetaWithConfig takes the meta value directly, so restore
// needs no state directory; resume must take the saved (or empty) origin from
// the stored record.
func restoredOriginMeta(origin string) schema.SessionMeta {
	return schema.SessionMeta{
		ID:        "restored-origin-session",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Origin:    origin,
		Config:    (SessionConfig{}).toSnapshot(),
	}
}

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

// TestSessionOriginResumeNotClobberedByEnv pins the resume-preservation
// invariant: restoring a session whose persisted meta.Origin is empty must NOT
// pick up whatever EVENER_SESSION_ORIGIN happens to be set in the ambient
// environment at restore time. Resume takes the origin from the saved meta
// alone.
func TestSessionOriginResumeNotClobberedByEnv(t *testing.T) {
	t.Setenv(legacySessionOriginEnv, "test")
	restored := restoreSession(t, "", restoredOriginMeta(""))
	if got := restored.Meta().Origin; got != "" {
		t.Fatalf("resumed Origin = %q, want \"\" (persisted empty Origin must not be clobbered by ambient EVENER_SESSION_ORIGIN)", got)
	}
}

// TestSessionOriginResumePreservesPersistedValue is the symmetric positive
// case: a saved meta.Origin of "test" survives resume unchanged, so old records
// remain readable after the launch marker's retirement.
func TestSessionOriginResumePreservesPersistedValue(t *testing.T) {
	t.Parallel()
	restored := restoreSession(t, "", restoredOriginMeta("test"))
	if got := restored.Meta().Origin; got != "test" {
		t.Fatalf("resumed Origin = %q, want \"test\" (persisted Origin must survive resume)", got)
	}
}

// TestSession_InstallationIDSurvivesRestore pins the end-to-end durability
// contract behind Session.installID: one state directory yields one
// installation ID across construction and restore, and that ID reaches provider
// metadata on both paths. The installid package tests prove the file is reused
// at the seam, and TestSession_PopulatesModelRequestMetadata proves a fresh
// session writes the file; neither constructs a second Session against the same
// directory, so a wiring regression that minted a fresh ID during restore (or
// stopped threading the persisted ID into request metadata) would leave every
// existing test green.
//
// ForceRealIO opts both constructions back into the on-disk persistence path
// (session_config.go); the test-speed default resolves the ID against an
// in-memory filesystem and would mint a new one on every construction, so it
// cannot observe the invariant.
func TestSession_InstallationIDSurvivesRestore(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	dir := t.TempDir()

	createClient := llm.NewClient()
	createAdapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	createClient.Register(createAdapter)

	created, err := NewSession(createClient, withTestSessionNamer(createClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:    stateDir,
		ForceRealIO: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	meta := created.Meta()
	if _, err := created.ProcessInput(context.Background(), "run", nil); err != nil {
		t.Fatalf("created ProcessInput: %v", err)
	}
	createdReqs := createAdapter.Requests()
	created.Close()
	if len(createdReqs) == 0 {
		t.Fatal("created session sent no request")
	}
	createdID := createdReqs[0].ClientMetadata[installid.CodexInstallationIDMetadataKey]
	if createdID == "" {
		t.Fatalf("created request metadata missing %s: %#v", installid.CodexInstallationIDMetadataKey, createdReqs[0].ClientMetadata)
	}

	// The metadata value must be the ID actually persisted under the state
	// directory, not merely some non-empty string.
	stored, err := os.ReadFile(filepath.Join(stateDir, "installation_id"))
	if err != nil {
		t.Fatalf("read persisted installation_id: %v", err)
	}
	if storedID := strings.TrimSpace(string(stored)); storedID != createdID {
		t.Fatalf("persisted installation ID = %q, created request metadata = %q", storedID, createdID)
	}

	restoreClient := llm.NewClient()
	restoreAdapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	restoreClient.Register(restoreAdapter)

	restored := restoreSession(t, stateDir, meta,
		withRestoreClient(restoreClient),
		withRestoreProfile(withTestSessionNamer(restoreClient, NewOpenAIProfile("gpt-5.2"))),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(dir)),
		withRestoreConfig(RestoreSessionConfig{ForceRealIO: true}),
	)
	if _, err := restored.ProcessInput(context.Background(), "run again", nil); err != nil {
		t.Fatalf("restored ProcessInput: %v", err)
	}
	restoredReqs := restoreAdapter.Requests()
	// Close before the assertions; restoreSession already registered teardown
	// with t.Cleanup, and Close is idempotent.
	restored.Close()
	if len(restoredReqs) == 0 {
		t.Fatal("restored session sent no request")
	}
	restoredID := restoredReqs[0].ClientMetadata[installid.CodexInstallationIDMetadataKey]
	if restoredID != createdID {
		t.Fatalf("installation ID after restore = %q, want the constructed ID %q", restoredID, createdID)
	}
}
