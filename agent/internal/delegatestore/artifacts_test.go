package delegatestore

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// artifactsSubdir lets these tests spell the leaf of the session artifacts
// layout from schema.SessionArtifactsDir independently of the helper under
// test.
const artifactsSubdir = "artifacts"

func TestDelegateArtifactsDir_LivesUnderDelegationState(t *testing.T) {
	t.Parallel()
	const stateDir = "state-root"
	got, err := ArtifactsDir(stateDir, "sess_child")
	if err != nil {
		t.Fatalf("ArtifactsDir: %v", err)
	}
	want := filepath.Join(stateDir, schema.SessionsSubdir, "sess_child", artifactsSubdir)
	if got != want {
		t.Fatalf("ArtifactsDir = %q, want %q", got, want)
	}

	if _, err := ArtifactsDir("", "sess_child"); err == nil {
		t.Fatal("empty state dir accepted")
	}
	if _, err := ArtifactsDir(stateDir, "../escape"); err == nil {
		t.Fatal("invalid session id accepted")
	}
}

// TestEnsureDelegateArtifactsDir_RefusesNonDirectoryCollisions pins that a
// planted regular file or symlink at either the session dir or the artifacts
// leaf is refused and left untouched, rather than followed or deleted.
func TestEnsureDelegateArtifactsDir_RefusesNonDirectoryCollisions(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessions := schema.SessionsDir(stateDir)
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}

	// A regular file where the session dir belongs is refused and kept.
	sessionFile := filepath.Join(sessions, "sess_file")
	if err := os.WriteFile(sessionFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write session file: %v", err)
	}
	if _, err := EnsureArtifactsDir(stateDir, "sess_file"); err == nil {
		t.Fatal("regular file at session path accepted")
	}
	if _, err := os.Lstat(sessionFile); err != nil {
		t.Fatalf("session file removed by cleanup: %v", err)
	}

	// A regular file where the artifacts leaf belongs is refused and kept.
	child := "sess_leaf"
	if err := os.MkdirAll(filepath.Join(sessions, child), 0o700); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}
	leafFile := filepath.Join(sessions, child, artifactsSubdir)
	if err := os.WriteFile(leafFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write leaf file: %v", err)
	}
	if _, err := EnsureArtifactsDir(stateDir, child); err == nil {
		t.Fatal("regular file at artifacts leaf accepted")
	}
	if _, err := os.Lstat(leafFile); err != nil {
		t.Fatalf("leaf file removed by cleanup: %v", err)
	}

	// A symlink where the artifacts leaf belongs is refused, and both the link
	// and its target are preserved.
	linkChild := "sess_leaf_link"
	if err := os.MkdirAll(filepath.Join(sessions, linkChild), 0o700); err != nil {
		t.Fatalf("mkdir link child: %v", err)
	}
	leafTarget := t.TempDir()
	leafLink := filepath.Join(sessions, linkChild, artifactsSubdir)
	if err := os.Symlink(leafTarget, leafLink); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := EnsureArtifactsDir(stateDir, linkChild); err == nil {
		t.Fatal("symlinked artifacts leaf accepted")
	}
	if _, err := os.Lstat(leafLink); err != nil {
		t.Fatalf("leaf symlink removed by cleanup: %v", err)
	}
	if _, err := os.Lstat(leafTarget); err != nil {
		t.Fatalf("leaf symlink target removed by cleanup: %v", err)
	}

	// A symlinked session dir is refused and kept (skipped where symlinks need
	// privilege).
	link := filepath.Join(sessions, "sess_link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := EnsureArtifactsDir(stateDir, "sess_link"); err == nil {
		t.Fatal("symlinked session dir accepted")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("symlink removed by cleanup: %v", err)
	}
}

// TestRemoveDelegateArtifacts_SymlinkedSessionDirRemovesLinkNotTarget pins that
// a symlink planted at the session dir is removed as a link, never followed
// into a target directory's artifacts tree.
func TestRemoveDelegateArtifacts_SymlinkedSessionDirRemovesLinkNotTarget(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessions := schema.SessionsDir(stateDir)
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	target := t.TempDir()
	if err := os.MkdirAll(filepath.Join(target, artifactsSubdir), 0o700); err != nil {
		t.Fatalf("mkdir target artifacts: %v", err)
	}
	keep := filepath.Join(target, artifactsSubdir, "keep.md")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatalf("write target artifact: %v", err)
	}
	link := filepath.Join(sessions, "sess_link_rm")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if err := RemoveArtifactsDir(stateDir, "sess_link_rm"); err != nil {
		t.Fatalf("RemoveArtifactsDir: %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("session symlink not removed: err=%v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("target artifacts deleted through the symlink: %v", err)
	}
}

// TestRemoveDelegateArtifacts_SymlinkedSessionsDirRefused pins the outermost
// guard: a symlink planted at the shared sessions dir is refused before any
// traversal, leaving both the link and the target's artifacts untouched.
func TestRemoveDelegateArtifacts_SymlinkedSessionsDirRefused(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	target := t.TempDir()
	child := "sess_nested"
	if err := os.MkdirAll(filepath.Join(target, child, artifactsSubdir), 0o700); err != nil {
		t.Fatalf("mkdir target tree: %v", err)
	}
	keep := filepath.Join(target, child, artifactsSubdir, "keep.md")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatalf("write target artifact: %v", err)
	}
	sessions := schema.SessionsDir(stateDir)
	if err := os.Symlink(target, sessions); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if err := RemoveArtifactsDir(stateDir, child); err == nil {
		t.Fatal("symlinked sessions dir accepted")
	}
	if _, err := os.Lstat(sessions); err != nil {
		t.Fatalf("sessions symlink removed: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("target artifact deleted through the sessions symlink: %v", err)
	}
}

// TestRemoveDelegateArtifacts_EmptyStateDirIsNoOp pins that disposing a child in
// a session with no durable state dir (a supported non-durable mode) reports no
// cleanup failure, since no artifacts directory was ever created.
func TestRemoveDelegateArtifacts_EmptyStateDirIsNoOp(t *testing.T) {
	t.Parallel()
	if err := RemoveArtifactsDir("", "sess_none"); err != nil {
		t.Fatalf("RemoveArtifactsDir with empty state dir = %v, want nil", err)
	}
	if err := RemoveArtifactsDir("   ", "sess_none"); err != nil {
		t.Fatalf("RemoveArtifactsDir with blank state dir = %v, want nil", err)
	}
}

// TestEnsureDelegateArtifactsDir_RefusesSymlinkedSessionsDir pins the create
// path's outermost guard: a symlink planted at the shared sessions dir is
// refused before any traversal, leaving both the link and the target's
// artifacts tree untouched.
func TestEnsureDelegateArtifactsDir_RefusesSymlinkedSessionsDir(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	target := t.TempDir()
	child := "sess_nested_create"
	if err := os.MkdirAll(filepath.Join(target, child, artifactsSubdir), 0o700); err != nil {
		t.Fatalf("mkdir target tree: %v", err)
	}
	keep := filepath.Join(target, child, artifactsSubdir, "keep.md")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatalf("write target artifact: %v", err)
	}
	sessions := schema.SessionsDir(stateDir)
	if err := os.Symlink(target, sessions); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if _, err := EnsureArtifactsDir(stateDir, child); err == nil {
		t.Fatal("symlinked sessions dir accepted")
	}
	if _, err := os.Lstat(sessions); err != nil {
		t.Fatalf("sessions symlink removed: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("target artifact deleted through the sessions symlink: %v", err)
	}
}
