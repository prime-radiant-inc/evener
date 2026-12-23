package reviewmcp

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Tool is one MCP tool the helper advertises. The schemas are owned by the
// worker-side dispatcher, so they can change without touching this transport.
type Tool struct {
	Name        string
	Description string
	InputSchema any
}

// CallContext carries per-call MCP metadata and a progress reporter wired to
// the caller's progressToken (when supplied).
type CallContext struct {
	Meta     map[string]any
	Progress func(ProgressUpdate)
}

// CallFunc serves one tool call with its MCP request metadata and optional
// progress notification callback. A protocol error returned here reaches the
// client as a JSON-RPC error object, not as a tool error result.
type CallFunc func(context.Context, string, json.RawMessage, CallContext) (*mcp.CallToolResult, error)

// ServeStdio serves the evener MCP surface over the supplied streams and
// blocks until the client closes them or ctx ends. initialize and tools/list
// are answered locally; every tool call is relayed to the issuing worker,
// whether or not the supplied list registered it, forwarding request _meta and
// progress notifications when the caller supplies a progressToken.
func ServeStdio(ctx context.Context, in io.Reader, out io.Writer, tools []Tool, call CallFunc) error {
	server := mcp.NewServer(&mcp.Implementation{Name: "evener", Version: "1"}, &mcp.ServerOptions{
		Logger:       slog.New(slog.DiscardHandler),
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	relay := func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var meta map[string]any
		if req.Params != nil && len(req.Params.Meta) > 0 {
			meta = maps.Clone(map[string]any(req.Params.Meta))
		}
		var progress func(ProgressUpdate)
		if req.Params != nil && req.Session != nil {
			if token := req.Params.GetProgressToken(); token != nil {
				session := req.Session
				progress = func(u ProgressUpdate) {
					_ = session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
						ProgressToken: token,
						Progress:      u.Progress,
						Total:         u.Total,
						Message:       u.Message,
					})
				}
			}
		}
		result, err := call(ctx, req.Params.Name, req.Params.Arguments, CallContext{
			Meta:     meta,
			Progress: progress,
		})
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
