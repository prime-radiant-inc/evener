package model

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// TestUnrepresentableContentKinds_ProtocolTable pins the per-protocol policy so
// the switch preflight and the request builders cannot drift: every protocol
// whose builder hard-errors or silently drops a kind must be named here.
func TestUnrepresentableContentKinds_ProtocolTable(t *testing.T) {
	t.Parallel()
	doc := llm.ContentDocument
	aud := llm.ContentAudio
	both := map[llm.ContentKind]bool{doc: true, aud: true}
	audioOnly := map[llm.ContentKind]bool{aud: true}
	cases := []struct {
		protocol string
		want     map[llm.ContentKind]bool
	}{
		{registry.ProtocolAnthropic, audioOnly},
		{registry.ProtocolGoogle, both},
		{registry.ProtocolOpenAIChat, both},
		{registry.ProtocolOpenAIResponses, audioOnly},
		{"some-future-protocol", nil},
	}
	for _, tc := range cases {
		got := unrepresentableContentKinds(tc.protocol)
		if len(got) != len(tc.want) {
			t.Errorf("unrepresentableContentKinds(%q) = %v, want %v", tc.protocol, got, tc.want)
			continue
		}
		for k, v := range tc.want {
			if got[k] != v {
				t.Errorf("unrepresentableContentKinds(%q)[%v] = %v, want %v", tc.protocol, k, got[k], v)
			}
		}
	}
}

// TestUnrepresentableHistoryKinds_UnknownProtocol covers the early return
// when unrepresentableContentKinds returns nil for a protocol with no
// restricted kinds.
func TestUnrepresentableHistoryKinds_UnknownProtocol(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{{
		Message: llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentPart{
				{Kind: llm.ContentDocument, Text: "test"},
			},
		},
	}}
	got := UnrepresentableHistoryKinds(history, "unknown-protocol")
	if got != nil {
		t.Fatalf("expected nil for an unknown protocol, got %v", got)
	}
}
