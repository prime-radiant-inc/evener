package agent

// Tests pinning attachment storage policy: generic attachments keep their
// original names, and the uploads directory and its entries follow the
// no-follow, mode and sweep contracts.

import (
	"bytes"
	"context"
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
	"primeradiant.com/evener/agent/schema"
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

// TestProcessInput_SymlinkedAttachmentPath_NotFollowed pins the write half of
// the storage contract: a symlink planted at the sanitized attachment name must
// not be followed or replaced — the canary it points at survives untouched,
// and the bytes land at the SHA fallback, which the note announces.
func TestProcessInput_SymlinkedAttachmentPath_NotFollowed(t *testing.T) {
	t.Parallel()
	sess, uploadsDir, png, img := newImagePersistenceSessionWithUploads(t)

	primary := filepath.Join(uploadsDir, "shot.png")
	canary := filepath.Join(t.TempDir(), "canary.txt")
	if err := os.WriteFile(canary, []byte("canary"), 0o600); err != nil {
		t.Fatalf("write canary: %v", err)
	}
	if err := os.Symlink(canary, primary); err != nil {
		t.Fatalf("plant symlink: %v", err)
	}

	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got, err := os.ReadFile(canary); err != nil || string(got) != "canary" {
		t.Fatalf("canary was followed or disturbed: content=%q err=%v", got, err)
	}
	if info, err := os.Lstat(primary); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the planted symlink at %q was replaced: err=%v", primary, err)
	}
	wantPath := collisionPathFor(t, uploadsDir, "shot.png", png)
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("attachment bytes not materialized at the SHA fallback %s: %v", wantPath, err)
	}
	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if !hasImagePart(turn.Message) {
		t.Error("image must still ride the turn inline")
	}
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok || !strings.Contains(note, wantPath) {
		t.Errorf("the SHA fallback path must be announced: note=%q want path %q", note, wantPath)
	}
}

// TestProcessInput_PlantedAttachmentFile_NotReplaced pins the existing-entry
// half: the sanitized name already holds DIFFERENT bytes (a planted file), so
// the write must refuse to replace it, leave it untouched, and land at the SHA
// fallback.
func TestProcessInput_PlantedAttachmentFile_NotReplaced(t *testing.T) {
	t.Parallel()
	sess, uploadsDir, png, img := newImagePersistenceSessionWithUploads(t)

	primary := filepath.Join(uploadsDir, "shot.png")
	if err := os.WriteFile(primary, []byte("planted"), 0o644); err != nil {
		t.Fatalf("plant file: %v", err)
	}

	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got, err := os.ReadFile(primary); err != nil || string(got) != "planted" {
		t.Fatalf("planted file was replaced: content=%q err=%v", got, err)
	}
	wantPath := collisionPathFor(t, uploadsDir, "shot.png", png)
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("attachment bytes not materialized at the SHA fallback %s: %v", wantPath, err)
	}
	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok || !strings.Contains(note, wantPath) {
		t.Errorf("the SHA fallback path must be announced: note=%q want path %q", note, wantPath)
	}
}

// TestProcessInput_SameBytesSymlink_NotReused pins the dedupe half of the
// refusal: a symlink at the sanitized name whose target holds the SAME bytes
// must not satisfy the dedupe compare — the existing entry is not a regular
// file, so the bytes land at the SHA fallback instead of announcing the
// symlinked path as the attachment's storage.
func TestProcessInput_SameBytesSymlink_NotReused(t *testing.T) {
	t.Parallel()
	sess, uploadsDir, png, img := newImagePersistenceSessionWithUploads(t)

	primary := filepath.Join(uploadsDir, "shot.png")
	target := filepath.Join(t.TempDir(), "twin.png")
	if err := os.WriteFile(target, png, 0o600); err != nil {
		t.Fatalf("write twin: %v", err)
	}
	if err := os.Symlink(target, primary); err != nil {
		t.Fatalf("plant same-bytes symlink: %v", err)
	}

	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	wantPath := collisionPathFor(t, uploadsDir, "shot.png", png)
	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok || !strings.Contains(note, wantPath) {
		t.Errorf("a same-bytes symlink must not satisfy dedupe; want the SHA fallback %q announced: note=%q", wantPath, note)
	}
	if strings.Contains(note, primary) {
		t.Errorf("the symlinked path %q was announced as the attachment's storage", primary)
	}
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("attachment bytes not materialized at the SHA fallback %s: %v", wantPath, err)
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

// TestProcessInput_PlantedUploadsDirSymlink_Refused pins the store's
// directory leaf to the same no-follow guarantee the attachment files have:
// the uploads directory itself must be a real directory, so a symlink planted
// at that path is refused instead of having bytes written through it.
func TestProcessInput_PlantedUploadsDirSymlink_Refused(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	scratch := sessionScratchDir(t, sess)
	wantDir := filepath.Join(scratch, "uploads")
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o777); err != nil {
		t.Fatalf("Chmod outside: %v", err)
	}
	if err := os.Symlink(outside, wantDir); err != nil {
		t.Fatalf("plant uploads-dir symlink: %v", err)
	}
	warnCh := collectWarnings(sess)

	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}
	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatalf("ReadDir outside: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("attachment bytes were written through the planted symlink: %v", entries)
	}
	if info, err := os.Stat(outside); err != nil {
		t.Fatalf("Stat outside: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o777 {
		t.Errorf("the mode tightening reached the symlink target: mode = %o, want it untouched at 777", perm)
	}
	assertDegradedImageTurn(t, sess, warnCh, "uploads")
}

// TestProcessInput_TightensPreexistingUploadsDirMode pins the mode half of the
// storage contract: MkdirAll's 0700 applies only at creation, so an uploads
// directory that already exists with a wider mode (a buggy predecessor, a
// restore) is tightened when the session writes into it — the attachments are
// private to the session's user.
func TestProcessInput_TightensPreexistingUploadsDirMode(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	dir := expectedUploadsDir(t, sess)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatalf("MkdirAll pre-existing uploads dir: %v", err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}
	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if info, err := os.Stat(dir); err != nil {
		t.Fatalf("stat uploads dir: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("pre-existing uploads dir mode = %o, want 700 after a write into it", perm)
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
