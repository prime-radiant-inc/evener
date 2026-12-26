package agent

// Tests pinning the pasted-image persistence contract: when the session
// accepts user input carrying image attachments, each image's bytes are
// materialized under the session scratch's uploads directory at the sanitized
// original name, and the user message gains a <system-notification> part
// naming that path so the model can re-read the file later (read_file routes
// image bytes back into context). Sessions without a state directory, or whose
// uploads directory cannot be written, keep today's behavior: the image rides
// the message inline and no path is announced.
//
// Assertions are structural: the exact on-disk path (a machine contract:
// stable across retries, deduplicating identical bytes), the file's bytes,
// file modes, and the presence of the system-notification tag around the path.
// The natural-language sentence inside the tag is prompt prose and is never
// pinned.

import (
	"bytes"
	"context"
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
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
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
	return filepath.Join(sessionScratchDir(t, sess), uploadsSubdir)
}

// expectedAttachmentPath derives the contract path for an attachment: the
// sanitized stored name under <scratchDir>/uploads/.
func expectedAttachmentPath(t *testing.T, sess *Session, img ImageAttachment) string {
	t.Helper()
	stored := inlineImageStoredName(img.Name, img.MediaType, img.Data)
	return filepath.Join(expectedUploadsDir(t, sess), sanitizeAttachmentFilename(stored, img.MediaType))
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
	return sess.hydrateCapturedTurnsBestEffort(out)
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
	// TRIPWIRE: the matching warning is emitted synchronously during the
	// turn, so the receives are the await; 30s only fires on a hang.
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

// TestProcessInput_PersistsImageAttachmentToDisk pins the core contract:
// an accepted image-bearing user turn writes the exact bytes to the sanitized
// path under the session scratch's uploads directory, the user message carries
// a system-notification part containing that path, and re-pasting the same
// bytes reuses the same path instead of accumulating duplicates.
func TestProcessInput_PersistsImageAttachmentToDisk(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newImagePersistenceSession(t, stateDir, replyStep("first reply"), replyStep("second reply"))
	png := validPNGFixture(t)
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
			jpeg := validJPEGFixture(t)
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

// TestInlineImageStoredName pins the naming decision itself, including the
// degenerate names the end-to-end test does not carry.
func TestInlineImageStoredName(t *testing.T) {
	t.Parallel()
	jpeg := validJPEGFixture(t)
	png := validPNGFixture(t)
	cases := []struct {
		label     string
		origName  string
		mediaType string
		data      []byte
		want      string
	}{
		{label: "re-encoded name takes the encoded extension", origName: "shot.png", mediaType: "image/jpeg", data: jpeg, want: "shot.jpg"},
		{label: "agreeing extension is kept", origName: "photo.jpeg", mediaType: "image/jpeg", data: jpeg, want: "photo.jpeg"},
		{label: "name without an extension gains one", origName: "screenshot", mediaType: "image/jpeg", data: jpeg, want: "screenshot.jpg"},
		{label: "all-extension name that agrees is kept", origName: ".png", mediaType: "image/png", data: png, want: ".png"},
		{label: "all-extension name that disagrees falls back", origName: ".png", mediaType: "image/jpeg", data: jpeg, want: "attachment.jpg"},
		{label: "no name falls back", origName: "", mediaType: "image/jpeg", data: jpeg, want: "attachment.jpg"},
		{label: "undeclared type follows the bytes", origName: "shot.png", data: jpeg, want: "shot.jpg"},
		{label: "opaque bytes keep the original name", origName: "notes.bin", mediaType: "application/octet-stream", data: []byte("plain text"), want: "notes.bin"},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			if got := inlineImageStoredName(tc.origName, tc.mediaType, tc.data); got != tc.want {
				t.Errorf("inlineImageStoredName(%q, %q) = %q, want %q", tc.origName, tc.mediaType, got, tc.want)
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

	png := validPNGFixture(t)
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
	png := validPNGFixture(t)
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
	png := validPNGFixture(t)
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
	png := validPNGFixture(t)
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

	png := validPNGFixture(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}
	if _, err := sess.ProcessInput(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput with unwritable uploads dir: %v", err)
	}

	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if !hasImagePart(turn.Message) {
		t.Fatalf("user turn lost its ContentImage part: %+v", turn.Message.Content)
	}
	if _, ok := findSystemNotificationPart(turn.Message); ok {
		t.Errorf("turn announced a stored path despite the failed write: %+v", turn.Message.Content)
	}
	awaitWarningNaming(t, warnCh, wantDir)
}

// TestProcessInput_BlockedAttachmentFile_DegradesWithoutAnnotation pins the
// per-file failure branch: when both the sanitized name and its SHA fallback
// already hold non-files, that one attachment stays unannounced (and
// unpersisted) while the turn still succeeds, and the warning names the
// attachment.
func TestProcessInput_BlockedAttachmentFile_DegradesWithoutAnnotation(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	png := validPNGFixture(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	uploadsDir := expectedUploadsDir(t, sess)
	if err := os.MkdirAll(uploadsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll uploads: %v", err)
	}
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

	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if !hasImagePart(turn.Message) {
		t.Fatalf("user turn lost its ContentImage part: %+v", turn.Message.Content)
	}
	if _, ok := findSystemNotificationPart(turn.Message); ok {
		t.Errorf("turn announced a stored path despite the failed write: %+v", turn.Message.Content)
	}
	awaitWarningNaming(t, warnCh, "shot.png")
}

// TestEnqueueWithImages_DrainPersistsAttachment pins the queue path: an
// image enqueued during an active turn persists when the queue drains as
// the next user turn.
func TestEnqueueWithImages_DrainPersistsAttachment(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newImagePersistenceSession(t, stateDir, replyStep("first reply"), replyStep("second reply"))
	png := validPNGFixture(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "queued.png"}

	if err := sess.EnqueueWithImages(context.Background(), "look at this", []ImageAttachment{img}); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}
	// TRIPWIRE: scripted in-process adapter, no real I/O; 30s only fires on
	// a genuine hang.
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
	png := validPNGFixture(t)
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
	png := validPNGFixture(t)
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

// TestProcessInput_SymlinkedAttachmentPath_NotFollowed pins the write half of
// the storage contract: a symlink planted at the sanitized attachment name must
// not be followed or replaced — the canary it points at survives untouched,
// and the bytes land at the SHA fallback, which the note announces.
func TestProcessInput_SymlinkedAttachmentPath_NotFollowed(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	png := validPNGFixture(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	uploadsDir := expectedUploadsDir(t, sess)
	if err := os.MkdirAll(uploadsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll uploads: %v", err)
	}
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
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	png := validPNGFixture(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	uploadsDir := expectedUploadsDir(t, sess)
	if err := os.MkdirAll(uploadsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll uploads: %v", err)
	}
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

	png := validPNGFixture(t)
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

// TestLiveActivitySessionLabelExcludesMachineryNote pins the label surface
// of the announcement contract: the live-activity label derives its prompt
// from the first user turn, which for an image paste carries the machinery
// note naming the stored path — the label must carry the user's prose, not
// the note, the same rule reloaded bubbles, fork prefill, and metadata
// already follow.
func TestLiveActivitySessionLabelExcludesMachineryNote(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	png := validPNGFixture(t)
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
	png := validPNGFixture(t)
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
	png := validPNGFixture(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}
	if _, err := sess.ProcessInput(context.Background(), "look at this picture", []ImageAttachment{img}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got, want := sess.extractOriginalPrompt(), "look at this picture"; got != want {
		t.Fatalf("extractOriginalPrompt()=%q, want %q (the machinery note must not reach session metadata)", got, want)
	}
}

// TestProcessInput_SameBytesSymlink_NotReused pins the dedupe half of the
// refusal: a symlink at the sanitized name whose target holds the SAME bytes
// must not satisfy the dedupe compare — the existing entry is not a regular
// file, so the bytes land at the SHA fallback instead of announcing the
// symlinked path as the attachment's storage.
func TestProcessInput_SameBytesSymlink_NotReused(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	png := validPNGFixture(t)
	img := ImageAttachment{MediaType: "image/png", Data: png, Name: "shot.png"}

	uploadsDir := expectedUploadsDir(t, sess)
	if err := os.MkdirAll(uploadsDir, 0o700); err != nil {
		t.Fatalf("MkdirAll uploads: %v", err)
	}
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

// TestProcessInput_PlantedUploadsDirSymlink_Refused pins the store's
// directory leaf to the same no-follow guarantee the attachment files have:
// the uploads directory itself must be a real directory, so a symlink planted
// at that path is refused instead of having bytes written through it.
func TestProcessInput_PlantedUploadsDirSymlink_Refused(t *testing.T) {
	t.Parallel()
	sess := newImagePersistenceSession(t, t.TempDir(), replyStep("reply"))
	scratch := sessionScratchDir(t, sess)
	wantDir := filepath.Join(scratch, uploadsSubdir)
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o777); err != nil {
		t.Fatalf("Chmod outside: %v", err)
	}
	if err := os.Symlink(outside, wantDir); err != nil {
		t.Fatalf("plant uploads-dir symlink: %v", err)
	}
	warnCh := collectWarnings(sess)

	png := validPNGFixture(t)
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
	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if !hasImagePart(turn.Message) {
		t.Error("image must still ride the turn inline")
	}
	if _, ok := findSystemNotificationPart(turn.Message); ok {
		t.Errorf("a refused uploads dir must not yield an announced path: %+v", turn.Message.Content)
	}
	awaitWarningNaming(t, warnCh, "uploads")
}
