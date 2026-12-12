package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/protocolhttp"
)

// ExtractRecordedResponse offline re-extracts the canonical llm.Response
// from a stored API-log response body recorded for the Responses API
// (endpoint families openai_public and openai_codex), for evener-doctor's
// `apilog --recompute`: historical records whose TextLength/ToolCalls were
// recorded as zero because they predate the accumulated-item settlement fix
// (see decodeStream / settleResponsesTerminalOutput). body is the raw,
// decoded response body exactly as it was received on the wire — either raw
// Responses-API SSE text (the shape the streaming path records) or a single
// JSON object (Complete's non-streamed path). requestedModel is used as a
// fallback when the recorded payload omits its own model field, matching
// fromResponses' behavior.
//
// A Chat Completions body under a Responses family is a mis-filed record,
// not something to guess at: it is rejected here and belongs to
// chatcompletions.ExtractRecordedResponse, which replays it through that
// family's own live decoder.
func ExtractRecordedResponse(body []byte, requestedModel string) (llm.Response, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return llm.Response{}, errors.New("responses: empty recorded response body")
	}
	if trimmed[0] == '{' {
		raw, err := decodeJSONObject(trimmed)
		if err != nil {
			return llm.Response{}, fmt.Errorf("responses: decode recorded responses body: %w", err)
		}
		if _, hasChoices := raw["choices"]; hasChoices {
			return llm.Response{}, errors.New("responses: recorded body is a Chat Completions shape, not Responses API -- use chatcompletions.ExtractRecordedResponse")
		}
		return fromResponses(raw, requestedModel, trimmed), nil
	}
	if isChatCompletionsSSE(trimmed) {
		return llm.Response{}, errors.New("responses: recorded body is a Chat Completions SSE stream, not Responses API -- use chatcompletions.ExtractRecordedResponse")
	}
	return extractResponsesFromSSE(trimmed, requestedModel)
}

// isChatCompletionsSSE peeks at the first SSE data payload to tell a Chat
// Completions chunk stream (each chunk carries "choices", ending in a literal
// "data: [DONE]") apart from a Responses-API event stream (each event
// carries a "type" field like "response.output_item.done" and no
// top-level "choices").
func isChatCompletionsSSE(body []byte) bool {
	found := false
	stop := errors.New("stop")
	_ = llm.ParseSSE(context.Background(), bytes.NewReader(body), func(ev llm.SSEEvent) error {
		data := strings.TrimSpace(string(ev.Data))
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			found = true
			return stop
		}
		var probe struct {
			Choices json.RawMessage `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &probe); err == nil && probe.Choices != nil {
			found = true
		}
		return stop
	})
	return found
}

// extractResponsesFromSSE offline-replays a stored Responses-API SSE body to
// recover the settled Response, driving the same responsesOutputAccumulator
// decodeStream drives live (response.output_item.added/done and
// response.function_call_arguments.delta/done events feed the identical
// accumulation state machine) and the same terminal-settlement rule
// (settleResponsesTerminalOutput) that decides whether the terminal payload
// or the accumulated items are authoritative.
func extractResponsesFromSSE(body []byte, requestedModel string) (llm.Response, error) {
	acc := newResponsesOutputAccumulator()
	var (
		terminal    map[string]any
		terminalRaw []byte
	)

	parseErr := llm.ParseSSE(context.Background(), bytes.NewReader(body), func(ev llm.SSEEvent) error {
		if len(ev.Data) == 0 {
			return nil
		}
		var event responsesEvent
		rawClean, err := protocolhttp.DecodeEvent(ev.Data, &event)
		if err != nil {
			return nil //nolint:nilerr // an undecodable stored event is skipped, matching the live raw-passthrough path
		}
		typ := protocolhttp.RawString(event.Type)
		if typ == "" {
			typ = ev.Event
		}
		switch typ {
		case "response.output_item.added":
			if item := protocolhttp.DecodeObject(event.Item); item != nil {
				acc.HandleOutputItemAdded(&event, item)
			}
		case "response.output_text.delta":
			acc.HandleDelta(&event, "message", false)
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			acc.HandleDelta(&event, "reasoning", typ == "response.reasoning_summary_text.delta")
		case "response.reasoning_summary_part.added", "response.reasoning_part.added":
			acc.HandleReasoningPart(&event, typ == "response.reasoning_summary_part.added")
		case "response.function_call_arguments.delta":
			acc.HandleFunctionCallArgumentsDelta(&event, rawClean)
		case "response.function_call_arguments.done":
			acc.HandleFunctionCallArgumentsDone(&event, rawClean)
		case "response.output_item.done":
			acc.HandleOutputItemDone(&event, rawClean)
		case "response.completed", "response.incomplete":
			rawResp := protocolhttp.DecodeObject(event.Response)
			if rawResp == nil {
				rawResp = protocolhttp.DecodeObject(ev.Data)
			}
			terminal = rawResp
			terminalRaw = append(terminalRaw[:0], terminalResponseBody(&event, ev.Data, rawClean)...)
		}
		return nil
	})
	if parseErr != nil {
		return llm.Response{}, fmt.Errorf("responses: parse recorded responses SSE body: %w", parseErr)
	}
	if terminal == nil {
		return llm.Response{}, errors.New("responses: recorded responses SSE body has no terminal response event")
	}

	r := fromResponses(terminal, requestedModel, terminalRaw)
	settleResponsesTerminalOutput(&r, terminal, acc)
	return r, nil
}

// decodeJSONObject decodes a response body as a JSON object, keeping numbers
// as json.Number the way every live decode in this package does.
func decodeJSONObject(body []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}
