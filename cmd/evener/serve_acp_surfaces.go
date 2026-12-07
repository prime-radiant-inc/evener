package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/internal/reviewmcp"
)

// The typed refusals a bound MCP surface can answer with. They are distinct
// so a harness can tell "no binding has committed yet" or "this tool is not
// admitted on this binding" from "this surface is not implemented yet" and
// "this mutating call has no live prompt to belong to"; none is a tool error
// result, all are JSON-RPC errors.
const (
	acpMCPBindingRefusalCode        int64 = -32010
	acpMCPNotImplementedRefusalCode int64 = -32011
	acpMCPLivePromptRefusalCode     int64 = -32012
)

// acpMCPToolNames is the native tool surface an opted-in ACP session exposes.
var acpMCPToolNames = []string{
	"notes_read",
	"notes_agent_set",
	"urls_add",
	"urls_remove",
	"task_list",
	"memory_read",
	"memory_write",
	"memory_edit",
	"memory_search",
	"memory_delete",
}

// acpMCPMutatingTools names the surface tools whose calls change durable
// state and which therefore need a live prompt to belong to. The set grows as
// each implementing task pins its own tool; a tool whose mutation depends on
// its arguments is gated by its implementing task.
var acpMCPMutatingTools = map[string]struct{}{
	"notes_agent_set": {},
	"urls_add":        {},
	"urls_remove":     {},
	"memory_write":    {},
	"memory_edit":     {},
	"memory_delete":   {},
}

// acpMCPSurfaceTool reports whether name is one of the tools this surface
// advertises. A revoked surface policy says no to these tools specifically,
// not to the binding they arrived on.
func acpMCPSurfaceTool(name string) bool {
	return slices.Contains(acpMCPToolNames, name)
}

// acpMCPMutatingTool reports whether a surface tool needs a live prompt to
// belong to before it may change durable state.
func acpMCPMutatingTool(name string) bool {
	_, mutating := acpMCPMutatingTools[name]
	return mutating
}

// acpMCPTools is the surface's schema table. The shapes are intentionally
// minimal in this cycle: the implementing tasks own their argument schemas.
func acpMCPTools() []reviewmcp.Tool {
	tools := make([]reviewmcp.Tool, 0, len(acpMCPToolNames))
	for _, name := range acpMCPToolNames {
		tools = append(tools, reviewmcp.Tool{
			Name:        name,
			Description: "Evener MCP surface.",
			InputSchema: map[string]any{"type": "object"},
		})
	}
	return tools
}

// runACPMCPHelper is the hidden stdio entry the descriptor's helper argument
// names. It serves the evener surface over this process's stdin/stdout and
// relays every tool call to the worker that issued the binding.
func runACPMCPHelper(_ []string, stdin io.Reader, stdout, _ io.Writer) error {
	return reviewmcp.ServeStdio(context.Background(), stdin, stdout, acpMCPTools(), acpMCPCall)
}

// acpMCPCall relays one call and turns the worker's refusal into the protocol
// error the harness sees. Without a descriptor binding the helper has nothing
// to relay, which is itself the binding refusal.
func acpMCPCall(ctx context.Context, tool string, arguments json.RawMessage) (*mcp.CallToolResult, error) {
	relay, bound := reviewmcp.RelayFromEnv()
	if !bound {
		return nil, &jsonrpc.Error{Code: acpMCPBindingRefusalCode, Message: "the evener MCP surface has no binding"}
	}
	refusal, err := relay.Call(ctx, tool, arguments)
	if err != nil {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "the issuing worker did not answer the tool call"}
	}
	return nil, &jsonrpc.Error{Code: refusal.Code, Message: refusal.Message}
}

// acpMCPService is the worker's private Unix service: the only place a
// helper's call is admitted, and only with this binding's grant. The grant is
// minted for this live binding, kept in memory, and never persisted or logged.
type acpMCPService struct {
	dir       string
	addr      string
	grant     string
	server    *http.Server
	finished  chan struct{}
	committed atomic.Bool
	// surfaceRevoked reports that this root was started opted in but its
	// current harness policy no longer opts in. Every surface tool is then
	// refused as no admitted binding, while the binding itself stays open for
	// seams that are not part of this surface.
	surfaceRevoked bool
	// promptLive reports whether the issuing worker currently has a prompt in
	// flight. It is read per call, never captured at session start.
	promptLive func() bool
}

// startACPMCPService opens the private listener through the serve deps' own
// seam, so the service shares the worker's lifecycle. A failed setup admits
// nothing.
func startACPMCPService(ctx context.Context, listen func(context.Context, string, string) (net.Listener, error), surfaceRevoked bool, promptLive func() bool) (*acpMCPService, error) {
	// A Unix socket address is length-bounded, so the service's directory must
	// be short: the ambient temp dir can be far longer than the limit.
	dir, err := os.MkdirTemp("/tmp", "evr-")
	if err != nil {
		return nil, err
	}
	listener, err := listen(ctx, "unix", filepath.Join(dir, "m"))
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	s := &acpMCPService{dir: dir, addr: listener.Addr().String(), grant: rand.Text(), finished: make(chan struct{}), surfaceRevoked: surfaceRevoked, promptLive: promptLive}
	s.server = &http.Server{Handler: http.HandlerFunc(s.answer)}
	go func() {
		defer close(s.finished)
		_ = s.server.Serve(listener)
	}()
	return s, nil
}

// markCommitted records that the session binding this service belongs to has
// committed: from then on a tool call is no longer refused for want of a
// binding.
func (s *acpMCPService) markCommitted() {
	if s != nil {
		s.committed.Store(true)
	}
}

// answer admits one grant-checked call and answers with the refusal its state
// requires. Anything else — wrong grant, wrong shape — is refused.
func (s *acpMCPService) answer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "refused", http.StatusForbidden)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(reviewmcp.GrantHeader)), []byte(s.grant)) != 1 {
		// A grant this binding does not admit is a binding refusal. Answering
		// it in band lets the helper put the stable code on the wire; only an
		// unreachable worker stays a transport error.
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
		return
	}
	var call struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&call); err != nil {
		http.Error(w, "refused", http.StatusBadRequest)
		return
	}
	// A revoked surface policy refuses the surface tools specifically; the
	// binding stays open for seams that are not part of this surface.
	// Otherwise a mutating surface tool needs a live prompt to belong to, and
	// everything left is not implemented in this cycle.
	switch {
	case s.surfaceRevoked && acpMCPSurfaceTool(call.Tool):
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
	case !s.committed.Load():
		writeMCPRefusal(w, acpMCPBindingRefusalCode)
	case s.promptLive != nil && acpMCPMutatingTool(call.Tool) && !s.promptLive():
		writeMCPRefusal(w, acpMCPLivePromptRefusalCode)
	default:
		writeMCPRefusal(w, acpMCPNotImplementedRefusalCode)
	}
}

func writeMCPRefusal(w http.ResponseWriter, code int64) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reviewmcp.Refusal{Code: code})
}

// Close ends the service and its private address; a helper that outlives the
// worker then has nothing to relay to.
func (s *acpMCPService) Close() {
	if s == nil {
		return
	}
	_ = s.server.Close()
	<-s.finished
	_ = os.RemoveAll(s.dir)
}
