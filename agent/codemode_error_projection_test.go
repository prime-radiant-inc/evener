package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestNestedStructuredErrorUsesDirectOutputLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	const toolName = "structured_error_probe"
	big := strings.Repeat("e", 2000)
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        toolName,
			Description: "test tool returning a structured error",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		ReadOnly: true,
		Limit:    schema.ToolOutputLimit{MaxChars: 200, Strategy: schema.TruncHeadTail},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return tool.StructuredResult{
				Output: big,
				Value:  map[string]any{"output": big, "exit_code": 7},
			}, errors.New("probe failed")
		},
	}); err != nil {
		t.Fatalf("register %s: %v", toolName, err)
	}
	host := sess.newCodeBridgeHost(tripwireCtx(t), "outer-cap-err", "cell-cap-err", &nestedCallScheduler{})
	got := host.ExecTool(tripwireCtx(t), codemode.BridgeToolRequest{
		CallID: "hc-cap-err",
		Name:   toolName,
		Args:   json.RawMessage(`{}`),
	})
	if got.OK {
		t.Fatal("ExecTool(error probe) OK = true, want false")
	}
	valMap, ok := got.StructuredError.(map[string]any)
	if !ok {
		t.Fatalf("StructuredError type = %T, want map[string]any", got.StructuredError)
	}
	output, _ := valMap["output"].(string)
	want, _ := tool.ApplyOutputLimit(big, schema.ToolOutputLimit{MaxChars: 200, Strategy: schema.TruncHeadTail})
	if output != want {
		t.Fatalf("error output = %q, want direct bounded form %q", output, want)
	}
	if truncated, _ := valMap["truncated"].(bool); !truncated {
		t.Fatalf("StructuredError[truncated] = %v, want true", valMap["truncated"])
	}
	if code, _ := valMap["exit_code"].(int); code != 7 {
		t.Fatalf("StructuredError[exit_code] = %v, want preserved machine field 7", valMap["exit_code"])
	}
}
