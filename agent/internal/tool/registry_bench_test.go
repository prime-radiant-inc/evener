package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

// BenchmarkRegistryExecuteCall measures one dispatch of a representative
// argument body. It pins the dispatch path's parse count: the semantic ledger
// key and the handler's argument map read one decode.
func BenchmarkRegistryExecuteCall(b *testing.B) {
	reg := NewRegistry()
	var calls int
	if err := reg.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "demo"},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			calls++
			// A distinct body each dispatch keeps the repetition nudge out of
			// the measurement.
			return TextResult{Output: fmt.Sprintf("done %d", calls)}, nil
		},
	}); err != nil {
		b.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(b.TempDir())
	call := llm.ToolCallData{
		ID:   "c1",
		Name: "demo",
		Arguments: json.RawMessage(`{"path":"src/main.go","mode":"read","options":{"limit":200,"recursive":true,` +
			`"pattern":"^func ","filters":["a","b","c"],"labels":{"team":"core","tier":"primary"}},` +
			`"intent":"Read the function declarations in the entrypoint"}`),
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = reg.ExecuteCall(context.Background(), env, call)
	}
}
