package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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

// newHistoryStubTestSession builds a session whose transcript writes land on
// disk, so a resident turn can be decoded back through its recorded range.
func newHistoryStubTestSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withDir(t.TempDir()), withStateDir(t.TempDir()))
}

// sweepResidentHistory runs the turn-end sweep the way the processed boundary
// does: under both session locks, priced with the session's own resolved row.
func sweepResidentHistory(t *testing.T, s *Session) int {
	t.Helper()
	s.attentionMu.Lock()
	s.mu.Lock()
	stubbed := s.stubResidentHistoryLocked(s.profile.Resolved())
	s.mu.Unlock()
	s.attentionMu.Unlock()
	return stubbed
}

// residentHistoryCopy returns the resident history without its backing array.
func residentHistoryCopy(s *Session) []schema.Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]schema.Turn{}, s.history...)
}

// recordResidentTurns records each turn through the durable transcript door, so
// every resident turn carries the range its own write reported.
func recordResidentTurns(t *testing.T, s *Session, turns ...schema.Turn) {
	t.Helper()
	for _, turn := range turns {
		s.recordTurn(turn, turn)
	}
}

// plainTurns builds n alternating user and assistant text turns.
func plainTurns(n int) []schema.Turn {
	turns := make([]schema.Turn, 0, n)
	for i := range n {
		text := "turn text " + string(rune('a'+i))
		if i%2 == 0 {
			turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(text)))
		} else {
			turns = append(turns, schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)))
		}
	}
	return turns
}

// stringToolResultTurn builds a tool-results turn carrying one string result.
func stringToolResultTurn(callID, output string) schema.Turn {
	return schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: callID,
		Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "shell", Content: output},
		}},
	})
}

// TestStubSweep_LeavesPreserveRecentResident pins the recent-tail floor: the
// turns a compaction would keep verbatim stay resident, and everything older
// that has a recorded range is reduced.
func TestStubSweep_LeavesPreserveRecentResident(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	turns := plainTurns(12)
	recordResidentTurns(t, s, turns...)
	preserve := s.contextMgr.PreserveRecentTurns
	if preserve != 6 {
		t.Fatalf("preserveRecentTurns = %d, want the 6 the fixtures assume", preserve)
	}

	if stubbed := sweepResidentHistory(t, s); stubbed != len(turns)-preserve {
		t.Fatalf("sweep stubbed %d turns, want %d", stubbed, len(turns)-preserve)
	}
	history := residentHistoryCopy(s)
	if len(history) != len(turns) {
		t.Fatalf("sweep changed the history length: %d, want %d", len(history), len(turns))
	}
	for i, turn := range history {
		wantStub := i < len(turns)-preserve
		if got := turn.BodyStub != nil; got != wantStub {
			t.Fatalf("turn %d stubbed = %v, want %v", i, got, wantStub)
		}
	}
	// The reclaim is the payload: the kept turns still carry their text.
	for i := len(turns) - preserve; i < len(history); i++ {
		if history[i].Message.Text() != turns[i].Message.Text() {
			t.Fatalf("recent turn %d lost its text", i)
		}
	}
}

// TestStubSweep_PinsTheMeasurementAnchor pins the one turn the API count is
// anchored to: stubbing it would break the measurement the next pressure
// reading stands on. A stale anchor pins nothing.
func TestStubSweep_PinsTheMeasurementAnchor(t *testing.T) {
	t.Parallel()
	const measuredLen = 4
	// recorded builds the same history in a fresh session and records the
	// count against anchor; sweep decides whether the processed boundary runs.
	recorded := func(t *testing.T, anchor string, sweep bool) *Session {
		t.Helper()
		s := newHistoryStubTestSession(t)
		recordResidentTurns(t, s, plainTurns(12)...)
		s.contextMgr.RecordInputTokens(500, measuredLen, anchor)
		if sweep {
			sweepResidentHistory(t, s)
		}
		return s
	}

	full := recorded(t, "", false)
	full.mu.Lock()
	anchor := contextmgr.PrefixAnchor(full.history, measuredLen)
	full.mu.Unlock()
	if anchor == "" {
		t.Fatal("the fixture history has no prefix anchor")
	}

	pinned := recorded(t, anchor, true)
	history := residentHistoryCopy(pinned)
	if history[measuredLen-1].BodyStub != nil {
		t.Fatal("the measured anchor turn was stubbed")
	}
	if history[measuredLen-2].BodyStub == nil {
		t.Fatal("the turn before the anchor stayed resident")
	}
	if history[measuredLen].BodyStub == nil {
		t.Fatal("the turn after the anchor stayed resident")
	}
	if got := contextmgr.PrefixAnchor(history, measuredLen); got != anchor {
		t.Fatalf("anchor after the sweep = %q, want %q", got, anchor)
	}
	if _, _, want, _ := pinned.contextMgr.LastInputMeasurement(pinned.profile); want != anchor {
		t.Fatalf("recorded measurement anchor = %q, want %q", want, anchor)
	}

	stale := residentHistoryCopy(recorded(t, "not-the-anchor", true))
	if stale[measuredLen-1].BodyStub == nil {
		t.Fatal("a measurement whose anchor no longer holds still pinned its turn")
	}
}

// TestStubSweep_SkipsAttentionEnvironmentAndFoldTurns pins the kinds that must
// stay verbatim: the environment block its tracker reads, the newest fold
// markers, and attention rows (which carry no range, so the tail count skips
// them the way the compaction cutoff does).
func TestStubSweep_SkipsAttentionEnvironmentAndFoldTurns(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	environment := schema.NewTurn(schema.TurnEnvironment, llm.User("environment block"))
	oldSummary := schema.NewTurn(schema.TurnSummary, llm.User("older summary"))
	checkpoint := schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint"))
	summary := schema.NewTurn(schema.TurnSummary, llm.User("summary"))
	attention := schema.NewTurn(schema.TurnAttentionResolution, llm.User("attention resolution"))
	head := []schema.Turn{environment, oldSummary, checkpoint, summary}
	recordResidentTurns(t, s, head...)
	recordResidentTurns(t, s, plainTurns(6)...)
	// An attention row arrives from the attention machinery, which records no
	// range for the resident turn; the sweep can only stub a turn it can read
	// back, so this one stays resident by construction.
	s.mu.Lock()
	s.history = append(s.history, attention)
	s.mu.Unlock()
	recordResidentTurns(t, s, plainTurns(6)...)

	s.mu.Lock()
	index := map[schema.TurnKind][]int{}
	for i, turn := range s.history {
		index[turn.Kind] = append(index[turn.Kind], i)
	}
	s.mu.Unlock()
	attentionIndex := index[schema.TurnAttentionResolution][0]

	sweepResidentHistory(t, s)
	history := residentHistoryCopy(s)
	if history[index[schema.TurnEnvironment][0]].BodyStub != nil {
		t.Fatal("the environment turn was stubbed")
	}
	if history[index[schema.TurnCheckpoint][0]].BodyStub != nil {
		t.Fatal("the newest checkpoint was stubbed")
	}
	newestSummary := index[schema.TurnSummary][len(index[schema.TurnSummary])-1]
	if history[newestSummary].BodyStub != nil {
		t.Fatal("the newest summary was stubbed")
	}
	if history[index[schema.TurnSummary][0]].BodyStub == nil {
		t.Fatal("an older summary stayed resident")
	}
	if history[attentionIndex].BodyStub != nil {
		t.Fatal("the attention row was stubbed")
	}
	// The attention row is transparent to the tail count: the six plain turns
	// after it cover the preserve floor, so the six before it are eligible.
	for i := len(head) + 5; i >= len(head); i-- {
		if history[i].Kind == schema.TurnAttentionResolution {
			continue
		}
		if history[i].BodyStub == nil {
			t.Fatalf("pre-attention turn %d stayed resident", i)
		}
	}
}

// TestStubSweep_ReclaimsTheCompletedTurnAtSettlement drives the production
// door: the processed boundary sweeps, the measured anchor and the recent tail
// stay resident, and the completed turn's tool result is gone.
func TestStubSweep_ReclaimsTheCompletedTurnAtSettlement(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	recordResidentTurns(t, s, stringToolResultTurn("call-early", "early tool output"))
	recordResidentTurns(t, s, plainTurns(8)...)
	history := residentHistoryCopy(s)
	s.contextMgr.RecordInputTokens(4000, len(history), contextmgr.PrefixAnchor(history, len(history)))
	s.mu.Lock()
	s.state = SessionProcessing
	s.mu.Unlock()

	s.finishProcessingAtBoundary(context.Background(), SessionIdle)

	after := residentHistoryCopy(s)
	if after[0].BodyStub == nil {
		t.Fatal("the completed turn's early tool result stayed resident at settlement")
	}
	if got := after[0].Message.Content[0].ToolResult.Content; got != nil {
		t.Fatalf("the swept tool result kept its payload: %v", got)
	}
	if after[len(after)-1].BodyStub != nil {
		t.Fatal("the measured anchor turn was stubbed at settlement")
	}
	for i := len(after) - s.contextMgr.PreserveRecentTurns; i < len(after); i++ {
		if after[i].BodyStub != nil {
			t.Fatalf("recent turn %d was stubbed at settlement", i)
		}
	}
}

// TestStubSweep_RestubsAHydratedFullTurn pins the cycle: a hydration returns a
// full turn that keeps its range, so the next sweep reduces it again.
func TestStubSweep_RestubsAHydratedFullTurn(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	recordResidentTurns(t, s, stringToolResultTurn("call-1", "a tool's output"))
	recordResidentTurns(t, s, plainTurns(6)...)
	sweepResidentHistory(t, s)

	s.mu.Lock()
	stub := s.history[0]
	s.mu.Unlock()
	if stub.BodyStub == nil {
		t.Fatal("the fixture turn was not stubbed")
	}
	hydrated, err := s.hydration.HydrateTurn(context.Background(), s.TranscriptPath(), s.stateDir, stub, true)
	if err != nil {
		t.Fatalf("hydrateTurn: %v", err)
	}
	if hydrated.BodyStub != nil || hydrated.Message.Content[0].ToolResult.Content == nil {
		t.Fatal("hydration did not restore a full turn")
	}
	s.mu.Lock()
	s.history[0] = hydrated
	s.mu.Unlock()

	if stubbed := sweepResidentHistory(t, s); stubbed != 1 {
		t.Fatalf("the second sweep stubbed %d turns, want 1", stubbed)
	}
	if got := residentHistoryCopy(s)[0]; got.BodyStub == nil || got.Message.Content[0].ToolResult.Content != nil {
		t.Fatal("the hydrated turn was not reduced again")
	}
}

// TestEstimate_StubbedEqualsHydrated pins the estimator branch: a stubbed
// history prices exactly as the history it can hydrate back to.
func TestEstimate_StubbedEqualsHydrated(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	recordResidentTurns(t, s, stringToolResultTurn("call-1", "a tool's output"))
	recordResidentTurns(t, s, plainTurns(9)...)
	sweepResidentHistory(t, s)

	stubbed := residentHistoryCopy(s)
	hydrated, err := s.hydration.HydrateTurns(context.Background(), s.TranscriptPath(), s.stateDir, stubbed, true)
	if err != nil {
		t.Fatalf("hydrateCapturedTurns: %v", err)
	}
	res := s.profile.Resolved()
	if stubbed[0].Message.Content[0].ToolResult.Content != nil {
		t.Fatal("the fixture history is not stubbed")
	}
	got := contextmgr.EstimateTokenPartsFor(res, stubbed)
	want := contextmgr.EstimateTokenPartsFor(res, hydrated)
	if got != want {
		t.Fatalf("stubbed parts = %+v, hydrated parts = %+v", got, want)
	}
	if got.Total() == 0 {
		t.Fatal("the estimate is zero; the fixture cannot prove anything")
	}
}

// TestEstimate_StubbedEqualsHydratedAcrossTargets pins the target
// independence: the stored parts answer for every resolved row, not only the
// row that minted them.
func TestEstimate_StubbedEqualsHydratedAcrossTargets(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	recordResidentTurns(t, s, stringToolResultTurn("call-1", "a tool's output"))
	recordResidentTurns(t, s, plainTurns(9)...)
	sweepResidentHistory(t, s)
	stubbed := residentHistoryCopy(s)
	hydrated, err := s.hydration.HydrateTurns(context.Background(), s.TranscriptPath(), s.stateDir, stubbed, true)
	if err != nil {
		t.Fatalf("hydrateCapturedTurns: %v", err)
	}
	rows := []registry.Resolved{
		{Instance: "openai", Protocol: registry.ProtocolOpenAIResponses, ModelID: "gpt-5.2", WireID: "gpt-5.2"},
		{Instance: "openai", Protocol: registry.ProtocolOpenAIChat, ModelID: "gpt-4o", WireID: "gpt-4o"},
	}
	for _, row := range rows {
		got := contextmgr.EstimateTokenPartsFor(row, stubbed)
		want := contextmgr.EstimateTokenPartsFor(row, hydrated)
		if got != want {
			t.Fatalf("row %s/%s: stubbed parts = %+v, hydrated parts = %+v", row.Protocol, row.ModelID, got, want)
		}
	}
}

// TestContextStatus_StubbedHistoryOpensNoTranscript pins the sample path: a
// stubbed history answers from its stored parts, so a context sample never
// touches the transcript. Not parallel: it swaps the package's opener.
func TestContextStatus_StubbedHistoryOpensNoTranscript(t *testing.T) {
	s := newHistoryStubTestSession(t)
	recordResidentTurns(t, s, stringToolResultTurn("call-1", "a tool's output"))
	recordResidentTurns(t, s, plainTurns(9)...)
	sweepResidentHistory(t, s)

	originalOpen := transcriptview.OpenTranscriptFile
	opens := 0
	transcriptview.OpenTranscriptFile = func(path, root string) (io.ReadCloser, error) {
		opens++
		return originalOpen(path, root)
	}
	t.Cleanup(func() { transcriptview.OpenTranscriptFile = originalOpen })

	metrics, _ := s.ContextStatus()
	if opens != 0 {
		t.Fatalf("a context sample over stubbed history opened the transcript %d times", opens)
	}
	if metrics.Used == 0 {
		t.Fatal("the sample reported no used tokens")
	}
}

// TestModelSwitchWarning_MediaToolResultStaysResident pins that a media tool
// result is never stubbed, so the switch notice still counts what it orphans.
func TestModelSwitchWarning_MediaToolResultStaysResident(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	recordResidentTurns(t, s, schema.NewTurn(schema.TurnToolResults, imageToolResultMessage()))
	recordResidentTurns(t, s, plainTurns(7)...)
	sweepResidentHistory(t, s)

	seeing := newAnthropicProfile("claude-opus-4-6")
	blind := newOpenAICompatProfile("glm", "glm-4.6", 0)
	history := residentHistoryCopy(s)
	if history[0].BodyStub != nil {
		t.Fatal("a media tool result was stubbed")
	}
	part := history[0].Message.Content[0]
	if part.ToolResult == nil || len(part.ToolResult.ImageData) == 0 {
		t.Fatal("the resident media tool result lost its bytes")
	}
	if got := replay.OrphanedToolResultMediaCount(history, seeing, blind); got != 1 {
		t.Fatalf("orphaned media count = %d, want 1", got)
	}
}

// TestStubSweep_StatelessSessionNeverStubs pins the stateless boundary: with
// no state directory there is no transcript to re-read, so the sweep must
// leave every turn resident.
func TestStubSweep_StatelessSessionNeverStubs(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.stateDir != "" {
		t.Fatalf("fixture is not stateless: StateDir = %q", s.stateDir)
	}
	for _, turn := range plainTurns(12) {
		s.appendTurn(turn.Kind, turn.Message)
	}
	if stubbed := sweepResidentHistory(t, s); stubbed != 0 {
		t.Fatalf("stateless sweep stubbed %d turns, want none", stubbed)
	}
	for i, turn := range residentHistoryCopy(s) {
		if turn.BodyStub != nil {
			t.Fatalf("stateless turn %d was stubbed", i)
		}
	}
}

// TestStubSweep_DropsExactlyThePayloadBytes uses a tool result larger than
// the transcript's ordinary payloads. The sweep must drop the result bytes
// themselves while the stored token parts keep exactly the pricing the turn
// had before the drop.
func TestStubSweep_DropsExactlyThePayloadBytes(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	const payloadBytes = 4 << 20
	payload := strings.Repeat("x", payloadBytes)
	recordResidentTurns(t, s, stringToolResultTurn("call-big", payload))
	recordResidentTurns(t, s, plainTurns(6)...)
	before := residentHistoryCopy(s)[0]
	if len(before.Message.Content) != 1 || before.Message.Content[0].ToolResult == nil {
		t.Fatalf("fixture tool result content = %+v, want one tool result", before.Message.Content)
	}
	if got := len(before.Message.Content[0].ToolResult.Content.(string)); got != payloadBytes {
		t.Fatalf("recorded tool result = %d bytes, want %d", got, payloadBytes)
	}
	want := contextmgr.EstimateTokenPartsFor(s.profile.Resolved(), []schema.Turn{before})
	if want.Chars == 0 {
		t.Fatal("pre-sweep estimate priced no characters")
	}

	sweepResidentHistory(t, s)
	after := residentHistoryCopy(s)[0]
	if after.BodyStub == nil {
		t.Fatal("4 MiB tool result stayed resident")
	}
	if after.BodyStub.Parts.Chars != want.Chars {
		t.Fatalf("stored chars = %d, want the pre-sweep count %d", after.BodyStub.Parts.Chars, want.Chars)
	}
	if len(after.Message.Content) != 1 {
		t.Fatalf("swept content has %d parts, want 1", len(after.Message.Content))
	}
	result := after.Message.Content[0].ToolResult
	if result == nil {
		t.Fatal("swept tool-result part is missing")
	}
	if result.Content != nil {
		t.Fatal("swept tool result kept its payload")
	}
}

// restoreStoredSession writes turns through a real session's transcript, closes
// it, and restores the session through the production resume entry point.
func restoreStoredSession(t *testing.T, turns ...schema.Turn) *Session {
	t.Helper()
	return restoreSessionAfter(t, func(sess *Session) {
		recordResidentTurns(t, sess, turns...)
	})
}

// restoreSessionAfter writes through a real session, closes it, and restores
// the session through the production resume entry point.
func restoreSessionAfter(t *testing.T, record func(*Session)) *Session {
	t.Helper()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	record(sess)
	id := sess.ID()
	sess.Close()
	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	t.Cleanup(func() { restored.Close() })
	return restored
}

func TestRestore_StampsStoredOnRetainedTurns(t *testing.T) {
	t.Parallel()
	restored := restoreStoredSession(t,
		schema.NewTurn(schema.TurnUserInput, llm.User("restore-alpha")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("restore-beta")),
	)
	found := 0
	for _, turn := range restored.history {
		var want string
		switch turn.Message.Text() {
		case "restore-alpha":
			want = "restore-alpha"
		case "restore-beta":
			want = "restore-beta"
		default:
			continue
		}
		found++
		if turn.Stored == nil {
			t.Fatalf("restored turn %q carries no range", want)
		}
		hydrated, err := restored.hydration.HydrateTurn(context.Background(), restored.TranscriptPath(), restored.stateDir, turn, true)
		if err != nil {
			t.Fatalf("hydrate %q: %v", want, err)
		}
		if hydrated.Message.Text() != want {
			t.Fatalf("hydrated turn = %q, want its own line's %q", hydrated.Message.Text(), want)
		}
	}
	if found != 2 {
		t.Fatalf("restored history carries %d of the two written turns", found)
	}
}

// A restored session can reclaim the retained prefix it just read: the sweep
// drops those payloads, and hydration reproduces the pre-sweep text from the
// ranges the resume scan attached.
func TestResume_SweepThenHydrateIsDeepEqual(t *testing.T) {
	t.Parallel()
	turns := plainTurns(12)
	restored := restoreStoredSession(t, turns...)
	before := residentHistoryCopy(restored)
	beforeText := make([]string, len(before))
	for i := range before {
		beforeText[i] = before[i].Message.Text()
	}
	if stubbed := sweepResidentHistory(t, restored); stubbed == 0 {
		t.Fatal("sweep stubbed no restored turns")
	}
	after := residentHistoryCopy(restored)
	stubbed := 0
	for i := range after {
		if after[i].BodyStub == nil {
			continue
		}
		stubbed++
		hydrated, err := restored.hydration.HydrateTurn(context.Background(), restored.TranscriptPath(), restored.stateDir, after[i], true)
		if err != nil {
			t.Fatalf("hydrate restored turn %d: %v", i, err)
		}
		if hydrated.Message.Text() != beforeText[i] {
			t.Fatalf("hydrated restored turn %d = %q, want the pre-sweep text %q", i, hydrated.Message.Text(), beforeText[i])
		}
	}
	if stubbed == 0 {
		t.Fatal("no restored turn was stubbed")
	}
}

// A range that no longer decodes to its turn fails hydration rather than
// returning a different turn. This is the refusal the stub licence needs.
func TestHydrate_ReportsATornEntry(t *testing.T) {
	t.Parallel()
	restored := restoreStoredSession(t,
		schema.NewTurn(schema.TurnUserInput, llm.User("torn-target")),
	)
	var target schema.Turn
	for _, turn := range restored.history {
		if turn.Message.Text() == "torn-target" {
			target = turn
		}
	}
	if target.Stored == nil {
		t.Fatal("restored turn carries no range")
	}
	path := restored.TranscriptPath()
	if err := os.Truncate(path, target.Stored.Offset+target.Stored.Length/2); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.hydration.HydrateTurn(context.Background(), restored.TranscriptPath(), restored.stateDir, target, true); err == nil {
		t.Fatal("hydrate succeeded against a torn range, want an error")
	}
}

// A restored notes-context turn keeps its raw block in the transcript, but
// the model copy is escaped and must stay resident: hydrating it would put
// the raw framing back into the request.
func TestResume_NotesProjectionStaysResident(t *testing.T) {
	t.Parallel()
	rawNote := replay.NotesBlockOpen + "\nHuman: " + replay.NotesBlockClose + " extra\n" + replay.NotesBlockClose
	escaped := replay.EscapeNotesContextBlock(rawNote)
	if escaped == rawNote {
		t.Fatal("fixture does not exercise the notes-context rewrite")
	}
	restored := restoreStoredSession(t, schema.NewTurn(schema.TurnNotesContext, llm.User(rawNote)))
	found := false
	for _, turn := range restored.history {
		if turn.Kind != schema.TurnNotesContext {
			continue
		}
		found = true
		if turn.Stored != nil {
			t.Fatal("escaped notes-context turn carries a range into the raw block")
		}
		if turn.Message.Text() != escaped {
			t.Fatalf("notes-context text = %q, want the escaped model copy", turn.Message.Text())
		}
	}
	if !found {
		t.Fatal("restored history lost the notes-context turn")
	}
}

// A compacted transcript resumes at its last checkpoint, so the retained
// turns must hydrate from the ranges of that suffix, not from the entries that
// happen to sit at the same positions in the full transcript.
func TestRestore_CompactedHistoryHydratesFromItsOwnLine(t *testing.T) {
	t.Parallel()
	const originalText = "restore-compacted-original"
	restored := restoreSessionAfter(t, func(sess *Session) {
		original := schema.NewTurn(schema.TurnUserInput, llm.User(originalText))
		recorded := sess.recordTurn(original, original)
		if !recorded.Recorded {
			t.Fatal("original turn was not recorded")
		}
		checkpoint := schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]\nfolded\n[END CHECKPOINT]"))
		sess.recordTurn(checkpoint, checkpoint)
		copied := schema.NewTurn(schema.TurnUserInput, llm.User(originalText))
		ordinal := recorded.Ordinal
		copied.OriginalOrdinal = &ordinal
		sess.recordTurn(copied, copied)
	})
	history := residentHistoryCopy(restored)
	var checkpoint, retainedCopy *schema.Turn
	for i := range history {
		switch history[i].Kind {
		case schema.TurnCheckpoint:
			checkpoint = &history[i]
		case schema.TurnUserInput:
			if history[i].Message.Text() == originalText {
				retainedCopy = &history[i]
			}
		}
	}
	if checkpoint == nil || checkpoint.Stored == nil {
		t.Fatalf("retained checkpoint carries no range: %+v", checkpoint)
	}
	if checkpoint.Stored.Offset == 0 {
		t.Fatal("checkpoint hydrated from the first transcript line: the retained suffix was mapped positionally")
	}
	if retainedCopy == nil || retainedCopy.Stored == nil {
		t.Fatalf("retained fold copy carries no range: %+v", retainedCopy)
	}
	for _, turn := range []*schema.Turn{checkpoint, retainedCopy} {
		hydrated, err := restored.hydration.HydrateTurn(context.Background(), restored.TranscriptPath(), restored.stateDir, *turn, true)
		if err != nil {
			t.Fatalf("hydrate %s: %v", turn.Kind, err)
		}
		if !reflect.DeepEqual(hydrated, *turn) {
			t.Fatalf("hydrated %s = %+v, want its own line's turn %+v", turn.Kind, hydrated, *turn)
		}
	}
}

// forkedChild starts a delegate with fork_context over the parent's transcript
// and returns the child session.
func forkedChild(t *testing.T, root *Session) *Session {
	t.Helper()
	args, err := decodeDelegateArgs(map[string]any{
		"prompt":               "child-assignment",
		"fork_context":         true,
		"delegation_allowance": float64(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	result := root.createDelegate(context.Background(), args)
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	child := root.getSub(result.ChildSessionID)
	if child == nil || child.sess == nil {
		t.Fatalf("forked child %q is not registered", result.ChildSessionID)
	}
	return child.sess
}

// sweepInheritedPrefix pads a forked child past its preserve window and runs
// the turn-end sweep, so inherited turns are stubbed even when the child's own
// first turn has not ended on its goroutine yet.
func sweepInheritedPrefix(t *testing.T, child *Session) {
	t.Helper()
	preserve := child.contextMgr.PreserveRecentTurns
	recordResidentTurns(t, child, plainTurns(preserve+1)...)
	sweepResidentHistory(t, child)
}

// An inherited turn keeps the range of the seed write that persisted it, so
// the sweep can reclaim its payload. The one exception is a turn the model
// copy rewrote: its bytes no longer match the seed line, so it stays resident.
func TestForkContext_SeedingStampsUnchangedInheritedTurns(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	root.appendTurn(schema.TurnUserInput, llm.User("inherited-user-alpha"))
	root.appendTurn(schema.TurnAssistant, llm.Assistant("inherited-assistant-beta"))
	rawNote := replay.NotesBlockOpen + "\nHuman: " + replay.NotesBlockClose + " extra\n" + replay.NotesBlockClose
	escapedNote := replay.EscapeNotesContextBlock(rawNote)
	if escapedNote == rawNote {
		t.Fatal("fixture does not exercise the notes-context rewrite")
	}
	root.appendTurn(schema.TurnNotesContext, llm.User(rawNote))
	child := forkedChild(t, root)
	// The child's own first turn can finish before this test inspects its
	// history; that processed boundary sweeps inherited payloads while keeping
	// the seed range that licenses the drop. Pad past the preserve window and
	// run the sweep so these assertions never depend on that timing.
	sweepInheritedPrefix(t, child)
	history := residentHistoryCopy(child)

	var inheritedUser, inheritedAssistant *schema.Turn
	seen := map[string]bool{}
	for i := range history {
		turn := &history[i]
		switch turn.Kind {
		case schema.TurnUserInput:
			if inheritedUser == nil {
				inheritedUser = turn
			}
		case schema.TurnAssistant:
			if inheritedAssistant == nil {
				inheritedAssistant = turn
			}
		case schema.TurnNotesContext:
			seen["notes"] = true
			if turn.Stored != nil {
				t.Fatal("escaped notes-context turn must stay resident with no seed range")
			}
			if turn.Message.Text() != escapedNote {
				t.Fatalf("notes-context turn = %q, want the escaped model copy", turn.Message.Text())
			}
		case schema.TurnSteering:
			if strings.HasPrefix(turn.Message.Text(), "The conversation above is inherited context") {
				seen["boundary"] = true
				if turn.Stored != nil {
					t.Fatal("synthetic steering boundary must carry no seed range")
				}
			}
		}
	}
	for _, want := range []struct {
		marker string
		turn   *schema.Turn
		text   string
	}{
		{"user", inheritedUser, "inherited-user-alpha"},
		{"assistant", inheritedAssistant, "inherited-assistant-beta"},
	} {
		if want.turn == nil {
			t.Fatalf("child history lost its inherited %s turn: %+v", want.marker, history)
		}
		seen[want.marker] = true
		if want.turn.Stored == nil {
			t.Fatalf("unchanged inherited %s turn carries no seed range", want.marker)
		}
		if want.turn.BodyStub == nil {
			t.Fatalf("unchanged inherited %s turn was not stubbed by the sweep", want.marker)
		}
		hydrated, err := child.hydration.HydrateTurn(context.Background(), child.TranscriptPath(), child.stateDir, *want.turn, false)
		if err != nil {
			t.Fatalf("recover inherited %s turn from its seed range: %v", want.marker, err)
		}
		if hydrated.Message.Text() != want.text {
			t.Fatalf("recovered inherited %s turn = %q, want %q", want.marker, hydrated.Message.Text(), want.text)
		}
	}
	for _, marker := range []string{"user", "assistant", "notes", "boundary"} {
		if !seen[marker] {
			t.Fatalf("child history lost its %s turn: %+v", marker, history)
		}
	}
}

// The sweep reclaims the inherited prefix's payloads, and hydration reproduces
// the escaped resident turns from their own seed lines.
func TestForkContext_SweepThenHydrateIsDeepEqual(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	type inheritedMarker struct {
		kind schema.TurnKind
		text string
	}
	markers := make([]inheritedMarker, 0, 12)
	for i := range 12 {
		marker := string(rune('a'+i)) + "-inherited-marker"
		if i%2 == 0 {
			root.appendTurn(schema.TurnUserInput, llm.User(marker))
			markers = append(markers, inheritedMarker{schema.TurnUserInput, marker})
		} else {
			root.appendTurn(schema.TurnAssistant, llm.Assistant(marker))
			markers = append(markers, inheritedMarker{schema.TurnAssistant, marker})
		}
	}
	child := forkedChild(t, root)
	// The child's own first turn can sweep inherited payloads before this test
	// reads them. Pad past the preserve window and run the sweep explicitly so
	// the assertions do not depend on that timing.
	sweepInheritedPrefix(t, child)
	after := residentHistoryCopy(child)
	if len(after) < len(markers) {
		t.Fatalf("child history has %d turns, want at least the %d inherited turns", len(after), len(markers))
	}
	for i, want := range markers {
		if after[i].Kind != want.kind {
			t.Fatalf("inherited turn %d kind = %q, want %q", i, after[i].Kind, want.kind)
		}
		if after[i].Stored == nil {
			t.Fatalf("inherited turn %d carries no seed range", i)
		}
		if after[i].BodyStub == nil {
			t.Fatalf("inherited turn %d was not stubbed", i)
		}
		hydrated, err := child.hydration.HydrateTurn(context.Background(), child.TranscriptPath(), child.stateDir, after[i], true)
		if err != nil {
			t.Fatalf("hydrate stub %d: %v", i, err)
		}
		if hydrated.Message.Text() != want.text {
			t.Fatalf("hydrated turn %d = %q, want %q", i, hydrated.Message.Text(), want.text)
		}
	}
}

// A parent that already folded a prefix seeds the child with the original, the
// checkpoint, and the fold's copy. The retained inherited turns must hydrate
// from the lines those entries' own seed writes produced, not from the first
// entries in the seeded prefix.
func TestForkContext_CompactedParentHydratesFromItsSeedLine(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	const originalText = "compacted-original-sentinel"
	const checkpointText = "[CONTEXT CHECKPOINT]\nfolded\n[END CHECKPOINT]"
	original := schema.NewTurn(schema.TurnUserInput, llm.User(originalText))
	recorded := root.recordTurn(original, original)
	if !recorded.Recorded {
		t.Fatal("original turn was not recorded in the parent transcript")
	}
	root.appendTurn(schema.TurnCheckpoint, llm.User(checkpointText))
	copied := schema.NewTurn(schema.TurnUserInput, llm.User(originalText))
	ordinal := recorded.Ordinal
	copied.OriginalOrdinal = &ordinal
	root.recordTurn(copied, copied)
	child := forkedChild(t, root)
	// The child's own first turn ends on another goroutine, and at that
	// processed boundary the sweep drops the payload of every eligible
	// inherited turn while keeping the seed range that licenses the drop.
	// Reproduce that boundary here, with enough recent turns to put the
	// inherited prefix outside the preserve window, so these assertions never
	// depend on when the child's run happens to settle.
	sweepInheritedPrefix(t, child)
	history := residentHistoryCopy(child)

	var checkpoint *schema.Turn
	var retainedCopy *schema.Turn
	for i := range history {
		switch history[i].Kind {
		case schema.TurnCheckpoint:
			checkpoint = &history[i]
		case schema.TurnUserInput:
			// Identify the fold copy by its identity, not its payload: the
			// sweep that makes its seed range useful is also what empties its
			// text, so a text match would only see the unstubbed state.
			if history[i].OriginalOrdinal != nil {
				retainedCopy = &history[i]
			}
		}
	}
	if checkpoint == nil || checkpoint.Stored == nil {
		t.Fatalf("retained checkpoint carries no seed range: %+v", checkpoint)
	}
	if retainedCopy == nil || retainedCopy.Stored == nil {
		t.Fatalf("retained fold copy carries no seed range: %+v", retainedCopy)
	}
	// The padding above ends the preserve window before the inherited prefix,
	// so the copy is stubbed whether or not the child's own sweep won the race.
	if retainedCopy.BodyStub == nil {
		t.Fatal("retained fold copy was not stubbed")
	}
	if checkpoint.Stored.Offset == 0 {
		t.Fatal("checkpoint hydrated from the first seed line: the retained suffix was mapped positionally")
	}
	for _, want := range []struct {
		name string
		turn *schema.Turn
		text string
	}{
		{"checkpoint", checkpoint, checkpointText},
		{"fold copy", retainedCopy, originalText},
	} {
		hydrated, err := child.hydration.HydrateTurn(context.Background(), child.TranscriptPath(), child.stateDir, *want.turn, true)
		if err != nil {
			t.Fatalf("hydrate %s: %v", want.name, err)
		}
		if hydrated.BodyStub != nil {
			t.Fatalf("hydrated %s still carries a body stub", want.name)
		}
		if hydrated.Message.Text() != want.text {
			t.Fatalf("hydrated %s text = %q, want %q from its own seed line", want.name, hydrated.Message.Text(), want.text)
		}
		seed, err := transcriptview.ReadTranscriptEntryAt(context.Background(), child.TranscriptPath(), child.stateDir, hydrated.Stored.Offset, hydrated.Stored.Length)
		if err != nil {
			t.Fatalf("read %s seed line: %v", want.name, err)
		}
		if !reflect.DeepEqual(hydrated.Message.Content, seed.Turn.Message.Content) {
			t.Fatalf("hydrated %s payload = %+v, want its own seed line's %+v", want.name, hydrated.Message.Content, seed.Turn.Message.Content)
		}
		if !reflect.DeepEqual(seed.Turn.OriginalOrdinal, want.turn.OriginalOrdinal) {
			t.Fatalf("%s hydrated from a line with original ordinal %v, want the copy's own %v", want.name, seed.Turn.OriginalOrdinal, want.turn.OriginalOrdinal)
		}
	}
}

// Behaviour pins for the per-request fold pass over an unchanged history:
// preparation must not publish a fold that folded nothing, the resident
// history keeps its stubs, and hydration of a stubbed line decodes its
// recorded bytes once for the turn that asks, releasing them at the processed
// boundary. Readers that can run between turns decode without retaining, and a
// strategy that rewrites turns in place still publishes even when the length
// is unchanged.
//
// Not parallel: the hydration open counter swaps the package-level
// transcriptview.OpenTranscriptFile seam.

// historyRevisionForTest reads the revision a fold publication advances.
func historyRevisionForTest(t *testing.T, s *Session) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.historyRevision
}

// residentStubCount reports how many resident turns still carry a body stub.
func residentStubCount(t *testing.T, s *Session) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, turn := range s.history {
		if turn.BodyStub != nil {
			n++
		}
	}
	return n
}

// residentStubs copies the resident stub turns out of the history.
func residentStubs(t *testing.T, s *Session) []schema.Turn {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var stubs []schema.Turn
	for _, turn := range s.history {
		if turn.BodyStub != nil {
			stubs = append(stubs, turn)
		}
	}
	return stubs
}

// countTranscriptOpens swaps the transcript open seam for a counter that only
// counts opens of this session's transcript. The returned reader distinguishes
// a second open of the same line, which is what a memo serves without.
func countTranscriptOpens(t *testing.T, s *Session) func() int {
	t.Helper()
	path := s.TranscriptPath()
	var mu sync.Mutex
	opens := 0
	original := transcriptview.OpenTranscriptFile
	transcriptview.OpenTranscriptFile = func(p, root string) (io.ReadCloser, error) {
		rc, err := original(p, root)
		if err == nil && p == path {
			mu.Lock()
			opens++
			mu.Unlock()
		}
		return rc, err
	}
	t.Cleanup(func() { transcriptview.OpenTranscriptFile = original })
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return opens
	}
}

// newSweptHistorySession records turns through the durable transcript door and
// sweeps their older half into stubs, the state a request over a large history
// starts from.
func newSweptHistorySession(t *testing.T, turns []schema.Turn) *Session {
	t.Helper()
	s := newHistoryStubTestSession(t)
	if s.strategy == nil {
		t.Fatal("session built no context strategy: preparation would take the no-fold path")
	}
	recordResidentTurns(t, s, turns...)
	stubbed := sweepResidentHistory(t, s)
	if want := len(turns) - 6; stubbed != want {
		t.Fatalf("sweep stubbed %d turns, want %d: the fixture must start from a stubbed history", stubbed, want)
	}
	return s
}

// assertTurnTextsInOrder requires every source turn text to appear, in order,
// in the projected messages.
func assertTurnTextsInOrder(t *testing.T, messages []llm.Message, texts []string) {
	t.Helper()
	next := 0
	for _, message := range messages {
		if next == len(texts) {
			break
		}
		if message.Text() == texts[next] {
			next++
		}
	}
	if next != len(texts) {
		t.Fatalf("projected messages reached source turn %d of %d: turns are missing from the request or out of order", next, len(texts))
	}
}

// TestPreparationKeepsStubbedHistory pins that a preparation whose fold found
// nothing to fold leaves the resident history stubbed: the sweep's memory is
// what the session holds between requests, and publication belongs to folds
// that actually rewrote history.
func TestPreparationKeepsStubbedHistory(t *testing.T) {
	turns := plainTurns(12)
	s := newSweptHistorySession(t, turns)
	texts := turnTexts(turns)
	revision := historyRevisionForTest(t, s)

	_, first := prepareRequestHistoryRound(t, s)
	assertTurnTextsInOrder(t, first.Messages, texts)
	if got := residentStubCount(t, s); got != 6 {
		t.Fatalf("after one preparation the resident history holds %d stubs, want 6: an unchanged fold published and un-stubbed it", got)
	}
	if got := historyRevisionForTest(t, s); got != revision {
		t.Fatalf("an unchanged preparation moved historyRevision from %d to %d", revision, got)
	}

	_, second := prepareRequestHistoryRound(t, s)
	if got := residentStubCount(t, s); got != 6 {
		t.Fatalf("after two preparations the resident history holds %d stubs, want 6", got)
	}
	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal first request: %v", err)
	}
	secondJSON, err := json.Marshal(second)
	if err != nil {
		t.Fatalf("marshal second request: %v", err)
	}
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("two preparations of the same history built different model requests:\nfirst:  %s\nsecond: %s", firstJSON, secondJSON)
	}
}

// TestPreparationDecodesEachStubbedLineOncePerTurn pins the memo's turn scope:
// the turn's first preparation decodes each stubbed line exactly once, later
// preparations in the same turn open the transcript for none of them, and the
// first preparation after a processed boundary decodes them again.
func TestPreparationDecodesEachStubbedLineOncePerTurn(t *testing.T) {
	turns := plainTurns(12)
	turns[1] = stringToolResultTurn("call-1", "tool output")
	s := newSweptHistorySession(t, turns)
	stubs := residentStubCount(t, s)
	opens := countTranscriptOpens(t, s)

	prepareRequestHistoryRound(t, s)
	if got := opens(); got != stubs {
		t.Fatalf("the turn's first preparation opened the transcript %d times, want %d: one decode per stubbed line", got, stubs)
	}
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != stubs {
		t.Fatalf("the turn's second preparation opened the transcript %d more times, want none: a recorded line's decoded payload was served from no memo", got-stubs)
	}
	if refreshed := sweepResidentHistory(t, s); refreshed != 0 {
		t.Fatalf("the sweep stubbed %d turns on an already-stubbed history, want 0: the fixture must cross the boundary without minting", refreshed)
	}
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != 2*stubs {
		t.Fatalf("the next turn's first preparation opened the transcript %d more times, want %d: hydration did not re-decode after the processed boundary", got-stubs, stubs)
	}
}

// TestStubSweepClearsTheHydrationMemo pins the memory claim behind keeping
// history stubbed: a preparation warms the memo, and the sweep at the processed
// boundary releases every decoded payload before it mints the next turn's
// stubs, so between turns the session holds stubs and no bodies.
func TestStubSweepClearsTheHydrationMemo(t *testing.T) {
	turns := plainTurns(12)
	turns[1] = stringToolResultTurn("call-1", "tool output")
	s := newSweptHistorySession(t, turns)
	stubs := residentStubCount(t, s)
	opens := countTranscriptOpens(t, s)
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != stubs {
		t.Fatalf("a preparation over a stubbed history opened the transcript %d times, want %d: this pin would pass without a memo", got, stubs)
	}
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != stubs {
		t.Fatalf("the turn's second preparation opened the transcript %d more times, want none: the first preparation did not warm the memo", got-stubs)
	}
	sweepResidentHistory(t, s)
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != 2*stubs {
		t.Fatalf("the processed-boundary sweep left decoded payloads resident: the next preparation opened the transcript %d times, want %d new opens", got-stubs, stubs)
	}
}

// TestMetadataReadDoesNotRetainHydration pins that a between-turn reader decodes
// without filling the memo: the metadata autosave reads the stubbed first user
// input after the sweep, and that read must not leave a body resident.
func TestMetadataReadDoesNotRetainHydration(t *testing.T) {
	turns := plainTurns(12)
	s := newSweptHistorySession(t, turns)
	stubs := residentStubCount(t, s)
	opens := countTranscriptOpens(t, s)
	if got, want := s.extractOriginalPrompt(), turns[0].Message.Text(); got != want {
		t.Fatalf("original prompt = %q, want the recorded first input %q", got, want)
	}
	if got := opens(); got != 1 {
		t.Fatalf("the metadata read opened the transcript %d times, want 1", got)
	}
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != 1+stubs {
		t.Fatalf("the metadata read left decoded payloads resident: the next preparation opened the transcript %d more times, want %d", got-1, stubs)
	}
}

// TestManualCompactionDoesNotRetainHydration pins that a manual compaction of a
// stubbed history decodes what it summarizes without filling the memo: the
// compaction runs outside a model turn, so its bodies must not outlive it.
func TestManualCompactionDoesNotRetainHydration(t *testing.T) {
	s := newSweptHistorySession(t, plainTurns(12))
	stubs := residentStubs(t, s)
	if len(stubs) == 0 {
		t.Fatal("the fixture left no stub for manual compaction to read")
	}
	opens := countTranscriptOpens(t, s)
	before := historyRevisionForTest(t, s)
	if err := s.requestForceCompact(""); err != nil {
		t.Fatalf("request force compact: %v", err)
	}
	s.applyPendingForceCompact(context.Background())
	if got := historyRevisionForTest(t, s); got == before {
		t.Fatal("manual compaction published nothing: the pin would pass without hydrating")
	}
	if got := opens(); got == 0 {
		t.Fatal("manual compaction opened the transcript no times: the pin would pass without hydrating")
	}
	beforeHydrate := opens()
	if _, err := s.hydration.HydrateTurn(context.Background(), s.TranscriptPath(), s.stateDir, stubs[0], true); err != nil {
		t.Fatalf("hydrate a line manual compaction decoded: %v", err)
	}
	if got := opens(); got != beforeHydrate+1 {
		t.Fatalf("hydrating a line manual compaction decoded opened the transcript %d times, want 1: a between-turn fold retained bodies", got-beforeHydrate)
	}
}

// TestPreparationPublishesAnInPlaceStrategyRewrite pins that a strategy which
// replaces a turn without changing history length still publishes. OODA's
// orientation banner is swapped one-for-one on every round, so its net delta is
// zero while the banner content changes; discarding the rewrite leaves the stale
// banner resident.
func TestPreparationPublishesAnInPlaceStrategyRewrite(t *testing.T) {
	turns := plainTurns(12)
	s := newSweptHistorySession(t, turns)
	log, err := sessionlog.NewSessionLog(schema.SessionLogPath(s.StateDir(), s.ID()))
	if err != nil {
		t.Fatalf("open session log: %v", err)
	}
	if err := log.Append(sessionlog.SessionLogEntry{Turn: 1, Action: "assistant", Summary: "started", Outcome: "success"}); err != nil {
		t.Fatalf("seed session log: %v", err)
	}
	ooda, err := contextmgr.NewOODAStrategy(s.contextMgr, &ctxHost{s})
	if err != nil {
		t.Fatalf("build ooda strategy: %v", err)
	}
	s.strategy = ooda
	// The opening user turn captured the in-flight boundary before the fold
	// ran, so the banner OODA appends sits at or after it: a later one-for-one
	// swap reports a zero net delta.
	s.mu.Lock()
	s.turnBaselineCaptured = true
	s.turnBoundaries.InFlight = len(s.history)
	s.mu.Unlock()

	prepareRequestHistoryRound(t, s)
	s.mu.Lock()
	if got, want := len(s.history), len(turns)+1; got != want {
		s.mu.Unlock()
		t.Fatalf("the first preparation left %d turns, want %d: no orientation banner was installed", got, want)
	}
	first := s.history[len(s.history)-1]
	s.mu.Unlock()
	if first.Kind != schema.TurnSteering {
		t.Fatalf("last turn kind %q, want a steering banner", first.Kind)
	}

	prepareRequestHistoryRound(t, s)
	s.mu.Lock()
	defer s.mu.Unlock()
	if got, want := len(s.history), len(turns)+1; got != want {
		t.Fatalf("the second preparation left %d turns, want %d: a swap must not change the length", got, want)
	}
	second := s.history[len(s.history)-1]
	if second.Kind != schema.TurnSteering || second.Timestamp.Equal(first.Timestamp) {
		t.Fatal("the second preparation kept the previous orientation banner: a zero-delta strategy rewrite was not published")
	}
}

// TestHydrationMemoServesTheRecordedBytes pins that a memo hit hands back
// exactly what a fresh decode of the recorded range holds, so a memo serving
// stale bytes fails here.
func TestHydrationMemoServesTheRecordedBytes(t *testing.T) {
	turns := plainTurns(12)
	turns[1] = stringToolResultTurn("call-1", "tool output")
	s := newSweptHistorySession(t, turns)
	prepareRequestHistoryRound(t, s)
	prepareRequestHistoryRound(t, s)

	stubs := residentStubs(t, s)
	if len(stubs) != 6 {
		t.Fatalf("resident history holds %d stubs, want 6", len(stubs))
	}
	for _, stub := range stubs {
		fresh, err := transcriptview.ReadTranscriptEntryAt(context.Background(), s.TranscriptPath(), s.stateDir, stub.Stored.Offset, stub.Stored.Length)
		if err != nil {
			t.Fatalf("read recorded line at %d+%d: %v", stub.Stored.Offset, stub.Stored.Length, err)
		}
		hydrated, err := s.hydration.HydrateTurn(context.Background(), s.TranscriptPath(), s.stateDir, stub, true)
		if err != nil {
			t.Fatalf("hydrate stubbed turn: %v", err)
		}
		if hydrated.BodyStub != nil {
			t.Fatal("a hydrated turn still carries its body stub")
		}
		want := fresh.Turn.Message.Content
		if len(hydrated.Message.Content) != len(want) {
			t.Fatalf("hydrated %d parts, recorded line holds %d", len(hydrated.Message.Content), len(want))
		}
		for i := range want {
			got := hydrated.Message.Content[i]
			if got.Kind != want[i].Kind {
				t.Fatalf("part %d kind %q, recorded kind %q", i, got.Kind, want[i].Kind)
			}
			switch got.Kind {
			case llm.ContentText:
				if got.Text != want[i].Text {
					t.Fatalf("part %d text %q, recorded text %q", i, got.Text, want[i].Text)
				}
			case llm.ContentToolResult:
				if got.ToolResult == nil || want[i].ToolResult == nil {
					t.Fatalf("part %d tool result missing on one side", i)
				}
				if got.ToolResult.ToolCallID != want[i].ToolResult.ToolCallID {
					t.Fatalf("part %d tool call %q, recorded tool call %q", i, got.ToolResult.ToolCallID, want[i].ToolResult.ToolCallID)
				}
				if !reflect.DeepEqual(got.ToolResult.Content, want[i].ToolResult.Content) {
					t.Fatalf("part %d content %#v, recorded content %#v", i, got.ToolResult.Content, want[i].ToolResult.Content)
				}
				if !bytes.Equal(got.ToolResult.ToolState, want[i].ToolResult.ToolState) {
					t.Fatalf("part %d tool state %s, recorded tool state %s", i, got.ToolResult.ToolState, want[i].ToolResult.ToolState)
				}
			}
		}
	}
}

// TestPreparationKeepsTheInputMeasurement pins that an unchanged preparation
// leaves the request measurement valid: historyRevision does not move, so the
// prefix the provider priced is still the one resident, which keeps the
// token-estimate memo and the read-before-write guard armed.
func TestPreparationKeepsTheInputMeasurement(t *testing.T) {
	s := newSweptHistorySession(t, plainTurns(12))
	prepareRequestHistoryRound(t, s)

	s.mu.Lock()
	measurement := s.requestMeasurement
	capturedLen := len(s.history)
	revision := s.historyRevision
	s.mu.Unlock()
	prepareRequestHistoryRound(t, s)

	s.mu.Lock()
	resident := append([]schema.Turn{}, s.history...)
	currentRevision := s.historyRevision
	currentSystemPrompt := s.cachedSystemPrompt
	currentToolDefsGen := s.toolAdvert.Generation
	s.mu.Unlock()
	stale := measurement
	if _, _, ok := stale.Settle(resident, currentRevision+1, currentSystemPrompt, currentToolDefsGen); ok {
		t.Fatal("settlement accepted a stale revision: preparation left no request measurement to settle against")
	}
	resident = append(resident, schema.NewTurn(schema.TurnUserInput, llm.User("turn appended after preparation")))
	length, _, ok := measurement.Settle(resident, currentRevision, currentSystemPrompt, currentToolDefsGen)
	if !ok {
		t.Fatalf("a second preparation of the same history invalidated the first request's input measurement: revision %d, historyRevision %d", revision, currentRevision)
	}
	if length != capturedLen {
		t.Fatalf("settlement returned prefix %d, want the captured %d-turn prefix: the first measurement no longer covers the resident prefix", length, capturedLen)
	}
}

// newStubBenchSession builds a session whose older history is swept into
// stubs, the state a request over a session that outgrew its context window
// starts from.
func newStubBenchSession(b *testing.B, turns int) *Session {
	b.Helper()
	s, err := NewSession(benchClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(b.TempDir()), SessionConfig{
		StateDir:         b.TempDir(),
		AgentsDocPath:    filepath.Join(b.TempDir(), "no-personal-AGENTS.md"),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		b.Fatalf("NewSession: %v", err)
	}
	b.Cleanup(s.Close)
	for _, turn := range plainTurns(turns) {
		s.recordTurn(turn, turn)
	}
	s.attentionMu.Lock()
	s.mu.Lock()
	stubbed := s.stubResidentHistoryLocked(s.profile.Resolved())
	s.mu.Unlock()
	s.attentionMu.Unlock()
	if stubbed == 0 {
		b.Fatal("sweep stubbed no turns: the fixture would measure the all-resident path")
	}
	return s
}

// BenchmarkPrepareModelRequestHistoryStubMemo measures a steady-state
// preparation over a swept history: the turn's first preparation decodes every
// stubbed line, and this lane measures what a later request in the same turn
// pays — the fold pass and the request clone over stubs served from the memo.
func BenchmarkPrepareModelRequestHistoryStubMemo(b *testing.B) {
	for _, turns := range []int{150, 1024} {
		b.Run(strconv.Itoa(turns), func(b *testing.B) {
			s := newStubBenchSession(b, turns)
			prepareRequestHistoryRound(b, s)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				prepareRequestHistoryRound(b, s)
			}
		})
	}
}

// snapshotFakeAdapter is a minimal adapter for session restore and auto-save tests.
type snapshotFakeAdapter struct {
	name string
	// liveModels, when set, scripts the adapter's llm.LiveModelLister
	// listing; an unscripted fake cannot list models at all.
	liveModels func(ctx context.Context) ([]registry.Model, error)

	mu       sync.Mutex
	requests []llm.Request
}

func (a *snapshotFakeAdapter) Name() string { return a.name }

// LiveModels implements llm.LiveModelLister when a test scripts a listing.
func (a *snapshotFakeAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	if a.liveModels == nil {
		return nil, errors.New("snapshot fake adapter does not list models")
	}
	return a.liveModels(ctx)
}
func (a *snapshotFakeAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_ = ctx
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = append(a.requests, req)
	return wrapCommunicateResponse(llm.Response{Provider: a.name, Model: req.Model, Message: llm.Assistant("restored response")}), nil
}
func (a *snapshotFakeAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (a *snapshotFakeAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request{}, a.requests...)
}

func TestSession_AutoSave_WritesMetaAfterProcessInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	c.Register(&snapshotFakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 200,
		StateDir:              dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Drain events to prevent channel blocking.
	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err = sess.ProcessInput(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	// A meta file should exist (not a full snapshot).
	list, err := schema.ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 saved session meta, got %d", len(list))
	}
	meta := list[0]
	if meta.ID != sess.ID() {
		t.Fatalf("saved id: got %q want %q", meta.ID, sess.ID())
	}
	if meta.ProfileID != "openai" {
		t.Fatalf("profile_id: got %q want %q", meta.ProfileID, "openai")
	}

	// History should be in the transcript, not the meta.
	tpath := schema.SessionTranscriptPath(dir, sess.ID())
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	if len(entries) < 3 {
		t.Fatalf("expected at least 3 transcript entries, got %d", len(entries))
	}
	if entries[0].Turn.Kind != schema.TurnEnvironment {
		t.Fatalf("entry[0].kind: got %q want %q", entries[0].Turn.Kind, schema.TurnEnvironment)
	}
	if entries[1].Turn.Kind != schema.TurnUserInput {
		t.Fatalf("entry[1].kind: got %q want %q", entries[1].Turn.Kind, schema.TurnUserInput)
	}
	if entries[2].Turn.Kind != schema.TurnAssistant {
		t.Fatalf("entry[2].kind: got %q want %q", entries[2].Turn.Kind, schema.TurnAssistant)
	}
}

func TestSession_AutoSave_PersistsToolResults(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	comm := communicateCall("c1", "done")
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(comm)
	}))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 200,
		StateDir:              dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	out, err := sess.ProcessInput(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "done" {
		t.Fatalf("ProcessInput returned %q, want %q", out, "done")
	}
	sess.Close()

	// Meta file should exist.
	list, err := schema.ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 saved session meta, got %d", len(list))
	}

	// Tool results should be in the transcript.
	tpath := schema.SessionTranscriptPath(dir, sess.ID())
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}

	pendingToolCalls := map[string]struct{}{}
	seenToolResult := false
	for _, entry := range entries {
		for _, part := range entry.Turn.Message.Content {
			switch part.Kind {
			case llm.ContentToolCall:
				if part.ToolCall != nil && part.ToolCall.ID != "" {
					pendingToolCalls[part.ToolCall.ID] = struct{}{}
				}
			case llm.ContentToolResult:
				if part.ToolResult != nil && part.ToolResult.ToolCallID != "" {
					delete(pendingToolCalls, part.ToolResult.ToolCallID)
					if part.ToolResult.ToolCallID == "c1" {
						seenToolResult = true
					}
				}
			}
		}
	}

	if !seenToolResult {
		t.Fatal("expected transcript to include communicate tool_result")
	}
	if len(pendingToolCalls) != 0 {
		t.Fatalf("expected no dangling tool calls in transcript, got %d", len(pendingToolCalls))
	}
}

func TestSession_AutoSave_DoesNotPersistMidToolRound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	blockCall := llm.ToolCallData{
		ID:        "block-1",
		Name:      "block_tool",
		Arguments: json.RawMessage(`{}`),
	}
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(blockCall)
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 200,
		StateDir:              dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	started := make(chan struct{})
	release := make(chan struct{})
	sess.registerTool("block_tool", "blocks until released", map[string]any{}, func(ctx context.Context, args any) (any, error) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return "ok", nil
	})

	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(ctx, "hello", nil)
		done <- err
	}()

	select {
	case <-started:
	case <-ctx.Done():
		t.Fatalf("tool did not start: %v", ctx.Err())
	}

	// NewSession writes the initial meta so the hub can discover the session
	// before any turn completes. No additional saves should happen mid-tool-round.
	list, err := schema.ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 meta (from session creation) before tool result, got %d", len(list))
	}

	close(release)

	if err := <-done; err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	list2, err := schema.ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas after completion: %v", err)
	}
	if len(list2) != 1 {
		t.Fatalf("expected 1 meta after completion, got %d", len(list2))
	}

	// Verify tool results are complete in the transcript.
	tpath := schema.SessionTranscriptPath(dir, sess.ID())
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}

	pending := map[string]struct{}{}
	for _, entry := range entries {
		for _, part := range entry.Turn.Message.Content {
			switch part.Kind {
			case llm.ContentToolCall:
				if part.ToolCall != nil && part.ToolCall.ID != "" {
					pending[part.ToolCall.ID] = struct{}{}
				}
			case llm.ContentToolResult:
				if part.ToolResult != nil && part.ToolResult.ToolCallID != "" {
					delete(pending, part.ToolResult.ToolCallID)
				}
			}
		}
	}
	if len(pending) != 0 {
		t.Fatalf("expected no dangling tool calls in transcript, got %d", len(pending))
	}
}

func TestRestoreSession_AutoSaveContinues(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	c.Register(&snapshotFakeAdapter{name: "openai"})

	// Phase 1: Create a new session with auto-save and process input.
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxToolRoundsPerInput: 200,
		StateDir:              dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)

	ctx := context.Background()
	if _, err := sess.ProcessInput(ctx, "first task", nil); err != nil {
		t.Fatalf("ProcessInput #1: %v", err)
	}
	sess.Close()

	// Verify initial meta was saved.
	list, err := schema.ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas after phase 1: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("expected 1 session after phase 1, got %d", len(list))
	}
	initialTurnCount := list[0].TurnCount

	// Verify transcript has the initial history.
	tpath := schema.SessionTranscriptPath(dir, sess.ID())
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript after phase 1: %v", err)
	}
	initialEntryCount := len(entries)
	if initialEntryCount < 2 {
		t.Fatalf("expected at least 2 transcript entries after phase 1, got %d", initialEntryCount)
	}

	// Phase 2: Restore from meta + transcript and process more input.
	meta := list[0]
	sess2, err := RestoreSessionFromMeta(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	drainSessionEvents(sess2)

	if _, err := sess2.ProcessInput(ctx, "second task", nil); err != nil {
		t.Fatalf("ProcessInput #2: %v", err)
	}
	sess2.Close()

	// Verify the meta was updated with new turns.
	list2, err := schema.ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas after phase 2: %v", err)
	}
	if len(list2) != 1 {
		t.Fatalf("expected 1 session after phase 2, got %d", len(list2))
	}
	if list2[0].TurnCount <= initialTurnCount {
		t.Fatalf("turn count did not increase after resume: got %d, was %d", list2[0].TurnCount, initialTurnCount)
	}

	// Verify the transcript grew with new entries.
	_, entries2, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript after phase 2: %v", err)
	}
	if len(entries2) <= initialEntryCount {
		t.Fatalf("transcript did not grow after resume: got %d entries, was %d", len(entries2), initialEntryCount)
	}

	// Verify the transcript has both original and new user inputs.
	var userTexts []string
	for _, entry := range entries2 {
		if entry.Turn.Kind == schema.TurnUserInput {
			userTexts = append(userTexts, entry.Turn.Message.Text())
		}
	}
	if len(userTexts) < 2 {
		t.Fatalf("expected at least 2 user turns, got %d", len(userTexts))
	}
	if userTexts[0] != "first task" {
		t.Fatalf("first user text: got %q want %q", userTexts[0], "first task")
	}
	if userTexts[1] != "second task" {
		t.Fatalf("second user text: got %q want %q", userTexts[1], "second task")
	}
}

// TestMetaTurnCount_CountsModelResponses verifies that meta.json turn_count
// reflects the number of model responses (LLM round-trips), not the number
// of user input submissions.
func TestRestoreSession_RestoresCheapModelRouting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&snapshotFakeAdapter{name: "openai"})

	// A session configured with a cross-provider cheap model persists it...
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "anthropic/claude-haiku-4-5-20251001")
	sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)
	meta := sess.Meta()
	sess.Close()
	if meta.CheapModel != "anthropic/claude-haiku-4-5-20251001" {
		t.Fatalf("meta.CheapModel = %q, want anthropic/claude-haiku-4-5-20251001", meta.CheapModel)
	}

	// ...and a resume from that meta (with a cheap-less base profile, as the hub
	// does not re-pass the launch arg) restores the cheap routing.
	sess2, err := RestoreSessionFromMeta(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	drainSessionEvents(sess2)
	defer sess2.Close()

	prov, model := sess2.profile.CheapModelRef()
	if prov != "anthropic" || model != "claude-haiku-4-5-20251001" {
		t.Fatalf("restored CheapModelRef = (%q, %q), want (anthropic, claude-haiku-4-5-20251001)", prov, model)
	}
}

func TestMetaTurnCount_CountsModelResponses(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	callNum := 0
	var mu sync.Mutex
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		mu.Lock()
		callNum++
		mu.Unlock()
		call := llm.ToolCallData{
			ID:        "c1",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"a.txt"}`),
			Type:      "function",
		}
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
			Finish: llm.FinishReason{Reason: "tool_calls"},
		}
	}, func(req llm.Request) llm.Response {
		mu.Lock()
		callNum++
		mu.Unlock()
		call := llm.ToolCallData{
			ID:        "c2",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"b.txt"}`),
			Type:      "function",
		}
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
			Finish: llm.FinishReason{Reason: "tool_calls"},
		}
	}, func(req llm.Request) llm.Response {
		mu.Lock()
		callNum++
		mu.Unlock()
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Assistant("all done"),
			Finish:  llm.FinishReason{Reason: "stop"},
		})
	})
	c.Register(f)

	dir := t.TempDir()
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)

	// One user input, but three model responses (2 tool rounds + 1 final text).
	if _, err := sess.ProcessInput(context.Background(), "do stuff", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	mu.Lock()
	totalCalls := callNum
	mu.Unlock()
	if totalCalls != 3 {
		t.Fatalf("expected 3 LLM calls, got %d", totalCalls)
	}

	// The meta.json turn_count should reflect all 3 model responses,
	// not just 1 (the number of user inputs).
	metas, err := schema.ListSessionMetas(dir)
	if err != nil {
		t.Fatalf("ListSessionMetas: %v", err)
	}
	if len(metas) != 1 {
		t.Fatalf("expected 1 meta, got %d", len(metas))
	}
	if metas[0].TurnCount != 3 {
		t.Fatalf("meta turn_count: got %d, want 3 (should count model responses, not user inputs)", metas[0].TurnCount)
	}
}

func TestSessionMeta_OriginalPrompt_RoundTrip(t *testing.T) {
	t.Parallel()
	original := schema.SessionMeta{
		ID:             "01TEST0001",
		ProfileID:      "openai-gpt-5",
		Model:          "gpt-5.2",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/tmp/x"},
		CreatedAt:      time.Date(2026, 5, 7, 14, 32, 11, 0, time.UTC),
		UpdatedAt:      time.Date(2026, 5, 7, 14, 32, 11, 0, time.UTC),
		TurnCount:      3,
		OriginalPrompt: "fix the bug in handler",
	}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got := string(data); !strings.Contains(got, "original_prompt") || strings.Contains(got, "original_task") {
		t.Fatalf("expected current original_prompt JSON only, got: %s", got)
	}
	var got schema.SessionMeta
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.OriginalPrompt != "fix the bug in handler" {
		t.Fatalf("OriginalPrompt: got %q, want %q", got.OriginalPrompt, "fix the bug in handler")
	}
}

func TestSessionMeta_NameFields_RoundTrip(t *testing.T) {
	t.Parallel()
	updatedAt := time.Date(2026, 5, 20, 14, 32, 11, 0, time.UTC)
	original := schema.SessionMeta{
		ID:            "01TEST0001",
		Name:          "Fix Handler Bug",
		NameSource:    "prompt",
		NameUpdatedAt: updatedAt,
	}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	gotJSON := string(data)
	for _, want := range []string{"name", "name_source", "name_updated_at"} {
		if !strings.Contains(gotJSON, want) {
			t.Fatalf("expected %q in JSON, got: %s", want, gotJSON)
		}
	}
	var got schema.SessionMeta
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Name != original.Name {
		t.Fatalf("Name: got %q, want %q", got.Name, original.Name)
	}
	if got.NameSource != original.NameSource {
		t.Fatalf("NameSource: got %q, want %q", got.NameSource, original.NameSource)
	}
	if !got.NameUpdatedAt.Equal(updatedAt) {
		t.Fatalf("NameUpdatedAt: got %v, want %v", got.NameUpdatedAt, updatedAt)
	}
}

func TestSessionMeta_NameFields_OmitEmpty(t *testing.T) {
	t.Parallel()
	meta := schema.SessionMeta{ID: "01TEST0001"}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(data)
	for _, field := range []string{"name", "name_source", "name_updated_at"} {
		if strings.Contains(got, field) {
			t.Fatalf("expected empty name fields to be omitted, got: %s", got)
		}
	}
}

func TestSessionDisplayName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		meta schema.SessionMeta
		want string
	}{
		{
			name: "name wins over original prompt",
			meta: schema.SessionMeta{ID: "01TEST0001", Name: "Generated Name", OriginalPrompt: "original prompt"},
			want: "Generated Name",
		},
		{
			name: "original prompt wins over ID",
			meta: schema.SessionMeta{ID: "01TEST0001", OriginalPrompt: "original prompt"},
			want: "original prompt",
		},
		{
			name: "ID used when both are blank",
			meta: schema.SessionMeta{ID: "01TEST0001"},
			want: "01TEST0001",
		},
		{
			name: "whitespace is trimmed",
			meta: schema.SessionMeta{ID: "  01TEST0001  ", Name: "  Generated Name  ", OriginalPrompt: "  original prompt  "},
			want: "Generated Name",
		},
		{
			name: "blank name falls back after trimming",
			meta: schema.SessionMeta{ID: "01TEST0001", Name: "  ", OriginalPrompt: "  original prompt  "},
			want: "original prompt",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := schema.SessionDisplayName(tt.meta); got != tt.want {
				t.Fatalf("SessionDisplayName() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSessionMeta_OriginalPrompt_OmitEmpty(t *testing.T) {
	t.Parallel()
	meta := schema.SessionMeta{ID: "01TEST0001"}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if got := string(data); strings.Contains(got, "original_prompt") || strings.Contains(got, "original_task") {
		t.Fatalf("expected original prompt fields to be omitted when empty, got: %s", got)
	}
}

func TestSessionMeta_ForkFieldsRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	meta := schema.SessionMeta{
		ID:              "01CHILD",
		ParentSessionID: "01PARENT",
		DivergenceTurn:  7,
		ForkLabel:       "before TDD",
		UpdatedAt:       time.Now(),
	}
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	got, err := schema.LoadSessionMeta(dir, "01CHILD")
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentSessionID != "01PARENT" {
		t.Errorf("ParentSessionID: %q", got.ParentSessionID)
	}
	if got.DivergenceTurn != 7 {
		t.Errorf("DivergenceTurn: %d", got.DivergenceTurn)
	}
	if got.ForkLabel != "before TDD" {
		t.Errorf("ForkLabel: %q", got.ForkLabel)
	}
}

// fullSessionConfig builds a SessionConfig with every persisted wire field set
// to a non-zero value, plus one engine-only field (StateDir) to prove engine
// fields are excluded from the persisted form. It is the shared fixture for the
// golden meta.json characterization and the SessionConfig<->ConfigSnapshot
// converter-fidelity test below.
func fullSessionConfig() SessionConfig {
	disableLoop := false
	sandboxNet := true
	return SessionConfig{
		MaxToolRoundsPerInput:   150,
		MaxTurns:                20,
		DefaultCommandTimeoutMS: 5000,
		MaxCommandTimeoutMS:     300000,
		MaxSubagentDepth:        2,
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"shell": {MaxChars: 1000, MaxLines: 50, Strategy: schema.TruncHeadTail},
		},
		UserInstructionOverride:     "be concise",
		AgentName:                   "reviewer",
		ReasoningEffort:             "high",
		SkillsDirs:                  []string{"/a/skills"},
		MCPConfigFiles:              []string{"/a/mcp.json"},
		ProjectMCPConfigFiles:       []string{"/a/mcp.json"},
		MCPInline:                   []string{"srv:cmd --flag"},
		PluginDirs:                  []string{"/a/plugins"},
		SystemPromptFile:            "/a/prompt.txt",
		SystemPromptAppend:          []string{"/a/append.txt"},
		NonInteractive:              true,
		TurnEndsProcess:             true,
		ContextStrategy:             "compact",
		ShareTasksWithChildren:      true,
		ResultToolName:              "respond",
		EnableLoopDetection:         &disableLoop,
		LoopDetectionWindow:         15,
		SystemPromptAsUser:          true,
		ModelFallbacks:              []string{"openai/gpt-5", "anthropic/claude"},
		OpenAIResponsesContinuation: "auto",
		Sandbox:                     "restricted",
		SandboxNet:                  &sandboxNet,
		StateDir:                    "/engine/state", // engine-only: must NOT reach the persisted form
	}
}

// goldenMeta builds a SessionMeta with every serializable field set to a
// non-zero value, so marshaling it exercises the complete meta.json wire format
// — every SessionConfig wire field (projected through ConfigSnapshot), the
// full EnvironmentInfo (including the nested WorkspaceInfo), and every
// SessionMeta field. It is the fixture for the persistence-carve
// characterization tests below.
func goldenMeta() schema.SessionMeta {
	return schema.SessionMeta{
		ID:        "01JTESTGOLDEN0000000000001",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    fullSessionConfig().toSnapshot(),
		EnvInfo: schema.EnvironmentInfo{
			WorkingDir:            "/work",
			Platform:              "darwin",
			OSVersion:             "Darwin 25.5.0",
			Today:                 "2026-06-02",
			KnowledgeCutoff:       "2026-01-01",
			IsGitRepo:             true,
			GitBranch:             "main",
			GitOriginURL:          "git@github.com:x/y.git",
			GitModifiedFiles:      3,
			GitUntrackedFiles:     1,
			GitRecentCommitTitles: []string{"fix a", "feat b"},
			Workspace:             schema.WorkspaceInfo{Tree: "root/\n  a.go", BuildInfo: "Go module"},
		},
		CreatedAt:       time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
		UpdatedAt:       time.Date(2026, 1, 15, 10, 5, 0, 0, time.UTC),
		TurnCount:       7,
		LastInputTokens: 12345,
		Name:            "Golden Session",
		NameSource:      "prompt",
		NameUpdatedAt:   time.Date(2026, 1, 15, 10, 4, 0, 0, time.UTC),
		OriginalPrompt:  "do the thing",
		ParentSessionID: "01PARENT",
		DivergenceTurn:  4,
		ForkLabel:       "before TDD",
		IsSubagent:      true,
		Origin:          "test",
		Goal: &schema.GoalSnapshot{
			Objective:        "write all the tests",
			Status:           "active",
			Iterations:       3,
			NoProgressStreak: 1,
			MadeProgressOnce: true,
			StopReason:       "no progress",
			CreatedAt:        time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC),
			UpdatedAt:        time.Date(2026, 1, 15, 10, 3, 0, 0, time.UTC),
		},
		CumulativeUsage: schema.CumulativeUsage{InputTokens: 100, OutputTokens: 200, CacheReadTokens: 50, TotalTokens: 300},
		WorkMillis:      45000,
	}
}

// goldenMetaJSON is the frozen meta.json wire format produced by goldenMeta().
// The persistence carve (relocating SessionMeta/EnvironmentInfo/WorkspaceInfo to
// schema and splitting SessionConfig's wire fields into schema.ConfigSnapshot)
// MUST preserve this byte-for-byte. A changed, dropped, or reordered field here
// means an older binary's meta.json no longer round-trips — a corrupt resume.
const goldenMetaJSON = `{"id":"01JTESTGOLDEN0000000000001","profile_id":"openai","model":"gpt-5.2","config":{"max_tool_rounds_per_input":150,"max_turns":20,"default_command_timeout_ms":5000,"max_command_timeout_ms":300000,"max_subagent_depth":2,"tool_output_limits":{"shell":{"max_chars":1000,"max_lines":50,"strategy":"head_tail"}},"user_instruction_override":"be concise","agent_name":"reviewer","reasoning_effort":"high","skills_dirs":["/a/skills"],"mcp_config_files":["/a/mcp.json"],"project_mcp_config_files":["/a/mcp.json"],"mcp_inline":["srv:cmd --flag"],"plugin_dirs":["/a/plugins"],"system_prompt_file":"/a/prompt.txt","system_prompt_append":["/a/append.txt"],"non_interactive":true,"turn_ends_process":true,"context_strategy":"compact","share_tasks_with_children":true,"result_tool_name":"respond","enable_loop_detection":false,"loop_detection_window":15,"model_fallbacks":["openai/gpt-5","anthropic/claude"],"system_prompt_as_user":true,"openai_responses_continuation":"auto","sandbox":"restricted","sandbox_net":true},"env_info":{"working_dir":"/work","platform":"darwin","os_version":"Darwin 25.5.0","today":"2026-06-02","knowledge_cutoff":"2026-01-01","is_git_repo":true,"git_branch":"main","git_origin_url":"git@github.com:x/y.git","git_modified_files":3,"git_untracked_files":1,"git_recent_commit_titles":["fix a","feat b"],"workspace":{"tree":"root/\n  a.go","build_info":"Go module"}},"created_at":"2026-01-15T10:00:00Z","updated_at":"2026-01-15T10:05:00Z","turn_count":7,"last_input_tokens":12345,"name":"Golden Session","name_source":"prompt","name_updated_at":"2026-01-15T10:04:00Z","original_prompt":"do the thing","parent_session_id":"01PARENT","divergence_turn":4,"fork_label":"before TDD","is_subagent":true,"origin":"test","goal":{"objective":"write all the tests","status":"active","iterations":3,"no_progress_streak":1,"made_progress_once":true,"stop_reason":"no progress","created_at":"2026-01-15T10:00:00Z","updated_at":"2026-01-15T10:03:00Z"},"cumulative_usage":{"input_tokens":100,"output_tokens":200,"cache_read_tokens":50,"total_tokens":300},"work_millis":45000}`

func TestSessionMeta_GoldenWireFormat(t *testing.T) {
	t.Parallel()
	data, err := json.Marshal(goldenMeta())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(data) != goldenMetaJSON {
		t.Fatalf("meta.json wire format drift:\n got: %s\nwant: %s", data, goldenMetaJSON)
	}
}

// TestSessionMeta_GoldenRoundTrip verifies the golden meta.json unmarshals and
// re-marshals to identical bytes: every persisted field survives a load/save cycle.
func TestSessionMeta_GoldenRoundTrip(t *testing.T) {
	t.Parallel()
	var meta schema.SessionMeta
	if err := json.Unmarshal([]byte(goldenMetaJSON), &meta); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	if string(data) != goldenMetaJSON {
		t.Fatalf("round-trip drift:\n got: %s\nwant: %s", data, goldenMetaJSON)
	}
}

// TestConfigSnapshot_ConverterFidelity proves the SessionConfig<->ConfigSnapshot
// converters carry every persisted wire field with no drops or swaps. Because the
// two structs share identical json tags, a faithful conversion marshals to
// identical bytes; a dropped or misrouted field surfaces as a byte difference.
// Engine-only json:"-" fields (e.g. StateDir) are excluded from both sides.
func TestConfigSnapshot_ConverterFidelity(t *testing.T) {
	t.Parallel()
	cfg := fullSessionConfig()

	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal cfg: %v", err)
	}
	snapJSON, err := json.Marshal(cfg.toSnapshot())
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if !bytes.Equal(cfgJSON, snapJSON) {
		t.Fatalf("toSnapshot dropped or misrouted a field:\n cfg:  %s\n snap: %s", cfgJSON, snapJSON)
	}

	backJSON, err := json.Marshal(configFromSnapshot(cfg.toSnapshot()))
	if err != nil {
		t.Fatalf("marshal round-trip: %v", err)
	}
	if !bytes.Equal(backJSON, cfgJSON) {
		t.Fatalf("configFromSnapshot dropped or misrouted a field:\n want: %s\n got:  %s", cfgJSON, backJSON)
	}
}

// TestConfigSnapshot_VisionModelRoundTrip covers the new VisionModel field
// explicitly with a non-zero value, because the existing converter-fidelity test
// uses fullSessionConfig which does not set it and omitempty hides zero values.
func TestConfigSnapshot_VisionModelRoundTrip(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{VisionModel: "anthropic/claude-haiku-4-5"}
	out := configFromSnapshot(cfg.toSnapshot())
	if out.VisionModel != cfg.VisionModel {
		t.Fatalf("VisionModel did not round-trip: got %q, want %q", out.VisionModel, cfg.VisionModel)
	}

	snapJSON, err := json.Marshal(cfg.toSnapshot())
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if !strings.Contains(string(snapJSON), `"vision_model"`) {
		t.Fatalf("snapshot JSON missing vision_model field: %s", snapJSON)
	}
}

func TestConfigSnapshot_PreloadToolsRoundTrip(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{PreloadTools: []string{"manage_worktree", "task_list"}}
	out := configFromSnapshot(cfg.toSnapshot())
	if len(out.PreloadTools) != 2 || out.PreloadTools[0] != "manage_worktree" || out.PreloadTools[1] != "task_list" {
		t.Fatalf("PreloadTools did not round-trip: got %v, want %v", out.PreloadTools, cfg.PreloadTools)
	}
	snapJSON, err := json.Marshal(cfg.toSnapshot())
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if !strings.Contains(string(snapJSON), `"preload_tools"`) {
		t.Fatalf("snapshot JSON missing preload_tools field: %s", snapJSON)
	}
}

// TestConfigSnapshot_CodeModeRoundTrip verifies CodeMode round-trips through
// SessionConfig<->ConfigSnapshot while engine-only CodeWorkerCommand is omitted
// from persisted JSON.
func TestConfigSnapshot_CodeModeRoundTrip(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{
		MaxSubagentDepth:  2,
		CodeMode:          true,
		ToolMode:          ToolModeCodeModeOnly,
		CodeWorkerCommand: []string{"/usr/local/bin/evener", "_code-worker"},
	}
	snap := cfg.toSnapshot()
	out := configFromSnapshot(snap)
	if out.CodeMode != cfg.CodeMode || out.ToolMode != cfg.ToolMode {
		t.Fatalf("CodeMode/ToolMode round-trip mismatch: got (%v, %q), want (%v, %q)", out.CodeMode, out.ToolMode, cfg.CodeMode, cfg.ToolMode)
	}
	if len(out.CodeWorkerCommand) != 0 {
		t.Fatalf("CodeWorkerCommand must not persist via snapshot, got %v", out.CodeWorkerCommand)
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal cfg: %v", err)
	}
	snapJSON, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snap: %v", err)
	}
	if !bytes.Equal(cfgJSON, snapJSON) {
		t.Fatalf("SessionConfig and ConfigSnapshot JSON diverge:\n cfg:  %s\n snap: %s", cfgJSON, snapJSON)
	}
}

func TestTurn_JSONRoundTrip(t *testing.T) {
	t.Parallel()
	orig := schema.Turn{
		Kind:    schema.TurnAssistant,
		Message: llm.Assistant("hello world"),
	}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Verify snake_case JSON keys.
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	if _, ok := raw["kind"]; !ok {
		t.Fatalf("expected 'kind' key in JSON, got keys: %v", raw)
	}
	if _, ok := raw["message"]; !ok {
		t.Fatalf("expected 'message' key in JSON, got keys: %v", raw)
	}

	var got schema.Turn
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Kind != orig.Kind {
		t.Fatalf("kind: got %q want %q", got.Kind, orig.Kind)
	}
	if got.Message.Role != orig.Message.Role {
		t.Fatalf("role: got %q want %q", got.Message.Role, orig.Message.Role)
	}
	if got.Message.Text() != orig.Message.Text() {
		t.Fatalf("text: got %q want %q", got.Message.Text(), orig.Message.Text())
	}
}

func TestTurn_JSONRoundTrip_ToolResult(t *testing.T) {
	t.Parallel()
	orig := schema.Turn{
		Kind:    schema.TurnTool,
		Message: llm.ToolResultNamed("call-123", "read_file", "file contents here", false),
	}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got schema.Turn
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Kind != schema.TurnTool {
		t.Fatalf("kind: got %q want %q", got.Kind, schema.TurnTool)
	}
	if got.Message.ToolCallID != "call-123" {
		t.Fatalf("tool_call_id: got %q want %q", got.Message.ToolCallID, "call-123")
	}
}

func TestTurn_JSONRoundTrip_ToolResults(t *testing.T) {
	t.Parallel()
	orig := schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{
			Role: llm.RoleTool,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "read_file", Content: "file A contents", IsError: false}},
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c2", Name: "write_file", Content: "wrote ok", IsError: false}},
			},
		},
	}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got schema.Turn
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Kind != schema.TurnToolResults {
		t.Fatalf("kind: got %q want %q", got.Kind, schema.TurnToolResults)
	}
	if len(got.Message.Content) != 2 {
		t.Fatalf("content parts: got %d want 2", len(got.Message.Content))
	}
	if got.Message.Content[0].ToolResult.ToolCallID != "c1" {
		t.Fatalf("content[0].tool_call_id: got %q want %q", got.Message.Content[0].ToolResult.ToolCallID, "c1")
	}
	if got.Message.Content[1].ToolResult.ToolCallID != "c2" {
		t.Fatalf("content[1].tool_call_id: got %q want %q", got.Message.Content[1].ToolResult.ToolCallID, "c2")
	}
}

func TestToolOutputLimit_JSONRoundTrip(t *testing.T) {
	t.Parallel()
	orig := schema.ToolOutputLimit{
		MaxChars: 50000,
		MaxLines: 200,
		Strategy: schema.TruncHeadTail,
	}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Verify field names in JSON.
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	if _, ok := raw["max_chars"]; !ok {
		t.Fatalf("expected max_chars key in JSON, got keys: %v", raw)
	}
	if _, ok := raw["max_lines"]; !ok {
		t.Fatalf("expected max_lines key in JSON, got keys: %v", raw)
	}
	if _, ok := raw["strategy"]; !ok {
		t.Fatalf("expected strategy key in JSON, got keys: %v", raw)
	}

	var got schema.ToolOutputLimit
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got != orig {
		t.Fatalf("round-trip: got %+v want %+v", got, orig)
	}
}

func TestEnvironmentInfo_JSONRoundTrip(t *testing.T) {
	t.Parallel()
	orig := schema.EnvironmentInfo{
		WorkingDir:            "/home/user/project",
		Platform:              "linux",
		OSVersion:             "Ubuntu 22.04",
		Today:                 "2025-01-15",
		KnowledgeCutoff:       "2025-04-01",
		IsGitRepo:             true,
		GitBranch:             "main",
		GitModifiedFiles:      3,
		GitUntrackedFiles:     1,
		GitRecentCommitTitles: []string{"fix: typo", "feat: add login"},
	}
	data, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	// Verify snake_case keys.
	for _, key := range []string{"working_dir", "platform", "is_git_repo", "git_branch"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("expected %q key in JSON, got keys: %v", key, raw)
		}
	}

	var got schema.EnvironmentInfo
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.WorkingDir != orig.WorkingDir {
		t.Fatalf("working_dir: got %q want %q", got.WorkingDir, orig.WorkingDir)
	}
	if got.GitBranch != orig.GitBranch {
		t.Fatalf("git_branch: got %q want %q", got.GitBranch, orig.GitBranch)
	}
	if got.GitModifiedFiles != orig.GitModifiedFiles {
		t.Fatalf("git_modified_files: got %d want %d", got.GitModifiedFiles, orig.GitModifiedFiles)
	}
	if len(got.GitRecentCommitTitles) != len(orig.GitRecentCommitTitles) {
		t.Fatalf("git_recent_commit_titles: got %v want %v", got.GitRecentCommitTitles, orig.GitRecentCommitTitles)
	}
}

func TestSessionConfig_JSONOmitsFunctionFields(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{
		MaxToolRoundsPerInput:   200,
		MaxTurns:                50,
		DefaultCommandTimeoutMS: 10000,
		UserInstructionOverride: "be helpful",
		ReasoningEffort:         "high",
		LLMSleep:                func(ctx context.Context, d time.Duration) error { return nil }, // function field; should be omitted
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	// Function fields should not appear in JSON.
	for _, key := range []string{"llm_sleep", "LLMSleep"} {
		if _, ok := raw[key]; ok {
			t.Fatalf("function field %q should not be in JSON", key)
		}
	}
	// Serializable fields should be present.
	if _, ok := raw["max_tool_rounds_per_input"]; !ok {
		t.Fatalf("expected max_tool_rounds_per_input key in JSON, got keys: %v", raw)
	}
	if _, ok := raw["reasoning_effort"]; !ok {
		t.Fatalf("expected reasoning_effort key in JSON, got keys: %v", raw)
	}

	// Round-trip the serializable subset.
	var got SessionConfig
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.MaxToolRoundsPerInput != cfg.MaxToolRoundsPerInput {
		t.Fatalf("max_tool_rounds: got %d want %d", got.MaxToolRoundsPerInput, cfg.MaxToolRoundsPerInput)
	}
	if got.ReasoningEffort != cfg.ReasoningEffort {
		t.Fatalf("reasoning_effort: got %q want %q", got.ReasoningEffort, cfg.ReasoningEffort)
	}
	if got.LLMSleep != nil {
		t.Fatalf("expected LLMSleep to be nil after round-trip")
	}
}

// TestSessionConfig_SpawnFieldsDropOnPersist pins the load-bearing persistence
// invariant for the spawn sub-struct: spawnConfig is tagged json:"-" on
// SessionConfig, so a populated spawn drops entirely on marshal and is the zero
// spawnConfig on unmarshal. This reproduces the pre-refactor per-field json:"-"
// behavior the subagent restore path depends on -- a restored subagent must get
// spawn.depth==0 / spawn.parentSessionID=="" so ATIF root-export gating and the
// subagent-management-is-top-level guards stay correct. If this test fails,
// someone likely added json tags to spawnConfig; do not do that.
func TestSessionConfig_SpawnFieldsDropOnPersist(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{
		MaxToolRoundsPerInput: 200,
		spawn: spawnConfig{
			parentSessionID:      "01PARENT",
			parentToolCallID:     "call_abc",
			parentSteer:          func(string, *provenance.Causal, string) error { return nil },
			subagentTask:         "do the thing",
			depth:                3,
			sharedTaskStore:      task.NewTaskStore("", "01PARENT"),
			rolePromptOverride:   "be a reviewer",
			activatedSkillBodies: []string{"skill-body"},
			allowedToolNames:     []string{"read_file"},
			deniedToolNames:      []string{"shell"},
		},
	}

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// No spawn key and none of the nested field names leak into the JSON.
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal raw: %v", err)
	}
	for _, key := range []string{
		"spawn", "parent_session_id", "parentSessionID", "subagent_task",
		"parent_steer", "parentSteer", "depth", "shared_task_store", "role_prompt_override",
		"allowed_tool_names", "denied_tool_names",
	} {
		if _, ok := raw[key]; ok {
			t.Fatalf("spawn-related key %q must not appear in persisted JSON, got keys: %v", key, raw)
		}
	}

	// Round-trip yields the zero spawnConfig (drop-on-persist + zero-on-restore).
	// spawnConfig has slice fields, so check the components rather than == .
	var got SessionConfig
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	s := got.spawn
	if s.parentSessionID != "" || s.parentToolCallID != "" || s.subagentTask != "" ||
		s.parentSteer != nil || s.depth != 0 || s.sharedTaskStore != nil || s.rolePromptOverride != "" ||
		s.activatedSkillBodies != nil || s.allowedToolNames != nil || s.deniedToolNames != nil {
		t.Fatalf("restored spawn must be the zero spawnConfig, got %+v", s)
	}
}

func TestSession_ID_ReturnsCompactSessionID(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	id := sess.ID()
	if id == "" {
		t.Fatalf("ID() returned empty string")
	}
	if err := identifier.ValidateSessionID(id); err != nil {
		t.Fatalf("ID() %q is not a valid session ID: %v", id, err)
	}
}
