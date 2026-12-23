// Package reviewmcp serves an Evener MCP surface to an ACP vendor through a
// disposable stdio helper. The helper holds only the worker's private Unix
// service address and the grant for one live binding; it never reads the
// worker's journal or state itself.
package reviewmcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The worker hands its helper only the address of its private tool service and
// the grant for this one live binding.
const (
	AddrEnv           = "EVENER_MCP_ADDR"
	GrantEnv          = "EVENER_MCP_GRANT"
	GrantHeader       = "X-Evener-MCP-Grant"
	StreamContentType = "application/x-ndjson"
)

// CallRequest is the POST /call body sent from the stdio helper to its worker.
type CallRequest struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Meta      map[string]any  `json:"meta,omitempty"`
}

// ProgressUpdate is one incremental progress event emitted while a long-running
// tool call executes on the worker.
type ProgressUpdate struct {
	Progress float64 `json:"progress"`
	Total    float64 `json:"total,omitempty"`
	Message  string  `json:"message,omitempty"`
}

// StreamFrame is one NDJSON line written by a streaming /call handler.
// Intermediate frames carry Progress; the terminal frame carries Answer.
type StreamFrame struct {
	Progress *ProgressUpdate `json:"progress,omitempty"`
	Answer   *Answer         `json:"answer,omitempty"`
}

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

// Call asks the issuing worker for one tool call's answer, forwarding request
// metadata and streaming any incremental progress updates while the worker
// executes. The call is bounded by ctx rather than a fixed short deadline so
// long foreground shell and code runs stay alive as long as the client keeps
// the request open.
func (r Relay) Call(ctx context.Context, callReq CallRequest, onProgress func(ProgressUpdate)) (Answer, error) {
	body, err := json.Marshal(callReq)
	if err != nil {
		return Answer{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://worker/call", bytes.NewReader(body))
	if err != nil {
		return Answer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", StreamContentType+", application/json")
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
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type"))), StreamContentType) {
		return decodeStreamingAnswer(resp.Body, onProgress)
	}
	var answer Answer
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return Answer{}, err
	}
	return answer, nil
}

func decodeStreamingAnswer(body io.Reader, onProgress func(ProgressUpdate)) (Answer, error) {
	reader := bufio.NewReader(body)
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var frame StreamFrame
			if decErr := json.Unmarshal(trimmed, &frame); decErr != nil {
				return Answer{}, decErr
			}
			if frame.Progress != nil && onProgress != nil {
				onProgress(*frame.Progress)
			}
			if frame.Answer != nil {
				return *frame.Answer, nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return Answer{}, io.ErrUnexpectedEOF
			}
			return Answer{}, err
		}
	}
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
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&tools); err != nil {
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
