package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
)

// intArg reads an integer job_watch argument strictly: absent or null is
// (0, false, nil); an int or an integral, finite float64 is its value; anything
// else (a string, 1.5, NaN) is invalid_request naming the field. Providers hand
// numbers over as float64, so silently truncating would hide a model error.
// tool.OptionalWholeIntArg cannot stand in for it: that helper rejects negative
// values and native ints, and this one hands every integer to
// Normalize, which owns the per-field bounds.
// The only numeric bound here is what int can hold; a field with a documented
// maximum (the timer seconds) enforces it in Normalize instead.
func intArg(args map[string]any, key string) (int, bool, error) {
	// float64 cannot represent math.MaxInt exactly - it rounds up to 2^63 - so
	// the upper bound is exclusive, which keeps every float64 that reaches the
	// int conversion below in range. math.MinInt is exactly representable and
	// stays inclusive.
	const aboveMaxInt = float64(math.MaxInt) + 1
	raw, present := args[key]
	if !present || raw == nil {
		return 0, false, nil
	}
	switch v := raw.(type) {
	case int:
		return v, true, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) || v >= aboveMaxInt || v < math.MinInt {
			return 0, false, fmt.Errorf("invalid_request: %s must be an integer", key)
		}
		return int(v), true, nil
	default:
		return 0, false, fmt.Errorf("invalid_request: %s must be an integer", key)
	}
}

// job_watch derives its receiver from the watcher session, so an explicit
// receiver argument is refused instead of silently ignored. Prevalidation
// surfaces the same refusals before generic repair can drop the keys.
var (
	errSendNotPublic           = errors.New("invalid_request: job_watch delivers to the watcher automatically; send is not a public argument")
	errJobWatchDerivesReceiver = errors.New("invalid_request: job_watch derives its receiver from the watcher session")
)

// RefuseReceiverArgs surfaces the handler's receiver refusals before
// generic repair can drop the keys: healing an aliased source must not turn
// a call that names its own receiver into a watch that silently delivers to
// the caller instead of the intended observer. Neutral values (null send,
// blank receiver_*) are treated as omitted, matching the hub handler's
// reading of the same fields.
func RefuseReceiverArgs(args map[string]any) error {
	if v, ok := args["send"]; ok && v != nil {
		return errSendNotPublic
	}
	for _, key := range []string{"receiver_session_id", "receiver_delegate_id"} {
		if v, ok := args[key]; ok && !emptyStringArgument(v) {
			return errJobWatchDerivesReceiver
		}
	}
	return nil
}

func Parse(args map[string]any) (Request, error) {
	operation := strings.TrimSpace(tool.StringArg(args, "operation"))
	if operation == "" {
		return Request{}, errors.New("invalid_request: operation is required")
	}
	if _, ok := args["target"]; ok {
		return Request{}, errors.New("invalid_request: job_watch uses source, not target or job_id")
	}
	if _, ok := args["job_id"]; ok {
		return Request{}, errors.New("invalid_request: job_watch uses source, not target or job_id")
	}
	if err := RefuseReceiverArgs(args); err != nil {
		return Request{}, err
	}
	// A present non-string source is rejected rather than coerced: empty is not a
	// neutral source, since a create that names none and asks for a timer
	// becomes a self timer, so coercion would build a watch on something other
	// than what was asked for.
	source, err := tool.OptionalStringArg(args, "source")
	if err != nil {
		return Request{}, err
	}
	a := Request{
		Operation:   operation,
		WatchID:     strings.TrimSpace(tool.StringArg(args, "watch_id")),
		Source:      strings.TrimSpace(source),
		OutputMatch: tool.StringArg(args, "output_match"),
	}
	for _, field := range []struct {
		key string
		dst *int
	}{
		{"progress_interval_ms", &a.ProgressIntervalMS},
		{"every", &a.Every},
		{"after_seconds", &a.AfterSeconds},
		{"repeat_seconds", &a.RepeatSeconds},
	} {
		n, ok, err := intArg(args, field.key)
		if err != nil {
			return Request{}, err
		}
		if ok {
			*field.dst = n
		}
	}
	a.Note = tool.StringArg(args, "note")
	events, err := stringArrayArg(args, "events")
	if err != nil {
		return Request{}, err
	}
	a.Events = events
	eventFilter, err := eventFilterArg(args)
	if err != nil {
		return Request{}, err
	}
	a.EventFilter = eventFilter
	normalizeWatchArgsForOperation(&a)
	if a.Operation == "create" && a.Source == "" && IsTimer(a) {
		a.Source = "self"
	}
	missingWatchID := false
	switch a.Operation {
	case "create":
		if a.Source == "" {
			return Request{}, errors.New("invalid_request: source is required")
		}
	case "list":
		if a.Source != "" || a.WatchID != "" {
			return Request{}, errors.New("invalid_request: list requires no source or watch_id")
		}
	case "inspect", "clear":
		if a.WatchID == "" {
			missingWatchID = true
		}
	default:
		return Request{}, fmt.Errorf("invalid_request: unsupported operation %q", a.Operation)
	}
	if err := rejectWatchTriggerFieldsOnNonCreate(args, a); err != nil {
		return Request{}, err
	}
	if missingWatchID {
		return Request{}, fmt.Errorf("invalid_request: watch_id is required for operation=%q; use %s", a.Operation, watchOperationRepairShape(a))
	}
	if a.Source == "*" {
		return Request{}, errors.New("invalid_request: wildcard watch target is not supported in v1")
	}
	return a, nil
}

// normalizeWatchArgsForOperation erases only the exact neutral trigger values
// providers commonly materialize on inspection operations. The raw values stay
// in the tool call record for diagnostics; meaningful values are rejected below.
func normalizeWatchArgsForOperation(a *Request) {
	if a.Operation == "create" {
		return
	}
	if len(a.Events) == 0 {
		a.Events = nil
	}
	if a.Every == 0 || a.Every == 1 {
		a.Every = 0
	}
}

// watchTriggerFieldNames lists the create-only arguments in the DefJobWatch
// property order: the fields that select what a created watch fires on, plus
// note, which is the watch's payload rather than a trigger. They are meaningful
// only for operation="create"; list/inspect/clear take only watch_id, so one of
// these beside them was previously parsed and then silently ignored.
var watchTriggerFieldNames = []string{"output_match", "progress_interval_ms", "events", "every", "event_filter", "after_seconds", "repeat_seconds", "note"}

// rejectWatchTriggerFieldsOnNonCreate returns an invalid_request naming every
// trigger field the call actually supplied alongside a non-create operation.
// Omitting all of them stays valid: create on a granted cross-session source
// (parent) watches all bounded public events, and list/inspect/clear need none.
// Null, empty, and default values count as omitted. This is deliberately
// operation-aware: create keeps its full trigger vocabulary, while list,
// inspect, and clear tolerate provider-materialized optional fields without
// accepting a real trigger outside create.
func rejectWatchTriggerFieldsOnNonCreate(args map[string]any, a Request) error {
	if a.Operation == "create" {
		return nil
	}
	var supplied []string
	for _, name := range watchTriggerFieldNames {
		value, ok := args[name]
		if !ok || triggerArgumentIsNeutral(name, value, a) {
			continue
		}
		supplied = append(supplied, formatWatchTriggerArgument(name, value))
	}
	if len(supplied) == 0 {
		return nil
	}
	missingWatchID := (a.Operation == "inspect" || a.Operation == "clear") && a.WatchID == ""
	missing := ""
	if missingWatchID {
		missing = fmt.Sprintf("watch_id is required for operation=%q; ", a.Operation)
	}
	return fmt.Errorf(
		"invalid_request: %strigger fields apply only to operation=\"create\"; received %s with operation=%q — set operation=\"create\" to arm a watch, or remove those fields and use %s",
		missing, strings.Join(supplied, ", "), a.Operation, watchOperationRepairShape(a),
	)
}

func triggerArgumentIsNeutral(name string, value any, a Request) bool {
	if value == nil {
		return true
	}
	switch name {
	case "output_match":
		_, ok := value.(string)
		return ok && a.OutputMatch == ""
	case "events":
		return len(a.Events) == 0
	case "event_filter":
		return a.EventFilter == nil
	case "progress_interval_ms":
		return a.ProgressIntervalMS == 0 && watchIntegerValue(value) == 0
	case "every":
		return (a.Every == 0 || a.Every == 1) && (watchIntegerValue(value) == 0 || watchIntegerValue(value) == 1)
	case "after_seconds":
		return a.AfterSeconds == 0 && watchIntegerValue(value) == 0
	case "repeat_seconds":
		return a.RepeatSeconds == 0 && watchIntegerValue(value) == 0
	case "note":
		s, ok := value.(string)
		return ok && s == ""
	default:
		return false
	}
}

func watchIntegerValue(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case float64:
		return int(v)
	default:
		return -1
	}
}

func formatWatchTriggerArgument(name string, value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%s=%#v", name, value)
	}
	return fmt.Sprintf("%s=%s", name, encoded)
}

func watchOperationRepairShape(a Request) string {
	switch a.Operation {
	case "list":
		return `{"operation":"list"}`
	case "inspect", "clear":
		watchID := a.WatchID
		if watchID == "" {
			watchID = "watch_..."
		}
		return fmt.Sprintf(`{"operation":%q,"watch_id":%q}`, a.Operation, watchID)
	default:
		return fmt.Sprintf(`{"operation":%q}`, a.Operation)
	}
}

func eventFilterArg(args map[string]any) (*EventFilter, error) {
	raw, ok := args["event_filter"]
	if !ok || raw == nil {
		return nil, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("event_filter must be an object")
	}
	var filter EventFilter
	for key, value := range values {
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("invalid_request: event_filter.%s must be a string", key)
		}
		switch key {
		case "tool_name":
			filter.ToolName = strings.TrimSpace(s)
		case "status":
			filter.Status = strings.TrimSpace(s)
		default:
			return nil, fmt.Errorf("invalid_request: unknown event_filter field %q", key)
		}
	}
	if filter.ToolName == "" && filter.Status == "" {
		return nil, nil
	}
	return &filter, nil
}
func stringArrayArg(args map[string]any, key string) ([]string, error) {
	if args[key] == nil {
		return nil, nil
	}
	return tool.StringListArg(args, key, func(s string) (string, error) { return s, nil })
}

// emptyStringArgument reports a value that reads as omitted: null or the empty
// string.
func emptyStringArgument(value any) bool {
	if value == nil {
		return true
	}
	s, ok := value.(string)
	return ok && s == ""
}

// ParseHubOrdinary accepts note and every alongside a hub watch. Malformed
// fields take precedence over inapplicable arguments, which are refused in
// key order before Normalize applies bounds. Neutral triggers count as absent.
func ParseHubOrdinary(args map[string]any) (Request, error) {
	a := Request{Note: tool.StringArg(args, "note")}
	for _, field := range []struct {
		key string
		dst *int
	}{
		{"every", &a.Every},
		{"progress_interval_ms", &a.ProgressIntervalMS},
		{"after_seconds", &a.AfterSeconds},
		{"repeat_seconds", &a.RepeatSeconds},
	} {
		n, ok, err := intArg(args, field.key)
		if err != nil {
			return Request{}, err
		}
		if ok {
			*field.dst = n
		}
	}
	a.OutputMatch = tool.StringArg(args, "output_match")
	events, err := stringArrayArg(args, "events")
	if err != nil {
		return Request{}, err
	}
	a.Events = events
	a.EventFilter, err = eventFilterArg(args)
	if err != nil {
		return Request{}, err
	}
	for _, key := range slices.Sorted(maps.Keys(args)) {
		value := args[key]
		switch key {
		case "operation", "hub", "intent", "note", "every":
			// Parsed above or handled by the hub caller.
		case "events", "output_match", "progress_interval_ms", "after_seconds", "repeat_seconds", "event_filter":
			if !triggerArgumentIsNeutral(key, value, a) {
				return Request{}, inapplicableHubWatchArgumentError(key)
			}
		case "source":
			if !emptyStringArgument(value) {
				return Request{}, errors.New("invalid_request: a hub watch names its target in the hub object's ref, not in source")
			}
		case "watch_id":
			if !emptyStringArgument(value) {
				return Request{}, errors.New("invalid_request: a hub watch create mints its own watch_id; list, inspect and clear take watch_id without the hub argument")
			}
		case "target":
			if !emptyStringArgument(value) {
				return Request{}, errors.New("invalid_request: a hub watch names its target in the hub object's ref, not in target")
			}
		case "send":
			if value != nil {
				return Request{}, errSendNotPublic
			}
		case "receiver_session_id", "receiver_delegate_id":
			if !emptyStringArgument(value) {
				return Request{}, fmt.Errorf("invalid_request: %s is derived from the watcher session and cannot be set on a hub watch", key)
			}
		default:
			return Request{}, fmt.Errorf("invalid_request: %q is not a job_watch argument", key)
		}
	}
	if err := Normalize(&a); err != nil {
		return Request{}, err
	}
	return a, nil
}

// inapplicableHubWatchArgumentError names one ordinary trigger argument that
// has no meaning for a watch whose subject is a session, with the reason it
// cannot apply.
func inapplicableHubWatchArgumentError(key string) error {
	switch key {
	case "events":
		return errors.New(`invalid_request: a hub watch selects its event kinds inside the hub object (hub={"ref":...,"events":["status","question","approval","communicate"]}), not in the top-level events argument`)
	case "output_match":
		return errors.New("invalid_request: output_match scans a concrete job's retained output, and a hub watch observes a session, which has no output stream; select events or completion inside the hub object")
	case "progress_interval_ms":
		return errors.New("invalid_request: progress_interval_ms paces periodic progress on a concrete job's output, and a hub watch observes a session, which has no output stream")
	case "after_seconds", "repeat_seconds":
		return fmt.Errorf("invalid_request: %s arms a timer on source self, and a hub watch's source is the watched session named by the hub object's ref", key)
	case "event_filter":
		return errors.New("invalid_request: event_filter narrows assistant.tool events by tool_name and ok/error status, and hub observations are status, question, approval and communicate events, which carry neither")
	}
	return fmt.Errorf("invalid_request: %s cannot apply to a hub watch", key)
}
