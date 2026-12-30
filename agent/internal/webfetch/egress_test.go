package webfetch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
)

func TestNetOffDisablesToolEgress(t *testing.T) {
	t.Parallel()
	off := agenttest.NetworkEnv(t, false)
	for _, tool := range []string{"web_fetch", "web_search"} {
		err := egressDeniedByNet(off, tool)
		if err == nil {
			t.Errorf("%s must be denied under net=off", tool)
			continue
		}
		de, ok := sandbox.AsDenied(err)
		if !ok {
			t.Errorf("%s denial must be a *sandbox.DeniedError, got %T", tool, err)
			continue
		}
		if de.Tool != tool {
			t.Errorf("denial Tool = %q, want %q", de.Tool, tool)
		}
		if de.Mode != sandbox.ModeWorkspaceWrite || de.ReasonKind.Curable() || de.Reason == "" {
			t.Errorf("%s denial = %#v, want a fixed workspace network policy", tool, de)
		}
	}
}

func TestNetOnAllowsToolEgress(t *testing.T) {
	t.Parallel()
	on := agenttest.NetworkEnv(t, true)
	if err := egressDeniedByNet(on, "web_fetch"); err != nil {
		t.Errorf("net=on must allow tool egress, got %v", err)
	}
}

func TestUnsandboxedAllowsToolEgress(t *testing.T) {
	t.Parallel()
	// A plain (non-sandboxed) env must never gate egress — byte-identical behavior.
	plain := execenv.NewLocalExecutionEnvironment(t.TempDir())
	if err := egressDeniedByNet(plain, "web_fetch"); err != nil {
		t.Errorf("an unsandboxed env must not gate egress, got %v", err)
	}
}

// web_fetch checks the network policy before it reaches the wire: a sandbox
// with the network off must issue neither the HTTP request nor the auxiliary
// model call, and every other environment passes the call through untouched.
func TestWebFetchHandlerReachesItsDependencyOnlyWhenEgressIsAllowed(t *testing.T) {
	t.Parallel()
	const question = "what is on the page"
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("fetched"))
	}))
	t.Cleanup(page.Close)
	for _, tc := range []struct {
		name       string
		env        func(t *testing.T) execenv.ExecutionEnvironment
		wantDenied bool
	}{
		{name: "unsandboxed local environment", env: func(t *testing.T) execenv.ExecutionEnvironment {
			return execenv.NewLocalExecutionEnvironment(t.TempDir())
		}},
		{name: "sandbox with network on", env: func(t *testing.T) execenv.ExecutionEnvironment { return agenttest.NetworkEnv(t, true) }},
		{name: "sandbox with network off", env: func(t *testing.T) execenv.ExecutionEnvironment { return agenttest.NetworkEnv(t, false) }, wantDenied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			transport := &webFetchTrackingTransport{base: http.DefaultTransport}
			adapter := &agenttest.ModelTrackingAdapter{
				Provider: "openai",
				Respond: func(llm.Request) (llm.Response, error) {
					return llm.Response{Message: llm.Assistant("answered")}, nil
				},
			}
			reg := tool.NewRegistry()
			if err := reg.Register(Tool(fetchDeps(t, adapter, transport))); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(map[string]any{"url": page.URL, "question": question, "intent": "inspect the page"})
			if err != nil {
				t.Fatal(err)
			}
			result := reg.ExecuteCall(context.Background(), tc.env(t), llm.ToolCallData{
				ID: "fetch-1", Name: "web_fetch", Arguments: raw, Type: "function",
			})
			if tc.wantDenied {
				denial, ok := sandbox.AsDenied(result.Err)
				if !result.IsError || !ok || denial.Tool != "web_fetch" || denial.Mode != sandbox.ModeWorkspaceWrite {
					t.Fatalf("net-off result = %#v, denial = %#v (ok=%v), want a web_fetch denial under the workspace-write mode", result, denial, ok)
				}
				if requests, asked := len(transport.requests), len(adapter.Requests()); requests != 0 || asked != 0 {
					t.Fatalf("net-off web_fetch issued %d HTTP requests and %d auxiliary model calls", requests, asked)
				}
				return
			}
			if result.IsError || result.Err != nil || !strings.Contains(result.FullOutput, "answered") {
				t.Fatalf("allowed result = %#v, want the auxiliary model's answer", result)
			}
			if len(transport.requests) != 1 || transport.requests[0].URL.String() != page.URL {
				t.Fatalf("allowed web_fetch issued %v, want exactly one request to %s", transport.requests, page.URL)
			}
			asked := adapter.Requests()
			if len(asked) != 1 || !strings.Contains(asked[0].Messages[len(asked[0].Messages)-1].Text(), question) {
				t.Fatalf("allowed web_fetch asked the auxiliary model %+v, want one call carrying the question", asked)
			}
		})
	}
}
