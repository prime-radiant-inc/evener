package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"primeradiant.com/evener/llm"
)

func fromAnthropicResponse(raw map[string]any, requestedModel string, body []byte) llm.Response {
	r := llm.Response{
		Provider: "anthropic",
		Model:    requestedModel,
		Raw:      raw,
	}
	if id, _ := raw["id"].(string); id != "" {
		r.ID = id
	}
	if m, _ := raw["model"].(string); m != "" {
		r.Model = m
	}

	msg := llm.Message{Role: llm.RoleAssistant}
	if content, ok := raw["content"].([]any); ok {
		var rawInputs []json.RawMessage
		var rawCaptured bool
		for contentIdx, itAny := range content {
			it, ok := itAny.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := it["type"].(string)
			switch typ {
			case "text":
				if t, _ := it["text"].(string); t != "" {
					msg.Content = append(msg.Content, llm.ContentPart{Kind: llm.ContentText, Text: t})
				}
			case "tool_use":
				id, _ := it["id"].(string)
				name, _ := it["name"].(string)
				argsAny := it["input"]
				argsRaw, _ := json.Marshal(argsAny)
				// Decode the raw body once; index this block's byte-faithful
				// input token.
				if !rawCaptured {
					rawCaptured = true
					rawInputs = captureAnthropicInputRaw(body)
				}
				if contentIdx < len(rawInputs) && rawInputs[contentIdx] != nil {
					argsRaw = rawInputs[contentIdx]
				}
				argsRaw, spelling := llm.NormalizeToolArguments(argsRaw)
				msg.Content = append(msg.Content, llm.ContentPart{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID: id, Name: name, Arguments: argsRaw, Type: "function", ArgumentsSpelling: spelling,
					},
				})
			case "thinking":
				t, _ := it["text"].(string)
				if t == "" {
					t, _ = it["thinking"].(string)
				}
				if t != "" {
					sig, _ := it["signature"].(string)
					msg.Content = append(msg.Content, llm.ContentPart{
						Kind: llm.ContentThinking,
						Thinking: &llm.ThinkingData{
							Text:      t,
							Signature: sig,
							Redacted:  false,
						},
					})
				}
			case "redacted_thinking":
				if d, _ := it["data"].(string); d != "" {
					msg.Content = append(msg.Content, llm.ContentPart{
						Kind: llm.ContentRedThinking,
						Thinking: &llm.ThinkingData{
							Text:     d,
							Redacted: true,
						},
					})
				}
			case "server_tool_use":
				query := ""
				if input, _ := it["input"].(map[string]any); input != nil {
					query, _ = input["query"].(string)
				}
				raw, _ := json.Marshal(it)
				msg.Content = append(msg.Content, llm.ContentPart{
					Kind: llm.ContentWebSearch,
					WebSearch: &llm.WebSearchData{
						Query: query,
						Raw:   raw,
					},
				})
			case "web_search_tool_result":
				raw, _ := json.Marshal(it)
				msg.Content = append(msg.Content, llm.ContentPart{
					Kind: llm.ContentWebSearch,
					WebSearch: &llm.WebSearchData{
						Raw: raw,
					},
				})
			case "fallback":
				r.Warnings = append(r.Warnings, fallbackWarning(it))
			default:
				// ignore
			}
		}
	}

	r.Message = msg
	sr, _ := raw["stop_reason"].(string)
	r.Finish = llm.NormalizeFinishReason("anthropic", sr)
	// A response can carry a tool_use content block even when stop_reason
	// isn't "tool_use" — e.g. it can be missing/empty on some non-Anthropic
	// wire-compatible backends. Only fill in "tool_calls" as a fallback when
	// the real stop_reason normalized to nothing more specific than "stop";
	// a genuine stop_reason like "max_tokens" (a tool call truncated by the
	// output-token cap) must not be masked by the mere presence of a tool
	// call (kata mmr2).
	if len(r.ToolCalls()) > 0 && r.Finish.Reason == llm.FinishReasonStop {
		r.Finish = llm.FinishReason{Reason: llm.FinishReasonToolCalls, Raw: "tool_use"}
	}

	// Claude 5+ attaches a stop_details object to a "refusal" stop reason
	// (null for other stop reasons). Surface its category/explanation as a
	// warning so the agent layer can show why generation stopped.
	details, _ := raw["stop_details"].(map[string]any)
	if w := refusalWarning(sr, details); w != nil {
		r.Warnings = append(r.Warnings, *w)
	}

	if u, ok := raw["usage"].(map[string]any); ok {
		r.Usage = parseUsage(u)
	}

	if r.Usage.ReasoningTokens == nil && r.Usage.ReasoningTokensEstimated == nil {
		if est := estimateThinkingTokens(msg.Content); est > 0 {
			e := est
			r.Usage.ReasoningTokensEstimated = &e
		}
	}

	return r
}

// ParseRefusalBody inspects a recorded Anthropic Messages response body (JSON
// or SSE stream) for a refusal stop reason and optional stop_details category.
func ParseRefusalBody(body []byte) (category string, ok bool) {
	trimmed := bytes.TrimSpace(body)
	type stopPayload struct {
		StopReason  string `json:"stop_reason"`
		StopDetails any    `json:"stop_details"`
	}
	check := func(p stopPayload) {
		details, _ := p.StopDetails.(map[string]any)
		if cat, _, matched := parseRefusalStop(p.StopReason, details); matched && (!ok || cat != "") {
			category, ok = cat, true
		}
	}
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var p stopPayload
		if json.Unmarshal(trimmed, &p) == nil {
			check(p)
		}
		return category, ok
	}
	_ = llm.ParseSSE(context.Background(), bytes.NewReader(trimmed), func(ev llm.SSEEvent) error {
		var p struct {
			Type  string      `json:"type"`
			Delta stopPayload `json:"delta"`
		}
		if len(ev.Data) > 0 && (ev.Event == "" || ev.Event == "message_delta") &&
			json.Unmarshal(ev.Data, &p) == nil && (ev.Event == "message_delta" || p.Type == "message_delta") {
			check(p.Delta)
		}
		return nil
	})
	return category, ok
}

func parseRefusalStop(stopReason string, details map[string]any) (category, explanation string, ok bool) {
	if typ, _ := details["type"].(string); typ == llm.WarningCodeRefusal {
		cat, _ := details["category"].(string)
		expl, _ := details["explanation"].(string)
		return strings.TrimSpace(cat), strings.TrimSpace(expl), true
	}
	return "", "", stopReason == llm.WarningCodeRefusal
}

// refusalWarning converts an Anthropic refusal stop reason or stop_details
// object into a human-readable warning. Returns nil when neither is a refusal.
func refusalWarning(stopReason string, details map[string]any) *llm.Warning {
	cat, expl, ok := parseRefusalStop(stopReason, details)
	if !ok {
		return nil
	}
	msg := "model refused to continue"
	if cat != "" {
		msg += " (category: " + cat + ")"
	}
	if expl != "" {
		msg += ": " + expl
	}
	return &llm.Warning{Code: llm.WarningCodeRefusal, Message: msg}
}

func fallbackWarning(block map[string]any) llm.Warning {
	read := func(key string) string {
		sub, _ := block[key].(map[string]any)
		m, _ := sub["model"].(string)
		return strings.TrimSpace(m)
	}
	msg := "provider fell back"
	if from := read("from"); from != "" {
		msg += " from " + from
	}
	if to := read("to"); to != "" {
		msg += " to " + to
	}
	return llm.Warning{Code: llm.WarningCodeModelFallback, Message: msg}
}

// HasRecordedFallback reports whether a stored Anthropic JSON or SSE body carries a fallback block.
func HasRecordedFallback(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if !bytes.Contains(trimmed, []byte("fallback")) {
		return false
	}
	type typed struct{ Type string }
	if trimmed[0] == '{' {
		var doc struct{ Content []typed }
		return json.Unmarshal(trimmed, &doc) == nil && slices.Contains(doc.Content, typed{"fallback"})
	}
	return errors.Is(llm.ParseSSE(context.Background(), bytes.NewReader(trimmed), func(ev llm.SSEEvent) error {
		var p struct {
			ContentBlock typed `json:"content_block"`
		}
		if (ev.Event == "" || ev.Event == "content_block_start") && json.Unmarshal(ev.Data, &p) == nil && p.ContentBlock.Type == "fallback" {
			return io.EOF
		}
		return nil
	}), io.EOF)
}

// inbandStreamError decodes an SSE error event payload
// ({"type":"error","error":{"type":...,"message":...}}) into the typed error
// hierarchy. Anthropic delivers these on an HTTP 200 stream, so the error type
// is the only signal of what went wrong.
func inbandStreamError(payload map[string]any) error {
	errObj, _ := payload["error"].(map[string]any)
	rawMsg, _ := errObj["message"].(string)
	msg := strings.TrimSpace(rawMsg)
	if msg == "" {
		msg = "provider reported an in-band stream error"
	}
	typ, _ := errObj["type"].(string)
	return llm.ErrorFromHTTPStatus("anthropic", inbandErrorStatus(typ),
		"messages.create(stream): "+msg, payload, nil)
}

// inbandErrorStatus maps an Anthropic API error type to the HTTP status the
// same condition carries when the API reports it as a response status, so an
// in-band stream failure classifies identically to its out-of-band twin.
// Undocumented types return 0, which lands in the retryable-unknown class with
// the provider's error type preserved as the error code.
func inbandErrorStatus(errType string) int {
	switch errType {
	case "invalid_request_error":
		return 400
	case "authentication_error":
		return 401
	case "permission_error":
		return 403
	case "not_found_error":
		return 404
	case "request_too_large":
		return 413
	case "rate_limit_error":
		return 429
	case "api_error":
		return 500
	case "overloaded_error":
		return 529
	}
	return 0
}

func parseUsage(u map[string]any) llm.Usage {
	// Anthropic already separates new input, cache reads, and cache creations,
	// matching llm.Usage's invariant.
	input := llm.IntFromAny(u["input_tokens"])
	output := llm.IntFromAny(u["output_tokens"])
	usage := llm.Usage{
		InputTokens:  input,
		OutputTokens: output,
		Raw:          u,
	}
	total := input + output
	if vAny, ok := u["cache_read_input_tokens"]; ok {
		v := llm.IntFromAny(vAny)
		usage.CacheReadTokens = &v
		total += v
	}
	// When extended-cache-ttl is requested, Anthropic reports a
	// `cache_creation` breakdown alongside the aggregate
	// `cache_creation_input_tokens`. Prefer the breakdown so 5m and 1h
	// writes are priced at their correct rates downstream.
	if breakdown, ok := u["cache_creation"].(map[string]any); ok {
		if vAny, ok := breakdown["ephemeral_5m_input_tokens"]; ok {
			v := llm.IntFromAny(vAny)
			usage.CacheWriteTokens = &v
			total += v
		}
		if vAny, ok := breakdown["ephemeral_1h_input_tokens"]; ok {
			v := llm.IntFromAny(vAny)
			usage.CacheWrite1hTokens = &v
			total += v
		}
	} else if vAny, ok := u["cache_creation_input_tokens"]; ok {
		// Fallback: no breakdown, assume default 5m TTL.
		v := llm.IntFromAny(vAny)
		usage.CacheWriteTokens = &v
		total += v
	}
	usage.TotalTokens = total
	return usage
}

// rawArgsBodyDecode is the focused raw-args body decode. Tests replace it to
// count focused decodes per response body.
var rawArgsBodyDecode = json.Unmarshal

// captureAnthropicInputRaw decodes the response body once with a focused
// struct and returns one input token per content block, in order. For objects
// the token IS the content (byte-identical, preserves key-order/spacing/
// invalid-UTF-8). Blocks whose type is not tool_use hold nil. It returns nil
// if the focused decode fails, so the caller falls back to the existing
// re-marshal path.
func captureAnthropicInputRaw(body []byte) []json.RawMessage {
	if len(body) == 0 {
		return nil
	}
	type contentItemRaw struct {
		Type  string          `json:"type"`
		Input json.RawMessage `json:"input,omitempty"`
	}
	var focused struct {
		Content []contentItemRaw `json:"content"`
	}
	if err := rawArgsBodyDecode(body, &focused); err != nil {
		return nil
	}
	inputs := make([]json.RawMessage, len(focused.Content))
	for i, item := range focused.Content {
		if item.Type == "tool_use" {
			inputs[i] = item.Input
		}
	}
	return inputs
}
