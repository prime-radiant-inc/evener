package agent

import (
	"context"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
)

// web_fetch checks the session's network policy before it reaches its
// dependency: a sandbox with the network off must never see the request, and
// every other environment passes the call through untouched.
func TestWebFetchHandlerReachesItsDependencyOnlyWhenEgressIsAllowed(t *testing.T) {
	t.Parallel()
	const fetchURL = "https://fixture.invalid/page"
	const question = "what is on the page"
	for _, tc := range []struct {
		name       string
		env        execenv.ExecutionEnvironment
		wantDenied bool
	}{
		{name: "environment without a kernel wrapper", env: &agenttest.DenyEnv{WorkDir: "/egress"}},
		{name: "unsandboxed local environment", env: execenv.NewLocalExecutionEnvironment(t.TempDir())},
		{name: "sandbox with network on", env: netEnv(t, true)},
		{name: "sandbox with network off", env: netEnv(t, false), wantDenied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls int
			deps := &toolDeps{web: webDeps{
				fetch: func(_ context.Context, gotURL, gotQuestion string) (any, error) {
					calls++
					if gotURL != fetchURL || gotQuestion != question {
						t.Errorf("fetch args = (%q, %q), want (%q, %q)", gotURL, gotQuestion, fetchURL, question)
					}
					return "fetched", nil
				},
			}}
			reg := tool.NewRegistry()
			registerWebTools(reg, deps)
			raw, err := json.Marshal(map[string]any{"url": fetchURL, "question": question, "intent": "inspect the page"})
			if err != nil {
				t.Fatal(err)
			}
			result := reg.ExecuteCall(context.Background(), tc.env, llm.ToolCallData{
				ID: "fetch-1", Name: "web_fetch", Arguments: raw, Type: "function",
			})
			if tc.wantDenied {
				denial, ok := sandbox.AsDenied(result.Err)
				if !result.IsError || !ok || denial.Tool != "web_fetch" || denial.Mode != sandbox.ModeWorkspaceWrite {
					t.Fatalf("net-off result = %#v, denial = %#v (ok=%v), want a web_fetch denial under the workspace-write mode", result, denial, ok)
				}
				if calls != 0 {
					t.Fatalf("net-off web_fetch reached its dependency %d times", calls)
				}
				return
			}
			if result.IsError || result.Err != nil || result.FullOutput != "fetched" || calls != 1 {
				t.Fatalf("allowed result = %#v with %d dependency calls, want output fetched after exactly one call", result, calls)
			}
		})
	}
}
