package agent

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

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

// TestStubSweep_KeepsIdentityAndSkeletons pins what a stub keeps: the turn's
// identity, each part's kind and provenance fields, and a tool result's
// identity, while the payload sub-values are the only thing dropped.
func TestStubSweep_KeepsIdentityAndSkeletons(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	rich := schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "visible prose", Phase: "final_answer", GoogleStep: 2, Machinery: true},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID: "call-1",
				Name:       "shell",
				Content:    "tool output bytes",
				IsError:    true,
				PrevalOnly: true,
				DurationMS: 12,
				ToolState:  json.RawMessage(`{"k":1}`),
			}},
		},
	})
	recordResidentTurns(t, s, rich)
	recordResidentTurns(t, s, plainTurns(7)...)
	before := residentHistoryCopy(s)[0]
	sweepResidentHistory(t, s)
	after := residentHistoryCopy(s)[0]
	if after.BodyStub == nil {
		t.Fatal("the rich turn stayed resident")
	}
	if after.Stored == nil || *after.Stored != *before.Stored {
		t.Fatalf("stubbed turn Stored = %v, want %+v", after.Stored, before.Stored)
	}
	if after.Kind != before.Kind || !after.Timestamp.Equal(before.Timestamp) || after.TurnID != before.TurnID || after.TurnKind != before.TurnKind {
		t.Fatal("the stub changed the turn's identity")
	}
	if len(after.Message.Content) != len(before.Message.Content) {
		t.Fatalf("stub kept %d parts, want %d", len(after.Message.Content), len(before.Message.Content))
	}
	text := after.Message.Content[0]
	if text.Kind != llm.ContentText || text.Text != "" {
		t.Fatalf("text part = %+v, want kind kept and text dropped", text)
	}
	if text.Phase != "final_answer" || text.GoogleStep != 2 || !text.Machinery {
		t.Fatalf("text part lost its skeleton: %+v", text)
	}
	result := after.Message.Content[1].ToolResult
	if result == nil {
		t.Fatal("the tool result skeleton was dropped")
	}
	if result.ToolCallID != "call-1" || result.Name != "shell" || !result.IsError || !result.PrevalOnly || result.DurationMS != 12 {
		t.Fatalf("tool result lost its identity: %+v", result)
	}
	if result.Content != nil || result.ToolState != nil {
		t.Fatalf("tool result kept payload: content=%v state=%v", result.Content, result.ToolState)
	}
	if after.BodyStub.Parts.Chars == 0 {
		t.Fatal("the stub stored no priced parts")
	}
	if before.Message.Content[1].ToolResult.Content == nil {
		t.Fatal("the stub mutated the copy taken before the sweep")
	}
}

// TestStubSweep_SkipsTargetDependentParts pins the eligibility rule: a turn
// holding anything whose price depends on the resolved row stays resident.
func TestStubSweep_SkipsTargetDependentParts(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	ineligible := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "look at this"},
			{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "https://example.com/chart.png", MediaType: "image/png"}},
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, ToolCallID: "call-pdf", Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID:     "call-pdf",
				Name:           "read",
				Content:        "a pdf",
				ImageData:      []byte("%PDF-1.7"),
				ImageMediaType: "application/pdf",
			}},
		}}),
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentDocument, Document: &llm.DocumentData{URL: "https://example.com/doc.pdf", MediaType: "application/pdf", FileName: "doc.pdf"}},
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "thinking first"},
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "reasoning"}},
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call-1", Name: "shell", Arguments: json.RawMessage(`{"cmd":"ls"}`)}},
		}}),
	}
	recordResidentTurns(t, s, ineligible...)
	recordResidentTurns(t, s, plainTurns(6)...)

	sweepResidentHistory(t, s)
	history := residentHistoryCopy(s)
	for i := range ineligible {
		if history[i].BodyStub != nil {
			t.Fatalf("turn %d holding a target-dependent part was stubbed", i)
		}
	}
}

// TestStubSweep_InvalidUTF8StaysResident pins the encoding condition: the
// transcript encoder rewrites invalid UTF-8, so a payload carrying it could not
// be hydrated back to the bytes that were dropped. A valid sibling still stubs.
func TestStubSweep_InvalidUTF8StaysResident(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	invalidText := schema.NewTurn(schema.TurnAssistant, llm.Assistant("bad \xff byte"))
	invalidResult := stringToolResultTurn("call-bad", "bad \xfe result")
	validResult := stringToolResultTurn("call-good", "good result")
	recordResidentTurns(t, s, invalidText, invalidResult, validResult)
	recordResidentTurns(t, s, plainTurns(6)...)

	sweepResidentHistory(t, s)
	history := residentHistoryCopy(s)
	if history[0].BodyStub != nil {
		t.Fatal("a text part carrying invalid UTF-8 was stubbed")
	}
	if history[1].BodyStub != nil {
		t.Fatal("a tool result carrying invalid UTF-8 was stubbed")
	}
	if history[2].BodyStub == nil {
		t.Fatal("a valid UTF-8 tool result in the same history stayed resident")
	}
	if got := history[2].Message.Content[0].ToolResult.Content; got != nil {
		t.Fatalf("the valid stub kept its payload: %v", got)
	}
}

// TestStubSweep_StoresTheProjectsAnswer pins that the stored parts are exactly
// what the estimator prices the turn at before the drop.
func TestStubSweep_StoresTheProjectsAnswer(t *testing.T) {
	t.Parallel()
	s := newHistoryStubTestSession(t)
	recordResidentTurns(t, s, stringToolResultTurn("call-1", "a tool's output"))
	recordResidentTurns(t, s, plainTurns(6)...)
	before := residentHistoryCopy(s)[0]

	sweepResidentHistory(t, s)
	after := residentHistoryCopy(s)[0]
	want := contextmgr.EstimateTokenPartsFor(s.profile.Resolved(), []schema.Turn{before})
	if after.BodyStub == nil || after.BodyStub.Parts != want {
		t.Fatalf("stored parts = %+v, want %+v", after.BodyStub, want)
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
