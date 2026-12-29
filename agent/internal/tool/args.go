package tool

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Decoders for model-supplied tool arguments, shared by every tool handler.
// This file imports only the standard library and holds no state.
// The optional*Arg helpers are strict: a present value of the wrong shape is
// rejected as invalid_request. StringArg, OptionalIntArg, BoolArg and IntArg
// are lenient: a value of the wrong shape reads as absent.

// StringArg returns args[key] as a string, or "" when absent or not a string.
func StringArg(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

// OptionalIntArg extracts an optional integer pointer from tool arguments.
func OptionalIntArg(args map[string]any, key string) *int {
	v, ok := args[key]
	if !ok {
		return nil
	}
	if n, ok := v.(float64); ok {
		ni := int(n)
		return &ni
	}
	return nil
}

// OptionalStringArg extracts an optional string argument, rejecting a
// present-but-wrong-type value rather than silently ignoring it.
func OptionalStringArg(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("invalid_request: %s must be a string, got %T", key, v)
	}
	return s, nil
}

// OptionalBoolArg extracts an optional boolean argument, rejecting a
// present-but-wrong-type value rather than silently ignoring it.
func OptionalBoolArg(args map[string]any, key string) (*bool, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return nil, nil
	}
	b, ok := v.(bool)
	if !ok {
		return nil, fmt.Errorf("invalid_request: %s must be a boolean, got %T", key, v)
	}
	return &b, nil
}

// OptionalWholeIntArg extracts an optional non-negative integer argument,
// rejecting a fractional, negative, out-of-range, or wrong-typed value with
// invalid_request rather than silently reshaping or ignoring it.
func OptionalWholeIntArg(args map[string]any, key string) (*int, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return nil, nil
	}
	n, ok := v.(float64)
	if !ok {
		return nil, fmt.Errorf("invalid_request: %s must be a whole number, got %T", key, v)
	}
	if n != math.Trunc(n) || n < 0 || n >= math.MaxInt {
		return nil, fmt.Errorf("invalid_request: %s must be a non-negative whole number, got %v", key, n)
	}
	i := int(n)
	return &i, nil
}

// OptionalTimeArg extracts an optional RFC3339 timestamp from tool arguments.
func OptionalTimeArg(args map[string]any, key string) (*time.Time, error) {
	raw, err := OptionalStringArg(args, key)
	if err != nil {
		return nil, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	// RFC3339Nano also accepts a plain RFC3339 timestamp, so this admits both
	// whole-second and fractional-second bounds.
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, fmt.Errorf("invalid_request: %s must be an RFC3339 timestamp: %w", key, err)
	}
	return &t, nil
}

// BoolArg returns args[key] as a boolean, or false when absent or not a
// boolean.
func BoolArg(args map[string]any, key string) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return false
}

// IntArg returns args[key] as an integer and whether it was present. A decoded
// JSON number or a native int both read as present, with a fractional number
// truncated; any other shape reads as absent.
func IntArg(args map[string]any, key string) (int, bool) {
	switch v := args[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	default:
		return 0, false
	}
}

// StringListArg decodes an optional array-of-strings argument, converting each
// element with parse. Absent is (nil, nil); a present value that is not an
// array of strings, including null, is an error, as is any element parse
// rejects.
func StringListArg[T any](args map[string]any, key string, parse func(string) (T, error)) ([]T, error) {
	raw, ok := args[key]
	if !ok {
		return nil, nil
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array", key)
	}
	out := make([]T, 0, len(values))
	for _, value := range values {
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("%s values must be strings", key)
		}
		item, err := parse(s)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}
