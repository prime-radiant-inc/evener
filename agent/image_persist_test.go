package agent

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

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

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
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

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
	if _, err := sess.ProcessInput(context.Background(), "same shot again", []ImageAttachment{img}); err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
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

			if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}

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
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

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
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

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
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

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

	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}
	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput with unwritable uploads dir: %v", err)
	}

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

	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput with blocked attachment file: %v", err)
	}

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
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}
	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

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
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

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
	png := agenttest.PNG(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}
	if _, err := sess.ProcessInput(context.Background(), "look at this picture", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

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
