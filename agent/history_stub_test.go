package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
	history := residentHistoryCopy(s)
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

	history := residentHistoryCopy(s)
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

	liveHistory := residentHistoryCopy(sess)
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

// skillContentEnvelope builds one rendered skill-context carrier and the identity that
// names it, as the skill delivery path writes them.
func skillContentEnvelope(t *testing.T, name, source string) (string, schema.SkillContentIdentity) {
	t.Helper()
	envelope := "<skill-context>\n" + fmt.Sprintf(`{"name":%q,"source":%q}`, name, source) + "\n</skill-context>"
	digest := sha256.Sum256([]byte(envelope))
	return envelope, schema.SkillContentIdentity{
		Name:           name,
		Source:         source,
		RenderedDigest: hex.EncodeToString(digest[:]),
	}
}

// notificationSteeringTurn builds the runtime steering turn a delivered job
// notification leaves behind.
func notificationSteeringTurn(jobID string) schema.Turn {
	turn := schema.NewTurn(schema.TurnSteering, llm.User(
		`<job-notification job_id="`+jobID+`" status="done">`+"\njob finished\n</job-notification>"))
	turn.SteeringKind = events.SteeringKindNotification
	return turn
}

// hookContextSteeringTurn builds the steering turn a delivered SubagentStart
// hook's context leaves behind.
func hookContextSteeringTurn(text string) schema.Turn {
	turn := schema.NewTurn(schema.TurnSteering, llm.User(wrapHookContext(text)))
	turn.SteeringKind = events.SteeringKindHookContext
	return turn
}

// userFillerTurns builds n user-input text turns, so a test keeps its own
// assistant turn the newest one in the history.
func userFillerTurns(n int) []schema.Turn {
	turns := make([]schema.Turn, 0, n)
	for i := range n {
		turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User("filler "+string(rune('A'+i)))))
	}
	return turns
}

// TestSingleTurnReaders_HydrateThemselves drives every reader that answers from
// one turn's payload and asserts each still sees the bytes the turn carried
// before the sweep dropped them.
func TestSingleTurnReaders_HydrateThemselves(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	envelope, identity := skillContentEnvelope(t, "demo", "bundled")
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("the original request")),
		notificationSteeringTurn("job-42"),
		hookContextSteeringTurn("hook noticed something"),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("the assistant reply")),
		stringToolResultTurn("call-skill", envelope),
	}
	// User-input filler keeps every turn above inside the stubbed prefix and
	// leaves the assistant turn above as the newest, so its reader is exercised
	// against a stub rather than the resident tail.
	turns = append(turns, userFillerTurns(8)...)
	recordResidentTurns(t, s, turns...)
	sweepResidentHistory(t, s)

	resident := residentHistoryCopy(s)
	for i := range 5 {
		if resident[i].BodyStub == nil {
			t.Fatalf("turn %d stayed resident, so the reader has no stub to hydrate", i)
		}
	}
	if got := resident[0].Message.Text(); got != "" {
		t.Fatalf("stubbed user turn still holds %q", got)
	}

	if got, want := s.extractOriginalPrompt(), "the original request"; got != want {
		t.Fatalf("extractOriginalPrompt = %q, want %q", got, want)
	}
	if got := liveActivitySessionLabel(s); !strings.Contains(got, "the original request") {
		t.Fatalf("liveActivitySessionLabel = %q, want the user's prose", got)
	}
	if !s.jobNotificationAlreadyInjected("job-42") {
		t.Fatal("jobNotificationAlreadyInjected lost the delivered notification")
	}
	if !s.hookContextAlreadyPresent("hook noticed something") {
		t.Fatal("hookContextAlreadyPresent lost the delivered hook context")
	}
	if got, want := (&subagent{sess: s}).lastAssistantText(), "the assistant reply"; got != want {
		t.Fatalf("lastAssistantText = %q, want %q", got, want)
	}
	if !s.skillContentInLiveHistory(identity) {
		t.Fatal("skillContentInLiveHistory lost the retained envelope")
	}
}

// TestRound_StubbedHistorySendsIdenticalRequest proves the sweep is invisible to
// the request: the messages built from the stubbed history equal the messages
// built from the same history while its payloads were still resident.
func TestRound_StubbedHistorySendsIdenticalRequest(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	turns := plainTurns(10)
	turns = append(turns, stringToolResultTurn("call-1", "tool output"))
	recordResidentTurns(t, s, turns...)

	prepared, err := s.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	fullHistory, fullReq := prepared.history, prepared.request
	if err != nil {
		t.Fatalf("prepare the full request: %v", err)
	}
	if n := sweepResidentHistory(t, s); n == 0 {
		t.Fatal("the sweep stubbed nothing, so there is nothing to compare")
	}
	prepared, err = s.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	stubbedHistory, stubbedReq := prepared.history, prepared.request
	if err != nil {
		t.Fatalf("prepare the stubbed request: %v", err)
	}
	if !reflect.DeepEqual(fullReq.Messages, stubbedReq.Messages) {
		t.Fatalf("the stubbed history sent a different request:\nfull:    %#v\nstubbed: %#v", fullReq.Messages, stubbedReq.Messages)
	}
	if !reflect.DeepEqual(fullHistory, stubbedHistory) {
		t.Fatalf("the stubbed history projected differently:\nfull:    %#v\nstubbed: %#v", fullHistory, stubbedHistory)
	}
}

// historyCaptureStrategy records the turns AfterAction is handed.
type historyCaptureStrategy struct {
	spyStrategy
	mu  sync.Mutex
	got []schema.Turn
}

func (h *historyCaptureStrategy) AfterAction(_ context.Context, history []schema.Turn, _ *llm.Client) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append([]schema.Turn(nil), history...)
	return nil
}

// TestAfterAction_StubbedHistoryReceivesFullTurns proves the strategy reasons
// over the same payloads as every other reader: a stubbed history must reach it
// hydrated.
func TestAfterAction_StubbedHistoryReceivesFullTurns(t *testing.T) {
	t.Parallel()
	strategy := &historyCaptureStrategy{}
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{contextStrategyOverride: strategy},
	}), withDir(t.TempDir()), withStateDir(t.TempDir()))
	turns := plainTurns(12)
	recordResidentTurns(t, s, turns...)
	sweepResidentHistory(t, s)

	if err := s.notifyStrategyAfterAction(context.Background()); err != nil {
		t.Fatalf("notifyStrategyAfterAction: %v", err)
	}
	if len(strategy.got) != len(turns) {
		t.Fatalf("AfterAction received %d turns, want %d", len(strategy.got), len(turns))
	}
	var width int
	for _, turn := range strategy.got {
		width += len(turn.Message.Text())
	}
	var want int
	for _, turn := range turns {
		want += len(turn.Message.Text())
	}
	if width != want {
		t.Fatalf("AfterAction read %d payload bytes, want %d", width, want)
	}
}

// TestDelegateAutomaticAttention_HydratesTheProjection proves the automatic
// attention drive presents the payloads its stubbed resident history dropped.
func TestDelegateAutomaticAttention_HydratesTheProjection(t *testing.T) {
	t.Parallel()
	profile := namedInstanceProfile("ant", "anthropic", "claude-sonnet-4-5")
	runtime := newSession(t, withAdapter(&fakeAdapter{name: "ant"}), withProfile(profile),
		withDir(t.TempDir()), withStateDir(t.TempDir()))
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()

	turns := plainTurns(10)
	recordResidentTurns(t, runtime, turns...)
	sweepResidentHistory(t, runtime)
	if resident := residentHistoryCopy(runtime); resident[0].Message.Text() != "" {
		t.Fatalf("the drive's history was not stubbed: %q", resident[0].Message.Text())
	}

	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	ctx = context.WithValue(ctx, delegateAttentionRunContextKey{}, struct{}{})
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, new(events.RoundTimings))
	history := prepared.history
	if err != nil {
		t.Fatalf("prepare the attention drive's request: %v", err)
	}
	if !messageTextPresent(history, turns[0].Message.Text()) {
		t.Fatalf("the drive presented %#v, want the stubbed turn's payload", history)
	}
}

// messageTextPresent reports whether any message carries text.
func messageTextPresent(history []llm.Message, text string) bool {
	for _, msg := range history {
		if msg.Text() == text {
			return true
		}
	}
	return false
}

// TestHydration_DoesNotTakeTheSessionLock proves a stub's transcript read holds
// no session lock: an append that lands while the read is in flight completes.
func TestHydration_DoesNotTakeTheSessionLock(t *testing.T) {
	s := newHistoryStubTestSession(t)
	recordResidentTurns(t, s, plainTurns(8)...)
	sweepResidentHistory(t, s)

	var once sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	originalOpen := transcriptview.OpenTranscriptFile
	transcriptview.OpenTranscriptFile = func(path, root string) (io.ReadCloser, error) {
		once.Do(func() { close(entered) })
		<-release
		return originalOpen(path, root)
	}
	t.Cleanup(func() { transcriptview.OpenTranscriptFile = originalOpen })

	read := make(chan schema.Turn, 1)
	go func() {
		turn, _ := s.hydrateResidentTurn(false, func(t schema.Turn) bool { return t.Kind == schema.TurnUserInput })
		read <- turn
	}()
	<-entered

	appended := make(chan struct{})
	go func() {
		s.recordTurn(schema.NewTurn(schema.TurnAssistant, llm.Assistant("appended while reading")),
			schema.NewTurn(schema.TurnAssistant, llm.Assistant("appended while reading")))
		close(appended)
	}()
	select {
	case <-appended:
	case <-time.After(10 * time.Second):
		t.Fatal("a stub's transcript read held the session lock across its IO")
	}
	close(release)
	if turn := <-read; turn.Message.Text() != "turn text a" {
		t.Fatalf("hydrated turn text = %q, want the recorded payload", turn.Message.Text())
	}
}

// TestIdentityReaders_NeedNoBodies proves the readers that answer from a turn's
// identity keep answering after the sweep drops its payloads.
func TestIdentityReaders_NeedNoBodies(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	mutation := schema.NewTurn(schema.TurnUserInput, llm.User("mutation input"))
	mutation.ClientMutationID = "mut-1"
	mutation.StableTurnID = "stable-1"
	conversation := schema.NewTurn(schema.TurnUserInput, llm.User("conversation input"))
	conversation.ConversationCoverageRef = "conv-1"
	conversation.ConversationInputIDs = []string{"input-1"}
	failure := schema.NewTurn(schema.TurnFailure, llm.User("boom"))
	attention := schema.NewTurn(schema.TurnSteering, llm.User("resident attention"))
	attention.AttentionID = "att-1"

	// The failure sits inside the stubbed prefix with only bookkeeping turns
	// after it: historyTurnFailure walks backward past those, so the sweep is
	// visible to it without a payload reader standing in the way.
	turns := []schema.Turn{mutation, conversation, attention, failure}
	for i := range 6 {
		turns = append(turns, schema.NewTurn(schema.TurnSystem, llm.User("bookkeeping "+string(rune('A'+i)))))
	}
	recordResidentTurns(t, s, turns...)
	full := residentHistoryCopy(s)

	s.attentionMu.Lock()
	attentionBefore := s.residentAttentionTurnIDsLocked()
	s.attentionMu.Unlock()
	mutationBefore := s.clientMutationTranscriptItems("mut-1", "stable-1")
	foldableBefore := s.hasFoldableHistory()

	sweepResidentHistory(t, s)
	stubbed := residentHistoryCopy(s)
	for i := range 4 {
		if stubbed[i].BodyStub == nil {
			t.Fatalf("turn %d stayed resident, so the identity reader has no stub to answer from", i)
		}
	}

	stubbedFailure, stubbedOK := historyTurnFailure(stubbed)
	fullFailure, fullOK := historyTurnFailure(full)
	if !stubbedOK || !fullOK {
		t.Fatalf("historyTurnFailure found the failure: stubbed %v, full %v", stubbedOK, fullOK)
	}
	if stubbedFailure.Kind != fullFailure.Kind || stubbedFailure.StableTurnID != fullFailure.StableTurnID {
		t.Fatalf("historyTurnFailure answered %#v, want %#v", stubbedFailure, fullFailure)
	}
	if got, want := s.conversation.InputsForTurns(stubbed, nil), s.conversation.InputsForTurns(full, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("conversation inputs = %v, want %v", got, want)
	}
	if got, want := s.conversation.SnapshotCoverage(stubbed), s.conversation.SnapshotCoverage(full); !reflect.DeepEqual(got, want) {
		t.Fatalf("conversation coverage = %v, want %v", got, want)
	}
	s.attentionMu.Lock()
	attentionAfter := s.residentAttentionTurnIDsLocked()
	s.attentionMu.Unlock()
	if !reflect.DeepEqual(attentionBefore, attentionAfter) {
		t.Fatalf("residentAttentionTurnIDsLocked = %v, want %v", attentionAfter, attentionBefore)
	}
	if _, ok := attentionAfter["att-1"]; !ok {
		t.Fatalf("residentAttentionTurnIDsLocked = %v, want the resident attention id", attentionAfter)
	}
	if got := s.clientMutationTranscriptItems("mut-1", "stable-1"); !reflect.DeepEqual(got, mutationBefore) {
		t.Fatalf("clientMutationTranscriptItems = %#v, want %#v", got, mutationBefore)
	}
	if got := s.hasFoldableHistory(); got != foldableBefore {
		t.Fatalf("hasFoldableHistory = %v, want %v", got, foldableBefore)
	}
}

// TestFoldForceCompact_StubbedHistoryReachesTheSummarizer proves the fold hands
// the summarizer the payloads the sweep dropped: a forced fold's prompt carries
// text that only the transcript still holds.
func TestFoldForceCompact_StubbedHistoryReachesTheSummarizer(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var prompts []string
	record := func(req llm.Request) llm.Response {
		var joined strings.Builder
		for _, msg := range req.Messages {
			joined.WriteString(msg.Text())
			joined.WriteString("\n")
		}
		mu.Lock()
		prompts = append(prompts, joined.String())
		mu.Unlock()
		return llm.Response{Message: llm.Assistant("## Summary\nfolded")}
	}
	s := newSession(t,
		withAdapter(newFakeAdapter("ant", record)),
		withProfile(WithCheapModel(withContextWindow(namedInstanceProfile("ant", "anthropic", "claude-sonnet-4-5"), 200_000), "claude-sonnet-4-5")),
		withDir(t.TempDir()), withStateDir(t.TempDir()))
	// Bulky turns: a fold only summarizes history whose payload is worth
	// replacing, and the summarizer must see the stubbed turn's own text.
	body := strings.Repeat("payload ", 300)
	turns := make([]schema.Turn, 0, 14)
	for i := range 14 {
		text := body
		if i == 0 {
			text = "turn text a " + body
		}
		if i%2 == 0 {
			turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(text)))
		} else {
			turns = append(turns, schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)))
		}
	}
	recordResidentTurns(t, s, turns...)
	sweepResidentHistory(t, s)
	if resident := residentHistoryCopy(s); resident[0].Message.Text() != "" {
		t.Fatalf("the folded history was not stubbed: %q", resident[0].Message.Text())
	}
	if err := s.requestForceCompact("summarize the completed work"); err != nil {
		t.Fatalf("requestForceCompact: %v", err)
	}
	s.applyPendingForceCompact(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(prompts) == 0 {
		t.Fatal("the fold never asked a summarizer")
	}
	for _, prompt := range prompts {
		if strings.Contains(prompt, "turn text a") {
			return
		}
	}
	t.Fatalf("no summarizer prompt carried the stubbed turn's text (%d prompts)", len(prompts))
}
