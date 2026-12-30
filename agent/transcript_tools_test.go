package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

func TestReadTranscriptReadsShellJobRef(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	jm := s.jobManager
	rec, err := jm.createShell(createShellOpts{Command: "printf hello"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })
	run := runningJobByID(t, jm, rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.output, []byte("hello\n")); err != nil {
		t.Fatalf("appendJobOutput: %v", err)
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "read",
		Name:      "read_transcript",
		Arguments: json.RawMessage(fmt.Sprintf(`{"transcript_ref":"job:%s"}`, rec.JobID)),
	})
	if res.IsError {
		t.Fatalf("read_transcript returned error: %s", res.Output)
	}
	var out transcriptview.MarkdownEnvelope
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal read_transcript: %v (output: %s)", err, res.Output)
	}
	if out.TranscriptRef != "job:"+rec.JobID {
		t.Fatalf("transcript_ref = %q, want job:%s", out.TranscriptRef, rec.JobID)
	}
	if out.ContentType != "text/markdown" {
		t.Fatalf("content_type = %q, want text/markdown", out.ContentType)
	}
	if !strings.Contains(out.Content, "hello") {
		t.Fatalf("content missing shell output: %q", out.Content)
	}
	if !strings.Contains(out.Content, "total_bytes: 6") {
		t.Fatalf("content missing retained byte count: %q", out.Content)
	}
	if strings.Contains(out.Content, "dropped_bytes:") {
		t.Fatalf("complete output should not report dropped bytes: %q", out.Content)
	}
}

// TestReadTranscriptReadsUnpersistedShellJobRef covers a job owned by a
// session with no state dir. Its store lives under the process's unpersisted
// state root, and the read bounds its symlink refusal at that root, so a temp
// dir reached through a symlink (macOS's /var -> /private/var) does not refuse
// the read.
func TestReadTranscriptReadsUnpersistedShellJobRef(t *testing.T) {
	s := newTestSession(t)
	jm := s.jobManager
	rec, err := jm.createShell(createShellOpts{Command: "printf hello"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	// Assert the session is unpersisted, so the test cannot silently start
	// covering the state-dir path.
	if got := s.StateDir(); got != "" {
		t.Fatalf("session state dir = %q, want empty so the job store uses the unpersisted root", got)
	}
	owner, err := identifier.JobOwnerSessionID(rec.JobID)
	if err != nil {
		t.Fatalf("JobOwnerSessionID: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(schema.SessionWorkDir("", owner), "jobs.jsonl")); statErr != nil {
		t.Fatalf("job journal is not under the unpersisted state root: %v", statErr)
	}

	run := runningJobByID(t, jm, rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.output, []byte("hello\n")); err != nil {
		t.Fatalf("appendJobOutput: %v", err)
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "read",
		Name:      "read_transcript",
		Arguments: json.RawMessage(fmt.Sprintf(`{"transcript_ref":"job:%s"}`, rec.JobID)),
	})
	if res.IsError {
		t.Fatalf("read_transcript of an unpersisted job returned error: %s", res.Output)
	}
	var out transcriptview.MarkdownEnvelope
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal read_transcript: %v (output: %s)", err, res.Output)
	}
	if !strings.Contains(out.Content, "hello") {
		t.Fatalf("content missing shell output: %q", out.Content)
	}
}

func TestReadTranscriptPublicDefinitionContinuesSessionExpansion(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	sessionID := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("expanded", 4000))))
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})

	deps := &toolDeps{stateDir: dir, sessionID: sessionID}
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
	registered := readTranscriptTool(&toolDeps{stateDir: t.TempDir(), sessionID: "current"})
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
	readable := readTranscriptTool(&toolDeps{stateDir: dir, sessionID: sessionID})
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
	for _, candidate := range transcriptTools(&toolDeps{stateDir: t.TempDir(), sessionID: "current"}) {
		names[candidate.Definition.Name] = true
	}
	if names["read_session_transcript"] {
		t.Fatal("legacy read_session_transcript remains in the callable transcript tool surface")
	}
}

// TestReadTranscriptRejectsSessionPagingArgumentsForJobRefs spells its three
// parameter names out rather than ranging over jobRefRejectedParams. Reading
// the list from the implementation would make this test agree with whatever
// the implementation happens to say — dropping an entry there would silently
// drop a subtest instead of failing one. The description test in
// read_transcript_description_test.go is the half that keys to the var, so an
// ADDED rejection still cannot land unannounced.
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
			if err == nil || !strings.Contains(err.Error(), "applies only to session transcript refs") {
				t.Fatalf("job %s error = %v, want session-only argument rejection", name, err)
			}
		})
	}
}

// transcripttest.SessionSpec describes a synthetic SessionMeta to write for find tests.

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
func marshalRead(t *testing.T, deps *toolDeps, args map[string]any) []byte {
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

// --- TestRead_DefaultMarkdownWindow ---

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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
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
	// The window line must name "of <total>".
	wantSnip := fmt.Sprintf("of %d", totalTurns)
	if !strings.Contains(content, wantSnip) {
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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
	b := marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"range":          "50-100", // entirely out of bounds; clamps to the last turn
	})
	env := decodeReadEnvelope(t, b)
	content, _ := env["content"].(string)

	// The window line must name the real, in-bounds span (turn 9 of 10) — never the
	// requested 50/100.
	if !strings.Contains(content, "Showing turns 9–9 of 10") {
		t.Errorf("window line must name the real rendered span; got:\n%s", content[:min(600, len(content))])
	}
	if strings.Contains(content, "turns 50") || strings.Contains(content, "–100") {
		t.Errorf("window line must not echo out-of-range request numbers; got:\n%s", content[:min(600, len(content))])
	}
}

// --- TestRead_ExplicitRange ---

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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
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

	// Content should contain headings for turns 2, 3, and 4.
	content, _ := env["content"].(string)
	for _, seq := range []int{2, 3, 4} {
		heading := fmt.Sprintf("## Turn %d", seq)
		if !strings.Contains(content, heading) {
			t.Errorf("content missing turn heading %q", heading)
		}
	}
	// And must NOT contain turn 0 or 1 headings.
	for _, seq := range []int{0, 1} {
		heading := fmt.Sprintf("## Turn %d", seq)
		if strings.Contains(content, heading) {
			t.Errorf("content unexpectedly contains heading %q for out-of-range turn", heading)
		}
	}
}

// --- TestRead_MalformedRangeWarns ---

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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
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
	if !strings.Contains(content, "range warning") {
		t.Errorf("content should contain a visible range warning; got:\n%s", content[:min(500, len(content))])
	}
}

// --- TestRead_ExpandTurn ---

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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}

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
	// No elision marker when fully expanded.
	if strings.Contains(contentExpand, "lines elided") {
		t.Error("expanded content should not have elision markers")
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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
	env := decodeReadEnvelope(t, marshalRead(t, deps, map[string]any{
		"transcript_ref": "local:" + sessionID,
		"expand_turn":    float64(2),
	}))
	content, _ := env["content"].(string)
	if !strings.Contains(content, "## Turn 2 ") {
		t.Fatalf("expanded read is missing Turn 2:\n%s", content)
	}
	for _, other := range []int{0, 1, 3, 4} {
		if strings.Contains(content, fmt.Sprintf("## Turn %d ", other)) {
			t.Errorf("expand_turn=2 without range also rendered Turn %d:\n%s", other, content)
		}
	}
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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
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

// --- TestRead_MetaTrimmed ---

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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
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

// --- TestRead_Outline* ---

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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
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

	deps := &toolDeps{stateDir: dir, sessionID: "02wMz5TxvFpYrooBkiqxAp"}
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
