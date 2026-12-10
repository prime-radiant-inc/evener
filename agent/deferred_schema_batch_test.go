package agent

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func TestDeferredSchemaRecoverySharesBatchWithSiblings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		label, name, args string
		lookup            bool
		wantAuto          int
	}{
		{"parallel failures", "job_status", `{}`, false, 1},
		{"parallel lookup", "job_status", `{}`, true, 0},
		{"lookup after serial failure", "manage_worktree", `{"operation":"bogus"}`, true, 0},
	} {
		t.Run(tc.label, func(t *testing.T) {
			dir := t.TempDir()
			initGitRepo(t, dir)
			calls := []llm.ToolCallData{
				{ID: "invalid-1", Name: tc.name, Arguments: json.RawMessage(tc.args)},
				{ID: "invalid-2", Name: tc.name, Arguments: json.RawMessage(tc.args)},
			}
			if tc.lookup {
				args, err := json.Marshal(map[string]any{"names": []string{tc.name}, "intent": "Checking the schema"})
				if err != nil {
					t.Fatal(err)
				}
				calls = append(calls, llm.ToolCallData{ID: "lookup", Name: "tool_search", Arguments: args})
			}
			adapter := newFakeAdapter("openai",
				func(llm.Request) llm.Response { return agenttest.ToolCallResponse(calls...) },
				func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
			)
			sess := newSession(t, withDir(dir), withAdapter(adapter), withStateDir(t.TempDir()), withEnvironmentSnapshot())
			if _, err := sess.ProcessInput(tripwireCtx(t), "try the batch", nil); err != nil {
				t.Fatal(err)
			}
			reqs := adapter.Requests()
			if len(reqs) != 2 {
				t.Fatalf("got %d requests, want 2", len(reqs))
			}
			req := reqs[1]
			auto := len(requestNoticeSchemas(req, tc.name))
			for _, call := range calls {
				result, ok := liveDelegateToolResult(req, call.ID)
				if !ok || result.IsError != (call.ID != "lookup") {
					t.Fatalf("fixture: %s present=%t IsError=%t", call.ID, ok, result.IsError)
				}
				text, _ := result.Content.(string)
				n := len(schemaItemsInText(text, tc.name))
				if call.ID == "lookup" {
					if n != 1 {
						t.Fatalf("explicit lookup returned %d items, want 1", n)
					}
				} else {
					auto += n
				}
			}
			if auto != tc.wantAuto {
				t.Errorf("got %d automatic definitions in the batch, want %d", auto, tc.wantAuto)
			}
		})
	}
}
