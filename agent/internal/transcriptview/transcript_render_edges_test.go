package transcriptview

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/turnwindow"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func edgeText(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentText, Text: text}
}

func edgeCall(id, name, args string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: id, Name: name, Arguments: json.RawMessage(args)}}
}

func edgeResult(id, name, content string, isError bool) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: name, Content: content, IsError: isError}}
}

func edgeEntry(kind schema.TurnKind, parts ...llm.ContentPart) transcript.Entry {
	return transcript.Entry{Kind: "entry", Turn: schema.Turn{Kind: kind, Message: llm.Message{Content: parts}}}
}

func edgeBulkEntries(n int, body string) []transcript.Entry {
	entries := make([]transcript.Entry, 0, n)
	for i := range n {
		kind := schema.TurnUserInput
		if i%2 == 1 {
			kind = schema.TurnAssistant
		}
		entries = append(entries, edgeEntry(kind, edgeText(body)))
	}
	return entries
}

func edgeRender(entries []transcript.Entry, rangeSpec string, opt renderOpts) (string, readMeta) {
	return renderTranscript(transcript.Header{Task: "edge task"}, entries, rangeSpec, opt)
}

func edgePinned(seq int) renderOpts {
	return renderOpts{fullResultFor: &seq}
}

// Whatever the entries and range, a render accounts for every turn it was
// given, stays valid UTF-8, and stays inside the hard cap.
func TestRenderTranscriptAccountsForEveryTurnWithinTheHardCap(t *testing.T) {
	const payload = "payload"
	cases := []struct {
		name    string
		entries []transcript.Entry
		rng     string
		opt     renderOpts
	}{
		{"no entries", nil, "", renderOpts{}},
		{"mixed turn kinds", []transcript.Entry{
			edgeEntry(schema.TurnUserInput, edgeText("user "+payload)),
			edgeEntry(schema.TurnAssistant, edgeText("assistant "+payload), edgeCall("c1", "shell", `{"command":"printf hi"}`)),
			edgeEntry(schema.TurnToolResults, edgeResult("c1", "shell", "out", false)),
			edgeEntry(schema.TurnSteering, edgeText("steer")),
			edgeEntry(schema.TurnSummary, edgeText("summary")),
			edgeEntry(schema.TurnCheckpoint),
			edgeEntry(schema.TurnSystem),
			edgeEntry(schema.TurnTool),
			edgeEntry(schema.TurnKind("FUTURE")),
		}, "", renderOpts{}},
		{"malformed delegate_send call", []transcript.Entry{
			edgeEntry(schema.TurnAssistant, edgeCall("job", "delegate_send", `not json`)),
			edgeEntry(schema.TurnToolResults, edgeResult("job", "delegate_send", `{"job_id":"job-2","status":"failed","extra":{"kept":true}}`, true)),
			edgeEntry(schema.TurnToolResults, edgeResult("orphan", "unknown", strings.Repeat("line\n", 36), false)),
		}, "last:99", renderOpts{}},
		{"bulk front elided", edgeBulkEntries(48, strings.Repeat("old "+payload+" ", 140)), "", renderOpts{}},
		{"bulk from the tail", edgeBulkEntries(48, strings.Repeat("front "+payload+" ", 140)), "start:48", renderOpts{}},
		{"empty window", []transcript.Entry{edgeEntry(schema.TurnUserInput, edgeText(payload))}, "last:0", renderOpts{}},
		{"malformed range", edgeBulkEntries(3, payload), "invalid-range", renderOpts{}},
		{"reversed range", []transcript.Entry{
			edgeEntry(schema.TurnAssistant, edgeText(payload), edgeCall("bad", "unknown_tool", `{"z":1,"a":"two"}`)),
			edgeEntry(schema.TurnToolResults, edgeResult("bad", "unknown_tool", "plain body", false)),
		}, "2-1", renderOpts{}},
		{"pinned result past the hard cap", []transcript.Entry{
			edgeEntry(schema.TurnAssistant, edgeCall("pinned", "read_file", `{"file_path":"/tmp/pin"}`)),
			edgeEntry(schema.TurnToolResults, edgeResult("pinned", "read_file", strings.Repeat("very long pinned result\n", 11000), false)),
		}, "0-1", edgePinned(0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, meta := edgeRender(tc.entries, tc.rng, tc.opt)
			if meta.TurnsTotal != len(tc.entries) || meta.TurnsRendered+meta.ElidedTurns != len(tc.entries) {
				t.Fatalf("meta = %+v for %d entries", meta, len(tc.entries))
			}
			if !utf8.ValidString(got) || len([]rune(got)) > HardCapChars {
				t.Fatalf("rendered invalid or oversized markdown (%d runes)", len([]rune(got)))
			}
		})
	}

	t.Run("an empty window adds nothing beyond the header", func(t *testing.T) {
		entries := edgeBulkEntries(3, payload)
		got, meta := edgeRender(entries, "2-1", renderOpts{})
		if meta.TurnsRendered != 0 || meta.FirstRendered != 0 || meta.LastRendered != -1 {
			t.Fatalf("meta = %+v, want an empty span", meta)
		}
		if strings.Contains(got, payload) {
			t.Fatalf("an empty window rendered turn content: %q", got)
		}
		empty, _ := edgeRender(nil, "", renderOpts{})
		if got != empty {
			t.Fatalf("an empty window differs from a transcript with no turns:\n%q\n%q", got, empty)
		}
	})

	t.Run("the hard cap reports truncation", func(t *testing.T) {
		entries := []transcript.Entry{
			edgeEntry(schema.TurnAssistant, edgeCall("pinned", "read_file", `{"file_path":"/tmp/pin"}`)),
			edgeEntry(schema.TurnToolResults, edgeResult("pinned", "read_file", strings.Repeat("very long pinned result\n", 11000), false)),
		}
		_, meta := edgeRender(entries, "0-1", edgePinned(0))
		if !meta.Truncated {
			t.Fatalf("meta = %+v, want Truncated for a result past the hard cap", meta)
		}
	})
}

// Each kind of turn a transcript can hold leaves its own content in the
// render, including the kinds that are only noted.
func TestRenderTranscriptShowsEachKindOfTurn(t *testing.T) {
	entries := []transcript.Entry{
		edgeEntry(schema.TurnUserInput, edgeText("user hello")),
		edgeEntry(schema.TurnAssistant,
			llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "think hello"}},
			edgeText("assistant hello"),
			edgeCall("call-shell", "shell", `{"command":"printf hi","intent":"inspect"}`),
			llm.ContentPart{Kind: llm.ContentToolCall},
		),
		edgeEntry(schema.TurnToolResults,
			edgeResult("call-shell", "shell", "line one\n```\nline two", false),
			edgeResult("orphan", "read_file", `{"path":"/tmp/orphan","ok":true}`, true),
		),
		edgeEntry(schema.TurnSteering, edgeText("steer first\nsecond line")),
		edgeEntry(schema.TurnSystem),
		edgeEntry(schema.TurnKind("FUTURE")),
	}
	got, _ := edgeRender(entries, "", renderOpts{})
	for _, want := range []string{"user hello", "think hello", "assistant hello", "printf hi", "line one", "line two", "/tmp/orphan", "steer first", string(schema.TurnSystem), "FUTURE"} {
		if !strings.Contains(got, want) {
			t.Errorf("render lost %q", want)
		}
	}

	t.Run("redacted thinking is surfaced", func(t *testing.T) {
		with, _ := edgeRender([]transcript.Entry{edgeEntry(schema.TurnAssistant, llm.ContentPart{Kind: llm.ContentRedThinking}, edgeText("body"))}, "", renderOpts{})
		without, _ := edgeRender([]transcript.Entry{edgeEntry(schema.TurnAssistant, edgeText("body"))}, "", renderOpts{})
		if with == without {
			t.Fatal("a redacted thinking part left no trace in the render")
		}
	})
	t.Run("a failed paired result is marked", func(t *testing.T) {
		render := func(isError bool) string {
			got, _ := edgeRender([]transcript.Entry{
				edgeEntry(schema.TurnAssistant, edgeCall("c", "shell", `{"command":"ls"}`)),
				edgeEntry(schema.TurnToolResults, edgeResult("c", "shell", "body", isError)),
			}, "", renderOpts{})
			return got
		}
		if render(true) == render(false) {
			t.Fatal("an errored tool result rendered the same as a successful one")
		}
	})
}

// A result tool's call renders as the assistant's text, a repeated result for
// one call is ignored, and the configured result tool name decides which tool
// is the result tool.
func TestRenderTranscriptPairsResultsByCallID(t *testing.T) {
	entries := []transcript.Entry{
		edgeEntry(schema.TurnAssistant,
			edgeCall("one", "read_file", `{"file_path":"/tmp/a","offset":1,"limit":2}`),
			edgeCall("two", "reply", `{"message":"custom result"}`),
		),
		edgeEntry(schema.TurnToolResults,
			edgeResult("one", "read_file", `{"nested":{"x":1},"items":[true,false]}`, false),
			edgeResult("one", "read_file", "later duplicate is ignored", true),
			edgeResult("two", "reply", `{"accepted":true}`, false),
			edgeResult("", "missing", "dropped", false),
		),
	}
	for name, opt := range map[string]renderOpts{
		"result tool name option": {resultToolName: "reply"},
		"session config":          {meta: schema.SessionMeta{Config: schema.ConfigSnapshot{ResultToolName: "reply"}}},
	} {
		t.Run(name, func(t *testing.T) {
			got, _ := edgeRender(entries, "0-1", opt)
			if !strings.Contains(got, "custom result") {
				t.Errorf("render lost the result tool's message: %q", got)
			}
			if !strings.Contains(got, "nested") {
				t.Errorf("render lost the first result's body: %q", got)
			}
			if strings.Contains(got, "later duplicate is ignored") || strings.Contains(got, "dropped") {
				t.Errorf("render kept a duplicate or unnamed result: %q", got)
			}
		})
	}

	if got := effectiveResultToolName(renderOpts{}); got == "" {
		t.Fatal("no default result tool name")
	}
	if got := effectiveResultToolName(renderOpts{meta: schema.SessionMeta{Config: schema.ConfigSnapshot{ResultToolName: "reply"}}}); got != "reply" {
		t.Fatalf("effective result tool = %q, want the session config's", got)
	}
	if got := effectiveResultToolName(renderOpts{resultToolName: "mine", meta: schema.SessionMeta{Config: schema.ConfigSnapshot{ResultToolName: "theirs"}}}); got != "mine" {
		t.Fatalf("effective result tool = %q, want the option to win", got)
	}
}

// A delegate result renders its job metadata and output, whether or not the
// body names a job or a transcript.
func TestRenderTranscriptShowsJobResultMetadata(t *testing.T) {
	body, err := json.Marshal(map[string]any{
		"job_id": "job-1", "status": "completed", "reason": "done",
		"transcript_ref": "local:child", "output": "child output",
		"structured_result": map[string]bool{"ok": true}, "delivered": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := edgeRender([]transcript.Entry{
		edgeEntry(schema.TurnAssistant, edgeCall("job", "delegate", `{"prompt":"child"}`)),
		edgeEntry(schema.TurnToolResults, edgeResult("job", "delegate", string(body), false)),
	}, "last:2", renderOpts{})
	for _, want := range []string{"job_id=job-1", "status=completed", "reason=done", "transcript_ref=local:child", "child output", "structured_result"} {
		if !strings.Contains(got, want) {
			t.Errorf("render lost %q: %q", want, got)
		}
	}

	t.Run("a body without a transcript ref or a job id", func(t *testing.T) {
		noRef, ok := jobResultBody(`{"job_id":"j","status":"completed"}`)
		if !ok || !strings.Contains(noRef, "job_id=j") || !strings.Contains(noRef, "transcript_ref=(none)") {
			t.Fatalf("job result without ref = %q, %v", noRef, ok)
		}
		noID, ok := jobResultBody(`{"transcript_ref":"local:child","status":"completed"}`)
		if !ok || !strings.Contains(noID, "job_id=(none)") || !strings.Contains(noID, "transcript_ref=local:child") {
			t.Fatalf("job result without id = %q, %v", noID, ok)
		}
		noStatus, ok := jobResultBody(`{"job_id":"j","transcript_ref":"local:child"}`)
		if !ok || !strings.Contains(noStatus, "status=(none)") {
			t.Fatalf("job result without status = %q, %v", noStatus, ok)
		}
	})
	t.Run("bodies that are not job results", func(t *testing.T) {
		for _, raw := range []string{"", "not json", `{"x":1}`, `{"job_id":"j"} trailing`, `{"status":"completed"}`, `{"job_id":"j","unlisted_key":1}`} {
			if got, ok := jobResultBody(raw); ok {
				t.Errorf("jobResultBody(%q) = %q, want no job result", raw, got)
			}
		}
	})
	t.Run("job result keys", func(t *testing.T) {
		if !hasNonJobResultKeys(`{"x":1}`) || hasNonJobResultKeys(`{"job_id":"j","status":"done"}`) {
			t.Fatal("job-result key classification is incorrect")
		}
		if got := jobResultMetadata(`{"started_job_id":"j","delivered":true,"structured_result_reason":{"ignored":true}}`); got != "started_job_id=j delivered=true" {
			t.Fatalf("jobResultMetadata = %q", got)
		}
	})
}

// A structured result that cannot be pretty-printed is still shown, as its
// plain value, and the pretty-printers report that they could not encode.
func TestStructuredResultsSurviveAnEncodeFailure(t *testing.T) {
	old := encodeTranscriptJSON
	t.Cleanup(func() { encodeTranscriptJSON = old })
	encodeTranscriptJSON = func(any) (string, error) { return "", errors.New("encode failure") }

	if got, ok := prettyJSONValue(map[string]any{"x": 1}); ok || got != "" {
		t.Fatalf("prettyJSONValue = %q, %v, want a failure", got, ok)
	}
	if got, ok := prettyJSON(`{"x":1}`); ok || got != "" {
		t.Fatalf("prettyJSON = %q, %v, want a failure", got, ok)
	}
	got, ok := jobResultBody(`{"job_id":"j","structured_result":{"x":1}}`)
	if !ok || !strings.Contains(got, "structured_result") || !strings.Contains(got, "x") {
		t.Fatalf("job structured-result fallback = %q, %v", got, ok)
	}
}

func TestPrettyJSONAcceptsOnlyOneCompleteStructure(t *testing.T) {
	for raw, want := range map[string]bool{
		"": false, "text": false, "1": false, "{": false, `{"x":1} trailing`: false,
		`{"x":1}`: true, `[1,true]`: true,
	} {
		pretty, ok := prettyJSON(raw)
		if ok != want {
			t.Errorf("prettyJSON(%q) = %q, %v, want ok=%v", raw, pretty, ok, want)
		}
		if ok && !json.Valid([]byte(pretty)) {
			t.Errorf("prettyJSON(%q) returned invalid JSON: %q", raw, pretty)
		}
	}
}

// Results whose calls the window never shows are listed by owner and then by
// call ID, so a render is stable.
func TestWriteUnpairedResultsOrdersByOwnerThenCallID(t *testing.T) {
	idx := resultIndex{byCallID: map[string]pairedResult{
		"b": {ownerSeq: 2, result: &llm.ToolResultData{Name: "tool_b"}},
		"a": {ownerSeq: 1, result: &llm.ToolResultData{Name: "tool_a"}},
		"c": {ownerSeq: 1, result: &llm.ToolResultData{Name: "tool_c"}},
	}, consumed: map[string]bool{}}
	var b strings.Builder
	writeUnpairedResults(&b, &idx, renderOpts{})
	got := b.String()
	a, c, bb := strings.Index(got, "tool_a"), strings.Index(got, "tool_c"), strings.Index(got, "tool_b")
	if a < 0 || c <= a || bb <= c {
		t.Fatalf("unpaired results are not ordered by owner then call ID: %q", got)
	}
}

func TestWriteResultToolMessageFallsBackToWhatTheCallCarried(t *testing.T) {
	var b strings.Builder
	writeResultToolMessage(&b, &llm.ToolCallData{Arguments: json.RawMessage(`{"content":"done"}`)}, false)
	writeResultToolMessage(&b, &llm.ToolCallData{Arguments: json.RawMessage(`{"other":1}`)}, false)
	writeResultToolMessage(&b, &llm.ToolCallData{Arguments: json.RawMessage("{")}, false)
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 3 || lines[0] != "done" || lines[1] != `{"other":1}` || lines[2] != "{" {
		t.Fatalf("result tool messages = %q", lines)
	}
}

func TestWriteToolResultBodyFallbacks(t *testing.T) {
	var b strings.Builder
	writeToolResultBody(&b, "delegate", nil, false)
	writeToolResultBody(&b, "shell", &llm.ToolResultData{Content: map[string]any{"ok": true}}, false)
	if got := b.String(); strings.Count(got, "```") != 4 || !strings.Contains(got, "ok") {
		t.Fatalf("tool result fallbacks = %q, want two fenced bodies, the second showing the content", got)
	}
}

func TestWriteFencedBodyElidesTheMiddleOfALongBody(t *testing.T) {
	var long strings.Builder
	writeFencedBody(&long, strings.Repeat("line\n", 35), false)
	if got := strings.Count(long.String(), "line\n"); got != resultHeadLines+resultTailLines {
		t.Fatalf("a 35-line body kept %d lines, want head %d + tail %d", got, resultHeadLines, resultTailLines)
	}
	var full strings.Builder
	writeFencedBody(&full, strings.Repeat("line\n", 35), true)
	if got := strings.Count(full.String(), "line\n"); got != 35 {
		t.Fatalf("a full body kept %d lines, want all 35", got)
	}
}

func TestWriteFencedBodyOutgrowsAFenceInsideTheBody(t *testing.T) {
	var b strings.Builder
	writeFencedBody(&b, "```nested```", true)
	if !strings.Contains(b.String(), "````") {
		t.Fatalf("fence did not outgrow the body's own fence: %q", b.String())
	}
}

func TestWriteCompactNoteKeepsOneBoundedLine(t *testing.T) {
	var b strings.Builder
	writeCompactNote(&b, "Summary", schema.Turn{}, false)
	empty := b.String()
	b.Reset()
	writeCompactNote(&b, "Summary", schema.Turn{Message: llm.Message{Content: []llm.ContentPart{edgeText(strings.Repeat("x", 140) + "\nsecond line")}}}, false)
	long := b.String()
	if strings.Contains(long, "second line") || !strings.Contains(long, strings.Repeat("x", compactNoteMaxLen)+"…") || strings.Contains(long, strings.Repeat("x", compactNoteMaxLen+1)) {
		t.Fatalf("long note = %q, want its first line cut at %d characters", long, compactNoteMaxLen)
	}
	if strings.Contains(empty, "x") || strings.Count(empty, "\n") != 1 || !strings.HasSuffix(strings.TrimSuffix(empty, "\n"), "]") {
		t.Fatalf("empty note = %q, want one line", empty)
	}
}

func TestApplyHardCap(t *testing.T) {
	short := "# Transcript\n\n## Turn 1\nbody"
	if truncated, got := applyHardCap(short); truncated || got != short {
		t.Fatalf("short content changed: %q, %v", got, truncated)
	}
	atCap := strings.Repeat("€", HardCapChars)
	if truncated, got := applyHardCap(atCap); truncated || got != atCap {
		t.Fatalf("content of exactly the cap in runes changed: truncated=%v runes=%d", truncated, len([]rune(got)))
	}
	if truncated, got := applyHardCap(atCap + "x"); !truncated || len([]rune(got)) > HardCapChars {
		t.Fatalf("content past the cap: truncated=%v runes=%d", truncated, len([]rune(got)))
	}
}

func TestSpliceHelpersPlaceTheirMarkerBeforeTheFirstTurn(t *testing.T) {
	content := "# Transcript\n\n## Turn 1 — User\nbody"
	assertBeforeFirstTurn := func(name, got, marker string) {
		t.Helper()
		m, turn := strings.Index(got, marker), strings.Index(got, "## Turn 1")
		if m < 0 || m > turn || !strings.Contains(got, "body") {
			t.Errorf("%s: marker %q not placed before the first turn: %q", name, marker, got)
		}
	}
	assertBeforeFirstTurn("spliceAfterHeader", spliceAfterHeader(content, "\nMARKER\n"), "MARKER")
	assertBeforeFirstTurn("spliceRangeWarning", spliceRangeWarning(content, "RANGEWARN"), "RANGEWARN")
	if got := spliceWindowLine(content, readMeta{}); got != content {
		t.Fatalf("an empty window changed the content: %q", got)
	}
	if got := spliceWindowLine(content, readMeta{TurnsRendered: 1, TurnsTotal: 3, FirstRendered: 1, LastRendered: 1}); got == content || !strings.Contains(got, "body") {
		t.Fatalf("a partial window announced nothing: %q", got)
	}
}

// A pin names the span of turns that renders exactly: an assistant turn and
// its results are one span, any other turn is its own, and a pin past the
// transcript names nothing.
func TestPinnedSpanResolution(t *testing.T) {
	entries := []transcript.Entry{
		edgeEntry(schema.TurnAssistant, edgeCall("call", "shell", `{}`)),
		edgeEntry(schema.TurnToolResults, edgeResult("call", "shell", "ok", false)),
	}
	for _, pin := range []int{-1, 2, 9} {
		if _, _, ok := resolvePinnedSpan(entries, pin); ok {
			t.Errorf("resolvePinnedSpan accepted pin %d", pin)
		}
	}
	for _, pin := range []int{0, 1} {
		if first, last, ok := resolvePinnedSpan(entries, pin); !ok || first != 0 || last != 1 {
			t.Errorf("resolvePinnedSpan(%d) = %d,%d,%v, want 0,1", pin, first, last, ok)
		}
		if owner, ok := OwningAssistantSeq(entries, pin); !ok || owner != 0 {
			t.Errorf("OwningAssistantSeq(%d) = %d,%v, want 0", pin, owner, ok)
		}
	}
	if seq, ok := resultSeqForCall(entries, "call"); !ok || seq != 1 {
		t.Errorf("resultSeqForCall(call) = %d,%v, want 1", seq, ok)
	}
	if seq, ok := callOwnerSeq(entries, "call"); !ok || seq != 0 {
		t.Errorf("callOwnerSeq(call) = %d,%v, want 0", seq, ok)
	}
	if _, ok := resultSeqForCall(entries, "missing"); ok {
		t.Error("resultSeqForCall found a missing call")
	}
	if _, ok := callOwnerSeq(entries, "missing"); ok {
		t.Error("callOwnerSeq found a missing call")
	}

	user := []transcript.Entry{edgeEntry(schema.TurnUserInput, edgeText("only user"))}
	if first, last, ok := resolvePinnedSpan(user, 0); !ok || first != 0 || last != 0 {
		t.Errorf("a user turn pinned = %d,%d,%v, want itself", first, last, ok)
	}
	if owner, ok := OwningAssistantSeq(user, 0); ok {
		t.Errorf("a user turn is owned by assistant %d", owner)
	}
}

func TestRenderOutOfRangePinAddsThePinnedTurnOnlyOutsideTheWindow(t *testing.T) {
	entries := []transcript.Entry{edgeEntry(schema.TurnUserInput, edgeText("pinned user text"))}
	pin := 0
	if got := renderOutOfRangePin(entries, 1, 1, renderOpts{fullResultFor: &pin}); !strings.Contains(got, "pinned user text") {
		t.Fatalf("out-of-range pin = %q, want the pinned turn", got)
	}
	if got := renderOutOfRangePin(entries, 0, 0, renderOpts{fullResultFor: &pin}); got != "" {
		t.Fatalf("an in-window pin added %q", got)
	}
	if got := renderOutOfRangePin(entries, 0, 0, renderOpts{}); got != "" {
		t.Fatalf("no pin added %q", got)
	}
}

func TestBudgetedStartNeverDropsAPinnedTurn(t *testing.T) {
	pin := 0
	entries := []transcript.Entry{
		edgeEntry(schema.TurnAssistant, edgeText(strings.Repeat("x", ConvBudgetChars+1))),
		edgeEntry(schema.TurnUserInput, edgeText("tail")),
	}
	if first := budgetedStart(transcript.Header{}, entries, 0, 1, renderOpts{fullResultFor: &pin}); first != 0 {
		t.Fatalf("pinned turn dropped: first rendered = %d", first)
	}
	if first := budgetedStart(transcript.Header{}, entries, 0, 1, renderOpts{}); first != 1 {
		t.Fatalf("an unpinned oversized turn was kept: first rendered = %d", first)
	}
}

// A pinned result renders in full: in the window, or, when the pin is the
// result and lies outside the window, together with the call that owns it.
func TestPinnedResultsRenderInFull(t *testing.T) {
	t.Run("inside the window", func(t *testing.T) {
		got, _ := edgeRender([]transcript.Entry{
			edgeEntry(schema.TurnAssistant, edgeCall("pinned", "read_file", `{"file_path":"/tmp/pin"}`)),
			edgeEntry(schema.TurnToolResults, edgeResult("pinned", "read_file", strings.Repeat("full line\n", 35), false)),
		}, "0-1", edgePinned(0))
		if n := strings.Count(got, "full line"); n < 35 {
			t.Fatalf("pinned result kept %d of 35 lines", n)
		}
	})
	t.Run("outside the window", func(t *testing.T) {
		entries := []transcript.Entry{
			edgeEntry(schema.TurnAssistant, edgeCall("pinned", "shell", `{"command":"echo pin"}`)),
			edgeEntry(schema.TurnToolResults, edgeResult("pinned", "shell", strings.Repeat("outside line\n", 35), false)),
		}
		entries = append(entries, edgeBulkEntries(45, "later fixture")...)
		got, _ := edgeRender(entries, "last:1", edgePinned(1))
		if n := strings.Count(got, "outside line"); n < 35 {
			t.Fatalf("pinned result kept %d of 35 lines", n)
		}
		if !strings.Contains(got, "echo pin") {
			t.Fatalf("pinned result lost the call that owns it: %q", got)
		}
	})
}

// Expanding a turn pages its exact persisted JSONL: the pages are the bytes of
// the assistant record and its result record, whichever of the two is pinned.
func TestExpansionPagesAreThePersistedRecords(t *testing.T) {
	for _, pin := range []int{0, 1} {
		path := filepath.Join(t.TempDir(), "paged.transcript.jsonl")
		w, err := transcript.NewWriter(path, transcript.Header{SessionID: "paged"})
		if err != nil {
			t.Fatal(err)
		}
		for _, turn := range []schema.Turn{
			edgeEntry(schema.TurnAssistant, edgeCall("pinned", "shell", `{"command":"echo pin"}`)).Turn,
			edgeEntry(schema.TurnToolResults, edgeResult("pinned", "shell", strings.Repeat("outside line\n", 35), false)).Turn,
		} {
			if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		persisted, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		records := bytes.SplitAfter(persisted, []byte{'\n'})
		want := append(bytes.Clone(records[1]), records[2]...)

		const pageBytes = 64
		var got []byte
		offset := 0
		for pages := 0; ; pages++ {
			if pages > len(want) {
				t.Fatalf("pin %d: expansion never finished", pin)
			}
			page, err := readMarkdownPage(context.Background(), path, "", "local:paged", schema.SessionMeta{}, "", &pin, offset, pageBytes)
			if err != nil {
				t.Fatalf("pin %d: %v", pin, err)
			}
			envelope, ok := page.(MarkdownEnvelope)
			if !ok || envelope.Expansion == nil {
				t.Fatalf("pin %d: page = %#v", pin, page)
			}
			chunk, err := envelope.Expansion.DecodedBytes()
			if err != nil {
				t.Fatal(err)
			}
			if envelope.Expansion.TotalBytes != len(want) {
				t.Fatalf("pin %d: total bytes = %d, want %d", pin, envelope.Expansion.TotalBytes, len(want))
			}
			got = append(got, chunk...)
			if envelope.Continuation == nil {
				break
			}
			if envelope.Continuation.OffsetBytes != len(got) {
				t.Fatalf("pin %d: continuation offset = %d, want %d", pin, envelope.Continuation.OffsetBytes, len(got))
			}
			offset = envelope.Continuation.OffsetBytes
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("pin %d: pages do not reassemble the persisted records", pin)
		}
	}
}

func TestParseRangeFallsBackWhereParseRangeErrRefuses(t *testing.T) {
	for _, tc := range []struct {
		spec               string
		wantStart, wantEnd int
		strictOK           bool
	}{
		{"", 0, 2, true}, {"1", 0, 2, false}, {"1-2", 1, 2, true},
		{"last:2", 1, 2, true}, {"start:2", 0, 1, true}, {"start:0", 0, 2, false}, {"0", 0, 2, false},
		{"2-1", 0, -1, true}, {"bad", 0, 2, false}, {"1-2-3", 0, 2, false},
	} {
		start, end, err := parseRangeErr(tc.spec, 3)
		if tc.strictOK {
			if err != nil || start != tc.wantStart || end != tc.wantEnd {
				t.Errorf("parseRangeErr(%q) = %d,%d,%v, want %d,%d", tc.spec, start, end, err, tc.wantStart, tc.wantEnd)
			}
		} else if !errors.Is(err, turnwindow.ErrMalformed) {
			t.Errorf("parseRangeErr(%q) error = %v, want a malformed range", tc.spec, err)
		}
		if s, e := parseRange(tc.spec, 3); s != tc.wantStart || e != tc.wantEnd {
			t.Errorf("parseRange(%q) = %d,%d, want %d,%d", tc.spec, s, e, tc.wantStart, tc.wantEnd)
		}
	}
	if targets := transcriptRangeTargets(2, 1); targets != nil {
		t.Errorf("a reversed range targets %v", targets)
	}
}

func TestToolInputSummaryShowsTheArgumentsThatIdentifyACall(t *testing.T) {
	for _, tc := range []struct {
		name, tool, args string
		want, notWant    []string
	}{
		{"read_file with a window", "read_file", `{"file_path":"/tmp/a","offset":7311,"limit":9127}`, []string{"/tmp/a", "7311", "9127"}, nil},
		{"write_file shows a size", "write_file", `{"file_path":"/tmp/a","content":"` + strings.Repeat("c", 12345) + `"}`, []string{"/tmp/a", "12345"}, []string{"cccc"}},
		{"edit_file", "edit_file", `{"file_path":"/tmp/a","old_string":"xx","new_string":"yyyyyy","replace_all":true}`, []string{"/tmp/a"}, []string{"xx", "yyyyyy"}},
		{"glob with a path", "glob", `{"pattern":"*.go","path":"/tmp/dir"}`, []string{"*.go", "/tmp/dir"}, nil},
		{"glob without a path", "glob", `{"pattern":"*.go"}`, []string{"*.go"}, []string{"/tmp"}},
		{"web_fetch shows the host", "web_fetch", `{"url":"https://example.test/secret/path","question":"why"}`, []string{"example.test", "why"}, []string{"secret"}},
		{"web_fetch with an unparseable url", "web_fetch", `{"url":"not a url"}`, []string{"not a url"}, nil},
		{"web_search", "web_search", `{"query":"needle query"}`, []string{"needle query"}, nil},
		{"delegate", "delegate", `{"prompt":"brief","agent_type":"coder","max_wait_ms":3}`, []string{"brief", "coder", "3"}, nil},
		{"job_send_message", "job_send_message", `{"target":"job_x","message":"ping"}`, []string{"job_x", "ping"}, nil},
		{"use_skill", "use_skill", `{"skill_name":"par"}`, []string{"par"}, nil},
		{"unknown tool shows three scalars", "mystery", `{"a":1,"b":true,"c":"x","d":4}`, []string{"a=1", "b=true", "c=x"}, []string{"d=4"}},
		{"arguments that are not an object", "shell", "[1, 2]", []string{"[1, 2]"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := toolInputSummary(tc.tool, []byte(tc.args))
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("summary %q lost %q", got, want)
				}
			}
			for _, bad := range tc.notWant {
				if strings.Contains(got, bad) {
					t.Errorf("summary %q must not contain %q", got, bad)
				}
			}
		})
	}
	if got := unknownToolSummary(nil); got != "" {
		t.Fatalf("unknownToolSummary(nil) = %q", got)
	}
}

func TestToolArgumentScalars(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  string
	}{
		{"text", "text"}, {true, "true"}, {false, "false"}, {float64(2), "2"}, {2.5, "2.5"}, {json.Number("7"), "7"},
		{nil, ""}, {[]any{1}, ""}, {map[string]any{"x": 1}, ""},
	} {
		if got := scalarString(tc.value); got != tc.want {
			t.Errorf("scalarString(%v) = %q, want %q", tc.value, got, tc.want)
		}
	}
	for _, tc := range []struct {
		raw        json.RawMessage
		wantIntent string
		wantParsed bool
	}{
		{nil, "", false}, {json.RawMessage("{"), "", false},
		{json.RawMessage(`{"intent":false}`), "", true},
		{json.RawMessage(`{"intent":"why"}`), "why", true},
	} {
		if got := schema.ToolIntent(tc.raw); got != tc.wantIntent {
			t.Errorf("ToolIntent(%q) = %q, want %q", tc.raw, got, tc.wantIntent)
		}
		if parsed := parseArgs(tc.raw); (parsed != nil) != tc.wantParsed {
			t.Errorf("parseArgs(%q) parsed=%v, want %v", tc.raw, parsed != nil, tc.wantParsed)
		}
	}
}

func TestSummaryTextHelpers(t *testing.T) {
	for _, tc := range []struct{ name, got, want string }{
		{"path of nothing", pathSegment(""), ""},
		{"quote of nothing", quoteIfSet(""), ""}, {"quote", quoteIfSet("x"), "`x`"},
		{"host of nothing", hostOf(""), ""}, {"host of a non-url", hostOf("not a url"), "not a url"},
		{"host of a url", hostOf("https://example.test/path"), "example.test"},
		{"short text", runetrim.TruncRunes("short", 20), "short"}, {"long text", runetrim.TruncRunes("longer", 3), "lon…"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
	if got := pathSegment("agent"); !strings.Contains(got, "agent") {
		t.Errorf("pathSegment(agent) = %q, want the path", got)
	}
}

// Raw JSONL reads report what they skipped and cut, and refuse a file that
// has no header or holds a record that is not semantic.
func TestRawLinesForRange(t *testing.T) {
	root := t.TempDir()
	entryLine := func(seq int, text string) string {
		encoded, err := json.Marshal(transcript.Entry{Kind: "entry", Seq: seq, Turn: schema.NewTurn(schema.TurnUserInput, llm.User(text))})
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	header := func(session string) string {
		return `{"kind":"header","format_version":2,"session_id":"` + session + `"}` + "\n"
	}
	write := func(name, body string) string {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("refused files", func(t *testing.T) {
		for name, path := range map[string]string{
			"empty file":     write("empty", ""),
			"missing file":   filepath.Join(root, "missing"),
			"api call kinds": write("unsupported", header("s")+entryLine(0, "semantic")+"\n{\"kind\":\"api_call\"}\n"),
		} {
			if _, _, _, _, err := rawLinesForRange(context.Background(), path, "", 0, 1); err == nil {
				t.Errorf("%s was accepted", name)
			}
		}
	})
	t.Run("a missing file is reported as missing", func(t *testing.T) {
		_, _, _, _, err := rawLinesForRange(context.Background(), filepath.Join(root, "absent"), "", 0, 1)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("error = %v, want a missing file", err)
		}
	})
	t.Run("an unterminated last line is skipped", func(t *testing.T) {
		path := write("incomplete", header("keep")+"{not-json")
		content, lines, skipped, truncated, err := rawLinesForRange(context.Background(), path, "", 0, 1)
		if err != nil || lines != 1 || skipped != 1 || truncated || !strings.Contains(content, `"session_id":"keep"`) {
			t.Fatalf("lines %d skipped %d truncated %v err %v", lines, skipped, truncated, err)
		}
	})
	t.Run("one line past the cap is cut whole", func(t *testing.T) {
		path := write("large", header("keep")+entryLine(0, strings.Repeat("x", HardCapChars))+"\n")
		content, lines, skipped, truncated, err := rawLinesForRange(context.Background(), path, "", 0, 0)
		if err != nil || !truncated || lines != 1 || skipped != 0 || !strings.Contains(content, `"session_id":"keep"`) {
			t.Fatalf("lines %d skipped %d truncated %v err %v", lines, skipped, truncated, err)
		}
	})
	t.Run("lines past the cap are dropped from the end", func(t *testing.T) {
		path := write("cap", header("keep")+entryLine(0, strings.Repeat("x", HardCapChars-1000))+"\n"+entryLine(1, strings.Repeat("y", 2000))+"\n")
		content, lines, skipped, truncated, err := rawLinesForRange(context.Background(), path, "", 0, 1)
		if err != nil || !truncated || lines != 2 || skipped != 0 || strings.Contains(content, strings.Repeat("y", 20)) {
			t.Fatalf("lines %d skipped %d truncated %v err %v", lines, skipped, truncated, err)
		}
	})
}

func TestS3Cov_ScalarStringAndFormatNumber(t *testing.T) {
	t.Parallel()
	cases := map[any]string{
		"str":               "str",
		true:                "true",
		float64(42):         "42",
		float64(3.5):        "3.5",
		json.Number("1000"): "1000",
	}
	for v, want := range cases {
		if got := scalarString(v); got != want {
			t.Errorf("scalarString(%v) = %q, want %q", v, got, want)
		}
	}
	// Objects/arrays/null render empty.
	if scalarString(map[string]any{"a": 1}) != "" || scalarString(nil) != "" {
		t.Fatal("structured values should render empty")
	}
	if formatNumber(5.0) != "5" || formatNumber(2.25) != "2.25" {
		t.Fatalf("formatNumber wrong")
	}
}

func TestS3Cov_HostOf(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":                        "",
		"https://example.com/a/b": "example.com",
		"not a url":               "not a url",
		"https://host:8080/path":  "host:8080",
	}
	for in, want := range cases {
		if got := hostOf(in); got != want {
			t.Errorf("hostOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRenderMarkdown_FailureAndHookAndUnknownTurnKinds covers the compact
// render branches for TurnFailure, TurnHookCompleted, and the default
// (unknown) turn kind case — all uncovered by existing render tests.
func TestRenderMarkdown_FailureAndHookAndUnknownTurnKinds(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		makeEntry(schema.Turn{Kind: schema.TurnFailure, Message: llm.Assistant("something broke")}),
		makeEntry(schema.Turn{Kind: schema.TurnHookCompleted, Message: llm.User("hook note")}),
		makeEntry(schema.Turn{Kind: "unknown_kind", Message: llm.Assistant("mystery turn")}),
	}
	out := renderMarkdown(transcript.Header{}, entries, 0, renderOpts{})
	for _, want := range []string{
		"## Turn 0 — Turn failed",
		"## Turn 1 — Hook",
		"[unknown_kind turn omitted]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected %q in output:\n%s", want, out)
		}
	}
}

// TestRenderMarkdown_FailureAndHookFullTurn covers the full-turn (exact) render
// path for TurnFailure and TurnHookCompleted, via fullResultFor pin.
func TestRenderMarkdown_FailureAndHookFullTurn(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		makeEntry(schema.Turn{Kind: schema.TurnFailure, Message: llm.Assistant("full failure text")}),
		makeEntry(schema.Turn{Kind: schema.TurnHookCompleted, Message: llm.User("full hook text")}),
	}
	for i := range entries {
		seq := i
		opt := renderOpts{fullResultFor: &seq}
		out := renderMarkdown(transcript.Header{}, entries, 0, opt)
		wantLabel := []string{"[Turn failed — exact]", "[Hook — exact]"}[i]
		if !strings.Contains(out, wantLabel) {
			t.Errorf("expected %q in output:\n%s", wantLabel, out)
		}
	}
}

// TestRenderMarkdown_UnknownTurnKindFullTurn covers the default-case full-turn
// path for an unknown turn kind, via fullResultFor pin.
func TestRenderMarkdown_UnknownTurnKindFullTurn(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		makeEntry(schema.Turn{Kind: "custom_kind", Message: llm.Assistant("custom text")}),
	}
	seq := 0
	opt := renderOpts{fullResultFor: &seq}
	out := renderMarkdown(transcript.Header{}, entries, 0, opt)
	if !strings.Contains(out, "custom text") {
		t.Errorf("expected custom text in full-turn output:\n%s", out)
	}
}
