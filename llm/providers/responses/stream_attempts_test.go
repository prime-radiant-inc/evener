package responses

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

// twoResponsesEvents is the opening of a Responses stream: the response is
// created and an output item is added, and nothing completes it.
const twoResponsesEvents = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}\n\n" +
	"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\n"

// stallingSSEClient delivers response headers synchronously, then stalls the
// response body. It has no socket/header scheduling race with the idle timer.
func stallingSSEClient(t *testing.T, prefix string) (*http.Client, *httptest.Server) {
	t.Helper()
	r, w := io.Pipe()
	stall := make(chan struct{})
	t.Cleanup(func() { r.Close(); close(stall) })
	client := &http.Client{Transport: idleAttemptRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			io.Copy(io.Discard, req.Body)
			req.Body.Close()
		}
		go func() { defer w.Close(); io.WriteString(w, prefix); <-stall }()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: r, Request: req}, nil
	})}
	return client, &httptest.Server{URL: "https://example.invalid"}
}

type idleAttemptRoundTripper func(*http.Request) (*http.Response, error)

func (f idleAttemptRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestStreamAttemptRecords pins that the canonical attempt record is appended
// before a completed stream's finish event and that a mid-body SSE stall is
// classified as a provider timeout.
func TestStreamAttemptRecords(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		group       string
		realServer  bool
		wantOutcome apilog.AttemptOutcomeClass
	}{
		{
			name:        "attempt recorded before terminal finish event",
			group:       "ag_responses_stream_order",
			realServer:  true,
			wantOutcome: apilog.AttemptSuccess,
		},
		{
			name:        "SSE read timeout recorded as provider timeout",
			group:       "ag_responses_sse_timeout",
			wantOutcome: apilog.AttemptProviderTimeout,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(t *testing.T) {
				sink := &captureSink{}
				ctx := llm.WithAPIAttemptSink(
					llm.WithAPIAttemptGroup(t.Context(), llm.NewAPIAttemptGroup(tc.group)),
					sink,
				)
				var s llm.Stream
				var err error
				if tc.realServer {
					srv, _ := server(t, 200, responseSSE)
					s, err = (&Protocol{Client: srv.Client()}).Stream(ctx, userReq("hi"), liveRes(srv, openaiCaps))
				} else {
					client, srv := stallingSSEClient(t, twoResponsesEvents)
					req := userReq("hi")
					req.AdapterTimeout = &llm.AdapterTimeout{StreamRead: time.Millisecond}
					s, err = (&Protocol{Client: client}).Stream(ctx, req, liveRes(srv, openaiCaps))
				}
				if err != nil {
					t.Fatal(err)
				}
				sawFinish := false
				for ev := range s.Events() {
					if tc.realServer && ev.Type == llm.StreamEventError {
						t.Fatalf("stream error: %v", ev.Err)
					}
					if ev.Type == llm.StreamEventFinish {
						sawFinish = true
						if got := len(sink.records()); got != 1 {
							t.Fatalf("attempts visible at finish = %d, want 1", got)
						}
					}
				}
				if tc.realServer {
					if !sawFinish {
						t.Fatal("stream ended without a finish event")
					}
				} else {
					llm.WaitForPriorAPIAttempts(ctx)
				}
				attempts := sink.records()
				if len(attempts) != 1 {
					t.Fatalf("attempts = %d, want 1", len(attempts))
				}
				if got := attempts[0].Outcome; got != tc.wantOutcome {
					t.Fatalf("attempt outcome = %q, want %q", got, tc.wantOutcome)
				}
			}
			if tc.realServer {
				run(t)
			} else {
				synctest.Test(t, run)
			}
		})
	}
}
