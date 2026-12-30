package branch_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
)

// An interrupted fork resumes the same body through relative and absolute
// state roots. An unrecognized file is not evidence of an interrupted fork.
//
// Not parallel: changes the process working directory.
func TestForkSession_RelativeStateDirRetriesOverUnfinishedChild(t *testing.T) {
	for _, root := range []string{"relative", "absolute"} {
		t.Run(root, func(t *testing.T) {
			absState, parentID := transcripttest.BuildParentSession(t)
			stateDir := absState
			if root == "relative" {
				t.Chdir(filepath.Dir(absState))
				stateDir = filepath.Base(absState)
			}
			const unknown = "01CHILD00000000000000001"
			path := schema.SessionTranscriptPath(absState, unknown)
			if err := os.WriteFile(path, []byte("unfinished"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := agent.ForkSession(stateDir, parentID, 1, "edited", "", agent.WithForkChildID(unknown)); err == nil {
				t.Fatal("claimed an unrecognized transcript")
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "unfinished" {
				t.Fatalf("unrecognized transcript changed: %q, %v", data, err)
			}
			// Stop at a real child header, before the edit or metadata publication.
			requested, _, err := agent.ForkSessionAtUserTurn(absState, parentID, 1, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(schema.SessionMetaPath(absState, requested)); err != nil {
				t.Fatal(err)
			}
			path = schema.SessionTranscriptPath(absState, requested)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			childID, err := agent.ForkSession(stateDir, parentID, 1, "edited", "", agent.WithForkChildID(requested))
			if err != nil {
				t.Fatalf("ForkSession: %v", err)
			}
			if childID != requested {
				t.Fatalf("child id = %q, want the requested %q", childID, requested)
			}
			if _, err := schema.LoadSessionMeta(absState, childID); err != nil {
				t.Fatalf("the retried child was not published: %v", err)
			}
			if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) || after.Size() <= before.Size() {
				t.Fatalf("retry did not extend the original transcript: %v", err)
			}
		})
	}
}

// The hub maps the wrapped sentinel for a bad entry position to InvalidParams.
func TestForkSession_RejectsOutOfRangeDivergence(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	for _, position := range []int{0, 10} {
		_, err := agent.ForkSession(stateDir, parentID, position, "irrelevant", "")
		if !errors.Is(err, agent.ErrDivergencePositionOutOfRange) {
			t.Errorf("ForkSession at %d: got %v, want ErrDivergencePositionOutOfRange", position, err)
		}
	}
}

func TestForkSessionAtUserTurn_RejectsOutOfRange(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	for _, position := range []int{0, 10} {
		_, _, err := agent.ForkSessionAtUserTurn(stateDir, parentID, position, "")
		if !errors.Is(err, agent.ErrDivergencePositionOutOfRange) {
			t.Errorf("ForkSessionAtUserTurn at %d: got %v, want ErrDivergencePositionOutOfRange", position, err)
		}
	}
}

func TestForkSession_RejectsMissingParent(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	_, err := agent.ForkSession(stateDir, "NONEXISTENT_SESSION", 1, "hello", "")
	if err == nil {
		t.Error("ForkSession with missing parent should return an error")
	}
}

// The transcript read precedes the metadata lookup. It must refuse an unsafe
// parent ID before trying to read outside the sessions directory.
func TestForkSession_RejectsUnsafeParentIDBeforeReadingTranscript(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	// A file a traversal parentID could reach if the join were not validated
	// first: <stateDir>/sessions/../escaped.transcript.jsonl == <stateDir>/escaped.transcript.jsonl.
	victim := filepath.Join(stateDir, "escaped.transcript.jsonl")
	if err := os.WriteFile(victim, []byte("not a session's transcript"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := agent.ForkSession(stateDir, "../escaped", 1, "hello", "")
	if !errors.Is(err, schema.ErrInvalidSessionID) {
		t.Fatalf("ForkSession with traversal parentID error = %v, want schema.ErrInvalidSessionID", err)
	}
}

// TestForkSession_RejectsReservedDeviceNameParentID pins the same guard
// against a Windows reserved device name, which schema.ValidateSessionID
// refuses regardless of platform (agent/schema/snapshot.go).
func TestForkSession_RejectsReservedDeviceNameParentID(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	_, err := agent.ForkSession(stateDir, "CON", 1, "hello", "")
	if !errors.Is(err, schema.ErrInvalidSessionID) {
		t.Fatalf("ForkSession with reserved device name parentID error = %v, want schema.ErrInvalidSessionID", err)
	}
}

// TestForkSessionAtUserTurn_RejectsNonUserDivergence verifies the divergence
// turn must point at a USER_INPUT entry, matching ForkSession semantics.
func TestForkSessionAtUserTurn_RejectsNonUserDivergence(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)

	_, _, err := agent.ForkSessionAtUserTurn(stateDir, parentID, 2, "")
	if err == nil {
		t.Fatal("ForkSessionAtUserTurn(divergenceTurn=2, an ASSISTANT entry) should return an error")
	}
	// The hub maps this refusal to appwire.InvalidParams rather than an
	// internal error, so a client can tell "you named a bad item" apart from
	// a hub failure. errors.Is is what the hub's mapping checks.
	if !errors.Is(err, agent.ErrDivergencePositionNotUserInput) {
		t.Errorf("error should wrap ErrDivergencePositionNotUserInput, got %v", err)
	}
}

func TestS2Cov_ForkSession_DivergenceNotUserInput(t *testing.T) {
	t.Parallel()
	stateDir, id := transcripttest.BuildParentSession(t)
	// Turn 2 is the ASSISTANT entry — not a valid divergence point.
	_, err := agent.ForkSession(stateDir, id, 2, "x", "")
	if !errors.Is(err, agent.ErrDivergencePositionNotUserInput) {
		t.Fatalf("err = %v, want it to wrap ErrDivergencePositionNotUserInput", err)
	}
}

func TestForkSessionAtUserTurn_RejectsMissingParent(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	if _, _, err := agent.ForkSessionAtUserTurn(stateDir, "NONEXISTENT_SESSION", 1, ""); err == nil {
		t.Error("ForkSessionAtUserTurn with missing parent should return an error")
	}
}

// TestRemoveSessionArtifactsRemovesLock pins the residue fix: a rolled-back
// child that never launched must not leave the .meta.json.lock that
// SaveSessionMeta created behind in the sessions directory.
func TestRemoveSessionArtifactsRemovesLock(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: id}); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(stateDir, "sessions", id+".meta.json.lock")
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("SaveSessionMeta did not create the lock file: %v", err)
	}
	if err := agent.RemoveSessionArtifacts(stateDir, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("rollback left a meta lock file behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "sessions", id+".meta.json")); !os.IsNotExist(err) {
		t.Fatalf("rollback left the metadata behind: %v", err)
	}
}

// TestRemoveSessionArtifactsRemovesEveryListedSuffix pins that the removal
// iterates the schema layout's artifact list, so a file kind added there is
// removed with the session.
func TestRemoveSessionArtifactsRemovesEveryListedSuffix(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	id, before := transcripttest.NewIDWithForkLocks(t, stateDir)
	for _, suffix := range schema.SessionArtifactSuffixes {
		if err := os.WriteFile(filepath.Join(schema.SessionsDir(stateDir), id+suffix), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := agent.RemoveSessionArtifacts(stateDir, id); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(schema.SessionsDir(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != before.Name() {
		t.Fatalf("expected only the persistent name lock, got %v", entries)
	}
	after, err := entries[0].Info()
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("rollback replaced the name lock: %v", err)
	}
}

// TestAsideSession_RejectsMissingParent verifies a missing parent transcript
// returns an error instead of creating an orphaned child.
func TestAsideSession_RejectsMissingParent(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	childID, err := agent.AsideSession(stateDir, "NONEXISTENT_SESSION")
	if err == nil {
		t.Error("AsideSession with missing parent should return an error")
	}
	if childID != "" {
		t.Errorf("AsideSession child id = %q, want empty on error", childID)
	}
	if entries, _ := os.ReadDir(schema.SessionsDir(stateDir)); len(entries) != 0 {
		t.Errorf("aside created artifacts for a missing parent: %v", entries)
	}
}
