package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/llm"
)

// TestExecuteCallParsesArgumentsOnce pins the dispatch path to a single JSON
// parse per call: the semantic failure fingerprint and the handler's argument
// map read the same decode.
func TestExecuteCallParsesArgumentsOnce(t *testing.T) {
	reg := NewRegistry()
	mustRegister(t, reg, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "demo"},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return TextResult{Output: "ok"}, nil
		},
	})
	var parses int
	reg.argumentParseObserver = func() { parses++ }

	res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "demo",
		Arguments: json.RawMessage(`{"path":"a","nested":{"count":3},"items":[1,2]}`),
	})
	if res.IsError {
		t.Fatalf("dispatch failed: %q", res.Output)
	}
	if parses != 1 {
		t.Fatalf("argument parses = %d, want 1", parses)
	}
}

// TestExecuteCallReusesParsedArgumentsForTheHandler proves the reused decode
// reaches the handler with encoding/json's own types: numbers are float64 and
// the top-level intent the fingerprint drops survives for the registry to
// thread onto the context.
func TestExecuteCallReusesParsedArgumentsForTheHandler(t *testing.T) {
	reg := NewRegistry()
	var got map[string]any
	var intent string
	mustRegister(t, reg, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "demo"},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			got = args
			intent = IntentFromContext(ctx)
			return TextResult{Output: "ok"}, nil
		},
	})

	res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "demo",
		Arguments: json.RawMessage(`{"intent":"check","count":3,"ratio":1.5,"items":[1,2]}`),
	})
	if res.IsError {
		t.Fatalf("dispatch failed: %q", res.Output)
	}
	if intent != "check" {
		t.Fatalf("intent = %q, want the parsed argument", intent)
	}
	if _, isNumber := got["count"].(json.Number); isNumber {
		t.Fatalf("handler saw json.Number, want encoding/json's float64: %#v", got["count"])
	}
	if count, ok := got["count"].(float64); !ok || count != 3 {
		t.Fatalf("count = %#v, want float64(3)", got["count"])
	}
	if ratio, ok := got["ratio"].(float64); !ok || ratio != 1.5 {
		t.Fatalf("ratio = %#v, want float64(1.5)", got["ratio"])
	}
	items, ok := got["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("items = %#v, want two decoded elements", got["items"])
	}
	if first, ok := items[0].(float64); !ok || first != 1 {
		t.Fatalf("items[0] = %#v, want float64(1)", items[0])
	}
}

// TestExecuteCallNonObjectArgumentsKeepTheDecoderDiagnostic covers the paths
// that cannot reuse the parsed value: the tool's own decoder stays in charge of
// the rejection, so a non-object root and a number encoding/json refuses keep
// their existing diagnostics.
func TestExecuteCallNonObjectArgumentsKeepTheDecoderDiagnostic(t *testing.T) {
	for _, arguments := range []string{`[]`, `"text"`, `{"n":1e400}`} {
		t.Run(arguments, func(t *testing.T) {
			reg := NewRegistry()
			mustRegister(t, reg, RegisteredTool{
				Definition: llm.ToolDefinition{Name: "demo"},
				Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
					return TextResult{Output: "ok"}, nil
				},
			})
			res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
				ID:        "c1",
				Name:      "demo",
				Arguments: json.RawMessage(arguments),
			})
			if !res.IsError {
				t.Fatalf("expected a rejection for %s", arguments)
			}
			if !strings.Contains(res.Output, "invalid tool arguments JSON") {
				t.Fatalf("output = %q, want the decoder diagnostic", res.Output)
			}
		})
	}
}

// TestExecuteCallAllocationBudgetKeepsOneDecode pins the measured reduction the
// shared parse buys, not just the observer count: the handler's second decode
// would allocate its own map, strings and decoded values per call, so the
// per-call allocation count is the observable that regresses when it returns.
// The bound is the measured count (76 plain, 81 under the race detector) with
// room for unrelated growth on the path; the second decode alone adds tens of
// allocations.
const executeCallAllocationBudget = 90

func TestExecuteCallAllocationBudgetKeepsOneDecode(t *testing.T) {
	reg := NewRegistry()
	mustRegister(t, reg, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "demo"},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return TextResult{Output: "ok"}, nil
		},
	})
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	call := llm.ToolCallData{ID: "c1", Name: "demo", Arguments: json.RawMessage(`{"path":"a","nested":{"count":3},"items":[1,2,3]}`)}
	ctx := context.Background()
	var failed string
	allocs := testing.AllocsPerRun(100, func() {
		if res := reg.ExecuteCall(ctx, env, call); res.IsError {
			failed = res.Output
		}
	})
	if failed != "" {
		t.Fatalf("dispatch failed: %q", failed)
	}
	if allocs > executeCallAllocationBudget {
		t.Fatalf("ExecuteCall allocated %v per run, want at most %v: the handler decoded the arguments a second time", allocs, executeCallAllocationBudget)
	}
}
