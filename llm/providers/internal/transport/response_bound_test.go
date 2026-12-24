package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// repeatReader serves chunk n times over, at most the rest of one chunk per
// read like a network body, standing in for a provider that keeps sending.
type repeatReader struct {
	chunk []byte
	n     int
	at    int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, io.EOF
	}
	copied := copy(p, r.chunk[r.at:])
	r.at += copied
	if r.at == len(r.chunk) {
		r.at = 0
		r.n--
	}
	return copied, nil
}

// A body is delivered whole up to the bound, a body of exactly the bound ends
// at its own EOF, and one byte more fails with ErrResponseTooLarge.
func TestBoundResponseBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		size    int
		wantErr bool
	}{
		{size: 15},
		{size: 16},
		{size: 17, wantErr: true},
		{size: 64 << 10, wantErr: true},
	} {
		got, err := io.ReadAll(BoundResponseBody(&repeatReader{chunk: []byte("x"), n: tc.size}, 16))
		if tc.wantErr && !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("%d-byte body: err = %v, want ErrResponseTooLarge", tc.size, err)
		}
		if !tc.wantErr && err != nil {
			t.Fatalf("%d-byte body: err = %v, want none", tc.size, err)
		}
		if want := min(tc.size, 16); len(got) != want {
			t.Fatalf("%d-byte body: read %d bytes, want %d", tc.size, len(got), want)
		}
	}
}

// skipProductionSizeUnderRace skips a test that buffers events near the
// production bounds: race instrumentation multiplies that memory several times
// over and checks nothing a single-goroutine parse can get wrong.
func skipProductionSizeUnderRace(t *testing.T) {
	t.Helper()
	if raceDetectorEnabled {
		t.Skip("buffers production-size events, which race instrumentation multiplies several times over")
	}
}

// The longest real reply streams to completion: a million single-token text
// deltas (several times the largest output-token limit any provider offers)
// followed by a closing event that repeats the reply with generated images.
func TestRun_HugeRealStreamCompletes(t *testing.T) {
	t.Parallel()
	skipProductionSizeUnderRace(t)
	const deltas = 1_000_000
	delta := []byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" token\"}}\n\n")
	closing := "event: message_stop\ndata: {\"type\":\"message_stop\",\"image\":\"" + strings.Repeat("iVBORw0KGgo", 32<<20/11) + "\"}\n\n"
	body := io.MultiReader(&repeatReader{chunk: delta, n: deltas}, strings.NewReader(closing))

	finished := false
	seen := 0
	r := &StreamRunner{
		Provider: "anthropic",
		Resp:     &http.Response{Body: io.NopCloser(body)},
		Stream:   llm.NewChanStream(nil),
		OnEvent: func(ev llm.SSEEvent) error {
			seen++
			finished = ev.Event == "message_stop"
			return nil
		},
		Finished:      &finished,
		IncompleteMsg: "anthropic stream ended without completion",
	}
	got := drain(context.Background(), t, r)
	if len(got) != 0 || !finished || seen != deltas+1 {
		t.Fatalf("events = %+v, finished = %v, seen = %d; want a clean finish after %d events", got, finished, seen, deltas+1)
	}
}

// A response that outgrows a bound ends its request with a stream error that
// retrying cannot fix, whether the provider keeps sending small events past
// the response budget or sends one line that never ends. The adapter's
// TerminalError hook does not reclassify it.
func TestRun_OversizedResponseEndsTheRequest(t *testing.T) {
	t.Parallel()
	keepalive := bytes.Repeat([]byte(": "+strings.Repeat("x", 1021)+"\n"), 32)
	for _, tc := range []struct {
		name           string
		body           io.Reader
		want           error
		buffersAnEvent bool
	}{
		{
			name: "events past the response budget",
			body: &repeatReader{chunk: keepalive, n: (maxStreamResponseBytes + 64<<20) / len(keepalive)},
			want: ErrResponseTooLarge,
		},
		{
			name:           "one line past the event bound",
			body:           io.MultiReader(strings.NewReader("data: "), &repeatReader{chunk: bytes.Repeat([]byte("x"), 32<<10), n: 5 << 10}),
			want:           llm.ErrSSEEventTooLarge,
			buffersAnEvent: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.buffersAnEvent {
				skipProductionSizeUnderRace(t)
			}
			finished := false
			hookCalls := 0
			r := &StreamRunner{
				Provider:      "responses",
				Resp:          &http.Response{Body: io.NopCloser(tc.body)},
				Stream:        llm.NewChanStream(nil),
				OnEvent:       func(llm.SSEEvent) error { return nil },
				Finished:      &finished,
				IncompleteMsg: "responses stream ended without completion",
				TerminalError: func(error) error {
					hookCalls++
					return errors.New("the hook must not reclassify a bound violation")
				},
			}
			got := drain(context.Background(), t, r)
			if hookCalls != 0 || len(got) != 1 || got[0].Type != llm.StreamEventError {
				t.Fatalf("hookCalls = %d, events = %+v; want one terminal error from the runner", hookCalls, got)
			}
			err := got[0].Err
			if !errors.Is(err, tc.want) {
				t.Fatalf("terminal error = %v, want %v", err, tc.want)
			}
			if _, ok := errors.AsType[*llm.StreamError](err); !ok || llm.Classify(err) != llm.ErrorClassPermanent {
				t.Fatalf("terminal error = %T (%v), want a permanent *llm.StreamError", err, err)
			}
		})
	}
}
