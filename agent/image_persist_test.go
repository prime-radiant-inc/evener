package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attachments"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// Tests pinning image persistence: when the session accepts user input
// carrying image attachments, each image's bytes are materialized under the
// session scratch's uploads directory at the sanitized original name, and the
// user message gains a <system-notification> part naming that path so the
// model can re-read the file later (read_file routes image bytes back into
// context). Sessions without a state directory, or whose uploads directory
// cannot be written, keep today's behavior: the image rides the message inline
// and no path is announced. A tool result's image bytes are announced once
// the round's tool-result turn is in the transcript, and only when a
// transcript writer exists.
//
// Assertions are structural: the exact on-disk path (a machine contract:
// stable across retries, deduplicating identical bytes), the file's bytes,
// file modes, the presence of the system-notification tag around the path, and
// the persisted tool-result announcement with its call IDs. The
// natural-language sentence inside the tag is prompt prose and is never
// pinned.

// newImagePersistenceSession stands up a session whose model replies are
// scripted by the given steps, with StateDir set to stateDir ("" disables
// state persistence, mirroring the library/test shape).
func newImagePersistenceSession(t *testing.T, stateDir string, steps ...func(req llm.Request) llm.Response) *Session {
	t.Helper()
	return newImagePersistenceSessionWithEnv(t, stateDir, execenv.NewLocalExecutionEnvironment(t.TempDir()), steps...)
}

// newImagePersistenceSessionWithEnv is newImagePersistenceSession with the
// session's execution environment supplied by the caller, for tests that pin
// behavior under a sandboxed env.
func newImagePersistenceSessionWithEnv(t *testing.T, stateDir string, env execenv.ExecutionEnvironment, steps ...func(req llm.Request) llm.Response) *Session {
	t.Helper()
	sess, _ := newImagePersistenceSessionWithEnvAndAdapter(t, stateDir, env, steps...)
	return sess
}

func newImagePersistenceSessionWithEnvAndAdapter(t *testing.T, stateDir string, env execenv.ExecutionEnvironment, steps ...func(req llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("openai", steps...)
	c := llm.NewClient()
	c.Register(adapter)
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	// With a state directory the background session namer shares the
	// session's LLM client and would race the scripted turn replies for
	// steps. Give it its own client that always declines to name — the
	// established fixture pattern (session_fold_publication_test.go).
	namerClient := llm.NewClient()
	namerClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"name":""}`)}
	}})
	updateSessionTestConfig(sess, func(cfg *testConfig) { cfg.namerClient = namerClient })
	return sess, adapter
}

// newSandboxedImagePersistenceSession builds the session with a sandboxed
// environment: the policy resolves against a fresh worktree exactly the way
// the daemon resolves a session policy at startup, so the file-tool scope the
// tests pin is the real resolved policy, not a hand-built approximation.
func newSandboxedImagePersistenceSession(t *testing.T, stateDir string, policy sandbox.SandboxPolicy, steps ...func(req llm.Request) llm.Response) *Session {
	t.Helper()
	sess, _ := newSandboxedImagePersistenceSessionWithAdapter(t, stateDir, policy, steps...)
	return sess
}

func newSandboxedImagePersistenceSessionWithAdapter(t *testing.T, stateDir string, policy sandbox.SandboxPolicy, steps ...func(req llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	worktree := t.TempDir()
	net := true
	policy.Network = &net
	rp, err := sandbox.Resolve(policy, sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}, worktree)
	if err != nil {
		t.Fatalf("sandbox.Resolve: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(worktree)
	env.Sandbox = &rp
	return newImagePersistenceSessionWithEnvAndAdapter(t, stateDir, env, steps...)
}

// sessionScratchDir returns the session's scratch directory, provisioning it
// when the turn has not materialized anything yet.
func sessionScratchDir(t *testing.T, sess *Session) string {
	t.Helper()
	env, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session environment is %T, want a local execution environment", sess.currentEnv())
	}
	dir, _, err := env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("EnsureSessionScratch: %v", err)
	}
	if dir == "" {
		t.Fatal("EnsureSessionScratch returned no directory")
	}
	return dir
}

// expectedUploadsDir returns <scratchDir>/uploads, creating the scratch when
// needed so a test can plant an entry before the turn runs.
func expectedUploadsDir(t *testing.T, sess *Session) string {
	t.Helper()
	return filepath.Join(sessionScratchDir(t, sess), "uploads")
}

// These fixtures have safe names and extensions that match their encoded type.
func expectedAttachmentPath(t *testing.T, sess *Session, img ImageAttachment) string {
	t.Helper()
	return filepath.Join(expectedUploadsDir(t, sess), img.Name)
}

// collisionPathFor derives the SHA fallback path a promotion takes when the
// sanitized name already holds a different file. It is computed independently
// of the production helper so the path convention itself is what the test
// pins.
func collisionPathFor(t *testing.T, uploadsDir, sanitizedName string, data []byte) string {
	t.Helper()
	ext := filepath.Ext(sanitizedName)
	stem := strings.TrimSuffix(sanitizedName, ext)
	return filepath.Join(uploadsDir, stem+"-"+sha256Hex(data)[:8]+ext)
}

// newImagePersistenceSessionWithUploads stands up a state-backed session
// whose uploads directory already exists, returning the session, the uploads
// directory, a PNG fixture and the image attachment most planted-entry cases
// paste.
func newImagePersistenceSessionWithUploads(t *testing.T) (*Session, string, []byte, ImageAttachment) {
	t.Helper()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	uploadsDir := expectedUploadsDir(t, sess)
	if err := os.MkdirAll(uploadsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll uploads: %v", err)
	}
	png := agenttest.PNG(t)
	return sess, uploadsDir, png, ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}
}

// processImageInput feeds one image attachment into sess as a user turn.
func processImageInput(t *testing.T, sess *Session, prompt string, img ImageAttachment) {
	t.Helper()
	if _, err := sess.ProcessInput(context.Background(), prompt, []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
}

// processPNGInput builds a PNG attachment named name, feeds it into sess as a
// user turn with prompt, and returns the fixture bytes and attachment used.
func processPNGInput(t *testing.T, sess *Session, prompt, name string) ([]byte, ImageAttachment) {
	t.Helper()
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: name}
	processImageInput(t, sess, prompt, img)
	return png, img
}

// findSystemNotificationPart returns the first text part wrapped in the
// <system-notification> machinery tag, if any.
func findSystemNotificationPart(msg llm.Message) (string, bool) {
	for _, p := range msg.Content {
		if p.Kind == llm.ContentText && strings.HasPrefix(p.Text, "<system-notification>") {
			return p.Text, true
		}
	}
	return "", false
}

// historyTurnsWhere returns every history turn matching pred, copied by
// value under the session lock so callers never hold references into
// history past the unlock.
func historyTurnsWhere(t *testing.T, sess *Session, pred func(schema.Turn) bool) []schema.Turn {
	t.Helper()
	sess.mu.Lock()
	var out []schema.Turn
	for _, turn := range sess.history {
		if pred(turn) {
			out = append(out, turn)
		}
	}
	sess.mu.Unlock()
	// A turn past the preserve tail carries a stub between turns, so the match's
	// payload is read back the way every production reader reads it.
	return sess.hydration.HydrateTurnsBestEffort(sess.TranscriptPath(), sess.stateDir, out)
}

// lastTurnOfKind returns the most recent history turn of the given kind.
func lastTurnOfKind(t *testing.T, sess *Session, kind schema.TurnKind) schema.Turn {
	t.Helper()
	turns := historyTurnsWhere(t, sess, func(turn schema.Turn) bool { return turn.Kind == kind })
	if len(turns) == 0 {
		t.Fatalf("no %s turn in history", kind)
	}
	return turns[len(turns)-1]
}

// hasImagePart reports whether the message carries any ContentImage part.
func hasImagePart(msg llm.Message) bool {
	return slices.ContainsFunc(msg.Content, func(p llm.ContentPart) bool { return p.Kind == llm.ContentImage })
}

func replyStep(message string) func(req llm.Request) llm.Response {
	return func(req llm.Request) llm.Response { return agenttest.FinalResponse(message) }
}

// collectWarnings drains the session's event stream in the background,
// forwarding warning events to the returned channel.
func collectWarnings(sess *Session) <-chan events.SessionEvent {
	warnCh := make(chan events.SessionEvent, 16)
	go func() {
		for event := range sess.Events() {
			if event.Kind == events.EventWarning {
				warnCh <- event
			}
		}
	}()
	return warnCh
}

// awaitWarningNaming blocks until a warning naming want arrives on ch,
// tolerating unrelated warnings emitted while the turn runs. The channel
// receives are the await; the bound is a tripwire for a genuine hang,
// never the mechanism.
func awaitWarningNaming(t *testing.T, ch <-chan events.SessionEvent, want string) {
	t.Helper()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case event := <-ch:
			data, ok := event.Data.(events.WarningData)
			if !ok || !strings.Contains(data.Message, want) {
				continue // unrelated warning; keep waiting for the match
			}
			return
		case <-deadline.C:
			t.Fatalf("no warning naming %q was emitted", want)
		}
	}
}

// assertDegradedImageTurn pins the degradation contract shared by failed
// uploads writes: the image still rides the turn inline, no stored path is
// announced, and a warning names wantWarning.
func assertDegradedImageTurn(t *testing.T, sess *Session, warnCh <-chan events.SessionEvent, wantWarning string) {
	t.Helper()
	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if !hasImagePart(turn.Message) {
		t.Fatalf("user turn lost its ContentImage part: %+v", turn.Message.Content)
	}
	if _, ok := findSystemNotificationPart(turn.Message); ok {
		t.Errorf("turn announced a stored path despite the failed write: %+v", turn.Message.Content)
	}
	awaitWarningNaming(t, warnCh, wantWarning)
}

// TestProcessInput_PersistsImageAttachmentToDisk pins the core contract:
// an accepted image-bearing user turn writes the exact bytes to the sanitized
// path under the session scratch's uploads directory, the user message carries
// a system-notification part containing that path, and re-pasting the same
// bytes reuses the same path instead of accumulating duplicates.
func TestProcessInput_PersistsImageAttachmentToDisk(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newImagePersistenceSession(t, stateDir, replyStep("first reply"), replyStep("second reply"))
	png, img := processPNGInput(t, sess, "look at this", "shot.png")

	wantPath := expectedAttachmentPath(t, sess, img)
	if !strings.HasPrefix(wantPath, filepath.Join(sessionScratchDir(t, sess), "uploads")+string(filepath.Separator)) {
		t.Fatalf("attachment path %q is not under the session scratch uploads directory", wantPath)
	}
	got, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("attachment not persisted at %s: %v", wantPath, err)
	}
	if !bytes.Equal(got, png) {
		t.Fatalf("attachment bytes differ: got %d bytes, want the original %d", len(got), len(png))
	}
	if info, err := os.Stat(wantPath); err != nil {
		t.Fatalf("stat attachment: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("attachment mode = %o, want 600", perm)
	}
	if info, err := os.Stat(filepath.Dir(wantPath)); err != nil {
		t.Fatalf("stat uploads dir: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("uploads dir mode = %o, want 700", perm)
	}

	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if !hasImagePart(turn.Message) {
		t.Fatalf("user turn lost its ContentImage part: %+v", turn.Message.Content)
	}
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok {
		t.Fatalf("user turn has no system-notification part: %+v", turn.Message.Content)
	}
	if !strings.Contains(note, wantPath) {
		t.Errorf("system-notification part does not name the stored path %q: %q", wantPath, note)
	}

	// The same bytes pasted again reuse the same path (dedupe).
	processImageInput(t, sess, "same shot again", img)
	entries, err := os.ReadDir(filepath.Dir(wantPath))
	if err != nil {
		t.Fatalf("ReadDir uploads: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("uploads dir holds %d files after re-pasting identical bytes, want 1: %+v", len(entries), entries)
	}
	second := lastTurnOfKind(t, sess, schema.TurnUserInput)
	note2, ok := findSystemNotificationPart(second.Message)
	if !ok || !strings.Contains(note2, wantPath) {
		t.Errorf("second turn's system-notification part missing or wrong path: %q", note2)
	}
}

// TestProcessInput_StoredNameFollowsEncodedMediaType pins the rename half of
// the storage contract: the browser composer downsizes an oversized image and
// re-encodes it before it reaches the session, so the attachment's bytes and
// media type are authoritative while the name still carries the type it was
// read from ("shot.png" for bytes now encoded as image/jpeg). The stored
// extension must follow the encoded type, because the document route derives a
// download's filename and Content-Type from that extension; a name that
// already agrees is kept verbatim.
func TestProcessInput_StoredNameFollowsEncodedMediaType(t *testing.T) {
	t.Parallel()
	cases := []struct {
		label     string
		mediaType string
		fileName  string
		wantFile  string
		wantMedia string
		staleFile string
		wantNote  bool
	}{
		{
			label:     "re-encoded image takes the encoded type's extension",
			mediaType: "image/jpeg",
			fileName:  "shot.png",
			wantFile:  "shot.jpg",
			wantMedia: "image/jpeg",
			staleFile: "shot.png",
			wantNote:  true,
		},
		{
			// A client that omits the media type leaves detection to the name's
			// extension unless the bytes themselves are consulted.
			label:     "undeclared type follows the bytes",
			fileName:  "shot.png",
			wantFile:  "shot.jpg",
			wantMedia: "image/jpeg",
			staleFile: "shot.png",
		},
		{
			label:     "agreeing name is kept verbatim",
			mediaType: "image/jpeg",
			fileName:  "photo.jpeg",
			wantFile:  "photo.jpeg",
			wantMedia: "image/jpeg",
		},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
			jpeg := agenttest.JPEG(t)
			img := ImageAttachment{MediaType: tc.mediaType, Data: jpeg, Name: tc.fileName}

			processImageInput(t, sess, "look at this", img)

			uploads := expectedUploadsDir(t, sess)
			wantPath := filepath.Join(uploads, tc.wantFile)
			if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, jpeg) {
				t.Fatalf("attachment not persisted under %q: %v", wantPath, err)
			}
			if media := mime.TypeByExtension(filepath.Ext(wantPath)); media != tc.wantMedia {
				t.Errorf("stored name %q maps to media type %q, want %q", filepath.Base(wantPath), media, tc.wantMedia)
			}
			if tc.staleFile != "" {
				if _, err := os.Stat(filepath.Join(uploads, tc.staleFile)); !os.IsNotExist(err) {
					t.Errorf("the stale %q name survived the write: %v", tc.staleFile, err)
				}
			}
			if tc.wantNote {
				turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
				note, ok := findSystemNotificationPart(turn.Message)
				if !ok || !strings.Contains(note, wantPath) {
					t.Errorf("the turn must announce the stored path %q: note=%q", wantPath, note)
				}
			}
		})
	}
}

// TestPersistInputImagesPersistsScratchMeta pins the durability point for the
// scratch a turn-1 upload creates: materializing an image must save the
// session metadata that names the scratch base, before any turn references a
// path inside it. Removing the initial meta makes the write observable.
func TestPersistInputImagesPersistsScratchMeta(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newImagePersistenceSession(t, stateDir)
	// NewSession probes capabilities through the session's environment, which
	// mints its scratch. The durability point under test is the create path, so
	// release that scratch's lease and start from an environment that has not
	// minted one, named for this session the way the daemon names it.
	if prior, ok := sess.env.(*execenv.LocalExecutionEnvironment); ok {
		if err := prior.EndSessionScratch(); err != nil {
			t.Fatalf("release the probe's session scratch: %v", err)
		}
	}
	sess.env = execenv.NewLocalExecutionEnvironment(t.TempDir())
	nameRootScratch(sess.env, sess.ID(), sess.ID(), "")
	if err := os.Remove(filepath.Join(stateDir, "sessions", sess.ID()+".meta.json")); err != nil {
		t.Fatalf("remove initial session meta: %v", err)
	}

	png := agenttest.PNG(t)
	out := sess.persistInputImages([]ImageAttachment{{MediaType: "image/png", Data: png, Name: "shot.png"}})
	if out[0].Path == "" {
		t.Fatal("the image was not materialized")
	}

	meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
	if err != nil {
		t.Fatalf("persistInputImages did not persist session meta: %v", err)
	}
	scratch := sessionScratchDir(t, sess)
	if meta.ScratchTempDir == "" || !strings.HasPrefix(scratch, meta.ScratchTempDir+string(filepath.Separator)) {
		t.Fatalf("persisted ScratchTempDir = %q, want the base containing %q", meta.ScratchTempDir, scratch)
	}
}

// TestProcessInput_NoStateDir_LeavesImageUnpersisted pins the degradation
// gate: a session without a state directory behaves exactly as before — the
// image rides the message inline and nothing is announced or written.
func TestProcessInput_NoStateDir_LeavesImageUnpersisted(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, "", replyStep("reply"))
	processPNGInput(t, sess, "look at this", "shot.png")

	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if !hasImagePart(turn.Message) {
		t.Fatalf("user turn lost its ContentImage part: %+v", turn.Message.Content)
	}
	if _, ok := findSystemNotificationPart(turn.Message); ok {
		t.Errorf("session without StateDir announced a stored path: %+v", turn.Message.Content)
	}
}

// TestProcessInput_RestrictedSandbox_AnnouncesScratchUploadPath pins the
// sandbox half of the annotation contract: a restricted session's file tools
// read the session scratch in every mode, so a path under
// $EVENER_SCRATCH_DIR/uploads/ is one read_file can fetch and is announced.
func TestProcessInput_RestrictedSandbox_AnnouncesScratchUploadPath(t *testing.T) {
	t.Parallel()
	sess := newSandboxedImagePersistenceSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, replyStep("reply"))
	png, img := processPNGInput(t, sess, "look at this", "shot.png")

	wantPath := expectedAttachmentPath(t, sess, img)
	got, err := os.ReadFile(wantPath)
	if err != nil || !bytes.Equal(got, png) {
		t.Fatalf("attachment bytes not materialized in the scratch uploads dir: %v", err)
	}
	if !sess.fileToolsCanRead(wantPath) {
		t.Fatalf("restricted file tools cannot read the materialized path %q", wantPath)
	}
	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if !hasImagePart(turn.Message) {
		t.Error("image must still ride the turn inline")
	}
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok || !strings.Contains(note, wantPath) {
		t.Errorf("restricted sandbox must announce the scratch upload path %q: note=%q", wantPath, note)
	}
}

// TestProcessInput_ReadOnlySandbox_AnnouncesScratchUploadPath pins the
// read-only case: the bytes still materialize into the scratch (the daemon
// writes them with os, not through the file tools) and the path is announced
// because the file tools may read anywhere in that mode.
func TestProcessInput_ReadOnlySandbox_AnnouncesScratchUploadPath(t *testing.T) {
	t.Parallel()
	sess := newSandboxedImagePersistenceSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly}, replyStep("reply"))
	png, img := processPNGInput(t, sess, "look at this", "shot.png")

	wantPath := expectedAttachmentPath(t, sess, img)
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("attachment bytes not materialized in the scratch uploads dir: %v", err)
	}
	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok || !strings.Contains(note, wantPath) {
		t.Errorf("read-only sandbox must announce the scratch upload path %q: note=%q", wantPath, note)
	}
}

// TestProcessInput_UnwritableUploadsDir_DegradesWithoutAnnotation pins the
// failure mode: when the uploads directory cannot be created, the turn still
// succeeds with the image inline, no path is announced, and a warning reports
// the write failure naming the blocked directory.
func TestProcessInput_UnwritableUploadsDir_DegradesWithoutAnnotation(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	wantDir := expectedUploadsDir(t, sess)
	// Block the uploads directory path with a regular file so MkdirAll fails
	// at turn-build time.
	if err := os.WriteFile(wantDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("create blocking file: %v", err)
	}
	warnCh := collectWarnings(sess)

	processPNGInput(t, sess, "look at this", "shot.png")

	assertDegradedImageTurn(t, sess, warnCh, wantDir)
}

// TestProcessInput_BlockedAttachmentFile_DegradesWithoutAnnotation pins the
// per-file failure branch: when both the sanitized name and its SHA fallback
// already hold non-files, that one attachment stays unannounced (and
// unpersisted) while the turn still succeeds, and the warning names the
// attachment.
func TestProcessInput_BlockedAttachmentFile_DegradesWithoutAnnotation(t *testing.T) {
	t.Parallel()
	sess, uploadsDir, png, img := newImagePersistenceSessionWithUploads(t)
	// Directories at both candidate names refuse the link without being
	// overwritten.
	for _, blocked := range []string{
		filepath.Join(uploadsDir, "shot.png"),
		collisionPathFor(t, uploadsDir, "shot.png", png),
	} {
		if err := os.MkdirAll(blocked, 0o700); err != nil {
			t.Fatalf("block attachment path %q: %v", blocked, err)
		}
	}
	warnCh := collectWarnings(sess)

	processImageInput(t, sess, "look at this", img)

	assertDegradedImageTurn(t, sess, warnCh, "shot.png")
}

// TestEnqueueWithImages_DrainPersistsAttachment pins the queue path: an
// image enqueued during an active turn persists when the queue drains as
// the next user turn.
func TestEnqueueWithImages_DrainPersistsAttachment(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newImagePersistenceSession(t, stateDir, replyStep("first reply"), replyStep("second reply"))
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "queued.png"}

	if err := sess.EnqueueWithImages(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "first input", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	wantPath := expectedAttachmentPath(t, sess, img)
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("queued attachment not persisted at %s: %v", wantPath, err)
	}
	// The drained queue entry is the second user turn in history.
	userTurns := historyTurnsWhere(t, sess, func(turn schema.Turn) bool { return turn.Kind == schema.TurnUserInput })
	if len(userTurns) != 2 {
		t.Fatalf("user turns: got %d, want 2", len(userTurns))
	}
	drained := userTurns[1]
	note, ok := findSystemNotificationPart(drained.Message)
	if !ok || !strings.Contains(note, wantPath) {
		t.Errorf("drained turn's system-notification part missing or wrong path: %q", note)
	}
}

// TestConsumeSteeringMessage_PersistsAttachment pins the steering path: a
// steering message carrying images persists its bytes and announces the
// path on the steering turn, via the exact consumption step the production
// drain loop uses.
func TestConsumeSteeringMessage_PersistsAttachment(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newImagePersistenceSession(t, stateDir)
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "steer.png"}

	if got := sess.consumeSteeringMessage(steeringMessage{Text: "mid-turn steer", Images: []ImageAttachment{img}}); got != steeringDelivered {
		t.Fatalf("consumeSteeringMessage = %v, want steeringDelivered", got)
	}

	wantPath := expectedAttachmentPath(t, sess, img)
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("steering attachment not persisted at %s: %v", wantPath, err)
	}
	turn := lastTurnOfKind(t, sess, schema.TurnSteering)
	if !hasImagePart(turn.Message) {
		t.Fatalf("steering turn lost its ContentImage part: %+v", turn.Message.Content)
	}
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok || !strings.Contains(note, wantPath) {
		t.Errorf("steering turn's system-notification part missing or wrong path: %q", note)
	}
}

// TestFailedClientMutationStart_PersistsAttachmentOnRecordedTurn pins the
// failure-recording hook (recordClientMutationFailure): when a
// client-mutation turn start fails before append, the failed start's user
// turn is rebuilt from the journal's path-less attachments, and that
// recorded turn still names the persisted path. The file itself would
// exist even without this hook — the acceptUserInput hook writes it before
// the failure fires — so the annotation on the recorded turn is what pins
// the hook.
func TestFailedClientMutationStart_PersistsAttachmentOnRecordedTurn(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newQueuePersistTestSession(t, stateDir)
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "failed.png"}
	params := appwire.TurnStartParams{
		ClientMutationID: "start-failure-persist",
		Input: []appwire.InputItem{
			{Type: "text", Text: "describe this"},
			{Type: "image", MediaType: "image/png", Data: png, Name: "failed.png"},
		},
	}
	if _, err := sess.AcceptClientMutationStart(params); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	failure := errors.New("deterministic pre-append failure")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	if err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	); !errors.Is(err, failure) {
		t.Fatalf("acceptUserInput error = %v, want the injected failure", err)
	}

	wantPath := expectedAttachmentPath(t, sess, img)
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("failed start's attachment not persisted at %s: %v", wantPath, err)
	}
	recordedTurns := historyTurnsWhere(t, sess, func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnUserInput && turn.ClientMutationID == params.ClientMutationID
	})
	if len(recordedTurns) == 0 {
		t.Fatal("no recorded user turn for the failed start")
	}
	recorded := recordedTurns[len(recordedTurns)-1]
	note, ok := findSystemNotificationPart(recorded.Message)
	if !ok || !strings.Contains(note, wantPath) {
		t.Errorf("recorded failed-start turn's system-notification part missing or wrong path: %q", note)
	}
}

// TestLiveActivitySessionLabelExcludesMachineryNote pins the label surface
// of the announcement contract: the live-activity label derives its prompt
// from the first user turn, which for an image paste carries the machinery
// note naming the stored path — the label must carry the user's prose, not
// the note, the same rule reloaded bubbles, fork prefill, and metadata
// already follow.
func TestLiveActivitySessionLabelExcludesMachineryNote(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	processPNGInput(t, sess, "look at this", "shot.png")

	label := liveActivitySessionLabel(sess)
	if strings.Contains(label, llm.SystemNotificationOpenTag) || strings.Contains(label, "read_file") {
		t.Errorf("activity label leaks the machinery note: %q", label)
	}
	if !strings.Contains(label, "look at this") {
		t.Errorf("activity label must carry the user's own prose: %q", label)
	}
}

// TestProcessInput_WithoutReadFileTool_OmitsAttachmentNote pins the tool
// half of the announcement contract: the note promises read_file, so a
// session whose registry does not carry that tool (role toolsets are
// plugin-configurable) must not hear the promise. The bytes are still
// persisted for later readers.
func TestProcessInput_WithoutReadFileTool_OmitsAttachmentNote(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	sess.reg.Remove("read_file")
	png, img := processPNGInput(t, sess, "look at this", "shot.png")

	wantPath := expectedAttachmentPath(t, sess, img)
	if got, err := os.ReadFile(wantPath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("attachment bytes must still be persisted: %v", err)
	}
	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if !hasImagePart(turn.Message) {
		t.Error("image must still ride the turn inline")
	}
	if _, ok := findSystemNotificationPart(turn.Message); ok {
		t.Errorf("a session without the read_file tool must not be promised a read_file path: %+v", turn.Message.Content)
	}
}

// TestExtractOriginalPromptExcludesMachineryNote pins the metadata half of
// the note-handling contract: OriginalPrompt feeds session titles and search,
// so the first user input's extraction must be the user's prose, never the
// raw machinery block recorded alongside the image.
func TestExtractOriginalPromptExcludesMachineryNote(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	processPNGInput(t, sess, "look at this picture", "shot.png")

	if got, want := sess.extractOriginalPrompt(), "look at this picture"; got != want {
		t.Fatalf("extractOriginalPrompt()=%q, want %q (the machinery note must not reach session metadata)", got, want)
	}
}

// registerFixtureTool adds a second tool to a session built by
// newImageToolSession, so a test can drive a ROUND (several calls, one
// persist) instead of a single call.
func registerFixtureTool(t *testing.T, sess *Session, name string, exec func() (any, error)) {
	t.Helper()
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        name,
			Description: "fixture",
			Parameters:  map[string]any{"type": "object"},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return exec()
		},
	}); err != nil {
		t.Fatalf("Register %s: %v", name, err)
	}
}

func fixtureCall(id, name string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: name, Arguments: json.RawMessage(`{}`), Type: "function"}
}

// runFixtureRound runs one tool round exactly as the turn loop does
// (session_lifecycle.go: execToolBatch, then persistToolResults).
func runFixtureRound(t *testing.T, sess *Session, calls []llm.ToolCallData) {
	t.Helper()
	results, err := sess.execToolBatch(context.Background(), calls, sess.currentProfile(), "")
	if err != nil {
		t.Fatalf("execToolBatch: %v", err)
	}
	if err := sess.persistToolResults(context.Background(), calls, results); err != nil {
		t.Fatalf("persistToolResults: %v", err)
	}
}

func kindIndices(collected []events.SessionEvent, kind events.EventKind) []int {
	var out []int
	for i, event := range collected {
		if event.Kind == kind {
			out = append(out, i)
		}
	}
	return out
}

func imagesPersistedData(t *testing.T, collected []events.SessionEvent) []events.ToolResultImagesPersistedData {
	t.Helper()
	var out []events.ToolResultImagesPersistedData
	for _, event := range collected {
		if event.Kind != events.EventToolResultImagesPersisted {
			continue
		}
		data, ok := event.Data.(events.ToolResultImagesPersistedData)
		if !ok {
			t.Fatalf("TOOL_RESULT_IMAGES_PERSISTED data is %T, want events.ToolResultImagesPersistedData", event.Data)
		}
		out = append(out, data)
	}
	return out
}

// transcriptImageSHAs projects the session's transcript the way a reader
// opening it later does, and returns every tool-result image sha it can serve
// from those bytes.
func transcriptImageSHAs(t *testing.T, sess *Session) []string {
	t.Helper()
	path := sess.TranscriptPath()
	if path == "" {
		t.Fatal("session has no transcript; the fixture did not enable state persistence")
	}
	proj, err := apptranscript.ItemTurnProjectionFromFile(path, 128<<20, func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectTurnParts(turnID, turnIndex, turn, apptranscript.NewToolCallRegistry(), nil, apptranscript.ToolResultOutputImages)
		return items
	})
	if err != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", err)
	}
	var shas []string
	for _, turn := range proj.Turns {
		for _, item := range turn.Items {
			for _, img := range item.OutputImages {
				shas = append(shas, img.SHA)
			}
		}
	}
	return shas
}

// TestToolResultImagesAreAnnouncedWhenTheRoundIsWritten pins the fix for kata
// v3dv. A tool result's image bytes reach a reader only through the round's
// tool-result turn, and that turn is written once the WHOLE round finishes —
// so the sha a TOOL_CALL_END announces names nothing fetchable until then, for
// as long as the round's remaining calls take. The round therefore says so
// itself, once its results are in the transcript, and this test holds that
// announcement to both halves of the claim: it comes after every call in the
// round has ended, and the bytes it names really are in the transcript by then.
func TestToolResultImagesAreAnnouncedWhenTheRoundIsWritten(t *testing.T) {
	t.Parallel()
	png := agenttest.PNG(t)
	sess, stop := imageToolSessionWithState(t, "screenshot", func() (any, error) {
		return tool.ImageResult{Text: "captured", Data: png, MediaType: "image/png"}, nil
	})
	// The hazard's own shape: an image read sharing a round with a second call
	// that finishes later. Both results persist together, at the end.
	registerFixtureTool(t, sess, "slow_shell", func() (any, error) {
		return tool.TextResult{Output: "built", FullOutput: "built"}, nil
	})

	runFixtureRound(t, sess, []llm.ToolCallData{
		fixtureCall("call_shot", "screenshot"),
		fixtureCall("call_shell", "slow_shell"),
	})
	wantSHA := sha256Hex(png)
	if got := transcriptImageSHAs(t, sess); !slices.Contains(got, wantSHA) {
		t.Fatalf("transcript serves image shas %v, want it to contain %s", got, wantSHA)
	}
	collected := stop()

	announced := imagesPersistedData(t, collected)
	if len(announced) != 1 {
		t.Fatalf("got %d TOOL_RESULT_IMAGES_PERSISTED events, want exactly one for the round", len(announced))
	}
	if want := []string{"call_shot"}; !slices.Equal(announced[0].CallIDs, want) {
		t.Fatalf("announced CallIDs=%v, want %v (only the call that returned bytes)", announced[0].CallIDs, want)
	}

	ends := kindIndices(collected, events.EventToolCallEnd)
	if len(ends) != 2 {
		t.Fatalf("got %d TOOL_CALL_END events, want one per call", len(ends))
	}
	persisted := kindIndices(collected, events.EventToolResultImagesPersisted)
	if persisted[0] < ends[len(ends)-1] {
		t.Fatalf("TOOL_RESULT_IMAGES_PERSISTED at index %d precedes the round's last TOOL_CALL_END at %d; "+
			"the round is not written until every call in it has ended", persisted[0], ends[len(ends)-1])
	}
}

// TestNoToolResultImageAnnouncementWithoutATranscript keeps the announcement
// from becoming the same lie it exists to remove: a session with no transcript
// writer has nowhere for the bytes to land, so no reader can ever fetch them
// and there is nothing to announce. The descriptor still rides TOOL_CALL_END —
// that a tool returned an image is true either way.
func TestNoToolResultImageAnnouncementWithoutATranscript(t *testing.T) {
	t.Parallel()
	png := agenttest.PNG(t)
	sess, stop := imageToolSession(t, "screenshot", func() (any, error) {
		return tool.ImageResult{Text: "captured", Data: png, MediaType: "image/png"}, nil
	})
	if sess.TranscriptPath() != "" {
		t.Fatalf("fixture session has transcript %q; this test needs one with none", sess.TranscriptPath())
	}

	runFixtureRound(t, sess, []llm.ToolCallData{fixtureCall("call_shot", "screenshot")})
	collected := stop()

	if announced := imagesPersistedData(t, collected); len(announced) != 0 {
		t.Fatalf("got %d TOOL_RESULT_IMAGES_PERSISTED events, want none: nothing can serve these bytes", len(announced))
	}
	if data := toolCallEndData(t, collected, "call_shot"); len(data.OutputImages) != 1 {
		t.Fatalf("TOOL_CALL_END OutputImages=%+v, want the descriptor to survive", data.OutputImages)
	}
}

// TestARoundWithoutImagesAnnouncesNothing keeps the busiest path in the system
// quiet. Every tool round persists; only the rare one carrying image bytes has
// anything to announce, so the announcement is gated on the bytes rather than
// on the write.
func TestARoundWithoutImagesAnnouncesNothing(t *testing.T) {
	t.Parallel()
	sess, stop := imageToolSessionWithState(t, "shell", func() (any, error) {
		return tool.TextResult{Output: "no image here", FullOutput: "no image here"}, nil
	})

	runFixtureRound(t, sess, []llm.ToolCallData{fixtureCall("call_shell", "shell")})

	if announced := imagesPersistedData(t, stop()); len(announced) != 0 {
		t.Fatalf("got %d TOOL_RESULT_IMAGES_PERSISTED events, want none for a round with no image bytes", len(announced))
	}
}

// TestADocumentResultIsNotAnnouncedAsAnImage keeps the announcement and the
// descriptor agreeing on what counts. read_file routes a PDF through the same
// ImageResult the vision side-channel consumes, and TOOL_CALL_END refuses to
// describe one as an image (a fetch whose bytes no <img> can render, kata
// 2fxm); a round carrying only a document has nothing to announce either.
func TestADocumentResultIsNotAnnouncedAsAnImage(t *testing.T) {
	t.Parallel()
	pdf := []byte("%PDF-1.4 fixture")
	// A fixture name of its own, never a core tool's: registering over
	// "read_file" leaves the real definition's schema in place, and a fixture
	// call with no file_path is then refused before dispatch — so the tool
	// under test never runs and the assertion holds for the wrong reason.
	sess, stop := imageToolSessionWithState(t, "read_document", func() (any, error) {
		return tool.ImageResult{Text: "read", Data: pdf, MediaType: "application/pdf"}, nil
	})

	runFixtureRound(t, sess, []llm.ToolCallData{fixtureCall("call_doc", "read_document")})
	collected := stop()

	if announced := imagesPersistedData(t, collected); len(announced) != 0 {
		t.Fatalf("got %d TOOL_RESULT_IMAGES_PERSISTED events, want none for a document", len(announced))
	}
	if data := toolCallEndData(t, collected, "call_doc"); len(data.OutputImages) != 0 {
		t.Fatalf("TOOL_CALL_END OutputImages=%+v, want none for a document", data.OutputImages)
	}
}

// Tests covering image-attachment round-trip through the session's queue
// surface (kata t5j6 paths 3 and 4). The non-queue user-input path is
// covered by TestSession_ProcessInput_AttachesImageToUserTurn in
// session_test.go; here we focus on Enqueue / DrainAsSteer carrying images
// alongside text, because the queue infrastructure was previously
// text-only.

var sessionPngSig = []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}

// TestSession_DrainAsSteer_CarriesImagesIntoSteeringMessage verifies
// that DrainAsSteer with image-bearing queue entries produces a steering
// queue entry that carries both text and image attachments — so the
// subsequent appendTurn(TurnSteering, ...) produces a message with
// ContentImage parts (kata t5j6 path 4).
func TestSession_DrainAsSteer_CarriesImagesIntoSteeringMessage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	imgs := []ImageAttachment{{
		MediaType: "image/png",
		Data:      sessionPngSig,
		Name:      "drain.png",
	}}
	if err := sess.EnqueueWithImages(context.Background(), "drain me", imgs); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()
	if err := sess.DrainAsSteer(context.Background()); err != nil {
		t.Fatalf("DrainAsSteer: %v", err)
	}

	// After drain, the steeringQueue must contain one entry that carries
	// the same image bytes.
	sess.mu.Lock()
	queue := sess.inbox.SteeringSnapshot()
	sess.mu.Unlock()
	if len(queue) != 1 {
		t.Fatalf("steeringQueue: got %d entries, want 1", len(queue))
	}
	entry := queue[0]
	if !strings.Contains(entry.Text, "drain me") {
		t.Errorf("steering text=%q, want to contain %q", entry.Text, "drain me")
	}
	if len(entry.Images) != 1 {
		t.Fatalf("steering images: got %d, want 1", len(entry.Images))
	}
	if entry.Images[0].MediaType != "image/png" || !bytes.Equal(entry.Images[0].Data, sessionPngSig) {
		t.Errorf("steering image mismatch: %+v", entry.Images[0])
	}

	// The steering message converted to an LLM message must include a
	// ContentImage part so the model receives the bytes when the steering
	// is appended as a TurnSteering on the next round.
	msg := (&Session{}).steeringMessageToLLM(entry)
	var sawImage bool
	for _, p := range msg.Content {
		if p.Kind == llm.ContentImage && p.Image != nil && p.Image.MediaType == "image/png" && bytes.Equal(p.Image.Data, sessionPngSig) {
			sawImage = true
		}
	}
	if !sawImage {
		t.Errorf("steeringMessageToLLM did not produce ContentImage; parts=%+v", msg.Content)
	}
}

func TestSession_DrainAsSteerWithInput_AppendsAndDrainsAtomically(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	if err := sess.Enqueue(context.Background(), "already queued"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()
	imgs := []ImageAttachment{{
		MediaType: "image/png",
		Data:      sessionPngSig,
		Name:      "atomic.png",
	}}
	if err := sess.DrainAsSteerWithInput(context.Background(), "composer payload", imgs); err != nil {
		t.Fatalf("DrainAsSteerWithInput: %v", err)
	}

	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth=%d, want 0", depth)
	}
	queue := sess.SteeringQueueSnapshot()
	if len(queue) != 1 {
		t.Fatalf("steeringQueue: got %d entries, want 1", len(queue))
	}
	if !strings.Contains(queue[0].Text, "already queued") || !strings.Contains(queue[0].Text, "composer payload") {
		t.Fatalf("steering text=%q", queue[0].Text)
	}
	if len(queue[0].Images) != 1 || queue[0].Images[0].Name != "atomic.png" {
		t.Fatalf("steering images=%+v", queue[0].Images)
	}
}

// TestSession_Enqueue_DrainCarriesImagesIntoUserTurn verifies that an
// image enqueued during one turn becomes a ContentImage user-message part
// when the queue is drained as a fresh turn after the active turn finishes
// (kata t5j6 path 3).
func TestSession_Enqueue_DrainCarriesImagesIntoUserTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("first reply") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("second reply") })
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	imgs := []ImageAttachment{{
		MediaType: "image/png",
		Data:      sessionPngSig,
		Name:      "queued.png",
	}}
	if err := sess.EnqueueWithImages(context.Background(), "look at this", imgs); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "first input", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Two user-input turns must appear in history: the original (text-only)
	// and the queued one, in order. The queued turn must carry the image as
	// a ContentImage part.
	sess.mu.Lock()
	history := append([]schema.Turn{}, sess.history...)
	sess.mu.Unlock()
	var userTurns []schema.Turn
	for _, tr := range history {
		if tr.Kind == schema.TurnUserInput {
			userTurns = append(userTurns, tr)
		}
	}
	if len(userTurns) != 2 {
		t.Fatalf("user turns: got %d, want 2 (%v)", len(userTurns), userTurns)
	}
	queuedTurn := userTurns[1]
	var sawText, sawImage bool
	for _, p := range queuedTurn.Message.Content {
		switch p.Kind {
		case llm.ContentText:
			if strings.Contains(p.Text, "look at this") {
				sawText = true
			}
		case llm.ContentImage:
			if p.Image == nil {
				t.Fatal("image content part has nil Image")
			}
			if p.Image.MediaType == "image/png" && bytes.Equal(p.Image.Data, sessionPngSig) {
				sawImage = true
			}
		}
	}
	if !sawText {
		t.Errorf("queued user turn missing text 'look at this'; parts=%+v", queuedTurn.Message.Content)
	}
	if !sawImage {
		t.Errorf("queued user turn missing ContentImage; parts=%+v", queuedTurn.Message.Content)
	}
}

func validWebPFixture(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString("UklGRjAAAABXRUJQVlA4ICQAAABwAQCdASoBAAEAAgA0JYwCdAGIQAD++ZNsGW2xURhNJHYAAAA=")
	if err != nil {
		t.Fatalf("decode WebP fixture: %v", err)
	}
	return data
}

// resolvePDFCrossReferences parses a PDF the way a reader does: it follows
// startxref to the cross-reference table, walks the 20-byte entries, and
// requires each in-use offset to land on that object's own "N 0 obj" header.
// It returns the resolved offsets keyed by object number.
//
// This is the validation the fixture's claim rests on. Checking that the
// markers are PRESENT proves nothing -- the offsets between them are what a
// parser follows, and they are what a hand-written fixture gets wrong.
func resolvePDFCrossReferences(data []byte) (map[int]int, error) {
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return nil, errors.New("no %PDF- header")
	}
	if !bytes.HasSuffix(bytes.TrimRight(data, "\r\n"), []byte("%%EOF")) {
		return nil, errors.New("no %%EOF trailer")
	}
	_, operand, ok := bytes.CutLast(data, []byte("startxref"))
	if !ok {
		return nil, errors.New("no startxref")
	}
	fields := strings.Fields(string(operand))
	if len(fields) == 0 {
		return nil, errors.New("startxref has no operand")
	}
	xrefOffset, err := strconv.Atoi(fields[0])
	if err != nil {
		return nil, fmt.Errorf("startxref operand %q: %w", fields[0], err)
	}
	if xrefOffset < 0 || xrefOffset >= len(data) {
		return nil, fmt.Errorf("startxref %d is outside the %d-byte file", xrefOffset, len(data))
	}
	table := data[xrefOffset:]
	if !bytes.HasPrefix(table, []byte("xref\n")) {
		return nil, fmt.Errorf("startxref %d does not point at a cross-reference table: %q", xrefOffset, head(table))
	}
	subsection, entries, ok := bytes.Cut(table[len("xref\n"):], []byte("\n"))
	if !ok {
		return nil, errors.New("cross-reference subsection header is unterminated")
	}
	header := strings.Fields(string(subsection))
	if len(header) != 2 {
		return nil, fmt.Errorf("cross-reference subsection header = %q, want \"first count\"", subsection)
	}
	first, err := strconv.Atoi(header[0])
	if err != nil {
		return nil, fmt.Errorf("subsection first object %q: %w", header[0], err)
	}
	count, err := strconv.Atoi(header[1])
	if err != nil {
		return nil, fmt.Errorf("subsection count %q: %w", header[1], err)
	}
	if len(entries) < count*20 {
		return nil, fmt.Errorf("cross-reference table holds %d bytes, need %d for %d entries", len(entries), count*20, count)
	}
	resolved := make(map[int]int, count)
	for i := range count {
		entry := string(entries[i*20 : (i+1)*20])
		number := first + i
		if len(entry) != 20 || entry[10] != ' ' || entry[16] != ' ' || entry[18] != ' ' {
			return nil, fmt.Errorf("entry %d = %q is not a 20-byte cross-reference entry", number, entry)
		}
		offset, err := strconv.Atoi(entry[:10])
		if err != nil {
			return nil, fmt.Errorf("entry %d offset %q: %w", number, entry[:10], err)
		}
		switch entry[17] {
		case 'f':
			continue
		case 'n':
		default:
			return nil, fmt.Errorf("entry %d type = %q, want 'n' or 'f'", number, entry[17])
		}
		if offset < 0 || offset >= len(data) {
			return nil, fmt.Errorf("object %d offset %d is outside the %d-byte file", number, offset, len(data))
		}
		want := fmt.Sprintf("%d 0 obj", number)
		if !bytes.HasPrefix(data[offset:], []byte(want)) {
			return nil, fmt.Errorf("object %d offset %d points at %q, want %q", number, offset, head(data[offset:]), want)
		}
		resolved[number] = offset
	}
	trailer := bytes.LastIndex(data, []byte("trailer"))
	if trailer < 0 {
		return nil, errors.New("no trailer")
	}
	size, err := pdfTrailerSize(data[trailer:])
	if err != nil {
		return nil, err
	}
	if size != count {
		return nil, fmt.Errorf("trailer /Size %d disagrees with the %d cross-reference entries", size, count)
	}
	root, err := pdfTrailerRoot(data[trailer:])
	if err != nil {
		return nil, err
	}
	if _, ok := resolved[root]; !ok {
		return nil, fmt.Errorf("trailer /Root names object %d, which the cross-reference table does not resolve", root)
	}
	return resolved, nil
}

func pdfTrailerSize(trailer []byte) (int, error) {
	return pdfTrailerInt(trailer, "/Size", 1)
}

func pdfTrailerRoot(trailer []byte) (int, error) {
	return pdfTrailerInt(trailer, "/Root", 1)
}

// pdfTrailerInt reads the nth whitespace-delimited field after key in the
// trailer dictionary. /Size is followed by its count; /Root by the object
// number of an indirect reference ("1 0 R").
func pdfTrailerInt(trailer []byte, key string, field int) (int, error) {
	_, operands, ok := bytes.Cut(trailer, []byte(key))
	if !ok {
		return 0, fmt.Errorf("trailer has no %s", key)
	}
	fields := strings.Fields(string(operands))
	if len(fields) < field {
		return 0, fmt.Errorf("trailer %s has no operand", key)
	}
	value, err := strconv.Atoi(fields[field-1])
	if err != nil {
		return 0, fmt.Errorf("trailer %s operand %q: %w", key, fields[field-1], err)
	}
	return value, nil
}

func head(b []byte) string {
	return string(b[:min(len(b), 24)])
}

// TestValidPDFFixtureCrossReferencesResolve is the fixture's own proof. Without
// it agenttest.PDF is one more opaque blob asserting its own validity, which
// is the failure mode this fixture exists to correct.
func TestValidPDFFixtureCrossReferencesResolve(t *testing.T) {
	t.Parallel()
	data := agenttest.PDF(t)
	resolved, err := resolvePDFCrossReferences(data)
	if err != nil {
		t.Fatalf("the PDF fixture does not parse: %v", err)
	}
	if len(resolved) != 3 {
		t.Fatalf("resolved %d objects, want the catalog, the page tree and one page", len(resolved))
	}

	// The validator has to be able to REJECT, or resolving proves nothing.
	// Corrupting one offset must be caught, and a marker-presence check would
	// not catch it: every marker survives this edit.
	broken := append([]byte(nil), data...)
	xref := bytes.LastIndex(broken, []byte("xref\n0 4\n"))
	if xref < 0 {
		t.Fatal("fixture layout changed: no cross-reference subsection to corrupt")
	}
	entry := xref + len("xref\n0 4\n") + 20 // object 1's entry, right after the free-list head
	copy(broken[entry:entry+10], "0000000042")
	if _, err := resolvePDFCrossReferences(broken); err == nil {
		t.Fatal("resolvePDFCrossReferences accepted a PDF whose object 1 offset points at nothing; it is checking for markers, not resolving references")
	}
}

// These journeys pin #8569: a vision session that accumulates more tool-result
// images than its provider accepts per request must evict the oldest image
// bytes within the same tool round, keep every result's text and the transcript
// bytes, and keep delivering later images natively.

// imageCapToolResults returns a tool-results turn carrying one PNG tool result
// per call ID in [first, last]. Every result keeps distinct text so the request
// can prove which images survived without relying on the (identical) bytes.
func imageCapToolResults(t *testing.T, first, last int) llm.Message {
	t.Helper()
	png := agenttest.PNG(t)
	m := llm.Message{Role: llm.RoleTool}
	for i := first; i <= last; i++ {
		m.Content = append(m.Content, llm.ContentPart{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID:     fmt.Sprintf("call_img_%d", i),
				Name:           "read_file",
				Content:        fmt.Sprintf("[image: %d.png]", i),
				ImageData:      png,
				ImageMediaType: "image/png",
			},
		})
	}
	return m
}

func imageCapIDs(first, last int) string {
	ids := make([]string, 0, last-first+1)
	for i := first; i <= last; i++ {
		ids = append(ids, fmt.Sprintf("call_img_%d", i))
	}
	return strings.Join(ids, ",")
}

// imageCapRequest counts the images a request carries and lists its tool-result
// image call IDs in request order (oldest first).
func imageCapRequest(req llm.Request) (total, user int, toolIDs []string) {
	for _, m := range req.Messages {
		for _, p := range m.Content {
			switch p.Kind {
			case llm.ContentImage:
				if p.Image != nil {
					total++
					user++
				}
			case llm.ContentToolResult:
				if p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 && llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
					total++
					toolIDs = append(toolIDs, p.ToolResult.ToolCallID)
				}
			}
		}
	}
	return total, user, toolIDs
}

// imageCapHistoryToolImages counts the tool-result image bytes still in the
// transcript, which eviction must never remove.
func imageCapHistoryToolImages(sess *Session) int {
	count := 0
	for _, turn := range sess.history {
		for _, p := range turn.Message.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 &&
				llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				count++
			}
		}
	}
	return count
}

// imageCapFault rejects any request carrying more than max images the way the
// live gateway did.
func imageCapFault(limit int, message func(got int) string) func(llm.Request) error {
	return func(req llm.Request) error {
		if total, _, _ := imageCapRequest(req); total > limit {
			return llm.ErrorFromHTTPStatus("anthropic", 400, message(total), nil, nil)
		}
		return nil
	}
}

func imageCapLimitFault(limit int) func(llm.Request) error {
	return imageCapFault(limit, func(got int) string {
		return fmt.Sprintf("too many images: max %d images per request, got %d", limit, got)
	})
}

func imageBudgetRejection(used, limit int) error {
	body := fmt.Sprintf(`{"error":{"message":"images normalize to %d bytes, over this endpoint's %d-byte request budget"}}`, used, limit)
	return llm.ClassifyHTTPError("messages.create", 413, nil, []byte(body), registry.Resolved{Instance: "anthropic"})
}

func newAnthropicImageAdapter(profile *provider.Profile, fault func(llm.Request) error, responder func(llm.Request) llm.Response) *agenttest.ScriptedAdapter {
	return &agenttest.ScriptedAdapter{
		Provider:       profile.ID(),
		FaultResponder: fault,
		Responder:      responder,
	}
}

func newImageCapSession(t *testing.T, fault func(llm.Request) error) (*Session, *agenttest.ScriptedAdapter, *provider.Profile) {
	t.Helper()
	profile := newAnthropicProfile("claude-opus-4-6")
	adapter := newAnthropicImageAdapter(profile, fault, func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	sess := newSession(t, withProfile(profile), withAdapter(adapter),
		withConfig(SessionConfig{MaxToolRoundsPerInput: 1}))
	return sess, adapter, profile
}

func newImageCapGatewaySession(t *testing.T, defaultModel, fallback string, models map[string]registry.Model, fault func(llm.Request) error) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	dir := t.TempDir()
	gwAdapter := &agenttest.ScriptedAdapter{
		Provider:       "gw",
		FaultResponder: fault,
		Responder:      func(req llm.Request) llm.Response { return agenttest.FinalResponse(req.Model + " answered") },
	}
	client := registryClientAt(t, dir, map[string]registry.Provider{
		"gw": {
			Surface: registry.SurfaceGeneric, Protocol: registry.ProtocolOpenAIChat,
			APIKey: "k", DefaultModel: defaultModel, InheritModels: new(false),
			Transport: registry.Transport{BaseURL: "http://gw.test.invalid/v1"},
			Models:    models,
		},
	}, nil, gwAdapter)
	prof := resolveClientProfile(t, client, "gw/"+defaultModel)
	noRetry := llm.RetryPolicy{MaxRetries: 0}
	sess := newSession(t, withClient(client), withProfile(prof),
		withConfig(SessionConfig{
			StateDir:              dir,
			MaxToolRoundsPerInput: 1,
			LLMRetryPolicy:        &noRetry,
			ModelFallbacks:        []string{fallback},
		}))
	return sess, gwAdapter
}

// TestProviderImageCapRecoveryEvictsOldestAcrossTurns is the reproduced defect:
// 18 accumulated read_file images make the provider reject the request, and the
// oldest two must leave the retry while the newest 16 and every text result
// stay. A later turn adding a 19th image evicts the next oldest.
func TestProviderImageCapRecoveryEvictsOldestAcrossTurns(t *testing.T) {
	t.Parallel()
	sess, adapter, profile := newImageCapSession(t, imageCapLimitFault(16))
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "first", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("first turn requests = %d, want the rejection and its same-round retry", len(reqs))
	}
	if total, _, _ := imageCapRequest(reqs[0]); total != 18 {
		t.Fatalf("first request images = %d, want 18", total)
	}
	total, _, ids := imageCapRequest(reqs[1])
	if total != 16 {
		t.Fatalf("retry images = %d, want 16", total)
	}
	if got := strings.Join(ids, ","); got != imageCapIDs(3, 18) {
		t.Fatalf("retry tool images = %s, want the newest 16 (%s)", got, imageCapIDs(3, 18))
	}
	for _, evicted := range []string{"call_img_1", "call_img_2"} {
		tr := findToolResult(reqs[1], evicted)
		if tr == nil {
			t.Fatalf("retry dropped the evicted result %s instead of keeping its text", evicted)
		}
		if len(tr.ImageData) != 0 {
			t.Fatalf("retry still carried evicted image %s", evicted)
		}
	}
	for _, kept := range []string{"call_img_3", "call_img_18"} {
		tr := findToolResult(reqs[1], kept)
		if tr == nil || len(tr.ImageData) == 0 {
			t.Fatalf("retry lost kept image %s", kept)
		}
	}
	if tr := findToolResult(reqs[1], "call_img_1"); tr != nil {
		if text, _ := tr.Content.(string); text != "[image: 1.png]" {
			t.Fatalf("evicted result text = %q, want it intact", text)
		}
	}
	if sess.isNativeImageUnsupported(profile) {
		t.Fatal("image-count rejection latched nativeImageUnsupported; the model does support vision")
	}
	if got := imageCapHistoryToolImages(sess); got != 18 {
		t.Fatalf("transcript tool images = %d, want 18 (eviction must keep the bytes)", got)
	}

	// A later turn adding the 19th image evicts the next oldest.
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 19, 19))
	if _, err := sess.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
	reqs = adapter.Requests()
	if len(reqs) != 4 {
		t.Fatalf("requests after second turn = %d, want 4", len(reqs))
	}
	if _, _, ids := imageCapRequest(reqs[2]); strings.Join(ids, ",") != imageCapIDs(3, 19) {
		t.Fatalf("second turn first request images = %v, want calls 3..19", ids)
	}
	total, _, ids = imageCapRequest(reqs[3])
	if total != 16 || strings.Join(ids, ",") != imageCapIDs(4, 19) {
		t.Fatalf("second turn retry = %d images %v, want 16 newest (calls 4..19)", total, ids)
	}
	if tr := findToolResult(reqs[3], "call_img_3"); tr == nil || len(tr.ImageData) != 0 {
		t.Fatal("the 19th image did not evict the next oldest (call_img_3)")
	}
	if got := imageCapHistoryToolImages(sess); got != 19 {
		t.Fatalf("transcript tool images = %d, want 19", got)
	}
}

// TestProviderImageCapCountsUserImages pins that user image parts consume the
// same per-request budget, so 2 user images plus 15 tool images over a 16-image
// cap evicts exactly one tool-result image.
func TestProviderImageCapCountsUserImages(t *testing.T) {
	t.Parallel()
	sess, adapter, _ := newImageCapSession(t, imageCapLimitFault(16))
	png := agenttest.PNG(t)
	sess.appendTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "two pictures"},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}},
	}})
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 15))

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want the rejection and its same-round retry", len(reqs))
	}
	if total, user, tool := imageCapRequest(reqs[0]); total != 17 || user != 2 || len(tool) != 15 {
		t.Fatalf("first request = %d images (%d user, %d tool), want 17 (2 user, 15 tool)", total, user, len(tool))
	}
	total, user, ids := imageCapRequest(reqs[1])
	if total != 16 || user != 2 || strings.Join(ids, ",") != imageCapIDs(2, 15) {
		t.Fatalf("retry = %d images (%d user) %v, want 16 total, 2 user, tool calls 2..15", total, user, ids)
	}
	if got := imageCapHistoryToolImages(sess); got != 15 {
		t.Fatalf("transcript tool images = %d, want 15", got)
	}
}

// TestProviderImageCapRecoveryWithoutNumberDropsOldestHalf pins that a
// rejection stating no cap still converges, by dropping half of the
// tool-result images.
func TestProviderImageCapRecoveryWithoutNumberDropsOldestHalf(t *testing.T) {
	t.Parallel()
	sess, adapter, profile := newImageCapSession(t, imageCapFault(16, func(int) string {
		return "too many images"
	}))
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want the rejection and its same-round retry", len(reqs))
	}
	total, _, ids := imageCapRequest(reqs[1])
	if total != 9 || strings.Join(ids, ",") != imageCapIDs(10, 18) {
		t.Fatalf("retry = %d images %v, want the newest 9 (calls 10..18)", total, ids)
	}
	if sess.isNativeImageUnsupported(profile) {
		t.Fatal("unnumbered image-count rejection latched nativeImageUnsupported")
	}
}

// TestProviderImageCapRecoveryWithoutToolImagesFailsWithoutRetry pins that
// user-only images cannot be evicted, so the session fails instead of looping.
func TestProviderImageCapRecoveryWithoutToolImagesFailsWithoutRetry(t *testing.T) {
	t.Parallel()
	sess, adapter, profile := newImageCapSession(t, imageCapLimitFault(16))
	png := agenttest.PNG(t)
	m := llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "album"}}}
	for range 18 {
		m.Content = append(m.Content, llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}})
	}
	sess.appendTurn(schema.TurnUserInput, m)

	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "go", nil); err == nil {
		t.Fatal("user-only images over the cap unexpectedly succeeded; there is nothing to evict")
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1 (no eviction retry without tool-result images)", got)
	}
	if sess.isNativeImageUnsupported(profile) {
		t.Fatal("user-only image-count rejection latched nativeImageUnsupported")
	}
}

// A generic request-size error, invalid parameter or auth failure does not
// justify evicting tool-result images.
func TestProviderImageCapRecoveryIgnoresUnrelatedRejections(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		status  int
		message string
	}{
		{name: "invalid parameter", status: 400, message: "invalid parameter: temperature"},
		{name: "authentication", status: 401, message: "invalid api key"},
		{name: "generic payload rejection", status: 413, message: "payload too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, adapter, _ := newImageCapSession(t, func(llm.Request) error {
				return llm.ErrorFromHTTPStatus("anthropic", tc.status, tc.message, nil, nil)
			})
			if tc.status == 413 {
				// Isolate image retries from ordinary context compaction.
				sess.strategy = nil
				sess.contextMgr = nil
			}
			sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

			ctx := t.Context()
			if _, err := sess.ProcessInput(ctx, "go", nil); err == nil {
				t.Fatalf("%v unexpectedly succeeded", tc.message)
			}
			reqs := adapter.Requests()
			if len(reqs) != 1 {
				t.Fatalf("requests = %d, want 1 (unrelated rejection must not trigger image eviction)", len(reqs))
			}
			if _, _, ids := imageCapRequest(reqs[0]); len(ids) != 18 {
				t.Fatalf("rejected tool images = %d, want 18", len(ids))
			}
		})
	}
}

// TestProviderImageCapRecoveryPreservesPendingToolPreview pins that an
// image-cap retry keeps any one-turn uncached tool preview (e.g. a grep result
// from the same tool batch) instead of discarding it down to its compact digest.
func TestProviderImageCapRecoveryPreservesPendingToolPreview(t *testing.T) {
	t.Parallel()
	const previewSentinel = "FULL_GREP_PREVIEW_MATCH_LINE_8685"
	sess, adapter, _ := newImageCapSession(t, imageCapLimitFault(16))
	batch := imageCapToolResults(t, 1, 18)
	batch.Content = append(batch.Content, llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: "call_grep_1",
			Name:       "grep",
			Content:    "compact grep digest",
		},
	})
	sess.appendTurn(schema.TurnToolResults, batch)
	sess.mu.Lock()
	sess.pendingToolPreviews = map[string]string{"call_grep_1": previewSentinel}
	sess.mu.Unlock()

	if _, err := sess.ProcessInput(t.Context(), "go", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (rejection + same-round retry)", len(reqs))
	}
	if total, _, _ := imageCapRequest(reqs[1]); total != 16 {
		t.Fatalf("retry images = %d, want 16", total)
	}
	tr := findToolResult(reqs[1], "call_grep_1")
	if tr == nil {
		t.Fatal("retry missing call_grep_1 result")
	}
	if text, _ := tr.Content.(string); text != previewSentinel {
		t.Fatalf("retry lost pending tool preview: got %q, want %q", text, previewSentinel)
	}
}

// TestProviderImageCapRecoveryWithModelFallbackRetriesPrimaryFirst pins that
// when model_fallbacks is configured and the primary rejects a request for
// carrying too many images, recovery evicts the oldest images and retries the
// primary instead of walking to the fallback model.
func TestProviderImageCapRecoveryWithModelFallbackRetriesPrimaryFirst(t *testing.T) {
	t.Parallel()
	fault := func(req llm.Request) error {
		if total, _, _ := imageCapRequest(req); req.Model == "primary" && total > 16 {
			return llm.ErrorFromHTTPStatus("gw", 400, fmt.Sprintf("too many images: max 16 images per request, got %d", total), nil, nil)
		}
		return nil
	}
	sess, gwAdapter := newImageCapGatewaySession(t, "primary", "backup", map[string]registry.Model{
		"primary": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
		"backup":  {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
	}, fault)
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

	if _, err := sess.ProcessInput(t.Context(), "inspect frames", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := gwAdapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (primary rejection + reduced primary retry)", len(reqs))
	}
	for i, req := range reqs {
		if req.Model != "primary" {
			t.Fatalf("request %d routed to %q, want primary (backup must receive 0 requests)", i, req.Model)
		}
	}
	if total, _, ids := imageCapRequest(reqs[1]); total != 16 || strings.Join(ids, ",") != imageCapIDs(3, 18) {
		t.Fatalf("primary retry = %d images %v, want 16 newest (calls 3..18)", total, ids)
	}
}

// TestProviderImageCapRecoveryFromVisionFallbackAfterTextPrimaryFailure pins
// that when an unavailable text-only primary falls back to a vision fallback
// whose image-cap 400 rejects 18 tool-result images, callModelWithFallback
// returns the rejected fallback request so same-round recovery evicts the two
// oldest images and the retry succeeds on the vision fallback.
func TestProviderImageCapRecoveryFromVisionFallbackAfterTextPrimaryFailure(t *testing.T) {
	t.Parallel()
	fault := func(req llm.Request) error {
		if req.Model == "text-primary" {
			return llm.ErrorFromHTTPStatus("gw", 404, "model temporarily unavailable", nil, nil)
		}
		if total, _, _ := imageCapRequest(req); req.Model == "vision-fallback" && total > 16 {
			return llm.ErrorFromHTTPStatus("gw", 400, fmt.Sprintf("too many images: max 16 images per request, got %d", total), nil, nil)
		}
		return nil
	}
	sess, gwAdapter := newImageCapGatewaySession(t, "text-primary", "vision-fallback", map[string]registry.Model{
		"text-primary":    {Caps: registry.Caps{InputModalities: []string{"text"}}},
		"vision-fallback": {Caps: registry.Caps{InputModalities: []string{"text", "image"}}},
	}, fault)
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 18))

	if _, err := sess.ProcessInput(t.Context(), "inspect frames", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	var fbReqs []llm.Request
	for _, req := range gwAdapter.Requests() {
		if req.Model == "vision-fallback" {
			fbReqs = append(fbReqs, req)
		}
	}
	if len(fbReqs) != 2 {
		t.Fatalf("vision-fallback requests = %d, want 2 (18-image rejection + 16-image retry)", len(fbReqs))
	}
	if total, _, _ := imageCapRequest(fbReqs[0]); total != 18 {
		t.Fatalf("first fallback request images = %d, want 18", total)
	}
	if total, _, ids := imageCapRequest(fbReqs[1]); total != 16 || strings.Join(ids, ",") != imageCapIDs(3, 18) {
		t.Fatalf("retry fallback request = %d images %v, want 16 newest (calls 3..18)", total, ids)
	}
}

func TestImageByteBudgetAcrossTurns(t *testing.T) {
	t.Parallel()
	const used, limit = 31563895, 31457280
	batch := imageCapToolResults(t, 1, 65)
	png := padBytes(batch.Content[0].ToolResult.ImageData, used/65)
	for _, p := range batch.Content {
		p.ToolResult.ImageData = png
	}
	batch.Content[0].ToolResult.ImageData = padBytes(png, len(png)+used%65)
	original := batch.Content[0].ToolResult.Content.(string)
	var dispatched []int
	sess, adapter, _ := newImageCapSession(t, func(req llm.Request) error {
		var n int
		for _, m := range req.Messages {
			for _, p := range m.Content {
				if p.ToolResult != nil {
					n += len(p.ToolResult.ImageData)
				}
				if p.Image != nil {
					n += len(p.Image.Data)
				}
			}
		}
		dispatched = append(dispatched, n)
		if n > limit {
			return imageBudgetRejection(n, limit)
		}
		return nil
	})
	collect := drainEvents(sess)
	sess.appendTurn(schema.TurnToolResults, batch)
	for _, input := range []string{"first", "follow-up", "new image"} {
		if input == "new image" {
			next := imageCapToolResults(t, 66, 66)
			next.Content[0].ToolResult.ImageData = png
			sess.appendTurn(schema.TurnToolResults, next)
			sess.appendTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
				{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}},
			}})
		}
		if _, err := sess.ProcessInput(t.Context(), input, nil); err != nil {
			t.Fatalf("%s: %v; image bytes dispatched: %v", input, err, dispatched)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 4 || dispatched[0] != used {
		t.Fatalf("dispatched bytes = %v, want one rejection at %d, one retry and two fitting follow-ups", dispatched, used)
	}
	for i, want := range []string{imageCapIDs(1, 65), imageCapIDs(2, 65), imageCapIDs(2, 65), imageCapIDs(4, 66)} {
		_, users, ids := imageCapRequest(reqs[i])
		if strings.Join(ids, ",") != want || (i == 3 && users != 1) {
			t.Fatalf("request %d: user images %d, tool images %v, want %s", i, users, ids, want)
		}
	}
	if got := imageCapHistoryToolImages(sess); got != 66 {
		t.Fatalf("history has %d tool images, want 66", got)
	}
	for _, req := range reqs[1:] {
		tr := findToolResult(req, "call_img_1")
		if tr == nil || len(tr.ImageData) != 0 || tr.ImageMediaType != "" {
			t.Fatal("request lost the result or retained its image")
		}
		text, ok := tr.Content.(string)
		if !ok || !strings.HasPrefix(text, original) || len(text) == len(original) {
			t.Fatal("model did not receive the original result text with an omission note")
		}
	}
	sess.Close()
	if warnings := warningEvents(collect()); len(warnings) != 1 || warnings[0].Code != "image_byte_budget" {
		t.Fatalf("want one recovery notice, got %+v", warnings)
	}
}

func TestImageByteBudgetRemembersOnlyThisTarget(t *testing.T) {
	t.Parallel()
	primary := newAnthropicProfile("claude-opus-4-6")
	const backup = "claude-opus-4-5"
	unavailable := false
	fault := func(req llm.Request) error {
		if req.Model == backup {
			return nil
		}
		if unavailable {
			return llm.ErrorFromHTTPStatus(req.Provider, 404, "model unavailable", nil, nil)
		}
		// All 65 local images fit. The provider's normalized total doesn't.
		if n, _, _ := imageCapRequest(req); n > 64 {
			return imageBudgetRejection(10001, 10000)
		}
		return nil
	}
	adapter := newAnthropicImageAdapter(primary, fault, func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	sess := newSession(t, withProfile(primary), withAdapter(adapter), withConfig(SessionConfig{
		MaxToolRoundsPerInput: 1, ModelFallbacks: []string{backup},
	}))
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 65))
	for i := range 3 {
		unavailable = i == 2
		if _, err := sess.ProcessInput(t.Context(), "continue", nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 5 || reqs[4].Model != backup {
		t.Fatalf("got %d calls, want one recovery, a follow-up and one fallback", len(reqs))
	}
	for i, want := range []int{65, 64, 64, 64, 65} {
		if n, _, _ := imageCapRequest(reqs[i]); n != want {
			t.Fatalf("%s request %d sent %d images, want %d", reqs[i].Model, i, n, want)
		}
	}
}

func TestImageByteBudgetGrowingBatch(t *testing.T) {
	t.Parallel()
	// The endpoint expands the user image and compresses the tool PNGs.
	// Each newly appended image fits locally but displaces one older image.
	var counts []int
	sess, adapter, _ := newImageCapSession(t, func(req llm.Request) error {
		_, users, ids := imageCapRequest(req)
		counts = append(counts, len(ids))
		if used := users*500000 + len(ids)*100; used > 506400 {
			return imageBudgetRejection(used, 506400)
		}
		return nil
	})
	png := padBytes(agenttest.PNG(t), 4096)
	sess.appendTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png, MediaType: "image/png"}},
	}})
	first := 1
	for last := 65; last <= 68; last++ {
		batch := imageCapToolResults(t, first, last)
		for _, p := range batch.Content {
			p.ToolResult.ImageData = png
		}
		sess.appendTurn(schema.TurnToolResults, batch)
		if _, err := sess.ProcessInput(t.Context(), "inspect", nil); err != nil {
			t.Fatalf("batch through %d: %v; tool images sent %v", last, err, counts)
		}
		reqs := adapter.Requests()
		_, users, ids := imageCapRequest(reqs[len(reqs)-1])
		if users != 1 || strings.Join(ids, ",") != imageCapIDs(last-63, last) {
			t.Fatalf("batch through %d: user images %d, tools %v", last, users, ids)
		}
		first = last + 1
	}
	for _, count := range counts {
		if count > 65 {
			t.Fatalf("previously omitted images returned: %v", counts)
		}
	}
}

func TestImageByteBudgetBeforeTokenAdmission(t *testing.T) {
	t.Parallel()
	const measured, nearLimit = 18000, 30000
	png := task4LargePNG()
	profile := newAnthropicProfile("claude-opus-4-6")
	row := profile.Resolved()
	row.Caps.MaxInputTokens = new(32000)
	fault := func(req llm.Request) error {
		if n, _, _ := imageCapRequest(req); n > 2 {
			return imageBudgetRejection(n*len(png), 2*len(png))
		}
		return nil
	}
	responder := func(req llm.Request) llm.Response {
		resp := agenttest.FinalResponse("ok")
		resp.Usage.InputTokens = measured
		if findToolResult(req, "call_img_40") != nil {
			resp.Usage.InputTokens = nearLimit
		}
		return resp
	}
	adapter := newAnthropicImageAdapter(profile, fault, responder)
	sess := newSession(t, withProfile(profile.WithResolved(row)), withAdapter(adapter), withConfig(SessionConfig{MaxToolRoundsPerInput: 1}))
	if _, err := sess.ProcessInput(t.Context(), "start", nil); err != nil {
		t.Fatal(err)
	}
	for _, batch := range []llm.Message{imageCapToolResults(t, 1, 9), imageCapToolResults(t, 10, 40)} {
		for _, part := range batch.Content {
			part.ToolResult.ImageData = png
		}
		sess.appendTurn(schema.TurnToolResults, batch)
		if _, err := sess.ProcessInput(t.Context(), "inspect", nil); err != nil {
			t.Fatalf("batch size %d: %v", len(batch.Content), err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 4 {
		t.Fatalf("sent %d requests, want a measured turn, one rejection, a retry and a fitting request", len(reqs))
	}
	if retry, rejected := reqs[2].FullHistoryInputTokensEstimate, reqs[1].FullHistoryInputTokensEstimate; retry <= measured || retry >= rejected {
		t.Fatalf("retry must charge the measured prefix and smaller tail: prefix=%d, rejected=%d, retry=%d", measured, rejected, retry)
	}
	if _, _, ids := imageCapRequest(reqs[3]); strings.Join(ids, ",") != imageCapIDs(39, 40) {
		t.Fatalf("admitted images %v, want 39 and 40", ids)
	}
	if got := reqs[3].FullHistoryInputTokensEstimate; got <= measured || got > *row.Caps.MaxInputTokens {
		t.Fatalf("full estimate %d must include the measured prefix and fit the input limit", got)
	}
	// A new screenshot replaces one already included in the provider count.
	// There is room for the added text, but not a third screenshot.
	next := imageCapToolResults(t, 41, 41)
	next.Content[0].ToolResult.ImageData = png
	sess.appendTurn(schema.TurnToolResults, next)
	for _, input := range []string{"inspect", "continue"} {
		if _, err := sess.ProcessInput(t.Context(), input, nil); err != nil {
			t.Fatal(err)
		}
	}
	reqs = adapter.Requests()
	if len(reqs) != 6 {
		t.Fatalf("sent %d requests, want one per follow-up", len(reqs))
	}
	for _, req := range reqs[4:] {
		if _, _, ids := imageCapRequest(req); strings.Join(ids, ",") != imageCapIDs(40, 41) || req.FullHistoryInputTokensEstimate <= nearLimit {
			t.Fatalf("images %v, estimate %d: expected 40 and 41 with the measured prefix and added text", ids, req.FullHistoryInputTokensEstimate)
		}
	}
}

func TestImageByteBudgetTerminalFallback(t *testing.T) {
	t.Parallel()
	primary := newAnthropicProfile("claude-opus-4-6")
	const backup = "claude-opus-4-5"
	const used, limit = 31563895, 31457280
	fault := func(req llm.Request) error {
		if req.Model == backup {
			return imageBudgetRejection(used, limit)
		}
		return llm.ErrorFromHTTPStatus(req.Provider, 404, "model unavailable", nil, nil)
	}
	adapter := newAnthropicImageAdapter(primary, fault, nil)
	sess := newSession(t, withProfile(primary), withAdapter(adapter), withConfig(SessionConfig{ModelFallbacks: []string{backup}}))
	batch := imageCapToolResults(t, 1, 1)
	batch.Content = append(batch.Content, documentToolResultMessage("pdf").Content...)
	sess.appendTurn(schema.TurnToolResults, batch)
	_, err := sess.ProcessInput(t.Context(), "inspect", nil)
	if got, maxBytes, ok := model.ImageByteRejection(err); !ok || got != used || maxBytes != limit {
		t.Fatalf("want the fallback's image budget rejection, got %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 || reqs[0].Model != primary.Model() || reqs[1].Model != backup {
		t.Fatalf("got %d requests, want one primary and one fallback", len(reqs))
	}
	if n, _, _ := imageCapRequest(reqs[1]); n != 1 || !docRejectionHasDocument(reqs[1]) || !sessionHistoryHasDocument(sess) {
		t.Fatal("fallback must preserve the newest tool image and the unrelated document")
	}
}

func TestImageByteBudgetStopsAfterThreeSmallerRetries(t *testing.T) {
	t.Parallel()
	sess, adapter, _ := newImageCapSession(t, func(llm.Request) error {
		return imageBudgetRejection(10001, 10000)
	})
	sess.appendTurn(schema.TurnToolResults, imageCapToolResults(t, 1, 8))
	_, err := sess.ProcessInput(t.Context(), "inspect", nil)
	if e, ok := errors.AsType[llm.Error](err); !ok || e.StatusCode() != 413 {
		t.Fatalf("want the provider's terminal rejection, got %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want initial plus three smaller attempts", len(reqs))
	}
	for i, req := range reqs {
		if _, _, ids := imageCapRequest(req); strings.Join(ids, ",") != imageCapIDs(i+1, 8) {
			t.Fatalf("request %d sent %v", i, ids)
		}
	}
}

// These journeys catch lost response warnings, repair leaking into durable input,
// duplicate tool execution, and repair-only 413s bypassing configured fallback.
func TestProviderImageRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		profile     string
		expanded413 bool
		wantWarning bool
	}{
		{name: "managed", profile: "p3"},
		{name: "unmanaged", profile: "malformed", wantWarning: true},
		{name: "unsupported", profile: "unsupported", wantWarning: true},
		{name: "expanded413", expanded413: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var profileBytes []byte
			switch tc.profile {
			case "p3", "unsupported":
				var err error
				profileBytes, err = os.ReadFile("../llm/internal/imagerepair/testdata/p3.icc")
				if err != nil {
					t.Fatal(err)
				}
				if tc.profile == "unsupported" {
					copy(profileBytes[12:16], "prtr") // Valid ICC class outside the input/display subset.
				}
			case "malformed":
				profileBytes = []byte("synthetic-invalid-icc")
			}
			original, untagged := providerRecoveryJPEG(t, profileBytes)
			originalHash := sha256.Sum256(original)
			input := ImageAttachment{Name: "synthetic.jpg", MediaType: "image/jpeg", Data: original}
			dir := t.TempDir()
			var mu sync.Mutex
			var requests []map[string]any
			toolRequest := 2
			if tc.expanded413 {
				toolRequest = 3
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/models" {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"object":"list","data":[{"id":"primary","object":"model"},{"id":"fallback","object":"model"}]}`)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" {
					t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				requests = append(requests, body)
				n := len(requests)
				mu.Unlock()
				if n == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"message":"Image normalization failed","type":"invalid_request_error"}}`)
					return
				}
				if n == 2 && tc.expanded413 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					fmt.Fprint(w, `{"error":{"message":"request too large","type":"invalid_request_error"}}`)
					return
				}
				switch n {
				case toolRequest:
					providerRecoveryToolStream(t, w, body["model"].(string), "effect-call", "image_effect", `{"value":"input-sentinel"}`)
				case toolRequest + 1, toolRequest + 2:
					providerRecoveryToolStream(t, w, body["model"].(string), fmt.Sprintf("done-%d", n), "communicate", `{"content":"output-sentinel","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`)
				default:
					t.Errorf("unexpected request number %d", n)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			t.Cleanup(srv.Close)
			client := registryClientAt(t, dir, map[string]registry.Provider{"image-test": {
				Base: "openai-compatible", APIKey: "test",
				Transport: registry.Transport{BaseURL: srv.URL},
			}}, []string{"image-test"})
			profile := resolveClientProfile(t, client, "image-test/primary")
			cfg := SessionConfig{StateDir: dir}
			if tc.expanded413 {
				cfg.ModelFallbacks = []string{"fallback"}
			}
			sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(dir), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(sess.Close)
			var toolInputs []any
			sess.registerTool("image_effect", "Record a synthetic image result", map[string]any{
				"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}, "required": []string{"value"},
			}, func(_ context.Context, value any) (any, error) {
				toolInputs = append(toolInputs, value)
				return map[string]any{"result": "effect-sentinel"}, nil
			})
			collect := drainEvents(sess)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "user-sentinel", []ImageAttachment{input}); err != nil {
				t.Fatal(err)
			}
			meta, path := sess.Meta(), sess.TranscriptPath()
			// The attachment lands under the session scratch, which a disposable
			// scratch removes at Close; read it while the session is still open.
			storedPath := expectedAttachmentPath(t, sess, input)
			stored, readErr := os.ReadFile(storedPath)
			sess.Close()
			evs := collect()
			if len(toolInputs) != 1 || !reflect.DeepEqual(toolInputs[0], map[string]any{"value": "input-sentinel"}) {
				t.Fatalf("tool effects = %#v, want one original input", toolInputs)
			}
			providerRecoveryHistory(t, sess.history, original)
			_, entries, skipped, err := transcriptview.ReadTranscript(context.Background(), path, "")
			if err != nil || skipped != 0 {
				t.Fatalf("transcript read: skipped=%d err=%v", skipped, err)
			}
			completions, communications := 0, 0
			for _, entry := range entries {
				if entry.Turn.Completion != nil {
					completions++
					if entry.Turn.Completion.Status != schema.TurnCompleted {
						t.Errorf("completion status = %s", entry.Turn.Completion.Status)
					}
				}
				if entry.Turn.Communicate != nil {
					communications++
					if !entry.Turn.Communicate.EndTurn || entry.Turn.Communicate.Message != "output-sentinel" {
						t.Errorf("communicate = %+v", entry.Turn.Communicate)
					}
				}
			}
			if completions != 1 || communications != 1 {
				t.Errorf("durable completions/communications = %d/%d, want 1/1", completions, communications)
			}
			providerRecoveryHistory(t, ResumeHistory(entries), original)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !bytes.Equal(stored, original) || sha256.Sum256(stored) != originalHash || sha256.Sum256(input.Data) != originalHash {
				t.Fatal("original attachment bytes/hash changed")
			}
			var warnings []events.WarningData
			userEvents := 0
			for _, ev := range evs {
				switch ev.Kind {
				case events.EventError, events.EventContextCompaction:
					t.Errorf("unexpected failure or compaction event: %s", ev.Kind)
				case events.EventUserInput:
					userEvents++
				}
				if w, ok := ev.Data.(events.WarningData); ok && w.Code == llm.WarningCodeImageColorUnmanaged {
					warnings = append(warnings, w)
				}
			}
			if userEvents != 1 {
				t.Errorf("user input events = %d, want 1", userEvents)
			}
			wantWarnings := 0
			if tc.wantWarning {
				wantWarnings = 1
			}
			if len(warnings) != wantWarnings {
				t.Errorf("image_color_unmanaged diagnostics = %d, want %d", len(warnings), wantWarnings)
			}
			for _, w := range warnings {
				if w.Source != string(diagnostic.SourceProvider) {
					t.Errorf("warning source = %q", w.Source)
				}
			}

			restored, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
				StateDir: dir, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			restoredCollect := drainEvents(restored)
			defer func() { restored.Close(); restoredCollect() }()
			providerRecoveryHistory(t, restored.history, original)
			if _, err := restored.ProcessInput(ctx, "restore-sentinel", nil); err != nil {
				t.Fatal(err)
			}

			mu.Lock()
			bodies := append([]map[string]any(nil), requests...)
			mu.Unlock()
			if len(bodies) != toolRequest+2 {
				t.Fatalf("requests = %d, want %d", len(bodies), toolRequest+2)
			}
			for i, body := range bodies {
				wantModel := "primary"
				if tc.expanded413 && i == 2 {
					wantModel = "fallback"
				}
				if body["model"] != wantModel {
					t.Errorf("request %d model = %v, want %s", i+1, body["model"], wantModel)
				}
				mime, data, _, _ := providerRecoveryImage(t, body)
				wantMIME := "image/jpeg"
				if i == 1 && !tc.wantWarning {
					wantMIME = "image/png"
				}
				if mime != wantMIME {
					t.Errorf("request %d MIME = %s, want %s", i+1, mime, wantMIME)
				}
				if i != 1 && !bytes.Equal(data, original) {
					t.Errorf("request %d lost original JPEG", i+1)
				}
			}
			_, repaired, parts, imageIndex := providerRecoveryImage(t, bodies[1])
			if tc.wantWarning {
				if !bytes.Equal(repaired, untagged) {
					t.Error("unmanaged recovery changed bytes outside ICC")
				}
				_, _, originalParts, originalIndex := providerRecoveryImage(t, bodies[0])
				if len(parts) != len(originalParts)+1 || imageIndex != originalIndex+1 || parts[imageIndex-1].(map[string]any)["type"] != "text" {
					t.Fatal("unmanaged image has no adjacent text caveat")
				}
			} else {
				decoded, err := png.Decode(bytes.NewReader(repaired))
				if err != nil {
					t.Fatal(err)
				}
				if decoded.Bounds() != image.Rect(0, 0, 64, 64) {
					t.Errorf("repaired bounds = %v", decoded.Bounds())
				}
				if tc.expanded413 && len(repaired) <= len(original) {
					t.Fatal("fixture did not expand")
				}
			}
			// After removing precisely the permitted image/caveat changes, every
			// request field (including text, tools and options) must be identical.
			providerRecoveryNormalizeImage(t, bodies[1], bodies[0], tc.wantWarning)
			if !reflect.DeepEqual(bodies[0], bodies[1]) {
				t.Error("repair changed non-image request content")
			}
			providerRecoveryToolResult(t, bodies[toolRequest])
			providerRecoveryToolResult(t, bodies[toolRequest+1])
		})
	}
}

func providerRecoveryJPEG(t *testing.T, profile []byte) (original, untagged []byte) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	var seed uint32 = 19
	for i := range img.Pix {
		seed = seed*1664525 + 1013904223
		img.Pix[i] = byte(seed >> 24)
		if i%4 == 3 {
			img.Pix[i] = 255
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	untagged = bytes.Clone(buf.Bytes())
	original = bytes.Clone(untagged)
	if profile != nil {
		payload := append([]byte("ICC_PROFILE\x00\x01\x01"), profile...)
		segment := []byte{0xff, 0xe2, 0, 0}
		binary.BigEndian.PutUint16(segment[2:], uint16(len(payload)+2))
		original = append(append(append(bytes.Clone(untagged[:2]), segment...), payload...), untagged[2:]...)
	}
	return original, untagged
}

func providerRecoveryToolStream(t *testing.T, w http.ResponseWriter, model, id, name, args string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	payload := map[string]any{"id": "completion-sentinel", "object": "chat.completion.chunk", "model": model, "choices": []any{
		map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "tool_calls": []any{
			map[string]any{"index": 0, "id": id, "type": "function", "function": map[string]any{"name": name, "arguments": args}},
		}}, "finish_reason": "tool_calls"},
	}}
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", mustJSON(t, payload))
}

func providerRecoveryImage(t *testing.T, body map[string]any) (string, []byte, []any, int) {
	t.Helper()
	var found []any
	index := -1
	for _, raw := range body["messages"].([]any) {
		msg := raw.(map[string]any)
		parts, _ := msg["content"].([]any)
		for i, rawPart := range parts {
			part := rawPart.(map[string]any)
			if part["type"] == "image_url" {
				if index >= 0 {
					t.Fatal("duplicate image in request")
				}
				found, index = parts, i
			}
		}
	}
	if index < 0 {
		t.Fatal("request lost image")
	}
	uri := found[index].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	header, encoded, ok := strings.Cut(uri, ";base64,")
	if !ok {
		t.Fatal("image is not inline base64")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimPrefix(header, "data:"), data, found, index
}

func providerRecoveryNormalizeImage(t *testing.T, repaired, original map[string]any, caveat bool) {
	t.Helper()
	_, _, sourceParts, sourceIndex := providerRecoveryImage(t, original)
	for _, raw := range repaired["messages"].([]any) {
		msg := raw.(map[string]any)
		parts, _ := msg["content"].([]any)
		for i, rawPart := range parts {
			if rawPart.(map[string]any)["type"] != "image_url" {
				continue
			}
			sourceURL := sourceParts[sourceIndex].(map[string]any)["image_url"].(map[string]any)["url"]
			rawPart.(map[string]any)["image_url"].(map[string]any)["url"] = sourceURL
			if caveat {
				msg["content"] = append(parts[:i-1:i-1], parts[i:]...)
			}
			return
		}
	}
}

func providerRecoveryHistory(t *testing.T, history []schema.Turn, original []byte) {
	t.Helper()
	users, images, effects := 0, 0, 0
	for _, turn := range history {
		switch turn.Kind {
		case schema.TurnUserInput:
			users++
			if len(turn.Message.Content) == 0 || turn.Message.Content[0].Kind != llm.ContentText || turn.Message.Content[0].Text != "user-sentinel" {
				t.Error("original user text changed")
			}
		case schema.TurnFailure, schema.TurnCheckpoint, schema.TurnSummary:
			t.Errorf("unexpected history kind %s", turn.Kind)
		}
		for _, part := range turn.Message.Content {
			if part.Kind == llm.ContentImage {
				images++
				if part.Image.MediaType != "image/jpeg" || !bytes.Equal(part.Image.Data, original) {
					t.Error("history image changed")
				}
			}
			if part.ToolResult != nil && part.ToolResult.ToolCallID == "effect-call" {
				effects++
				if part.ToolResult.IsError {
					t.Error("tool result failed")
				}
			}
		}
	}
	if users != 1 || images != 1 || effects != 1 {
		t.Errorf("history users/images/effects = %d/%d/%d, want 1/1/1", users, images, effects)
	}
	call, ok := findToolCallInHistory(history, "effect-call")
	if !ok || call.Name != "image_effect" {
		t.Fatal("history lost original tool call")
	}
	var arguments map[string]any
	if err := json.Unmarshal(call.Arguments, &arguments); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(arguments, map[string]any{"value": "input-sentinel"}) {
		t.Errorf("history tool arguments = %#v", arguments)
	}
}

func providerRecoveryToolResult(t *testing.T, body map[string]any) {
	t.Helper()
	count := 0
	for _, raw := range body["messages"].([]any) {
		msg := raw.(map[string]any)
		if msg["role"] != "tool" || msg["tool_call_id"] != "effect-call" {
			continue
		}
		count++
		var result map[string]any
		content, _ := msg["content"].(string)
		if err := json.Unmarshal([]byte(content), &result); err != nil {
			t.Fatal(err)
		}
		if result["result"] != "effect-sentinel" {
			t.Errorf("tool result = %#v", result)
		}
	}
	if count != 1 {
		t.Errorf("tool results on wire = %d, want 1", count)
	}
}

// Tests pinning attachment storage policy: generic attachments keep their
// original names, and the uploads directory and its entries follow the
// no-follow, mode and sweep contracts.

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

	processImageInput(t, sess, "look at this", img)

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

	processImageInput(t, sess, "look at this", img)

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

	processImageInput(t, sess, "look at this", img)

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

	processPNGInput(t, sess, "look at this", "shot.png")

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

	processPNGInput(t, sess, "look at this", "shot.png")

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
