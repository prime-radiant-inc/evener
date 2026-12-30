package watch

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"strings"
	"testing"
)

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
