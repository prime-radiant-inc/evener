package llm_test

import (
	"testing"

	"primeradiant.com/evener/llm/internal/transporttest"
	"primeradiant.com/evener/llm/registry"
)

// TestVendorWireCaptureProvenance pins the wrapper-factory guarantee for the
// registry: a vendor id reached over a protocol — including one whose protocol
// is not the vendor's own (spec §14.1's OpenRouter-over-Anthropic recipe) — and
// an instance that takes the curated vendor id as its own name each record
// exactly one core attempt, under the instance's own name.
func TestVendorWireCaptureProvenance(t *testing.T) {
	// Not parallel: useWireHTTPClient swaps the default protocols' HTTP client seam.
	const (
		chatCompletionsBody = `{"id":"chatcmpl-1","model":"glm-test","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
		anthropicBody       = `{"id":"msg_1","model":"claude-test","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
		curatedBody         = `{"id":"chatcmpl-1","model":"wrapper-test","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	)
	tests := []struct {
		name     string
		instance string
		base     string
		protocol string
		model    string
		path     string
		body     string
		groupID  string
	}{
		{name: "chat-completions vendor", instance: "glm-wire", base: "zai", protocol: registry.ProtocolOpenAIChat, model: "glm-test", path: "/chat/completions", body: chatCompletionsBody, groupID: "ag_wrapper_glm-wire"},
		{name: "anthropic-protocol vendor", instance: "openrouter-anthropic-wire", base: "openrouter", protocol: registry.ProtocolAnthropic, model: "claude-test", path: "/messages", body: anthropicBody, groupID: "ag_wrapper_openrouter-anthropic-wire"},
		{name: "curated vendor zai", instance: "zai", base: "zai", protocol: registry.ProtocolOpenAIChat, model: "wrapper-test", body: curatedBody, groupID: "ag_default_wrapper_zai"},
		{name: "curated vendor moonshotai", instance: "moonshotai", base: "moonshotai", protocol: registry.ProtocolOpenAIChat, model: "wrapper-test", body: curatedBody, groupID: "ag_default_wrapper_moonshotai"},
		{name: "curated vendor ollama", instance: "ollama", base: "ollama", protocol: registry.ProtocolOpenAIChat, model: "wrapper-test", body: curatedBody, groupID: "ag_default_wrapper_ollama"},
		{name: "curated vendor openrouter", instance: "openrouter", base: "openrouter", protocol: registry.ProtocolOpenAIChat, model: "wrapper-test", body: curatedBody, groupID: "ag_default_wrapper_openrouter"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newProviderJSONServer(t, tt.path, tt.body)
			provider := wireProvider{name: tt.instance, protocol: tt.protocol, base: tt.base}
			client := provider.wireClient(t, server.URL, server.Client(), nil)

			sink := &transporttest.CaptureSink{}
			ctx := attemptContext(tt.groupID, sink)
			response, err := client.Complete(ctx, providerRequest(tt.instance, tt.model))
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if response.Text() != "hello" {
				t.Fatalf("response text = %q, want hello", response.Text())
			}

			attempts := sink.Records()
			if len(attempts) != 1 {
				t.Fatalf("canonical attempts = %d, want exactly 1 inherited core attempt", len(attempts))
			}
			attempt := attempts[0]
			if attempt.AttemptGroupID != tt.groupID || attempt.AttemptIndex != 1 {
				t.Fatalf("attempt group/index = %q/%d, want %q/1", attempt.AttemptGroupID, attempt.AttemptIndex, tt.groupID)
			}
			if attempt.ProviderInstance != tt.instance {
				t.Fatalf("provider instance = %q, want instance %q", attempt.ProviderInstance, tt.instance)
			}
		})
	}
}
