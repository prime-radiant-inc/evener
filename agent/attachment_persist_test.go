package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attachments"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// sha256Hex is the exact digest the attachment pipeline records.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// TestStageClientMutationFiles_GenericAttachmentKeepsOriginalExtension pins
// the scope of the encoded-type rename: a generic file attachment's bytes are
// sent as-is (never re-encoded), so its original name, extension included, is
// the file's identity and is preserved verbatim even when the extension's
// usual media type differs from the declared one.
func TestStageClientMutationFiles_GenericAttachmentKeepsOriginalExtension(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir())
	data := agenttest.JPEG(t)

	staged, err := sess.stageClientMutationFiles([]appwire.InputItem{{
		Type: "file", Name: "photo.png", MediaType: "image/jpeg", Data: data,
	}})
	if err != nil {
		t.Fatalf("stageClientMutationFiles: %v", err)
	}
	files, err := staged.Publish()
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("promoted %d files, want 1", len(files))
	}
	if want := "photo.png"; filepath.Base(files[0].Path) != want {
		t.Errorf("generic attachment stored as %q, want the original name %q", filepath.Base(files[0].Path), want)
	}
	if got, err := os.ReadFile(files[0].Path); err != nil || !bytes.Equal(got, data) {
		t.Errorf("generic attachment bytes differ: err=%v len=%d", err, len(got))
	}
}

// TestRestoreAndSweepDoNotFollowSymlinkedUploadsDir pins that neither session
// restore nor first-use/direct staging sweeps follow a symlink planted at
// $EVENER_SCRATCH_DIR/uploads to delete files in another directory.
func TestRestoreAndSweepDoNotFollowSymlinkedUploadsDir(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	outsideVictim := filepath.Join(outside, ".staging-victim")
	if err := os.WriteFile(outsideVictim, []byte("precious"), 0o600); err != nil {
		t.Fatalf("write outside victim: %v", err)
	}

	sess := newImagePersistenceSession(t, t.TempDir())
	scratch := sessionScratchDir(t, sess)
	uploads := filepath.Join(scratch, "uploads")
	if err := os.Symlink(outside, uploads); err != nil {
		t.Fatalf("symlink uploads -> outside: %v", err)
	}

	sess.restoreDurableClientMutationQueues()
	if _, err := os.Lstat(outsideVictim); err != nil {
		t.Fatalf("restoreDurableClientMutationQueues followed symlinked uploads and removed %q: %v", outsideVictim, err)
	}

	if _, _, err := sess.ensureUploadsDir(); err == nil {
		t.Fatal("ensureUploadsDir accepted a symlinked uploads directory, want error")
	}
	if _, err := os.Lstat(outsideVictim); err != nil {
		t.Fatalf("ensureUploadsDir followed symlinked uploads and removed %q: %v", outsideVictim, err)
	}
	if root, err := attachments.Open(scratch); err == nil {
		_ = root.Close()
		t.Fatal("attachments.Open accepted a symlinked uploads directory, want error")
	}

	// Also verify a symlink pointing to a sibling directory inside scratch is refused.
	sibling := filepath.Join(scratch, "sibling")
	if err := os.Mkdir(sibling, 0o700); err != nil {
		t.Fatalf("mkdir sibling: %v", err)
	}
	siblingVictim := filepath.Join(sibling, ".staging-sibling")
	if err := os.WriteFile(siblingVictim, []byte("sibling"), 0o600); err != nil {
		t.Fatalf("write sibling victim: %v", err)
	}
	if err := os.Remove(uploads); err != nil {
		t.Fatalf("remove outside symlink: %v", err)
	}
	if err := os.Symlink(sibling, uploads); err != nil {
		t.Fatalf("symlink uploads -> sibling: %v", err)
	}
	if _, _, err := sess.ensureUploadsDir(); err == nil {
		t.Fatal("ensureUploadsDir accepted an in-scratch symlinked uploads directory, want error")
	}
	if _, err := os.Lstat(siblingVictim); err != nil {
		t.Fatalf("ensureUploadsDir followed in-scratch symlink and removed %q: %v", siblingVictim, err)
	}
}

// TestEnsureUploadsDirSweepDoesNotDeleteActiveStaging pins the ordering on a
// fresh session: the one-time leftover sweep must finish before any other
// caller receives the uploads directory, so a file another caller staged in
// that window is never mistaken for a leftover and removed.
func TestEnsureUploadsDirSweepDoesNotDeleteActiveStaging(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir())
	// Session construction overlays the environment variables, which mints the
	// env's scratch eagerly. The bug lives on the create path, so start from an
	// environment whose scratch has not been minted yet.
	sess.env = execenv.NewLocalExecutionEnvironment(t.TempDir())

	sweepStarted := make(chan struct{})
	allowSweep := make(chan struct{})
	sess.uploadsSweepHook = func() {
		close(sweepStarted)
		<-allowSweep
	}

	initDone := make(chan error, 1)
	go func() {
		_, _, err := sess.ensureUploadsDir()
		initDone <- err
	}()
	testwait.Receive(t, "the first ensureUploadsDir to reach the one-time sweep", sweepStarted)

	stagedDir := make(chan string, 1)
	stageErr := make(chan error, 1)
	go func() {
		uploads, _, err := sess.ensureUploadsDir()
		if err != nil {
			stageErr <- err
			return
		}
		_, err = attachments.Stage(uploads, []byte("active"), "active.csv", "text/csv", 1)
		if err != nil {
			stageErr <- err
			return
		}
		stagedDir <- uploads
	}()

	var uploads string
	progressed := false
	select {
	case uploads = <-stagedDir:
		progressed = true
	case err := <-stageErr:
		close(allowSweep)
		<-initDone
		t.Fatalf("racing caller: %v", err)
	case <-time.After(250 * time.Millisecond):
		// Expected: the racing caller is blocked until the sweep completes.
	}
	close(allowSweep)
	if err := <-initDone; err != nil {
		t.Fatalf("first ensureUploadsDir: %v", err)
	}
	if !progressed {
		select {
		case uploads = <-stagedDir:
		case err := <-stageErr:
			t.Fatalf("racing caller: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("the racing ensureUploadsDir never returned after the sweep")
		}
	}
	entries, err := os.ReadDir(uploads)
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".staging-") {
		t.Fatalf("want one active staging file after the sweep: %v, %v", entries, err)
	}
	if got, err := os.ReadFile(filepath.Join(uploads, entries[0].Name())); err != nil || string(got) != "active" {
		t.Fatalf("active staging bytes after the sweep: %q, %v", got, err)
	}
}

// TestFileToolsCanReadScratchUploads pins the sandbox half: a path under the
// session's uploads directory is readable by the file tools in restricted and
// read-only modes, because fileToolsCanRead folds the scratch grant exactly as
// the live file-tool layer does. Under restricted the bare policy cannot read
// it, so the fold is what makes the announcement true.
func TestFileToolsCanReadScratchUploads(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeRestricted, sandbox.ModeReadOnly} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			sess := newSandboxedImagePersistenceSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: mode})
			uploads, _, err := sess.ensureUploadsDir()
			if err != nil {
				t.Fatalf("ensureUploadsDir: %v", err)
			}
			path := filepath.Join(uploads, "report.csv")

			env, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
			if !ok {
				t.Fatalf("session environment is %T, want a local execution environment", sess.currentEnv())
			}
			if mode == sandbox.ModeRestricted && env.Sandbox.FileToolCanRead(path) {
				t.Fatal("test premise: the restricted policy without the scratch grant already reads uploads")
			}
			if !sess.fileToolsCanRead(path) {
				t.Errorf("%s: file tools cannot read the materialized upload %q", mode, path)
			}
			if outside := filepath.Join(t.TempDir(), "report.csv"); mode == sandbox.ModeRestricted && sess.fileToolsCanRead(outside) {
				t.Errorf("restricted file tools claim to read %q outside the worktree", outside)
			}
		})
	}
}
