package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
)

func TestS1Cov_watchEventWatchedIdentity(t *testing.T) {
	t.Parallel()
	// A concrete target resolves to itself regardless of data.
	if got := watchEventWatchedIdentity("job_x", events.JobStartedData{JobID: "job_y"}); got != "job_x" {
		t.Fatalf("concrete target identity = %q, want job_x", got)
	}
	// The wildcard target resolves to the event's job id for start/finish events.
	if got := watchEventWatchedIdentity("*", events.JobStartedData{JobID: "job_s"}); got != "job_s" {
		t.Fatalf("wildcard start identity = %q, want job_s", got)
	}
	if got := watchEventWatchedIdentity("*", events.JobFinishedData{JobID: "job_f"}); got != "job_f" {
		t.Fatalf("wildcard finish identity = %q, want job_f", got)
	}
	// The wildcard target on any other event falls back to the target itself.
	if got := watchEventWatchedIdentity("*", events.CommunicateData{}); got != "*" {
		t.Fatalf("wildcard other-event identity = %q, want *", got)
	}
}

func TestS1Cov_watchEventMatchesTarget(t *testing.T) {
	t.Parallel()
	// Session targets always match.
	if !watchEventMatchesTarget("caller", events.JobStartedData{JobID: "job_x"}) {
		t.Fatal("session target must match any event")
	}
	// Concrete targets match only the same job id.
	if !watchEventMatchesTarget("job_x", events.JobStartedData{JobID: "job_x"}) {
		t.Fatal("start event for the target job must match")
	}
	if watchEventMatchesTarget("job_x", events.JobFinishedData{JobID: "job_y"}) {
		t.Fatal("finish event for a different job must not match")
	}
	// Non job-lifecycle events default to matching a concrete target.
	if !watchEventMatchesTarget("job_x", events.CommunicateData{}) {
		t.Fatal("non-lifecycle event defaults to match")
	}
}

func TestIsSupportedWatchEventKind(t *testing.T) {
	t.Parallel()
	for _, kind := range ModelEventKinds {
		if !isSupportedWatchEventKind(kind) {
			t.Errorf("expected %q to be supported", kind)
		}
	}
	if isSupportedWatchEventKind(events.EventKind("nonexistent.event")) {
		t.Fatalf("expected false for non-existent kind")
	}
}

func TestCanonicalWatchEvents(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		if CanonicalEvents(nil) != nil {
			t.Fatalf("expected nil for empty input")
		}
	})
	t.Run("sorted copy", func(t *testing.T) {
		result := CanonicalEvents([]string{"c", "a", "b"})
		if len(result) != 3 || result[0] != "a" || result[1] != "b" || result[2] != "c" {
			t.Fatalf("expected sorted, got %v", result)
		}
	})
	t.Run("does not modify original", func(t *testing.T) {
		original := []string{"c", "a", "b"}
		_ = CanonicalEvents(original)
		if original[0] != "c" {
			t.Fatalf("original should not be modified")
		}
	})
}

func TestResolveEventKinds(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		kinds, wildcard := ResolveEventKinds(nil)
		if len(kinds) != 0 || wildcard {
			t.Fatalf("expected empty/non-wildcard, got %v %v", kinds, wildcard)
		}
	})
	t.Run("wildcard", func(t *testing.T) {
		_, wildcard := ResolveEventKinds([]string{"*"})
		if !wildcard {
			t.Fatalf("expected wildcard=true")
		}
	})
	t.Run("known event", func(t *testing.T) {
		kinds, _ := ResolveEventKinds([]string{"job.notification"})
		if len(kinds) != 1 {
			t.Fatalf("expected 1 kind, got %d", len(kinds))
		}
	})
	t.Run("unknown event skipped", func(t *testing.T) {
		kinds, _ := ResolveEventKinds([]string{"unknown.event"})
		if len(kinds) != 0 {
			t.Fatalf("expected 0 kinds for unknown event")
		}
	})
}

func TestCloneWatchEventFilter(t *testing.T) {
	t.Parallel()
	t.Run("nil", func(t *testing.T) {
		if CloneEventFilter(nil) != nil {
			t.Fatalf("expected nil for nil filter")
		}
	})
	t.Run("clone", func(t *testing.T) {
		filter := &EventFilter{ToolName: "read_file", Status: "ok"}
		clone := CloneEventFilter(filter)
		if clone == nil || clone.ToolName != "read_file" || clone.Status != "ok" {
			t.Fatalf("clone wrong: %+v", clone)
		}
		// Modify clone
		clone.ToolName = "modified"
		if filter.ToolName == "modified" {
			t.Fatalf("expected original to be unaffected")
		}
	})
}

func TestWatchEventFilterSnapshot(t *testing.T) {
	t.Parallel()
	t.Run("nil", func(t *testing.T) {
		if EventFilterSnapshot(nil) != nil {
			t.Fatalf("expected nil for nil filter")
		}
	})
	t.Run("valid", func(t *testing.T) {
		filter := &EventFilter{ToolName: "exec_command", Status: "error"}
		snap := EventFilterSnapshot(filter)
		if snap == nil || snap.ToolName != "exec_command" || snap.Status != "error" {
			t.Fatalf("snapshot wrong: %+v", snap)
		}
	})
}

func TestWatchEventFilterMatchesOnlyReadableToolCallEnds(t *testing.T) {
	t.Parallel()
	filter := &EventFilter{ToolName: "bash"}
	for name, ev := range map[string]events.SessionEvent{
		"another kind of event":    {Kind: events.EventToolCallStart, Data: events.ToolCallEndData{ToolName: "bash"}},
		"tool end with other data": {Kind: events.EventToolCallEnd, Data: events.WarningData{Message: "x"}},
	} {
		if watchEventFilterMatches(filter, ev) {
			t.Fatalf("%s: filter matched", name)
		}
	}
	if !watchEventFilterMatches(filter, events.SessionEvent{Kind: events.EventToolCallEnd, Data: events.ToolCallEndData{ToolName: "bash"}}) {
		t.Fatal("control: a matching tool end did not match")
	}
	if !watchEventFilterMatches(nil, events.SessionEvent{Kind: events.EventToolCallStart}) {
		t.Fatal("a watch with no filter must match every event")
	}
}

// A send-to-watched watch never reports the session's own events back to the
// session it watches, but it does report a concrete job it watches.
func TestEvaluateWatchEventSendToWatchedSkipsSessionTargets(t *testing.T) {
	t.Parallel()
	errorKinds := map[events.EventKind]bool{events.EventError: true}
	cases := []struct {
		name        string
		snap        EventSnapshot
		ev          events.SessionEvent
		wantMatched bool
		wantSend    bool
	}{
		{
			name: "session target sent to the watched session",
			snap: EventSnapshot{Target: Caller, TargetActive: true, EventKinds: errorKinds, HasSend: true, SendTo: Watched},
			ev:   events.SessionEvent{Kind: events.EventError},
		},
		{
			name:        "session target sent to the caller",
			snap:        EventSnapshot{Target: Caller, TargetActive: true, EventKinds: errorKinds, HasSend: true, SendTo: Caller},
			ev:          events.SessionEvent{Kind: events.EventError},
			wantMatched: true, wantSend: true,
		},
		{
			name:        "concrete job sent to the watched identity",
			snap:        EventSnapshot{Target: "job_x", TargetActive: true, EventKinds: map[events.EventKind]bool{events.EventJobFinished: true}, HasSend: true, SendTo: Watched},
			ev:          events.SessionEvent{Kind: events.EventJobFinished, Data: events.JobFinishedData{JobID: "job_x"}},
			wantMatched: true, wantSend: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := EvaluateEvent(tc.snap, tc.ev); got.Matched != tc.wantMatched || got.Send != tc.wantSend {
				t.Fatalf("decision = %+v, want matched=%v send=%v", got, tc.wantMatched, tc.wantSend)
			}
		})
	}
}

func TestS1Cov_watchEventFilterMatches(t *testing.T) {
	t.Parallel()
	toolEnd := func(name, errText string) events.SessionEvent {
		return events.SessionEvent{
			Kind: events.EventToolCallEnd,
			Data: events.ToolCallEndData{ToolName: name, Error: errText},
		}
	}

	// A nil filter matches everything.
	if !watchEventFilterMatches(nil, events.SessionEvent{Kind: events.EventCommunicate}) {
		t.Fatal("nil filter must match")
	}
	// A non-tool-call event never matches a concrete filter.
	if watchEventFilterMatches(&EventFilter{ToolName: "read_file"}, events.SessionEvent{Kind: events.EventCommunicate}) {
		t.Fatal("non-tool-call event must not match")
	}
	// Wrong data shape → false.
	if watchEventFilterMatches(&EventFilter{}, events.SessionEvent{Kind: events.EventToolCallEnd, Data: events.JobStartedData{}}) {
		t.Fatal("mismatched data type must not match")
	}
	// Tool name mismatch → false.
	if watchEventFilterMatches(&EventFilter{ToolName: "edit_file"}, toolEnd("read_file", "")) {
		t.Fatal("tool name mismatch must not match")
	}
	// Name-only filter (status omitted) still matches that tool's completion.
	if !watchEventFilterMatches(&EventFilter{ToolName: "read_file"}, toolEnd("read_file", "")) {
		t.Fatal("name-only filter must match a completion of that tool")
	}
	// Status mismatch (filter wants error, event is ok) → false.
	if watchEventFilterMatches(&EventFilter{Status: "error"}, toolEnd("read_file", "")) {
		t.Fatal("status mismatch must not match")
	}
	// Full match on name + error status → true.
	if !watchEventFilterMatches(&EventFilter{ToolName: "read_file", Status: "error"}, toolEnd("read_file", "boom")) {
		t.Fatal("name+status match must succeed")
	}
}

func TestWatchQuietCommunicateDoesNotMatch(t *testing.T) {
	for _, wildcard := range []bool{false, true} {
		snap := EventSnapshot{
			TargetActive: true, WildcardEvents: wildcard, EventKinds: map[events.EventKind]bool{events.EventToolCallEnd: true},
			TriggerKind: events.EventToolCallEnd, TriggerEvery: 2, EventCount: 1,
		}
		data := events.ToolCallEndData{ToolName: "communicate", ToolState: json.RawMessage(`{"communicate_quiet":true}`)}
		if got := EvaluateEvent(snap, events.SessionEvent{Kind: events.EventToolCallEnd, Data: data}); got.Matched || got.EventCount != 1 {
			t.Errorf("wildcard=%v: successful quiet result matched or changed count: %+v", wildcard, got)
		}
		data.Error = "test failure"
		if got := EvaluateEvent(snap, events.SessionEvent{Kind: events.EventToolCallEnd, Data: data}); !got.Matched || got.EventCount != 2 {
			t.Errorf("wildcard=%v: failed call did not match: %+v", wildcard, got)
		}
	}
}

func TestWatchArgsFromToolArgsUsesSource(t *testing.T) {
	t.Parallel()
	got, err := Parse(map[string]any{
		"operation": "create",
		"source":    "parent",
	})
	if err != nil {
		t.Fatalf("Parse returned error: %v", err)
	}
	if got.Source != "parent" {
		t.Fatalf("Source = %q, want parent", got.Source)
	}
	if got.Target != "" {
		t.Fatalf("legacy Target = %q, want empty model-facing parse", got.Target)
	}
}

func TestWatchArgsFromToolArgsRejectsLegacyTargetAndSend(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]map[string]any{
		"target": {
			"operation": "create",
			"target":    "caller",
		},
		"send": {
			"operation": "create",
			"source":    "parent",
			"send":      map[string]any{"to": "dlg_old"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(args)
			requireInvalidRequest(t, err, name)
		})
	}
	t.Run("hub refusal order", func(t *testing.T) {
		_, err := ParseHubOrdinary(map[string]any{"target": "caller", "progress_interval_ms": "fast", "every": 1.5})
		requireInvalidRequest(t, err, "every")

		args := map[string]any{"target": "caller", "send": map[string]any{}, "every": -1}
		if _, err := ParseHubOrdinary(args); !errors.Is(err, errSendNotPublic) {
			t.Fatalf("expected send refusal before target or every bounds, got %v", err)
		}
		args["after_seconds"] = 60
		_, err = ParseHubOrdinary(args)
		requireInvalidRequest(t, err, "after_seconds")
	})
}

// Trigger fields only select what a newly created watch fires on.
func TestWatchArgsFromToolArgsRejectsTriggerFieldsOnNonCreateOperations(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]map[string]any{
		"list with events": {
			"operation": "list",
			"events":    []any{"communicate"},
		},
		"list with output_match": {
			"operation":    "list",
			"output_match": "ready",
		},
		"list with progress_interval_ms": {
			"operation":            "list",
			"progress_interval_ms": 5000,
		},
		"list with every": {
			"operation": "list",
			"every":     2,
		},
		"inspect with events": {
			"operation": "inspect",
			"watch_id":  "watch_x",
			"events":    []any{"communicate"},
		},
		"clear with event_filter": {
			"operation":    "clear",
			"watch_id":     "watch_x",
			"event_filter": map[string]any{"tool_name": "read_file"},
		},
		"clear with output_match": {
			"operation":    "clear",
			"watch_id":     "watch_x",
			"output_match": "ready",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(args)
			if err == nil {
				t.Fatal("Parse succeeded, want invalid_request")
			}
			if !strings.Contains(err.Error(), "invalid_request") {
				t.Fatalf("error = %v, want invalid_request", err)
			}
			for _, field := range []string{"events", "output_match", "progress_interval_ms", "every", "event_filter"} {
				if _, ok := args[field]; ok {
					if !strings.Contains(err.Error(), field) {
						t.Fatalf("error = %v, want it to name the supplied trigger field %q", err, field)
					}
				}
			}
			if !strings.Contains(err.Error(), "operation=\"create\"") {
				t.Fatalf("error = %v, want it to name operation=\"create\" as the valid alternative", err)
			}
		})
	}
}

// A non-create call serializing optional trigger fields as null doesn't arm a trigger.
func TestWatchArgsFromToolArgsTreatsNullTriggerFieldsAsOmitted(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]map[string]any{
		"list with null progress_interval_ms": {
			"operation":            "list",
			"progress_interval_ms": nil,
		},
		"list with null every": {
			"operation": "list",
			"every":     nil,
		},
		"inspect with both null": {
			"operation":            "inspect",
			"watch_id":             "watch_x",
			"progress_interval_ms": nil,
			"every":                nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, err := Parse(args)
			if err != nil {
				t.Fatalf("Parse rejected null trigger field: %v", err)
			}
			if a.ProgressIntervalMS != 0 || a.Every != 0 {
				t.Fatalf("null trigger field decoded nonzero: %+v", a)
			}
		})
	}
}

// TestWatchArgsFromToolArgsNormalizesNeutralTriggerShapes covers provider calls
// that materialize optional create-only fields on every operation. Neutral
// values do not arm a trigger and so must parse like absent fields; non-create
// operations still reject a meaningful trigger below.
func TestWatchArgsFromToolArgsNormalizesNeutralTriggerShapes(t *testing.T) {
	t.Parallel()
	operations := []struct {
		name string
		args map[string]any
	}{
		{"create", map[string]any{"operation": "create", "source": "parent"}},
		{"list", map[string]any{"operation": "list"}},
		{"inspect", map[string]any{"operation": "inspect", "watch_id": "watch_x"}},
		{"clear", map[string]any{"operation": "clear", "watch_id": "watch_x"}},
	}
	neutralValues := []struct {
		name  string
		field string
		value any
	}{
		{"null output_match", "output_match", nil},
		{"empty output_match", "output_match", ""},
		{"null events", "events", nil},
		{"empty events", "events", []any{}},
		{"null event_filter", "event_filter", nil},
		{"empty event_filter", "event_filter", map[string]any{}},
		{"null progress_interval_ms", "progress_interval_ms", nil},
		{"zero progress_interval_ms", "progress_interval_ms", 0},
		{"null every", "every", nil},
		{"zero every", "every", 0},
		{"default every", "every", 1},
	}
	for _, operation := range operations {
		for _, neutral := range neutralValues {
			t.Run(operation.name+"/"+neutral.name, func(t *testing.T) {
				t.Parallel()
				args := maps.Clone(operation.args)
				args[neutral.field] = neutral.value
				if _, err := Parse(args); err != nil {
					t.Fatalf("Parse(%#v): %v", args, err)
				}
			})
		}
	}
	t.Run("hub", func(t *testing.T) {
		got, err := ParseHubOrdinary(map[string]any{
			"note": "payload", "every": 1, "target": "", "events": []any{}, "output_match": "",
		})
		if err != nil || got.Note != "payload" || got.Every != 0 || len(got.Events) != 0 || got.OutputMatch != "" {
			t.Fatalf("neutral hub triggers: %+v, %v", got, err)
		}
	})
}

func TestWatchArgsFromToolArgsRejectsMeaningfulNonCreateFieldsWithRepairShape(t *testing.T) {
	t.Parallel()
	for _, operation := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"list", map[string]any{"operation": "list"}, `{"operation":"list"}`},
		{"inspect", map[string]any{"operation": "inspect", "watch_id": "watch_x"}, `{"operation":"inspect","watch_id":"watch_x"}`},
		{"clear", map[string]any{"operation": "clear", "watch_id": "watch_x"}, `{"operation":"clear","watch_id":"watch_x"}`},
	} {
		t.Run(operation.name, func(t *testing.T) {
			t.Parallel()
			args := maps.Clone(operation.args)
			args["output_match"] = "ready"
			args["progress_interval_ms"] = 5000
			args["events"] = []any{"communicate"}
			args["every"] = 2
			args["event_filter"] = map[string]any{"tool_name": "read_file"}
			_, err := Parse(args)
			if err == nil {
				t.Fatal("Parse succeeded, want invalid_request")
			}
			for _, want := range []string{
				`output_match="ready"`,
				"progress_interval_ms=5000",
				`events=["communicate"]`,
				"every=2",
				`event_filter={"tool_name":"read_file"}`,
				operation.want,
			} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want %q", err, want)
				}
			}
		})
	}
}

func TestWatchArgsFromToolArgsRequiresWatchIDWithActionableShape(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"inspect", "clear"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(map[string]any{"operation": operation})
			if err == nil || !strings.Contains(err.Error(), `"watch_id"`) {
				t.Fatalf("error = %v, want a repair shape that includes watch_id", err)
			}
		})
	}
}

func TestWatchArgsFromToolArgsCombinesMissingWatchIDAndMeaningfulTriggerDiagnostics(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"inspect", "clear"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(map[string]any{
				"operation":            operation,
				"output_match":         "ready",
				"progress_interval_ms": 5000,
				"events":               []any{"communicate"},
				"every":                2,
				"event_filter":         map[string]any{"tool_name": "read_file"},
			})
			if err == nil {
				t.Fatal("Parse succeeded, want invalid_request")
			}
			repair := fmt.Sprintf(`{"operation":%q,"watch_id":"watch_..."}`, operation)
			for _, want := range []string{
				"watch_id",
				`output_match="ready"`,
				"progress_interval_ms=5000",
				`events=["communicate"]`,
				"every=2",
				`event_filter={"tool_name":"read_file"}`,
				repair,
			} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want %q", err, want)
				}
			}
			if !strings.HasSuffix(err.Error(), repair) {
				t.Fatalf("error = %q, want it to end with repair %q", err, repair)
			}
		})
	}
}

// TestWatchArgsFromToolArgsAcceptsTriggerFieldsOnCreate pins the flip side of the
// rejection above: every trigger field stays valid on create, so the new guard
// cannot start rejecting legitimate installs.
func TestWatchArgsFromToolArgsAcceptsTriggerFieldsOnCreate(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]map[string]any{
		"events": {
			"operation": "create",
			"source":    "self",
			"events":    []any{"communicate"},
		},
		"output_match": {
			"operation":    "create",
			"source":       "job_x",
			"output_match": "ready",
		},
		"progress_interval_ms": {
			"operation":            "create",
			"source":               "job_x",
			"progress_interval_ms": 5000,
		},
		"every": {
			"operation": "create",
			"source":    "self",
			"events":    []any{"communicate"},
			"every":     2,
		},
		"event_filter": {
			"operation":    "create",
			"source":       "self",
			"events":       []any{"assistant.tool"},
			"event_filter": map[string]any{"tool_name": "read_file"},
		},
		"none (watch-all)": {
			"operation": "create",
			"source":    "parent",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(args); err != nil {
				t.Fatalf("Parse returned error: %v", err)
			}
		})
	}
}

func TestWatchIntArg(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    map[string]any
		want    int
		present bool
		wantErr bool
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}},
		{name: "float whole", args: map[string]any{"k": 4.0}, want: 4, present: true},
		{name: "native int", args: map[string]any{"k": 4}, want: 4, present: true},
		{name: "negative", args: map[string]any{"k": -2.0}, want: -2, present: true},
		{name: "fractional", args: map[string]any{"k": 1.5}, wantErr: true},
		{name: "nan", args: map[string]any{"k": math.NaN()}, wantErr: true},
		{name: "string", args: map[string]any{"k": "3"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, present, err := intArg(tt.args, "k")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want || present != tt.present {
				t.Fatalf("got (%d, %v), want (%d, %v)", got, present, tt.want, tt.present)
			}
		})
	}
}

// TestCovWatchEventFilterArg covers eventFilterArg.
func TestCovWatchEventFilterArg2(t *testing.T) {
	t.Parallel()
	// Not present — nil.
	f, err := eventFilterArg(map[string]any{})
	if err != nil || f != nil {
		t.Fatalf("not present: f=%v err=%v", f, err)
	}

	// Wrong type — error.
	f, err = eventFilterArg(map[string]any{"event_filter": "not-object"})
	if err == nil || f != nil {
		t.Fatalf("wrong type: %v", err)
	}

	// Non-string value — error.
	f, err = eventFilterArg(map[string]any{"event_filter": map[string]any{"tool_name": 123}})
	if err == nil || f != nil || !strings.Contains(err.Error(), "tool_name") {
		t.Fatalf("non-string: %v", err)
	}

	// Unknown field — error.
	f, err = eventFilterArg(map[string]any{"event_filter": map[string]any{"unknown": "val"}})
	if err == nil || f != nil || !strings.Contains(err.Error(), `"unknown"`) {
		t.Fatalf("unknown field: %v", err)
	}

	// Both empty — nil filter.
	f, err = eventFilterArg(map[string]any{"event_filter": map[string]any{"tool_name": "", "status": ""}})
	if err != nil || f != nil {
		t.Fatalf("both empty: f=%v err=%v", f, err)
	}

	// Valid filter with tool_name only.
	f, err = eventFilterArg(map[string]any{"event_filter": map[string]any{"tool_name": "exec_command"}})
	if err != nil {
		t.Fatalf("tool_name only: %v", err)
	}
	if f == nil || f.ToolName != "exec_command" {
		t.Fatalf("filter: %+v", f)
	}

	// Valid filter with status only.
	f, err = eventFilterArg(map[string]any{"event_filter": map[string]any{"status": "ok"}})
	if err != nil {
		t.Fatalf("status only: %v", err)
	}
	if f == nil || f.Status != "ok" {
		t.Fatalf("filter: %+v", f)
	}

	// Valid filter with both.
	f, err = eventFilterArg(map[string]any{"event_filter": map[string]any{"tool_name": "read_file", "status": "error"}})
	if err != nil {
		t.Fatalf("both: %v", err)
	}
	if f == nil || f.ToolName != "read_file" || f.Status != "error" {
		t.Fatalf("filter: %+v", f)
	}
}

// TestCovStringArrayArg covers stringArrayArg.
func TestCovStringArrayArg2(t *testing.T) {
	t.Parallel()
	// Not present — nil.
	arr, err := stringArrayArg(map[string]any{}, "events")
	if err != nil || arr != nil {
		t.Fatalf("not present: arr=%v err=%v", arr, err)
	}

	// Wrong type — error.
	arr, err = stringArrayArg(map[string]any{"events": "not-array"}, "events")
	if err == nil || arr != nil || !strings.Contains(err.Error(), "events") {
		t.Fatalf("wrong type: %v", err)
	}

	// Non-string element — error.
	arr, err = stringArrayArg(map[string]any{"events": []any{123}}, "events")
	if err == nil || arr != nil || !strings.Contains(err.Error(), "events") {
		t.Fatalf("non-string: %v", err)
	}

	// Valid.
	arr, err = stringArrayArg(map[string]any{"events": []any{"a", "b"}}, "events")
	if err != nil || !reflect.DeepEqual(arr, []string{"a", "b"}) {
		t.Fatalf("valid: arr=%v err=%v", arr, err)
	}
}

func TestCovWatchArgsFromToolArgs2(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args    map[string]any
		refusal error
	}{
		{map[string]any{}, nil},
		{map[string]any{"operation": "create", "target": "job_1"}, nil},
		{map[string]any{"operation": "create", "job_id": "job_1"}, nil},
		{map[string]any{"operation": "create", "source": "job_1", "send": map[string]any{}}, errSendNotPublic},
		{map[string]any{"operation": "create", "source": "job_1", "receiver_session_id": "x"}, errJobWatchDerivesReceiver},
		{map[string]any{"operation": "create", "source": "job_1", "receiver_delegate_id": "x"}, errJobWatchDerivesReceiver},
		{map[string]any{"operation": "create"}, nil},
		{map[string]any{"operation": "list", "source": "job_1"}, nil},
		{map[string]any{"operation": "list", "watch_id": "w1"}, nil},
		{map[string]any{"operation": "inspect"}, nil},
		{map[string]any{"operation": "clear"}, nil},
		{map[string]any{"operation": "delete", "watch_id": "w1"}, nil},
		{map[string]any{"operation": "create", "source": "*"}, nil},
	} {
		got, err := Parse(tc.args)
		if err == nil || !reflect.DeepEqual(got, Request{}) || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("Parse(%v) = %+v, %v", tc.args, got, err)
		}
		if tc.refusal != nil && !errors.Is(err, tc.refusal) {
			t.Fatalf("Parse(%v) error = %v, want %v", tc.args, err, tc.refusal)
		}
	}

	// Valid create.
	args, err := Parse(map[string]any{
		"operation":            "create",
		"source":               "job_1",
		"output_match":         "ready",
		"progress_interval_ms": 5000,
		"events":               []any{"communicate"},
		"event_filter":         map[string]any{"tool_name": "communicate", "status": "ok"},
		"every":                2,
	})
	if err != nil {
		t.Fatalf("valid create: %v", err)
	}
	if args.Operation != "create" || args.Source != "job_1" || args.OutputMatch != "ready" {
		t.Fatalf("args mismatch: %+v", args)
	}
	if args.ProgressIntervalMS != 5000 {
		t.Fatalf("progress interval = %d, want 5000", args.ProgressIntervalMS)
	}
	if args.Every != 2 {
		t.Fatalf("every = %d, want 2", args.Every)
	}
	if !reflect.DeepEqual(args.Events, []string{"communicate"}) || args.EventFilter == nil || args.EventFilter.ToolName != "communicate" || args.EventFilter.Status != "ok" {
		t.Fatalf("event arguments mismatch: %+v", args)
	}

	// Valid list.
	args, err = Parse(map[string]any{"operation": "list"})
	if err != nil {
		t.Fatalf("valid list: %v", err)
	}
	if args.Operation != "list" {
		t.Fatalf("operation = %q, want list", args.Operation)
	}

	// Valid inspect.
	args, err = Parse(map[string]any{"operation": "inspect", "watch_id": "w_123"})
	if err != nil {
		t.Fatalf("valid inspect: %v", err)
	}
	if args.WatchID != "w_123" {
		t.Fatalf("watch_id = %q, want w_123", args.WatchID)
	}
}

func requireInvalidRequest(t *testing.T, err error, fields ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("invalid watch request accepted")
	}
	code, detail, _ := strings.Cut(err.Error(), ":")
	if code != "invalid_request" {
		t.Fatalf("error code = %q, want invalid_request", code)
	}
	for _, field := range fields {
		if !strings.Contains(detail, field) {
			t.Errorf("missing %q in %v", field, err)
		}
	}
}

// validateWatchSendDeliveryTarget rejects the non-delegate delivery targets
// before any store read: a missing delegate handle is a target_not_found, and
// the other rejections are not.
func TestS1Cov_validateWatchSendDeliveryTarget_EarlyArms(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		target       string
		wantErr      bool
		wantNotFound bool
	}{
		{"empty", "", true, false},
		{"caller_alias", Caller, false, false},
		{"watched_alias", Watched, true, false},
		{"main", "main", true, true},
		{"star", "*", true, true},
		{"job_handle", "job_abc", true, false},
		{"non_delegate_token", "something", true, true},
		{"unknown_delegate", "dlg_ghost", true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWatchSendDeliveryTarget(tc.target)
			if (err != nil) != tc.wantErr {
				t.Fatalf("target %q: err = %v, want error %v", tc.target, err, tc.wantErr)
			}
			if errors.Is(err, ErrTargetNotFound) != tc.wantNotFound {
				t.Fatalf("target %q: not-found = %v, want %v", tc.target, !tc.wantNotFound, tc.wantNotFound)
			}
		})
	}
}

func TestWatchArgsIsOutputMatchOnly(t *testing.T) {
	t.Parallel()
	t.Run("output_match only", func(t *testing.T) {
		if !watchArgsIsOutputMatchOnly(Request{OutputMatch: "ERROR"}) {
			t.Fatalf("expected true for output_match only")
		}
	})
	t.Run("with events", func(t *testing.T) {
		if watchArgsIsOutputMatchOnly(Request{OutputMatch: "ERROR", Events: []string{"job.notification"}}) {
			t.Fatalf("expected false with events")
		}
	})
	t.Run("with every", func(t *testing.T) {
		if watchArgsIsOutputMatchOnly(Request{OutputMatch: "ERROR", Every: 3}) {
			t.Fatalf("expected false with every")
		}
	})
	t.Run("with progress", func(t *testing.T) {
		if watchArgsIsOutputMatchOnly(Request{OutputMatch: "ERROR", ProgressIntervalMS: 1000}) {
			t.Fatalf("expected false with progress")
		}
	})
	t.Run("no output_match", func(t *testing.T) {
		if watchArgsIsOutputMatchOnly(Request{}) {
			t.Fatalf("expected false for no output_match")
		}
	})
}

func TestWatchArgsIsProgressOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args Request
		want bool
	}{
		{name: "progress only", args: Request{ProgressIntervalMS: 1000}, want: true},
		{name: "progress with note", args: Request{ProgressIntervalMS: 1000, Note: "check"}, want: true},
		{name: "with output_match", args: Request{ProgressIntervalMS: 1000, OutputMatch: "ready"}, want: false},
		{name: "with events", args: Request{ProgressIntervalMS: 1000, Events: []string{"job.notification"}}, want: false},
		{name: "with every", args: Request{ProgressIntervalMS: 1000, Every: 2}, want: false},
		{name: "with event_filter", args: Request{ProgressIntervalMS: 1000, EventFilter: &EventFilter{ToolName: "read_file"}}, want: false},
		{name: "with after_seconds", args: Request{ProgressIntervalMS: 1000, AfterSeconds: 60}, want: false},
		{name: "with repeat_seconds", args: Request{ProgressIntervalMS: 1000, RepeatSeconds: 60}, want: false},
		{name: "zero progress", args: Request{}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := watchArgsIsProgressOnly(tc.args); got != tc.want {
				t.Fatalf("watchArgsIsProgressOnly(%+v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func TestValidateWatchEventArgs(t *testing.T) {
	t.Parallel()
	t.Run("valid wildcard", func(t *testing.T) {
		if err := ValidateEvents(Request{Events: []string{"*"}}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("assistant.message rejected", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"assistant.message"}})
		requireInvalidRequest(t, err, "assistant.message")
	})
	t.Run("unknown event", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"unknown.event"}})
		requireInvalidRequest(t, err, "unknown.event")
	})
	t.Run("every with zero events", func(t *testing.T) {
		err := ValidateEvents(Request{Every: 3})
		requireInvalidRequest(t, err, "every", "events")
	})
	t.Run("every with multiple events", func(t *testing.T) {
		err := ValidateEvents(Request{Every: 3, Events: []string{"job.notification", "communicate"}})
		requireInvalidRequest(t, err, "every", "events")
	})
	t.Run("every with wildcard", func(t *testing.T) {
		err := ValidateEvents(Request{Every: 3, Events: []string{"*"}})
		requireInvalidRequest(t, err, "every", `"*"`)
	})
	t.Run("event_filter without events", func(t *testing.T) {
		err := ValidateEvents(Request{EventFilter: &EventFilter{}})
		requireInvalidRequest(t, err, "event_filter", "events", "assistant.tool")
	})
	t.Run("event_filter with wrong event", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"job.notification"}, EventFilter: &EventFilter{}})
		if err == nil {
			t.Fatalf("expected error for event_filter with non-assistant.tool event")
		}
	})
	t.Run("event_filter with communicate", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"communicate"}, EventFilter: &EventFilter{}})
		requireInvalidRequest(t, err, "event_filter", `source="parent"`, `["communicate"]`)
	})
	t.Run("event_filter invalid status", func(t *testing.T) {
		err := ValidateEvents(Request{Events: []string{"assistant.tool"}, EventFilter: &EventFilter{Status: "invalid"}})
		requireInvalidRequest(t, err, "event_filter.status", `"ok"`, `"error"`)
	})
	t.Run("event_filter valid status ok", func(t *testing.T) {
		if err := ValidateEvents(Request{Events: []string{"assistant.tool"}, EventFilter: &EventFilter{Status: "ok"}}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("event_filter valid status error", func(t *testing.T) {
		if err := ValidateEvents(Request{Events: []string{"assistant.tool"}, EventFilter: &EventFilter{Status: "error"}}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("event_filter empty status", func(t *testing.T) {
		if err := ValidateEvents(Request{Events: []string{"assistant.tool"}, EventFilter: &EventFilter{}}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestValidateWatchTriggerShape(t *testing.T) {
	t.Parallel()
	t.Run("progress with session events", func(t *testing.T) {
		err := ValidateTrigger(Request{ProgressIntervalMS: 1000, Events: []string{"job.notification"}, Target: Caller})
		requireInvalidRequest(t, err, "events", "progress_interval_ms")
	})
	t.Run("progress with job target ok", func(t *testing.T) {
		if err := ValidateTrigger(Request{ProgressIntervalMS: 1000, Events: []string{"job.notification"}, Target: "job_123"}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("no progress no error", func(t *testing.T) {
		if err := ValidateTrigger(Request{}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestCovWatchArgsHasCondition(t *testing.T) {
	t.Parallel()
	// No condition → false.
	if HasCondition(Request{}) {
		t.Fatal("empty args should not have condition")
	}

	// OutputMatch → true.
	if !HasCondition(Request{OutputMatch: "READY"}) {
		t.Fatal("output_match should be a condition")
	}

	// ProgressIntervalMS → true.
	if !HasCondition(Request{ProgressIntervalMS: 1000}) {
		t.Fatal("progress_interval_ms should be a condition")
	}

	// Events → true.
	if !HasCondition(Request{Events: []string{"assistant.tool"}}) {
		t.Fatal("events should be a condition")
	}

	// Receiver session target → true (target must be a session target).
	if !HasCondition(Request{ReceiverSessionID: "sess1", Target: "caller"}) {
		t.Fatal("receiver session target should be a condition")
	}
}

func TestCovNormalizeWatchArgs(t *testing.T) {
	t.Parallel()
	// Negative progress → error.
	err := Normalize(&Request{ProgressIntervalMS: -1})
	requireInvalidRequest(t, err, "progress_interval_ms")

	// Below minimum → clamped.
	a := Request{ProgressIntervalMS: 100}
	if err := Normalize(&a); err != nil {
		t.Fatalf("below-minimum normalization: %v", err)
	}
	if a.ProgressIntervalMS != MinProgressIntervalMS {
		t.Fatalf("clamped to min = %d, want %d", a.ProgressIntervalMS, MinProgressIntervalMS)
	}

	// Above maximum → clamped.
	a = Request{ProgressIntervalMS: maxProgressIntervalMS + 100}
	if err := Normalize(&a); err != nil {
		t.Fatalf("above-maximum normalization: %v", err)
	}
	if a.ProgressIntervalMS != maxProgressIntervalMS {
		t.Fatalf("clamped to max = %d, want %d", a.ProgressIntervalMS, maxProgressIntervalMS)
	}

	// Every:1 → 0.
	a = Request{Every: 1}
	if err := Normalize(&a); err != nil {
		t.Fatalf("every normalization: %v", err)
	}
	if a.Every != 0 {
		t.Fatalf("Every:1 should normalize to 0, got %d", a.Every)
	}

	// EventFilter with whitespace → trimmed and lowercased, empty → nil.
	a = Request{EventFilter: &EventFilter{ToolName: "  read_file  ", Status: "  OK  "}}
	if err := Normalize(&a); err != nil {
		t.Fatalf("filter normalization: %v", err)
	}
	if a.EventFilter.ToolName != "read_file" || a.EventFilter.Status != "ok" {
		t.Fatalf("filter not trimmed: %+v", a.EventFilter)
	}

	// EventFilter both empty after trim → nil.
	a = Request{EventFilter: &EventFilter{ToolName: "  ", Status: ""}}
	if err := Normalize(&a); err != nil {
		t.Fatalf("empty-filter normalization: %v", err)
	}
	if a.EventFilter != nil {
		t.Fatalf("empty filter should be nil: %+v", a.EventFilter)
	}

	// Nil EventFilter → stays nil.
	a = Request{}
	if err := Normalize(&a); err != nil {
		t.Fatalf("empty normalization: %v", err)
	}
	if a.EventFilter != nil {
		t.Fatal("nil filter should stay nil")
	}
}

func TestCovCloneWatchSendArgs(t *testing.T) {
	t.Parallel()
	// Nil → nil.
	if got := CloneSend(nil); got != nil {
		t.Fatal("nil should return nil")
	}

	orig := &Send{To: "caller"}
	clone := CloneSend(orig)
	if clone.To != "caller" {
		t.Fatalf("clone = %+v", clone)
	}
	clone.To = "modified"
	if orig.To == "modified" {
		t.Fatal("clone should be independent")
	}
}

func TestResolveSendTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		target       string
		watchedJobID string
		want         string
		wantErr      bool
	}{
		{name: "non-watched alias returned as-is", target: "caller", watchedJobID: "job_1", want: "caller"},
		{name: "watched alias resolves to job", target: Watched, watchedJobID: "job_42", want: "job_42"},
		{name: "watched alias with empty jobID errors", target: Watched, watchedJobID: "", wantErr: true},
		{name: "watched alias with session target errors", target: Watched, watchedJobID: Caller, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveSendTarget(tc.target, tc.watchedJobID)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "watched_unresolved") {
					t.Fatalf("ResolveSendTarget(%q, %q) = (%q, %v), want watched_unresolved error", tc.target, tc.watchedJobID, got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("ResolveSendTarget(%q, %q) = (%q, %v), want (%q, nil)", tc.target, tc.watchedJobID, got, err, tc.want)
			}
		})
	}
}
