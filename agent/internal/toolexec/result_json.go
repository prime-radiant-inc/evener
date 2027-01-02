package toolexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// MarshalBoundedJSON encodes v as compact JSON and refuses a result whose
// character count exceeds maxChars. A non-positive maxChars leaves the result
// unbounded.
func MarshalBoundedJSON(v any, maxChars int) (string, error) {
	encoded, fit, err := MarshalBoundedJSONWithFit(v, maxChars)
	if err != nil {
		return "", err
	}
	if !fit {
		return "", fmt.Errorf("job tool JSON output exceeds %d characters after bounding", maxChars)
	}
	return encoded, nil
}

// MarshalBoundedJSONWithFit encodes v as compact JSON and reports whether its
// character count fits maxChars. A non-positive maxChars is unbounded. A
// non-fitting result returns ("", false, nil); a marshaling failure returns the
// encoder error.
func MarshalBoundedJSONWithFit(v any, maxChars int) (string, bool, error) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return "", false, err
	}
	if maxChars <= 0 || utf8.RuneCount(encoded) <= maxChars {
		return string(encoded), true, nil
	}
	return "", false, nil
}

// ErrorResult builds a failed tool result reporting msg for call.
func ErrorResult(call llm.ToolCallData, msg string) tool.ExecResult {
	return tool.ExecResult{
		ToolName:   call.Name,
		CallID:     call.ID,
		Output:     msg,
		FullOutput: msg,
		IsError:    true,
	}
}

// SkippedToolResult builds a failed tool result for a call skipped due to err.
func SkippedToolResult(call llm.ToolCallData, err error) tool.ExecResult {
	msg := "tool skipped: session is closing"
	if err != nil && !errors.Is(err, context.Canceled) {
		msg = "tool skipped: " + err.Error()
	}
	return ErrorResult(call, msg)
}

// ToolResultContentPart converts an execution result into its tool-result
// message content part, omitting SchemaDisclosureKeys when empty.
func ToolResultContentPart(r tool.ExecResult) llm.ContentPart {
	var schemaKeys *[]string
	if len(r.SchemaDisclosureKeys) > 0 {
		keys := r.SchemaDisclosureKeys
		schemaKeys = &keys
	}
	return llm.ContentPart{
		Kind:                 llm.ContentToolResult,
		SchemaDisclosureKeys: schemaKeys,
		ToolResult: &llm.ToolResultData{
			ToolCallID:     r.CallID,
			Name:           r.ToolName,
			Content:        r.Output,
			IsError:        r.IsError,
			PrevalOnly:     r.PrevalOnly,
			DurationMS:     r.DurationMS,
			ToolState:      r.ToolState,
			ImageData:      r.ImageData,
			ImageMediaType: r.ImageMediaType,
		},
	}
}

// CodeCallsAndUsageFromResults collects bounded code-call evidence, rolled-up
// sub-LM token usage, and the last workspace generation ID from results.
func CodeCallsAndUsageFromResults(results []tool.ExecResult) ([]schema.CodeCallEvidence, llm.Usage, string) {
	var codeCalls []schema.CodeCallEvidence
	var usage llm.Usage
	var cacheRead int
	var cacheWrite int
	var reasoning int
	var lastGenID string
	for i, res := range results {
		if res.CodeCallEvidence == nil {
			continue
		}
		ev := res.CodeCallEvidence.Clone()
		if ev.OuterCallID == "" {
			ev.OuterCallID = res.CallID
		}
		if ev.ResultOrdinal == 0 {
			ev.ResultOrdinal = i
		}
		codeCalls = append(codeCalls, ev)
		if ev.WorkspaceGenID != "" {
			lastGenID = ev.WorkspaceGenID
		}
		for _, llmCall := range ev.LLMCalls {
			if llmCall.InputTokens > 0 || llmCall.OutputTokens > 0 || llmCall.CacheReadTokens > 0 ||
				llmCall.CacheWriteTokens > 0 || llmCall.ReasoningTokens > 0 || llmCall.TotalTokens > 0 {
				usage.InputTokens += llmCall.InputTokens
				usage.OutputTokens += llmCall.OutputTokens
				if llmCall.TotalTokens > 0 {
					usage.TotalTokens += llmCall.TotalTokens
				} else {
					usage.TotalTokens += llmCall.InputTokens + llmCall.OutputTokens
				}
				if llmCall.CacheReadTokens > 0 {
					cacheRead += llmCall.CacheReadTokens
				}
				if llmCall.CacheWriteTokens > 0 {
					cacheWrite += llmCall.CacheWriteTokens
				}
				if llmCall.ReasoningTokens > 0 {
					reasoning += llmCall.ReasoningTokens
				}
			}
		}
	}
	if cacheRead > 0 {
		usage.CacheReadTokens = &cacheRead
	}
	if cacheWrite > 0 {
		usage.CacheWriteTokens = &cacheWrite
	}
	if reasoning > 0 {
		usage.ReasoningTokens = &reasoning
	}
	return schema.BoundCodeCallsEvidence(codeCalls), usage, lastGenID
}
