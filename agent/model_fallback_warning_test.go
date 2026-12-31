package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestModelFallbackWarning_AnthropicEndToEnd(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		requestedModel string
		servedModel    string
		fallbackBlock  string
		wantWarnings   int
		wantModels     []string
	}{
		{
			name:           "explicit fallback block with unchanged header model",
			requestedModel: "claude-fable-5",
			servedModel:    "claude-fable-5",
			fallbackBlock:  `{"type":"fallback","from":{"model":"claude-fable-5"},"to":{"model":"claude-sonnet-5"}}`,
			wantWarnings:   1,
			wantModels:     []string{"claude-fable-5", "claude-sonnet-5"},
		},
		{
			name:           "fallback block plus shifted header model deduplicates to one warning",
			requestedModel: "claude-opus-5-5",
			servedModel:    "claude-opus-5",
			fallbackBlock:  `{"type":"fallback","from":{"model":"claude-opus-5-5"},"to":{"model":"claude-opus-5"}}`,
			wantWarnings:   1,
			wantModels:     []string{"claude-opus-5-5", "claude-opus-5"},
		},
		{
			name:           "silent served-vs-requested family shift without fallback block",
			requestedModel: "claude-opus-5-5",
			servedModel:    "claude-opus-5-20260801",
			wantWarnings:   1,
			wantModels:     []string{"claude-opus-5-5", "claude-opus-5-20260801"},
		},
		{
			name:           "dated snapshot of same model emits zero warnings",
			requestedModel: "claude-opus-5-5",
			servedModel:    "claude-opus-5-5-20260901",
			wantWarnings:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/messages" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				writeEvent := func(ev, data string) {
					fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, data)
					if flusher != nil {
						flusher.Flush()
					}
				}
				writeEvent("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","model":%q,"usage":{"input_tokens":10}}}`, tc.servedModel))
				idx := 0
				if tc.fallbackBlock != "" {
					writeEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, idx, tc.fallbackBlock))
					writeEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, idx))
					idx++
				}
				argsJSON, _ := json.Marshal(`{"content":"done","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`)
				writeEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"tu_done","name":"communicate"}}`, idx))
				writeEvent("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`, idx, argsJSON))
				writeEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, idx))
				writeEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`)
				writeEvent("message_stop", `{"type":"message_stop"}`)
			}))
			t.Cleanup(srv.Close)

			client := registryClientAt(t, dir, map[string]registry.Provider{"anthropic-fb": {
				Base: "anthropic", APIKey: "test",
				Transport: registry.Transport{BaseURL: srv.URL},
			}}, []string{"anthropic-fb"})
			profile := resolveClientProfile(t, client, "anthropic-fb/"+tc.requestedModel)
			sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
				StateDir: dir,
				testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(sess.Close)

			collect := drainEvents(sess)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			var warnings []events.WarningData
			for _, ev := range collect() {
				if w, ok := ev.Data.(events.WarningData); ok && w.Code == llm.WarningCodeModelFallback {
					warnings = append(warnings, w)
				}
			}
			if len(warnings) != tc.wantWarnings {
				t.Fatalf("model_fallback warnings = %d (%+v), want %d", len(warnings), warnings, tc.wantWarnings)
			}
			for _, w := range warnings {
				if w.Source != string(diagnostic.SourceProvider) {
					t.Errorf("Source = %q, want %q", w.Source, diagnostic.SourceProvider)
				}
				if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
					t.Errorf("Title/Hint must be non-empty: %+v", w)
				}
				for _, model := range tc.wantModels {
					if !strings.Contains(w.Message, model) {
						t.Errorf("Message %q missing model %q", w.Message, model)
					}
				}
			}
		})
	}
}

func TestSessionResponseModelShifted_CuratedAliasesAndSnapshots(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	cases := []struct {
		name        string
		ref         string
		servedModel string
		want        bool
	}{
		{"anthropic 1m alias to dated snapshot", "anthropic/claude-sonnet-4-5[1m]", "claude-sonnet-4-5-20250929", false},
		{"anthropic opus 5.5 dated snapshot", "anthropic/claude-opus-5-5", "claude-opus-5-5-20260901", false},
		{"openai dated snapshot", "openai/gpt-5", "gpt-5-2026-08-01", false},
		{"openai-codex wire_id alias", "openai-codex/gpt-5.6", "gpt-5.6-sol-2026-08-01", false},
		{"openrouter prefixed to bare snapshot", "openrouter/anthropic/claude-opus-5-5", "claude-opus-5-5-20260901", false},
		{"anthropic opus 5.5 shifted to opus 5", "anthropic/claude-opus-5-5", "claude-opus-5", true},
		{"anthropic fable 5 shifted to sonnet 5", "anthropic/claude-fable-5", "claude-sonnet-5", true},
		{"openai-codex gpt-5.6 shifted to luna", "openai-codex/gpt-5.6", "gpt-5.6-luna", true},
		{"deepseek hf weights snapshot", "deepseek/deepseek-v4-flash", "deepseek-ai/DeepSeek-V4-Flash-0731", false},
		{"deepseek hf weights tier shift", "deepseek/deepseek-v4-flash", "deepseek-ai/DeepSeek-V4-Pro-0813", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := client.Registry().ResolveListing(tc.ref)
			if err != nil {
				t.Fatalf("ResolveListing(%q): %v", tc.ref, err)
			}
			profile := provider.FromResolved(res, client.Registry())
			if got := responseModelShifted(profile, res.ModelID, tc.servedModel); got != tc.want {
				t.Errorf("responseModelShifted(%q -> %q) = %v, want %v", tc.ref, tc.servedModel, got, tc.want)
			}
		})
	}
}
