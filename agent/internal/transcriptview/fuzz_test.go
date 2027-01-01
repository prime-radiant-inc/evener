//go:build evenerfuzz

package transcriptview

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/turnwindow"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/fuzz/oracle"
	"primeradiant.com/evener/llm"
)

// This file fuzzes jobResultBody (tool_result.go), the renderer that turns a
// job lifecycle tool-result JSON body into a status line ("job_id=… status=… …")
// followed by the de-escaped output. It reports false (falling back to generic
// JSON rendering) when the body does not decode as a jobResult or carries keys
// beyond the known set. Input is an arbitrary body string.

// FuzzArJobResultBody drives jobResultBody over fuzzed result bodies. Oracles:
//
//   - never panics on arbitrary/malformed JSON bytes;
//   - DETERMINISM: (rendered, ok) is a pure function of the body;
//   - STATUS-LINE SHAPE: whenever it renders (ok), the body carries the "job_id=",
//     "status=", and "transcript_ref=" fields the audit pivot relies on. (Field
//     VALUES may themselves contain newlines, so the fields are matched against the
//     whole rendered body, not a single physical line.)
//   - VALID UTF-8 preservation for valid-UTF-8 input.
func FuzzArJobResultBody(f *testing.F) {
	seeds := []string{
		"",
		`{"job_id":"j1","status":"completed","transcript_ref":"local:x","output":"hi\nthere"}`,
		`{"job_id":"j1","status":"running","transcript_ref":"","reason":"waiting"}`,
		`{"delegate_id":"d1","status":"completed","structured_result":{"n":1}}`,
		`{"job_id":"j1","status":"ok","unexpected_key":true}`, // extra key → fall back
		`{"transcript_ref":"local:only"}`,
		`not json`,
		`{"job_id":123}`,
		`{"job_id":"j","status":"s","output":"世界 🌍 é"}`,
		`[1,2,3]`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, body string) {
		rendered, ok := jobResultBody(body)

		if r2, ok2 := jobResultBody(body); r2 != rendered || ok2 != ok {
			t.Fatalf("jobResultBody non-deterministic")
		}

		if !ok {
			return
		}
		for _, field := range []string{"job_id=", "status=", "transcript_ref="} {
			if !strings.Contains(rendered, field) {
				t.Fatalf("jobResultBody rendering missing %q: %q", field, rendered)
			}
		}
		if utf8.ValidString(body) && !utf8.ValidString(rendered) {
			t.Fatalf("jobResultBody emitted invalid UTF-8 from valid input")
		}
	})
}

// This file fuzzes the outline text-transform surface in outline.go:
//
//   - boundOutline: joins outline lines into a single block bounded by
//     ConvBudgetChars, splicing an "… N turns elided …" marker when it drops the
//     middle. It is the flagship bound oracle here — feed pathological lines and
//     the rendered block must never exceed the budget.
//   - resultSizeNote / anyLineWiderThan: the per-round result-size summary that a
//     truncated/width-clamped result must flag.
//
// These are pure data→bounded-text functions: no disk, no network, no clock. The
// inputs are built entirely in memory.

// FuzzArBoundOutline drives boundOutline over a fuzzed set of outline lines.
// Oracles beyond never-panic:
//
//   - BOUNDED: the rendered content is never longer than ConvBudgetChars runes.
//     This is the load-bearing property — a truncation helper that blows its own
//     declared cap on adversarial input is a real bug.
//   - ELISION HONESTY: truncated ⇔ elidedTurns > 0, and whenever truncated the
//     "… N turns elided …" marker with the reported N is actually present.
//   - LINE FIDELITY: every non-marker line of the output is one of the input
//     lines (boundOutline may drop lines but must never synthesize or mangle a
//     surviving one), and the surviving lines are a head+tail slice in order.
//   - DETERMINISM: the same lines render identically twice.
//   - VALID UTF-8: valid-UTF-8 line inputs yield valid-UTF-8 output.
func FuzzArBoundOutline(f *testing.F) {
	seeds := []string{
		"",
		"0 · User · hi",
		"0 · User · hi\n1 · Assistant · shell · ok · 3 lines",
		strings.Repeat("x", 100),
		// A wall far over the budget so the elision path is exercised.
		strings.Repeat("7 · Assistant · a very long outline line indeed\n", 2000),
		// One single line that is itself over budget.
		strings.Repeat("y", ConvBudgetChars+5000),
		"a\n\n\nb\n\n",
		"héllo · ünïcode · 世界\nмир · 🌍",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, joined string) {
		// Split the fuzz input into outline lines. boundOutline is documented to
		// operate on a []string of already-rendered lines.
		lines := strings.Split(joined, "\n")

		content, truncated, elided := boundOutline(lines)

		// BOUNDED: never exceed the declared budget.
		if got := utf8.RuneCountInString(content); got > ConvBudgetChars {
			t.Fatalf("boundOutline exceeded ConvBudgetChars: %d > %d\n#lines=%d", got, ConvBudgetChars, len(lines))
		}

		// ELISION HONESTY.
		if truncated != (elided > 0) {
			t.Fatalf("boundOutline truncated=%v but elided=%d (must agree)", truncated, elided)
		}
		if truncated {
			marker := markerFor(elided)
			if !strings.Contains(content, marker) {
				t.Fatalf("boundOutline truncated but marker %q absent from output:\n%s", marker, content)
			}
			assertHeadTailSlice(t, lines, content, elided)
		} else if content != strings.Join(lines, "\n") {
			// Not truncated: the output is exactly the joined non-elided lines.
			t.Fatalf("boundOutline not truncated but content != join(lines)")
		}

		// VALID UTF-8 preservation: a valid-UTF-8 input must not become invalid.
		if utf8.ValidString(joined) && !utf8.ValidString(content) {
			t.Fatalf("boundOutline emitted invalid UTF-8 for valid input")
		}

		// DETERMINISM.
		content2, truncated2, elided2 := boundOutline(strings.Split(joined, "\n"))
		if content != content2 || truncated != truncated2 || elided != elided2 {
			t.Fatalf("boundOutline non-deterministic:\n a=(%q,%v,%d)\n b=(%q,%v,%d)", content, truncated, elided, content2, truncated2, elided2)
		}
	})
}

// markerFor is the exact elision marker boundOutline splices in for n dropped
// lines. Kept in lockstep with boundOutline's Fprintf format.
func markerFor(n int) string {
	return fmt.Sprintf("… %d turns elided — read a range to see them …", n)
}

// assertHeadTailSlice verifies that the surviving lines of a truncated outline
// are a contiguous prefix of the input (head) followed by a contiguous suffix
// (tail). boundOutline writes each head line with a trailing newline, then the
// marker followed by a newline, then the tail lines joined by newlines with no
// trailing newline — so splitting on the exact "marker\n" separator recovers head
// and tail unambiguously. These prefix/suffix relations catch any synthesis,
// reordering, or mangling of a surviving line; they never over-constrain (an
// empty line rendered as an empty tail is still a valid suffix).
func assertHeadTailSlice(t *testing.T, lines []string, content string, elided int) {
	t.Helper()
	before, after, ok := strings.Cut(content, markerFor(elided)+"\n")
	if !ok {
		return // marker presence already asserted by the caller
	}
	head := headLinesOf(before)
	tail := tailLinesOf(after)
	for i, h := range head {
		if i >= len(lines) || h != lines[i] {
			t.Fatalf("head line %d is not a prefix of the input: got %q", i, h)
		}
	}
	for i, tl := range tail {
		want := len(lines) - len(tail) + i
		if want < 0 || want >= len(lines) || tl != lines[want] {
			t.Fatalf("tail line %d is not a suffix of the input: got %q", i, tl)
		}
	}
}

// headLinesOf recovers the head lines from the "before marker" segment, where
// each head line carries a trailing newline (so the segment ends with one).
func headLinesOf(before string) []string {
	if before == "" {
		return nil
	}
	parts := strings.Split(before, "\n")
	return parts[:len(parts)-1] // drop the trailing empty from the final newline
}

// tailLinesOf recovers the tail lines from the "after marker" segment, which is
// the tail joined by newlines with no trailing newline (empty ⇒ no tail).
func tailLinesOf(after string) []string {
	if after == "" {
		return nil
	}
	return strings.Split(after, "\n")
}

// FuzzArResultSizeNote drives resultSizeNote (and, through it, anyLineWiderThan)
// over fuzzed tool-result bodies. Oracles:
//
//   - never panics on arbitrary result content;
//   - DETERMINISM: the note is a pure function of the paired results;
//   - TRUNCATION-FLAG HONESTY: the "[truncated]" suffix appears exactly when some
//     result body has more than resultBodyWholeMax non-empty lines OR a line wider
//     than resultLineMaxRunes runes — the same predicate the markdown renderer
//     uses, recomputed independently here.
func FuzzArResultSizeNote(f *testing.F) {
	seeds := []string{
		"",
		"one line",
		"a\nb\nc",
		strings.Repeat("line\n", resultBodyWholeMax+3),
		strings.Repeat("x", resultLineMaxRunes+5),
		"short\n" + strings.Repeat("w", resultLineMaxRunes+1) + "\nshort",
		"  \n\t\n   \n", // all-blank lines
		"héllo\n世界\n" + strings.Repeat("é", resultLineMaxRunes+2),
		strings.Repeat("é", resultLineMaxRunes), // at the rune limit, over it in bytes
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, body string) {
		call := &llm.ToolCallData{ID: "call-1", Name: "shell"}
		idx := &resultIndex{
			byCallID: map[string]pairedResult{
				"call-1": {result: &llm.ToolResultData{ToolCallID: "call-1", Content: body}},
			},
		}
		calls := []*llm.ToolCallData{call}

		note := resultSizeNote(calls, idx)

		// DETERMINISM.
		if note2 := resultSizeNote(calls, idx); note != note2 {
			t.Fatalf("resultSizeNote non-deterministic: %q vs %q", note, note2)
		}

		// TRUNCATION-FLAG HONESTY — recompute the predicate independently.
		n, widest := 0, 0
		for _, line := range strings.Split(body, "\n") {
			if strings.TrimSpace(line) != "" {
				n++
				widest = max(widest, utf8.RuneCountInString(line))
			}
		}
		wantTrunc := n > resultBodyWholeMax || widest > resultLineMaxRunes
		gotTrunc := strings.HasSuffix(note, "[truncated]")
		if gotTrunc != wantTrunc {
			t.Fatalf("resultSizeNote truncation flag = %v, want %v (n=%d, note=%q)", gotTrunc, wantTrunc, n, note)
		}
		// The note always names the line count when a result is paired.
		if !strings.HasPrefix(note, strconv.Itoa(n)+" lines") {
			t.Fatalf("resultSizeNote = %q, expected to start with %q", note, strconv.Itoa(n)+" lines")
		}
	})
}

// FuzzArTruncRunes drives runetrim.TruncRunes over fuzzed text and a bounded limit.
// Oracles: BOUNDED (≤ limit+1 runes, the +1 being the ellipsis), VALID UTF-8,
// PASSTHROUGH (inputs already within the limit are returned byte-identical), and
// DETERMINISM.
func FuzzArTruncRunes(f *testing.F) {
	seeds := []struct {
		s     string
		limit uint16
	}{
		{"", 10},
		{"short", 10},
		{"exactlyten", 10},
		{"this is a longer string than the limit", 10},
		{"héllo wörld 世界 🌍", 5},
		{strings.Repeat("é", 5000), 300},
		{"\x00\x01\x02control", 4},
	}
	for _, s := range seeds {
		f.Add(s.s, s.limit)
	}

	f.Fuzz(func(t *testing.T, s string, limit16 uint16) {
		limit := int(limit16)
		out := runetrim.TruncRunes(s, limit)

		if n := utf8.RuneCountInString(out); n > limit+1 {
			t.Fatalf("runetrim.TruncRunes exceeded limit+1: %d > %d (limit=%d)", n, limit+1, limit)
		}
		if utf8.ValidString(s) && !utf8.ValidString(out) {
			t.Fatalf("runetrim.TruncRunes emitted invalid UTF-8 from valid input")
		}
		if utf8.RuneCountInString(s) <= limit && out != s {
			t.Fatalf("runetrim.TruncRunes mangled an in-limit string: %q → %q", s, out)
		}
		if out2 := runetrim.TruncRunes(s, limit); out != out2 {
			t.Fatalf("runetrim.TruncRunes non-deterministic")
		}
	})
}

// FuzzArFirstLineClamp drives runetrim.FirstLineClamp over fuzzed multi-line text.
// Oracles: BOUNDED (≤ limit+1 runes), SINGLE LINE (no embedded newline — a
// clamped title can never span rows), NO SURROUNDING WHITESPACE (fields are
// flattened), VALID UTF-8, and DETERMINISM.
func FuzzArFirstLineClamp(f *testing.F) {
	seeds := []struct {
		s     string
		limit uint16
	}{
		{"", 20},
		{"one line", 20},
		{"   \n\n  first real line  \nsecond", 20},
		{"a very long single line that must be clamped down to size", 10},
		{"\t\t\n   spaced    out    words   \n", 100},
		{strings.Repeat("世界 ", 500), 50},
		{"line with\ttabs and    runs", 120},
	}
	for _, s := range seeds {
		f.Add(s.s, s.limit)
	}

	f.Fuzz(func(t *testing.T, s string, limit16 uint16) {
		limit := int(limit16)
		out := runetrim.FirstLineClamp(s, limit)

		if strings.ContainsAny(out, "\n\r") {
			t.Fatalf("runetrim.FirstLineClamp produced a multi-line result: %q", out)
		}
		if n := utf8.RuneCountInString(out); n > limit+1 {
			t.Fatalf("runetrim.FirstLineClamp exceeded limit+1: %d > %d", n, limit+1)
		}
		if out != strings.TrimSpace(out) {
			t.Fatalf("runetrim.FirstLineClamp left surrounding whitespace: %q", out)
		}
		if utf8.ValidString(s) && !utf8.ValidString(out) {
			t.Fatalf("runetrim.FirstLineClamp emitted invalid UTF-8 from valid input")
		}
		if out2 := runetrim.FirstLineClamp(s, limit); out != out2 {
			t.Fatalf("runetrim.FirstLineClamp non-deterministic")
		}
	})
}

// The full=true path is also driven for the never-panic floor (verbatim, no clamp).
func FuzzArTruncateBody(f *testing.F) {
	seeds := []string{
		"",
		"single line",
		"a\nb\nc\n",
		strings.Repeat("line\n", resultBodyWholeMax+50),
		strings.Repeat("x", resultLineMaxRunes+200) + "\nshort",
		"  \n\n\t\n   \n", // all-blank
		strings.Repeat("世界é🌍 ", resultLineMaxRunes) + "\n" + strings.Repeat("row\n", 40),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	// Small indent (2 spaces) + ellipsis rune + a little slack.
	const perLineAllowance = 5

	f.Fuzz(func(t *testing.T, body string) {
		// full=true: never-panic floor only.
		_ = truncateBody(body, true)

		out := truncateBody(body, false)

		for _, line := range strings.Split(out, "\n") {
			if n := utf8.RuneCountInString(line); n > resultLineMaxRunes+perLineAllowance {
				t.Fatalf("truncateBody line exceeds clamp: %d runes > %d\n  line=%q", n, resultLineMaxRunes+perLineAllowance, line)
			}
		}

		if len(nonEmptyLines(body)) > resultBodyWholeMax && !strings.Contains(out, "lines elided") {
			t.Fatalf("truncateBody condensed a >%d-line body but has no elision marker:\n%s", resultBodyWholeMax, out)
		}

		if utf8.ValidString(body) && !utf8.ValidString(out) {
			t.Fatalf("truncateBody emitted invalid UTF-8 from valid input")
		}
		if out2 := truncateBody(body, false); out != out2 {
			t.Fatalf("truncateBody non-deterministic")
		}
	})
}

const trenderKeyedEntry = `{"kind":"entry","seq":0,"turn":{"kind":"STEERING","message":{"role":"user","content":[{"kind":"text","text":"notice","SCHEMA_DISCLOSURE_KEYS":["tool:key"]}]}}}`

// This file fuzzes three transcript-rendering operations:
//
//   - rawLinesForRange (range.go): reads a transcript file and
//     returns semantic-only JSONL lines for a derived seq range.
//   - toolInputSummary (tool_summary.go): one-line bounded summary of a
//     tool call's JSON arguments.
//   - renderTranscript (selection.go): renders typed transcript turns,
//     ranges, tool-result pairings, and expanded pins into bounded markdown.
//
// Missing and empty files in t.TempDir exercise the reader's filesystem errors.

// trender_scanLines splits transcript bytes into lines the same way
// rawLinesForRange's bufio.Scanner does (same buffer sizing, same \r handling),
// so the subsequence oracle compares like against like. It reports ok=false
// if the scan stopped on an error rather than a clean EOF (Scan() returns
// false for both, so only Err() tells them apart) - the caller must not
// treat a truncated reference line set as if it were complete, since that
// would silently weaken the subsequence oracle instead of failing loudly.
func trender_scanLines(content []byte) (lines []string, ok bool) {
	scanner := bufio.NewScanner(bytes.NewReader(content))
	scanner.Buffer(make([]byte, 0, 64*1024), transcript.DefaultMaxLineBytes)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err() == nil
}

// trender_isSubsequence reports whether want is a subsequence of have (same
// order, gaps allowed).
func trender_isSubsequence(want, have []string) bool {
	i := 0
	for _, h := range have {
		if i < len(want) && want[i] == h {
			i++
		}
	}
	return i == len(want)
}

// trender_entryLinesAreProjection reports whether renderedEntries is, in file
// order, the public projection of a subset of fileLines.
//
// rawLinesForRange does not echo entry lines byte-for-byte. publicTranscriptLine
// renumbers "seq" to the derived public position (so a file whose own seq values
// disagree with their positions is renumbered on the way out) and redacts the
// private turn keys. Both sides are therefore canonicalised down to the part the
// render must reproduce exactly, and the comparison stays a real subsequence
// check over that part - order, multiplicity, and content of every other field.
//
// The seq the oracle drops here is not unchecked: trender_assertDerivedSeq
// asserts the renumbering exactly. Redaction is applied to the SOURCE side only,
// so a render that RETAINED a private key cannot match its source line and the
// subsequence check still fails on the leak.
func trender_entryLinesAreProjection(renderedEntries, fileLines []string) bool {
	// An ATTENTION_RESOLUTION entry, like a transcript-only one, is not redacted
	// by publicTranscriptLine, it is OMITTED (include=false,
	// session_tools_transcript.go). Leaving those
	// lines among the source candidates lets a render that emitted one find a
	// matching source line and satisfy the subsequence check, so the oracle
	// would accept the exact leak it exists to catch. A rendered entry of that
	// kind must match nothing.
	want := make([]string, 0, len(renderedEntries))
	for _, line := range renderedEntries {
		want = append(want, trender_canonicalEntry(line, false))
	}
	have := make([]string, 0, len(fileLines))
	for _, line := range fileLines {
		if trender_isOmittedKind(line) {
			continue
		}
		have = append(have, trender_canonicalEntry(line, true))
	}
	return trender_isSubsequence(want, have)
}

// trender_isOmittedKind reports whether a JSONL entry line is a turn the public
// projection leaves out: a kind TurnKind.PublicTranscript excludes, or a
// compaction fold copy, which holds no public position because its original
// already supplied it. A line that is not a decodable entry is not one, which
// leaves it to the ordinary comparison.
func trender_isOmittedKind(line string) bool {
	var entry map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		return false
	}
	// Classify through a type with the transcript's own field names, never a map
	// lookup: encoding/json matches names case-insensitively and takes the last
	// occurrence, so a turn spelling kind or original_ordinal twice in different
	// cases is classified one way here and another way by the strict decode.
	var turn struct {
		Kind            *schema.TurnKind `json:"kind"`
		OriginalOrdinal *uint64          `json:"original_ordinal"`
	}
	if err := json.Unmarshal(entry["turn"], &turn); err != nil {
		return false
	}
	if turn.Kind == nil {
		return false
	}
	return !turn.Kind.PublicTranscript() || turn.OriginalOrdinal != nil
}

// trender_canonicalEntry re-encodes one JSONL line into the form the projection
// oracle compares: "seq" dropped (the renderer renumbers it), and - on the
// source side (redactPrivate) - private turn and message-part fields dropped.
// Untouched nested values stay raw. The rendered side keeps all fields, so a
// private key there cannot match its redacted source.
//
// A line that is not a JSON object is returned unchanged; it can then never
// equal a rendered entry line, which is the comparison outcome we want.
func trender_canonicalEntry(line string, redactPrivate bool) string {
	var entry map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		return line
	}
	delete(entry, "seq")
	var turn map[string]json.RawMessage
	if err := json.Unmarshal(entry["turn"], &turn); err == nil {
		if redactPrivate {
			delete(turn, "attention_id")
			delete(turn, "attention_resolution")
			delete(turn, "delegate_delivery_commits")
			for key := range turn {
				if strings.EqualFold(key, "original_ordinal") {
					delete(turn, key)
				}
			}
			if msg, ok := turn["message"]; ok {
				turn["message"] = trender_publicMessage(msg)
			}
		}
		encodedTurn, err := json.Marshal(turn)
		if err != nil {
			return line
		}
		entry["turn"] = encodedTurn
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return line
	}
	return string(encoded)
}

func trender_publicMessage(raw json.RawMessage) json.RawMessage {
	var msg map[string]json.RawMessage
	var parts []json.RawMessage
	if json.Unmarshal(raw, &msg) != nil || json.Unmarshal(msg["content"], &parts) != nil {
		return raw
	}
	hasKeys := false
	for i, rawPart := range parts {
		var part map[string]json.RawMessage
		if json.Unmarshal(rawPart, &part) != nil {
			continue
		}
		count := len(part)
		for k, v := range part {
			if strings.EqualFold(k, "schema_disclosure_keys") {
				hasKeys = hasKeys || string(v) != "null"
				delete(part, k)
			}
		}
		if len(part) != count {
			parts[i], _ = json.Marshal(part)
		}
	}
	if !hasKeys {
		return raw
	}
	msg["content"], _ = json.Marshal(parts)
	projected, _ := json.Marshal(msg)
	return projected
}

// trender_assertDerivedSeq asserts the numbering the projection oracle drops:
// every returned entry carries its derived public position, so the first one is
// max(startSeq, 0) and each later one adds exactly 1.
func trender_assertDerivedSeq(t *testing.T, renderedEntries []string, startSeq int) {
	t.Helper()
	first := startSeq
	if first < 0 {
		first = 0
	}
	for i, line := range renderedEntries {
		var entry struct {
			Seq *int `json:"seq"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.Seq == nil {
			t.Fatalf("returned entry %d carries no decodable seq: %q (err %v)", i, line, err)
		}
		if *entry.Seq != first+i {
			t.Fatalf("returned entry %d carries seq %d, want derived seq %d", i, *entry.Seq, first+i)
		}
	}
}

// FuzzRawLinesForRange drives rawLinesForRange over fuzzed transcript content and
// a fuzzed seq range. Oracles:
//   - never panics;
//   - CONSISTENT SLICE: on success, every non-empty entry line of the returned
//     content is the public projection of a line of the input file, in file
//     order (a subsequence of the input's projected scanned lines) — the render
//     can only echo real transcript lines, never synthesize or reorder them. The
//     projection renumbers "seq" and redacts private turn keys; nothing else may
//     differ, and the renumbering itself is asserted exactly.
func FuzzRawLinesForRange(f *testing.F) {
	seeds := []struct {
		content    string
		start, end int
	}{
		{`{"kind":"header","format_version":2,"session_id":"s1","system_prompt":"private"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT"}}
{"kind":"entry","seq":1,"turn":{"kind":"ASSISTANT"}}`, 0, 1},
		{`{"kind":"header","format_version":2,"session_id":"s2"}
{"kind":"entry"}
not json
{"kind":"weird"}
{"kind":"entry"}`, 0, 10},
		{`{"kind":"header","format_version":2,"session_id":"s3"}`, 0, 0},
		{"", 0, 0},
		{"\n\n\n", 0, 5},
		{`{"kind":"header","format_version":2,"session_id":"s4"}
{"kind":"entry"}`, 5, 2},
		{`{"kind":"header","format_version":2,"session_id":"s5"}` + "\n" + trenderKeyedEntry + "\n", 0, 0},
		{`{"kind":"header","format_version":2,"session_id":"s6"}` + "\n" + strings.Replace(trenderKeyedEntry, `["tool:key"]`, `null`, 1) + "\n", 0, 0},
	}
	for _, s := range seeds {
		f.Add([]byte(s.content), s.start, s.end)
	}
	// A seed large enough to trip the 200k-rune hard cap (head-only truncation).
	var big bytes.Buffer
	big.WriteString(`{"kind":"header","format_version":2,"session_id":"big"}` + "\n")
	for i := 0; i < 4000; i++ {
		big.WriteString(`{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT"}}` + "\n")
	}
	f.Add(big.Bytes(), 0, 5000)

	f.Fuzz(func(t *testing.T, content []byte, startSeq, endSeq int) {
		path := filepath.Join(t.TempDir(), "t.jsonl")
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatalf("write temp transcript: %v", err)
		}

		result, lines, skipped, truncated, err := rawLinesForRange(context.Background(), path, "", startSeq, endSeq)
		if err != nil {
			return // open/empty/scan error: no-panic floor proven for this input
		}
		if skipped < 0 || lines < 0 {
			t.Fatalf("negative count: lines=%d skipped=%d", lines, skipped)
		}

		fileLines, ok := trender_scanLines(content)
		if !ok {
			t.Fatalf("oracle scan of fuzzed content failed unexpectedly (result was err == nil, so rawLinesForRange scanned it cleanly)")
		}
		// Recover the lines rawLinesForRange actually WROTE by splitting on "\n"
		// (it emits each scanned line verbatim followed by "\n"). Re-scanning the
		// result with a bufio.Scanner would wrongly strip a second trailing "\r"
		// (ScanLines drops a CR before a newline), so split, don't re-scan.
		resultLines := strings.Split(result, "\n")
		nonEmpty := make([]string, 0, len(resultLines))
		for _, l := range resultLines {
			if l != "" {
				nonEmpty = append(nonEmpty, l)
			}
		}
		// The header may legitimately be an empty first line; exclude empties from
		// BOTH sides so the subsequence relation stays honest.
		haveNonEmpty := make([]string, 0, len(fileLines))
		for _, l := range fileLines {
			if l != "" {
				haveNonEmpty = append(haveNonEmpty, l)
			}
		}
		if len(nonEmpty) == 0 {
			t.Fatal("successful semantic JSONL render omitted its header")
		}
		var header map[string]any
		if err := json.Unmarshal([]byte(nonEmpty[0]), &header); err != nil || header["kind"] != "header" {
			t.Fatalf("semantic header = %q, error %v", nonEmpty[0], err)
		}
		if _, leaked := header["system_prompt"]; leaked {
			t.Fatalf("semantic header retained system_prompt: %q", nonEmpty[0])
		}
		trender_assertDerivedSeq(t, nonEmpty[1:], startSeq)
		if !trender_entryLinesAreProjection(nonEmpty[1:], haveNonEmpty) {
			t.Fatalf("rendered entry lines are not a projected subsequence of the transcript\n range=[%d,%d] truncated=%v\n result lines=%#v\n file lines=%#v",
				startSeq, endSeq, truncated, nonEmpty[1:], haveNonEmpty)
		}
	})

	// A guaranteed-missing path exercises the open-error branch deterministically.
	f.Add([]byte("__missing__"), 0, 0)
}

// FuzzToolInputSummary drives toolInputSummary over a fuzzed tool name and
// fuzzed JSON arguments. Oracle: DETERMINISM — the summary is a pure function of
// (name, args) and must not vary across calls (the unknown-tool path sorts keys
// precisely so map iteration cannot make it wobble). It also proves the
// never-panic floor over arbitrary/malformed argument bytes.
func FuzzToolInputSummary(f *testing.F) {
	seeds := []struct {
		name string
		args string
	}{
		{"shell", `{"command":"ls -la /tmp","intent":"look"}`},
		{"read_file", `{"file_path":"/a/b.go","offset":10,"limit":50}`},
		{"write_file", `{"file_path":"/a/b.go","content":"package main"}`},
		{"edit_file", `{"file_path":"/a","old_string":"x","new_string":"yy","replace_all":true}`},
		{"grep", `{"pattern":"foo","path":"/src"}`},
		{"glob", `{"pattern":"**/*.go","path":"/src"}`},
		{"web_fetch", `{"url":"https://example.com/x?y=1","question":"why"}`},
		{"web_search", `{"query":"how to fuzz"}`},
		{"delegate", `{"prompt":"do the thing","agent_type":"coder","max_wait_ms":5000}`},
		{"job_send_message", `{"target":"job7","message":"ping"}`},
		{"delegate_send", `{"to":"child","content":"go on"}`},
		{"use_skill", `{"skill_name":"par"}`},
		{"unknown_tool", `{"z":1,"a":"two","m":{"nested":true},"b":false}`},
		{"", ``},
		{"shell", `not json`},
		{"read_file", `{"file_path":123}`},
		{"unknown_tool", `[1,2,3]`},
	}
	for _, s := range seeds {
		f.Add(s.name, []byte(s.args))
	}

	f.Fuzz(func(t *testing.T, name string, args []byte) {
		fn := func(in []byte) string { return toolInputSummary(name, json.RawMessage(in)) }
		oracle.Deterministic[[]byte, string](t, fn, args, func(a, b string) bool { return a == b })
	})
}

// FuzzRenderTranscriptProgram drives the full typed markdown-rendering path
// using a small finite input language. The language constructs valid and
// deliberately malformed transcript shapes without decoding arbitrary wire
// data, so each replay remains bounded and deterministic. Oracles:
//
//   - DETERMINISM: rendering and its provenance metadata are stable;
//   - ACCOUNTING: rendered + elided turns equals the supplied entry count;
//   - BOUNDS: the hard-cap contract holds even for a pinned full result;
//   - STRUCTURE: every successful render retains its document header.
func FuzzRenderTranscriptProgram(f *testing.F) {
	for scenario := byte(0); scenario < 13; scenario++ {
		f.Add([]byte{scenario}, "fuzz payload")
	}
	// Exercise the bulk byte bound at the first byte of a multibyte rune.
	f.Add([]byte{5}, strings.Repeat("a", 47)+string(rune(0x20AC)))
	f.Add([]byte{5}, `range="`)
	f.Add([]byte{5}, "expand_turn=123")
	f.Add([]byte{5}, "\n## Turn 123 — User\n")
	f.Add([]byte{5}, "## Turn ")
	f.Add([]byte{5}, "## Turn 0 — Assistant")
	f.Add([]byte{5}, "\n## Turn 0 — \n## Turn 0 — \n## Turn 0 — \n")
	f.Add([]byte{6}, "\n- read_transcript(transcript_ref, expand_turn=123)\n")

	f.Fuzz(func(t *testing.T, program []byte, payload string) {
		scenario := trenderScenario(program)
		header, entries, rangeSpec, opt := trender_program(program, payload)

		got, meta := renderTranscript(header, entries, rangeSpec, opt)
		again, againMeta := renderTranscript(header, entries, rangeSpec, opt)
		if got != again || !reflect.DeepEqual(meta, againMeta) {
			t.Fatalf("renderTranscript was not deterministic for program=%x", program)
		}
		if meta.TurnsTotal != len(entries) {
			t.Fatalf("TurnsTotal = %d, want %d", meta.TurnsTotal, len(entries))
		}
		if meta.TurnsRendered+meta.ElidedTurns != meta.TurnsTotal {
			t.Fatalf("rendered + elided = %d + %d, want %d", meta.TurnsRendered, meta.ElidedTurns, meta.TurnsTotal)
		}
		if meta.TurnsRendered == 0 {
			if meta.FirstRendered != 0 || meta.LastRendered != -1 {
				t.Fatalf("empty render span = [%d,%d], want [0,-1]", meta.FirstRendered, meta.LastRendered)
			}
		} else if meta.FirstRendered < 0 || meta.LastRendered < meta.FirstRendered || meta.LastRendered >= len(entries) {
			t.Fatalf("invalid render span = [%d,%d] for %d entries", meta.FirstRendered, meta.LastRendered, len(entries))
		} else if meta.SelectedTurns == nil && meta.LastRendered-meta.FirstRendered+1 != meta.TurnsRendered {
			t.Fatalf("render span [%d,%d] has %d turns, metadata says %d", meta.FirstRendered, meta.LastRendered, meta.LastRendered-meta.FirstRendered+1, meta.TurnsRendered)
		}
		if meta.SelectedTurns != nil {
			// Bulk fixtures contain complete literal text bodies. Remove those
			// known source bytes before reading structure, since arbitrary payloads
			// may themselves quote headings and recovery calls.
			structure := got
			for _, entry := range entries {
				for _, part := range entry.Turn.Message.Content {
					if part.Kind == llm.ContentText && part.Text != "" {
						structure = strings.ReplaceAll(structure, part.Text, "")
					}
				}
			}
			bulkPayload := strings.Map(func(r rune) rune {
				if r == '\n' || r == '#' {
					return ' '
				}
				return r
			}, trenderUTF8Prefix(trender_boundedPayload(payload), 48))
			if bulkPayload != "" {
				structure = strings.ReplaceAll(structure, "old "+bulkPayload+" ", "")
				structure = strings.ReplaceAll(structure, "front "+bulkPayload+" ", "")
			}
			shown := transcriptHeadingTurns(t, structure)
			if !slices.Equal(shown, meta.SelectedTurns) || len(shown) != meta.TurnsRendered {
				t.Fatalf("actual selected addresses=%v, metadata=%v count=%d", shown, meta.SelectedTurns, meta.TurnsRendered)
			}
			start, end := parseRange(rangeSpec, len(entries))
			for _, seq := range shown {
				if seq < start || seq > end {
					t.Fatalf("selected turn %d outside requested [%d,%d]", seq, start, end)
				}
			}
			if len(shown) > 0 && (shown[0] != meta.FirstRendered || shown[len(shown)-1] != meta.LastRendered) {
				t.Fatalf("actual address bounds=%v, metadata=[%d,%d]", shown, meta.FirstRendered, meta.LastRendered)
			}
			var omittedUsers []int
			for seq := start; seq <= end; seq++ {
				if slices.Contains(shown, seq) {
					if entries[seq].Turn.Kind == schema.TurnUserInput {
						for _, part := range entries[seq].Turn.Message.Content {
							if part.Kind == llm.ContentText && !strings.Contains(got, part.Text) {
								t.Fatalf("selected user %d lost complete text", seq)
							}
						}
					}
					continue
				}
				if entries[seq].Turn.Kind == schema.TurnUserInput {
					omittedUsers = append(omittedUsers, seq)
				}
			}
			if !slices.IsSorted(shown) || len(slices.Compact(slices.Clone(shown))) != len(shown) {
				t.Fatalf("selected addresses are not strictly chronological: %v", shown)
			}
			if recovered := transcriptRecoveryTurns(t, structure); !slices.Equal(recovered, omittedUsers) {
				t.Fatalf("omitted user addresses=%v, want %v", recovered, omittedUsers)
			}
			var wantGaps []string
			for seq := start; seq <= end; seq++ {
				if slices.Contains(shown, seq) {
					continue
				}
				first := seq
				for seq < end && !slices.Contains(shown, seq+1) {
					seq++
				}
				wantGaps = append(wantGaps, fmt.Sprintf(`range="%d-%d"`, first, seq))
			}
			var actualGaps []string
			gapPattern := `(?m)^_[^\n]*read_transcript\(transcript_ref, range="(\d+)-(\d+)"\)[^\n]*_$`
			for _, match := range regexp.MustCompile(gapPattern).FindAllStringSubmatch(structure, -1) {
				actualGaps = append(actualGaps, fmt.Sprintf(`range="%s-%s"`, match[1], match[2]))
			}
			if !slices.Equal(actualGaps, wantGaps) {
				t.Fatalf("range recovery addresses=%v, want exact omitted spans %v", actualGaps, wantGaps)
			}
			if len(got) > ConvBudgetChars {
				t.Fatalf("user-prioritized range uses %d bytes, budget=%d", len(got), ConvBudgetChars)
			}
		}
		if meta.TurnsRendered < meta.TurnsTotal && !meta.Truncated {
			t.Fatal("elided turns did not set Truncated")
		}
		if !strings.HasPrefix(got, "# Transcript: ") {
			t.Fatalf("missing document header: %q", got)
		}
		if len([]rune(got)) > HardCapChars {
			t.Fatalf("rendered %d runes, exceeds hard cap %d", len([]rune(got)), HardCapChars)
		}
		if !utf8.ValidString(got) {
			t.Fatal("rendered markdown is not valid UTF-8")
		}
		if opt.fullResultFor != nil {
			trenderAssertPagedExpansion(t, header, entries, rangeSpec, opt)
		}

		switch scenario {
		case 7:
			if lines := strings.Count(got, "full line"); lines < 35 {
				t.Fatalf("in-range pinned result was condensed to %d lines, want all 35", lines)
			}
		case 8:
			if !strings.Contains(got, "pinned turn 0 (full result, outside range)") {
				t.Fatalf("result-seq pin did not render its out-of-range owner: %q", got)
			}
			if lines := strings.Count(got, "outside line"); lines < 35 {
				t.Fatalf("out-of-range pinned result was condensed to %d lines, want all 35", lines)
			}
		case 9:
			if !meta.Truncated {
				t.Fatal("hard-cap scenario did not set Truncated")
			}
			if !strings.Contains(got, "content truncated at the 200,000-character hard cap") {
				t.Fatalf("hard-cap scenario omitted truncation marker: %q", got)
			}
		}
	})
}

func trenderExpectedPairedExpansionJSONL(t *testing.T, path string, entries []transcript.Entry, pin int) []byte {
	t.Helper()
	if len(entries) < 2 {
		t.Fatalf("paired expansion fixture has %d entries, want at least 2", len(entries))
	}
	if pin != 0 && pin != 1 {
		t.Fatalf("paired expansion pin = %d, want assistant 0 or its result 1", pin)
	}
	if entries[0].Turn.Kind != schema.TurnAssistant || entries[1].Turn.Kind != schema.TurnToolResults {
		t.Fatalf("paired expansion fixture starts with %s/%s, want ASSISTANT/TOOL_RESULTS", entries[0].Turn.Kind, entries[1].Turn.Kind)
	}

	callID := ""
	for _, part := range entries[0].Turn.Message.Content {
		if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.ID != "" {
			if callID != "" {
				t.Fatal("paired expansion fixture has more than one owned tool call")
			}
			callID = part.ToolCall.ID
		}
	}
	resultCallID := ""
	for _, part := range entries[1].Turn.Message.Content {
		if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID != "" {
			if resultCallID != "" {
				t.Fatal("paired expansion fixture has more than one owned tool result")
			}
			resultCallID = part.ToolResult.ToolCallID
		}
	}
	if callID == "" || resultCallID != callID {
		t.Fatalf("paired expansion ownership = call %q/result %q", callID, resultCallID)
	}

	persisted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	records := bytes.SplitAfter(persisted, []byte{'\n'})
	if len(records) != len(entries)+2 || len(records[len(records)-1]) != 0 {
		t.Fatalf("persisted records = %d with trailing bytes %d, want header + %d newline-terminated entries", len(records)-1, len(records[len(records)-1]), len(entries))
	}
	return append(bytes.Clone(records[1]), records[2]...)
}

func trenderAssertPagedExpansion(t *testing.T, header transcript.Header, entries []transcript.Entry, rangeSpec string, opt renderOpts) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "paged.transcript.jsonl")
	header.SessionID = "paged"
	w, err := transcript.NewWriter(path, header)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if _, err := w.Record(entry.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			_ = w.Close()
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	want := trenderExpectedPairedExpansionJSONL(t, path, entries, *opt.fullResultFor)

	const pageBytes = 64
	firstAny, err := readMarkdownPage(context.Background(), path, "", "local:paged", opt.meta, rangeSpec, opt.fullResultFor, 0, pageBytes)
	if err != nil {
		t.Fatal(err)
	}
	first, ok := firstAny.(MarkdownEnvelope)
	if !ok || first.Expansion == nil {
		t.Fatalf("first expansion page = %#v", firstAny)
	}
	firstBytes, err := first.Expansion.DecodedBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstBytes, want[:len(firstBytes)]) {
		t.Fatalf("first expansion page for pin %d does not match persisted transcript JSONL: got %q want %q", *opt.fullResultFor, firstBytes, want[:len(firstBytes)])
	}
	if first.Expansion.Representation != transcriptV2JSONLRepresentation || first.Expansion.TotalBytes != len(want) {
		t.Fatalf("first expansion metadata = %#v, want representation %q and %d bytes", first.Expansion, transcriptV2JSONLRepresentation, len(want))
	}
	if len(want) <= len(firstBytes) {
		if first.Continuation != nil {
			t.Fatalf("complete expansion returned continuation %#v", first.Continuation)
		}
		return
	}
	if first.Continuation == nil || first.Continuation.OffsetBytes != len(firstBytes) {
		t.Fatalf("first continuation = %#v, want offset %d", first.Continuation, len(firstBytes))
	}

	secondAny, err := readMarkdownPage(context.Background(), path, "", "local:paged", opt.meta, rangeSpec, opt.fullResultFor, first.Continuation.OffsetBytes, pageBytes)
	if err != nil {
		t.Fatal(err)
	}
	second, ok := secondAny.(MarkdownEnvelope)
	if !ok || second.Expansion == nil {
		t.Fatalf("second expansion page = %#v", secondAny)
	}
	secondBytes, err := second.Expansion.DecodedBytes()
	if err != nil {
		t.Fatal(err)
	}
	start := first.Continuation.OffsetBytes
	if !bytes.Equal(secondBytes, want[start:start+len(secondBytes)]) {
		t.Fatal("second expansion page does not continue persisted transcript JSONL")
	}
}

func trenderScenario(program []byte) byte {
	if len(program) == 0 {
		return 0
	}
	return program[0] % 13
}

func trender_program(program []byte, payload string) (transcript.Header, []transcript.Entry, string, renderOpts) {
	scenario := trenderScenario(program)
	payload = trender_boundedPayload(payload)
	bulkPayload := strings.Map(func(r rune) rune {
		if r == '\n' || r == '#' {
			return ' '
		}
		return r
	}, trenderUTF8Prefix(payload, 48))

	header := transcript.Header{Task: "task " + payload}
	opt := renderOpts{meta: schema.SessionMeta{
		Name:           "session " + payload,
		OriginalPrompt: "prompt " + payload,
	}}

	part := func(kind llm.ContentKind, text string) llm.ContentPart {
		return llm.ContentPart{Kind: kind, Text: text}
	}
	call := func(id, name, args string) llm.ContentPart {
		return llm.ContentPart{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:        id,
				Name:      name,
				Arguments: json.RawMessage(args),
			},
		}
	}
	result := func(id, name, content string, isError bool) llm.ContentPart {
		return llm.ContentPart{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: id,
				Name:       name,
				Content:    content,
				IsError:    isError,
			},
		}
	}
	entry := func(kind schema.TurnKind, parts ...llm.ContentPart) transcript.Entry {
		return transcript.Entry{
			Kind: "entry",
			Turn: schema.Turn{
				Kind:    kind,
				Message: llm.Message{Content: parts},
			},
		}
	}

	switch scenario {
	case 0:
		return header, nil, "", opt
	case 1:
		entries := []transcript.Entry{
			entry(schema.TurnUserInput, part(llm.ContentText, "user "+payload)),
			entry(schema.TurnAssistant,
				llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "think " + payload}},
				llm.ContentPart{Kind: llm.ContentRedThinking},
				part(llm.ContentText, "assistant "+payload),
				call("call-shell", "shell", `{"command":"printf hi","intent":"inspect"}`),
				call("call-result", "communicate", `{"message":"done"}`),
				llm.ContentPart{Kind: llm.ContentToolCall},
			),
			entry(schema.TurnToolResults,
				result("call-shell", "shell", "line one\n```\nline two", false),
				result("call-result", "communicate", `{"accepted":true}`, false),
				result("orphan", "read_file", `{"path":"/tmp/a","ok":true}`, true),
			),
			entry(schema.TurnSteering, part(llm.ContentText, "steer\nsecond line")),
			entry(schema.TurnSummary, part(llm.ContentText, "summary")),
			entry(schema.TurnCheckpoint),
			entry(schema.TurnSystem),
			entry(schema.TurnTool),
			entry(schema.TurnKind("FUTURE")),
		}
		return header, entries, "", opt
	case 2:
		entries := []transcript.Entry{
			entry(schema.TurnAssistant,
				call("one", "read_file", `{"file_path":"/tmp/a","offset":1,"limit":2}`),
				call("two", "reply", `{"message":"custom result"}`),
			),
			entry(schema.TurnToolResults,
				result("one", "read_file", `{"nested":{"x":1},"items":[true,false]}`, false),
				result("one", "read_file", "later duplicate is ignored", true),
				result("two", "reply", `{"accepted":true}`, false),
				result("", "missing", "dropped", false),
			),
		}
		opt.resultToolName = "reply"
		return header, entries, "0-1", opt
	case 3:
		bodyBytes, err := json.Marshal(struct {
			JobID            string          `json:"job_id"`
			Status           string          `json:"status"`
			Reason           string          `json:"reason"`
			TranscriptRef    string          `json:"transcript_ref"`
			Output           string          `json:"output"`
			StructuredResult map[string]bool `json:"structured_result"`
			Delivered        bool            `json:"delivered"`
		}{
			JobID:            "job-1",
			Status:           "completed",
			Reason:           "done",
			TranscriptRef:    "local:child",
			Output:           payload,
			StructuredResult: map[string]bool{"ok": true},
			Delivered:        true,
		})
		if err != nil {
			panic(err)
		}
		entries := []transcript.Entry{
			entry(schema.TurnAssistant, call("job", "delegate", `{"prompt":"child"}`)),
			entry(schema.TurnToolResults, result("job", "delegate", string(bodyBytes), false)),
		}
		return header, entries, "last:2", opt
	case 4:
		entries := []transcript.Entry{
			entry(schema.TurnAssistant, call("job", "delegate_send", `not json`)),
			entry(schema.TurnToolResults, result("job", "delegate_send", `{"job_id":"job-2","status":"failed","extra":{"kept":true}}`, true)),
			entry(schema.TurnToolResults, result("orphan", "unknown", strings.Repeat("line\n", 36), false)),
		}
		return header, entries, "last:99", opt
	case 5:
		entries := trender_manyEntries(48, strings.Repeat("old "+bulkPayload+" ", 140))
		return header, entries, "", opt
	case 6:
		entries := trender_manyEntries(48, strings.Repeat("front "+bulkPayload+" ", 140))
		return header, entries, "start:48", opt
	case 7:
		header, opt = trenderPinnedFixture()
		entries := []transcript.Entry{
			entry(schema.TurnAssistant, call("pinned", "read_file", `{"file_path":"/tmp/pin"}`)),
			entry(schema.TurnToolResults, result("pinned", "read_file", strings.Repeat("full line\n", 35), false)),
		}
		pin := 0
		opt.fullResultFor = &pin
		return header, entries, "0-1", opt
	case 8:
		header, opt = trenderPinnedFixture()
		entries := []transcript.Entry{
			entry(schema.TurnAssistant, call("pinned", "shell", `{"command":"echo pin"}`)),
			entry(schema.TurnToolResults, result("pinned", "shell", strings.Repeat("outside line\n", 35), false)),
		}
		entries = append(entries, trender_manyEntries(45, "later fixture")...)
		// Pinning the result entry (rather than its assistant owner) exercises
		// the result-to-call ownership lookup used by expand_turn.
		pin := 1
		opt.fullResultFor = &pin
		return header, entries, "last:1", opt
	case 9:
		header, opt = trenderPinnedFixture()
		entries := []transcript.Entry{
			entry(schema.TurnAssistant, call("pinned", "read_file", `{"file_path":"/tmp/pin"}`)),
			entry(schema.TurnToolResults, result("pinned", "read_file", strings.Repeat("very long pinned result\n", 11000), false)),
		}
		pin := 0
		opt.fullResultFor = &pin
		return header, entries, "0-1", opt
	case 10:
		return header, []transcript.Entry{entry(schema.TurnUserInput, part(llm.ContentText, payload))}, "last:0", opt
	case 11:
		return header, trender_manyEntries(3, payload), "invalid-range", opt
	default:
		entries := []transcript.Entry{
			entry(schema.TurnAssistant,
				part(llm.ContentText, payload),
				call("bad", "unknown_tool", `{"z":1,"a":"two"}`),
			),
			entry(schema.TurnToolResults, result("bad", "unknown_tool", "plain body", false)),
		}
		return header, entries, "2-1", opt
	}
}

func trenderPinnedFixture() (transcript.Header, renderOpts) {
	return transcript.Header{Task: "pinned fixture"}, renderOpts{meta: schema.SessionMeta{
		Name:           "pinned fixture",
		OriginalPrompt: "pinned fixture",
	}}
}

func trender_manyEntries(n int, body string) []transcript.Entry {
	entries := make([]transcript.Entry, 0, n)
	for i := 0; i < n; i++ {
		kind := schema.TurnUserInput
		role := llm.RoleUser
		if i%2 == 1 {
			kind = schema.TurnAssistant
			role = llm.RoleAssistant
		}
		entries = append(entries, transcript.Entry{
			Kind: "entry",
			Turn: schema.Turn{
				Kind: kind,
				Message: llm.Message{
					Role:    role,
					Content: []llm.ContentPart{{Kind: llm.ContentText, Text: body}},
				},
			},
		})
	}
	return entries
}

func trender_boundedPayload(payload string) string {
	const maxBytes = 256
	if len(payload) > maxBytes {
		payload = payload[:maxBytes]
	}
	payload = strings.ToValidUTF8(payload, "?")
	if payload == "" {
		return "payload"
	}
	return payload
}

func trenderUTF8Prefix(value string, maxBytes int) string {
	if len(value) <= maxBytes {
		return value
	}
	limit := maxBytes
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}

// FuzzTranscriptRangeSpec drives the transcript read-range grammar, whose input
// is a string the MODEL writes into a tool call. It has two entry points with a
// deliberate difference — one falls back, one reports — and the pair is easy to
// let drift apart.
//
// Oracles come from the documented grammar rather than from re-deriving it:
//
//   - parseRange never fails. It is the lenient entry point, so whatever the
//     model writes it must yield usable bounds; a malformed spec resolves to
//     exactly what an empty spec resolves to, which is the documented fallback.
//   - Bounds are always inside the entry list. These indexes are used to slice
//     entries, so an unclamped value is an out-of-range panic in a tool call,
//     and turnwindow's clamp is the only thing standing between the model and that.
//   - The two entry points agree whenever the strict one accepts. If they
//     diverge, the tool layer reports one range and renders another.
//   - An empty entry list is not an error, and a reversed "N-M" selects
//     nothing; both are the empty range (0, -1).
//   - The grammar's anchors hold: "last:N" always ends at the final entry, and
//     "start:N" always begins at the first.
func FuzzTranscriptRangeSpec(f *testing.F) {
	f.Add("", 10)
	f.Add("last:3", 10)
	f.Add("start:2", 10)
	f.Add("2-5", 10)
	f.Add("5-2", 10)
	f.Add("last:0", 10)
	f.Add("last:-1", 10)
	f.Add("start:999999", 3)
	f.Add("999999-999999", 3)
	f.Add("-", 10)
	f.Add("--", 10)
	f.Add("1-", 10)
	f.Add("garbage", 10)
	f.Add("last:3", 0)
	f.Add("2-5", -1)

	f.Fuzz(func(t *testing.T, spec string, entryCount int) {
		if len(spec) > 256 {
			t.Skip()
		}
		// Keep the count in the range a transcript can actually reach; the
		// interesting behaviour is at the boundaries, not at arithmetic overflow.
		if entryCount > 1<<20 {
			entryCount %= 1 << 20
		}
		if entryCount < -16 {
			entryCount = -16
		}

		start, end := parseRange(spec, entryCount)

		if entryCount <= 0 {
			if start != 0 || end != -1 {
				t.Fatalf("parseRange(%q, %d) = (%d, %d), want the empty range (0, -1)", spec, entryCount, start, end)
			}
			return
		}

		// A reversed "N-M" selects nothing: the empty range (0, -1).
		if lo, hi, ok := turnwindow.ParseDash(spec); ok && lo > hi {
			if start != 0 || end != -1 {
				t.Fatalf("reversed %q resolved to (%d, %d), want the empty range (0, -1)", spec, start, end)
			}
			return
		}

		if start < 0 || start > entryCount-1 {
			t.Fatalf("parseRange(%q, %d) start %d is outside [0, %d]", spec, entryCount, start, entryCount-1)
		}
		if end < 0 || end > entryCount-1 {
			t.Fatalf("parseRange(%q, %d) end %d is outside [0, %d]", spec, entryCount, end, entryCount-1)
		}

		strictStart, strictEnd, err := parseRangeErr(spec, entryCount)
		if err != nil {
			if !errors.Is(err, turnwindow.ErrMalformed) {
				t.Fatalf("parseRangeErr(%q, %d) failed with an unexpected error: %v", spec, entryCount, err)
			}
			// The lenient path must land exactly where an empty spec lands.
			defStart, defEnd, defErr := parseRangeErr("", entryCount)
			if defErr != nil {
				t.Fatalf("parseRangeErr(\"\", %d) errored: %v", entryCount, defErr)
			}
			if start != defStart || end != defEnd {
				t.Fatalf("malformed %q resolved to (%d, %d), want the default (%d, %d)",
					spec, start, end, defStart, defEnd)
			}
			return
		}

		if start != strictStart || end != strictEnd {
			t.Fatalf("parseRange(%q, %d) = (%d, %d) but parseRangeErr gave (%d, %d)",
				spec, entryCount, start, end, strictStart, strictEnd)
		}

		// Grammar anchors: these two forms are defined relative to an end of the
		// list, so clamping must never move them off it.
		if n, ok := turnwindow.ParsePositiveInt(trimPrefixOrEmpty(spec, "last:")); ok && n > 0 {
			if end != entryCount-1 {
				t.Fatalf("%q ended at %d, want the final entry %d", spec, end, entryCount-1)
			}
		}
		if n, ok := turnwindow.ParsePositiveInt(trimPrefixOrEmpty(spec, "start:")); ok && n > 0 {
			if start != 0 {
				t.Fatalf("%q started at %d, want the first entry 0", spec, start)
			}
		}
	})
}

// trimPrefixOrEmpty returns s without prefix, or "" when it does not carry it,
// so the caller's parse attempt fails rather than matching the wrong form.
func trimPrefixOrEmpty(s, prefix string) string {
	if len(s) <= len(prefix) || s[:len(prefix)] != prefix {
		return ""
	}
	return s[len(prefix):]
}
