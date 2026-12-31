package chatcompletions

import (
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/openaichat"
	"primeradiant.com/evener/llm/providers/internal/protocolhttp"
	"primeradiant.com/evener/llm/providers/internal/requestutil"
	"primeradiant.com/evener/llm/registry"
)

// buildBody builds the Chat Completions body for a shaped request (spec
// §8.2 step 1, §8.4). Every structural decision reads a cap; nothing here
// branches on the model id. Prunable paths are emitted whenever the
// request carries them; the runner's prune removes the ones the row turns
// off.
func buildBody(req llm.Request, res registry.Resolved, stream bool) (out map[string]any, err error) {
	// Every error this builder returns carries the instance, not the
	// protocol id or a vendor literal (spec §7.5: provider identity is
	// res.Instance). RewriteErrorProvider leaves errors with no provider
	// attribution alone.
	defer func() { err = llm.RewriteErrorProvider(err, res.Instance) }()
	caps := res.Caps
	if llm.RowRulesOutImages(res) {
		req = requestWithoutToolResultImages(req)
	}
	body := map[string]any{}
	if protocolhttp.ModelInBody(res) {
		body["model"] = res.WireID
	}
	reasoningOff := caps.Reasoning != nil && !*caps.Reasoning
	options, _ := req.ProviderOptions[registry.ProtocolOpenAIChat].(map[string]any)
	// useReasoningDetails picks the assistant-replay shape (spec §8.4
	// Replay): a row can declare it (ReasoningField == "reasoning_details")
	// or a request can trigger it via a "reasoning" provider option. Only
	// the latter also means applyThinkingFormat's dialect control is
	// redundant — the option's own "reasoning" object reaches the wire
	// through the passthrough loop below, standing in for it. A row that
	// merely declares the replay shape still needs its dialect control
	// written, so optionCarriesReasoning tracks that narrower condition
	// separately from useReasoningDetails.
	useReasoningDetails := registry.StringValue(caps.ReasoningField) == "reasoning_details"
	optionCarriesReasoning := false
	if _, ok := options["reasoning"]; ok && !reasoningOff {
		optionCarriesReasoning, useReasoningDetails = true, true
	}
	hasUncached := req.UncachedTailMessages > 0 && req.UncachedTailMessages < len(req.Messages)
	split := len(req.Messages)
	if hasUncached {
		split = len(req.Messages) - req.UncachedTailMessages
	}
	msgs, durableWireEnd, err := toChatMessagesWithDurableSplit(req.Messages, split, caps, useReasoningDetails)
	if err != nil {
		return nil, err
	}
	body["messages"] = msgs
	if len(req.Tools) > 0 {
		// Eligibility is decided over the caller's own schema, before any copy
		// exists, so a schema that contains itself would exhaust the stack
		// inside the walk rather than in the copy that knows how to cut the
		// edge. Refusing the request is the finite answer: the schema has no
		// wire form to send.
		for _, t := range req.Tools {
			if openaichat.CyclicSchema(t.Parameters) {
				return nil, &llm.ConfigurationError{
					Message: fmt.Sprintf("tool %q: %v", t.Name, openaichat.ErrCyclicSchema),
					Cause:   openaichat.ErrCyclicSchema,
				}
			}
		}
		tools := openaichat.ToChatTools(req.Tools)
		strictTools := registry.BoolValue(caps.StrictTools)
		anyOfAsOneOf := registry.BoolValue(caps.ToolSchemaAnyOfAsOneOf)
		for i, t := range tools {
			fn, ok := t["function"].(map[string]any)
			if !ok {
				continue
			}
			// One decision per tool: the schema it is sent with, whether it
			// rides strict enforcement, and whether the key is omitted. The
			// loop above already verified acyclicity for every tool.
			params, toolStrict, omit, _ := toolSchemaChecked(req.Tools[i], strictTools, anyOfAsOneOf, true)
			if !omit {
				fn["parameters"] = params
			}
			if strictTools {
				// The route offers strict enforcement, so every tool says
				// whether it is inside it: an absent key would leave the
				// endpoint's own default in charge.
				fn["strict"] = toolStrict
			}
		}
		body["tools"] = tools
		if registry.BoolValue(caps.ToolStream) {
			body["tool_stream"] = true
		}
	}
	if req.ToolChoice != nil {
		tc, err := toChatToolChoice(*req.ToolChoice)
		if err != nil {
			return nil, err
		}
		if caps.ToolChoiceForcing != nil && !*caps.ToolChoiceForcing && tc != "auto" && tc != "none" {
			tc = "auto"
		}
		body["tool_choice"] = tc
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if req.MaxTokens != nil {
		body[maxTokensField(caps)] = *req.MaxTokens
	}
	if len(req.StopSequences) > 0 {
		body["stop"] = req.StopSequences
	}
	if req.ResponseFormat != nil {
		structuredUnsupported := caps.StructuredOutput != nil && !*caps.StructuredOutput
		if req.ResponseFormat.Type == "json_schema" && structuredUnsupported {
			if req.ResponseFormat.NegotiateStrict {
				instr, err := openaichat.JSONObjectFallbackInstruction(req.ResponseFormat.JSONSchema)
				if err != nil {
					if cfgErr, ok := errors.AsType[*llm.ConfigurationError](err); ok && cfgErr.ProviderInstance == "" {
						cfgErr.ProviderInstance = res.Instance
					}
					return nil, err
				}
				if instr != "" {
					msgs = appendChatSystemInstruction(msgs, caps, instr)
					body["messages"] = msgs
				}
			} else if err := openaichat.CheckAcyclicSchema(req.ResponseFormat.JSONSchema, res.Instance); err != nil {
				return nil, err
			}
			body["response_format"] = map[string]any{"type": "json_object"}
		} else {
			if req.ResponseFormat.Type == "json_schema" {
				if err := openaichat.CheckAcyclicSchema(req.ResponseFormat.JSONSchema, res.Instance); err != nil {
					return nil, err
				}
			}
			body["response_format"] = openaichat.ToChatResponseFormat(*req.ResponseFormat)
		}
	}
	if !optionCarriesReasoning {
		applyThinkingFormat(body, req, caps)
	}
	if caps.Fields["store"] {
		body["store"] = false
	}
	if key := promptCacheKey(req, caps); key != "" {
		body["prompt_cache_key"] = key
	}
	if retention := strings.TrimSpace(req.PromptCacheRetention); retention != "" {
		body["prompt_cache_retention"] = retention
	}
	if len(req.Metadata) > 0 {
		body["metadata"] = req.Metadata
	}
	if stream {
		body["stream"] = true
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	for k, v := range options {
		if (reasoningOff && isReasoningControlKey(k)) ||
			(req.AuthoritativeTools && k == "tools") ||
			(req.AuthoritativeTools && !req.WebSearch && k == "web_search_options") {
			continue
		}
		body[k] = v
	}
	if !req.DisablePromptCache && registry.StringValue(caps.CacheControl) == "anthropic" {
		anthropicCacheControl(body, registry.StringValue(caps.CacheTTL), durableWireEnd, hasUncached)
	}
	reconcileOutputField(body, maxTokensField(caps), req.MaxTokens, caps.MaxOutputTokens)
	return body, nil
}

func appendChatSystemInstruction(msgs []map[string]any, caps registry.Caps, instr string) []map[string]any {
	for _, m := range msgs {
		role, _ := m["role"].(string)
		if role != "system" && role != "developer" {
			continue
		}
		if existing, ok := m["content"].(string); ok {
			if existing == "" {
				m["content"] = instr
			} else {
				m["content"] = existing + "\n\n" + instr
			}
			return msgs
		}
	}
	systemRole := "system"
	if caps.Fields[registry.FieldDeveloperRole] {
		systemRole = "developer"
	}
	return append([]map[string]any{{"role": systemRole, "content": instr}}, msgs...)
}

// maxTokensField is the spelling Caps.MaxTokensField selects, max_tokens by
// default (the compatible-server default; the openai overlay pins
// max_completion_tokens).
func maxTokensField(caps registry.Caps) string {
	if f := registry.StringValue(caps.MaxTokensField); f != "" {
		return f
	}
	return "max_tokens"
}

// promptCacheKey is the request's key, else the session-derived key when
// the row sends prompt_cache_key at all.
func promptCacheKey(req llm.Request, caps registry.Caps) string {
	if k := strings.TrimSpace(req.PromptCacheKey); k != "" {
		return k
	}
	if caps.Fields["prompt_cache_key"] {
		if sid := strings.TrimSpace(req.SessionID); sid != "" {
			return "evener-session-" + sid
		}
	}
	return ""
}

func reconcileOutputField(body map[string]any, field string, admitted, outputCap *int) {
	values := []int{requestutil.PositiveInt(body[field]), requestutil.PositivePointerInt(admitted), requestutil.PositivePointerInt(outputCap)}
	if field == "max_tokens" || field == "max_completion_tokens" {
		alternate := "max_tokens"
		if field == alternate {
			alternate = "max_completion_tokens"
		}
		values = append(values, requestutil.PositiveInt(body[alternate]))
		delete(body, alternate)
	}
	if ceiling := requestutil.MinPositiveInt(values...); ceiling > 0 {
		body[field] = ceiling
	}
}

func reconcilePreparedOutput(body map[string]any, req llm.Request, res registry.Resolved) {
	caps := res.Caps
	field := maxTokensField(caps)
	if !requestutil.WireFieldEnabled(caps, field, res.Protocol) {
		delete(body, "max_tokens")
		delete(body, "max_completion_tokens")
		return
	}
	reconcileOutputField(body, field, req.MaxTokens, caps.MaxOutputTokens)
}
