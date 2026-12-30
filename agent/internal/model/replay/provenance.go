package replay

import (
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// DropsReplayedThinking reports whether the outgoing target takes no replayed
// assistant thinking, per llm.ReplaysAssistantThinking — the one policy the
// token estimate also uses. Only a chat row declared reasoning = false drops it.
func DropsReplayedThinking(p *provider.Profile) bool {
	return p != nil && !llm.ReplaysAssistantThinking(p.Resolved())
}

// ProjectThinkingForTarget returns messages with the target's thinking-replay
// policy applied: a target that does not replay assistant thinking drops it,
// while every reasoning-capable row keeps its messages. The untrimmed source
// lets each fallback apply its own policy (#4563).
func ProjectThinkingForTarget(profile *provider.Profile, messages []llm.Message) []llm.Message {
	if !DropsReplayedThinking(profile) {
		return messages
	}
	// Allocate only when a message carries thinking to trim: a reasoning = false
	// chat row reaches here on every request, so a copy up front is a list paid
	// for a walk that changes nothing (#6448).
	trims := false
	for _, message := range messages {
		if llm.TrimsThinkingForReplay(message, true) {
			trims = true
			break
		}
	}
	if !trims {
		return messages
	}
	out := append([]llm.Message(nil), messages...)
	for i := range out {
		out[i] = llm.TrimThinkingForReplayMessage(out[i], true)
	}
	return out
}

// ThinkingReplayEligible reports whether a completed prior turn's
// thinking/redacted_thinking blocks may replay into the outgoing request.
// Empty provenance (legacy transcripts) is always eligible. An anthropic
// target requires an exact (instance, requested model) match (closes G12). A
// Google-produced turn is only eligible for a ProtocolGoogle target matching
// the same instance (and individual GoogleInteraction thought parts are gated
// on ReplayableGoogleThoughtFor(Instance, WireID) in projectThinkingPart).
// openai-responses targets require the same instance. An openai-chat target
// takes the default branch and replays verbatim; unknown protocols keep their
// builder guard.
func (rs Scope) ThinkingReplayEligible(t schema.Turn) bool {
	if strings.TrimSpace(t.ResponseProvider) == "" {
		return true
	}
	producer := rs.ProducerProtocol(t)
	if producer == registry.ProtocolGoogle {
		return rs.Protocol == registry.ProtocolGoogle &&
			rs.Instance != "" && rs.WireID != "" &&
			rs.Instance == t.ResponseProvider
	}
	switch rs.Protocol {
	case registry.ProtocolAnthropic:
		return producer == rs.Protocol && rs.Instance == t.ResponseProvider && rs.RequestedModelMatches(t)
	case registry.ProtocolGoogle:
		return false
	case registry.ProtocolOpenAIResponses:
		return producer == rs.Protocol && rs.Instance == t.ResponseProvider
	default:
		return true
	}
}

// RequestedModelMatches compares the outgoing requested model against the
// producing turn's, in requested-model space (ResponseRequestModel), falling
// back to canonicalized ResponseModel when the request-model field is empty.
func (rs Scope) RequestedModelMatches(t schema.Turn) bool {
	if rm := strings.TrimSpace(t.ResponseRequestModel); rm != "" {
		return strings.TrimSpace(rs.Model) == rm
	}
	return rs.Canonicalize(rs.Model) == rs.Canonicalize(t.ResponseModel)
}

func (rs Scope) Canonicalize(model string) string {
	if rs.CanonicalModel != nil {
		return rs.CanonicalModel(model)
	}
	return strings.TrimSpace(model)
}

// WebSearchReplayEligible reports whether a completed prior turn's web_search
// raw blocks may replay verbatim. Empty provenance is eligible; otherwise the
// producing protocol must match the target's — across protocols the raw
// payload is foreign JSON and is dropped (G13). ProtocolGoogle Grounding
// results are never replayed to any target, including ProtocolGoogle itself.
func (rs Scope) WebSearchReplayEligible(t schema.Turn) bool {
	if rs.ProducerProtocol(t) == registry.ProtocolGoogle {
		return false
	}
	if strings.TrimSpace(t.ResponseProvider) == "" {
		return true
	}
	return rs.ProducerProtocol(t) == rs.Protocol
}

const (
	omittedGoogleGroundedOutputText = "[historical grounded output omitted from model replay]"
	omittedGoogleToolInputJSON      = `{"_omitted":"[historical grounded tool input omitted from model replay]"}`
	OmittedWebSearchToolOutputText  = "[historical web_search output omitted from model replay]"
)

func (rs Scope) OmitsLegacyWebSearchTool(inFlight bool) bool {
	return rs.Active() && !inFlight && rs.ResultToolName != "web_search"
}

func omitLegacyWebSearchToolCall(tc *llm.ToolCallData) *llm.ToolCallData {
	cloned := *tc
	cloned.Arguments = json.RawMessage(omittedGoogleToolInputJSON)
	cloned.ParsedArguments = nil
	cloned.ArgumentsSpelling = ""
	cloned.RawArguments = ""
	return &cloned
}

// ProjectThinkingPart applies the N4 provenance rule to one content part.
// provenanceKeeps is the per-turn eligibility; false drops every thinking part,
// except that a Responses target keeps the portable plaintext of a foreign turn
// without its opaque state. Google Interactions thoughts require matching
// (Instance, WireID) provenance, and non-Interactions thinking parts drop on
// ProtocolGoogle targets. Otherwise the part returns unchanged; target-level
// thinking dropping runs separately in projectThinkingForTarget.
func (rs Scope) ProjectThinkingPart(p llm.ContentPart, provenanceKeeps bool) (llm.ContentPart, bool) {
	if p.Kind != llm.ContentThinking && p.Kind != llm.ContentRedThinking {
		return p, false
	}
	if rs.Active() && p.Thinking != nil && p.Thinking.GoogleInteraction {
		if rs.Protocol != registry.ProtocolGoogle || p.Kind != llm.ContentThinking || !p.Thinking.ReplayableGoogleThoughtFor(rs.Instance, rs.WireID) {
			return p, true
		}
		return p, false
	}
	if rs.Active() && rs.Protocol == registry.ProtocolGoogle {
		return p, true
	}
	if !provenanceKeeps {
		if rs.Protocol != registry.ProtocolOpenAIResponses {
			return p, true
		}
		return llm.StripOpaqueThinkingForCrossProvider(p)
	}
	return p, false
}

// ProjectTurnMessage returns t.Message with voice presentation, frame escaping,
// and provider/model-scoped content filtered per the N4 rules for the scope.
// An inactive scope returns the frame-escaped message without provenance
// filtering. In-flight turns keep the N4 exemption for non-Google producers,
// while Google Interactions thoughts always require matching
// (Instance, WireID) provenance. Completed ProtocolGoogle Grounding outputs,
// web_search parts, and legacy unprefixed web_search tool pairs are omitted
// when projecting prior turns. Target-level thinking dropping runs separately
// in projectThinkingForTarget.
//
// Image and non-web_search tool content is never touched. Text content is
// copied as stored (apart from prior ProtocolGoogle grounded output omission)
// except on the turns whose author is the model or another agent: that prose
// has the frames it could forge escaped in the request copy only
// (EscapeTurnFrames), so a stored turn keeps the bytes its author wrote. A
// reply the person typed, including one no record stamped and a fork's
// inherited unknown-authorship copy, is never rewritten.
// The opening task another agent assigned this session frames instead:
// frameAgentSessionTask wraps it as a machinery part the harness composed.
func (rs Scope) ProjectTurnMessage(t schema.Turn, inFlight bool) llm.Message {
	t.Message = EscapeTurnFrames(t, frameAgentSessionTask(t, ProjectFileOnlyUserInput(t, ProjectVoicePresentation(t))))
	if !rs.Active() {
		return t.Message
	}
	provenanceKeepsThinking := true
	keepWebSearch := true
	omitGoogleGroundedText := false
	if !inFlight {
		provenanceKeepsThinking = rs.ThinkingReplayEligible(t)
		keepWebSearch = rs.WebSearchReplayEligible(t)
		omitGoogleGroundedText = !keepWebSearch && t.Kind == schema.TurnAssistant &&
			rs.ProducerProtocol(t) == registry.ProtocolGoogle &&
			ResponseHasServerWebSearch(t.Message.Content)
	}
	omitLegacyWebSearchTool := rs.OmitsLegacyWebSearchTool(inFlight)
	// Allocate only when a part actually has to change or drop.
	needsFilter := false
	for _, p := range t.Message.Content {
		switch p.Kind {
		case llm.ContentThinking, llm.ContentRedThinking:
			if np, drop := rs.ProjectThinkingPart(p, provenanceKeepsThinking); drop || np.Thinking != p.Thinking {
				needsFilter = true
			}
		case llm.ContentWebSearch:
			if !keepWebSearch {
				needsFilter = true
			}
		case llm.ContentText:
			if omitGoogleGroundedText && p.Text != "" {
				needsFilter = true
			}
		case llm.ContentToolCall:
			if omitLegacyWebSearchTool && p.ToolCall != nil && p.ToolCall.Name == "web_search" {
				needsFilter = true
			}
		case llm.ContentToolResult:
			if omitLegacyWebSearchTool && p.ToolResult != nil && p.ToolResult.Name == "web_search" {
				needsFilter = true
			}
		}
		if needsFilter {
			break
		}
	}
	if !needsFilter {
		return t.Message
	}
	filtered := make([]llm.ContentPart, 0, len(t.Message.Content))
	for _, p := range t.Message.Content {
		switch p.Kind {
		case llm.ContentThinking, llm.ContentRedThinking:
			np, drop := rs.ProjectThinkingPart(p, provenanceKeepsThinking)
			if drop {
				continue
			}
			p = np
		case llm.ContentWebSearch:
			if !keepWebSearch {
				continue
			}
		case llm.ContentText:
			if omitGoogleGroundedText && p.Text != "" {
				p.Text = omittedGoogleGroundedOutputText
			}
		case llm.ContentToolCall:
			if omitLegacyWebSearchTool && p.ToolCall != nil && p.ToolCall.Name == "web_search" {
				p.ToolCall = omitLegacyWebSearchToolCall(p.ToolCall)
			}
		case llm.ContentToolResult:
			if omitLegacyWebSearchTool && p.ToolResult != nil && p.ToolResult.Name == "web_search" {
				tr := *p.ToolResult
				tr.Content = OmittedWebSearchToolOutputText
				p.ToolResult = &tr
			}
		}
		filtered = append(filtered, p)
	}
	msg := t.Message
	msg.Content = filtered
	return msg
}
