package anthropic

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// ================== Claude 5+ response and stream shapes ==================

func TestFromAnthropicResponse_RefusalStopDetails(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"id":    "msg_r1",
		"model": "claude-fable-5",
		"content": []any{
			map[string]any{"type": "text", "text": "I can't help with that."},
		},
		"stop_reason": "refusal",
		"stop_details": map[string]any{
			"type":        "refusal",
			"category":    "cyber",
			"explanation": "request involved malware development",
		},
		"usage": map[string]any{"input_tokens": float64(10), "output_tokens": float64(5)},
	}
	r := fromAnthropicResponse(raw, "claude-fable-5", nil)
	if r.Finish.Reason != llm.FinishReasonContentFilter {
		t.Fatalf("Finish.Reason = %q, want content_filter", r.Finish.Reason)
	}
	if r.Finish.Raw != "refusal" {
		t.Fatalf("Finish.Raw = %q, want refusal", r.Finish.Raw)
	}
	if len(r.Warnings) != 1 {
		t.Fatalf("want 1 refusal warning, got %v", r.Warnings)
	}
	w := r.Warnings[0]
	if w.Code != llm.WarningCodeRefusal {
		t.Errorf("warning code = %q, want %q", w.Code, llm.WarningCodeRefusal)
	}
	if !strings.Contains(w.Message, "cyber") || !strings.Contains(w.Message, "malware development") {
		t.Errorf("warning message missing category/explanation: %q", w.Message)
	}
}

func TestFromAnthropicResponse_RefusalNullCategory(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"id":          "msg_r2",
		"model":       "claude-sonnet-5",
		"content":     []any{map[string]any{"type": "text", "text": "no"}},
		"stop_reason": "refusal",
		"stop_details": map[string]any{
			"type":        "refusal",
			"category":    nil,
			"explanation": "declined",
		},
	}
	r := fromAnthropicResponse(raw, "claude-sonnet-5", nil)
	if r.Finish.Reason != llm.FinishReasonContentFilter || r.Finish.Raw != "refusal" {
		t.Fatalf("Finish = %+v", r.Finish)
	}
	if len(r.Warnings) != 1 || r.Warnings[0].Code != llm.WarningCodeRefusal || !strings.Contains(r.Warnings[0].Message, "declined") {
		t.Fatalf("Warnings = %v", r.Warnings)
	}
}

func TestFromAnthropicResponse_RefusalWithoutStopDetails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  map[string]any
	}{
		{
			name: "null stop_details",
			raw: map[string]any{
				"id":           "msg_r_null",
				"model":        "claude-sonnet-5",
				"content":      []any{map[string]any{"type": "text", "text": "no"}},
				"stop_reason":  "refusal",
				"stop_details": nil,
			},
		},
		{
			name: "absent stop_details",
			raw: map[string]any{
				"id":          "msg_r_absent",
				"model":       "claude-sonnet-5",
				"content":     []any{map[string]any{"type": "text", "text": "no"}},
				"stop_reason": "refusal",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := fromAnthropicResponse(tc.raw, "claude-sonnet-5", nil)
			if r.Finish.Reason != llm.FinishReasonContentFilter || r.Finish.Raw != "refusal" {
				t.Fatalf("Finish = %+v", r.Finish)
			}
			if len(r.Warnings) != 1 || r.Warnings[0].Code != llm.WarningCodeRefusal || strings.TrimSpace(r.Warnings[0].Message) == "" {
				t.Fatalf("Warnings = %+v, want 1 refusal warning with non-empty message", r.Warnings)
			}
		})
	}
}

func TestFromAnthropicResponse_NullStopDetailsAndUnknownBlocks(t *testing.T) {
	t.Parallel()
	// stop_details is null for non-refusal stop reasons; unknown future content
	// blocks and usage.iterations are surfaces the parser must tolerate quietly.
	raw := map[string]any{
		"id":    "msg_f1",
		"model": "claude-fable-5",
		"content": []any{
			map[string]any{"type": "future_block", "payload": map[string]any{"x": 1}},
			map[string]any{"type": "text", "text": "hello"},
		},
		"stop_reason":  "end_turn",
		"stop_details": nil,
		"usage": map[string]any{
			"input_tokens":  float64(7),
			"output_tokens": float64(3),
			"iterations": []any{
				map[string]any{"model": "claude-fable-5", "input_tokens": float64(7)},
			},
		},
	}
	r := fromAnthropicResponse(raw, "claude-fable-5", nil)
	if r.Finish.Reason != llm.FinishReasonStop {
		t.Fatalf("Finish.Reason = %q, want stop", r.Finish.Reason)
	}
	if r.Text() != "hello" {
		t.Fatalf("Text = %q", r.Text())
	}
	if len(r.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", r.Warnings)
	}
	if r.Usage.InputTokens != 7 || r.Usage.OutputTokens != 3 {
		t.Fatalf("Usage = %+v", r.Usage)
	}
}

func TestFromAnthropicResponse_FallbackBlock(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		block      map[string]any
		wantModels []string
	}{
		{
			name:       "from and to",
			block:      map[string]any{"type": "fallback", "from": map[string]any{"model": "claude-opus-5-5"}, "to": map[string]any{"model": "claude-opus-5"}},
			wantModels: []string{"claude-opus-5-5", "claude-opus-5"},
		},
		{
			name:       "missing from",
			block:      map[string]any{"type": "fallback", "to": map[string]any{"model": "claude-sonnet-5"}},
			wantModels: []string{"claude-sonnet-5"},
		},
		{
			name:       "missing to",
			block:      map[string]any{"type": "fallback", "from": map[string]any{"model": "claude-fable-5"}},
			wantModels: []string{"claude-fable-5"},
		},
		{
			name:  "malformed and missing fields",
			block: map[string]any{"type": "fallback", "from": nil, "to": "not-an-object"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := map[string]any{
				"id":    "msg_fb",
				"model": "claude-opus-5-5",
				"content": []any{
					tc.block,
					map[string]any{"type": "text", "text": "hello"},
					map[string]any{"type": "tool_use", "id": "tu_1", "name": "ping", "input": map[string]any{"ok": true}},
				},
				"stop_reason":  "tool_use",
				"stop_details": nil,
				"usage":        map[string]any{"input_tokens": float64(7), "output_tokens": float64(3)},
			}
			r := fromAnthropicResponse(raw, "claude-opus-5-5", nil)
			if r.Text() != "hello" || len(r.ToolCalls()) != 1 || r.ToolCalls()[0].Name != "ping" {
				t.Fatalf("text/tool_use altered: text=%q tools=%+v", r.Text(), r.ToolCalls())
			}
			if r.Usage.InputTokens != 7 || r.Usage.OutputTokens != 3 {
				t.Fatalf("Usage = %+v", r.Usage)
			}
			if len(r.Warnings) != 1 {
				t.Fatalf("want 1 warning, got %v", r.Warnings)
			}
			w := r.Warnings[0]
			if w.Code != llm.WarningCodeModelFallback || strings.TrimSpace(w.Message) == "" {
				t.Fatalf("warning = %+v, want code %q and non-empty message", w, llm.WarningCodeModelFallback)
			}
			for _, model := range tc.wantModels {
				if !strings.Contains(w.Message, model) {
					t.Errorf("warning message %q missing model %q", w.Message, model)
				}
			}
		})
	}
}

func TestStream_RefusalStopDetailsAndFallbackBlock(t *testing.T) {
	t.Parallel()
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_r3","model":"claude-fable-5","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"fallback","from":{"model":"claude-fable-5"},"to":{"model":"claude-sonnet-5"}}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"I can't help."}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"bio","explanation":"bio risk"}},"usage":{"output_tokens":4,"iterations":[{"model":"claude-fable-5"}]}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
		``,
	}, "\n")
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return 200, sse })
	stream, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), protoReq(""), protoLive(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close() //nolint:errcheck

	var resp *llm.Response
	for ev := range stream.Events() {
		if ev.Response != nil {
			resp = ev.Response
		}
	}
	if resp == nil {
		t.Fatal("no response in finish event")
	}
	if resp.Finish.Reason != llm.FinishReasonContentFilter || resp.Finish.Raw != "refusal" {
		t.Fatalf("Finish = %+v", resp.Finish)
	}
	if resp.Text() != "I can't help." {
		t.Fatalf("Text = %q", resp.Text())
	}
	if len(resp.Warnings) != 2 {
		t.Fatalf("want 2 warnings (fallback + refusal), got %v", resp.Warnings)
	}
	fb := resp.Warnings[0]
	if fb.Code != llm.WarningCodeModelFallback || !strings.Contains(fb.Message, "claude-fable-5") || !strings.Contains(fb.Message, "claude-sonnet-5") {
		t.Fatalf("fallback warning = %+v", fb)
	}
	ref := resp.Warnings[1]
	if ref.Code != llm.WarningCodeRefusal || !strings.Contains(ref.Message, "bio") || !strings.Contains(ref.Message, "bio risk") {
		t.Fatalf("refusal warning = %+v", ref)
	}
}

func TestStream_FallbackBlockVariantsAndUnknownDelta(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		events       []string
		wantWarnings int
		wantModels   []string
	}{
		{
			name: "full from and to alongside unknown future block",
			events: []string{
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"future_block","x":1}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"fallback","from":{"model":"claude-opus-5-5"},"to":{"model":"claude-opus-5"}}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":1}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":2,"content_block":{"type":"text"}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"ok"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":2}`,
			},
			wantWarnings: 1,
			wantModels:   []string{"claude-opus-5-5", "claude-opus-5"},
		},
		{
			name: "missing from",
			events: []string{
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"fallback","to":{"model":"claude-sonnet-5"}}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"text"}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":1}`,
			},
			wantWarnings: 1,
			wantModels:   []string{"claude-sonnet-5"},
		},
		{
			name: "missing to",
			events: []string{
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"fallback","from":{"model":"claude-fable-5"}}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"text"}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":1}`,
			},
			wantWarnings: 1,
			wantModels:   []string{"claude-fable-5"},
		},
		{
			name: "unknown delta on text block does not reclassify it as fallback",
			events: []string{
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"fallback_delta","to":{"model":"claude-opus-5"}}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
			},
			wantWarnings: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lines := append([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_f2","model":"claude-opus-5-5","usage":{"input_tokens":5}}}`,
				``,
			}, tc.events...)
			lines = append(lines,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
				``,
			)
			sse := strings.Join(lines, "\n")
			srv, _ := protoServer(t, func(*http.Request) (int, string) { return 200, sse })
			stream, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), protoReq(""), protoLive(srv))
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close() //nolint:errcheck

			var resp *llm.Response
			for ev := range stream.Events() {
				if ev.Response != nil {
					resp = ev.Response
				}
			}
			if resp == nil || resp.Text() != "ok" {
				t.Fatalf("resp = %+v, want text %q", resp, "ok")
			}
			if len(resp.Warnings) != tc.wantWarnings {
				t.Fatalf("warnings = %v, want %d", resp.Warnings, tc.wantWarnings)
			}
			for _, w := range resp.Warnings {
				if w.Code != llm.WarningCodeModelFallback || strings.TrimSpace(w.Message) == "" {
					t.Fatalf("warning = %+v, want code %q and non-empty message", w, llm.WarningCodeModelFallback)
				}
				for _, model := range tc.wantModels {
					if !strings.Contains(w.Message, model) {
						t.Errorf("warning message %q missing model %q", w.Message, model)
					}
				}
			}
		})
	}
}

func TestHasRecordedFallback(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "non-streaming fallback block",
			body: `{"id":"msg_1","model":"claude-fable-5","content":[{"type":"fallback","from":{"model":"claude-fable-5"},"to":{"model":"claude-sonnet-5"}},{"type":"text","text":"hi"}]}`,
			want: true,
		},
		{
			name: "non-streaming prose mentioning fallback is not a fallback block",
			body: `{"id":"msg_2","model":"claude-opus-5","content":[{"type":"text","text":"{\"type\":\"fallback\",\"from\":{\"model\":\"a\"},\"to\":{\"model\":\"b\"}}"}]}`,
			want: false,
		},
		{
			name: "streaming SSE fallback block",
			body: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_3\",\"model\":\"claude-fable-5\"}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"fallback\",\"from\":{\"model\":\"claude-fable-5\"},\"to\":{\"model\":\"claude-sonnet-5\"}}}\n\n",
			want: true,
		},
		{
			name: "streaming SSE unknown delta is ignored",
			body: "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"fallback_delta\",\"to\":{\"model\":\"claude-opus-5\"}}}\n\n",
			want: false,
		},
		{
			name: "streaming SSE text delta mentioning fallback is not a fallback block",
			body: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"fallback block\"}}\n\n",
			want: false,
		},
		{
			name: "empty body",
			body: "",
			want: false,
		},
		{
			name: "malformed body",
			body: "{not json fallback",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := HasRecordedFallback([]byte(tc.body)); got != tc.want {
				t.Errorf("HasRecordedFallback() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStream_RefusalWithoutStopDetails(t *testing.T) {
	t.Parallel()
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_r4","model":"claude-fable-5","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"declined"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":null},"usage":{"output_tokens":2}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
		``,
	}, "\n")
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return 200, sse })
	stream, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), protoReq(""), protoLive(srv))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close() //nolint:errcheck

	var resp *llm.Response
	for ev := range stream.Events() {
		if ev.Response != nil {
			resp = ev.Response
		}
	}
	if resp == nil {
		t.Fatal("no response in finish event")
	}
	if resp.Finish.Reason != llm.FinishReasonContentFilter || resp.Finish.Raw != "refusal" {
		t.Fatalf("Finish = %+v", resp.Finish)
	}
	if len(resp.Warnings) != 1 || resp.Warnings[0].Code != llm.WarningCodeRefusal || strings.TrimSpace(resp.Warnings[0].Message) == "" {
		t.Fatalf("Warnings = %+v, want 1 refusal warning with non-empty message", resp.Warnings)
	}
}

func TestParseRefusalBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		body    string
		wantCat string
		wantOK  bool
	}{
		{name: "empty", body: "", wantOK: false},
		{name: "json refusal with category", body: `{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber"}}`, wantCat: "cyber", wantOK: true},
		{name: "json bare refusal", body: `{"stop_reason":"refusal","stop_details":null}`, wantCat: "", wantOK: true},
		{name: "json prose mentioning refusal", body: `{"stop_reason":"end_turn","content":[{"type":"text","text":"refusal"}]}`, wantOK: false},
		{name: "sse refusal with category", body: "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\",\"stop_details\":{\"type\":\"refusal\",\"category\":\"bio\"}}}\n\n", wantCat: "bio", wantOK: true},
		{name: "sse prose mentioning refusal", body: "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"refusal\"}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n", wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cat, ok := ParseRefusalBody([]byte(tc.body))
			if ok != tc.wantOK || cat != tc.wantCat {
				t.Fatalf("ParseRefusalBody() = (%q, %v), want (%q, %v)", cat, ok, tc.wantCat, tc.wantOK)
			}
		})
	}
}

// streamResult drains a Messages SSE stream, returning the delivered text,
// the final response, and the terminal error.
func streamResult(t *testing.T, body string) (text string, resp *llm.Response, streamErr error) {
	t.Helper()
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return 200, body })
	stream, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), protoReq(""), protoLive(srv))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer stream.Close() //nolint:errcheck
	for ev := range stream.Events() {
		if ev.Type == llm.StreamEventTextDelta {
			text += ev.Delta
		} else if ev.Type == llm.StreamEventError {
			streamErr = ev.Err
		}
		if ev.Response != nil {
			resp = ev.Response
		}
	}
	return text, resp, streamErr
}

// TestFromAnthropicResponse_Refusal covers refusal stop details and warning
// shapes on the non-streaming Messages decode path.
func TestFromAnthropicResponse_Refusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                string
		raw                 map[string]any
		model               string
		wantMessageContains []string
		wantNonEmptyMessage bool
	}{
		{
			name: "category and explanation",
			raw: map[string]any{
				"id":    "msg_r1",
				"model": "claude-fable-5",
				"content": []any{
					map[string]any{"type": "text", "text": "I can't help with that."},
				},
				"stop_reason": "refusal",
				"stop_details": map[string]any{
					"type":        "refusal",
					"category":    "cyber",
					"explanation": "request involved malware development",
				},
				"usage": map[string]any{"input_tokens": float64(10), "output_tokens": float64(5)},
			},
			model:               "claude-fable-5",
			wantMessageContains: []string{"cyber", "malware development"},
		},
		{
			name: "null category",
			raw: map[string]any{
				"id":          "msg_r2",
				"model":       "claude-sonnet-5",
				"content":     []any{map[string]any{"type": "text", "text": "no"}},
				"stop_reason": "refusal",
				"stop_details": map[string]any{
					"type":        "refusal",
					"category":    nil,
					"explanation": "declined",
				},
			},
			model:               "claude-sonnet-5",
			wantMessageContains: []string{"declined"},
		},
		{
			name: "null stop_details",
			raw: map[string]any{
				"id":           "msg_r_null",
				"model":        "claude-sonnet-5",
				"content":      []any{map[string]any{"type": "text", "text": "no"}},
				"stop_reason":  "refusal",
				"stop_details": nil,
			},
			model:               "claude-sonnet-5",
			wantNonEmptyMessage: true,
		},
		{
			name: "absent stop_details",
			raw: map[string]any{
				"id":          "msg_r_absent",
				"model":       "claude-sonnet-5",
				"content":     []any{map[string]any{"type": "text", "text": "no"}},
				"stop_reason": "refusal",
			},
			model:               "claude-sonnet-5",
			wantNonEmptyMessage: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := fromAnthropicResponse(tt.raw, tt.model, nil)
			if r.Finish.Reason != llm.FinishReasonContentFilter || r.Finish.Raw != "refusal" {
				t.Fatalf("Finish = %+v", r.Finish)
			}
			if len(r.Warnings) != 1 {
				t.Fatalf("want 1 refusal warning, got %v", r.Warnings)
			}
			w := r.Warnings[0]
			if w.Code != llm.WarningCodeRefusal {
				t.Errorf("warning code = %q, want %q", w.Code, llm.WarningCodeRefusal)
			}
			for _, part := range tt.wantMessageContains {
				if !strings.Contains(w.Message, part) {
					t.Errorf("warning message missing %q: %q", part, w.Message)
				}
			}
			if tt.wantNonEmptyMessage && strings.TrimSpace(w.Message) == "" {
				t.Fatalf("Warnings = %v, want refusal warning with non-empty message", r.Warnings)
			}
		})
	}
}

// TestStream_Refusal covers refusal finish and warning handling on the
// streaming Messages decode path, with and without stop details.
func TestStream_Refusal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		sse   string
		check func(*testing.T, *llm.Response)
	}{
		{
			name: "with fallback block and stop details",
			sse: strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_r3","model":"claude-fable-5","usage":{"input_tokens":10}}}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"fallback","from":{"model":"claude-fable-5"},"to":{"model":"claude-sonnet-5"}}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"text"}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"I can't help."}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":1}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"bio","explanation":"bio risk"}},"usage":{"output_tokens":4,"iterations":[{"model":"claude-fable-5"}]}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
				``,
			}, "\n"),
			check: func(t *testing.T, resp *llm.Response) {
				if resp.Text() != "I can't help." {
					t.Fatalf("Text = %q", resp.Text())
				}
				if len(resp.Warnings) != 2 {
					t.Fatalf("want 2 warnings (fallback + refusal), got %v", resp.Warnings)
				}
				fb := resp.Warnings[0]
				if fb.Code != llm.WarningCodeModelFallback || !strings.Contains(fb.Message, "claude-fable-5") || !strings.Contains(fb.Message, "claude-sonnet-5") {
					t.Fatalf("fallback warning = %+v", fb)
				}
				ref := resp.Warnings[1]
				if ref.Code != llm.WarningCodeRefusal || !strings.Contains(ref.Message, "bio") || !strings.Contains(ref.Message, "bio risk") {
					t.Fatalf("refusal warning = %+v", ref)
				}
			},
		},
		{
			name: "without stop details",
			sse: strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_r4","model":"claude-fable-5","usage":{"input_tokens":10}}}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"declined"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":null},"usage":{"output_tokens":2}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
				``,
			}, "\n"),
			check: func(t *testing.T, resp *llm.Response) {
				if len(resp.Warnings) != 1 || resp.Warnings[0].Code != llm.WarningCodeRefusal || strings.TrimSpace(resp.Warnings[0].Message) == "" {
					t.Fatalf("Warnings = %+v, want 1 refusal warning with non-empty message", resp.Warnings)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, resp, _ := streamResult(t, tt.sse)
			if resp == nil {
				t.Fatal("no response in finish event")
			}
			if resp.Finish.Reason != llm.FinishReasonContentFilter || resp.Finish.Raw != "refusal" {
				t.Fatalf("Finish = %+v", resp.Finish)
			}
			tt.check(t, resp)
		})
	}
}
