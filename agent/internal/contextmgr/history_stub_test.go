package contextmgr

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// stubHistoryTurns builds n alternating user and assistant text turns, each
// carrying the recorded range that licenses a payload drop.
func stubHistoryTurns(n int) []schema.Turn {
	turns := make([]schema.Turn, 0, n)
	for i := range n {
		text := "turn text " + string(rune('a'+i))
		var turn schema.Turn
		if i%2 == 0 {
			turn = schema.NewTurn(schema.TurnUserInput, llm.User(text))
		} else {
			turn = schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))
		}
		turn.Stored = &schema.TurnStored{Offset: int64(i + 1), Length: 1}
		turns = append(turns, turn)
	}
	return turns
}

// stubHistoryToolResultTurn builds a tool-results turn carrying one string
// result and a recorded range.
func stubHistoryToolResultTurn(callID, output string) schema.Turn {
	turn := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: callID,
		Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "shell", Content: output},
		}},
	})
	turn.Stored = &schema.TurnStored{Offset: 1, Length: 1}
	return turn
}

// stampStored stamps each turn that lacks one with a recorded range, so the
// sweep can treat it as re-readable.
func stampStored(turns []schema.Turn) []schema.Turn {
	for i := range turns {
		if turns[i].Stored == nil {
			turns[i].Stored = &schema.TurnStored{Offset: int64(i + 1), Length: 1}
		}
	}
	return turns
}

// stubSweepManager builds a manager over the standard test profile for a
// resident-history sweep.
func stubSweepManager() (*Manager, *provider.Profile) {
	profile := testProfile("openai", "gpt-5.2", 1_000_000)
	return NewManager(profile, nil, newAuxCaller(nil)), profile
}

// stubSweepCutoff is the index where the recent tail starts for plain turns.
func stubSweepCutoff(cm *Manager, history []schema.Turn) int {
	return len(history) - cm.PreserveRecentTurns
}

// TestStubSweep_PinsTheMeasurementAnchor pins the one turn the API count is
// anchored to: stubbing it would break the measurement the next pressure
// reading stands on. A stale anchor pins nothing.
func TestStubSweep_PinsTheMeasurementAnchor(t *testing.T) {
	t.Parallel()
	const measuredLen = 4
	profile := testProfile("openai", "gpt-5.2", 1_000_000)
	// recorded builds the same history in a fresh manager and records the
	// count against anchor; sweep decides whether the processed boundary runs.
	recorded := func(t *testing.T, anchor string, sweep bool) (*Manager, []schema.Turn) {
		t.Helper()
		cm := NewManager(profile, nil, newAuxCaller(nil))
		history := stubHistoryTurns(12)
		cm.RecordInputTokens(500, measuredLen, anchor)
		if sweep {
			cm.StubResidentHistory(history, stubSweepCutoff(cm, history), profile.Resolved(), profile)
		}
		return cm, history
	}

	_, full := recorded(t, "", false)
	anchor := PrefixAnchor(full, measuredLen)
	if anchor == "" {
		t.Fatal("the fixture history has no prefix anchor")
	}

	pinned, history := recorded(t, anchor, true)
	if history[measuredLen-1].BodyStub != nil {
		t.Fatal("the measured anchor turn was stubbed")
	}
	if history[measuredLen-2].BodyStub == nil {
		t.Fatal("the turn before the anchor stayed resident")
	}
	if history[measuredLen].BodyStub == nil {
		t.Fatal("the turn after the anchor stayed resident")
	}
	if got := PrefixAnchor(history, measuredLen); got != anchor {
		t.Fatalf("anchor after the sweep = %q, want %q", got, anchor)
	}
	if _, _, want, _ := pinned.LastInputMeasurement(profile); want != anchor {
		t.Fatalf("recorded measurement anchor = %q, want %q", want, anchor)
	}

	_, stale := recorded(t, "not-the-anchor", true)
	if stale[measuredLen-1].BodyStub == nil {
		t.Fatal("a measurement whose anchor no longer holds still pinned its turn")
	}
}

// TestStubSweep_KeepsIdentityAndSkeletons pins what a stub keeps: the turn's
// identity, each part's kind and provenance fields, and a tool result's
// identity, while the payload sub-values are the only thing dropped.
func TestStubSweep_KeepsIdentityAndSkeletons(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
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
	turns := stampStored(append([]schema.Turn{rich}, stubHistoryTurns(7)...))
	before := turns[0]
	if got := cm.StubResidentHistory(turns, stubSweepCutoff(cm, turns), profile.Resolved(), profile); got != 2 {
		t.Fatalf("sweep stubbed %d turns, want 2", got)
	}
	after := turns[0]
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
	cm, profile := stubSweepManager()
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
	turns := stampStored(append(ineligible, stubHistoryTurns(6)...))

	if got := cm.StubResidentHistory(turns, stubSweepCutoff(cm, turns), profile.Resolved(), profile); got != 0 {
		t.Fatalf("sweep stubbed %d turns, want none", got)
	}
	for i := range ineligible {
		if turns[i].BodyStub != nil {
			t.Fatalf("turn %d holding a target-dependent part was stubbed", i)
		}
	}
}

// TestStubSweep_InvalidUTF8StaysResident pins the encoding condition: the
// transcript encoder rewrites invalid UTF-8, so a payload carrying it could not
// be hydrated back to the bytes that were dropped. A valid sibling still stubs,
// and only payloads whose JSON round trip is lossless are eligible.
func TestStubSweep_InvalidUTF8StaysResident(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
	invalidText := schema.NewTurn(schema.TurnAssistant, llm.Assistant("bad \xff byte"))
	invalidResult := stubHistoryToolResultTurn("call-bad", "bad \xfe result")
	validResult := stubHistoryToolResultTurn("call-good", "good result")
	turns := stampStored(append([]schema.Turn{invalidText, invalidResult, validResult}, stubHistoryTurns(6)...))

	roundTrip := func(turn schema.Turn) llm.Message {
		t.Helper()
		encoded, err := json.Marshal(turn.Message)
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		var decoded llm.Message
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("unmarshal message: %v", err)
		}
		return decoded
	}
	for _, rejected := range []int{0, 1} {
		if reflect.DeepEqual(roundTrip(turns[rejected]).Content, turns[rejected].Message.Content) {
			t.Fatalf("turn %d survived a JSON round trip; the fixture cannot prove why it stays resident", rejected)
		}
	}
	if got := roundTrip(turns[2]).Content; !reflect.DeepEqual(got, turns[2].Message.Content) {
		t.Fatalf("valid payload changed across JSON round trip: got %#v, want %#v", got, turns[2].Message.Content)
	}

	if got := cm.StubResidentHistory(turns, stubSweepCutoff(cm, turns), profile.Resolved(), profile); got != 1 {
		t.Fatalf("sweep stubbed %d turns, want 1", got)
	}
	if turns[0].BodyStub != nil {
		t.Fatal("a text part carrying invalid UTF-8 was stubbed")
	}
	if turns[1].BodyStub != nil {
		t.Fatal("a tool result carrying invalid UTF-8 was stubbed")
	}
	if turns[2].BodyStub == nil {
		t.Fatal("a valid UTF-8 tool result in the same history stayed resident")
	}
	if got := turns[2].Message.Content[0].ToolResult.Content; got != nil {
		t.Fatalf("the valid stub kept its payload: %v", got)
	}
}

// TestStubSweep_StoresTheProjectsAnswer pins that the stored parts are exactly
// what the estimator prices the turn at before the drop, for every resolved
// target row.
func TestStubSweep_StoresTheProjectsAnswer(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
	turns := stampStored(append([]schema.Turn{stubHistoryToolResultTurn("call-1", "a tool's output")}, stubHistoryTurns(6)...))
	before := turns[0]
	if got := cm.StubResidentHistory(turns, stubSweepCutoff(cm, turns), profile.Resolved(), profile); got != 1 {
		t.Fatalf("sweep stubbed %d turns, want 1", got)
	}
	after := turns[0]
	if after.BodyStub == nil {
		t.Fatal("the fixture turn was not stubbed")
	}
	rows := []registry.Resolved{
		profile.Resolved(),
		{Instance: "openai", Protocol: registry.ProtocolOpenAIChat, ModelID: "gpt-4o", WireID: "gpt-4o"},
		{Instance: "anthropic", Protocol: registry.ProtocolAnthropic, ModelID: "claude-opus-4-6", WireID: "claude-opus-4-6"},
	}
	for _, row := range rows {
		want := EstimateTokenPartsFor(row, []schema.Turn{before})
		if got := EstimateTokenPartsFor(row, turns[:1]); got != want {
			t.Fatalf("row %s/%s: stubbed parts = %+v, want %+v", row.Protocol, row.ModelID, got, want)
		}
	}
	want := EstimateTokenPartsFor(profile.Resolved(), []schema.Turn{before})
	if after.BodyStub.Parts != want || want.Chars == 0 {
		t.Fatalf("stored parts = %+v, want %+v with nonzero chars", after.BodyStub.Parts, want)
	}
}

// TestStubSweep_DropsExactlyThePayloadBytes uses a tool result larger than
// the transcript's ordinary payloads. The sweep must drop the result bytes
// themselves while the stored token parts keep exactly the pricing the turn
// had before the drop.
func TestStubSweep_DropsExactlyThePayloadBytes(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
	const payloadBytes = 4 << 20
	payload := strings.Repeat("x", payloadBytes)
	turns := stampStored(append([]schema.Turn{stubHistoryToolResultTurn("call-big", payload)}, stubHistoryTurns(6)...))
	before := turns[0]
	if len(before.Message.Content) != 1 || before.Message.Content[0].ToolResult == nil {
		t.Fatalf("fixture tool result content = %+v, want one tool result", before.Message.Content)
	}
	if got := len(before.Message.Content[0].ToolResult.Content.(string)); got != payloadBytes {
		t.Fatalf("recorded tool result = %d bytes, want %d", got, payloadBytes)
	}
	want := EstimateTokenPartsFor(profile.Resolved(), []schema.Turn{before})
	if want.Chars == 0 {
		t.Fatal("pre-sweep estimate priced no characters")
	}

	if got := cm.StubResidentHistory(turns, stubSweepCutoff(cm, turns), profile.Resolved(), profile); got != 1 {
		t.Fatalf("sweep stubbed %d turns, want 1", got)
	}
	after := turns[0]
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

// TestStubSweep_HandlesZeroAndNilPayloads pins the zero and nil edges: an
// empty history or cutoff reduces nothing, and a turn whose tool result is
// absent or carries no droppable payload stays resident.
func TestStubSweep_HandlesZeroAndNilPayloads(t *testing.T) {
	t.Parallel()
	cm, profile := stubSweepManager()
	if got := cm.StubResidentHistory(nil, 0, profile.Resolved(), profile); got != 0 {
		t.Fatalf("empty history sweep stubbed %d turns, want 0", got)
	}
	nilResult := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-nil",
		Content:    []llm.ContentPart{{Kind: llm.ContentToolResult}},
	})
	emptyResult := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-empty",
		Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
			ToolCallID: "call-empty",
			Name:       "shell",
		}}},
	})
	emptyText := schema.NewTurn(schema.TurnUserInput, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentPart{{Kind: llm.ContentText}},
	})
	nonString := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-map",
		Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
			ToolCallID: "call-map",
			Name:       "shell",
			Content:    map[string]any{"k": 1},
		}}},
	})
	stateOnly := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-state",
		Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
			ToolCallID: "call-state",
			Name:       "shell",
			ToolState:  json.RawMessage(`{"k":1}`),
		}}},
	})
	turns := stampStored([]schema.Turn{nilResult, emptyResult, emptyText, nonString, stateOnly})
	if got := cm.StubResidentHistory(turns, 0, profile.Resolved(), profile); got != 0 {
		t.Fatalf("zero cutoff sweep stubbed %d turns, want 0", got)
	}
	if got := cm.StubResidentHistory(turns, len(turns), profile.Resolved(), profile); got != 1 {
		t.Fatalf("sweep stubbed %d turns, want only the tool-state-only turn", got)
	}
	for i := range 4 {
		if turns[i].BodyStub != nil {
			t.Fatalf("turn %d with no droppable payload was stubbed", i)
		}
	}
	if turns[4].BodyStub == nil || turns[4].Message.Content[0].ToolResult.ToolState != nil {
		t.Fatal("a tool result carrying only tool state was not reduced")
	}
}
