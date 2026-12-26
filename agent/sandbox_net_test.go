package agent

import (
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/llm"
)

func netEnv(t *testing.T, netOn bool) *execenv.LocalExecutionEnvironment {
	t.Helper()
	home := t.TempDir()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	net := netOn
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net},
		sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true},
		cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, "/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(cwd)
	env.Sandbox = &rp
	env.Wrapper = w
	return env
}

func TestNetOffDisablesToolEgress(t *testing.T) {
	t.Parallel()
	off := netEnv(t, false)
	for _, tool := range []string{"web_fetch", "web_search"} {
		err := egressDeniedByNet(off, tool)
		if err == nil {
			t.Errorf("%s must be denied under net=off", tool)
			continue
		}
		var de *sandbox.DeniedError
		if !errors.As(err, &de) {
			t.Errorf("%s denial must be a *sandbox.DeniedError, got %T", tool, err)
			continue
		}
		if de.Tool != tool {
			t.Errorf("denial Tool = %q, want %q", de.Tool, tool)
		}
		// The reason names no CLI flag (a per-delegate box never set one) and tells
		// the model the box is fixed so it stops retrying.
		if strings.Contains(de.Reason, "--sandbox-net") {
			t.Errorf("%s denial must not name a CLI flag, got reason %q", tool, de.Reason)
		}
		if !strings.Contains(de.Reason, "fixed for the session") {
			t.Errorf("%s denial must announce the fixed policy, got reason %q", tool, de.Reason)
		}
	}
}

func TestNetOnAllowsToolEgress(t *testing.T) {
	t.Parallel()
	on := netEnv(t, true)
	if err := egressDeniedByNet(on, "web_fetch"); err != nil {
		t.Errorf("net=on must allow tool egress, got %v", err)
	}
}

func TestUnsandboxedAllowsToolEgress(t *testing.T) {
	t.Parallel()
	// A plain (non-sandboxed) env must never gate egress — byte-identical behavior.
	plain := execenv.NewLocalExecutionEnvironment(t.TempDir())
	if err := egressDeniedByNet(plain, "web_fetch"); err != nil {
		t.Errorf("an unsandboxed env must not gate egress, got %v", err)
	}
}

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

	off := &Session{env: netEnv(t, false)}
	if off.buildModelRequest(profile, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("net=off must disable provider-native web search even when the profile supports it")
	}

	on := &Session{env: netEnv(t, true)}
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
