package tool

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"
)

// dispatchKeyFor is the ledger key a dispatch of raw would compute, for tests
// that exercise the ledger without a Registry.
func dispatchKeyFor(name string, raw []byte, normalize func(map[string]any) (map[string]any, error)) dispatchKey {
	return newDispatchKey(name, raw, parseArguments(raw), normalize)
}

func TestFailureLedger_IdenticalFailureTwice_StreakTwo(t *testing.T) {
	l := newFailureLedger()
	if failStreak, _ := l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom"); failStreak != 1 {
		t.Fatalf("first failure: failStreak = %d, want 1", failStreak)
	}
	if failStreak, _ := l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom"); failStreak != 2 {
		t.Fatalf("second identical failure: failStreak = %d, want 2", failStreak)
	}
	failStreak, _, snippets := l.check(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil))
	if failStreak != 2 {
		t.Fatalf("check: failStreak = %d, want 2", failStreak)
	}
	if len(snippets) != 2 {
		t.Fatalf("check: snippets = %v, want 2 entries", snippets)
	}
}

func TestFailureLedger_SuccessInBetween_StreakResetsToOne(t *testing.T) {
	l := newFailureLedger()
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom")
	if failStreak, _ := l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), false, "ok"); failStreak != 0 {
		t.Fatalf("success: failStreak = %d, want 0", failStreak)
	}
	failStreak, _, snippets := l.check(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil))
	if failStreak != 0 {
		t.Fatalf("check after success: failStreak = %d, want 0", failStreak)
	}
	if len(snippets) != 0 {
		t.Fatalf("check after success: snippets = %v, want none", snippets)
	}
	if failStreak, _ := l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom"); failStreak != 1 {
		t.Fatalf("failure after success: failStreak = %d, want 1", failStreak)
	}
}

func TestFailureLedger_DifferentErrorClass_StreakResetsAndSnippetsReplaced(t *testing.T) {
	l := newFailureLedger()
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "permission denied")
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "permission denied")
	failStreak, _ := l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "file not found")
	if failStreak != 1 {
		t.Fatalf("new error class: failStreak = %d, want 1", failStreak)
	}
	_, _, snippets := l.check(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil))
	if len(snippets) != 1 || snippets[0] != "file not found" {
		t.Fatalf("snippets not replaced: %v", snippets)
	}
}

func TestFailureLedger_DifferentArgsHash_IndependentStreak(t *testing.T) {
	l := newFailureLedger()
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom")
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom")
	failStreak, _, _ := l.check(dispatchKeyFor("write_file", []byte(`{"path":"b"}`), nil))
	if failStreak != 0 {
		t.Fatalf("different args: failStreak = %d, want 0 (independent signature)", failStreak)
	}
	if failStreak, _ := l.record(dispatchKeyFor("write_file", []byte(`{"path":"b"}`), nil), true, "boom"); failStreak != 1 {
		t.Fatalf("different args first failure: failStreak = %d, want 1", failStreak)
	}
}

func TestFailureLedger_InterleavedOtherToolCalls_StreakPreserved(t *testing.T) {
	l := newFailureLedger()
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom")
	l.record(dispatchKeyFor("read_file", []byte(`{"path":"z"}`), nil), false, "ok")
	failStreak, _ := l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom")
	if failStreak != 2 {
		t.Fatalf("interleaved other-tool call reset the streak: failStreak = %d, want 2", failStreak)
	}
}

func TestErrorClass_EqualAcrossDigitVariation(t *testing.T) {
	a := errorClass("timed out after 12.4s")
	b := errorClass("timed out after 130.9s")
	if a != b {
		t.Fatalf("errorClass should ignore digit runs: %q != %q", a, b)
	}
}

func TestErrorClass_DifferentMessages_Inequal(t *testing.T) {
	a := errorClass("file not found")
	b := errorClass("permission denied")
	if a == b {
		t.Fatalf("errorClass conflated distinct messages: %q == %q", a, b)
	}
}

func TestFailureLedger_Eviction_KeepsNewest(t *testing.T) {
	l := newFailureLedger()
	for i := range 513 {
		args := fmt.Appendf(nil, `{"i":%d}`, i)
		l.record(dispatchKeyFor("write_file", args, nil), true, "boom")
	}
	if len(l.entries) != 512 {
		t.Fatalf("entries = %d, want 512 after eviction", len(l.entries))
	}
	// The oldest signature (i=0) must have been evicted.
	failStreak, _, _ := l.check(dispatchKeyFor("write_file", []byte(`{"i":0}`), nil))
	if failStreak != 0 {
		t.Fatalf("oldest signature should have been evicted, failStreak = %d", failStreak)
	}
	// The newest signature (i=512) must still be present.
	failStreak, _, _ = l.check(dispatchKeyFor("write_file", []byte(`{"i":512}`), nil))
	if failStreak != 1 {
		t.Fatalf("newest signature should survive eviction, failStreak = %d, want 1", failStreak)
	}
}

func TestFailureLedger_SuccessThenRefailUnderEvictionPressure_SurvivesEviction(t *testing.T) {
	l := newFailureLedger()
	argsA := []byte(`{"path":"a"}`)

	// A fails, then succeeds. Since success no longer deletes the entry, A's
	// slot in the insertion order must still be exactly one entry — a stale
	// duplicate slot would push the order slice past capacity and trigger a
	// bogus eviction that deletes a live entry via key collision.
	l.record(dispatchKeyFor("write_file", argsA, nil), true, "boom")
	l.record(dispatchKeyFor("write_file", argsA, nil), false, "ok")

	// Fill the ledger to capacity with 511 other distinct failing signatures.
	for i := range 511 {
		args := fmt.Appendf(nil, `{"i":%d}`, i)
		l.record(dispatchKeyFor("write_file", args, nil), true, "boom")
	}

	// A fails again: still the same entry (never deleted), so this must not
	// trigger any eviction of a live signature.
	failStreak, _ := l.record(dispatchKeyFor("write_file", argsA, nil), true, "boom")
	if failStreak != 1 {
		t.Fatalf("refail after success: record failStreak = %d, want 1", failStreak)
	}
	failStreak, _, _ = l.check(dispatchKeyFor("write_file", argsA, nil))
	if failStreak != 1 {
		t.Fatalf("refail after success: check failStreak = %d, want 1 (entry silently destroyed)", failStreak)
	}
	// None of the 511 fillers should have been evicted either — the ledger
	// holds exactly 512 live signatures (A plus 511 fillers), at capacity.
	if len(l.entries) != 512 {
		t.Fatalf("entries = %d, want 512 (no bogus eviction)", len(l.entries))
	}
}

func TestFailureLedger_SnippetTruncation_IsUTF8Safe(t *testing.T) {
	l := newFailureLedger()
	// 499 ASCII bytes followed by a 3-byte rune (€): a naive byte-index
	// truncation at 500 bytes splits the multi-byte rune and produces
	// invalid UTF-8.
	output := strings.Repeat("x", 499) + "€€€"
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, output)
	_, _, snippets := l.check(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil))
	if len(snippets) != 1 {
		t.Fatalf("snippets = %v, want 1 entry", snippets)
	}
	if !utf8.ValidString(snippets[0]) {
		t.Fatalf("snippet is not valid UTF-8: %q", snippets[0])
	}
}

func TestFailureLedger_ConcurrentRecord_ConsistentTotal(t *testing.T) {
	l := newFailureLedger()
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			args := fmt.Appendf(nil, `{"i":%d}`, i%5)
			l.record(dispatchKeyFor("write_file", args, nil), true, "boom")
		}(i)
	}
	wg.Wait()
	// 50 goroutines across 5 distinct signatures: total recorded entries must
	// be exactly 5, each with a streak between 1 and 50 (races would corrupt
	// counts or lose entries, not just get numbers wrong).
	//
	// This asserts against the semantic store because that is where the failure
	// streak lives; the exact-call entry keeps only byte-identical repetition
	// tracking and no longer carries a failure count.
	total := 0
	l.mu.Lock()
	for _, e := range l.semantic {
		total += e.count
	}
	numEntries := len(l.semantic)
	l.mu.Unlock()
	if numEntries != 5 {
		t.Fatalf("semantic entries = %d, want 5 distinct signatures", numEntries)
	}
	if total != 50 {
		t.Fatalf("summed semantic counts = %d, want 50", total)
	}
}

// --- Task 2: repetition trigger ---

func TestFailureLedger_IdenticalSuccessBodies_RepeatStreakAdvances_FailStreakZero(t *testing.T) {
	l := newFailureLedger()
	for i, want := range []int{1, 2, 3} {
		_, repeatStreak := l.record(dispatchKeyFor("read_file", []byte(`{"path":"a"}`), nil), false, "same body")
		if repeatStreak != want {
			t.Fatalf("call %d: repeatStreak = %d, want %d", i+1, repeatStreak, want)
		}
	}
	failStreak, repeatStreak, _ := l.check(dispatchKeyFor("read_file", []byte(`{"path":"a"}`), nil))
	if failStreak != 0 {
		t.Fatalf("failStreak = %d, want 0", failStreak)
	}
	if repeatStreak != 3 {
		t.Fatalf("repeatStreak = %d, want 3", repeatStreak)
	}
}

func TestFailureLedger_ChangedBody_RepeatStreakResetsToOne(t *testing.T) {
	l := newFailureLedger()
	l.record(dispatchKeyFor("read_file", []byte(`{"path":"a"}`), nil), false, "body one")
	l.record(dispatchKeyFor("read_file", []byte(`{"path":"a"}`), nil), false, "body one")
	_, repeatStreak := l.record(dispatchKeyFor("read_file", []byte(`{"path":"a"}`), nil), false, "body two")
	if repeatStreak != 1 {
		t.Fatalf("changed body: repeatStreak = %d, want 1", repeatStreak)
	}
}

func TestFailureLedger_IdenticalFailureBodies_BothCountersAdvanceTogether(t *testing.T) {
	l := newFailureLedger()
	for i, want := range []int{1, 2, 3} {
		failStreak, repeatStreak := l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom")
		if failStreak != want {
			t.Fatalf("call %d: failStreak = %d, want %d", i+1, failStreak, want)
		}
		if repeatStreak != want {
			t.Fatalf("call %d: repeatStreak = %d, want %d", i+1, repeatStreak, want)
		}
	}
}

func TestFailureLedger_SuccessAfterFailures_ZeroesFailStreak_KeepsEntryAndBodyCount(t *testing.T) {
	l := newFailureLedger()
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom")
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), true, "boom")
	failStreak, repeatStreak := l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), false, "done")
	if failStreak != 0 {
		t.Fatalf("success after failures: failStreak = %d, want 0", failStreak)
	}
	if repeatStreak != 1 {
		t.Fatalf("success after failures: repeatStreak = %d, want 1 (new body)", repeatStreak)
	}
	// The entry must still be live so the body hash persists across the next call.
	failStreak2, repeatStreak2 := l.record(dispatchKeyFor("write_file", []byte(`{"path":"a"}`), nil), false, "done")
	if failStreak2 != 0 {
		t.Fatalf("second success: failStreak = %d, want 0", failStreak2)
	}
	if repeatStreak2 != 2 {
		t.Fatalf("second success: repeatStreak = %d, want 2 (entry survived to track body)", repeatStreak2)
	}
}

func TestFailureLedger_DifferentArgsHash_IndependentRepeatCounters(t *testing.T) {
	l := newFailureLedger()
	l.record(dispatchKeyFor("read_file", []byte(`{"path":"a"}`), nil), false, "same body")
	l.record(dispatchKeyFor("read_file", []byte(`{"path":"a"}`), nil), false, "same body")
	_, repeatStreak := l.record(dispatchKeyFor("read_file", []byte(`{"path":"b"}`), nil), false, "same body")
	if repeatStreak != 1 {
		t.Fatalf("different args: repeatStreak = %d, want 1 (independent signature)", repeatStreak)
	}
}

func TestFailureLedger_InterleavedOtherToolCalls_RepeatStreakPreserved(t *testing.T) {
	l := newFailureLedger()
	l.record(dispatchKeyFor("read_file", []byte(`{"path":"a"}`), nil), false, "same body")
	l.record(dispatchKeyFor("write_file", []byte(`{"path":"z"}`), nil), false, "other body")
	_, repeatStreak := l.record(dispatchKeyFor("read_file", []byte(`{"path":"a"}`), nil), false, "same body")
	if repeatStreak != 2 {
		t.Fatalf("interleaved other-tool call reset repeatStreak: %d, want 2", repeatStreak)
	}
}

func TestFailureLedger_SurvivingSuccessEntries_DoNotCorruptEviction(t *testing.T) {
	l := newFailureLedger()
	// 513 distinct signatures, all successes. Since success no longer
	// deletes, every one of these creates a live entry.
	for i := range 513 {
		args := fmt.Appendf(nil, `{"i":%d}`, i)
		l.record(dispatchKeyFor("read_file", args, nil), false, "body")
	}
	if len(l.entries) != 512 {
		t.Fatalf("entries = %d, want 512 after eviction", len(l.entries))
	}
	if len(l.order) != 512 {
		t.Fatalf("order = %d, want 512 (no stale/duplicate keys)", len(l.order))
	}
	_, repeatStreak, _ := l.check(dispatchKeyFor("read_file", []byte(`{"i":0}`), nil))
	if repeatStreak != 0 {
		t.Fatalf("oldest signature should have been evicted, repeatStreak = %d", repeatStreak)
	}
	_, repeatStreak, _ = l.check(dispatchKeyFor("read_file", []byte(`{"i":512}`), nil))
	if repeatStreak != 1 {
		t.Fatalf("newest signature should survive eviction, repeatStreak = %d, want 1", repeatStreak)
	}
}

func TestFailureLedger_RecurringSignature_SurvivesUnrelatedChurn(t *testing.T) {
	l := newFailureLedger()
	churn := func(from, to int) {
		for i := from; i < to; i++ {
			l.record(dispatchKeyFor("read_file", fmt.Appendf(nil, `{"i":%d}`, i), nil), false, "body")
		}
	}
	failing := []byte(`{"path":"broken"}`)

	// A signature that keeps failing, interleaved with a flood of distinct
	// one-off calls. Eviction must be driven by how recently a signature was
	// used, not by how long ago it was first seen — otherwise the very calls
	// the breaker exists to catch are the ones it forgets.
	l.record(dispatchKeyFor("write_file", failing, nil), true, "boom")
	churn(0, 511)
	if streak, _ := l.record(dispatchKeyFor("write_file", failing, nil), true, "boom"); streak != 2 {
		t.Fatalf("second failure after churn: streak = %d, want 2", streak)
	}
	// One short of the cap: an LRU keeps the recently-touched signature, a
	// FIFO evicts it. Churning a full cap's worth of new signatures would
	// evict everything under either policy and prove nothing.
	churn(511, 1022)

	streak, _, _ := l.check(dispatchKeyFor("write_file", failing, nil))
	if streak != 2 {
		t.Fatalf("recurring signature evicted by unrelated churn: streak = %d, want 2", streak)
	}
}

func TestRepetitionNudgeText_StatesActualCount(t *testing.T) {
	cases := []struct {
		count int
		want  string
	}{
		{2, "2 times"},
		{3, "3 times"},
		{7, "7 times"},
		{1000, "1000 times"},
	}
	for _, c := range cases {
		got := repetitionNudgeText(c.count, "")
		if !strings.Contains(got, c.want) {
			t.Errorf("repetitionNudgeText(%d, \"\") = %q, want it to contain %q", c.count, got, c.want)
		}
		if !strings.Contains(got, "end your turn with communicate") || !strings.Contains(got, "log_quietly_and_end_turn") {
			t.Errorf("repetitionNudgeText(%d, \"\") = %q, want default tool communicate", c.count, got)
		}
	}
	custom := repetitionNudgeText(2, "report_done")
	if !strings.Contains(custom, "end your turn with report_done") || !strings.Contains(custom, "log_quietly_and_end_turn") {
		t.Errorf("repetitionNudgeText(2, \"report_done\") = %q, want custom tool name", custom)
	}
	// Two different counts must not produce the same text — otherwise a long
	// loop reads exactly like the second call did.
	two := repetitionNudgeText(2, DefaultResultToolName)
	seven := repetitionNudgeText(7, DefaultResultToolName)
	if two == seven {
		t.Errorf("repetitionNudgeText(2) and repetitionNudgeText(7) must differ, both = %q", two)
	}
}

func TestRepetitionNudgeText_NamesSupportedWake(t *testing.T) {
	got := repetitionNudgeText(2, "report_done")
	for _, token := range []string{"job_watch", "after_seconds", "output_match", "progress_interval_ms", "report_done", "log_quietly_and_end_turn", "send_and_end_turn"} {
		if !strings.Contains(got, token) {
			t.Fatalf("repetitionNudgeText(2, report_done) = %q, missing API token %q", got, token)
		}
	}
	for _, token := range []string{"content", "output"} {
		if !repetitionNudgeHasAPIToken(got, token) {
			t.Fatalf("repetitionNudgeText(2, report_done) = %q, missing standalone API token %q", got, token)
		}
	}
	quietStart := strings.Index(got, "log_quietly_and_end_turn")
	jobWatch := strings.Index(got, "job_watch")
	if quietStart < 0 || jobWatch <= quietStart {
		t.Fatalf("repetitionNudgeText(2, report_done) = %q, want quiet-yield call before job_watch guidance", got)
	}
	if quietCall := got[quietStart:jobWatch]; !repetitionNudgeHasAPIToken(quietCall, "content") {
		t.Fatalf("repetitionNudgeText(2, report_done) quiet-yield call = %q, missing standalone API token content", quietCall)
	}
}

func repetitionNudgeHasAPIToken(text, token string) bool {
	return slices.Contains(strings.FieldsFunc(text, func(r rune) bool {
		return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), token)
}

// IsBreakerNudge is what the compaction summarizer uses to tell the registry's
// intervention from a search result's own notes (#4223), so it must recognize
// both nudges at any count and reject the notes a search actually writes.
func TestIsBreakerNudge(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want bool
	}{
		{"the failure nudge", failureNudgeText, true},
		{"the repetition nudge", repetitionNudgeText(2, DefaultResultToolName), true},
		{"a repetition nudge at a large count", repetitionNudgeText(1000, "report_done"), true},
		{"a repetition nudge with surrounding whitespace", "  " + repetitionNudgeText(3, DefaultResultToolName) + "\n", true},
		{"a grep truncation note", "[results truncated at 1; narrow the path or glob_filter, or raise max_results]", false},
		{"a glob exclusion note", "0 matches; 3 dotfile/gitignored path(s) were excluded from the search", false},
		{"a registry head-count marker", "[200 total lines; showing first 200; 5 lines omitted]", false},
		{"an empty line", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsBreakerNudge(tc.text); got != tc.want {
				t.Errorf("IsBreakerNudge(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

func TestFailureLedger_ConcurrentRecord_BothCountersRaceClean(t *testing.T) {
	l := newFailureLedger()
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			args := fmt.Appendf(nil, `{"i":%d}`, i%5)
			l.record(dispatchKeyFor("read_file", args, nil), false, "same body")
		}(i)
	}
	wg.Wait()
	total := 0
	l.mu.Lock()
	for _, e := range l.entries {
		total += e.bodyCount
	}
	numEntries := len(l.entries)
	l.mu.Unlock()
	if numEntries != 5 {
		t.Fatalf("entries = %d, want 5 distinct signatures", numEntries)
	}
	if total != 50 {
		t.Fatalf("summed bodyCounts = %d, want 50", total)
	}
}
