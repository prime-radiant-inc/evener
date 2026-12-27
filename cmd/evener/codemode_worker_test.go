package main

import (
	"context"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// requireRealCodeWorker skips tests that need the OS-sandboxed code worker on
// platforms where it is not built.
func requireRealCodeWorker(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("OS code-worker sandbox supported on linux/darwin only")
	}
}

// realCodeWorkerCommand returns the argv that self-executes this test binary
// as the real QuickJS worker.
func realCodeWorkerCommand(t *testing.T) []string {
	t.Helper()
	exePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return []string{exePath, "_code-worker"}
}

// realWorkerClient registers prov on a fresh client and returns the profile
// the real-worker code-mode tests run against.
func realWorkerClient(prov llm.ProviderAdapter) (*llm.Client, *provider.Profile) {
	client := llm.NewClient()
	client.Register(prov)
	return client, provider.NewOpenAIProfile("gpt-test")
}

// newRealWorkerSession opens a code-mode session backed by the real QuickJS
// worker, storing its state in stateDir.
func newRealWorkerSession(t *testing.T, client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, stateDir string) *agent.Session {
	t.Helper()
	sess, err := agent.NewSession(client, profile, env, agent.SessionConfig{
		StateDir:          stateDir,
		CodeMode:          true,
		CodeWorkerCommand: realCodeWorkerCommand(t),
		ForceRealIO:       true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

// restoreRealWorkerSession restores sessionID from stateDir onto a real
// QuickJS worker.
func restoreRealWorkerSession(t *testing.T, client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, stateDir, sessionID string) *agent.Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	sess, err := agent.RestoreSessionFromMetaWithConfig(client, profile, env, meta, agent.RestoreSessionConfig{
		StateDir:          stateDir,
		CodeWorkerCommand: realCodeWorkerCommand(t),
		ForceRealIO:       true,
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	return sess
}

// lastToolResultText returns the tool-result text of the most recent message
// that carries one.
func lastToolResultText(messages []llm.Message) string {
	var got strings.Builder
	for i := len(messages) - 1; i >= 0 && got.Len() == 0; i-- {
		for _, p := range messages[i].Content {
			if p.ToolResult != nil {
				if s, ok := p.ToolResult.Content.(string); ok {
					got.WriteString(s)
				}
			}
		}
	}
	return got.String()
}

// collectToolResult answers the scripted model turn with the tool result
// already delivered in the request.
func collectToolResult(req llm.Request) llm.Response {
	return scriptedCommunicate(lastToolResultText(req.Messages))
}

// toolResultTextForCall returns the tool-result text for callID, scanning from
// the newest message backward.
func toolResultTextForCall(messages []llm.Message, callID string) string {
	for _, msg := range slices.Backward(messages) {
		for _, p := range msg.Content {
			if p.ToolResult != nil && p.ToolResult.ToolCallID == callID {
				if s, ok := p.ToolResult.Content.(string); ok {
					return s
				}
			}
		}
	}
	return ""
}

// runCodeCell runs one run_code cell in a fresh real-worker session and
// returns the tool result delivered to the scripted model.
func runCodeCell(t *testing.T, env execenv.ExecutionEnvironment, code string) string {
	t.Helper()
	var cellResult string
	prov := &scriptedProvider{
		name: "openai",
		steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return scriptedToolCalls(scriptedRunCodeCall("rc-cell", code))
			},
			func(req llm.Request) llm.Response {
				cellResult = lastToolResultText(req.Messages)
				return scriptedCommunicate(cellResult)
			},
		},
	}
	client, profile := realWorkerClient(prov)
	sess := newRealWorkerSession(t, client, profile, env, t.TempDir())
	defer sess.Close()
	if _, err := sess.ProcessInput(context.Background(), "run code cell", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	return cellResult
}
