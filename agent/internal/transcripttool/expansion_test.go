package transcripttool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestReadSessionTranscriptRejectsInvalidArgumentsBeforeOpeningTranscript(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()}, "semantic turn")
	deps := &Sources{StateDir: dir, SessionID: sessionID}

	originalOpen := transcriptview.OpenTranscriptFile
	openCount := 0
	transcriptview.OpenTranscriptFile = func(path, root string) (io.ReadCloser, error) {
		openCount++
		return originalOpen(path, root)
	}
	t.Cleanup(func() { transcriptview.OpenTranscriptFile = originalOpen })

	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "offset without expansion", args: map[string]any{"offset_bytes": float64(1)}, want: "invalid_request: offset_bytes"},
		{name: "max without expansion", args: map[string]any{"max_bytes": float64(1)}, want: "invalid_request: max_bytes"},
		{name: "negative expand turn", args: map[string]any{"expand_turn": float64(-1)}, want: "invalid_request: expand_turn"},
		{name: "negative offset", args: map[string]any{"expand_turn": float64(1), "offset_bytes": float64(-1)}, want: "invalid_request: offset_bytes"},
		{name: "zero max", args: map[string]any{"expand_turn": float64(1), "max_bytes": float64(0)}, want: "invalid_request: max_bytes"},
		{name: "oversized max", args: map[string]any{"expand_turn": float64(1), "max_bytes": float64(transcriptview.MaxExpansionBytes + 1)}, want: "invalid_request: max_bytes"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := openCount
			_, err := execReadSessionTranscript(context.Background(), deps, tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if openCount != before {
				t.Fatalf("invalid request opened transcript %d times", openCount-before)
			}
		})
	}
}

func TestReadSessionTranscriptOversizedExpansionIsBytePaged(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv9yYdSRJat13MZ"
	callID := "call-oversized-expansion"
	assistant := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: callID, Name: "shell", Arguments: json.RawMessage(`{"command":"large"}`)},
	}}}
	var largeResult strings.Builder
	for i := range 200 {
		fmt.Fprintf(&largeResult, "oversized-line-%03d-%s\n", i, strings.Repeat("x", 3000))
	}
	toolResult := llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "shell", Content: largeResult.String()},
	}}}
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"},
		schema.NewTurn(schema.TurnAssistant, assistant),
		schema.NewTurn(schema.TurnToolResults, toolResult))
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})
	deps := &Sources{StateDir: dir, SessionID: sessionID}

	first := decodeReadEnvelope(t, marshalRead(t, deps, map[string]any{
		"expand_turn": float64(0),
		"max_bytes":   float64(1024),
	}))
	content := first["content"].(string)
	if !strings.Contains(content, "oversized-line-000") || !strings.Contains(content, "oversized-line-199") {
		t.Fatalf("bounded content lacks head/tail evidence: %s", content[:min(len(content), 2000)])
	}
	if strings.Contains(content, "oversized-line-100") {
		t.Fatal("bounded content included elided middle evidence")
	}
	expansion, ok := first["expansion"].(map[string]any)
	if !ok || expansion["bytes_returned"] != float64(1024) || expansion["total_bytes"].(float64) <= 1024 {
		t.Fatalf("first expansion = %#v", first["expansion"])
	}
	continuation, ok := first["continuation"].(map[string]any)
	if !ok || continuation["expand_turn"] != float64(0) || continuation["offset_bytes"] != float64(1024) {
		t.Fatalf("first continuation = %#v", first["continuation"])
	}

	second := decodeReadEnvelope(t, marshalRead(t, deps, map[string]any{
		"expand_turn":  float64(0),
		"offset_bytes": continuation["offset_bytes"],
		"max_bytes":    float64(1024),
	}))
	secondExpansion := second["expansion"].(map[string]any)
	if secondExpansion["offset_bytes"] != float64(1024) || secondExpansion["bytes_returned"].(float64) > 1024 {
		t.Fatalf("second expansion = %#v", secondExpansion)
	}
	if got := len(marshalRead(t, deps, map[string]any{"expand_turn": float64(0), "max_bytes": float64(transcriptview.MaxExpansionBytes)})); got > transcriptview.HardCapChars {
		t.Fatalf("maximum transcript expansion envelope = %d bytes, exceeds hard cap %d", got, transcriptview.HardCapChars)
	}
}

func TestReadSessionTranscriptOversizedAssistantSpansUseHeadTailWithinFinalOutputBound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message func(*testing.T, string) llm.Message
	}{
		{
			name: "assistant text",
			message: func(_ *testing.T, payload string) llm.Message {
				return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: payload}}}
			},
		},
		{
			name: "result tool message",
			message: func(t *testing.T, payload string) llm.Message {
				t.Helper()
				args, err := json.Marshal(map[string]any{"message": payload})
				if err != nil {
					t.Fatalf("marshal result-tool message: %v", err)
				}
				return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "call-result-tool-oversized",
						Name:      "communicate",
						Arguments: args,
					},
				}}}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := transcripttest.NewBucket(t)
			sessionID := identifier.MustNewSessionID()
			prefix := strings.ReplaceAll(tc.name, " ", "-")
			head := prefix + "-head-sentinel"
			middle := prefix + "-middle-sentinel"
			tail := prefix + "-tail-sentinel"
			payload := head + "\n" + strings.Repeat("h", 120_000) + middle + strings.Repeat("t", 120_000) + "\n" + tail
			transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"},
				schema.NewTurn(schema.TurnAssistant, tc.message(t, payload)))
			transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})

			result := marshalRead(t, &Sources{StateDir: dir, SessionID: sessionID}, map[string]any{
				"expand_turn": float64(0),
				"max_bytes":   float64(transcriptview.MaxExpansionBytes),
			})
			if got := len(result); got > transcriptview.HardCapChars {
				t.Errorf("final emitted transcript = %d bytes, exceeds %d", got, transcriptview.HardCapChars)
			}
			var env map[string]any
			if err := json.Unmarshal(result, &env); err != nil {
				t.Fatalf("decode emitted transcript: %v", err)
			}
			content, _ := env["content"].(string)
			for _, sentinel := range []string{head, tail} {
				if !strings.Contains(content, sentinel) {
					t.Errorf("bounded content omitted %q", sentinel)
				}
			}
			if strings.Contains(content, middle) {
				t.Errorf("bounded content retained middle sentinel %q", middle)
			}
			if _, ok := env["continuation"].(map[string]any); !ok {
				t.Error("oversized exact span omitted continuation")
			}
		})
	}
}

func TestReadSessionTranscriptOversizedEscapeHeavyExpansionBudgetsFinalOutput(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	sessionID := identifier.MustNewSessionID()
	const (
		head   = "escape-heavy-head-sentinel"
		middle = "escape-heavy-middle-sentinel"
		tail   = "escape-heavy-tail-sentinel"
	)
	payload := head + strings.Repeat("\x00", 40_000) + middle + strings.Repeat("\x00", 40_000) + tail
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(payload)))
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})

	result := marshalRead(t, &Sources{StateDir: dir, SessionID: sessionID}, map[string]any{
		"expand_turn": float64(0),
		"max_bytes":   float64(transcriptview.MaxExpansionBytes),
	})
	if got := len(result); got > transcriptview.HardCapChars {
		t.Fatalf("final emitted transcript = %d bytes, exceeds %d", got, transcriptview.HardCapChars)
	}
	var env map[string]any
	if err := json.Unmarshal(result, &env); err != nil {
		t.Fatalf("decode emitted transcript: %v", err)
	}
	content := env["content"].(string)
	if !strings.Contains(content, head) || !strings.Contains(content, tail) || strings.Contains(content, middle) {
		t.Fatalf("escape-heavy head/tail content contract failed")
	}
	expansion := env["expansion"].(map[string]any)
	if expansion["bytes_returned"].(float64) <= 0 {
		t.Fatalf("escape-heavy expansion = %#v", expansion)
	}
	if _, ok := env["continuation"].(map[string]any); !ok {
		t.Fatal("escape-heavy expansion omitted continuation")
	}
}

func TestReadSessionTranscriptEscapeHeavyMarkdownStaysValidWithinSerializedBackstop(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	sessionID := identifier.MustNewSessionID()
	const (
		head   = "ordinary-escape-head-sentinel"
		middle = "ordinary-escape-middle-sentinel"
		tail   = "ordinary-escape-tail-sentinel"
	)
	payload := head + strings.Repeat("\x00", 55_000) + middle + strings.Repeat("\x00", 55_000) + tail
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"},
		schema.NewTurn(schema.TurnUserInput, llm.User(payload)))
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})

	result := marshalRead(t, &Sources{StateDir: dir, SessionID: sessionID}, nil)
	if got := len(result); got > transcriptview.HardCapChars {
		t.Fatalf("serialized markdown envelope = %d bytes, exceeds %d", got, transcriptview.HardCapChars)
	}
	var envelope map[string]any
	if err := json.Unmarshal(result, &envelope); err != nil {
		t.Fatalf("registry emitted invalid transcript JSON: %v", err)
	}
	content, _ := envelope["content"].(string)
	if !strings.Contains(content, head) || !strings.Contains(content, tail) {
		t.Fatalf("bounded markdown omitted head/tail evidence")
	}
	if strings.Contains(content, middle) {
		t.Fatalf("bounded markdown retained elided middle evidence")
	}
}

func TestReadSessionTranscriptExpansionLosslesslyReturnsEverySemanticTurn(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := schema.SessionTranscriptPath(dir, sessionID)
	fixed := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	turn := func(kind schema.TurnKind, message llm.Message) schema.Turn {
		return schema.Turn{Kind: kind, Message: message, Timestamp: fixed}
	}
	assistant := turn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: "duplicate", Name: "inspect", Arguments: json.RawMessage(`{"path":"/tmp/a"}`)},
	}}})
	assistant.AttemptGroupID = "attempt-group-1"
	assistant.ResponseID = "resp-1"
	assistant.ResponseIDHash = "resp-hash-1"
	assistant.ResponseProvider = "provider-1"
	assistant.ResponseModel = "model-1"
	assistant.ResponseRequestModel = "request-model-1"
	assistant.ResponseEndpointFamily = "endpoint-family-1"
	assistant.ResponseProtocol = "protocol-1"
	assistant.ResponseEndpoint = "endpoint-1"
	assistant.ResponseStorageScopeFingerprint = "storage-scope-1"
	assistant.ResponseRequestFingerprint = "request-fingerprint-1"
	assistant.ResponseContextMarker = "context-marker-1"
	assistant.Usage = llm.Usage{InputTokens: 111, OutputTokens: 22, TotalTokens: 133}

	steering := turn(schema.TurnSteering, llm.User("steering"))
	steering.SteeringSource = events.SteeringSourceUser
	steering.SteeringKind = events.SteeringKindTaskInactive
	steering.GoalContinuation = &schema.GoalContinuationInfo{Text: "goal continuation notice"}
	steering.ClientMutationID = "client-mutation-1"
	steering.StableTurnID = "stable-turn-1"
	steering.OwningTurnID = "owning-turn-1"

	modelSwitch := turn(schema.TurnModelSwitch, llm.User("model switch"))
	modelSwitch.ModelSwitch = &schema.ModelSwitchInfo{
		OldProvider: "old-provider", OldModel: "old-model",
		NewProvider: "new-provider", NewModel: "new-model",
	}

	userInput := turn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "user image"},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte{0, 255, 1, 254}, MediaType: "image/png", Detail: "high"}},
	}})
	userInput.SkillState = &schema.SkillTurnState{
		Outcomes: []schema.SkillActivationOutcome{{
			Revision: 7, SessionID: "session-1", InvocationID: "invocation-1",
			ToolCallID: "tool-call-1", ClientMutationID: "cmid-1", Status: "active",
		}},
		Obligations: []schema.SkillDeliveryObligation{{
			InvocationID: "invocation-1", ToolCallID: "tool-call-1",
			ClientMutationID: "cmid-1", AtomicGroupID: "group-1", Route: "tool",
		}},
	}

	failed := turn(schema.TurnFailure, llm.System("provider failed"))
	failed.Error = &schema.TurnFailureInfo{
		Message: "provider failed", Source: "provider",
		Title: "provider failed", Hint: "retry",
	}

	hookDone := turn(schema.TurnHookCompleted, llm.System("hook ran"))
	hookDone.Hook = &schema.HookInfo{
		Event: "PreToolUse", HookType: "command", Matcher: "shell",
		PluginName: "plugin-1", ExitCode: 0, DurationMS: 12,
	}

	toolResults := turn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "duplicate", Name: "inspect", Content: map[string]any{"paired": true}}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "duplicate", Name: "inspect", Content: "duplicate-id-result"}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "inspect", Content: "empty-id-result", ToolState: json.RawMessage(`{"state":"empty"}`)}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "orphan", Name: "inspect", Content: "orphan-result", ImageData: []byte{0, 1, 2}, ImageMediaType: "image/png"}},
	}})
	toolResults.CodeCalls = schema.NewCodeCalls([]schema.CodeCallEvidence{{
		OuterCallID:    "duplicate",
		ResultOrdinal:  0,
		CellID:         "cell-lossless-1",
		WorkspaceGenID: "gen-lossless-1",
		DurationMS:     42,
		Status:         "completed",
		Phases:         []schema.CodePhaseRecord{{Phase: "load", TimestampMS: 1000}},
	}})

	turns := []schema.Turn{
		assistant,
		toolResults,
		userInput,
		turn(schema.TurnTool, llm.ToolResultNamed("legacy", "legacy_tool", map[string]any{"legacy": true}, false)),
		steering,
		turn(schema.TurnSystem, llm.Message{Role: llm.RoleSystem, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "system"}}}),
		turn(schema.TurnCheckpoint, llm.User("checkpoint")),
		turn(schema.TurnSummary, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "summary"}}}),
		modelSwitch,
		failed,
		hookDone,
		turn(schema.TurnEnvironment, llm.System("environment")),
		turn(schema.TurnNotesContext, llm.User("notes context")),
	}
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"}, turns...)
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: fixed})

	lines := persistedTurnLines(t, path)
	expectedEntries := make([]transcript.Entry, len(lines))
	for i, line := range lines {
		if err := json.Unmarshal(line, &expectedEntries[i]); err != nil {
			t.Fatalf("decode persisted entry %d: %v", i, err)
		}
	}
	type expectedSpan struct {
		first int
		last  int
	}
	// Selecting either side of an owned assistant/results pair expands the same
	// exact persisted span.
	expectedSpans := map[int]expectedSpan{0: {first: 0, last: 2}, 1: {first: 0, last: 2}}
	for i := 2; i < len(expectedEntries); i++ {
		expectedSpans[i] = expectedSpan{first: i, last: i + 1}
	}

	deps := &Sources{StateDir: dir, SessionID: sessionID}
	for selector, span := range expectedSpans {
		t.Run(fmt.Sprintf("turn_%d_%s", selector, turns[selector].Kind), func(t *testing.T) {
			var recovered []byte
			offset := 0
			for range 100 {
				result := marshalRead(t, deps, map[string]any{
					"expand_turn":  float64(selector),
					"offset_bytes": float64(offset),
					"max_bytes":    float64(37),
				})
				var envelope struct {
					Expansion    transcriptview.TurnExpansion     `json:"expansion"`
					Continuation *transcriptview.TurnContinuation `json:"continuation"`
				}
				if err := json.Unmarshal(result, &envelope); err != nil {
					t.Fatalf("decode expansion envelope: %v", err)
				}
				if envelope.Expansion.Representation != "transcript_v2_jsonl" {
					t.Fatalf("expansion representation = %q", envelope.Expansion.Representation)
				}
				chunk, err := envelope.Expansion.DecodedBytes()
				if err != nil {
					t.Fatal(err)
				}
				recovered = append(recovered, chunk...)
				if envelope.Continuation == nil {
					break
				}
				if envelope.Continuation.OffsetBytes <= offset {
					t.Fatalf("continuation did not advance: %d -> %d", offset, envelope.Continuation.OffsetBytes)
				}
				offset = envelope.Continuation.OffsetBytes
			}

			var got []transcript.Entry
			scanner := bufio.NewScanner(bytes.NewReader(recovered))
			for scanner.Scan() {
				var entry transcript.Entry
				if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
					t.Fatalf("expanded JSONL is not a transcript entry: %v", err)
				}
				got = append(got, entry)
			}
			if err := scanner.Err(); err != nil {
				t.Fatal(err)
			}
			wantRaw := bytes.Join(lines[span.first:span.last], nil)
			if !bytes.Equal(recovered, wantRaw) {
				t.Fatalf("expanded JSONL differs from persisted entries for turn %d", selector)
			}
			want := expectedEntries[span.first:span.last]
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(want)
			if !bytes.Equal(gotJSON, wantJSON) {
				t.Fatalf("expanded entries = %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

func persistedTurnLines(t *testing.T, path string) [][]byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Preserve newline bytes, which count toward expansion offsets.
	lines := bytes.SplitAfter(raw, []byte{'\n'})
	if len(lines) < 3 || len(lines[len(lines)-1]) != 0 {
		t.Fatalf("missing header or complete turns in %s", path)
	}
	return lines[1 : len(lines)-1]
}

func TestReadSessionTranscriptExpansionPagesRawBytesNotEnvelopeEscapes(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := schema.SessionTranscriptPath(dir, sessionID)
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"},
		schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("\x00", 512))))
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})
	rawBytes := len(persistedTurnLines(t, path)[0])

	result := marshalRead(t, &Sources{StateDir: dir, SessionID: sessionID}, map[string]any{
		"expand_turn": float64(0),
		"max_bytes":   float64(rawBytes + 1),
	})
	var envelope struct {
		Expansion    transcriptview.TurnExpansion     `json:"expansion"`
		Continuation *transcriptview.TurnContinuation `json:"continuation"`
	}
	if err := json.Unmarshal(result, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Expansion.TotalBytes != rawBytes || envelope.Expansion.BytesReturned != rawBytes {
		t.Fatalf("raw expansion bytes = %d/%d, want %d/%d", envelope.Expansion.BytesReturned, envelope.Expansion.TotalBytes, rawBytes, rawBytes)
	}
	if envelope.Continuation != nil {
		t.Fatalf("outer JSON escaping incorrectly paged raw expansion: %+v", envelope.Continuation)
	}
}

func TestReadSessionTranscriptRejectsUnknownExpansionTurn(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	sessionID := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"},
		schema.NewTurn(schema.TurnUserInput, llm.User("only turn")))
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})

	deps := &Sources{StateDir: dir, SessionID: sessionID}
	// The one turn in this transcript is the positive control: expanding it
	// must succeed, so a refusal below is the pin falling outside the
	// transcript rather than expansion being unavailable in this session.
	existing := marshalRead(t, deps, map[string]any{"expand_turn": float64(0)})
	if decodeReadEnvelope(t, existing)["expansion"] == nil {
		t.Fatalf("expanding turn 0 emitted no expansion envelope: %s", existing)
	}

	value, err := execReadSessionTranscript(context.Background(), deps, map[string]any{"expand_turn": float64(9)})
	if err == nil {
		t.Fatalf("expanding nonexistent turn 9 succeeded: value=%#v", value)
	}
	if value != nil {
		t.Fatalf("refused expansion returned a value: %#v", value)
	}
}

func TestReadSessionTranscriptJSONLIsSemanticOnly(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5TxvBRJC3228LTWod"
	path := schema.SessionTranscriptPath(dir, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID:    sessionID,
		Model:        "test-model",
		SystemPrompt: "private-system-prompt-sentinel",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("semantic-entry")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})

	env := decodeReadEnvelope(t, marshalRead(t, &Sources{StateDir: dir, SessionID: sessionID}, map[string]any{"format": "jsonl"}))
	content := env["content"].(string)
	for _, forbidden := range []string{"private-system-prompt-sentinel", `"kind":"api_call"`} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("semantic JSONL leaked %q: %s", forbidden, content)
		}
	}
	for line := range strings.SplitSeq(strings.TrimSpace(content), "\n") {
		var record struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("semantic JSONL line is invalid: %v", err)
		}
		if record.Kind != "header" && record.Kind != "entry" {
			t.Fatalf("semantic JSONL record kind = %q", record.Kind)
		}
	}
	if hint := readMetaMap(t, env)["hint"].(string); strings.TrimSpace(hint) == "" {
		t.Fatalf("JSONL hint = %q", hint)
	}
}

func TestReadSessionTranscriptJSONLRejectsHeaderLargerThanHardOutputCap(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := schema.SessionTranscriptPath(dir, sessionID)
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID:  sessionID,
		Model:      "test-model",
		WorkingDir: strings.Repeat("w", transcriptview.HardCapChars+1),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})

	value, err := execReadSessionTranscript(t.Context(), &Sources{StateDir: dir, SessionID: sessionID}, map[string]any{"format": "jsonl"})
	if err == nil || value != nil {
		t.Fatalf("oversized JSONL header returned %T with error %v", value, err)
	}
	// The refusal must be a bounded error that carries no transcript payload:
	// the header alone is over transcriptview.HardCapChars, so emitting any of it would mean
	// the cap was not what stopped the read.
	if len(err.Error()) > 1024 {
		t.Fatalf("oversized JSONL header error is not bounded: len=%d output=%q", len(err.Error()), err.Error())
	}
	if strings.Contains(err.Error(), "wwwwwwww") {
		t.Fatalf("oversized JSONL header error carried the oversized header: %q", err.Error())
	}
}
