package replay

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

func assistantThinkingTurn(provider, reqModel, respModel string) schema.Turn {
	return schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "reasoning", Signature: "sig-abc"}},
			{Kind: llm.ContentText, Text: "answer"},
		}},
		ResponseProvider:     provider,
		ResponseRequestModel: reqModel,
		ResponseModel:        respModel,
	}
}

// assistantWebSearchTurn builds a completed assistant turn carrying a raw
// web_search block plus answer text.
func assistantWebSearchTurn(provider, reqModel string) schema.Turn {
	return schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{Query: "q", Raw: json.RawMessage(`{"type":"server_tool_use"}`)}},
			{Kind: llm.ContentText, Text: "answer"},
		}},
		ResponseProvider:     provider,
		ResponseRequestModel: reqModel,
	}
}

// hasThinking / hasWebSearch report whether any expanded message still carries
// the given content kind.
func hasContentKind(msgs []llm.Message, kind llm.ContentKind) bool {
	for _, m := range msgs {
		for _, p := range m.Content {
			if p.Kind == kind {
				return true
			}
		}
	}
	return false
}

// protocolResolver maps an instance id to the protocol it speaks today, the
// way the session resolves one through the registry. An id the map does not
// name is no longer configured and resolves to "", which makes turns it
// produced ineligible.
func protocolResolver(m map[string]string) func(string) string {
	return func(id string) string { return m[id] }
}

// replayProtocolOf resolves every instance id these tests produce turns from.
var replayProtocolOf = protocolResolver(map[string]string{
	"anthropic":   registry.ProtocolAnthropic,
	"anthropic-2": registry.ProtocolAnthropic,
	"kimi":        registry.ProtocolAnthropic,
	"google":      registry.ProtocolGoogle,
	"openai":      registry.ProtocolOpenAIResponses,
	"openai-a":    registry.ProtocolOpenAIResponses,
	"openai-b":    registry.ProtocolOpenAIResponses,
	"work":        registry.ProtocolOpenAIChat,
})

// --- thinking, anthropic-family targets (exact-model, closes G12) ---

func TestExpandHistory_Anthropic_SameModel_ThinkingReplays(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("anthropic", "claude-opus-4-6", "claude-opus-4-6-20260101")}
	out := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-opus-4-6", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if !hasContentKind(out, llm.ContentThinking) {
		t.Fatal("same-model thinking was stripped; want it replayed")
	}
}

// TestExpandHistory_Anthropic_DifferentModel_ThinkingAbsent is the G12 case:
// after an anthropic→anthropic model change, the prior model's signed thinking
// must not replay to the new model.
func TestExpandHistory_Anthropic_DifferentModel_ThinkingAbsent(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("anthropic", "claude-opus-4-6", "claude-opus-4-6-20260101")}
	out := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-sonnet-4-5", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(out, llm.ContentThinking) {
		t.Fatal("G12: different-model thinking replayed; want it stripped from the outgoing request")
	}
	if !hasContentKind(out, llm.ContentText) {
		t.Fatal("answer text must survive thinking stripping")
	}
}

func TestExpandHistory_Anthropic_DifferentProvider_ThinkingAbsent(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("openai", "gpt-5.4", "gpt-5.4")}
	out := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-opus-4-6", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(out, llm.ContentThinking) {
		t.Fatal("cross-provider thinking replayed into anthropic; want it stripped")
	}
}

// TestExpandHistory_Anthropic_EmptyRequestModel_CanonicalFallback exercises the
// ResponseRequestModel-empty branch: comparison falls back to canonicalized
// ResponseModel, so a dated snapshot of the same requested alias still replays.
func TestExpandHistory_Anthropic_EmptyRequestModel_CanonicalFallback(t *testing.T) {
	t.Parallel()
	canon := func(m string) string {
		if m == "claude-opus-4-6" || m == "claude-opus-4-6-20260101" {
			return "claude-opus-4-6"
		}
		return m
	}
	turns := []schema.Turn{assistantThinkingTurn("anthropic", "", "claude-opus-4-6-20260101")}
	out := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-opus-4-6", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf, CanonicalModel: canon,
	})
	if !hasContentKind(out, llm.ContentThinking) {
		t.Fatal("canonical ResponseModel fallback should treat dated snapshot as same model")
	}

	mismatch := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-sonnet-4-5", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf, CanonicalModel: canon,
	})
	if hasContentKind(mismatch, llm.ContentThinking) {
		t.Fatal("canonical fallback must still strip a genuinely different model")
	}
}

// TestExpandHistory_EmptyProvenance_ThinkingReplays covers legacy transcripts:
// a turn with no provenance replays everywhere unchanged.
func TestExpandHistory_EmptyProvenance_ThinkingReplays(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("", "", "")}
	out := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-opus-4-6", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if !hasContentKind(out, llm.ContentThinking) {
		t.Fatal("empty-provenance (legacy) thinking must remain replay-eligible")
	}
}

// --- thinking, google target ((Instance, WireID) provenance) ---

func TestExpandHistory_Google_InstanceAndWireIDProvenance(t *testing.T) {
	t.Parallel()
	googleTurn := func(instance, wireModel string) schema.Turn {
		return schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{
					GoogleInteraction: true,
					GoogleInstance:    instance,
					GoogleModel:       wireModel,
					Text:              "thought",
					Summary:           []string{"thought"},
					Signature:         "sig-g",
				}},
				{Kind: llm.ContentText, Text: "answer"},
			}},
			ResponseProvider: instance,
			ResponseProtocol: registry.ProtocolGoogle,
			ResponseModel:    wireModel,
		}
	}
	turns := []schema.Turn{googleTurn("google", "gemini-3.8-flash")}
	same := Expand(turns, Scope{
		Instance: "google", Model: "alias-to-38", WireID: "gemini-3.8-flash", Protocol: registry.ProtocolGoogle,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if !hasContentKind(same, llm.ContentThinking) {
		t.Fatal("same (Instance, WireID) including alias must replay GoogleInteraction thinking")
	}
	diffWire := Expand(turns, Scope{
		Instance: "google", Model: "gemini-4-neon", WireID: "gemini-4-neon", Protocol: registry.ProtocolGoogle,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(diffWire, llm.ContentThinking) {
		t.Fatal("different WireID on same Google instance must strip GoogleInteraction thinking")
	}
}

func TestExpandHistory_Google_DifferentProvider_ThinkingAbsent(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("anthropic", "claude-opus-4-6", "claude-opus-4-6")}
	out := Expand(turns, Scope{
		Instance: "google", Model: "gemini-3-pro", Protocol: registry.ProtocolGoogle,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(out, llm.ContentThinking) {
		t.Fatal("cross-provider thinking replayed into google; want it stripped")
	}
}

// --- thinking, openai Responses target (same-deployment only) ---
//
// openai Responses carries an opaque encrypted_content blob that only its
// issuing deployment can decrypt. A cross-deployment replay yields a 400
// "Encrypted content is not supported.", so thinking from a different provider
// is stripped; same-provider thinking (even across models) replays.

func TestExpandHistory_OpenAIResponses_SameProviderDifferentModel_ThinkingReplays(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("openai", "gpt-5.4", "gpt-5.4")}
	out := Expand(turns, Scope{
		Instance: "openai", Model: "gpt-5.6", Protocol: registry.ProtocolOpenAIResponses,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if !hasContentKind(out, llm.ContentThinking) {
		t.Fatal("openai same-provider thinking must replay across models")
	}
}

func TestExpandHistory_OpenAIResponses_DifferentProvider_ThinkingAbsent(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("anthropic", "claude-opus-4-6", "claude-opus-4-6")}
	out := Expand(turns, Scope{
		Instance: "openai", Model: "gpt-5.4", Protocol: registry.ProtocolOpenAIResponses,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(out, llm.ContentThinking) {
		t.Fatal("openai cross-provider thinking replayed; want it stripped (a bare Text projection never rides)")
	}
	if !hasContentKind(out, llm.ContentText) {
		t.Fatal("answer text must survive thinking stripping")
	}
}

// TestExpandHistory_OpenAIResponses_DifferentProvider_RedactedThinkingAbsent
// covers the redacted_thinking half of the filter loop: ContentRedThinking is
// stripped under the same !keepThinking guard as ContentThinking, but no prior
// test exercised it for the openai family.
func TestExpandHistory_OpenAIResponses_DifferentProvider_RedactedThinkingAbsent(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentRedThinking, Thinking: &llm.ThinkingData{Text: "redacted"}},
			{Kind: llm.ContentText, Text: "answer"},
		}},
		ResponseProvider: "anthropic",
	}}
	out := Expand(turns, Scope{
		Instance: "openai", Model: "gpt-5.4", Protocol: registry.ProtocolOpenAIResponses,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(out, llm.ContentRedThinking) {
		t.Fatal("openai cross-provider redacted_thinking replayed; want it stripped")
	}
	if !hasContentKind(out, llm.ContentText) {
		t.Fatal("answer text must survive redacted_thinking stripping")
	}
}

// expandHistory leaves thinking alone for ProtocolOpenAIChat: target-level
// thinking dropping runs separately in projectThinkingForTarget, not in
// Scope provenance filtering.
func TestExpandHistory_OpenAIChat_KeepsThinking(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("anthropic", "claude-opus-4-6", "claude-opus-4-6")}
	out := Expand(turns, Scope{
		Instance: "work", Model: "kimi-k2", Protocol: registry.ProtocolOpenAIChat,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if !hasContentKind(out, llm.ContentThinking) {
		t.Fatal("expandHistory must not strip thinking for OpenAIChat")
	}
}

// TestExpandHistory_RecordedProtocolBeatsInstanceLookup pins that a turn
// carrying its own ResponseProtocol is judged by that, not by what its
// instance speaks today: an instance repointed at another protocol since the
// turn was written must not make its stored thinking replay-eligible.
func TestExpandHistory_RecordedProtocolBeatsInstanceLookup(t *testing.T) {
	t.Parallel()
	turn := assistantThinkingTurn("anthropic", "claude-opus-4-6", "claude-opus-4-6")
	turn.ResponseProtocol = registry.ProtocolOpenAIChat
	turns := []schema.Turn{turn}
	out := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-opus-4-6", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(out, llm.ContentThinking) {
		t.Fatal("a turn produced over another protocol replayed; the recorded protocol must decide")
	}
}

// TestExpandHistory_UnconfiguredInstance_ThinkingAbsent covers the spec §7.5
// rule for a pre-cut-over turn whose instance is gone: with nothing to resolve
// it to, the turn is not replay-eligible.
func TestExpandHistory_UnconfiguredInstance_ThinkingAbsent(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("retired-instance", "claude-opus-4-6", "claude-opus-4-6")}
	out := Expand(turns, Scope{
		Instance: "retired-instance", Model: "claude-opus-4-6", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(out, llm.ContentThinking) {
		t.Fatal("thinking from an instance that is no longer configured replayed; want it stripped")
	}
	if !hasContentKind(out, llm.ContentText) {
		t.Fatal("answer text must survive thinking stripping")
	}
}

// --- web_search family scoping (G13) ---

func TestExpandHistory_WebSearch_SameFamilyReplays(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantWebSearchTurn("anthropic", "claude-opus-4-6")}
	out := Expand(turns, Scope{
		Instance: "anthropic-2", Model: "claude-opus-4-6", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)},
		ProtocolOf: protocolResolver(map[string]string{"anthropic": registry.ProtocolAnthropic, "anthropic-2": registry.ProtocolAnthropic}),
	})
	if !hasContentKind(out, llm.ContentWebSearch) {
		t.Fatal("web_search within the anthropic family must replay verbatim")
	}
}

// TestExpandHistory_WebSearch_AcrossAnthropicInstancesReplays pins that two
// different instances both speaking the anthropic protocol replay each other's
// raw web_search blocks verbatim: the block shape is the protocol's, so an
// anthropic-produced one is byte-compatible in a request to the kimi instance.
func TestExpandHistory_WebSearch_AcrossAnthropicInstancesReplays(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantWebSearchTurn("anthropic", "claude-opus-4-6")}
	out := Expand(turns, Scope{
		Instance: "kimi", Model: "kimi-for-coding", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)},
		ProtocolOf: protocolResolver(map[string]string{"anthropic": registry.ProtocolAnthropic, "kimi": registry.ProtocolAnthropic}),
	})
	if !hasContentKind(out, llm.ContentWebSearch) {
		t.Fatal("anthropic→kimi web_search must replay verbatim (both speak the anthropic protocol)")
	}
}

// TestExpandHistory_WebSearch_CrossFamilyDropped is the G13 case: an
// anthropic-produced raw web_search block must not land in an openai request.
func TestExpandHistory_WebSearch_CrossFamilyDropped(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantWebSearchTurn("anthropic", "claude-opus-4-6")}
	out := Expand(turns, Scope{
		Instance: "openai", Model: "gpt-5.4", Protocol: registry.ProtocolOpenAIResponses,
		Boundaries: Boundaries{InFlight: len(turns)},
		ProtocolOf: protocolResolver(map[string]string{"anthropic": registry.ProtocolAnthropic, "openai": registry.ProtocolOpenAIResponses}),
	})
	if hasContentKind(out, llm.ContentWebSearch) {
		t.Fatal("G13: cross-family web_search replayed; want the raw block dropped")
	}
	if !hasContentKind(out, llm.ContentText) {
		t.Fatal("answer text must survive web_search dropping")
	}
}

func TestExpandHistory_WebSearch_OpenAISameFamilyReplays(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantWebSearchTurn("openai", "gpt-5.4")}
	out := Expand(turns, Scope{
		Instance: "openai", Model: "gpt-5.6", Protocol: registry.ProtocolOpenAIResponses,
		Boundaries: Boundaries{InFlight: len(turns)},
		ProtocolOf: protocolResolver(map[string]string{"openai": registry.ProtocolOpenAIResponses}),
	})
	if !hasContentKind(out, llm.ContentWebSearch) {
		t.Fatal("openai↔openai web_search must replay verbatim across models")
	}
}

// --- tool_call / tool_result ids: never provenance-restricted ---

func TestExpandHistory_ToolIdsReplayVerbatim_AcrossModelChange(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "t", Signature: "sig"}},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call-123", Name: "read"}},
			}},
			ResponseProvider: "anthropic", ResponseRequestModel: "claude-opus-4-6",
		},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-123", Name: "read", Content: "ok"}},
			}},
			ResponseProvider: "anthropic", ResponseRequestModel: "claude-opus-4-6",
		},
	}
	out := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-sonnet-4-5", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(out, llm.ContentThinking) {
		t.Fatal("thinking should be stripped on the model change")
	}
	var sawCall, sawResult bool
	for _, m := range out {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolCall && p.ToolCall.ID == "call-123" {
				sawCall = true
			}
			if p.Kind == llm.ContentToolResult && p.ToolResult.ToolCallID == "call-123" {
				sawResult = true
			}
		}
	}
	if !sawCall || !sawResult {
		t.Fatalf("tool ids must replay verbatim across a model change: call=%v result=%v", sawCall, sawResult)
	}
}

// --- in-flight-turn exemption (fallback rounds keep today's semantics) ---

func TestExpandHistory_InFlightTurn_NotFiltered(t *testing.T) {
	t.Parallel()
	// A prior completed turn (index 0) on model A, then the in-flight turn's
	// same-family fallback round (index 1) on model B. Target is model A: the
	// prior turn's thinking is stripped, the in-flight fallback round's is kept.
	turns := []schema.Turn{
		assistantThinkingTurn("anthropic", "claude-sonnet-4-5", "claude-sonnet-4-5"),
		assistantThinkingTurn("anthropic", "claude-haiku-4-5", "claude-haiku-4-5"),
	}
	out := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-opus-4-6", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: 1}, ProtocolOf: replayProtocolOf,
	})
	var thinkingCount int
	for _, m := range out {
		for _, p := range m.Content {
			if p.Kind == llm.ContentThinking {
				thinkingCount++
			}
		}
	}
	if thinkingCount != 1 {
		t.Fatalf("want exactly the in-flight round's thinking kept (1), got %d", thinkingCount)
	}
}

// TestExpandHistory_StoredTranscriptUntouched confirms the rules govern the
// outgoing projection only: the input turns are not mutated, and switching back
// to the producing model restores full replay.
func TestExpandHistory_StoredTranscriptUntouched(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{assistantThinkingTurn("anthropic", "claude-opus-4-6", "claude-opus-4-6")}

	stripped := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-sonnet-4-5", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if hasContentKind(stripped, llm.ContentThinking) {
		t.Fatal("thinking should be stripped for the switched-to model")
	}
	// The stored turn's content is unchanged (still carries thinking).
	if len(turns[0].Message.Content) != 2 || turns[0].Message.Content[0].Kind != llm.ContentThinking {
		t.Fatalf("stored transcript turn was mutated by projection: %+v", turns[0].Message.Content)
	}
	// Switching back restores full replay.
	back := Expand(turns, Scope{
		Instance: "anthropic", Model: "claude-opus-4-6", Protocol: registry.ProtocolAnthropic,
		Boundaries: Boundaries{InFlight: len(turns)}, ProtocolOf: replayProtocolOf,
	})
	if !hasContentKind(back, llm.ContentThinking) {
		t.Fatal("switching back to the producing model must restore thinking replay")
	}
}

// wireNativePlain is the one reasoning item a fallback sends.
const wireNativePlain = `[{"content":[{"text":"plain","type":"reasoning_text"}],"summary":[],"type":"reasoning"}]`

func reasoningNative(text string) []llm.ResponsesReasoningPart {
	return []llm.ResponsesReasoningPart{{Type: "reasoning_text", Text: text}}
}

// responsesWire replays turns to the Responses instance and returns the reasoning
// items the endpoint receives, as JSON, with the projected messages, so a part
// the projection keeps and reasoningItem drops fails the test.
func responsesWire(t *testing.T, turns []schema.Turn, instance string, from int) (string, []llm.Message) {
	t.Helper()
	out := Expand(turns, Scope{Instance: instance, Model: "gpt-5.4",
		Protocol: registry.ProtocolOpenAIResponses, Boundaries: Boundaries{InFlight: from}, ProtocolOf: replayProtocolOf})
	res := registry.Resolved{Instance: "openai", ModelID: "gpt-5.4", WireID: "gpt-5.4", Protocol: replayProtocolOf("openai")}
	msgs := append([]llm.Message{{Role: llm.RoleUser}}, out...)
	body, err := (&responses.Protocol{}).BuildBody(llm.ShapeRequest(llm.Request{Model: "gpt-5.4", Messages: msgs}, res), res)
	if err != nil {
		t.Fatalf("BuildBody: %v", err)
	}
	var items []any
	for _, it := range body["input"].([]any) {
		if m, ok := it.(map[string]any); ok && m["type"] == "reasoning" {
			items = append(items, m)
		}
	}
	b, _ := json.Marshal(items)
	return string(b), out
}

// TestAnthropicPrimaryToResponsesFallbackKeepsPlaintextWithoutSignature: on a
// fallback to Responses a foreign Responses turn's native plaintext rides the
// wire without its blob, while an Anthropic turn's bare text and signature drop.
func TestAnthropicPrimaryToResponsesFallbackKeepsPlaintextWithoutSignature(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, ResponseProvider: "openai-other", ResponseProtocol: registry.ProtocolOpenAIResponses,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{EncryptedContent: "enc_other",
					ResponsesContentParts: reasoningNative("plain")}}, {Kind: llm.ContentText, Text: "answer"}}}},
		{Kind: schema.TurnAssistant, ResponseProvider: "anthropic", Message: llm.Message{Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "thought", Signature: "sig_anth"}}, {Kind: llm.ContentText, Text: "answer"}}}},
	}
	wire, out := responsesWire(t, turns, "openai", len(turns))
	if wire != wireNativePlain {
		t.Fatalf("wire reasoning = %s, want %s: the native plaintext rides, the foreign bare text does not", wire, wireNativePlain)
	}
	if kept := hasContentKind(out, llm.ContentThinking); !kept {
		t.Fatal("the projection must keep the Responses turn's portable plaintext, matching the wire")
	}
}

// A Google producer's grounding is never replayed, even to a Google target
// speaking the same protocol: the raw payload is Google-only and its grounded
// output text is replaced rather than sent as the model's own prose.
func TestExpandHistory_WebSearch_GoogleProducerNeverReplays(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{Query: "q"}},
			{Kind: llm.ContentText, Text: "grounded text"},
		}},
		ResponseProvider: "google",
		ResponseProtocol: registry.ProtocolGoogle,
	}}
	scope := Scope{
		Instance:   "google",
		Model:      "gemini-3-pro",
		Protocol:   registry.ProtocolGoogle,
		Boundaries: Boundaries{InFlight: len(turns)},
		ProtocolOf: func(string) string { return registry.ProtocolGoogle },
	}
	if scope.WebSearchReplayEligible(turns[0]) {
		t.Fatal("WebSearchReplayEligible returned true for ProtocolGoogle producer")
	}
	out := Expand(turns, scope)
	if hasContentKind(out, llm.ContentWebSearch) {
		t.Fatal("ContentWebSearch replayed on same-protocol ProtocolGoogle Expand")
	}
	if len(out) != 1 || strings.TrimSpace(out[0].Text()) == "" || strings.Contains(out[0].Text(), "grounded text") {
		t.Fatalf("expanded text = %q, want non-empty omitted replacement without original grounded text", out[0].Text())
	}
}

// TestCrossInstanceResponsesStripsOpaqueBlobKeepsNativePlaintext pins #6891 and
// #6970: a Responses item replayed to another deployment keeps its native
// plaintext and no foreign blob or provider-issued item id, so it cannot 400
// with "Encrypted content is not supported" or name an item the target never
// issued, while the issuer still sends its own id.
func TestCrossInstanceResponsesStripsOpaqueBlobKeepsNativePlaintext(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{{Kind: schema.TurnAssistant, ResponseProvider: "openai-a", ResponseProtocol: registry.ProtocolOpenAIResponses,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{ID: "rs_foreign", EncryptedContent: "enc_A", ResponsesContentParts: reasoningNative("plain")}},
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{EncryptedContent: "enc_only"}}, {Kind: llm.ContentText, Text: "answer"}}}}}
	wire, out := responsesWire(t, turns, "openai-b", len(turns))
	if wire != wireNativePlain {
		t.Fatalf("wire reasoning = %s, want %s: the plaintext replays verbatim and no blob rides", wire, wireNativePlain)
	}
	if !hasContentKind(out, llm.ContentText) {
		t.Fatal("answer text must survive the strip")
	}
	// The issuer keeps its own blobs, so the strip is bound to provenance.
	issuer, _ := responsesWire(t, turns, "openai-a", len(turns))
	if issuer == wireNativePlain {
		t.Fatalf("the issuer must keep its own blobs, not the bare plaintext: %s", issuer)
	}
	if !strings.Contains(issuer, `"id":"rs_foreign"`) || !strings.Contains(issuer, `"encrypted_content":"enc_A"`) {
		t.Fatalf("the issuer must keep its own item id and blob: %s", issuer)
	}

	// Pressure prices that same wire: the foreign target bills the native
	// plaintext only, while the issuer pays for its own item id and blobs.
	for _, tc := range []struct {
		instance string
		tokens   int
	}{
		{"openai-b", (len("plain") + len("answer")) / 4},
		{"openai-a", (len("rs_foreign") + len("enc_A") + len("enc_only") + len("answer")) / 4},
	} {
		res := registry.Resolved{Instance: tc.instance, ModelID: "gpt-5.4", WireID: "gpt-5.4", Protocol: registry.ProtocolOpenAIResponses}
		cm := contextmgr.NewManager(provider.FromResolved(res, nil), nil, nil)
		if got := cm.EstimateUsage(turns, 0).Used; got != tc.tokens {
			t.Fatalf("pressure for %s = %d tokens, want %d: price what the wire sends", tc.instance, got, tc.tokens)
		}
	}
}
