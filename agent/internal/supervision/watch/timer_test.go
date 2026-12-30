package watch

import (
	"math"
	"strings"
	"testing"
)

func TestWatchArgsFromToolArgs_TimerFieldsParseAndDefaultSourceToSelf(t *testing.T) {
	t.Parallel()
	a, err := Parse(map[string]any{
		"operation": "create", "repeat_seconds": float64(300), "note": "PR #123: newer than id 0",
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if a.Source != "self" || a.RepeatSeconds != 300 || a.Note != "PR #123: newer than id 0" {
		t.Fatalf("args = %+v, want source self, repeat 300, note kept", a)
	}
	one, err := Parse(map[string]any{"operation": "create", "source": nil, "after_seconds": float64(600)})
	if err != nil || one.Source != "self" || one.AfterSeconds != 600 {
		t.Fatalf("null source with after_seconds: args=%+v err=%v", one, err)
	}
}

func TestWatchArgsFromToolArgs_SourceStillRequiredWithoutTimeTrigger(t *testing.T) {
	t.Parallel()
	_, err := Parse(map[string]any{"operation": "create", "events": []any{"assistant.tool"}})
	requireInvalidRequest(t, err, "source")
}

func TestWatchArgsFromToolArgs_IntegerArgumentsAreStrict(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		field string
		value any
	}{
		{"after_seconds", "600"}, {"after_seconds", 600.5},
		{"repeat_seconds", "300"}, {"progress_interval_ms", "1000"}, {"every", 1.5},
	} {
		_, err := Parse(map[string]any{"operation": "create", "source": "self", tc.field: tc.value})
		requireInvalidRequest(t, err, tc.field)
	}
}

// TestWatchArgsFromToolArgs_SourceMustBeAString pins the one string argument
// whose empty value MEANS something: an unnamed source on a timer create becomes
// self. Coercing a present non-string to "" therefore does not fail closed — it
// silently creates a self timer out of a request that named something else.
func TestWatchArgsFromToolArgs_SourceMustBeAString(t *testing.T) {
	t.Parallel()
	for _, value := range []any{float64(123), 123, true, []any{"self"}, map[string]any{}} {
		_, err := Parse(map[string]any{"operation": "create", "source": value, "after_seconds": float64(600)})
		requireInvalidRequest(t, err, "source")
	}
	// Absent, null, and blank all keep saying "no source named", so a timer
	// create still defaults to self.
	for _, args := range []map[string]any{
		{"operation": "create", "after_seconds": float64(600)},
		{"operation": "create", "source": nil, "after_seconds": float64(600)},
		{"operation": "create", "source": "", "after_seconds": float64(600)},
		{"operation": "create", "source": "  ", "after_seconds": float64(600)},
	} {
		a, err := Parse(args)
		if err != nil || a.Source != "self" {
			t.Errorf("%v: args = %+v err = %v, want the self default", args, a, err)
		}
	}
}

func TestWatchArgsFromToolArgs_TimerFieldsAreCreateOnlyAndNullIsNeutral(t *testing.T) {
	t.Parallel()
	if _, err := Parse(map[string]any{"operation": "list", "after_seconds": nil, "repeat_seconds": float64(0), "note": ""}); err != nil {
		t.Fatalf("neutral timer fields on list: %v", err)
	}
	_, err := Parse(map[string]any{"operation": "clear", "watch_id": "w1", "note": "x"})
	requireInvalidRequest(t, err, "note", `operation="create"`, `operation="clear"`)
}

func TestValidateWatchTriggerShape_TimerRules(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		args   Request
		fields []string
	}{
		{"repeat on delegate", Request{Operation: "create", Source: "dlg_a", Target: "caller", RepeatSeconds: 300}, []string{"source", "self"}},
		{"after on job", Request{Operation: "create", Source: "job_1", Target: "job_1", AfterSeconds: 600}, []string{"source", "self"}},
		{"both time fields", Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60, RepeatSeconds: 60}, []string{"after_seconds", "repeat_seconds"}},
		{"timer with output_match", Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60, OutputMatch: "x"}, []string{"repeat_seconds", "output_match"}},
		{"timer with send", Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Send: &Send{To: "dlg_a"}}, []string{"repeat_seconds", "send"}},
		{"one-shot with send", Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600, Send: &Send{To: "dlg_a"}}, []string{"after_seconds", "send"}},
		{"progress on self", Request{Operation: "create", Source: "self", Target: "caller", ProgressIntervalMS: 1000}, []string{"progress_interval_ms", "repeat_seconds"}},
		// A request that names both fields is told about both, not pointed at
		// the timer field it already used.
		{"timer with progress", Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, ProgressIntervalMS: 1000}, []string{"repeat_seconds", "progress_interval_ms"}},
		{"progress on delegate", Request{Operation: "create", Source: "dlg_a", Target: "caller", ProgressIntervalMS: 1000}, []string{"progress_interval_ms", "repeat_seconds"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireInvalidRequest(t, ValidateTrigger(tc.args), tc.fields...)
		})
	}
	if err := ValidateTrigger(Request{Operation: "create", Target: "caller", ProgressIntervalMS: 1000}); err != nil {
		t.Fatalf("internal target-only progress call must stay allowed: %v", err)
	}
	if err := ValidateTrigger(Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "check the queue"}); err != nil {
		t.Fatalf("valid repeating self timer rejected: %v", err)
	}
	if err := ValidateTrigger(Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600}); err != nil {
		t.Fatalf("valid one-shot self timer rejected: %v", err)
	}
	if err := ValidateTrigger(Request{Operation: "create", Source: "self", Target: "caller", Events: []string{"assistant.tool"}, Note: "x"}); err != nil {
		t.Fatalf("note on a condition watch rejected: %v", err)
	}
}

func TestNormalizeWatchArgs_TimerBoundsRejectNotClamp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args  Request
		field string
	}{
		{Request{AfterSeconds: 59}, "after_seconds"},
		{Request{AfterSeconds: 86401}, "after_seconds"},
		{Request{RepeatSeconds: 59}, "repeat_seconds"},
		{Request{RepeatSeconds: 3601}, "repeat_seconds"},
	} {
		args := tc.args
		requireInvalidRequest(t, Normalize(&args), tc.field)
		if args.AfterSeconds != tc.args.AfterSeconds || args.RepeatSeconds != tc.args.RepeatSeconds {
			t.Errorf("rejected timer changed: %+v -> %+v", tc.args, args)
		}
	}
	// The bounds are inclusive at both ends.
	for _, edge := range []Request{
		{AfterSeconds: 60}, {AfterSeconds: 86400}, {RepeatSeconds: 60}, {RepeatSeconds: 3600},
	} {
		if err := Normalize(&edge); err != nil {
			t.Errorf("%+v: err = %v, want the edge of the range accepted", edge, err)
		}
	}
	ok := Request{RepeatSeconds: 300, Note: strings.Repeat("n", 3000)}
	if err := Normalize(&ok); err != nil {
		t.Fatal(err)
	}
	if len(ok.Note) > messageMaxChars {
		t.Fatalf("note not truncated: len=%d", len(ok.Note))
	}
	if !HasCondition(Request{Target: "caller", RepeatSeconds: 300}) || !HasCondition(Request{Target: "caller", AfterSeconds: 60}) {
		t.Fatal("time fields must count as conditions")
	}
}

// TestWatchIntArg_MaterializedZeroOnCreateReadsAsAbsent pins the timer fields to
// the contract progress_interval_ms already keeps: providers materialize every
// optional property, so a 0 or null time field on a create that arms some other
// trigger is not a timer and must not be refused.
func TestWatchIntArg_MaterializedZeroOnCreateReadsAsAbsent(t *testing.T) {
	t.Parallel()
	a, err := Parse(map[string]any{
		"operation": "create", "source": "self", "events": []any{"assistant.tool"},
		"after_seconds": float64(0), "repeat_seconds": nil, "note": "",
	})
	if err != nil {
		t.Fatalf("materialized neutral timer fields on create: %v", err)
	}
	if a.AfterSeconds != 0 || a.RepeatSeconds != 0 || IsTimer(a) {
		t.Fatalf("args = %+v, want both time fields zero and not a timer", a)
	}
	// A zero time field arms nothing, so it cannot stand in for the source.
	_, err = Parse(map[string]any{"operation": "create", "after_seconds": float64(0)})
	requireInvalidRequest(t, err, "source")
}

// The schema for every has no maximum. The shared parser must accept any
// integral value the platform int can hold, including those outside int32.
func TestWatchIntArg_BoundIsThePlatformIntRange(t *testing.T) {
	t.Parallel()
	if math.MaxInt <= math.MaxInt32 {
		t.Skip("32-bit platform: int cannot hold a value above int32")
	}
	for _, tc := range []struct {
		name  string
		value any
		want  int
	}{
		{"above int32", float64(3_000_000_000), 3_000_000_000},
		{"below negative int32", float64(-3_000_000_000), -3_000_000_000},
		{"int32 max", float64(math.MaxInt32), math.MaxInt32},
	} {
		n, ok, err := intArg(map[string]any{"every": tc.value}, "every")
		if err != nil || !ok || n != tc.want {
			t.Errorf("%s: intArg = (%d, %v, %v), want (%d, true, nil)", tc.name, n, ok, err, tc.want)
		}
	}
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"above the int range", 1e19},
		{"below the int range", -1e19},
		{"non-integral", 1.5},
		{"string", "600"},
	} {
		n, ok, err := intArg(map[string]any{"every": tc.value}, "every")
		requireInvalidRequest(t, err, "every")
		if n != 0 || ok {
			t.Errorf("%s: intArg = (%d, %v), want zero and false", tc.name, n, ok)
		}
	}
}
