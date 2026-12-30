package agent

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

// Provider-native web search (the server-side web egress the provider runs for
// the model) is part of the tool plane net=off governs. Under net=off the model
// request must NOT carry WebSearch=true even when the profile supports it, else
// egress leaks through a path the user cannot inspect.
func TestBuildModelRequest_NetOffDisablesProviderWebSearch(t *testing.T) {
	t.Parallel()
	profile := provider.NewOpenAIProfile("gpt-5") // SupportsWebSearch() == true
	if !profile.SupportsWebSearch() {
		t.Fatal("fixture profile must support web search")
	}
	msgs := []llm.Message{llm.User("hi")}

	off := &Session{env: agenttest.NetworkEnv(t, false)}
	if off.buildModelRequest(profile, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("net=off must disable provider-native web search even when the profile supports it")
	}

	on := &Session{env: agenttest.NetworkEnv(t, true)}
	if !on.buildModelRequest(profile, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("net=on must keep provider-native web search available")
	}

	// Unsandboxed: the profile capability passes through unchanged (byte-identical).
	plain := &Session{env: execenv.NewLocalExecutionEnvironment(t.TempDir())}
	if !plain.buildModelRequest(profile, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("an unsandboxed session must pass the profile web-search capability through unchanged")
	}

	google := withWebSearch(newGeminiProfile("gemini-3-pro"), true)
	if on.buildModelRequest(google, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("ProtocolGoogle must never set req.WebSearch=true even when net=on and profile supports web search")
	}
	if plain.buildModelRequest(google, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("ProtocolGoogle must never set req.WebSearch=true even when unsandboxed and profile supports web search")
	}
}
