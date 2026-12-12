package mcp

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/llm"
)

func TestMCPManager_PreservesStructuredContentOnSuccessAndToolError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	server := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    "structured-server",
		Version: "v1",
	}, nil)

	server.AddTool(&mcpsdk.Tool{
		Name:        "query",
		Description: "Returns text and structured content",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"mode": map[string]any{"type": "string"},
			},
			"required": []string{"mode"},
		},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		var args map[string]any
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return nil, err
		}
		switch args["mode"] {
		case "ok_with_text":
			return &mcpsdk.CallToolResult{
				Content:           []mcpsdk.Content{&mcpsdk.TextContent{Text: "fetched 3 rows"}},
				StructuredContent: map[string]any{"rows": 3},
			}, nil
		case "ok_structured_only":
			return &mcpsdk.CallToolResult{
				StructuredContent: map[string]any{"rows": 3},
			}, nil
		case "tool_error":
			return &mcpsdk.CallToolResult{
				IsError:           true,
				Content:           []mcpsdk.Content{&mcpsdk.TextContent{Text: "quota exceeded"}},
				StructuredContent: map[string]any{"rows": 3, "retryable": true},
			}, nil
		case "plain_text":
			return &mcpsdk.CallToolResult{
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "plain reply"}},
			}, nil
		default:
			return &mcpsdk.CallToolResult{IsError: true}, nil
		}
	})

	st, ct := mcpsdk.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "db", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes: %+v", outcomes)
	}
	t.Cleanup(mgr.Close)

	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools outcomes: %+v", regOutcomes)
	}

	env := &agenttest.FakeEnv{WorkDir: t.TempDir()}

	t.Run("success with text and StructuredContent keeps exact text Output and StructuredValue", func(t *testing.T) {
		res := reg.ExecuteCall(ctx, env, llm.ToolCallData{
			ID:        "c1",
			Name:      "db__query",
			Arguments: json.RawMessage(`{"mode":"ok_with_text"}`),
		})
		if res.IsError {
			t.Fatalf("unexpected error: %v (%q)", res.Err, res.Output)
		}
		if res.Output != "fetched 3 rows" {
			t.Fatalf("Output = %q, want %q", res.Output, "fetched 3 rows")
		}
		want := map[string]any{"rows": float64(3)}
		if !reflect.DeepEqual(res.StructuredValue, want) {
			t.Fatalf("StructuredValue = %#v, want %#v", res.StructuredValue, want)
		}
	})

	t.Run("success with StructuredContent only populates StructuredValue and JSON fallback Output", func(t *testing.T) {
		res := reg.ExecuteCall(ctx, env, llm.ToolCallData{
			ID:        "c2",
			Name:      "db__query",
			Arguments: json.RawMessage(`{"mode":"ok_structured_only"}`),
		})
		if res.IsError {
			t.Fatalf("unexpected error: %v (%q)", res.Err, res.Output)
		}
		want := map[string]any{"rows": float64(3)}
		if !reflect.DeepEqual(res.StructuredValue, want) {
			t.Fatalf("StructuredValue = %#v, want %#v", res.StructuredValue, want)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(res.Output), &parsed); err != nil {
			t.Fatalf("Output %q is not valid JSON fallback: %v", res.Output, err)
		}
		if !reflect.DeepEqual(parsed, want) {
			t.Fatalf("parsed Output = %#v, want %#v", parsed, want)
		}
	})

	t.Run("tool error preserves IsError, Err, Output, and StructuredValue", func(t *testing.T) {
		res := reg.ExecuteCall(ctx, env, llm.ToolCallData{
			ID:        "c3",
			Name:      "db__query",
			Arguments: json.RawMessage(`{"mode":"tool_error"}`),
		})
		if !res.IsError {
			t.Fatalf("IsError = false, want true (output=%q)", res.Output)
		}
		if res.Err == nil {
			t.Fatal("Err = nil, want non-nil Channel-B error")
		}
		if res.Output != "[MCP Error] quota exceeded" {
			t.Fatalf("Output = %q, want %q", res.Output, "[MCP Error] quota exceeded")
		}
		want := map[string]any{"rows": float64(3), "retryable": true}
		if !reflect.DeepEqual(res.StructuredValue, want) {
			t.Fatalf("StructuredValue = %#v, want %#v", res.StructuredValue, want)
		}
	})

	t.Run("plain text without StructuredContent leaves StructuredValue nil", func(t *testing.T) {
		res := reg.ExecuteCall(ctx, env, llm.ToolCallData{
			ID:        "c4",
			Name:      "db__query",
			Arguments: json.RawMessage(`{"mode":"plain_text"}`),
		})
		if res.IsError {
			t.Fatalf("unexpected error: %q", res.Output)
		}
		if res.Output != "plain reply" {
			t.Fatalf("Output = %q, want %q", res.Output, "plain reply")
		}
		if res.StructuredValue != nil {
			t.Fatalf("StructuredValue = %#v, want nil", res.StructuredValue)
		}
	})
}
