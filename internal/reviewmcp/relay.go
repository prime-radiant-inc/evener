// Package reviewmcp serves an Evener MCP surface to an ACP vendor through a
// disposable stdio helper. The helper holds only the worker's private Unix
// service address and the grant for one live binding; it never reads the
// worker's journal or state itself.
package reviewmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The worker hands its helper only the address of its private tool service and
// the grant for this one live binding.
const (
	AddrEnv     = "EVENER_MCP_ADDR"
	GrantEnv    = "EVENER_MCP_GRANT"
	GrantHeader = "X-Evener-MCP-Grant"
)

// Answer is the worker's answer to one tool call: a served tool result, or an
// admission refusal code. A result reaches the client as a tool result; a code
// reaches it as a JSON-RPC error object. The code is data, so the helper can
// put it on the wire unchanged.
type Answer struct {
	Code    int64               `json:"code,omitempty"`
	Message string              `json:"message,omitempty"`
	Result  *mcp.CallToolResult `json:"result,omitempty"`
}

// Relay carries one helper's bounded calls to the worker that issued it.
type Relay struct {
	addr  string
	grant string
}

// RelayFromEnv returns the relay the descriptor named, or false when the
// helper was launched without a binding.
func RelayFromEnv() (Relay, bool) {
	addr, grant := os.Getenv(AddrEnv), os.Getenv(GrantEnv)
	if addr == "" || grant == "" {
		return Relay{}, false
	}
	return Relay{addr: addr, grant: grant}, true
}

// Call asks the issuing worker for one tool call's answer. Any transport
// failure is the helper's own error, never a claim about the worker.
func (r Relay) Call(ctx context.Context, tool string, arguments json.RawMessage) (Answer, error) {
	body, err := json.Marshal(map[string]any{"tool": tool, "arguments": arguments})
	if err != nil {
		return Answer{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://worker/call", bytes.NewReader(body))
	if err != nil {
		return Answer{}, err
	}
	req.Header.Set(GrantHeader, r.grant)
	transport := r.transport()
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return Answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Answer{}, errors.New("the issuing worker refused the call")
	}
	var answer Answer
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return Answer{}, err
	}
	return answer, nil
}

// Tools asks the issuing worker for the tool surface this binding admits. A
// worker that cannot answer contributes no tools: its calls still relay, so
// the worker's admission refusal reaches the client instead of a local
// unknown-tool error.
func (r Relay) Tools(ctx context.Context) ([]Tool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://worker/tools", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(GrantHeader, r.grant)
	transport := r.transport()
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("the issuing worker refused the tool list")
	}
	var tools []Tool
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tools); err != nil {
		return nil, err
	}
	return tools, nil
}

// transport dials the issuing worker's private Unix service.
func (r Relay) transport() *http.Transport {
	return &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", r.addr)
		},
	}
}
