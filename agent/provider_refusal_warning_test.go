package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func refusalWarnings(captured []events.SessionEvent) []events.WarningData {
	var out []events.WarningData
	for _, w := range warningEvents(captured) {
		if w.Code == llm.WarningCodeRefusal {
			out = append(out, w)
		}
	}
	return out
}

func TestSession_ProviderRefusalWarning_NonStreaming(t *testing.T) {
	t.Parallel()
	fa := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			return llm.Response{
				ID:       "msg_refusal_1",
				Provider: "anthropic",
				Model:    req.Model,
				Message:  llm.Assistant("declined-output"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "refusal"},
				Warnings: []llm.Warning{{
					Code:    llm.WarningCodeRefusal,
					Message: "model refused to continue (category: cyber-sentinel): explanation-sentinel\r\n\x1b[2Kmore-detail",
				}},
			}
		},
		func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "recovered-after-refusal")
		},
	)
	client := llm.NewClient()
	client.Register(fa)
	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("claude-sonnet-5")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	out, err := sess.ProcessInput(context.Background(), "trigger refusal", nil)
	sess.Close()
	captured := <-eventsDone
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "recovered-after-refusal" {
		t.Fatalf("output = %q, want recovered-after-refusal", out)
	}
	got := refusalWarnings(captured)
	if len(got) != 1 {
		t.Fatalf("refusal warnings = %d, want 1 (all warnings: %+v)", len(got), warningEvents(captured))
	}
	w := got[0]
	if w.Code != llm.WarningCodeRefusal {
		t.Errorf("Code = %q, want %q", w.Code, llm.WarningCodeRefusal)
	}
	if w.Source != string(diagnostic.SourceProvider) {
		t.Errorf("Source = %q, want %q", w.Source, diagnostic.SourceProvider)
	}
	if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
		t.Errorf("Title/Hint must be populated, got Title=%q Hint=%q", w.Title, w.Hint)
	}
	if !strings.Contains(w.Message, "cyber-sentinel") || !strings.Contains(w.Message, "explanation-sentinel") {
		t.Errorf("Message missing category/explanation: %q", w.Message)
	}
	if strings.ContainsAny(w.Message, "\x1b\r\n") {
		t.Errorf("Message retained control characters: %q", w.Message)
	}
}

func TestSession_ProviderRefusalWarning_EmptyMessageFallback(t *testing.T) {
	t.Parallel()
	fa := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			return llm.Response{
				ID:       "msg_refusal_blank",
				Provider: "anthropic",
				Model:    req.Model,
				Message:  llm.Assistant("declined"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "refusal"},
				Warnings: []llm.Warning{{Code: llm.WarningCodeRefusal, Message: " \r\n\t "}},
			}
		},
		func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "done")
		},
	)
	client := llm.NewClient()
	client.Register(fa)
	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("claude-sonnet-5")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "trigger blank refusal", nil); err != nil {
		sess.Close()
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	got := refusalWarnings(<-eventsDone)
	if len(got) != 1 {
		t.Fatalf("refusal warnings = %d, want 1", len(got))
	}
	if got[0].Source != string(diagnostic.SourceProvider) || strings.TrimSpace(got[0].Message) == "" {
		t.Fatalf("refusal warning = %+v, want provider source and non-empty message", got[0])
	}
}

func TestSession_ProviderRefusalWarning_StreamingAnthropicWire(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/messages") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		n := calls.Add(1)
		if n == 1 {
			fmt.Fprint(w, strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_stream_refusal","model":"claude-fable-5","usage":{"input_tokens":12}}}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cannot assist"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"bio-sentinel","explanation":"bio-detail-sentinel"}},"usage":{"output_tokens":4}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
				``,
			}, "\n"))
			return
		}
		fmt.Fprint(w, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_stream_done","model":"claude-fable-5","usage":{"input_tokens":20}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_comm_1","name":"communicate","input":{}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"message\":\"stream-recovered\",\"next\":\"send_and_end_turn\"}"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n"))
	}))
	t.Cleanup(srv.Close)

	client := registryClientAt(t, dir, map[string]registry.Provider{
		"anthropic-test": {
			Base:      "anthropic",
			APIKey:    "test-key",
			Transport: registry.Transport{BaseURL: srv.URL},
			Models: map[string]registry.Model{
				"claude-fable-5": {},
			},
		},
	}, []string{"anthropic-test"})
	profile := resolveClientProfile(t, client, "anthropic-test/claude-fable-5")
	sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: bounded loopback SSE script.
	defer cancel()
	out, err := sess.ProcessInput(ctx, "trigger streaming refusal", nil)
	sess.Close()
	captured := <-eventsDone
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "stream-recovered" {
		t.Fatalf("output = %q, want stream-recovered", out)
	}
	got := refusalWarnings(captured)
	if len(got) != 1 {
		t.Fatalf("refusal warnings = %d, want 1 (all warnings: %+v)", len(got), warningEvents(captured))
	}
	w := got[0]
	if w.Code != llm.WarningCodeRefusal {
		t.Errorf("Code = %q, want %q", w.Code, llm.WarningCodeRefusal)
	}
	if w.Source != string(diagnostic.SourceProvider) {
		t.Errorf("Source = %q, want %q", w.Source, diagnostic.SourceProvider)
	}
	if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
		t.Errorf("Title/Hint must be populated, got Title=%q Hint=%q", w.Title, w.Hint)
	}
	if !strings.Contains(w.Message, "bio-sentinel") || !strings.Contains(w.Message, "bio-detail-sentinel") {
		t.Errorf("Message missing category/explanation: %q", w.Message)
	}
}

func TestSession_ProviderRefusalWarning_DoesNotLeakToNotificationHook(t *testing.T) {
	t.Parallel()
	hookLog := filepath.Join(t.TempDir(), "notifications.log")
	pluginDir := writePluginHooks(t, "refusal-notif-plugin", fmt.Sprintf(`{
		"hooks": {
			"Notification": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "cat >> '%s'; printf '\\n' >> '%s'"}]}
			]
		}
	}`, hookLog, hookLog))

	const (
		categorySentinel    = "cyber-hook-sentinel"
		explanationSentinel = "refusal-explanation-hook-canary"
	)
	fa := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			return llm.Response{
				ID:       "msg_refusal_hook",
				Provider: "anthropic",
				Model:    req.Model,
				Message:  llm.Assistant("declined"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "refusal"},
				Warnings: []llm.Warning{{
					Code:    llm.WarningCodeRefusal,
					Message: "model refused to continue (category: " + categorySentinel + "): " + explanationSentinel,
				}},
			}
		},
		func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "recovered")
		},
	)
	client := llm.NewClient()
	client.Register(fa)
	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("claude-sonnet-5")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:   t.TempDir(),
		PluginDirs: []string{pluginDir},
		testOnly:   testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "trigger refusal with hook", nil); err != nil {
		sess.Close()
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	got := refusalWarnings(<-eventsDone)
	if len(got) != 1 || got[0].Code != llm.WarningCodeRefusal || got[0].Source != string(diagnostic.SourceProvider) ||
		!strings.Contains(got[0].Message, categorySentinel) || !strings.Contains(got[0].Message, explanationSentinel) {
		t.Fatalf("subscriber refusal warnings = %+v, want 1 warning carrying category and explanation", got)
	}
	logged, err := os.ReadFile(hookLog)
	if err != nil || strings.TrimSpace(string(logged)) == "" {
		t.Fatalf("expected Notification hook to run for ordinary turn warning (proving hook wiring); err=%v body=%q", err, logged)
	}
	if strings.Contains(string(logged), explanationSentinel) || strings.Contains(string(logged), categorySentinel) {
		t.Fatalf("Notification hook received provider refusal details:\n%s", logged)
	}
}
