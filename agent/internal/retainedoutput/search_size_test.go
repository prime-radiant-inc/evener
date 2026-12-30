package retainedoutput

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

func TestSearchRetainedHonorsSmallerSuppliedSerializedCap(t *testing.T) {
	t.Parallel()
	line := "HIT-" + strings.Repeat("x", 220)
	data := []byte(line + "\n" + line + "\n")
	envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{
		Regexp:             regexp.MustCompile(`^HIT-`),
		MaxSerializedBytes: 400,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(envelope.Matches) != 1 || envelope.Continuation == nil || envelope.Continuation.OffsetBytes != int64(len(line)+1) {
		t.Fatalf("envelope = %+v, want one match under supplied serialized cap", envelope)
	}
	serialized, err := json.Marshal(envelope.Matches)
	if err != nil {
		t.Fatalf("marshal matches: %v", err)
	}
	if len(serialized) > 400 {
		t.Fatalf("serialized matches = %d bytes, want <= 400", len(serialized))
	}
}

func TestSearchRetainedSerializedCapBelowFirstRecordSkipsAndProgresses(t *testing.T) {
	t.Parallel()
	data := []byte("HIT-first-record\nHIT-second-record\n")
	const capBytes = 8
	envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{
		Regexp:             regexp.MustCompile(`^HIT-`),
		MaxSerializedBytes: capBytes,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(envelope.Matches) != 0 || len(envelope.SkippedOversized) != 2 || !envelope.SearchComplete || envelope.Continuation != nil {
		t.Fatalf("envelope = %+v, want both individually unrepresentable matches skipped with complete progress", envelope)
	}
	if envelope.SkippedOversized[0].StartByte != 0 || envelope.SkippedOversized[0].EndByte != int64(len("HIT-first-record\n")) {
		t.Fatalf("first skipped interval = %+v", envelope.SkippedOversized[0])
	}
}

func TestSearchRetainedSerializedCapCountsJSONEscapingForProgress(t *testing.T) {
	t.Parallel()
	line := "HIT-" + strings.Repeat("\"\\\t", 80)
	expected := Match{LineStartByte: 0, Line: line}
	serialized := mustMarshalRetainedMatches(t, []Match{expected})
	capBytes := len(line) + 32
	if capBytes >= len(serialized) {
		t.Fatalf("fixture does not require JSON escaping: raw=%d cap=%d serialized=%d", len(line), capBytes, len(serialized))
	}

	envelope, err := Search(newMemorySearchSource([]byte(line+"\n"), 0), SearchOptions{
		Regexp:             regexp.MustCompile(`^HIT-`),
		MaxSerializedBytes: capBytes,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(envelope.Matches) != 0 || len(envelope.SkippedOversized) != 1 || !envelope.SearchComplete || envelope.Continuation != nil {
		t.Fatalf("escaped envelope = %+v, want one skipped match and forward completion", envelope)
	}
}

func TestSearchRetainedSerializedCapRepeatedContinuationCannotLoop(t *testing.T) {
	t.Parallel()
	firstLine := "HIT-first"
	oversizedLine := "HIT-" + strings.Repeat("\"\\\t", 80)
	lastLine := "HIT-last"
	data := []byte(firstLine + "\n" + oversizedLine + "\n" + lastLine + "\n")
	lastAt := int64(len(firstLine) + 1 + len(oversizedLine) + 1)
	firstBytes := len(mustMarshalRetainedMatches(t, []Match{{LineStartByte: 0, Line: firstLine}}))
	lastBytes := len(mustMarshalRetainedMatches(t, []Match{{LineStartByte: lastAt, Line: lastLine}}))
	capBytes := max(firstBytes, lastBytes)
	source := newMemorySearchSource(data, 0)

	var (
		offset  int64
		got     []string
		skipped int
	)
	seenOffsets := map[int64]bool{}
	for call := range 5 {
		if seenOffsets[offset] {
			t.Fatalf("continuation looped at offset %d", offset)
		}
		seenOffsets[offset] = true
		envelope, err := Search(source, SearchOptions{
			Regexp:             regexp.MustCompile(`^HIT-`),
			StartOffset:        offset,
			MaxSerializedBytes: capBytes,
		})
		if err != nil {
			t.Fatalf("search call %d: %v", call, err)
		}
		if serialized := len(mustMarshalRetainedMatches(t, envelope.Matches)); serialized > capBytes {
			t.Fatalf("search call %d serialized %d bytes over cap %d", call, serialized, capBytes)
		}
		for _, match := range envelope.Matches {
			got = append(got, match.Line)
		}
		skipped += len(envelope.SkippedOversized)
		if envelope.Continuation == nil {
			if !envelope.SearchComplete {
				t.Fatalf("search call %d ended without completion or continuation", call)
			}
			break
		}
		if envelope.Continuation.OffsetBytes <= offset {
			t.Fatalf("search call %d continuation=%d did not advance past %d", call, envelope.Continuation.OffsetBytes, offset)
		}
		offset = envelope.Continuation.OffsetBytes
	}
	if fmt.Sprint(got) != fmt.Sprint([]string{firstLine, lastLine}) || skipped != 1 {
		t.Fatalf("matches=%v skipped=%d, want [%s %s] and one skipped record", got, skipped, firstLine, lastLine)
	}
}

func TestSearchRetainedSerializedCapExactJSONBoundaries(t *testing.T) {
	t.Parallel()
	firstLine := "HIT-quote=\" slash=\\ tab=\t"
	secondLine := "HIT-\b\f\rx"
	first := Match{LineStartByte: 0, Line: firstLine}
	secondAt := int64(len(firstLine) + 1)
	second := Match{LineStartByte: secondAt, Line: secondLine}
	oneBytes := len(mustMarshalRetainedMatches(t, []Match{first}))
	bothBytes := len(mustMarshalRetainedMatches(t, []Match{first, second}))
	data := []byte(firstLine + "\n" + secondLine + "\n")

	for _, tc := range []struct {
		name             string
		capBytes         int
		wantMatches      int
		wantContinuation *int64
	}{
		{name: "exact first record", capBytes: oneBytes, wantMatches: 1, wantContinuation: &secondAt},
		{name: "one byte below two records", capBytes: bothBytes - 1, wantMatches: 1, wantContinuation: &secondAt},
		{name: "exact two records", capBytes: bothBytes, wantMatches: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{
				Regexp:             regexp.MustCompile(`^HIT-`),
				MaxSerializedBytes: tc.capBytes,
			})
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if len(envelope.Matches) != tc.wantMatches {
				t.Fatalf("matches = %+v, want %d", envelope.Matches, tc.wantMatches)
			}
			gotBytes := len(mustMarshalRetainedMatches(t, envelope.Matches))
			if gotBytes > tc.capBytes {
				t.Fatalf("serialized matches = %d, cap = %d", gotBytes, tc.capBytes)
			}
			if tc.wantContinuation == nil {
				if envelope.Continuation != nil || !envelope.SearchComplete {
					t.Fatalf("completion=%v continuation=%+v", envelope.SearchComplete, envelope.Continuation)
				}
			} else if envelope.Continuation == nil || envelope.Continuation.OffsetBytes != *tc.wantContinuation || envelope.Continuation.OffsetBytes <= envelope.OffsetBytes {
				t.Fatalf("continuation=%+v, want strict progress to %d", envelope.Continuation, *tc.wantContinuation)
			}
		})
	}
}

func TestSearchRetainedContextRecordOver64KiBSkipsAndProgresses(t *testing.T) {
	t.Parallel()
	contextLine := strings.Repeat("\"\\", 4000)
	context := make([]string, 10)
	for i := range context {
		context[i] = fmt.Sprintf("context-%02d-%s", i, contextLine)
	}
	expected := Match{LineStartByte: 0, Line: "HIT", After: context}
	serialized := mustMarshalRetainedMatches(t, []Match{expected})
	if len(serialized) <= retainedSearchMaxSerializedBytes {
		t.Fatalf("fixture serialized size = %d, want > %d", len(serialized), retainedSearchMaxSerializedBytes)
	}
	data := []byte("HIT\n" + strings.Join(context, "\n") + "\n")

	envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{
		Regexp:       regexp.MustCompile(`^HIT$`),
		ContextLines: 10,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(envelope.Matches) != 0 || len(envelope.SkippedOversized) != 1 || envelope.SkippedOversized[0].StartByte != 0 || envelope.SkippedOversized[0].EndByte != int64(len("HIT\n")) || !envelope.SearchComplete || envelope.Continuation != nil {
		t.Fatalf("context envelope = %+v, want oversized match record skipped with complete progress", envelope)
	}
}

func TestSearchRetainedStopsBefore64KiBOfSerializedMatchContext(t *testing.T) {
	t.Parallel()
	contextLine := strings.Repeat("x", 1800)
	var lines []string
	for i := range 10 {
		lines = append(lines, fmt.Sprintf("before-%02d-%s", i, contextLine))
	}
	lines = append(lines, "HIT-one")
	for i := range 10 {
		lines = append(lines, fmt.Sprintf("middle-%02d-%s", i, contextLine))
	}
	secondIndex := len(lines)
	lines = append(lines, "HIT-two")
	for i := range 10 {
		lines = append(lines, fmt.Sprintf("after-%02d-%s", i, contextLine))
	}
	data := []byte(strings.Join(lines, "\n") + "\n")
	source := newMemorySearchSource(data, 0)
	envelope, err := Search(source, SearchOptions{
		Regexp:       regexp.MustCompile(`^HIT-`),
		ContextLines: 10,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	serialized, err := json.Marshal(envelope.Matches)
	if err != nil {
		t.Fatalf("marshal matches: %v", err)
	}
	wantContinuation := lineStartOffset(lines, secondIndex)
	if len(envelope.Matches) != 1 || len(serialized) > 64<<10 || envelope.Continuation == nil || envelope.Continuation.OffsetBytes != wantContinuation {
		t.Fatalf("matches=%d bytes=%d continuation=%+v, want one <=64KiB and continuation %d", len(envelope.Matches), len(serialized), envelope.Continuation, wantContinuation)
	}

	next, err := Search(source, SearchOptions{
		Regexp:      regexp.MustCompile(`^HIT-`),
		StartOffset: wantContinuation, ContextLines: 10,
	})
	if err != nil {
		t.Fatalf("continued search: %v", err)
	}
	if len(next.Matches) != 1 || next.Matches[0].Line != "HIT-two" {
		t.Fatalf("continued matches = %+v", next.Matches)
	}
}

func TestRetainedMatchesSerializedSize(t *testing.T) {
	t.Parallel()
	// Empty matches with a candidate byte count.
	size := retainedMatchesSerializedSize(nil, 100)
	if size <= 0 {
		t.Fatalf("size = %d, want > 0", size)
	}

	// With existing matches.
	matches := []Match{
		{LineStartByte: 0, Line: "hello"},
	}
	size = retainedMatchesSerializedSize(matches, 50)
	if size <= 0 {
		t.Fatalf("size = %d, want > 0", size)
	}
}

// TestRetainedMatchesAccumulatorParity proves the O(1) running-accumulator
// size accounting used by Search is IDENTICAL to
// retainedMatchesSerializedSize (and to the actual wire bytes) at every step.
func TestRetainedMatchesAccumulatorParity(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(1))
	fragments := []string{
		"plain line",
		`quote " and backslash \ mix`,
		"unicode é☃ tail",
		"control\x01\x02 chars",
		"trailing space ",
		"",
		strings.Repeat("x", 300),
	}
	var matches []Match
	acc := 0 // running Σ(len(encoded_i)+1) over matches
	rnd := func() string {
		s := fragments[rng.Intn(len(fragments))]
		if rng.Intn(2) == 0 {
			s += fmt.Sprintf(" #%d", rng.Intn(100000))
		}
		return s
	}
	for k := range 150 {
		m := Match{
			LineStartByte: int64(k * 37),
			Before:        []string{rnd(), rnd()},
			Line:          rnd(),
			After:         []string{rnd()},
		}
		cand, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal candidate %d: %v", k, err)
		}
		// Wire truth: marshal the full slice with the candidate appended.
		wire, err := json.Marshal(append(append([]Match(nil), matches...), m))
		if err != nil {
			t.Fatalf("marshal wire %d: %v", k, err)
		}
		if got := retainedMatchesSerializedSize(nil, len(cand)); got != 2+len(cand) {
			t.Fatalf("step %d: nil-size = %d, want %d", k, got, 2+len(cand))
		}
		if got := retainedMatchesSerializedSize(matches, len(cand)); got != len(wire) {
			t.Fatalf("step %d: function = %d, wire = %d", k, got, len(wire))
		}
		if got := 2 + len(cand) + acc; got != retainedMatchesSerializedSize(matches, len(cand)) {
			t.Fatalf("step %d: accumulator = %d, function = %d", k, got, retainedMatchesSerializedSize(matches, len(cand)))
		}
		matches = append(matches, m)
		acc += len(cand) + 1
	}
}

func BenchmarkSearchRetainedOutputManyMatches(b *testing.B) {
	var sb strings.Builder
	for i := range 120 {
		fmt.Fprintf(&sb, "match line %04d with some padding text to resemble log output\n", i)
	}
	data := []byte(sb.String())
	opts := SearchOptions{
		Regexp:             regexp.MustCompile(`match line`),
		MaxMatches:         100,
		MaxSerializedBytes: 1 << 20,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		env, err := Search(newMemorySearchSource(data, 0), opts)
		if err != nil {
			b.Fatal(err)
		}
		if len(env.Matches) != 100 {
			b.Fatalf("matches = %d, want 100", len(env.Matches))
		}
	}
}

func mustMarshalRetainedMatches(t *testing.T, matches []Match) []byte {
	t.Helper()
	encoded, err := json.Marshal(matches)
	if err != nil {
		t.Fatalf("marshal retained matches: %v", err)
	}
	return encoded
}

// retainedMatchesSerializedSize is the O(matches) reference for the size of
// matches plus one candidate encoded as a JSON array. Search
// uses a running accumulator instead; TestRetainedMatchesAccumulatorParity
// asserts they agree at every step.
func retainedMatchesSerializedSize(matches []Match, candidateBytes int) int {
	size := 2 + candidateBytes // surrounding JSON array brackets
	for i := range matches {
		encoded, err := json.Marshal(matches[i])
		if err != nil {
			// The values contain only strings and integers, so this is unreachable.
			return retainedSearchMaxSerializedBytes + 1
		}
		size += len(encoded) + 1 // comma before each existing/candidate neighbor
	}
	return size
}
