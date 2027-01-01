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
	"regexp"
	"slices"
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

func TestReadTranscriptRejectsSessionPagingArgumentsForJobRefs(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"range", "expand_turn", "offset_bytes"} {
		t.Run(name, func(t *testing.T) {
			value := any(float64(1))
			if name == "range" {
				value = "last:1"
			}
			_, err := execReadTranscript(context.Background(), nil, map[string]any{
				"transcript_ref": "job:job_test",
				name:             value,
			})
			if err == nil || !strings.HasPrefix(err.Error(), "invalid_request: "+name) {
				t.Fatalf("job %s error = %v, want session-only argument rejection", name, err)
			}
		})
	}
}

func writeMultiTurnSession(t *testing.T, bucketDir string, spec transcripttest.SessionSpec, nTurns int) {
	t.Helper()
	turns := make([]schema.Turn, 0, nTurns)
	for i := range nTurns {
		if i%2 == 0 {
			turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User("user turn")))
		} else {
			turns = append(turns, schema.NewTurn(schema.TurnAssistant, llm.Assistant("assistant turn")))
		}
	}
	transcripttest.SeedTranscript(t, bucketDir, schema.SessionMeta{
		ID: spec.ID, CreatedAt: spec.UpdatedAt, ProfileID: spec.ProfileID, Model: spec.Model,
	}, turns...)
	transcripttest.SaveSessionSpec(t, bucketDir, spec)
}

// writeSessionWithToolTurn writes a session with a named tool call and a
// large repeated tool result (enough lines to trigger head+tail truncation).
// It returns the seq of the assistant turn (0-based).
func writeSessionWithToolTurn(t *testing.T, bucketDir string, spec transcripttest.SessionSpec) int {
	t.Helper()
	callID := "call-expand-001"
	toolCallArgs := json.RawMessage(`{"command":"ls -la"}`)
	// Turn 0: user
	turns := []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("run a command"))}
	// Turn 1: assistant with tool call
	assistantMsg := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				ID:        callID,
				Name:      "shell",
				Arguments: toolCallArgs,
			}},
		},
	}
	turns = append(turns, schema.NewTurn(schema.TurnAssistant, assistantMsg))
	// Build a large result body: 60 UNIQUE non-empty lines so head+tail truncation
	// elides the middle. With head=20 / tail=10, line 30 lands in the elided middle —
	// the only honest probe for whether expand_turn actually un-truncates.
	var resultLines strings.Builder
	for i := range 60 {
		fmt.Fprintf(&resultLines, "result-line-%02d-marker\n", i)
	}
	// Turn 2: tool result
	resultMsg := llm.Message{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID: callID,
				Name:       "shell",
				Content:    resultLines.String(),
			}},
		},
	}
	turns = append(turns, schema.NewTurn(schema.TurnToolResults, resultMsg))
	transcripttest.SeedTranscript(t, bucketDir, schema.SessionMeta{
		ID: spec.ID, CreatedAt: spec.UpdatedAt, Model: spec.Model,
	}, turns...)
	transcripttest.SaveSessionSpec(t, bucketDir, spec)
	return 1 // assistant turn is seq 1
}

// marshalRead calls execReadSessionTranscript and JSON-marshals the result.
func marshalRead(t *testing.T, deps *Sources, args map[string]any) []byte {
	t.Helper()
	v, err := execReadSessionTranscript(context.Background(), deps, args)
	if err != nil {
		t.Fatalf("execReadSessionTranscript: %v", err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal read result: %v", err)
	}
	return b
}

// decodeReadEnvelope decodes a marshaled read result into a map.
func decodeReadEnvelope(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal read envelope: %v", err)
	}
	return m
}

// readMeta extracts the "meta" sub-map from a decoded read envelope.
func readMetaMap(t *testing.T, env map[string]any) map[string]any {
	t.Helper()
	raw, ok := env["meta"]
	if !ok {
		t.Fatal("read envelope missing 'meta' key")
	}
	m, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("'meta' is not a map: %T", raw)
	}
	return m
}

// TestRead_DefaultMarkdownWindow verifies that a default read of a session with
// >40 turns returns markdown whose meta has turns_total > turns_rendered and
// whose content contains a self-announcing window line.
func TestRead_DefaultMarkdownWindow(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	const totalTurns = 50 // more than the 40-turn default window

	writeMultiTurnSession(t, dir, transcripttest.SessionSpec{
		ID:        sessionID,
		Name:      "window session",
		UpdatedAt: now,
	}, totalTurns)

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	b := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
	})
	env := decodeReadEnvelope(t, b)
	meta := readMetaMap(t, env)

	// format and content_type must be set correctly.
	if env["format"] != "markdown" {
		t.Errorf("format = %v, want markdown", env["format"])
	}
	if env["content_type"] != "text/markdown" {
		t.Errorf("content_type = %v, want text/markdown", env["content_type"])
	}

	// Meta must carry turns_total.
	turnsTotal, ok := meta["turns_total"].(float64)
	if !ok || turnsTotal == 0 {
		t.Fatalf("meta.turns_total missing or zero: %v", meta["turns_total"])
	}
	turnsRendered, ok := meta["turns_rendered"].(float64)
	if !ok {
		t.Fatalf("meta.turns_rendered missing: %v", meta["turns_rendered"])
	}

	// With 50 turns and a 40-turn default window, turns_rendered < turns_total.
	if turnsRendered >= turnsTotal {
		t.Errorf("turns_rendered=%v should be < turns_total=%v for a windowed read", turnsRendered, turnsTotal)
	}

	// Content must contain a self-announcing window line.
	content, ok := env["content"].(string)
	if !ok {
		t.Fatal("content is not a string")
	}
	wantSnip := fmt.Sprintf(`%d–%d[^0-9\n]+%d\b`, totalTurns-int(turnsRendered), totalTurns-1, totalTurns)
	if !regexp.MustCompile(wantSnip).MatchString(content) {
		t.Errorf("content does not contain window announcement %q; got:\n%s", wantSnip, content[:min(500, len(content))])
	}
}

// TestRead_WindowHonest verifies the self-announcing window names the turns ACTUALLY
// rendered, never the literal request — including an out-of-range N-M, the bug class
// where "50-100" on a 10-turn session announced a fabricated, reversed "turns 50–9".
func TestRead_WindowHonest(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5Txv2enqVTitaig6F"
	const totalTurns = 10

	writeMultiTurnSession(t, dir, transcripttest.SessionSpec{ID: sessionID, Name: "honest window", UpdatedAt: now}, totalTurns)

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	b := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"range":          "50-100", // entirely out of bounds; clamps to the last turn
	})
	env := decodeReadEnvelope(t, b)
	content, _ := env["content"].(string)

	// The window line must name the real, in-bounds span (turn 9 of 10) — never the
	// requested 50/100.
	if !regexp.MustCompile(`9–9[^0-9\n]+10\b`).MatchString(content) {
		t.Errorf("window line must name the real rendered span; got:\n%s", content[:min(600, len(content))])
	}
	if strings.Contains(content, "50–") || strings.Contains(content, "–100") {
		t.Errorf("window line must not echo out-of-range request numbers; got:\n%s", content[:min(600, len(content))])
	}
}

// TestRead_ExplicitRange verifies that range:"2-4" renders exactly those turns.
func TestRead_ExplicitRange(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5Txv47YP64RR3B9YJ"
	const totalTurns = 10

	writeMultiTurnSession(t, dir, transcripttest.SessionSpec{
		ID:        sessionID,
		Name:      "range session",
		UpdatedAt: now,
	}, totalTurns)

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	b := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"range":          "2-4",
	})
	env := decodeReadEnvelope(t, b)
	meta := readMetaMap(t, env)

	// turns_rendered should be exactly 3 (turns 2, 3, 4).
	turnsRendered, ok := meta["turns_rendered"].(float64)
	if !ok {
		t.Fatalf("meta.turns_rendered missing: %v", meta["turns_rendered"])
	}
	if turnsRendered != 3 {
		t.Errorf("turns_rendered = %v, want 3 (range 2-4)", turnsRendered)
	}

	// The range in meta should reflect what was requested.
	rangeVal, _ := meta["range"].(string)
	if rangeVal != "2-4" {
		t.Errorf("meta.range = %q, want \"2-4\"", rangeVal)
	}

	content, _ := env["content"].(string)
	requireTurnNumbers(t, content, "2", "3", "4")
}

func requireTurnNumbers(t *testing.T, content string, want ...string) {
	t.Helper()
	var got []string
	for _, heading := range regexp.MustCompile(`(?m)^## [^0-9\n]+([0-9]+) `).FindAllStringSubmatch(content, -1) {
		got = append(got, heading[1])
	}
	if !slices.Equal(got, want) {
		t.Errorf("turn numbers = %v, want %v", got, want)
	}
}

// TestRead_MalformedRangeWarns verifies that a bad range sets meta.range_warning
// and surfaces a warning in content, while falling back to the default.
func TestRead_MalformedRangeWarns(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5Txv5aIxgf9yVdd0N"

	writeMultiTurnSession(t, dir, transcripttest.SessionSpec{
		ID:        sessionID,
		Name:      "warn session",
		UpdatedAt: now,
	}, 5)

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	b := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"range":          "not-a-valid-range!!",
	})
	env := decodeReadEnvelope(t, b)
	meta := readMetaMap(t, env)

	// range_warning must be set.
	warning, _ := meta["range_warning"].(string)
	if warning == "" {
		t.Error("meta.range_warning should be set for a malformed range")
	}

	// Content must also surface the warning.
	content, _ := env["content"].(string)
	if !strings.Contains(content, warning) {
		t.Errorf("content should contain a visible range warning; got:\n%s", content[:min(500, len(content))])
	}
}

// TestRead_ExpandTurn verifies that expand_turn:<N> renders the tool result in
// full (lines that would be elided by head+tail truncation are present).
func TestRead_ExpandTurn(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5Txv733WHFsVy66SR"

	assistantSeq := writeSessionWithToolTurn(t, dir, transcripttest.SessionSpec{
		ID:        sessionID,
		Name:      "expand session",
		UpdatedAt: now,
	})

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}

	// Without expand_turn, the middle lines of the 60-line result should be elided.
	bNoExpand := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
	})
	envNoExpand := decodeReadEnvelope(t, bNoExpand)
	contentNoExpand, _ := envNoExpand["content"].(string)

	// With expand_turn, ALL lines should appear.
	bExpand := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"expand_turn":    float64(assistantSeq), // JSON numbers unmarshal as float64
	})
	envExpand := decodeReadEnvelope(t, bExpand)
	contentExpand, _ := envExpand["content"].(string)

	// Line 30 is in the elided middle (head=20 / tail=10): it MUST be absent without
	// expand_turn and present with it. This is the assertion that actually proves
	// expand un-truncates — a probe in the head/tail would pass even if expand did
	// nothing.
	middleLine := "result-line-30-marker"
	if strings.Contains(contentNoExpand, middleLine) {
		t.Errorf("default read should elide the middle; %q must NOT appear without expand_turn", middleLine)
	}
	if !strings.Contains(contentExpand, middleLine) {
		t.Errorf("expand_turn must un-truncate the result; %q missing from the expanded read", middleLine)
	}
	// A head line and a tail line appear in both (sanity that the result rendered).
	if !strings.Contains(contentNoExpand, "result-line-00-marker") || !strings.Contains(contentNoExpand, "result-line-59-marker") {
		t.Errorf("default read should still show head + tail lines")
	}
	var rendered strings.Builder
	for i := range 60 {
		fmt.Fprintf(&rendered, "  result-line-%02d-marker\n", i)
	}
	if !strings.Contains(contentExpand, rendered.String()) {
		t.Error("expanded content is missing contiguous result lines")
	}
}

// TestRead_ExpandTurnWithoutRangeRendersOnlyThatTurn pins expand_turn's
// window: without an explicit range the markdown shows Turn N alone, not the
// default last-40 window around it, and the meta reports that one-turn window.
func TestRead_ExpandTurnWithoutRangeRendersOnlyThatTurn(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5Txv733WHFsVy66ST"
	writeMultiTurnSession(t, dir, transcripttest.SessionSpec{ID: sessionID, Name: "expand alone", UpdatedAt: now}, 5)

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	env := decodeReadEnvelope(t, marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"expand_turn":    float64(2),
	}))
	content, _ := env["content"].(string)
	requireTurnNumbers(t, content, "2")
	meta := readMetaMap(t, env)
	if meta["range"] != "2-2" || meta["turns_rendered"] != float64(1) || meta["turns_total"] != float64(5) {
		t.Errorf("meta = %v, want range 2-2 with 1 of 5 turns rendered", meta)
	}
}

// TestRead_ExpandTurnWithMalformedRangeRendersTheDefault pins the fallback a
// malformed range gets alongside expand_turn: the default window the warning
// names, not the expansion-only window an omitted range gets.
func TestRead_ExpandTurnWithMalformedRangeRendersTheDefault(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5Txv733WHFsVy66SU"
	writeMultiTurnSession(t, dir, transcripttest.SessionSpec{ID: sessionID, Name: "expand malformed", UpdatedAt: now}, 5)

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	env := decodeReadEnvelope(t, marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"expand_turn":    float64(2),
		"range":          "not-a-range",
	}))
	meta := readMetaMap(t, env)
	if meta["range"] != "last:40" || meta["turns_rendered"] != float64(5) || meta["range_warning"] == nil {
		t.Errorf("meta = %v, want the warned default window last:40 over all 5 turns", meta)
	}
}

// TestRead_MetaTrimmed verifies the marshaled markdown meta has the required
// fields and does NOT contain the banned fields (redaction, raw_formats,
// session_id).
func TestRead_MetaTrimmed(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5TxvHIJQPOuIBJQct"

	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:        sessionID,
		Name:      "meta trim session",
		UpdatedAt: now,
	}, "some text")

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	b := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
	})

	// Verify required meta fields.
	env := decodeReadEnvelope(t, b)
	meta := readMetaMap(t, env)

	for _, field := range []string{"turns_total", "range", "turns_rendered", "truncated", "elided_turns"} {
		if _, ok := meta[field]; !ok {
			t.Errorf("meta missing required field %q", field)
		}
	}

	// Verify banned fields are absent from the wire JSON.
	raw := string(b)
	for _, banned := range []string{"redaction", "raw_formats", `"session_id"`} {
		if strings.Contains(raw, banned) {
			t.Errorf("wire JSON contains banned field %q", banned)
		}
	}
}

// TestRead_JSONL verifies the jsonl debug hatch: raw NDJSON content, the NDJSON
// content type, and a meta hint that steers back to markdown for comprehension.
func TestRead_JSONL(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5Txv8Vo4rqb3QYZuV"
	writeMultiTurnSession(t, dir, transcripttest.SessionSpec{ID: sessionID, Name: "jsonl session", UpdatedAt: now}, 5)

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	b := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"format":         "jsonl",
	})
	env := decodeReadEnvelope(t, b)

	if env["format"] != "jsonl" {
		t.Errorf("format = %v, want jsonl", env["format"])
	}
	if env["content_type"] != "application/x-ndjson" {
		t.Errorf("content_type = %v, want application/x-ndjson", env["content_type"])
	}
	content, _ := env["content"].(string)
	if !strings.HasPrefix(strings.TrimSpace(content), "{") {
		t.Errorf("jsonl content should be raw NDJSON starting with a JSON object, got: %q", firstLineOf(content))
	}
	meta := readMetaMap(t, env)
	if hint, _ := meta["hint"].(string); !strings.Contains(hint, "markdown") {
		t.Errorf("jsonl meta.hint should steer to markdown, got %q", hint)
	}
	if lr, _ := meta["lines_returned"].(float64); lr < 1 {
		t.Errorf("lines_returned should be >= 1, got %v", lr)
	}
}

func firstLineOf(s string) string {
	if line, _, ok := strings.Cut(s, "\n"); ok {
		return line
	}
	return s
}

// TestRead_OutlineBasic verifies that format:"outline" returns:
//   - format: "outline"
//   - turns_total matching the session's entry count
//   - content with one line per non-TOOL_RESULTS turn
//   - each line's leading number matches its absolute turn index
//   - hint is present and non-empty
func TestRead_OutlineBasic(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5Txv9yYdSRJat13MZ"
	const nTurns = 6

	writeMultiTurnSession(t, dir, transcripttest.SessionSpec{
		ID:        sessionID,
		Name:      "outline basic",
		UpdatedAt: now,
	}, nTurns)

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	b := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"format":         "outline",
	})
	env := decodeReadEnvelope(t, b)

	// Top-level format field must be "outline".
	if env["format"] != "outline" {
		t.Errorf("format = %v, want outline", env["format"])
	}

	// turns_total must be present at the top level (no nested meta for outline).
	turnsTotal, ok := env["turns_total"].(float64)
	if !ok || turnsTotal == 0 {
		t.Fatalf("turns_total missing or zero: %v", env["turns_total"])
	}
	if int(turnsTotal) != nTurns {
		t.Errorf("turns_total = %v, want %d", turnsTotal, nTurns)
	}

	// hint must be present and non-empty.
	hint, ok := env["hint"].(string)
	if !ok || hint == "" {
		t.Errorf("hint missing or empty: %v", env["hint"])
	}

	// content must be a non-empty string.
	content, ok := env["content"].(string)
	if !ok || content == "" {
		t.Fatal("content missing or empty")
	}

	// Each line must start with its absolute turn number. writeMultiTurnSession
	// alternates user/assistant, so all 6 turns get outline lines (no TOOL_RESULTS).
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	if len(lines) != nTurns {
		t.Fatalf("expected %d outline lines, got %d:\n%s", nTurns, len(lines), content)
	}
	for i, line := range lines {
		wantPrefix := fmt.Sprintf("%d ", i)
		if !strings.HasPrefix(line, wantPrefix) {
			t.Errorf("line[%d] does not start with %q: %q", i, wantPrefix, line)
		}
	}
}

// TestRead_OutlineRange verifies that range:"last:5" on a 12-turn session:
//   - returns only 5 outline lines
//   - the leading numbers are the ABSOLUTE turns 7..11 (not 0..4)
//   - turns_total is still 12 (the full session)
func TestRead_OutlineRange(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const sessionID = "02wMz5TxvBRJC3228LTWod"
	const nTurns = 12

	writeMultiTurnSession(t, dir, transcripttest.SessionSpec{
		ID:        sessionID,
		Name:      "outline range",
		UpdatedAt: now,
	}, nTurns)

	deps := &Sources{StateDir: dir, SessionID: "02wMz5TxvFpYrooBkiqxAp"}
	b := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"format":         "outline",
		"range":          "last:5",
	})
	env := decodeReadEnvelope(t, b)

	turnsTotal, ok := env["turns_total"].(float64)
	if !ok {
		t.Fatalf("turns_total missing: %v", env["turns_total"])
	}
	if int(turnsTotal) != nTurns {
		t.Errorf("turns_total = %v, want %d (full count regardless of range)", turnsTotal, nTurns)
	}

	content, ok := env["content"].(string)
	if !ok || content == "" {
		t.Fatal("content missing or empty")
	}

	// Only 5 lines (last 5 of 12 = turns 7..11).
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 outline lines for last:5, got %d:\n%s", len(lines), content)
	}

	// Each line's leading number must be the absolute turn index (7, 8, 9, 10, 11).
	for i, line := range lines {
		wantTurn := 7 + i
		wantPrefix := fmt.Sprintf("%d ", wantTurn)
		if !strings.HasPrefix(line, wantPrefix) {
			t.Errorf("line[%d] must start with absolute turn %d, got: %q", i, wantTurn, line)
		}
	}
}

// TestFind_ChildrenOf_ProjBucket verifies children_of for a parent in a sibling
// project (proj: ref): the parent's bucket is resolved from the ref with no stat, and
// the child comes back with a proj: ref into that bucket.

// benchOverbudgetTranscript writes a session transcript whose rendered
// markdown exceeds the conversation budget, so a read must drop turns from
// both ends of the window.
func benchOverbudgetTranscript(b *testing.B) (*Sources, error) {
	dir := transcripttest.NewBucket(b)
	sessionID := identifier.MustNewSessionID()
	path := schema.SessionTranscriptPath(dir, sessionID)
	fixed := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
	if err != nil {
		return nil, err
	}
	text := strings.Repeat("turn body ", 70) // ~700 chars per turn
	for i := range 60 {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("turn %d: %s", i, text)))
		turn.Timestamp = fixed
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			_ = w.Close()
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	transcripttest.SaveSessionSpec(b, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: fixed})
	return &Sources{StateDir: dir, SessionID: sessionID}, nil
}

// BenchmarkReadSessionTranscriptBudgetedMarkdown measures a markdown read that
// must shrink an over-budget window. The front shrink used to pay one full
// render per dropped turn; it now probes through the limited writer, which
// stops at the budget.
func BenchmarkReadSessionTranscriptBudgetedMarkdown(b *testing.B) {
	deps, err := benchOverbudgetTranscript(b)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := execReadSessionTranscript(context.Background(), deps, nil); err != nil {
			b.Fatalf("budgeted read: %v", err)
		}
	}
}

// BenchmarkReadSessionTranscriptPagedExpansion measures an expand_turn read
// served page-wise. The reader used to render the full range and then render
// it again with head/tail evidence; the bounded decision now precedes one
// render.
func BenchmarkReadSessionTranscriptPagedExpansion(b *testing.B) {
	deps, err := benchOverbudgetTranscript(b)
	if err != nil {
		b.Fatal(err)
	}
	args := map[string]any{"range": "0-59", "expand_turn": float64(30), "offset_bytes": float64(1), "max_bytes": float64(256)}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := execReadSessionTranscript(context.Background(), deps, args); err != nil {
			b.Fatalf("paged expansion read: %v", err)
		}
	}
}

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
