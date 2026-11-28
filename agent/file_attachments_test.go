package agent

// Tests pinning the composer file-attachment manifest: the model must be able
// to pair the user's "attached file N" prose with the materialized upload, its
// MIME type, its exact byte size, and the absolute scratch path it can read
// with read_file. Assertions are structural (paths, markers, names, media
// types, byte counts, tool output, transcript bytes); the manifest's
// natural-language framing is prose and is never pinned.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// newFileAttachmentSession builds a session over a resolved restricted-sandbox
// environment, with the scripted adapter returned so a test can inspect the
// model requests. It mirrors newSandboxedImagePersistenceSession, which hides
// the adapter.
func newFileAttachmentSession(t *testing.T, stateDir string, policy sandbox.SandboxPolicy, steps ...func(req llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("openai", steps...)
	c := llm.NewClient()
	c.Register(adapter)
	worktree := t.TempDir()
	net := true
	policy.Network = &net
	rp, err := sandbox.Resolve(policy, sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}, worktree)
	if err != nil {
		t.Fatalf("sandbox.Resolve: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(worktree)
	env.Sandbox = &rp
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	namerClient := llm.NewClient()
	namerClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"name":""}`)}
	}})
	updateSessionTestConfig(sess, func(cfg *testConfig) { cfg.namerClient = namerClient })
	return sess, adapter
}

// collectEvents registers the session's lossless consumer, returning the
// collected events once the drain has finished.
func recordAttachmentEvents(t *testing.T, sess *Session) func() []events.SessionEvent {
	t.Helper()
	var mu sync.Mutex
	var seen []events.SessionEvent
	drained := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		mu.Lock()
		seen = append(seen, ev)
		mu.Unlock()
	}, func() { close(drained) })
	return func() []events.SessionEvent {
		sess.Close()
		<-drained
		mu.Lock()
		defer mu.Unlock()
		return append([]events.SessionEvent(nil), seen...)
	}
}

func readFileToolCall(id, path string) llm.Response {
	return agenttest.ToolCallResponse(llm.ToolCallData{
		ID:        id,
		Name:      "read_file",
		Arguments: []byte(`{"file_path":` + strconvQuote(path) + `}`),
	})
}

func firstUserInputEvent(t *testing.T, seen []events.SessionEvent) (events.UserInputData, bool) {
	t.Helper()
	for _, ev := range seen {
		if ev.Kind != events.EventUserInput {
			continue
		}
		if data, ok := ev.Data.(events.UserInputData); ok {
			return data, true
		}
	}
	return events.UserInputData{}, false
}

func firstSteeringInjectedEvent(t *testing.T, seen []events.SessionEvent) (events.SteeringInjectedData, bool) {
	t.Helper()
	for _, ev := range seen {
		if ev.Kind != events.EventSteeringInjected {
			continue
		}
		if data, ok := ev.Data.(events.SteeringInjectedData); ok {
			return data, true
		}
	}
	return events.SteeringInjectedData{}, false
}

// attachmentManifestOf returns the machinery text part of the request's last
// user message: the manifest the model actually reads.
func attachmentManifestOf(t *testing.T, req llm.Request) string {
	t.Helper()
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role != llm.RoleUser {
			continue
		}
		if note, ok := findSystemNotificationPart(req.Messages[i]); ok {
			return note
		}
	}
	t.Fatalf("no user message carries an attachment manifest: %+v", req.Messages)
	return ""
}

// manifestLineFor finds the manifest line naming name and requires that same
// line to pair it with the marker number, media type, byte size and path. The
// pairing is what the model needs to resolve the user's "attached file N"
// reference; the line's wording is copy and is not pinned.
func manifestLineFor(t *testing.T, note, name string, marker int, want ...string) string {
	t.Helper()
	for _, line := range strings.Split(note, "\n") {
		if !strings.Contains(line, name) {
			continue
		}
		if !strings.Contains(line, strconv.Itoa(marker)) {
			continue
		}
		missing := ""
		for _, w := range want {
			if !strings.Contains(line, w) {
				missing = w
				break
			}
		}
		if missing == "" {
			return line
		}
	}
	t.Fatalf("manifest has no line pairing %q with marker %d and %v: %q", name, marker, want, note)
	return ""
}

// TestFileAttachmentsModelManifestPairsMarkersAndMetadata is the end-to-end
// composer contract under a restricted sandbox: two different report.csv files
// arrive with markers 1 and 2, the model's user message names both uploads
// with their marker labels, MIME types and byte sizes, read_file returns
// their exact contents, the recorded turn carries Turn.Files, the USER_INPUT
// event carries the same files, and the transcript holds no raw file bytes.
func TestFileAttachmentsModelManifestPairsMarkersAndMetadata(t *testing.T) {
	t.Parallel()
	firstData := []byte("alpha,1\nbeta,2\n")
	secondData := []byte("gamma,3\n")
	firstSize := strconv.Itoa(len(firstData)) + " bytes"
	secondSize := strconv.Itoa(len(secondData)) + " bytes"

	var paths []string
	sess, adapter := newFileAttachmentSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
		func(llm.Request) llm.Response { return readFileToolCall("read-1", paths[0]) },
		func(llm.Request) llm.Response { return readFileToolCall("read-2", paths[1]) },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("compared") },
	)
	drained := recordAttachmentEvents(t, sess)

	uploadsDir := expectedUploadsDir(t, sess)
	paths = []string{
		filepath.Join(uploadsDir, "report.csv"),
		collisionPathFor(t, uploadsDir, "report.csv", secondData),
	}

	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-files-manifest",
		Input: []appwire.InputItem{
			{Type: "text", Text: "Compare (attached file 1: report.csv) and (attached file 2: report.csv)"},
			{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: firstData, Metadata: map[string]string{"marker": "1"}},
			{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: secondData, Metadata: map[string]string{"marker": "2"}},
		},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, ran, err := sess.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}

	requests := adapter.Requests()
	if len(requests) < 3 {
		t.Fatalf("provider requests = %d, want the model to read both uploads and finish", len(requests))
	}
	presented := attachmentManifestOf(t, requests[0])
	manifestLineFor(t, presented, "report.csv", 1, "text/csv", firstSize, paths[0])
	manifestLineFor(t, presented, "report.csv", 2, "text/csv", secondSize, paths[1])

	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok {
		t.Fatalf("user turn carries no attachment manifest: %+v", turn.Message.Content)
	}
	manifestLineFor(t, note, "report.csv", 1, "text/csv", firstSize, paths[0])
	manifestLineFor(t, note, "report.csv", 2, "text/csv", secondSize, paths[1])
	if len(turn.Files) != 2 {
		t.Fatalf("turn.Files = %+v, want both uploads", turn.Files)
	}
	if turn.Files[0].Marker != 1 || turn.Files[1].Marker != 2 {
		t.Errorf("turn.Files markers = %d,%d, want 1,2", turn.Files[0].Marker, turn.Files[1].Marker)
	}

	seen := drained()
	input, ok := firstUserInputEvent(t, seen)
	if !ok {
		t.Fatal("no USER_INPUT event was published")
	}
	if len(input.Files) != 2 {
		t.Fatalf("USER_INPUT event files = %+v, want both uploads", input.Files)
	}

	if got := requestToolResult(requests[1], "read-1"); !strings.Contains(got, "alpha,1") || !strings.Contains(got, "beta,2") {
		t.Errorf("read_file result for the first upload = %q, want the exact file contents", got)
	}
	if got := requestToolResult(requests[2], "read-2"); !strings.Contains(got, "gamma,3") {
		t.Errorf("read_file result for the second upload = %q, want the exact file contents", got)
	}

	transcriptPath := sess.TranscriptPath()
	if transcriptPath == "" {
		t.Fatal("session has no transcript path")
	}
	raw, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	for _, data := range [][]byte{firstData, secondData} {
		if bytes.Contains(raw, data) {
			t.Errorf("transcript holds raw attachment bytes %q", data)
		}
	}
}

// TestFileAttachmentsFileOnlyTurnStaysOutOfUserFacingText pins that a turn
// carrying only an uploaded file records the attachment and projects no user
// text: OriginalPrompt and the activity label fall back to the filename, never
// to the machinery manifest.
func TestFileAttachmentsFileOnlyTurnStaysOutOfUserFacingText(t *testing.T) {
	t.Parallel()
	sess, _ := newFileAttachmentSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("read it") },
	)
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-file-only",
		Input: []appwire.InputItem{
			{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: []byte("only,file\n"), Metadata: map[string]string{"marker": "1"}},
		},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, ran, err := sess.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}

	turn := lastTurnOfKind(t, sess, schema.TurnUserInput)
	if len(turn.Files) != 1 {
		t.Fatalf("turn.Files = %+v, want the single upload", turn.Files)
	}
	prompt := sess.extractOriginalPrompt()
	if strings.Contains(prompt, llm.SystemNotificationOpenTag) {
		t.Fatalf("OriginalPrompt leaked the machinery manifest: %q", prompt)
	}
	if !strings.Contains(prompt, "report.csv") {
		t.Fatalf("OriginalPrompt = %q, want the uploaded filename", prompt)
	}
	label := liveActivitySessionLabel(sess)
	if strings.Contains(label, llm.SystemNotificationOpenTag) {
		t.Fatalf("activity label leaked the machinery manifest: %q", label)
	}
	if !strings.Contains(label, "report.csv") {
		t.Fatalf("activity label = %q, want the uploaded filename", label)
	}
}

// TestFileAttachmentsSteeringManifestPairsMarkers pins the steering half: a
// steering input carrying a file records Turn.Files, publishes the file on the
// STEERING_INJECTED event, and names its marker, path, MIME type and size in
// the steering turn's model manifest.
func TestFileAttachmentsSteeringManifestPairsMarkers(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	drained := recordAttachmentEvents(t, sess)

	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	data := []byte("steer me\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}
	msg := steeringMessage{
		Text:   "see (attached file 3: notes.txt)",
		Source: events.SteeringSourceUser,
		Files: []schema.AttachedFile{{
			Name:      "notes.txt",
			MediaType: "text/plain",
			Size:      int64(len(data)),
			Path:      path,
			Marker:    3,
		}},
	}
	if got := sess.consumeSteeringMessage(msg); got != steeringDelivered {
		t.Fatalf("consumeSteeringMessage = %v, want steeringDelivered", got)
	}

	turn := lastTurnOfKind(t, sess, schema.TurnSteering)
	note, ok := findSystemNotificationPart(turn.Message)
	if !ok {
		t.Fatalf("steering turn carries no attachment manifest: %+v", turn.Message.Content)
	}
	manifestLineFor(t, note, "notes.txt", 3, "text/plain", "9 bytes", path)
	if len(turn.Files) != 1 || turn.Files[0].Marker != 3 {
		t.Fatalf("steering turn.Files = %+v, want the marked upload", turn.Files)
	}

	injected, ok := firstSteeringInjectedEvent(t, drained())
	if !ok {
		t.Fatal("no STEERING_INJECTED event was published")
	}
	if len(injected.Files) != 1 || injected.Files[0].Name != "notes.txt" {
		t.Fatalf("STEERING_INJECTED files = %+v, want the upload", injected.Files)
	}
}

// TestFileAttachmentsQueuedPreviewNamesFiles pins the queue strip: a
// file-only queued entry renders a file placeholder instead of a blank row.
func TestFileAttachmentsQueuedPreviewNamesFiles(t *testing.T) {
	t.Parallel()
	if got := queuedEntryPreviewLine(queuedInput{Files: []schema.AttachedFile{{Name: "one.csv"}}}); got != "[file]" {
		t.Errorf("single-file preview = %q, want a file placeholder", got)
	}
	if got := queuedEntryPreviewLine(queuedInput{Files: []schema.AttachedFile{{Name: "one.csv"}, {Name: "two.csv"}}}); got != "[2 files]" {
		t.Errorf("two-file preview = %q, want a counted file placeholder", got)
	}
	if got := queuedEntryPreviewLine(queuedInput{
		Images: []ImageAttachment{{MediaType: "image/png"}},
		Files:  []schema.AttachedFile{{Name: "one.csv"}},
	}); got != "[image]" {
		t.Errorf("image-first preview = %q, want the image placeholder", got)
	}
}

// TestFileAttachmentsManifestDropsUnreadablePath pins the read promise: an
// upload the session's file tools cannot read is still named (marker, name,
// MIME, size) but without a path, so the model is never told to read a path
// its own tools refuse.
func TestFileAttachmentsManifestDropsUnreadablePath(t *testing.T) {
	t.Parallel()
	sess := newSandboxedImagePersistenceSession(t, t.TempDir(), sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, replyStep("ok"))
	outside := filepath.Join(t.TempDir(), "outside.csv")
	files := sess.modelFacingFiles([]schema.AttachedFile{{
		Name:      "outside.csv",
		MediaType: "text/csv",
		Size:      4,
		Path:      outside,
		Marker:    1,
	}})
	if len(files) != 1 || files[0].Path != "" {
		t.Fatalf("model-facing files = %+v, want the unreadable path cleared", files)
	}
	if note := persistedAttachmentNote(nil, files); !strings.Contains(note, "outside.csv") || strings.Contains(note, outside) {
		t.Fatalf("manifest = %q, want the name without the unreadable path", note)
	}

	inside := filepath.Join(expectedUploadsDir(t, sess), "inside.csv")
	if err := os.MkdirAll(filepath.Dir(inside), 0o700); err != nil {
		t.Fatalf("MkdirAll uploads: %v", err)
	}
	if err := os.WriteFile(inside, []byte("data"), 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}
	files = sess.modelFacingFiles([]schema.AttachedFile{{Name: "inside.csv", Path: inside}})
	if len(files) != 1 || files[0].Path != inside {
		t.Fatalf("model-facing files = %+v, want the scratch upload path kept", files)
	}
}
