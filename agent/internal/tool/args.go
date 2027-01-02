package tool

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Decoders that return an error reject values of the wrong type. The others
// treat them as absent. Each tool chooses which behavior its arguments need.

// StringArg returns args[key] as a string, or "" when absent or not a string.
func StringArg(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

// OptionalIntArg truncates a decoded JSON number. Unlike IntArg it ignores
// native ints, and unlike OptionalWholeIntArg it accepts negative fractions.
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

// MinimalExampleQuestionsArray returns a minimal valid example for ask_user error messages.
func MinimalExampleQuestionsArray() string {
	minimalExample := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which option?",
				"options": []any{
					map[string]any{"label": "Option A", "description": "First choice"},
					map[string]any{"label": "Option B", "description": "Second choice"},
				},
			},
		},
	}
	exBytes, _ := json.MarshalIndent(minimalExample, "", "  ")
	return string(exBytes)
}

// NormalizeAskUserArgs normalizes ask_user arguments by wrapping the shorthand
// form (question + options) into the canonical batch form (questions array).
// When questions is absent but question + options are present (plus optional
// why, if_unanswered, multi_select, header), wraps them into a one-element
// questions array. Preserves any non-shorthand keys (such as intent). Returns
// normalized args or an error if the shape is invalid.
func NormalizeAskUserArgs(args map[string]any) (map[string]any, error) {
	_, hasQuestions := args["questions"]
	question, hasQuestion := args["question"]
	options, hasOptions := args["options"]

	// Case 1: questions present, question/options absent → use as-is (batch form)
	if hasQuestions && !hasQuestion && !hasOptions {
		return args, nil
	}

	// Case 2: question + options present, questions absent → wrap into batch form
	if !hasQuestions && hasQuestion && hasOptions {
		// Collect optional fields
		wrapped := map[string]any{
			"question": question,
			"options":  options,
		}
		if why, ok := args["why"].(string); ok && why != "" {
			wrapped["why"] = why
		}
		if ifUnanswered, ok := args["if_unanswered"].(string); ok && ifUnanswered != "" {
			wrapped["if_unanswered"] = ifUnanswered
		}
		if multiSelect, ok := args["multi_select"].(bool); ok && multiSelect {
			wrapped["multi_select"] = multiSelect
		}
		if header, ok := args["header"].(string); ok && header != "" {
			wrapped["header"] = header
		}

		// Create normalized args with wrapped questions, preserving non-shorthand keys.
		out := make(map[string]any, len(args))
		for k, v := range args {
			if k != "question" && k != "options" && k != "why" && k != "if_unanswered" &&
				k != "multi_select" && k != "header" {
				out[k] = v
			}
		}
		out["questions"] = []any{wrapped}
		return out, nil
	}

	// Case 3: distinguish sub-cases within invalid shapes
	example := MinimalExampleQuestionsArray()

	// Sub-case 3a: both questions and question/options present
	if hasQuestions && hasQuestion {
		errorMsg := "ask_user: both 'questions' and 'question'/'options' given — supply exactly one form. Minimal example:\n" + example
		return nil, errors.New(errorMsg)
	}

	// Sub-case 3b: question present but options missing (shorthand attempted but incomplete)
	if hasQuestion && !hasOptions {
		errorMsg := "ask_user: 'options' is required when using the 'question' shorthand. Minimal example:\n" + example
		return nil, errors.New(errorMsg)
	}

	// Sub-case 3c: neither questions nor question+options present
	errorMsg := "ask_user: 'questions' is required (or use the 'question'+'options' shorthand for a single question). Minimal example:\n" + example
	return nil, errors.New(errorMsg)
}
