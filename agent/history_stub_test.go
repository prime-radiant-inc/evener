package agent

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// newHistoryStubTestSession builds a session whose transcript writes land on
// disk, so a resident turn can be decoded back through its recorded range.
func newHistoryStubTestSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withDir(t.TempDir()), withStateDir(t.TempDir()))
}

func residentLastTurn(t *testing.T, s *Session) schema.Turn {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.history) == 0 {
		t.Fatal("session history is empty")
	}
	return s.history[len(s.history)-1]
}

// TestStored_StampedFromTheWrittenRecord drives the user-input, assistant and
// tool-results doors that append a turn after a transcript write, and asserts
// each resident turn carries the range its own write reported.
func TestStored_StampedFromTheWrittenRecord(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	ctx := context.Background()

	if err := s.acceptUserInputWithSkillSelection(ctx, "hello", nil, nil, false, nil); err != nil {
		t.Fatalf("accept user input: %v", err)
	}
	if err := s.appendAssistantTurnWithAcceptance(llm.Response{Message: llm.Assistant("hi there")}, ModelAttemptMetadata{}, true, false, false); err != nil {
		t.Fatalf("append assistant turn: %v", err)
	}
	toolMessage := llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-1",
		Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: "call-1", Name: "shell", Content: "tool output"},
		}},
	}
	if err := s.appendPairedTurnVia(schema.TurnToolResults, toolMessage, toolMessage, s.writeTranscriptDurableLocked); err != nil {
		t.Fatalf("append tool results: %v", err)
	}

	want := map[schema.TurnKind]bool{
		schema.TurnUserInput:   false,
		schema.TurnAssistant:   false,
		schema.TurnToolResults: false,
	}
	s.mu.Lock()
	history := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()
	for _, turn := range history {
		seen, ok := want[turn.Kind]
		if !ok {
			continue
		}
		if seen {
			continue
		}
		if turn.Stored == nil {
			t.Fatalf("resident %s turn carries no Stored", turn.Kind)
		}
		entry, err := transcriptview.ReadTranscriptEntryAt(ctx, s.TranscriptPath(), s.stateDir, turn.Stored.Offset, turn.Stored.Length)
		if err != nil {
			t.Fatalf("read %s turn range: %v", turn.Kind, err)
		}
		if entry.Turn.Kind != turn.Kind {
			t.Fatalf("resident %s turn range decodes to kind %s", turn.Kind, entry.Turn.Kind)
		}
		if !reflect.DeepEqual(entry.Turn.Message, turn.Message) {
			t.Fatalf("resident %s turn range decodes to a different message", turn.Kind)
		}
		want[turn.Kind] = true
	}
	for kind, seen := range want {
		if !seen {
			t.Fatalf("no resident %s turn was recorded", kind)
		}
	}
}

// TestStored_StampedOnInsertedEnvironmentTurn pins the environment append
// that lands before a trailing steering turn rather than at the end of
// history: its write still reports a range, so the resident turn must carry it
// wherever the append placed it.
func TestStored_StampedOnInsertedEnvironmentTurn(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	ctx := context.Background()

	steering := schema.NewTurn(schema.TurnSteering, llm.User("steer"))
	s.recordTurn(steering, steering)
	if err := s.appendEnvironmentContextWithPlacement(true, true); err != nil {
		t.Fatalf("append environment context: %v", err)
	}

	s.mu.Lock()
	history := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()
	var environment *schema.Turn
	for i := range history {
		if history[i].Kind != schema.TurnEnvironment {
			continue
		}
		environment = &history[i]
		if i != len(history)-2 || history[i+1].Kind != schema.TurnSteering {
			t.Fatalf("environment turn at %d of %d, want immediately before the trailing steering turn", i, len(history))
		}
	}
	if environment == nil {
		t.Fatal("no environment turn was appended")
	}
	if environment.Stored == nil {
		t.Fatal("inserted environment turn carries no Stored")
	}
	entry, err := transcriptview.ReadTranscriptEntryAt(ctx, s.TranscriptPath(), s.stateDir, environment.Stored.Offset, environment.Stored.Length)
	if err != nil {
		t.Fatalf("read inserted environment turn range: %v", err)
	}
	if entry.Turn.Kind != schema.TurnEnvironment || !reflect.DeepEqual(entry.Turn.Message, environment.Message) {
		t.Fatal("inserted environment turn range decodes to a different turn")
	}
}

// recordingSeekFile reports whether anything read it before it sought.
type recordingSeekFile struct {
	*os.File
	readBeforeSeek bool
	seeked         bool
}

func (f *recordingSeekFile) Read(p []byte) (int, error) {
	if !f.seeked {
		f.readBeforeSeek = true
	}
	return f.File.Read(p)
}

func (f *recordingSeekFile) Seek(offset int64, whence int) (int64, error) {
	f.seeked = true
	return f.File.Seek(offset, whence)
}

// TestReadTranscriptEntryAt_SeeksToTheRange pins that a stubbed turn's read
// touches only its own record: the confined open hands back a regular file, so
// the reader jumps to the recorded offset instead of streaming the transcript
// from the top first. Not parallel: it swaps the package's transcript opener.
func TestReadTranscriptEntryAt_SeeksToTheRange(t *testing.T) {
	s := newHistoryStubTestSession(t)
	first := schema.NewTurn(schema.TurnUserInput, llm.User("first"))
	s.recordTurn(first, first)
	second := schema.NewTurn(schema.TurnAssistant, llm.Assistant("second"))
	s.recordTurn(second, second)
	stored := residentLastTurn(t, s).Stored
	if stored == nil {
		t.Fatal("resident turn carries no Stored")
	}
	originalOpen := transcriptview.OpenTranscriptFile
	var opened *recordingSeekFile
	transcriptview.OpenTranscriptFile = func(path, root string) (io.ReadCloser, error) {
		f, err := originalOpen(path, root)
		if err != nil {
			return nil, err
		}
		opened = &recordingSeekFile{File: f.(*os.File)}
		return opened, nil
	}
	t.Cleanup(func() { transcriptview.OpenTranscriptFile = originalOpen })

	entry, err := transcriptview.ReadTranscriptEntryAt(context.Background(), s.TranscriptPath(), s.stateDir, stored.Offset, stored.Length)
	if err != nil {
		t.Fatalf("read turn range: %v", err)
	}
	if entry.Turn.Kind != schema.TurnAssistant || !reflect.DeepEqual(entry.Turn.Message, second.Message) {
		t.Fatal("range decodes to a different turn")
	}
	if opened == nil || !opened.seeked {
		t.Fatal("the range read never sought to its entry")
	}
	if opened.readBeforeSeek {
		t.Fatal("the range read read bytes before seeking to its entry")
	}
}

// TestStored_AbsentWhenLiveAndPersistedDiffer covers both sites that hand the
// transcript a different message from the live one: Stored is the licence to
// stub, so a turn whose written form differs must not carry it.
func TestStored_AbsentWhenLiveAndPersistedDiffer(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)

	s.appendTurnWithTranscriptMessage(schema.TurnUserInput, llm.User("the model sees this"), llm.User("the transcript keeps something else"))
	if last := residentLastTurn(t, s); last.Stored != nil {
		t.Fatal("a turn with distinct live and persisted messages carries Stored")
	}

	call := llm.ToolCallData{ID: "call-1", Name: "read_session_transcript", Arguments: json.RawMessage(`{"source":"api_log"}`)}
	const output = "PRIVATE_FAILURE\n"
	result := tool.ExecResult{ToolName: call.Name, CallID: call.ID, Output: output, IsError: true}
	liveParts := []llm.ContentPart{{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{ToolCallID: call.ID, Name: call.Name, Content: output, IsError: true},
	}}
	if err := s.appendToolResults(context.Background(), []llm.ToolCallData{call}, []tool.ExecResult{result}, liveParts); err != nil {
		t.Fatal(err)
	}
	last := residentLastTurn(t, s)
	if last.Stored != nil || len(last.Message.Content) != 1 || last.Message.Content[0].ToolResult == nil || last.Message.Content[0].ToolResult.Content != output {
		t.Fatalf("live tool result lost private evidence or became stubbable: %+v", last)
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), s.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	persisted, ok := findToolResultInEntries(entries, call.ID)
	const want = `{"source":"api_log","private_evidence_omitted":true,"re_read":{"tool":"read_session_transcript","source":"api_log"}}`
	if !ok || !persisted.IsError || persisted.Content != want {
		t.Fatalf("persisted failed API-log read = %+v, %t", persisted, ok)
	}
}

func TestSessionCanceledAPILogReadStaysOutOfSemanticTranscript(t *testing.T) {
	t.Parallel()
	const bodySentinel = "PRIVATE_CANCELED_API_BODY_SENTINEL"
	const output = `{"source":"api_log","transcript_ref":"local:target","attempt":{"attempt_id":"att_private"},"private":"` + bodySentinel + `"}`
	sess := newHistoryStubTestSession(t)
	args := json.RawMessage(`{"source":"api_log","attempt_id":"att_private"}`)
	calls := []llm.ToolCallData{{ID: "call_private_canceled", Name: "read_session_transcript", Arguments: args}}
	results := []tool.ExecResult{{ToolName: calls[0].Name, CallID: calls[0].ID, Output: output}}
	sess.appendCanceledToolResults(calls, results, context.Canceled)

	sess.mu.Lock()
	liveHistory := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if len(liveHistory) != 1 || liveHistory[0].Stored != nil || len(liveHistory[0].Message.Content) != 1 {
		t.Fatalf("expected one non-stubbable live result: %+v", liveHistory)
	}
	part := liveHistory[0].Message.Content[0]
	if part.Kind != llm.ContentToolResult || part.ToolResult == nil || part.ToolResult.Content != output {
		t.Fatalf("live history lost explicit API evidence: %+v", part)
	}
	transcriptPath := sess.TranscriptPath()
	sess.Close()

	transcriptBytes, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("read semantic transcript: %v", err)
	}
	if strings.Contains(string(transcriptBytes), bodySentinel) {
		t.Fatal("semantic transcript persisted canceled private API evidence")
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), transcriptPath, "")
	if err != nil {
		t.Fatalf("decode semantic transcript: %v", err)
	}
	persisted, ok := findToolResultInEntries(entries, calls[0].ID)
	const want = `{"source":"api_log","private_evidence_omitted":true,"re_read":{"tool":"read_session_transcript","transcript_ref":"local:target","source":"api_log","attempt_id":"att_private"}}`
	if !ok || persisted.IsError || persisted.Content != want {
		t.Fatalf("persisted canceled API-log result = %+v, %t", persisted, ok)
	}
}

// TestStored_SurvivesFoldPublication pins the merge-back half of fold
// publication: the turns appended after the fold snapshot reach the published
// history still carrying the range they were written at.
func TestStored_SurvivesFoldPublication(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	ctx := context.Background()

	recorded := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("one")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("two")),
		schema.NewTurn(schema.TurnUserInput, llm.User("three")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("four")),
	}
	for _, turn := range recorded {
		s.recordTurn(turn, turn)
	}

	s.mu.Lock()
	historyLen := len(s.history)
	kept := append([]schema.Turn{}, s.history[historyLen-2:]...)
	published, ok := s.publishFoldedHistory(historyLen-2, s.historyRevision, []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.Assistant("summary")),
	})
	s.mu.Unlock()
	if !ok || len(published) != 1+len(kept) {
		t.Fatalf("publishFoldedHistory published %d turns, ok=%v; want %d", len(published), ok, 1+len(kept))
	}
	for i, original := range kept {
		merged := published[i+1]
		if original.Stored == nil || merged.Stored == nil {
			t.Fatalf("post-marker turn %d lost its Stored (before=%v after=%v)", i, original.Stored, merged.Stored)
		}
		if *merged.Stored != *original.Stored {
			t.Fatalf("post-marker turn %d range = %+v, want %+v", i, *merged.Stored, *original.Stored)
		}
		entry, err := transcriptview.ReadTranscriptEntryAt(ctx, s.TranscriptPath(), s.stateDir, merged.Stored.Offset, merged.Stored.Length)
		if err != nil {
			t.Fatalf("read post-marker turn %d range: %v", i, err)
		}
		if entry.Turn.Kind != original.Kind || !reflect.DeepEqual(entry.Turn.Message, original.Message) {
			t.Fatalf("post-marker turn %d range decodes to a different turn", i)
		}
	}
}

// TestHydrate_RestoresPayloadsOntoTheResidentTurn stubs a recorded turn by
// hand, hydrates it, and asserts the resident turn is reproduced exactly while
// the entry's placement identity (TurnID, Model) never leaks into it and the
// source stub keeps its own empty payloads.
func TestHydrate_RestoresPayloadsOntoTheResidentTurn(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	ctx := context.Background()

	full := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-1",
		Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "visible prose"},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID: "call-1",
				Name:       "shell",
				Content:    "tool output bytes",
				IsError:    true,
				DurationMS: 12,
			}},
		},
	})
	s.recordTurn(full, full)
	resident := residentLastTurn(t, s)
	if resident.Stored == nil {
		t.Fatal("recorded resident turn carries no Stored")
	}
	entry, err := transcriptview.ReadTranscriptEntryAt(ctx, s.TranscriptPath(), s.stateDir, resident.Stored.Offset, resident.Stored.Length)
	if err != nil {
		t.Fatalf("read recorded range: %v", err)
	}
	if entry.Turn.TurnID == "" {
		t.Fatal("written entry carries no placement TurnID; the test cannot prove residency")
	}
	if resident.TurnID != "" {
		t.Fatalf("resident turn carries TurnID %q; want the placement identity to live only in the entry", resident.TurnID)
	}

	stub := resident
	stubParts := make([]llm.ContentPart, len(resident.Message.Content))
	for i, part := range resident.Message.Content {
		part.Text = ""
		if part.ToolResult != nil {
			result := *part.ToolResult
			result.Content = nil
			result.ToolState = nil
			part.ToolResult = &result
		}
		stubParts[i] = part
	}
	stub.Message.Content = stubParts
	stub.BodyStub = &schema.TurnBodyStub{Parts: llm.TokenParts{Chars: 42}}

	hydrated, err := s.hydration.HydrateTurn(ctx, s.TranscriptPath(), s.stateDir, stub, true)
	if err != nil {
		t.Fatalf("hydrateTurn: %v", err)
	}
	if hydrated.BodyStub != nil {
		t.Fatal("hydrated turn still carries BodyStub")
	}
	if hydrated.Stored == nil || *hydrated.Stored != *resident.Stored {
		t.Fatalf("hydrated turn Stored = %v, want %+v", hydrated.Stored, *resident.Stored)
	}
	if hydrated.TurnID != resident.TurnID || hydrated.Model != resident.Model {
		t.Fatalf("hydrated identity = (%q, %q), want resident (%q, %q); entry was (%q, %q)",
			hydrated.TurnID, hydrated.Model, resident.TurnID, resident.Model, entry.Turn.TurnID, entry.Turn.Model)
	}
	if !reflect.DeepEqual(hydrated, resident) {
		t.Fatalf("hydrated turn differs from the resident turn:\ngot  %#v\nwant %#v", hydrated, resident)
	}
	if stub.Message.Content[0].Text != "" {
		t.Fatal("source stub's text part was filled through the shared Content slice")
	}
	if stub.Message.Content[1].ToolResult.Content != nil || stub.Message.Content[1].ToolResult.ToolState != nil {
		t.Fatal("source stub's tool result was filled through the shared pointer")
	}
}
