package transcripttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestTranscriptToolsNilDeps(t *testing.T) {
	t.Parallel()
	tools := Tools(nil)
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool (read_transcript only), got %d", len(tools))
	}
	if tools[0].Definition.Name != "read_transcript" {
		t.Fatalf("expected read_transcript, got %q", tools[0].Definition.Name)
	}
	for _, tl := range tools {
		if tl.Limit.MaxChars != MaxChars {
			t.Fatalf("expected MaxChars=%d, got %d", MaxChars, tl.Limit.MaxChars)
		}
	}
}

func TestTranscriptToolsWithStateDir(t *testing.T) {
	t.Parallel()
	deps := &Sources{StateDir: "/tmp/some-state"}
	tools := Tools(deps)
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
}
func TestReadTranscriptToolRegistration(t *testing.T) {
	tl := readTranscriptTool(nil)
	if !tl.ReadOnly {
		t.Fatalf("expected read_transcript to be read-only")
	}
	if tl.Definition.Name != "read_transcript" {
		t.Fatalf("name = %q", tl.Definition.Name)
	}
}

func TestFindSessionTranscriptsTool(t *testing.T) {
	t.Parallel()
	tl := findSessionTranscriptsTool(&Sources{StateDir: "/tmp"})
	if tl.Definition.Name != "find_session_transcripts" {
		t.Fatalf("name = %q", tl.Definition.Name)
	}
}
func TestTranscriptToolMaxChars(t *testing.T) {
	t.Parallel()
	if MaxChars != 600_000 {
		t.Fatalf("MaxChars = %d, want 600000", MaxChars)
	}
}

func TestFindSessionTranscriptsToolRegistration(t *testing.T) {
	t.Parallel()
	tl := findSessionTranscriptsTool(&Sources{StateDir: "/tmp/some-state"})
	if !tl.ReadOnly {
		t.Fatalf("expected find_session_transcripts to be read-only")
	}
}

func TestReadTranscriptToolExec(t *testing.T) {
	t.Parallel()
	tl := readTranscriptTool(nil)
	// Call the Exec function with invalid args to verify it works
	_, err := tl.Exec(nil, nil, map[string]any{"source": "api_log"})
	if err == nil {
		t.Fatalf("expected source rejection, got %v", err)
	}
}

func TestFindSessionTranscriptsToolExec(t *testing.T) {
	t.Parallel()
	tl := findSessionTranscriptsTool(&Sources{StateDir: t.TempDir()})
	if tl.Exec == nil {
		t.Fatalf("expected Exec to be set")
	}
}

const rangeUserSessionID = "02wMz5Txv1C3Hut0M8GCeB"

func TestTranscriptRangeConfiguredLimitFailsCompletely(t *testing.T) {
	t.Parallel()
	root := transcripttest.NewBucket(t)
	transcripttest.SeedTranscript(t, root, schema.SessionMeta{ID: rangeUserSessionID},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("a", 7000))),
		schema.NewTurn(schema.TurnUserInput, llm.User("u4362-registry-12ed")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("b", 7000))),
	)
	for _, limit := range []schema.ToolOutputLimit{{MaxChars: 2000}, {MaxChars: MaxChars, MaxLines: 5}} {
		t.Run(fmt.Sprintf("chars%d-lines%d", limit.MaxChars, limit.MaxLines), func(t *testing.T) {
			r := tool.NewRegistry()
			registered := readTranscriptTool(&Sources{StateDir: root, SessionID: rangeUserSessionID})
			registered.Limit = limit
			if err := r.Register(registered); err != nil {
				t.Fatal(err)
			}
			res := r.ExecuteCall(context.Background(), nil, llm.ToolCallData{ID: "range-read", Name: "read_transcript", Arguments: json.RawMessage(`{"range":"0-2"}`)})
			if !res.IsError || !errors.Is(res.Err, tool.ErrCompleteOutputExceedsLimit) || res.Truncated {
				t.Fatalf("limit %+v returned partial success: isError=%v err=%v truncated=%v", limit, res.IsError, res.Err, res.Truncated)
			}
		})
	}
}

func TestReadTranscriptPublicDefinitionContinuesSessionExpansion(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	sessionID := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("expanded", 4000))))
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})

	deps := &Sources{StateDir: dir, SessionID: sessionID}
	registered := readTranscriptTool(deps)
	properties := registered.Definition.Parameters["properties"].(map[string]any)
	for _, name := range []string{"offset_bytes"} {
		if _, ok := properties[name]; !ok {
			t.Fatalf("read_transcript public definition is missing %q", name)
		}
	}

	first, err := registered.Exec(context.Background(), nil, map[string]any{
		"transcript_ref": sessionID,
		"expand_turn":    float64(0),
	})
	if err != nil {
		t.Fatalf("first read_transcript expansion: %v", err)
	}
	decode := func(value any) transcriptview.MarkdownEnvelope {
		t.Helper()
		complete := value.(tool.StateResult)
		if !complete.RequireCompleteOutput {
			t.Fatal("markdown handoff permits partial delivery")
		}
		var envelope transcriptview.MarkdownEnvelope
		if err := json.Unmarshal([]byte(complete.Output), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope
	}
	firstEnvelope := decode(first)
	if firstEnvelope.Continuation == nil || firstEnvelope.Continuation.OffsetBytes != 16<<10 {
		t.Fatalf("first continuation = %+v, want offset %d", firstEnvelope.Continuation, 16<<10)
	}

	second, err := registered.Exec(context.Background(), nil, map[string]any{
		"transcript_ref": sessionID,
		"expand_turn":    float64(0),
		"offset_bytes":   float64(firstEnvelope.Continuation.OffsetBytes),
	})
	if err != nil {
		t.Fatalf("continued read_transcript expansion: %v", err)
	}
	secondEnvelope := decode(second)
	if secondEnvelope.Expansion == nil || secondEnvelope.Expansion.OffsetBytes != 16<<10 {
		t.Fatalf("second expansion = %+v, want offset %d", secondEnvelope.Expansion, 16<<10)
	}
}

func TestReadTranscriptPublicSurfaceOmitsLegacyReaderAndPrivateOptions(t *testing.T) {
	t.Parallel()
	registered := readTranscriptTool(&Sources{StateDir: t.TempDir(), SessionID: "current"})
	properties := registered.Definition.Parameters["properties"].(map[string]any)
	for _, name := range []string{"source", "attempt_id", "body", "max_bytes"} {
		if _, ok := properties[name]; ok {
			t.Fatalf("read_transcript still exposes removed option %q", name)
		}
	}

	// The session is readable without the option, so each error below can only
	// come from refusing the option itself.
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()}, "semantic turn")
	readable := readTranscriptTool(&Sources{StateDir: dir, SessionID: sessionID})
	if _, err := readable.Exec(context.Background(), nil, map[string]any{"transcript_ref": "current", "expand_turn": float64(0)}); err != nil {
		t.Fatalf("read_transcript without removed options: %v", err)
	}
	for name, value := range map[string]any{
		"source":     "api_log",
		"attempt_id": "att_1",
		"body":       "request",
		"max_bytes":  float64(1024),
	} {
		args := map[string]any{"transcript_ref": "current", "expand_turn": float64(0), name: value}
		if _, err := readable.Exec(context.Background(), nil, args); err == nil {
			t.Errorf("read_transcript accepted removed option %q", name)
		}
	}

	names := map[string]bool{}
	for _, candidate := range Tools(&Sources{StateDir: t.TempDir(), SessionID: "current"}) {
		names[candidate.Definition.Name] = true
	}
	if names["read_session_transcript"] {
		t.Fatal("legacy read_session_transcript remains in the callable transcript tool surface")
	}
}
