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
// are answered locally; every tool call is relayed to the issuing worker.
func ServeStdio(ctx context.Context, in io.Reader, out io.Writer, tools []Tool, call CallFunc) error {
	server := mcp.NewServer(&mcp.Implementation{Name: "evener", Version: "1"}, &mcp.ServerOptions{
		Logger: slog.New(slog.DiscardHandler),
	})
	for _, tool := range tools {
		name := tool.Name
		server.AddTool(&mcp.Tool{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				result, err := call(ctx, name, req.Params.Arguments)
				if err != nil {
					return nil, err
				}
				if result == nil {
					result = &mcp.CallToolResult{}
				}
				return result, nil
			})
	}
	return server.Run(ctx, &mcp.IOTransport{Reader: io.NopCloser(in), Writer: nopWriteCloser{out}})
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
