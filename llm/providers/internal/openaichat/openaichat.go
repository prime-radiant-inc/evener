// Package openaichat holds conversion helpers shared by the Chat Completions
// request/response paths of the openai and openaicompat adapters. These keep a
// single source of truth for the OpenAI Chat Completions wire format so the two
// adapters cannot drift.
package openaichat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"unicode/utf8"

	"primeradiant.com/evener/invariant"
	"primeradiant.com/evener/llm"
)

// MaxJSONObjectSchemaInstructionBytes caps the schema instruction appended to
// the system prompt when a route lacks native json_schema support and
// downgrades an object-root schema to json_object mode.
const MaxJSONObjectSchemaInstructionBytes = 16 * 1024

// NegotiateJSONSchema decides whether schema can ride OpenAI strict mode
// losslessly: when StrictExpressible holds, it returns a StrictifyJSONSchema
// copy with strict=true; otherwise it returns the original schema with
// strict=false so optional fields do not trigger HTTP 400.
func NegotiateJSONSchema(schema map[string]any) (map[string]any, bool) {
	if schema == nil {
		return nil, false
	}
	if StrictExpressible(schema) {
		return StrictifyJSONSchema(schema), true
	}
	return schema, false
}

// CheckAcyclicSchema returns a typed ConfigurationError when schema contains a
// Go reference cycle. Passing an empty instance leaves ProviderInstance unset.
func CheckAcyclicSchema(schema map[string]any, instance string) error {
	if CyclicSchema(schema) {
		return &llm.ConfigurationError{
			ProviderInstance: instance,
			Message:          "response_format json_schema contains a cycle",
			Cause:            ErrCyclicSchema,
		}
	}
	return nil
}

// JSONObjectFallbackInstruction builds a bounded system-prompt instruction for
// routes that downgrade json_schema to json_object mode. Non-object roots
// cannot be satisfied by json_object and return a typed ConfigurationError
// before dispatch. A nil schema returns an empty instruction and nil error.
func JSONObjectFallbackInstruction(schema map[string]any) (string, error) {
	if schema == nil {
		return "", nil
	}
	if err := CheckAcyclicSchema(schema, ""); err != nil {
		return "", err
	}
	if !isObjectRootSchema(schema) {
		return "", &llm.ConfigurationError{
			Message: "json_object fallback requires an object-root JSON schema",
		}
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return "", &llm.ConfigurationError{
			Message: fmt.Sprintf("response_format json_schema is not valid JSON: %v", err),
			Cause:   err,
		}
	}
	const prefix = "Output only a valid JSON object matching this JSON Schema. Do not include any extra text.\n\nJSON Schema:\n"
	const suffix = "\n... (schema truncated)"
	if len(prefix)+len(raw) <= MaxJSONObjectSchemaInstructionBytes {
		return prefix + string(raw), nil
	}
	avail := MaxJSONObjectSchemaInstructionBytes - len(prefix) - len(suffix)
	for avail > 0 && !utf8.RuneStart(raw[avail]) {
		avail--
	}
	return prefix + string(raw[:avail]) + suffix, nil
}

func isObjectRootSchema(schema map[string]any) bool {
	switch t := schema["type"].(type) {
	case string:
		return t == "object"
	case []string:
		return len(t) == 1 && t[0] == "object"
	case []any:
		if len(t) == 1 {
			s, _ := t[0].(string)
			return s == "object"
		}
	}
	return false
}

// ToChatResponseFormat maps an llm.ResponseFormat onto the Chat Completions
// "response_format" object.
func ToChatResponseFormat(rf llm.ResponseFormat) map[string]any {
	switch rf.Type {
	case "json", "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		out := map[string]any{"type": "json_schema"}
		if rf.JSONSchema != nil {
			wireSchema := rf.JSONSchema
			strict := rf.Strict
			hasStrict := rf.Strict
			if rf.NegotiateStrict {
				wireSchema, strict = NegotiateJSONSchema(rf.JSONSchema)
				hasStrict = true
			}
			schema := map[string]any{
				"name":   "response",
				"schema": wireSchema,
			}
			if hasStrict {
				schema["strict"] = strict
			}
			out["json_schema"] = schema
		}
		return out
	default:
		return map[string]any{"type": "text"}
	}
}

// ToChatTools converts tool definitions into the Chat Completions tools array
// ({type: function, function: {name, description?, parameters?}}).
func ToChatTools(tools []llm.ToolDefinition) []map[string]any {
	out := make([]map[string]any, len(tools))
	for i, t := range tools {
		fn := map[string]any{
			"name": t.Name,
		}
		if t.Description != "" {
			fn["description"] = t.Description
		}
		if t.Parameters != nil {
			fn["parameters"] = t.Parameters
		}
		out[i] = map[string]any{
			"type":     "function",
			"function": fn,
		}
	}
	return out
}

// ToolArgumentsString returns a provider-safe function arguments string.
// OpenAI-family APIs carry arguments as a string, but strict compatibles still
// validate that string as a JSON object when replaying tool-call history.
func ToolArgumentsString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "{}"
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return "{}"
	}
	return string(trimmed)
}

// ParseChatUsage maps a Chat Completions "usage" object onto llm.Usage. OpenAI
// and OpenAI-compatible endpoints report prompt_tokens as total-including-cached,
// so cached_tokens is subtracted to honor llm.Usage's "InputTokens means new
// uncached input" invariant.
func ParseChatUsage(raw map[string]any) llm.Usage {
	rawPrompt := llm.IntFromAny(raw["prompt_tokens"])
	output := llm.IntFromAny(raw["completion_tokens"])
	var cachedRead int
	if details, ok := raw["prompt_tokens_details"].(map[string]any); ok {
		cachedRead = llm.IntFromAny(details["cached_tokens"])
	}
	uncachedInput := max(rawPrompt-cachedRead, 0)
	usage := llm.Usage{
		InputTokens:  uncachedInput,
		OutputTokens: output,
		Raw:          raw,
	}
	usage.TotalTokens = rawPrompt + output
	if v := llm.IntFromAny(raw["total_tokens"]); v > 0 {
		usage.TotalTokens = v
	}
	if details, ok := raw["completion_tokens_details"].(map[string]any); ok {
		if rt := llm.IntFromAny(details["reasoning_tokens"]); rt > 0 {
			usage.ReasoningTokens = &rt
		}
	}
	if cachedRead > 0 {
		usage.CacheReadTokens = &cachedRead
	}
	// InputTokens is new uncached input; the prompt-minus-cached subtraction above
	// is clamped at zero, so a negative value would mean that clamp regressed.
	invariant.Hold(usage.InputTokens >= 0, "ParseChatUsage produced negative InputTokens: %d", usage.InputTokens)
	return usage
}

// InbandError is the failure payload an OpenAI-style endpoint can deliver on
// an HTTP 200 stream instead of an error status: meta-providers (OpenRouter,
// lunaroute) report upstream rejections with an integer code, OpenAI itself
// with a string code plus type.
type InbandError struct {
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Code    json.RawMessage `json:"code"`
}

// StatusCode extracts an HTTP-like status from the payload's code field when
// it carries one (bare integer, or a string of digits); 0 otherwise, which
// classifies as retryable-unknown with the code preserved as the error code.
func (e *InbandError) StatusCode() int {
	if len(e.Code) == 0 {
		return 0
	}
	var n int
	if err := json.Unmarshal(e.Code, &n); err == nil {
		if n >= 400 && n <= 599 {
			return n
		}
		return 0
	}
	var s string
	if err := json.Unmarshal(e.Code, &s); err == nil {
		if n, err := strconv.Atoi(s); err == nil && n >= 400 && n <= 599 {
			return n
		}
	}
	return 0
}
