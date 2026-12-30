package transcripttool

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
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
