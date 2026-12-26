package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"primeradiant.com/evener/appwire"
)

func voiceQuestionSelector(t *testing.T, f *voiceCorrectionStack, baseline appwire.ThreadReadResponse) (*voiceBridge, realtimePeer, realtimePeer) {
	t.Helper()
	config, peers := realtimeTestServer(t)
	conn, _, err := websocket.Dial(f.ctx, config.Endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	device := <-peers
	provider, speaker := openRealtimeTest(t)
	binding, err := f.journal.Binding(f.ctx, f.armed.BindingID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	b := &voiceBridge{ctx: ctx, cancel: cancel, conn: conn, client: f.client, journal: f.journal, binding: binding, provider: provider, generation: 100, work: make(chan voiceWorkResult)}
	b.captureSpeechBaseline(baseline)
	b.provenance = baseline.Thread.Evener.ConversationProvenance
	t.Cleanup(func() { cancel(); b.workers.Wait() })
	return b, device, speaker
}

func voiceQuestionTool(id, name string, args map[string]any) map[string]any {
	raw, _ := json.Marshal(args)
	return map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(raw)}}
}

// Everything except the queued multi-call response is served by the ordinary
// scripted LLM. This HTTP server is the external model boundary, not an Evener
// admission/history mock.
func voiceQuestionBatchProvider(t *testing.T, upstream string, batches <-chan []map[string]any) string {
	t.Helper()
	target, err := url.Parse(strings.TrimSuffix(upstream, "/v1"))
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var request struct{ Tools []any }
			if json.Unmarshal(raw, &request) == nil && len(request.Tools) != 0 {
				select {
				case calls := <-batches:
					for i, call := range calls {
						call["index"] = i
					}
					w.Header().Set("Content-Type", "text/event-stream")
					for _, choice := range []map[string]any{
						{"index": 0, "delta": map[string]any{"role": "assistant", "tool_calls": calls}},
						{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"},
					} {
						chunk, _ := json.Marshal(map[string]any{"id": "voice-batch", "choices": []any{choice}})
						_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
					}
					_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
					return
				default:
				}
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/v1"
}
