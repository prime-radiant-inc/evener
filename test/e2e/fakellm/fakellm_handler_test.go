package fakellm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestTerminalHTTPFailure(t *testing.T) {
	t.Parallel()
	srv, err := New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"stream":true,"tools":[{}]}`)).WithContext(ctx)
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.handleChat(recorder, request)
	}()
	call, err := srv.Next(ctx.Done())
	if err != nil {
		t.Fatal(err)
	}
	call.RespondHTTPError(http.StatusBadRequest, "fixture_failure")
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusBadRequest || body.Error.Code != "fixture_failure" {
		t.Fatalf("HTTP failure: status=%d code=%q", recorder.Code, body.Error.Code)
	}
}

// TestHandleModels covers the /v1/models handler.
func TestHandleModels(t *testing.T) {
	srv, err := NewOn("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	srv.handleModels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("models status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), ModelID) {
		t.Fatalf("models body missing model ID: %s", rec.Body.String())
	}
}

// TestHandleChatDecodeError covers the JSON decode error path.
func TestHandleChatDecodeError(t *testing.T) {
	srv, err := NewOn("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("not json"))
	srv.handleChat(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("decode error status = %d, want 400", rec.Code)
	}
}

// TestHandleChatNoTools covers the no-tools (namer) path.
func TestHandleChatNoTools(t *testing.T) {
	srv, err := NewOn("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	body := `{"model":"test","messages":[{"role":"user","content":"name this"}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	srv.handleChat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("no-tools status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Fake Session") {
		t.Fatalf("no-tools body should contain auto name: %s", rec.Body.String())
	}
}

// TestHandleChatStreamNoTools covers the streaming no-tools path.
func TestHandleChatStreamNoTools(t *testing.T) {
	srv, err := NewOn("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	body := `{"model":"test","stream":true,"messages":[{"role":"user","content":"name this"}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	srv.handleChat(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream no-tools status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "data:") {
		t.Fatalf("stream body should contain SSE data: %s", rec.Body.String())
	}
}

func TestAHeldAnswerStreamsItsContentAndFinishesOnRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Built in place: a listener's goroutine would keep the bubble busy.
		srv := &Server{calls: make(chan *Call), closed: make(chan struct{}), held: make(chan struct{})}
		rec := httptest.NewRecorder()
		go srv.handleChat(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"stream":true,"tools":[{}]}`)))
		call, err := srv.Next(nil)
		if err != nil {
			t.Fatal(err)
		}
		call.HoldFinish()
		call.RespondText("E2E_HELD_CONTENT")

		const finished = `"finish_reason":"stop"`
		synctest.Wait()
		if got := rec.Body.String(); !strings.Contains(got, "E2E_HELD_CONTENT") || strings.Contains(got, finished) {
			t.Fatalf("held stream = %s, want the content without a finish reason", got)
		}
		srv.finishHeld(httptest.NewRecorder(), nil)
		synctest.Wait()
		if got := rec.Body.String(); !strings.Contains(got, finished) {
			t.Fatalf("stream after the finish request = %s, want a finish reason", got)
		}
	})
}

func TestAnAnswerInPiecesStreamsEachPieceWhenItIsLetGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Built in place: a listener's goroutine would keep the bubble busy.
		srv := &Server{calls: make(chan *Call), closed: make(chan struct{}), held: make(chan struct{})}
		rec := httptest.NewRecorder()
		go srv.handleChat(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"stream":true,"tools":[{}]}`)))
		call, err := srv.Next(nil)
		if err != nil {
			t.Fatal(err)
		}
		next := make(chan struct{})
		call.RespondTextInPieces(next, "one", "two", "three")

		wantStream := func(pieces []string, finished bool) {
			t.Helper()
			synctest.Wait()
			if got, done := streamedText(t, rec.Body.String()); !slices.Equal(got, pieces) || done != finished {
				t.Fatalf("stream has pieces %q, finished %t; want %q, %t", got, done, pieces, finished)
			}
		}
		wantStream([]string{"one"}, false)
		next <- struct{}{}
		wantStream([]string{"one", "two"}, false)
		next <- struct{}{}
		wantStream([]string{"one", "two", "three"}, false)
		close(next)
		wantStream([]string{"one", "two", "three"}, true)
	})
}

// streamedText returns the content of each delta in an SSE stream, and whether
// the stream has a finish reason.
func streamedText(t *testing.T, stream string) (pieces []string, finished bool) {
	t.Helper()
	for line := range strings.Lines(stream) {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatal(err)
		}
		for _, choice := range chunk.Choices {
			if choice.Delta.Content != "" {
				pieces = append(pieces, choice.Delta.Content)
			}
			finished = finished || choice.FinishReason != ""
		}
	}
	return pieces, finished
}

// TestHandleUnexpectedPath covers the catch-all 404 handler.
func TestHandleUnexpectedPath(t *testing.T) {
	srv, err := NewOn("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/unexpected", nil)
	srv.http.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unexpected path status = %d, want 404", rec.Code)
	}
}

// TestNonStreamBodyTextReply covers the text (non-tool) reply path.
func TestNonStreamBodyTextReply(t *testing.T) {
	out := nonStreamBody(reply{text: "hello"})
	if !strings.Contains(string(out), `"content":"hello"`) {
		t.Fatalf("nonStreamBody text reply = %s, want content hello", out)
	}
	if !strings.Contains(string(out), `"finish_reason":"stop"`) {
		t.Fatalf("nonStreamBody text reply = %s, want finish_reason stop", out)
	}
}

// TestNonStreamBodyToolReply covers the tool reply path.
func TestNonStreamBodyToolReply(t *testing.T) {
	out := nonStreamBody(reply{toolName: "read_file", toolArgs: map[string]any{"path": "x"}, toolID: "call-1"})
	if !strings.Contains(string(out), `"finish_reason":"tool_calls"`) {
		t.Fatalf("nonStreamBody tool reply = %s, want finish_reason tool_calls", out)
	}
	if !strings.Contains(string(out), `"read_file"`) {
		t.Fatalf("nonStreamBody tool reply = %s, want tool name", out)
	}
}

// TestPreviousToolCallIDNonMapCall covers the non-map tool_call entry path.
func TestPreviousToolCallIDNonMapCall(t *testing.T) {
	call := &Call{
		Body: map[string]any{
			"messages": []any{
				map[string]any{"role": "assistant", "tool_calls": []any{
					"not a map",
					map[string]any{"id": "call-z"},
				}},
			},
		},
	}
	if got := call.PreviousToolCallID(); got != "call-z" {
		t.Fatalf("PreviousToolCallID() = %q, want call-z", got)
	}
}

// TestNewOnBadAddr covers the listen error path.
func TestNewOnBadAddr(t *testing.T) {
	_, err := NewOn("invalid:addr:format:extra")
	if err == nil {
		t.Fatalf("NewOn with bad addr should error")
	}
}

// TestServerAddrAndBaseURL covers the Addr and BaseURL methods.
func TestServerAddrAndBaseURL(t *testing.T) {
	srv, err := NewOn("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if srv.Addr() == "" {
		t.Fatalf("Addr should not be empty")
	}
	if !strings.HasPrefix(srv.BaseURL(), "http://") {
		t.Fatalf("BaseURL = %q, want http:// prefix", srv.BaseURL())
	}
}

// TestHoldNamerParksTheNamerReply covers HoldNamer: a namer request is not
// answered until the hold is released, and Close or the request ending lets
// it go without an answer.
func TestHoldNamerParksTheNamerReply(t *testing.T) {
	for _, tc := range []struct {
		name     string
		let      func(srv *Server, release, cancel func())
		wantName bool
	}{
		{name: "release", let: func(_ *Server, release, _ func()) { release() }, wantName: true},
		{name: "close", let: func(srv *Server, _, _ func()) { srv.Close() }},
		{name: "request ends", let: func(_ *Server, _, cancel func()) { cancel() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := NewOn("127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()

			release := srv.HoldNamer()
			defer release()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				body := `{"model":"test","messages":[{"role":"user","content":"name this"}]}`
				rec := httptest.NewRecorder()
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
				srv.handleChat(rec, req)
				answered <- rec
			}()
			select {
			case rec := <-answered:
				t.Fatalf("the held namer request was answered: %d %s", rec.Code, rec.Body.String())
			case <-time.After(50 * time.Millisecond):
			}
			tc.let(srv, release, cancel)
			select {
			case rec := <-answered:
				if got := strings.Contains(rec.Body.String(), "Fake Session"); got != tc.wantName {
					t.Fatalf("namer answered with the name = %t, want %t: %d %s", got, tc.wantName, rec.Code, rec.Body.String())
				}
			// TRIPWIRE: a hang guard only; the let-go handler returns at once.
			case <-time.After(10 * time.Second):
				t.Fatal("the held namer request never returned")
			}
		})
	}
}

// Tests branch on Contains, so a false answer has to mean the text is absent.
func TestCallContainsReportsOnlyTextTheRequestCarries(t *testing.T) {
	call := &Call{
		Body: map[string]any{
			"messages": []any{
				map[string]any{"role": "user", "content": "hello world"},
			},
		},
	}
	if !call.Contains("world") {
		t.Fatalf("Contains('world') should be true")
	}
	if call.Contains("missing") {
		t.Fatalf("Contains('missing') should be false")
	}
}

func TestNextOnClosedServerReturnsAnError(t *testing.T) {
	srv, err := NewOn("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()
	_, err = srv.Next(nil)
	if err == nil {
		t.Fatalf("Next on closed server should error")
	}
}

func TestNextStopsWaitingWhenDoneIsClosed(t *testing.T) {
	srv, err := NewOn("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	done := make(chan struct{})
	close(done)
	_, err = srv.Next(done)
	if err == nil {
		t.Fatalf("Next with closed done should error")
	}
}

func TestASecondAnswerToACallIsDropped(t *testing.T) {
	c := &Call{reply: make(chan reply, 1)}
	c.RespondText("first")
	first, ok := <-c.reply
	wantFirst := reply{text: "first"}
	if !ok || !reflect.DeepEqual(first, wantFirst) {
		t.Fatalf("first reply = %#v, %v; want %#v, true", first, ok, wantFirst)
	}
	c.RespondText("second")
	if second, ok := <-c.reply; ok {
		t.Fatalf("second RespondText published another reply: %#v", second)
	}
}

// Tests match on Texts lines such as "user: <prompt>", and assert a line is
// absent, so every message must appear once as "<role>: <text>" whichever
// content shape it carries.
func TestCallTextsListsEachMessageAsRoleAndText(t *testing.T) {
	call := &Call{
		Body: map[string]any{
			"messages": []any{
				map[string]any{"role": "user", "content": "hello"},
				map[string]any{"role": "assistant", "content": []any{
					map[string]any{"type": "text", "text": "hi there"},
				}},
				"not a map",
			},
		},
	}
	want := []string{"user: hello", "assistant: hi there"}
	if got := call.Texts(); !slices.Equal(got, want) {
		t.Fatalf("Texts() = %q, want %q", got, want)
	}
}

// The id is the handle that tells two sessions apart, so it must be the id of
// the most recent tool call in the replayed conversation.
func TestPreviousToolCallIDIsTheNewestIDInTheConversation(t *testing.T) {
	call := &Call{
		Body: map[string]any{
			"messages": []any{
				map[string]any{"role": "assistant", "tool_calls": []any{
					map[string]any{"id": "call-1", "type": "function"},
				}},
				map[string]any{"role": "tool", "tool_call_id": "call-1"},
				map[string]any{"role": "assistant", "tool_calls": []any{
					map[string]any{"id": "call-2", "type": "function"},
				}},
			},
		},
	}
	if got := call.PreviousToolCallID(); got != "call-2" {
		t.Fatalf("PreviousToolCallID() = %q, want call-2", got)
	}
}
