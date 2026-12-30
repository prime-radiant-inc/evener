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
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/model/replay"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"
)

// newFileAttachmentSession builds a session over a resolved restricted-sandbox
// environment, with the scripted adapter returned so a test can inspect the
// model requests.
func newFileAttachmentSession(t *testing.T, stateDir string, policy sandbox.SandboxPolicy, steps ...func(req llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	return newSandboxedImagePersistenceSessionWithAdapter(t, stateDir, policy, steps...)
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
	for _, msg := range slices.Backward(req.Messages) {
		if msg.Role != llm.RoleUser {
			continue
		}
		if note, ok := findSystemNotificationPart(msg); ok {
			return note
		}
	}
	t.Fatalf("no user message carries an attachment manifest: %+v", req.Messages)
	return ""
}

// manifestLineFor requires the manifest to have a line naming name that pairs
// it with the marker number, media type, byte size and path. The pairing is
// what the model needs to resolve the user's "attached file N" reference; the
// line's wording is copy and is not pinned.
func manifestLineFor(t *testing.T, note, name string, marker int, want ...string) {
	t.Helper()
	if !manifestLinePaired(note, name, marker, want...) {
		t.Fatalf("manifest has no line pairing %q with marker %d and %v: %q", name, marker, want, note)
	}
}

// manifestLinePaired reports whether some manifest line names name and both
// carries every wanted field after the name and pairs the name with marker in
// the label before it. Reading the marker from the label segment keeps a digit
// inside the byte size or the stored path from standing in for it.
func manifestLinePaired(note, name string, marker int, want ...string) bool {
	for line := range strings.SplitSeq(note, "\n") {
		idx := strings.Index(line, name)
		if idx < 0 {
			continue
		}
		if !labelPairsMarker(line[:idx], marker) {
			continue
		}
		rest := line[idx:]
		paired := true
		for _, w := range want {
			if !strings.Contains(rest, w) {
				paired = false
				break
			}
		}
		if paired {
			return true
		}
	}
	return false
}

// labelPairsMarker reports whether the text before an attachment's name ends
// with the marker number as its own token ("attached file 2:"), the shape a
// composer reference like "attached file 2: report.csv" points at.
func labelPairsMarker(label string, marker int) bool {
	tokens := strings.Fields(label)
	if len(tokens) == 0 {
		return false
	}
	return strings.TrimSuffix(tokens[len(tokens)-1], ":") == strconv.Itoa(marker)
}

// TestManifestLinePairedRequiresTheMarkerLabel proves the assertion helper can
// fail: a line without the label, or labelled with another marker, never
// satisfies the pairing check, so the end-to-end test cannot pass on a digit
// that came from the byte size or the path.
func TestManifestLinePairedRequiresTheMarkerLabel(t *testing.T) {
	t.Parallel()
	const line = "attached file 3: notes.txt (text/plain, 9 bytes) at /scratch/uploads/notes.txt"
	const wantPath = "/scratch/uploads/notes.txt"
	if !manifestLinePaired(line, "notes.txt", 3, "text/plain", "9 bytes", wantPath) {
		t.Fatal("a correctly paired line did not satisfy the pairing check")
	}
	if manifestLinePaired("notes.txt (text/plain, 9 bytes) at "+wantPath, "notes.txt", 3, "9 bytes", wantPath) {
		t.Fatal("a line without the marker label satisfied the pairing check")
	}
	if manifestLinePaired(line, "notes.txt", 1, "9 bytes", wantPath) {
		t.Fatal("a line labelled marker 3 satisfied marker 1")
	}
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
	if manifestLinePaired(presented, "report.csv", 2, paths[0]) {
		t.Error("the manifest pairs marker 2 with the first upload's path")
	}
	if manifestLinePaired(presented, "report.csv", 1, paths[1]) {
		t.Error("the manifest pairs marker 1 with the second upload's path")
	}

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

// TestFileAttachmentsQueuedPreviewNamesFiles pins the queue strip's behavior:
// a file-only queued entry renders a non-empty preview, the single-file and
// multi-file previews differ, and text still takes precedence over a file
// placeholder.
func TestFileAttachmentsQueuedPreviewNamesFiles(t *testing.T) {
	t.Parallel()
	single := queuedInput{Files: []schema.AttachedFile{{Name: "one.csv"}}}.PreviewLine()
	if single == "" {
		t.Fatal("a file-only queued entry rendered a blank preview")
	}
	multiple := queuedInput{Files: []schema.AttachedFile{{Name: "one.csv"}, {Name: "two.csv"}}}.PreviewLine()
	if multiple == "" {
		t.Fatal("a two-file queued entry rendered a blank preview")
	}
	if single == multiple {
		t.Errorf("single-file preview %q and two-file preview %q are identical, want distinct previews", single, multiple)
	}
	if got := (queuedInput{
		Text:   "please review",
		Images: []ImageAttachment{{MediaType: "image/png"}},
		Files:  []schema.AttachedFile{{Name: "one.csv"}},
	}).PreviewLine(); got != "please review" {
		t.Errorf("text-plus-attachments preview = %q, want the text to win", got)
	}
	if got := (queuedInput{
		Images: []ImageAttachment{{MediaType: "image/png"}},
		Files:  []schema.AttachedFile{{Name: "one.csv"}},
	}).PreviewLine(); got == "" {
		t.Error("an image-plus-file queued entry rendered a blank preview")
	}
}

// TestFileAttachmentsForkAtFileOnlyTurnReturnsEmptyInput pins the fork
// projection: a file-only divergence turn hands the hub an empty prefill, never
// the machinery manifest. Fork is the one projection site with no filename
// fallback, so a regression to UserFacingTextForTurn there would leak the
// <system-notification> block into the fork/edit surface.
func TestFileAttachmentsForkAtFileOnlyTurnReturnsEmptyInput(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	parentID := "01PARENTFILES00000000002"
	tw, err := transcript.NewWriter(schema.SessionTranscriptPath(stateDir, parentID), transcript.Header{
		SessionID:  parentID,
		CreatedAt:  time.Now().UTC(),
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		WorkingDir: "/tmp/test",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	file := schema.AttachedFile{
		Name:      "report.csv",
		MediaType: "text/csv",
		Size:      int64(len("a,b\n")),
		Path:      "/state/scratch/uploads/report.csv",
		Marker:    1,
	}
	fileTurn := schema.NewTurn(schema.TurnUserInput, buildUserInputMessage("", nil, []schema.AttachedFile{file}))
	fileTurn.Files = []schema.AttachedFile{file}
	for _, turn := range []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("first reply")),
		fileTurn,
	} {
		if _, err := tw.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record turn: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close transcript: %v", err)
	}
	meta := schema.SessionMeta{
		ID:        parentID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{MaxToolRoundsPerInput: 50},
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/tmp/test"},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
		TurnCount: 1,
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	if _, originalInput, err := ForkSessionAtUserTurn(stateDir, parentID, 3, ""); err != nil {
		t.Fatalf("ForkSessionAtUserTurn: %v", err)
	} else if originalInput != "" {
		// Empty is the whole contract: any text here is either the machinery
		// manifest or prose the file-only turn never had.
		t.Fatalf("fork prefill = %q, want empty for a file-only turn", originalInput)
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

// TestFileOnlySteerIsUserInitiatedForCopilot pins the Copilot initiator
// contract: steering a tool-using turn with a file and no prose must send
// X-Initiator: user (carrying a user-authored part beside the machinery
// manifest), while keeping file-only transcript prose empty and preserving
// X-Initiator: agent for pure tool continuations.
func TestFileOnlySteerIsUserInitiatedForCopilot(t *testing.T) {
	t.Parallel()
	file := schema.AttachedFile{
		Name:      "report.csv",
		MediaType: "text/csv",
		Size:      12,
		Path:      "/tmp/evener-1000/scratch/a/s1/uploads/report.csv",
		Marker:    1,
	}
	toolCall := schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{}`)},
		}},
	})
	toolResult := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", Content: "ok"},
		}},
	})
	fileSteer := schema.NewTurn(schema.TurnSteering, buildUserInputMessage("", nil, []schema.AttachedFile{file}))
	fileSteer.Files = []schema.AttachedFile{file}

	// Stored transcript prose stays empty for a file-only turn.
	if got := apptranscript.UserFacingTextForTurn(fileSteer.Message, true); got != "" {
		t.Fatalf("UserFacingTextForTurn(file-only steer) = %q, want empty", got)
	}

	copilot := &tokenauth.Copilot{}
	checkInitiator := func(turns []schema.Turn, want string) {
		t.Helper()
		msgs := replay.Expand(turns, replay.Scope{})
		httpReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://api.githubcopilot.com/chat/completions", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if err := copilot.PrepareRequest(context.Background(), httpReq, nil, llm.Request{Messages: msgs}, registry.Resolved{}); err != nil {
			t.Fatalf("PrepareRequest: %v", err)
		}
		if got := httpReq.Header.Get("X-Initiator"); got != want {
			t.Fatalf("X-Initiator = %q, want %q (messages=%+v)", got, want, msgs)
		}
	}

	baseTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("inspect the repo")),
		toolCall,
		toolResult,
	}
	checkInitiator(baseTurns, "agent")
	checkInitiator(append(slices.Clone(baseTurns), fileSteer), "user")

	// The projected provider message must keep the manifest flagged as machinery
	// while adding a user-authored non-machinery part.
	projected := replay.Expand(append(slices.Clone(baseTurns), fileSteer), replay.Scope{})
	last := projected[len(projected)-1]
	var hasUserPart, hasMachineryManifest bool
	for _, part := range last.Content {
		if part.Kind == llm.ContentText && !part.Machinery && strings.TrimSpace(part.Text) != "" {
			hasUserPart = true
		}
		if part.Kind == llm.ContentText && part.Machinery && strings.Contains(part.Text, "report.csv") {
			hasMachineryManifest = true
		}
	}
	if !hasUserPart || !hasMachineryManifest {
		t.Fatalf("projected file-only steer parts = %+v, want both non-machinery user part and machinery manifest", last.Content)
	}
}
