package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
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
		if !strings.Contains(got, DefaultResultToolName) {
			t.Errorf("repetitionNudgeText(%d, \"\") = %q, want default tool communicate", c.count, got)
		}
	}
	custom := repetitionNudgeText(2, "report_done")
	if !strings.Contains(custom, "report_done") || strings.Contains(custom, DefaultResultToolName) {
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

func TestFailureLedgerNilGuards(t *testing.T) {
	var l *failureLedger

	failStreak, repeatStreak, snippets := l.check(dispatchKeyFor("tool", []byte("{}"), nil))
	if failStreak != 0 || repeatStreak != 0 || snippets != nil {
		t.Errorf("nil check = (%d, %d, %v), want (0, 0, nil)", failStreak, repeatStreak, snippets)
	}
	failStreak, repeatStreak = l.record(dispatchKeyFor("tool", []byte("{}"), nil), true, "error")
	if failStreak != 0 || repeatStreak != 0 {
		t.Errorf("nil record = (%d, %d), want (0, 0)", failStreak, repeatStreak)
	}
	l.clearFailures(dispatchKeyFor("tool", []byte("{}"), nil))
}

func TestFirstNonBlankLineAllBlank(t *testing.T) {
	if got := firstNonBlankLine("\n  \n\t\n"); got != "" {
		t.Errorf("firstNonBlankLine(all blank) = %q, want empty", got)
	}
}

func TestErrorClassBlankOutput(t *testing.T) {
	if got := errorClass("\n\n  \n"); got == "" {
		t.Error("errorClass(blank) returned empty, want a hash")
	}
}

// The decided intervention texts, repeated verbatim here so a reworded
// constant in the implementation fails the test rather than silently
// changing what the model reads.
const wantFailureNudge = "You just ran the same tool twice with the same arguments and got the same failure. Consider an alternate approach"

// repetitionNudgeMarker is present in the repetition nudge at any count, for
// tests that only need to assert the nudge is absent.
const repetitionNudgeMarker = "and received the identical result"

func wantFailurePark(toolName string) string {
	return "evener did not execute this call: " + toolName + " with equivalent arguments has now failed 3 times with the same error; it will not be executed again until you change the arguments or the approach."
}

// breakerFake is a registered tool whose executor is supplied by the test and
// which counts how many times it actually ran, so a parked dispatch is proven
// by the counter standing still rather than by inspecting the ledger.
type breakerFake struct {
	calls int
	fn    func(calls int) (any, error)
}

func registerBreakerFake(t *testing.T, r *Registry, name string, fn func(calls int) (any, error)) *breakerFake {
	t.Helper()
	return registerBreakerFakeTool(t, r, name, false, fn)
}

// registerReadOnlyBreakerFake is registerBreakerFake for a tool registered as
// ReadOnly, the class of call whose repeat must re-check mutable external
// state instead of being parked on a stale failure (#4330).
func registerReadOnlyBreakerFake(t *testing.T, r *Registry, name string, fn func(calls int) (any, error)) *breakerFake {
	t.Helper()
	return registerBreakerFakeTool(t, r, name, true, fn)
}

func registerBreakerFakeTool(t *testing.T, r *Registry, name string, readOnly bool, fn func(calls int) (any, error)) *breakerFake {
	t.Helper()
	fake := &breakerFake{fn: fn}
	err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        name,
			Description: "breaker test fake",
			Parameters:  map[string]any{"type": "object"},
		},
		ReadOnly: readOnly,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			fake.calls++
			return fake.fn(fake.calls)
		},
	})
	if err != nil {
		t.Fatalf("Register(%s): %v", name, err)
	}
	return fake
}

func breakerCall(id, name, args string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: name, Arguments: json.RawMessage(args)}
}

func breakerEnv(t *testing.T) execenv.ExecutionEnvironment {
	t.Helper()
	return execenv.NewLocalExecutionEnvironment(t.TempDir())
}

func TestBreakerDispatch_IdenticalFailureNudgesThenParks(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "flaky", func(int) (any, error) {
		return nil, errors.New("boom: connection refused")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "flaky", `{"target":"a"}`)

	first := r.ExecuteCall(ctx, env, call)
	if !first.IsError {
		t.Fatalf("first call should be an error result: %#v", first)
	}
	if strings.Contains(first.Output, wantFailureNudge) {
		t.Errorf("first call must not be nudged: %q", first.Output)
	}

	second := r.ExecuteCall(ctx, env, call)
	if !strings.HasSuffix(second.Output, wantFailureNudge) {
		t.Errorf("second call output must end with the failure nudge, got %q", second.Output)
	}
	if !strings.HasSuffix(second.FullOutput, wantFailureNudge) {
		t.Errorf("second call FullOutput must end with the failure nudge, got %q", second.FullOutput)
	}
	if fake.calls != 2 {
		t.Fatalf("executor invocations after two calls = %d, want 2", fake.calls)
	}

	third := r.ExecuteCall(ctx, env, call)
	if fake.calls != 2 {
		t.Errorf("third call executed the tool: invocations = %d, want 2", fake.calls)
	}
	if !third.IsError {
		t.Errorf("parked result must be an error result: %#v", third)
	}
	if third.PrevalOnly {
		t.Errorf("parked result must not claim pre-validation refused it: %#v", third)
	}
	if !strings.HasPrefix(third.Output, wantFailurePark("flaky")) {
		t.Errorf("parked output missing the decided failure park sentence, got %q", third.Output)
	}
	if !strings.Contains(third.Output, "The failures so far:\n1. boom: connection refused\n2. boom: connection refused") {
		t.Errorf("parked output missing both failure snippets, got %q", third.Output)
	}

	fourth := r.ExecuteCall(ctx, env, call)
	if fake.calls != 2 {
		t.Errorf("fourth identical call executed the tool: invocations = %d, want 2", fake.calls)
	}
	if !strings.HasPrefix(fourth.Output, wantFailurePark("flaky")) {
		t.Errorf("fourth call should stay parked, got %q", fourth.Output)
	}

	fifth := r.ExecuteCall(ctx, env, breakerCall("c5", "flaky", `{"target":"b"}`))
	if fake.calls != 3 {
		t.Errorf("different arguments must dispatch: invocations = %d, want 3", fake.calls)
	}
	if strings.Contains(fifth.Output, "evener did not execute this call:") {
		t.Errorf("different arguments must not be parked, got %q", fifth.Output)
	}
}

// TestBreakerDispatch_ReadOnlyFailureRechecksInsteadOfParking reproduces
// #4330: a memory_read failed twice because the page did not exist, then the
// page appeared. The third identical call must re-check storage rather than be
// refused on the stale failures, because a read-only call's world can change
// between attempts.
func TestBreakerDispatch_ReadOnlyFailureRechecksInsteadOfParking(t *testing.T) {
	r := NewRegistry()
	fake := registerReadOnlyBreakerFake(t, r, "memory_read", func(calls int) (any, error) {
		if calls < 3 {
			return nil, errors.New("open /memory/MEMORY.md: no such file or directory")
		}
		return "page body", nil
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("r1", "memory_read", `{"path":"MEMORY.md"}`)

	first := r.ExecuteCall(ctx, env, call)
	if !first.IsError {
		t.Fatalf("first call should be the stale failure: %#v", first)
	}
	if first.Err == nil {
		t.Fatalf("first call must surface the executor's failure, got %#v", first)
	}
	second := r.ExecuteCall(ctx, env, call)
	if fake.calls != 2 || second.Err == nil {
		t.Fatalf("second call must still execute the failing tool: invocations = %d, result = %#v", fake.calls, second)
	}

	third := r.ExecuteCall(ctx, env, call)
	if fake.calls != 3 {
		t.Fatalf("third read-only call was refused by the breaker: invocations = %d, want 3", fake.calls)
	}
	if third.IsError || third.Err != nil {
		t.Errorf("third call must return the now-present page: %#v", third)
	}
	if !strings.HasPrefix(third.Output, "page body") {
		t.Errorf("third call lost its result body: %q", third.Output)
	}
}

// A read-only call that keeps failing is still never parked: every repeat
// re-checks the state it reads, and the fixed failure nudge applies pressure
// instead of a refusal that would read as fresh evidence the state is absent.
func TestBreakerDispatch_PersistentReadOnlyFailureIsNeverParked(t *testing.T) {
	r := NewRegistry()
	fake := registerReadOnlyBreakerFake(t, r, "memory_read", func(int) (any, error) {
		return nil, errors.New("open /memory/MEMORY.md: no such file or directory")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("r1", "memory_read", `{"path":"MEMORY.md"}`)

	for i := range 5 {
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != i+1 {
			t.Fatalf("call %d was refused: invocations = %d", i+1, fake.calls)
		}
		if res.Err == nil {
			t.Errorf("call %d must surface the executor's failure, got %#v", i+1, res)
		}
	}
}

func TestBreakerDispatch_IdenticalSuccessBodyNudgesEveryRepeat(t *testing.T) {
	// The set_viewport shape: a failing call the tool reports as a success,
	// with a byte-identical body every time. Repetition nudges but never
	// parks, so every call still reaches the tool.
	const body = "Error: set_viewport requires payload with width and height"
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "viewport", func(int) (any, error) { return body, nil })
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("v1", "viewport", `{"width":800}`)

	first := r.ExecuteCall(ctx, env, call)
	if first.IsError {
		t.Fatalf("fake reports success: %#v", first)
	}
	if first.Output != body {
		t.Errorf("first call output = %q, want %q", first.Output, body)
	}

	// The nudge repeats from the second identical result onward: with parking
	// off the table, nothing else applies pressure to break the loop. It also
	// states the real consecutive count each time, not a fixed "twice", so a
	// long loop reads as escalating.
	for i := range 8 {
		count := i + 2
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != count {
			t.Fatalf("call %d must dispatch: invocations = %d, want %d", count, fake.calls, count)
		}
		if res.IsError {
			t.Errorf("call %d must not be an error result: %#v", count, res)
		}
		outputNudge, outputOK := strings.CutPrefix(res.Output, body+"\n\n")
		if !outputOK || !IsBreakerNudge(outputNudge) || !strings.Contains(outputNudge, fmt.Sprintf("identical result %d times", count)) {
			t.Errorf("call %d output must end with the repetition nudge for count %d, got %q", count, count, res.Output)
		}
		fullNudge, fullOK := strings.CutPrefix(res.FullOutput, body+"\n\n")
		if !fullOK || !IsBreakerNudge(fullNudge) || !strings.Contains(fullNudge, fmt.Sprintf("identical result %d times", count)) {
			t.Errorf("call %d FullOutput must end with the repetition nudge for count %d, got %q", count, count, res.FullOutput)
		}
	}
}

// An identical-body success loop is the shape of a session repeating
// communicate, or of read_file on a path whose contents change underneath.
// Parking it would strand the session or refuse the read that would finally
// differ, so the breaker only ever nudges here.
func TestBreakerDispatch_IdenticalSuccessLoopIsNeverParked(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "communicate", func(int) (any, error) {
		return `{"accepted":true,"next":"send_and_end_turn"}`, nil
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("m1", "communicate", `{"content":"done","next":"send_and_end_turn"}`)

	for i := range 6 {
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != i+1 {
			t.Fatalf("call %d was refused: invocations = %d", i+1, fake.calls)
		}
		if strings.Contains(res.Output, "evener did not execute this call:") {
			t.Fatalf("call %d parked: %q", i+1, res.Output)
		}
		if !strings.HasPrefix(res.Output, `{"accepted":true,"next":"send_and_end_turn"}`) {
			t.Fatalf("call %d lost its result body: %q", i+1, res.Output)
		}
	}
}

func TestBreakerDispatch_ParkedResultDoesNotUnparkTheNextCall(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "stuck", func(int) (any, error) {
		return nil, errors.New("same failure every time")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("s1", "stuck", `{}`)

	for range 2 {
		r.ExecuteCall(ctx, env, call)
	}
	if fake.calls != 2 {
		t.Fatalf("setup invocations = %d, want 2", fake.calls)
	}
	// The park's own output must never be recorded: recording it would
	// replace the stored body hash and release the very next identical call.
	for i := range 3 {
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != 2 {
			t.Fatalf("call %d after the park executed the tool: invocations = %d, want 2", i+3, fake.calls)
		}
		if !strings.HasPrefix(res.Output, wantFailurePark("stuck")) {
			t.Fatalf("call %d after the park was released: %q", i+3, res.Output)
		}
	}
}

func TestBreakerDispatch_RepeatedCallsWithoutJudgement(t *testing.T) {
	tests := []struct {
		name      string
		toolName  string
		callID    string
		args      string
		calls     int
		wantCalls int
		fn        func(calls int) (any, error)
	}{
		{
			name:      "changing_body_is_never_nudged_or_parked",
			toolName:  "ticker",
			callID:    "t1",
			args:      `{"job":"j1"}`,
			calls:     10,
			wantCalls: 10,
			fn: func(calls int) (any, error) {
				return fmt.Sprintf("running for %d ms", calls), nil
			},
		},
		{
			name:      "different_failures_then_success_do_not_park",
			toolName:  "recovering",
			callID:    "r1",
			args:      `{}`,
			calls:     3,
			wantCalls: 3,
			fn: func(calls int) (any, error) {
				switch calls {
				case 1:
					return nil, errors.New("alpha: no such host")
				case 2:
					return nil, errors.New("beta: permission denied")
				default:
					return "finally worked", nil
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry()
			fake := registerBreakerFake(t, r, tc.toolName, tc.fn)
			env := breakerEnv(t)
			ctx := context.Background()
			call := breakerCall(tc.callID, tc.toolName, tc.args)

			for i := range tc.calls {
				res := r.ExecuteCall(ctx, env, call)
				if fake.calls != i+1 {
					t.Fatalf("call %d was not dispatched: invocations = %d", i+1, fake.calls)
				}
				if strings.Contains(res.Output, "evener did not execute this call:") {
					t.Fatalf("call %d parked: %q", i+1, res.Output)
				}
				if strings.Contains(res.Output, wantFailureNudge) || strings.Contains(res.Output, repetitionNudgeMarker) {
					t.Fatalf("call %d nudged: %q", i+1, res.Output)
				}
			}
			if fake.calls != tc.wantCalls {
				t.Fatalf("invocations = %d, want %d", fake.calls, tc.wantCalls)
			}
		})
	}
}

func TestBreakerDispatch_CloneStartsWithAFreshLedger(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "flaky", func(int) (any, error) {
		return nil, errors.New("boom: connection refused")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "flaky", `{}`)

	for range 3 {
		r.ExecuteCall(ctx, env, call)
	}
	if fake.calls != 2 {
		t.Fatalf("prototype invocations = %d, want 2 (third parked)", fake.calls)
	}

	clone := r.Clone()
	res := clone.ExecuteCall(ctx, env, call)
	if fake.calls != 3 {
		t.Errorf("a clone is a new dispatch scope and must execute: invocations = %d, want 3", fake.calls)
	}
	if strings.Contains(res.Output, "evener did not execute this call:") {
		t.Errorf("clone inherited a tripped signature: %q", res.Output)
	}
	if clone.breaker == r.breaker {
		t.Errorf("clone shares the prototype's ledger")
	}
}

func TestBreakerDispatch_BypassExecutesAParkedCall(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "flaky", func(int) (any, error) {
		return nil, errors.New("boom: connection refused")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "flaky", `{}`)

	for range 3 {
		r.ExecuteCall(ctx, env, call)
	}
	if fake.calls != 2 {
		t.Fatalf("setup invocations = %d, want 2 (third parked)", fake.calls)
	}

	res := r.ExecuteCall(WithBreakerBypass(ctx), env, call)
	if fake.calls != 3 {
		t.Errorf("a bypassed call must execute: invocations = %d, want 3", fake.calls)
	}
	if strings.Contains(res.Output, "evener did not execute this call:") {
		t.Errorf("bypassed call was parked: %q", res.Output)
	}
}

// A human authorizing a dispatch retires the refusals that preceded it: the
// bypass must clear the signature's failure streak, not merely skip judgement.
// Otherwise the next ordinary identical call parks on failures a human already
// answered, and no further approval is possible.
func TestBreakerDispatch_BypassClearsTheFailureStreak(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "flaky", func(int) (any, error) {
		return nil, errors.New("boom: connection refused")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "flaky", `{}`)

	for range 2 {
		r.ExecuteCall(ctx, env, call)
	}
	if fake.calls != 2 {
		t.Fatalf("setup invocations = %d, want 2", fake.calls)
	}

	r.ExecuteCall(WithBreakerBypass(ctx), env, call)
	if fake.calls != 3 {
		t.Fatalf("a bypassed call must execute: invocations = %d, want 3", fake.calls)
	}

	// The streak starts over from the authorized dispatch: the next two
	// ordinary calls fail afresh (the second nudged), and only the one after
	// that parks.
	first := r.ExecuteCall(ctx, env, call)
	if fake.calls != 4 {
		t.Fatalf("the call after an authorized dispatch was parked: invocations = %d, want 4", fake.calls)
	}
	if strings.Contains(first.Output, wantFailureNudge) {
		t.Errorf("a fresh streak must not nudge on its first failure: %q", first.Output)
	}

	second := r.ExecuteCall(ctx, env, call)
	if fake.calls != 5 {
		t.Fatalf("the second call after an authorized dispatch was parked: invocations = %d, want 5", fake.calls)
	}
	if !strings.HasSuffix(second.Output, wantFailureNudge) {
		t.Errorf("the second failure of a fresh streak must nudge, got %q", second.Output)
	}

	third := r.ExecuteCall(ctx, env, call)
	if fake.calls != 5 {
		t.Errorf("the rebuilt streak must park again: invocations = %d, want 5", fake.calls)
	}
	if !strings.HasPrefix(third.Output, wantFailurePark("flaky")) {
		t.Errorf("parked output missing the failure park sentence, got %q", third.Output)
	}
}

// A TruncTail tool whose error bodies both overflow the limit renders each one
// behind the same truncation banner. Classing on the truncated body would read
// that banner as the whole error, collapse two genuinely different failures
// into one class, and park a call that never failed the same way twice.
func TestBreakerDispatch_DifferentLargeErrorsUnderTruncationDoNotPark(t *testing.T) {
	r := NewRegistry()
	calls := 0
	err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "verbose",
			Description: "breaker test fake",
			Parameters:  map[string]any{"type": "object"},
		},
		Limit: schema.ToolOutputLimit{MaxChars: 80, Strategy: schema.TruncTail},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			calls++
			// Distinct failures, each far larger than the limit. Only the
			// shared truncation banner survives truncation.
			return nil, fmt.Errorf("failure kind %s: %s", []string{"alpha", "beta", "gamma"}[calls-1], strings.Repeat("z", 400))
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "verbose", `{"target":"a"}`)

	for i := 1; i <= 3; i++ {
		res := r.ExecuteCall(ctx, env, call)
		if strings.HasPrefix(res.Output, "evener did not execute this call:") {
			t.Fatalf("call %d was parked on a truncation-banner class: %q", i, res.Output)
		}
	}
}

func TestBreakerDispatch_QuietYieldsNeverDrawRepetitionNudge(t *testing.T) {
	r := NewRegistry()
	fail := false
	accepted := true
	if err := r.Register(RegisteredTool{
		Definition: DefCommunicate(),
		OmitIntent: true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			if fail {
				return nil, errors.New("nothing can wake this turn")
			}
			return StateResult{
				Output: `{"accepted":true,"next":"log_quietly_and_end_turn","inbox":[],"quiet":true}`,
				State:  schema.CommunicateToolState{Accepted: &accepted, EndTurn: &accepted, Quiet: &accepted, QuietNote: "waiting on job"},
			}, nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("q1", "communicate", `{"content":"waiting on job","next":"log_quietly_and_end_turn"}`)

	for i := 1; i <= 4; i++ {
		res := r.ExecuteCall(ctx, env, call)
		if res.IsError {
			t.Fatalf("quiet yield %d failed: %q", i, res.Output)
		}
		if strings.Contains(res.Output, repetitionNudgeMarker) {
			t.Fatalf("quiet yield %d received repetition nudge: %q", i, res.Output)
		}
	}

	fail = true
	r.ExecuteCall(ctx, env, call)
	secondFail := r.ExecuteCall(ctx, env, call)
	if !strings.HasSuffix(secondFail.Output, wantFailureNudge) {
		t.Fatalf("second dead-wait failure missing failure nudge: %q", secondFail.Output)
	}
	thirdFail := r.ExecuteCall(ctx, env, call)
	if !thirdFail.Rejected || !strings.HasPrefix(thirdFail.Output, wantFailurePark("communicate")) {
		t.Fatalf("third dead-wait failure was not parked: %+v", thirdFail)
	}
}

func TestBreakerDispatch_RepetitionNudgeUsesConfiguredResultToolNameAndSurvivesClone(t *testing.T) {
	const body = "identical body"
	r := NewRegistry()
	r.SetResultToolName("report_done")
	registerBreakerFake(t, r, "probe", func(int) (any, error) { return body, nil })
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("p1", "probe", `{}`)

	r.ExecuteCall(ctx, env, call)
	second := r.ExecuteCall(ctx, env, call)
	if !strings.Contains(second.Output, "report_done") {
		t.Fatalf("configured registry nudge = %q, want report_done", second.Output)
	}

	clone := r.Clone()
	clone.ExecuteCall(ctx, env, call)
	cloneSecond := clone.ExecuteCall(ctx, env, call)
	if !strings.Contains(cloneSecond.Output, "report_done") {
		t.Fatalf("cloned registry nudge = %q, want preserved report_done", cloneSecond.Output)
	}
}

// TestRepetitionHashDistinguishesByteIdenticalBodies is the property the streak
// depends on, asserted directly so a hash change cannot silently make every body
// look equal: identical input hashes identically, one differing byte does not.
func TestRepetitionHashDistinguishesByteIdenticalBodies(t *testing.T) {
	a := hashResultBody("some tool output")
	if a != hashResultBody("some tool output") {
		t.Fatal("identical bodies hashed differently, so repetition would never be detected")
	}
	for _, other := range []string{
		"",
		"some tool outpu",
		"some tool output ",
		"Some tool output",
		"some tool output\n",
	} {
		if hashResultBody(other) == a {
			t.Fatalf("a body differing only as %q hashed the same, so distinct results would read as repetition", other)
		}
	}
}

// The tests here cover the semantic repeated-failure fingerprint: a call that
// changes only free-text fields (intent, the shell job description) or JSON
// formatting is the same failing operation, while any change to a field the
// tool executes on (target, mode, offset) is a fresh attempt that must not
// erase the old fingerprint's run. A value that merely looks like a default is
// not normalized away: presence is meaningful per the field's contract.

const semanticBoom = "invalid_request: context_lines requires output_match"

// semanticRefTool registers a failing fake whose only meaningful argument is a
// transcript ref, mirroring the read_transcript loop from issue #829.
func semanticRefTool(t *testing.T, r *Registry, fn func(calls int) (any, error)) *breakerFake {
	t.Helper()
	return registerBreakerFake(t, r, "read_transcript", fn)
}

func semanticRefCall(id, ref, intent string) llmCallArgs {
	return llmCallArgs{id: id, args: fmt.Sprintf(`{"transcript_ref":%q,"intent":%q}`, ref, intent)}
}

// llmCallArgs is a tiny carrier so table-driven tests read clearly.
type llmCallArgs struct {
	id   string
	args string
}

func TestBreakerDispatch_SemanticFingerprintOutcomes(t *testing.T) {
	tests := []struct {
		name       string
		calls      []llmCallArgs
		wantCalls  int
		wantParked bool
	}{
		{
			name: "intent_only_change_still_parks",
			calls: []llmCallArgs{
				semanticRefCall("c1", "job:job_1", "first look at the job output"),
				semanticRefCall("c2", "job:job_1", "try reading the job again"),
				semanticRefCall("c3", "job:job_1", "one more attempt at the job"),
			},
			wantCalls:  2,
			wantParked: true,
		},
		{
			name: "intent_and_formatting_still_park",
			calls: []llmCallArgs{
				{id: "n1", args: `{"transcript_ref":"job:job_1","intent":"look"}`},
				{id: "n2", args: `{ "intent" : "look again" , "transcript_ref" : "job:job_1" }`},
				{id: "n3", args: `{"transcript_ref":"job:job_1"}`},
			},
			wantCalls:  2,
			wantParked: true,
		},
		{
			name: "meaningful_change_gets_fresh_attempt",
			calls: []llmCallArgs{
				semanticRefCall("m1", "job:job_a", "x"),
				semanticRefCall("m2", "job:job_a", "y"),
				semanticRefCall("m3", "job:job_b", "z"),
			},
			wantCalls:  3,
			wantParked: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry()
			fake := semanticRefTool(t, r, func(int) (any, error) { return nil, errors.New(semanticBoom) })
			env := breakerEnv(t)
			ctx := context.Background()

			results := make([]ExecResult, 0, len(tc.calls))
			for _, c := range tc.calls {
				results = append(results, r.ExecuteCall(ctx, env, breakerCall(c.id, "read_transcript", c.args)))
			}

			if fake.calls != tc.wantCalls {
				t.Fatalf("invocations = %d, want %d", fake.calls, tc.wantCalls)
			}
			last := results[len(results)-1]
			if tc.wantParked && !strings.HasPrefix(last.Output, wantFailurePark("read_transcript")) {
				t.Fatalf("last call was not parked: %q", last.Output)
			}
			if !tc.wantParked && strings.HasPrefix(last.Output, "evener did not execute this call:") {
				t.Fatalf("last call was parked: %q", last.Output)
			}
		})
	}
}

func TestBreakerDispatch_AlternatingFingerprintsKeepBothRuns(t *testing.T) {
	r := NewRegistry()
	fake := semanticRefTool(t, r, func(int) (any, error) { return nil, errors.New(semanticBoom) })
	env := breakerEnv(t)
	ctx := context.Background()

	calls := []llmCallArgs{
		semanticRefCall("a1", "job:job_a", "a one"),
		semanticRefCall("b1", "job:job_b", "b one"),
		semanticRefCall("a2", "job:job_a", "a two"),
		semanticRefCall("b2", "job:job_b", "b two"),
	}
	for _, c := range calls {
		r.ExecuteCall(ctx, env, breakerCall(c.id, "read_transcript", c.args))
	}
	if fake.calls != 4 {
		t.Fatalf("setup invocations = %d, want 4", fake.calls)
	}

	// Both runs reached the threshold independently; neither was erased by the
	// other's interleaved calls, so the next call of each parks.
	a3 := r.ExecuteCall(ctx, env, breakerCall("a3", "read_transcript", semanticRefCall("", "job:job_a", "a three").args))
	b3 := r.ExecuteCall(ctx, env, breakerCall("b3", "read_transcript", semanticRefCall("", "job:job_b", "b three").args))
	if fake.calls != 4 {
		t.Fatalf("interleaved runs erased each other: invocations = %d, want 4", fake.calls)
	}
	if !strings.HasPrefix(a3.Output, wantFailurePark("read_transcript")) {
		t.Fatalf("fingerprint A was not parked: %q", a3.Output)
	}
	if !strings.HasPrefix(b3.Output, wantFailurePark("read_transcript")) {
		t.Fatalf("fingerprint B was not parked: %q", b3.Output)
	}
}

func TestBreakerDispatch_SuccessClearsOnlyMatchingRun(t *testing.T) {
	r := NewRegistry()
	type step struct {
		ref     string
		success bool
	}
	seq := []step{
		{ref: "job:job_a"},
		{ref: "job:job_b"},
		{ref: "job:job_b"},
		{ref: "job:job_a", success: true},
		{ref: "job:job_a"},
	}
	fake := semanticRefTool(t, r, func(n int) (any, error) {
		if n < 1 || n > len(seq) {
			return nil, fmt.Errorf("unexpected dispatch %d", n)
		}
		if seq[n-1].success {
			return "ok", nil
		}
		return nil, errors.New(semanticBoom)
	})
	env := breakerEnv(t)
	ctx := context.Background()

	send := func(id, ref, intent string) ExecResult {
		return r.ExecuteCall(ctx, env, breakerCall(id, "read_transcript", semanticRefCall("", ref, intent).args))
	}

	send("s1", "job:job_a", "one")
	send("s2", "job:job_b", "one")
	send("s3", "job:job_b", "two")
	send("s4", "job:job_a", "cleared") // success
	send("s5", "job:job_a", "rebuilt")
	if fake.calls != 5 {
		t.Fatalf("setup invocations = %d, want 5", fake.calls)
	}

	if streak, _, _ := r.breaker.check(dispatchKeyFor("read_transcript", []byte(`{"transcript_ref":"job:job_a"}`), nil)); streak != 1 {
		t.Fatalf("A's run after its own success = %d, want 1", streak)
	}
	if streak, _, _ := r.breaker.check(dispatchKeyFor("read_transcript", []byte(`{"transcript_ref":"job:job_b"}`), nil)); streak != 2 {
		t.Fatalf("B's run was altered by A's success: streak = %d, want 2", streak)
	}

	// B has reached the threshold and parks; A still has room for one more.
	parkedB := send("s6", "job:job_b", "three")
	if fake.calls != 5 {
		t.Fatalf("B was not parked: invocations = %d, want 5", fake.calls)
	}
	if !strings.HasPrefix(parkedB.Output, wantFailurePark("read_transcript")) {
		t.Fatalf("B's third failure was not parked: %q", parkedB.Output)
	}
	send("s7", "job:job_a", "four")
	if fake.calls != 6 {
		t.Fatalf("A should still dispatch after its success reset: invocations = %d, want 6", fake.calls)
	}
}

func TestBreakerDispatch_BypassStillExecutesSemanticallyParkedCall(t *testing.T) {
	r := NewRegistry()
	fake := semanticRefTool(t, r, func(int) (any, error) { return nil, errors.New(semanticBoom) })
	env := breakerEnv(t)
	ctx := context.Background()

	send := func(c context.Context, id, ref, intent string) ExecResult {
		return r.ExecuteCall(c, env, breakerCall(id, "read_transcript", semanticRefCall("", ref, intent).args))
	}
	send(ctx, "y1", "job:job_a", "one")
	send(ctx, "y2", "job:job_a", "two")
	if fake.calls != 2 {
		t.Fatalf("setup invocations = %d, want 2", fake.calls)
	}
	parked := send(ctx, "y3", "job:job_a", "three")
	if !strings.HasPrefix(parked.Output, wantFailurePark("read_transcript")) {
		t.Fatalf("third call was not parked: %q", parked.Output)
	}
	if fake.calls != 2 {
		t.Fatalf("parked call executed: invocations = %d, want 2", fake.calls)
	}

	bypassed := send(WithBreakerBypass(ctx), "y4", "job:job_a", "authorized")
	if fake.calls != 3 {
		t.Fatalf("a bypassed call must execute: invocations = %d, want 3", fake.calls)
	}
	if strings.HasPrefix(bypassed.Output, "evener did not execute this call:") {
		t.Fatalf("bypassed call was parked: %q", bypassed.Output)
	}
}

func fp(name, args string) string {
	return failureFingerprint(name, []byte(args), parseArguments([]byte(args)), nil)
}

type fingerprintRelation struct {
	tool      string
	left      string
	right     string
	wantEqual bool
}

type fingerprintExactCase struct {
	tool string
	args string
}

// TestFailureFingerprint_Tiers checks which tier failureFingerprint chooses:
// equivalent calls share one semantic fingerprint, meaningful changes keep
// distinct fingerprints, and bodies rejected before parsing fall back to the
// byte-exact signature.
func TestFailureFingerprint_Tiers(t *testing.T) {
	oversized := string(append(append([]byte(`{"patch":"`), bytes.Repeat([]byte("a"), MaxToolArgumentBytes)...), []byte(`"}`)...))
	invalid := string([]byte{'{', '"', 'x', '"', ':', '"', 0xff, '"', '}'})
	eq := func(tool, left, right string) fingerprintRelation {
		return fingerprintRelation{tool: tool, left: left, right: right, wantEqual: true}
	}
	diff := func(tool, left, right string) fingerprintRelation {
		return fingerprintRelation{tool: tool, left: left, right: right}
	}
	tests := []struct {
		name      string
		exact     []fingerprintExactCase
		relations []fingerprintRelation
	}{
		{
			name: "key_order_whitespace_and_intent_are_equivalent",
			relations: []fingerprintRelation{
				eq("read_transcript", `{"transcript_ref":"job:j1","intent":"first"}`, `{"transcript_ref":"job:j1","intent":"second"}`),
				eq("read_transcript", `{"transcript_ref":"job:j1","intent":"first"}`, `{ "intent" : "third" , "transcript_ref" : "job:j1" }`),
				eq("read_transcript", `{"transcript_ref":"job:j1","intent":"first"}`, `{"transcript_ref":"job:j1"}`),
				eq("read_transcript", `{"transcript_ref":"job:j1","intent":"first"}`, `{"transcript_ref":"job:j1","intent":null}`),
			},
		},
		{
			name: "meaningful_defaults_are_preserved",
			relations: []fingerprintRelation{
				diff("read_transcript", `{"transcript_ref":"job:j1"}`, `{"transcript_ref":"job:j1","offset_bytes":0}`),
				diff("read_transcript", `{"transcript_ref":"job:j1"}`, `{"transcript_ref":"job:j1","range":""}`),
				diff("read_transcript", `{"transcript_ref":"job:j1"}`, `{"transcript_ref":"job:j1","format":null}`),
				diff("read_transcript", `{"transcript_ref":"job:j1"}`, `{"transcript_ref":"job:j1","context_lines":0}`),
				diff("read_transcript", `{"transcript_ref":"job:j1"}`, `{"transcript_ref":"job:j1","extra":{}}`),
				diff("read_transcript", `{"transcript_ref":"job:j1"}`, `{"transcript_ref":"job:j1","list":[]}`),
				diff("read_file", `{"offset_bytes":0}`, `{}`),
				eq("read_transcript", ``, `{}`),
			},
		},
		// Only the top-level intent is free text; the registry strips just
		// that one, so a nested field named intent stays meaningful.
		{
			name: "nested_intent_is_meaningful",
			relations: []fingerprintRelation{
				diff("task_list", `{"update":[{"id":1,"intent":"alpha"}]}`, `{"update":[{"id":1,"intent":"beta"}]}`),
				eq("task_list", `{"intent":"alpha","update":[{"id":1}]}`, `{"intent":"beta","update":[{"id":1}]}`),
			},
		},
		// Whitespace-only arguments are not an empty object: ExecuteCall
		// rejects them as invalid JSON, so the fingerprint treats them as
		// opaque bytes rather than folding them into the {} call.
		{
			name: "whitespace_only_is_not_an_empty_object",
			exact: []fingerprintExactCase{
				{tool: "read_transcript", args: "   "},
			},
			relations: []fingerprintRelation{
				diff("read_transcript", `{}`, "   "),
			},
		},
		// Canonicalization does not parse a body that raw-argument validation
		// rejects; the size and UTF-8 limits are the pre-parse boundary, so
		// those bodies fall back to the byte-exact signature.
		{
			name: "rejected_raw_arguments_fall_back_to_exact",
			exact: []fingerprintExactCase{
				{tool: "write_file", args: oversized},
				{tool: "write_file", args: invalid},
			},
		},
		{
			name: "equivalent_number_literals_are_equal",
			relations: []fingerprintRelation{
				eq("read_file", `{"offset_bytes":1}`, `{"offset_bytes":1.0}`),
				eq("read_file", `{"offset_bytes":1}`, `{"offset_bytes":1e0}`),
			},
		},
		// An integer literal beyond int64 falls through to ParseFloat and is
		// rounded, so two distinct integers beyond int64 collapse to one float
		// value; the fingerprint keeps them distinct.
		{
			name: "huge_integers_stay_distinct",
			relations: []fingerprintRelation{
				diff("read_file", `{"offset_bytes":9223372036854775808}`, `{"offset_bytes":9223372036854775809}`),
				diff("read_file", `{"offset_bytes":18446744073709551616}`, `{"offset_bytes":18446744073709551617}`),
				diff("read_file", `{"offset_bytes":-9223372036854775809}`, `{"offset_bytes":-9223372036854775810}`),
			},
		},
		// Values that fit int64 stay exact and their equivalent literals keep
		// folding; genuine floats fold to the same value while distinct floats
		// stay distinct. The pair straddling 2^53 stays distinct.
		{
			name: "int64_and_float_values_compare_by_numeric_value",
			relations: []fingerprintRelation{
				diff("read_file", `{"offset_bytes":9007199254740992}`, `{"offset_bytes":9007199254740993}`),
				diff("read_file", `{"offset_bytes":42}`, `{"offset_bytes":43}`),
				eq("read_file", `{"offset_bytes":42}`, `{"offset_bytes":42.0}`),
				eq("read_file", `{"offset_bytes":42}`, `{"offset_bytes":4.2e1}`),
				eq("read_file", `{"offset_bytes":1.5}`, `{"offset_bytes":1.50}`),
				diff("read_file", `{"offset_bytes":1.5}`, `{"offset_bytes":1.6}`),
			},
		},
		{
			name: "meaningful_changes_are_distinct",
			relations: []fingerprintRelation{
				diff("read_transcript", `{"transcript_ref":"job:j1"}`, `{"transcript_ref":"job:j2"}`),
				diff("read_transcript", `{"offset_bytes":10}`, `{"offset_bytes":20}`),
				diff("read_transcript", `{"output_match":"alpha"}`, `{"output_match":"beta"}`),
				diff("read_transcript", `{"mode":"foreground"}`, `{"mode":"background"}`),
			},
		},
		// A root null body dispatches as an empty argument object: the
		// registry unmarshals it to a nil map and normalizes that to an empty
		// map, the same effective call as a zero-length body. A nested null
		// reaches the handler as a real value and stays distinct from the key
		// being absent.
		{
			name: "root_null_is_an_empty_argument_object",
			relations: []fingerprintRelation{
				eq("read_transcript", "null", `{}`),
				eq("read_transcript", "null", ``),
				diff("task_list", `{"update":[{"id":1,"value":null}]}`, `{"update":[{"id":1}]}`),
			},
		},
		{
			name: "unparseable_arguments_fall_back_to_exact",
			exact: []fingerprintExactCase{
				{tool: "t", args: `{"transcript_ref":`},
				{tool: "t", args: `{"a":1}{"b":2}`},
				{tool: "t", args: `not json`},
			},
		},
		// A shell job description is free text, while a task description
		// reaches the handler and stays meaningful.
		{
			name: "shell_description_is_presentation_only",
			relations: []fingerprintRelation{
				eq("shell", `{"command":"ls","description":"list files"}`, `{"command":"ls"}`),
				diff("task_list", `{"update":[{"id":1,"description":"x"}]}`, `{"update":[{"id":1}]}`),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, ec := range tc.exact {
				got, want := fp(ec.tool, ec.args), exactSignature(ec.tool, []byte(ec.args))
				if got != want {
					t.Errorf("fallback fingerprint(%s) = %q, want exact %q", ec.args, got, want)
				}
			}
			for _, rel := range tc.relations {
				gotLeft, gotRight := fp(rel.tool, rel.left), fp(rel.tool, rel.right)
				if (gotLeft == gotRight) != rel.wantEqual {
					t.Errorf("fingerprint(%s) = %q, fingerprint(%s) = %q, wantEqual %v", rel.left, gotLeft, rel.right, gotRight, rel.wantEqual)
				}
			}
		})
	}
}

// A tool's NormalizeArgs is its own contract for what a value means, so what
// it removes fingerprints as the omitted call. It sees numbers already folded
// to int64, and a normalizer error leaves the un-normalized view: dispatch
// rejects that call anyway.
func TestFailureFingerprint_ToolNormalizerFoldsWhatItRemoves(t *testing.T) {
	var sawCount any
	dropEmptyNote := func(args map[string]any) (map[string]any, error) {
		sawCount = args["count"]
		if args["note"] == "bad" {
			return nil, errors.New("rejected")
		}
		out := maps.Clone(args)
		if out["note"] == "" {
			delete(out, "note")
		}
		return out, nil
	}
	nfp := func(args string) string {
		return failureFingerprint("t", []byte(args), parseArguments([]byte(args)), dropEmptyNote)
	}
	if nfp(`{"count":1,"note":""}`) != nfp(`{"count":1}`) {
		t.Error("a field the normalizer removes must fingerprint as omitted")
	}
	if sawCount != int64(1) {
		t.Errorf("normalizer saw count %#v, want int64(1)", sawCount)
	}
	if nfp(`{"count":1,"note":"x"}`) == nfp(`{"count":1}`) {
		t.Error("a value the normalizer keeps must keep its own fingerprint")
	}
	if nfp(`{"count":1,"note":"bad"}`) != fp("t", `{"count":1,"note":"bad"}`) {
		t.Error("a normalizer error must fall back to the un-normalized fingerprint")
	}
	if fp("t", `{"count":1,"note":""}`) == fp("t", `{"count":1}`) {
		t.Error("without a normalizer, values are never folded by content")
	}
}

func TestFailureFingerprint_IsBoundedAndSecretFree(t *testing.T) {
	const secret = "TOP-SECRET-CREDENTIAL"
	got := fp("shell", fmt.Sprintf(`{"command":%q,"intent":%q}`, secret, secret))
	if strings.Contains(got, secret) {
		t.Fatalf("fingerprint leaked a secret value: %q", got)
	}
	if len(got) > 128 {
		t.Fatalf("fingerprint is not bounded: %d bytes", len(got))
	}
}

// The repetition nudge is an exact-call signal and must stay byte-keyed: two
// calls whose raw arguments differ only by a free-text intent are the same
// semantic operation but not a byte-identical repeat, so a caller comparing
// their bodies must see the unmodified result.
func TestBreakerDispatch_IntentChangeDoesNotTriggerRepetitionNudge(t *testing.T) {
	const body = "ready\n"
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "read_transcript", func(int) (any, error) { return body, nil })
	env := breakerEnv(t)
	ctx := context.Background()

	omitted := r.ExecuteCall(ctx, env, breakerCall("o1", "read_transcript", `{"transcript_ref":"job:job_1"}`))
	if omitted.Output != body {
		t.Fatalf("omitted output = %q, want %q", omitted.Output, body)
	}
	materialized := r.ExecuteCall(ctx, env, breakerCall("m1", "read_transcript", `{"transcript_ref":"job:job_1","intent":"again"}`))
	if fake.calls != 2 {
		t.Fatalf("an intent-only change must dispatch: invocations = %d, want 2", fake.calls)
	}
	if strings.Contains(materialized.Output, repetitionNudgeMarker) {
		t.Fatalf("an intent-only change triggered the exact-call repetition nudge: %q", materialized.Output)
	}
	if materialized.Output != body {
		t.Fatalf("intent-only output = %q, want the unmodified %q", materialized.Output, body)
	}
}

// A successful dispatch carries no failure evidence worth remembering, so it
// must not create a semantic entry or consume an LRU slot. Under the defect,
// every success inserted a key into the bounded semantic store, so more than
// maxFailureLedgerEntries distinct successful calls between two failures of one
// fingerprint evicted the pending run and the semantic breaker silently forgot
// it. This drives the real registry dispatch path: a failure, a flood of
// distinct successes, then the calls that must continue the run and park.
func TestBreakerDispatch_SuccessFloodDoesNotEvictPendingFailureRun(t *testing.T) {
	r := NewRegistry()
	flaky := registerBreakerFake(t, r, "flaky", func(int) (any, error) {
		return nil, errors.New(semanticBoom)
	})
	churn := registerBreakerFake(t, r, "churn", func(int) (any, error) { return "ok", nil })
	env := breakerEnv(t)
	ctx := context.Background()

	failing := breakerCall("f1", "flaky", `{"target":"a"}`)
	if res := r.ExecuteCall(ctx, env, failing); !res.IsError {
		t.Fatalf("setup failure did not run: %#v", res)
	}
	if flaky.calls != 1 {
		t.Fatalf("setup invocations = %d, want 1", flaky.calls)
	}

	// More distinct successful dispatches than the semantic store can hold. Each
	// carries a different semantic fingerprint, so under the defect each one
	// consumes a slot and pushes the pending run out.
	for i := range maxFailureLedgerEntries + 1 {
		r.ExecuteCall(ctx, env, breakerCall(fmt.Sprintf("churn-%d", i), "churn", fmt.Sprintf(`{"i":%d}`, i)))
	}
	if churn.calls != maxFailureLedgerEntries+1 {
		t.Fatalf("churn invocations = %d, want %d", churn.calls, maxFailureLedgerEntries+1)
	}
	if streak, _, _ := r.breaker.check(dispatchKeyFor("flaky", []byte(`{"target":"a"}`), nil)); streak != 1 {
		t.Fatalf("pending failure run was evicted by successful traffic: streak = %d, want 1", streak)
	}

	// The run continues rather than restarting at 1: the second failure is the
	// one that nudges, and the third is refused.
	second := r.ExecuteCall(ctx, env, failing)
	if flaky.calls != 2 {
		t.Fatalf("the run's second failure was not dispatched: invocations = %d, want 2", flaky.calls)
	}
	if !strings.HasSuffix(second.Output, wantFailureNudge) {
		t.Fatalf("the continued run did not reach the nudge on its second failure: %q", second.Output)
	}
	third := r.ExecuteCall(ctx, env, failing)
	if flaky.calls != 2 {
		t.Fatalf("the run's third failure was not parked: invocations = %d, want 2", flaky.calls)
	}
	if !strings.HasPrefix(third.Output, wantFailurePark("flaky")) {
		t.Fatalf("the run's third failure was not parked: %q", third.Output)
	}
}

// BenchmarkFailureLedger_RecordRepeatFailure measures the per-dispatch record
// path for a failing call. Before the exact-store dead state was removed, record
// maintained a failure streak on both the exact entry and the semantic entry,
// so it ran errorClass (a SHA-256) and TruncateRunes over the output twice per
// dispatch. Only the semantic entry's run is read now, so each of those runs
// once. The output is large enough that the duplicate work is visible.
func BenchmarkFailureLedger_RecordRepeatFailure(b *testing.B) {
	l := newFailureLedger()
	key := dispatchKeyFor("read_file", []byte(`{"path":"broken"}`), nil)
	output := strings.Repeat("error: connection refused while dialing the host; retry was not scheduled\n", 40)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		l.record(key, true, output)
	}
}

// BenchmarkFailureLedger_RecordLargeSuccessfulOutput measures the repetition
// fingerprint's cost on the shape that made it worth replacing: a multi-megabyte
// successful tool result, which every judged call hashes in full. The old
// fingerprint was a SHA-256 over the whole body; this one is maphash.
func BenchmarkFailureLedger_RecordLargeSuccessfulOutput(b *testing.B) {
	l := newFailureLedger()
	key := dispatchKeyFor("read_file", []byte(`{"path":"big"}`), nil)
	output := strings.Repeat("line of representative tool output content here\n", 64<<10)

	b.SetBytes(int64(len(output)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		l.record(key, false, output)
	}
}
