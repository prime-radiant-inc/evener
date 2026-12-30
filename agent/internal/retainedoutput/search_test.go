package retainedoutput

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestSearchRetainedContextLinesZeroOneAndTen(t *testing.T) {
	t.Parallel()
	var lines []string
	for i := range 25 {
		line := fmt.Sprintf("line-%02d", i)
		if i == 12 {
			line += " HIT"
		}
		lines = append(lines, line)
	}
	data := []byte(strings.Join(lines, "\n") + "\n")
	wantBefore := func(n int) []string { return append([]string(nil), lines[12-n:12]...) }
	wantAfter := func(n int) []string { return append([]string(nil), lines[13:13+n]...) }

	for _, contextLines := range []int{0, 1, 10} {
		t.Run(fmt.Sprintf("context_%d", contextLines), func(t *testing.T) {
			envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{
				Regexp:       regexp.MustCompile(`HIT`),
				ContextLines: contextLines,
			})
			if err != nil {
				t.Fatalf("Search: %v", err)
			}
			if len(envelope.Matches) != 1 {
				t.Fatalf("matches = %+v", envelope.Matches)
			}
			match := envelope.Matches[0]
			if match.LineStartByte != lineStartOffset(lines, 12) || match.Line != lines[12] {
				t.Fatalf("match = %+v", match)
			}
			if fmt.Sprint(match.Before) != fmt.Sprint(wantBefore(contextLines)) || fmt.Sprint(match.After) != fmt.Sprint(wantAfter(contextLines)) {
				t.Fatalf("context = before %v after %v, want %v / %v", match.Before, match.After, wantBefore(contextLines), wantAfter(contextLines))
			}
			if !envelope.SearchComplete || envelope.Continuation != nil {
				t.Fatalf("completion = %v continuation=%+v", envelope.SearchComplete, envelope.Continuation)
			}
		})
	}
}

func TestSearchRetainedStopsBeforeThe101stMatch(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := range 101 {
		fmt.Fprintf(&b, "hit-%03d\n", i)
	}
	data := []byte(b.String())
	source := newMemorySearchSource(data, 0)
	envelope, err := Search(source, SearchOptions{Regexp: regexp.MustCompile(`^hit-`)})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(envelope.Matches) != 100 {
		t.Fatalf("matches = %d, want 100", len(envelope.Matches))
	}
	wantContinuation := int64(100 * len("hit-000\n"))
	if envelope.SearchComplete || envelope.Continuation == nil || envelope.Continuation.OffsetBytes != wantContinuation {
		t.Fatalf("completion=%v continuation=%+v, want %d", envelope.SearchComplete, envelope.Continuation, wantContinuation)
	}

	last, err := Search(source, SearchOptions{
		Regexp:      regexp.MustCompile(`^hit-`),
		StartOffset: envelope.Continuation.OffsetBytes,
	})
	if err != nil {
		t.Fatalf("continued search: %v", err)
	}
	if len(last.Matches) != 1 || last.Matches[0].Line != "hit-100" || !last.SearchComplete {
		t.Fatalf("continued envelope = %+v", last)
	}
}

func TestSearchRetainedHonorsSmallerSuppliedMatchCap(t *testing.T) {
	t.Parallel()
	data := []byte("hit-0\nignore\nhit-1\nignore\nhit-2\n")
	envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{
		Regexp:     regexp.MustCompile(`^hit-`),
		MaxMatches: 2,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	want := int64(len("hit-0\nignore\nhit-1\nignore\n"))
	if len(envelope.Matches) != 2 || envelope.Continuation == nil || envelope.Continuation.OffsetBytes != want {
		t.Fatalf("envelope = %+v, want two matches and continuation %d", envelope, want)
	}
}

func TestSearchRetainedContinuationIsFirstLineNotEvaluatedAsMatch(t *testing.T) {
	t.Parallel()
	data := []byte("hit-one\nboring-a\nboring-b\nhit-two\n")
	envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{
		Regexp:     regexp.MustCompile(`^hit-`),
		MaxMatches: 1,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	want := int64(len("hit-one\nboring-a\nboring-b\n"))
	if len(envelope.Matches) != 1 || envelope.Continuation == nil || envelope.Continuation.OffsetBytes != want {
		t.Fatalf("envelope = %+v, want continuation at second match %d", envelope, want)
	}
}

func TestSearchRetainedLookaheadContextDoesNotSkipLaterMatches(t *testing.T) {
	t.Parallel()
	data := []byte("hit-one\nhit-two\nhit-three\n")
	source := newMemorySearchSource(data, 0)
	var got []string
	var offset int64
	for i := range 3 {
		envelope, err := Search(source, SearchOptions{
			Regexp:      regexp.MustCompile(`^hit-`),
			StartOffset: offset, MaxMatches: 1, ContextLines: 1,
		})
		if err != nil {
			t.Fatalf("search %d: %v", i, err)
		}
		if len(envelope.Matches) != 1 {
			t.Fatalf("search %d matches = %+v", i, envelope.Matches)
		}
		got = append(got, envelope.Matches[0].Line)
		if i < 2 {
			if envelope.Continuation == nil || envelope.Continuation.OffsetBytes <= offset {
				t.Fatalf("search %d made no continuation progress: %+v", i, envelope.Continuation)
			}
			offset = envelope.Continuation.OffsetBytes
		} else if envelope.Continuation != nil || !envelope.SearchComplete {
			t.Fatalf("final envelope = %+v", envelope)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint([]string{"hit-one", "hit-two", "hit-three"}) {
		t.Fatalf("matches = %v", got)
	}
}

func TestSearchRetainedReportsOversizedLineIntervalAndContinues(t *testing.T) {
	t.Parallel()
	overlong := strings.Repeat("x", retainedSearchMaxLineBytes+1) + "\n"
	data := []byte(overlong + "HIT\n")
	envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{Regexp: regexp.MustCompile(`HIT`)})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(envelope.SkippedOversized) != 1 {
		t.Fatalf("skipped oversized = %+v", envelope.SkippedOversized)
	}
	skipped := envelope.SkippedOversized[0]
	if skipped.StartByte != 0 || skipped.EndByte != int64(len(overlong)) {
		t.Fatalf("skipped interval = %+v, want [0,%d)", skipped, len(overlong))
	}
	if len(envelope.Matches) != 1 || envelope.Matches[0].LineStartByte != int64(len(overlong)) || envelope.Matches[0].Line != "HIT" {
		t.Fatalf("matches = %+v", envelope.Matches)
	}
}

func TestSearchRetainedSkipsPrunedInitialPartialFragment(t *testing.T) {
	t.Parallel()
	const retainedStart = int64(100)
	data := []byte("fragment\nHIT\n")
	envelope, err := Search(newMemorySearchSource(data, retainedStart), SearchOptions{
		Regexp:      regexp.MustCompile(`fragment|HIT`),
		StartOffset: retainedStart, SkipPartialPrefix: true,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if !envelope.SkippedPartialPrefix || len(envelope.Matches) != 1 || envelope.Matches[0].Line != "HIT" || envelope.Matches[0].LineStartByte != retainedStart+int64(len("fragment\n")) {
		t.Fatalf("envelope = %+v", envelope)
	}
}

func TestSearchRetainedRunningDefersEOFFragment(t *testing.T) {
	t.Parallel()
	data := []byte("HIT-complete\nHIT-growing")
	fragmentAt := int64(len("HIT-complete\n"))
	envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{
		Regexp:           regexp.MustCompile(`HIT`),
		DeferEOFFragment: true,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(envelope.Matches) != 1 || envelope.Matches[0].Line != "HIT-complete" || !envelope.SearchComplete || envelope.Continuation == nil || envelope.Continuation.OffsetBytes != fragmentAt {
		t.Fatalf("running envelope = %+v", envelope)
	}
}

func TestSearchRetainedRunningPrunedUnterminatedPrefixDefersUntilNewline(t *testing.T) {
	t.Parallel()
	const retainedStart = int64(100)
	source := newMemorySearchSource([]byte("HIT-growing"), retainedStart)
	opts := SearchOptions{
		Regexp:            regexp.MustCompile(`HIT`),
		StartOffset:       retainedStart,
		SkipPartialPrefix: true,
		DeferEOFFragment:  true,
	}

	deferred, err := Search(source, opts)
	if err != nil {
		t.Fatalf("deferred search: %v", err)
	}
	if deferred.SkippedPartialPrefix || len(deferred.Matches) != 0 || !deferred.SearchComplete || deferred.Continuation == nil || deferred.Continuation.OffsetBytes != retainedStart {
		t.Fatalf("deferred envelope = %+v, want unconsumed continuation at %d", deferred, retainedStart)
	}

	source.data = append(source.data, []byte("\nHIT-next\n")...)
	completed, err := Search(source, opts)
	if err != nil {
		t.Fatalf("completed search: %v", err)
	}
	wantNextAt := retainedStart + int64(len("HIT-growing\n"))
	if !completed.SkippedPartialPrefix || len(completed.Matches) != 1 || completed.Matches[0].Line != "HIT-next" || completed.Matches[0].LineStartByte != wantNextAt || !completed.SearchComplete || completed.Continuation != nil {
		t.Fatalf("completed envelope = %+v, want skipped completed prefix then HIT-next at %d", completed, wantNextAt)
	}
}

func TestSearchRetainedTerminalEvaluatesUnterminatedEOF(t *testing.T) {
	t.Parallel()
	data := []byte("ignore\nHIT-terminal")
	envelope, err := Search(newMemorySearchSource(data, 0), SearchOptions{
		Regexp: regexp.MustCompile(`HIT`),
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(envelope.Matches) != 1 || envelope.Matches[0].Line != "HIT-terminal" || envelope.Matches[0].LineStartByte != int64(len("ignore\n")) || !envelope.SearchComplete || envelope.Continuation != nil {
		t.Fatalf("terminal envelope = %+v", envelope)
	}
}

func TestSearchRetainedValidatesOptionsAndBoundsWindowReads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts jobstore.SearchOptions
	}{
		{name: "negative start", opts: jobstore.SearchOptions{StartOffset: -1}},
		{name: "negative matches", opts: jobstore.SearchOptions{MaxMatches: -1}},
		{name: "negative bytes", opts: jobstore.SearchOptions{MaxSerializedBytes: -1}},
		{name: "negative context", opts: jobstore.SearchOptions{ContextLines: -1}},
		{name: "too much context", opts: jobstore.SearchOptions{ContextLines: 11}},
		{name: "offset beyond EOF", opts: jobstore.SearchOptions{StartOffset: 99}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Search(newMemorySearchSource([]byte("line\n"), 0), SearchOptions{Regexp: regexp.MustCompile(`line`), SearchOptions: tc.opts})
			if err == nil {
				t.Fatal("search succeeded, want validation error")
			}
		})
	}
	_, err := Search(newMemorySearchSource([]byte("line\n"), 0), SearchOptions{})
	if err == nil {
		t.Fatal("nil regexp succeeded")
	}

	data := []byte(strings.Repeat("ordinary line\n", 5000))
	source := newMemorySearchSource(data, 0)
	_, err = Search(source, SearchOptions{Regexp: regexp.MustCompile(`never`)})
	if err != nil {
		t.Fatalf("bounded search: %v", err)
	}
	if source.largestWindow > PageBytes {
		t.Fatalf("largest source window = %d, want <= %d", source.largestWindow, PageBytes)
	}
}

func TestRetainedSearchOptions(t *testing.T) {
	t.Parallel()
	src := newMemorySearchSource([]byte("a\nb\nc\nmatch\nd\ne\nf\n"), 0)
	env, err := Search(src, SearchOptions{
		Regexp:       regexp.MustCompile(`match`),
		ContextLines: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(env.Matches) != 1 || len(env.Matches[0].Before) != 2 || len(env.Matches[0].After) != 2 {
		t.Fatalf("matches = %+v, want two context lines on each side", env.Matches)
	}
}

func TestRetainedSearchEnvelope(t *testing.T) {
	t.Parallel()
	data := []byte("fragment\n" + strings.Repeat("x", retainedSearchMaxLineBytes+1) + "\nbefore\nmatch\nafter\n")
	env, err := Search(newMemorySearchSource(data, 10), SearchOptions{
		Regexp:            regexp.MustCompile(`match`),
		StartOffset:       10,
		SkipPartialPrefix: true,
		ContextLines:      1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !env.SkippedPartialPrefix || !env.SearchComplete || env.OffsetBytes != 10 || env.RetainedStartBytes != 10 || env.TotalBytes != 10+int64(len(data)) {
		t.Fatalf("envelope = %+v", env)
	}
	if len(env.Matches) != 1 {
		t.Fatalf("expected 1 match")
	}
	if env.Matches[0].Line != "match" {
		t.Fatalf("line = %q", env.Matches[0].Line)
	}
	if len(env.SkippedOversized) != 1 {
		t.Fatalf("expected 1 skipped line")
	}
}

func TestSearchRetainedOutput_NilSource(t *testing.T) {
	t.Parallel()
	_, err := Search(nil, SearchOptions{Regexp: regexp.MustCompile("x")})
	if err == nil {
		t.Fatal("expected error for nil source")
	}
}

func TestSearchRetainedOutput_NilRegexp(t *testing.T) {
	t.Parallel()
	src := newMemorySearchSource([]byte("x\n"), 0)
	_, err := Search(src, SearchOptions{})
	if err == nil {
		t.Fatal("expected error for nil regexp")
	}
}

func TestSearchRetainedOutput_NegativeStartOffset(t *testing.T) {
	t.Parallel()
	src := newMemorySearchSource([]byte("x\n"), 0)
	opts := SearchOptions{Regexp: regexp.MustCompile("x"), StartOffset: -1}
	_, err := Search(src, opts)
	if !errors.Is(err, jobstore.ErrInvalidOffset) {
		t.Fatalf("expected ErrInvalidOffset, got %v", err)
	}
}

func TestSearchRetainedOutput_NegativeMaxMatches(t *testing.T) {
	t.Parallel()
	src := newMemorySearchSource([]byte("x\n"), 0)
	opts := SearchOptions{Regexp: regexp.MustCompile("x"), MaxMatches: -1}
	_, err := Search(src, opts)
	if !errors.Is(err, jobstore.ErrInvalidLimit) {
		t.Fatalf("expected ErrInvalidLimit, got %v", err)
	}
}

func TestSearchRetainedOutput_NegativeMaxSerializedBytes(t *testing.T) {
	t.Parallel()
	src := newMemorySearchSource([]byte("x\n"), 0)
	opts := SearchOptions{Regexp: regexp.MustCompile("x"), MaxSerializedBytes: -1}
	_, err := Search(src, opts)
	if !errors.Is(err, jobstore.ErrInvalidLimit) {
		t.Fatalf("expected ErrInvalidLimit, got %v", err)
	}
}

func TestSearchRetainedOutput_InvalidContextLines(t *testing.T) {
	t.Parallel()
	src := newMemorySearchSource([]byte("x\n"), 0)
	opts := SearchOptions{Regexp: regexp.MustCompile("x"), ContextLines: -1}
	if _, err := Search(src, opts); err == nil {
		t.Fatal("expected error for negative context lines")
	}
	opts.ContextLines = 11
	if _, err := Search(src, opts); err == nil {
		t.Fatal("expected error for context lines > 10")
	}
}
