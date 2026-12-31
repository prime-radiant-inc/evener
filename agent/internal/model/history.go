package model

import (
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// unrepresentableContentKinds is the spec's per-protocol policy table
// (docs/superpowers/specs/2026-07-12-model-switching-design.md, "Unrepresentable
// history") for content kinds a target's request builder cannot faithfully
// carry in at least one role. It keys on the wire protocol because the
// restriction belongs to the request builder: a protocol misfiled here whose
// builder hard-errors on the kind would brick every subsequent turn.
//
// Google rejects audio and non-user documents. OpenAI Chat carries user
// documents as a file part but silently drops audio and non-user documents.
// Anthropic and OpenAI Responses carry documents but reject audio.
// User-document delivery is checked separately below.
func unrepresentableContentKinds(protocol string) map[llm.ContentKind]bool {
	switch protocol {
	case registry.ProtocolGoogle, registry.ProtocolOpenAIChat:
		return map[llm.ContentKind]bool{llm.ContentDocument: true, llm.ContentAudio: true}
	case registry.ProtocolAnthropic, registry.ProtocolOpenAIResponses:
		return map[llm.ContentKind]bool{llm.ContentAudio: true}
	default:
		return nil
	}
}

// UnrepresentableHistoryKinds scans history for content kinds the target
// protocol's request builder cannot faithfully carry (per
// unrepresentableContentKinds), returning the distinct offending kinds in
// first-seen order. Returns nil when the target has no restricted kinds or
// none appear in history.
func UnrepresentableHistoryKinds(history []schema.Turn, protocol string) []llm.ContentKind {
	restricted := unrepresentableContentKinds(protocol)
	if len(restricted) == 0 {
		return nil
	}
	seen := make(map[llm.ContentKind]bool, len(restricted))
	var out []llm.ContentKind
	for _, t := range history {
		for _, p := range t.Message.Content {
			if p.Kind == llm.ContentDocument && t.Message.Role == llm.RoleUser && llm.DeliversUserMessageDocuments(registry.Resolved{Protocol: protocol}, p.Document) {
				continue
			}
			if restricted[p.Kind] && !seen[p.Kind] {
				seen[p.Kind] = true
				out = append(out, p.Kind)
			}
		}
	}
	return out
}
