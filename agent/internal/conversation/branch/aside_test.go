package branch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/gittest"
)

func parentWithCorruptMeta(t *testing.T) (string, string) {
	t.Helper()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	if err := os.WriteFile(schema.SessionMetaPath(stateDir, parentID), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	return stateDir, parentID
}

func TestAsideSession_LoadMetaError(t *testing.T) {
	t.Parallel()
	stateDir, parentID := parentWithCorruptMeta(t)

	_, err := Aside(afero.NewOsFs(), stateDir, parentID, nil, Options{})
	if err == nil {
		t.Fatal("expected error for corrupt parent meta")
	}
}

// TestForkSessionAtUserTurn_LoadMetaError covers the error path in
// ForkAtUserTurn when LoadSessionMetaWithFS fails.
func TestForkSessionAtUserTurn_LoadMetaError(t *testing.T) {
	t.Parallel()
	stateDir, parentID := parentWithCorruptMeta(t)

	_, _, err := ForkAtUserTurn(afero.NewOsFs(), stateDir, parentID, 1, "", Options{})
	if err == nil {
		t.Fatal("expected error for corrupt parent meta")
	}
}

// TestForkSessionAtUserTurn_NotUserInput covers the error path where the
// divergence turn is not a USER_INPUT turn.
func TestForkSessionAtUserTurn_NotUserInput(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)

	// divergenceTurn=2 is an ASSISTANT turn, not USER_INPUT.
	_, _, err := ForkAtUserTurn(afero.NewOsFs(), stateDir, parentID, 2, "", Options{})
	if err == nil {
		t.Fatal("expected error for non-USER_INPUT divergence turn")
	}
}

// TestForkSessionAtUserTurn_DivergenceExceedsParent covers the error path
// where divergenceTurn exceeds the parent's turn count.
func TestForkSessionAtUserTurn_DivergenceExceedsParent(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)

	// Parent has 4 turns; 5 exceeds.
	_, _, err := ForkAtUserTurn(afero.NewOsFs(), stateDir, parentID, 5, "", Options{})
	if err == nil {
		t.Fatal("expected error for divergenceTurn exceeding parent turns")
	}
}

// TestForkSessionAtUserTurn_DivergenceZero covers the < 1 guard.
func TestForkSessionAtUserTurn_DivergenceZero(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)

	_, _, err := ForkAtUserTurn(afero.NewOsFs(), stateDir, parentID, 0, "", Options{})
	if err == nil {
		t.Fatal("expected error for divergenceTurn < 1")
	}
}

// RemoveArtifacts refuses an empty state directory without touching the
// session, and through a relative state directory it resolves the physical
// root before removing the child files and releasing the display pins the
// child published under that root.
//
// Not parallel: changes the process working directory.
func TestRemoveArtifacts_RelativeStateDirAndEmptyGuard(t *testing.T) {
	stateDir := t.TempDir()
	childID := "01CHILD00000000000000001"
	src := filepath.Join(t.TempDir(), "index.html")
	if err := os.WriteFile(src, []byte("<p>child</p>"), 0o600); err != nil {
		t.Fatal(err)
	}
	display, err := htmlapps.Publish(context.Background(), stateDir, childID, "call", "index.html", func(string) (*os.File, error) { return os.Open(src) })
	if err != nil {
		t.Fatal(err)
	}
	transcript := schema.SessionTranscriptPath(stateDir, childID)
	if err := os.MkdirAll(filepath.Dir(transcript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Chdir(filepath.Dir(stateDir))

	if err := RemoveArtifacts("", childID); err == nil {
		t.Fatal("an empty state directory must be refused")
	}
	if _, err := os.Stat(transcript); err != nil {
		t.Fatalf("the refused removal touched the child transcript: %v", err)
	}

	if err := RemoveArtifacts(filepath.Base(stateDir), childID); err != nil {
		t.Fatalf("RemoveArtifacts through a relative state dir: %v", err)
	}
	if _, err := os.Stat(transcript); !os.IsNotExist(err) {
		t.Fatalf("child transcript still present after removal: %v", err)
	}
	repo := filepath.Join(stateDir, "html-apps.git")
	if refs := gittest.Run(t, repo, "for-each-ref", "refs/evener/displays/"+childID+"/"); refs != "" {
		t.Fatalf("display pins survived the removal: %s", refs)
	}
	if _, _, err := htmlapps.Read(context.Background(), stateDir, childID, display.DisplayID); err == nil {
		t.Fatal("the released display is still readable")
	}
}
