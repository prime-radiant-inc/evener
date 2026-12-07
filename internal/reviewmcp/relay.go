// Package reviewmcp serves an Evener MCP surface to an ACP vendor through a
// disposable stdio helper. The helper holds only the worker's private Unix
// service address and the grant for one live binding; it never reads the
// worker's journal or state itself.
package reviewmcp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// The worker hands its helper only the address of its private tool service and
// the grant for this one live binding.
const (
	AddrEnv     = "EVENER_MCP_ADDR"
	GrantEnv    = "EVENER_MCP_GRANT"
	GrantHeader = "X-Evener-MCP-Grant"
)

// Refusal is the worker's answer when a tool call is not served: a stable
// JSON-RPC application error code. The code is data, so the helper can put it
// on the wire unchanged.
type Refusal struct {
	Code    int64  `json:"code"`
	Message string `json:"message,omitempty"`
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

// Call asks the issuing worker for one tool call and returns its refusal. Any
// transport failure is the helper's own error, never a claim about the worker.
func (r Relay) Call(ctx context.Context, tool string, arguments json.RawMessage) (Refusal, error) {
	body, err := json.Marshal(map[string]any{"tool": tool, "arguments": arguments})
	if err != nil {
		return Refusal{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://worker/call", strings.NewReader(string(body)))
	if err != nil {
		return Refusal{}, err
	}
	req.Header.Set(GrantHeader, r.grant)
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", r.addr)
	}}}
	resp, err := client.Do(req)
	if err != nil {
		return Refusal{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Refusal{}, errors.New("the issuing worker refused the call")
	}
	var refusal Refusal
	if err := json.NewDecoder(resp.Body).Decode(&refusal); err != nil {
		return Refusal{}, err
	}
	return refusal, nil
}
