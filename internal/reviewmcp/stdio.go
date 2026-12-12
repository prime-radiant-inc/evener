package reviewmcp

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Tool is one MCP tool the helper advertises. The schemas are owned by the
// worker-side dispatcher, so they can change without touching this transport.
type Tool struct {
	Name        string
	Description string
	InputSchema any
}

// CallFunc serves one tool call. A protocol error returned here reaches the
// client as a JSON-RPC error object, not as a tool error result.
type CallFunc func(context.Context, string, json.RawMessage) (*mcp.CallToolResult, error)

// ServeStdio serves the evener MCP surface over the supplied streams and
// blocks until the client closes them or ctx ends. initialize and tools/list
// are answered locally; every tool call is relayed to the issuing worker,
// whether or not the supplied list registered it. The worker decides which
// tool names it admits, so a binding whose tool list could not be fetched
// still relays its calls and answers the worker's admission refusal.
func ServeStdio(ctx context.Context, in io.Reader, out io.Writer, tools []Tool, call CallFunc) error {
	server := mcp.NewServer(&mcp.Implementation{Name: "evener", Version: "1"}, &mcp.ServerOptions{
		Logger:       slog.New(slog.DiscardHandler),
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	relay := func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result, err := call(ctx, req.Params.Name, req.Params.Arguments)
		if err != nil {
			return nil, err
		}
		if result == nil {
			result = &mcp.CallToolResult{}
		}
		if result.Content == nil {
			normalized := *result
			normalized.Content = []mcp.Content{}
			result = &normalized
		}
		return result, nil
	}
	for _, tool := range tools {
		server.AddTool(&mcp.Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema},
			relay)
	}
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/call" {
				return next(ctx, method, req)
			}
			callReq, ok := req.(*mcp.CallToolRequest)
			if !ok {
				return next(ctx, method, req)
			}
			return relay(ctx, callReq)
		}
	})
	return server.Run(ctx, &mcp.IOTransport{Reader: io.NopCloser(in), Writer: nopWriteCloser{out}})
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
