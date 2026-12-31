package shelltool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
)

type ctxNestedShellTimeoutMSKey struct{}

func WithNestedTimeoutMS(ctx context.Context, ms int) context.Context {
	return context.WithValue(ctx, ctxNestedShellTimeoutMSKey{}, ms)
}

func nestedShellTimeoutMSFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	ms, ok := ctx.Value(ctxNestedShellTimeoutMSKey{}).(int)
	return ms, ok && ms > 0
}

// PrepareNestedArgs validates an optional nested timeout_ms
// argument on tools.shell and translates it to max_runtime_ms in the JSON
// arguments handed to PreToolUse hooks so hooks can observe and cap the
// effective command runtime.
func PrepareNestedArgs(argsMap map[string]any, rawArgs json.RawMessage, maxTimeoutMS int) (map[string]any, json.RawMessage, error) {
	if argsMap == nil {
		return nil, rawArgs, nil
	}
	rawVal, exists := argsMap["timeout_ms"]
	if !exists || rawVal == nil {
		return argsMap, rawArgs, nil
	}
	f, ok := rawVal.(float64)
	if !ok || f < 1 || f > float64(maxTimeoutMS) || f != float64(int(f)) {
		return nil, rawArgs, fmt.Errorf("timeout_ms must be an integer between 1 and %d", maxTimeoutMS)
	}
	if mode, _ := argsMap["mode"].(string); Mode(mode) == Detached {
		return nil, rawArgs, errDetachedShellTimeout
	}
	cleaned := maps.Clone(argsMap)
	delete(cleaned, "timeout_ms")
	// Preserve an existing tighter max_runtime_ms if both were supplied.
	effective := int(f)
	if existing, ok := cleaned["max_runtime_ms"]; ok && existing != nil {
		ef, ok := existing.(float64)
		if !ok || ef < 0 || ef > float64(maxTimeoutMS) || ef != float64(int(ef)) {
			return nil, rawArgs, fmt.Errorf("max_runtime_ms must be an integer between 0 and %d", maxTimeoutMS)
		}
		if ef > 0 && int(ef) < effective {
			effective = int(ef)
		}
	}
	cleaned["max_runtime_ms"] = float64(effective)
	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return nil, rawArgs, err
	}
	return cleaned, encoded, nil
}

// FinalizeNestedRuntime validates the post-hook runtime fields
// (max_runtime_ms and/or timeout_ms), rejects mode="detached" with a positive
// deadline, and returns both the effective runtime and a schema-clean JSON copy
// with runtime-only keys stripped so DefShell's strict schema stays intact.
func FinalizeNestedRuntime(rawArgs json.RawMessage, maxTimeoutMS int) (effectiveMS int, dispatchArgs json.RawMessage, err error) {
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		return 0, rawArgs, nil
	}
	var argsMap map[string]any
	_ = json.Unmarshal(rawArgs, &argsMap)
	if argsMap == nil {
		return 0, rawArgs, nil
	}
	parseOptMS := func(key string) (int, bool, error) {
		v, exists := argsMap[key]
		if !exists || v == nil {
			return 0, false, nil
		}
		f, ok := v.(float64)
		if !ok || f < 0 || f > float64(maxTimeoutMS) || f != float64(int(f)) {
			return 0, false, fmt.Errorf("%s must be an integer between 0 and %d", key, maxTimeoutMS)
		}
		return int(f), true, nil
	}
	maxMS, hasMax, err := parseOptMS("max_runtime_ms")
	if err != nil {
		return 0, rawArgs, err
	}
	timeoutMS, hasTimeout, err := parseOptMS("timeout_ms")
	if err != nil {
		return 0, rawArgs, err
	}
	if !hasMax && !hasTimeout {
		return 0, rawArgs, nil
	}
	switch {
	case hasMax && hasTimeout:
		switch {
		case maxMS == 0:
			effectiveMS = timeoutMS
		case timeoutMS == 0:
			effectiveMS = maxMS
		default:
			effectiveMS = min(maxMS, timeoutMS)
		}
	case hasTimeout:
		effectiveMS = timeoutMS
	default:
		effectiveMS = maxMS
	}
	if effectiveMS > 0 {
		if mode, _ := argsMap["mode"].(string); Mode(mode) == Detached {
			return 0, rawArgs, errDetachedShellTimeout
		}
	}
	stripped := maps.Clone(argsMap)
	delete(stripped, "max_runtime_ms")
	delete(stripped, "timeout_ms")
	encoded, err := json.Marshal(stripped)
	if err != nil {
		return 0, rawArgs, err
	}
	return effectiveMS, encoded, nil
}
