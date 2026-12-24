package protocolhttp

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/transport"
	"primeradiant.com/evener/llm/registry"
)

// skipProductionSizeUnderRace skips a test that buffers bodies near the
// production bounds: race instrumentation multiplies that memory several times
// over and checks nothing a single-goroutine read can get wrong.
func skipProductionSizeUnderRace(t *testing.T) {
	t.Helper()
	if raceDetectorEnabled {
		t.Skip("buffers production-size bodies, which race instrumentation multiplies several times over")
	}
}

// A buffered 2xx body is bounded after decompression. A large real body, a
// completion carrying a generated image, decodes whole; a longer one is a
// retryable stream error, like any other reply cut off mid-body.
func TestBufferedReplyBodiesAreBounded(t *testing.T) {
	t.Parallel()
	skipProductionSizeUnderRace(t)
	image := strings.Repeat("iVBORw0KGgo", 32<<20/11)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			_, _ = w.Write([]byte(`{"id":"r1","image":"` + image + `"}`))
		case "/oversized":
			chunk := bytes.Repeat([]byte("x"), 1<<20)
			for range maxResponseBodyBytes/len(chunk) + 1 {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		}
	}))
	defer srv.Close()
	res := testRes(srv.URL, registry.AuthBearer)
	call := func(path string) *Call {
		return &Call{Operation: "responses.create", Method: http.MethodPost, URL: srv.URL + path, Body: map[string]any{}, Req: llm.Request{Model: "m"}, Res: res, Client: srv.Client()}
	}

	var gotImage int
	err := Do(context.Background(), call("/large"), func(r *Result) (*llm.Response, error) {
		s, _ := r.Raw["image"].(string)
		gotImage = len(s)
		return &llm.Response{}, nil
	})
	if err != nil || gotImage != len(image) {
		t.Fatalf("large body: image = %d bytes, err = %v; want %d bytes decoded", gotImage, err, len(image))
	}

	err = Do(context.Background(), call("/oversized"), func(*Result) (*llm.Response, error) {
		t.Error("an oversized body must not reach the decoder")
		return nil, nil
	})
	if !errors.Is(err, transport.ErrResponseTooLarge) {
		t.Fatalf("oversized body error = %v, want ErrResponseTooLarge", err)
	}
	if llm.Classify(err) != llm.ErrorClassRetryable {
		t.Fatalf("oversized body error = %v classifies as %v, want retryable", err, llm.Classify(err))
	}
	if typed, ok := errors.AsType[llm.Error](err); !ok || typed.Provider() != res.Instance {
		t.Fatalf("oversized body error = %T (%v), want an llm.Error attributed to %q", err, err, res.Instance)
	}
}

// countingReader serves an endless body of spaces and counts the bytes read
// from it.
type countingReader struct{ n int64 }

func (r *countingReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	r.n += int64(len(p))
	return len(p), nil
}

// A non-2xx body is read only up to the bound: an endless one stops there with
// the bytes read so far.
func TestErrorBodyReadStopsAtTheBound(t *testing.T) {
	t.Parallel()
	skipProductionSizeUnderRace(t)
	endless := &countingReader{}
	got, err := readResponseBody(&http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(endless)})
	if !errors.Is(err, transport.ErrResponseTooLarge) {
		t.Fatalf("endless error body: error = %v, want ErrResponseTooLarge", err)
	}
	if len(got) != maxResponseBodyBytes || endless.n > maxResponseBodyBytes+1 {
		t.Fatalf("endless error body: kept %d bytes after reading %d, want %d kept and at most %d read", len(got), endless.n, maxResponseBodyBytes, maxResponseBodyBytes+1)
	}
}

// An error body that echoes a large request still classifies by the code in
// its JSON, wherever the echo sits, so a spent quota is not retried and an
// overlong context reaches compaction.
func TestErrorBodiesEchoingALargeRequestClassifyByCode(t *testing.T) {
	t.Parallel()
	skipProductionSizeUnderRace(t)
	echo := `"input":"` + strings.Repeat("x", 24<<20) + `"`
	cases := map[string]struct {
		status int
		body   string
		want   llm.ErrorKind
	}{
		"/context-length": {http.StatusBadRequest, `{` + echo + `,"error":{"code":"context_length_exceeded"}}`, llm.KindContextLength},
		"/usage-limit":    {http.StatusTooManyRequests, `{"error":{"type":"usage_limit_reached","resets_in_seconds":3600},` + echo + `}`, llm.KindQuotaExceeded},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(cases[r.URL.Path].status)
		_, _ = io.WriteString(w, cases[r.URL.Path].body)
	}))
	defer srv.Close()
	for path, tc := range cases {
		c := &Call{Operation: "responses.create", Method: http.MethodPost, URL: srv.URL + path, Body: map[string]any{}, Req: llm.Request{Model: "m"}, Res: testRes(srv.URL, registry.AuthBearer), Client: srv.Client()}
		if _, err := Stream(context.Background(), c, nil); llm.Kind(err) != tc.want {
			t.Errorf("%s: stream error kind = %v, want %v", path, llm.Kind(err), tc.want)
		}
		if err := Do(context.Background(), c, nil); llm.Kind(err) != tc.want {
			t.Errorf("%s: error kind = %v, want %v", path, llm.Kind(err), tc.want)
		}
	}
}

// An error body is classified by its status whether it is large or a small
// compressed body that inflates without end, so the retry path promptly sees a
// rate limit as a rate limit.
func TestBufferedErrorBodiesAreBounded(t *testing.T) {
	t.Parallel()
	skipProductionSizeUnderRace(t)
	largeError := []byte(`{"error":{"message":"slow down","type":"rate_limit_error","detail":"` + strings.Repeat("x", 256<<10) + `"}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large-rate-limit":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write(largeError)
		case "/inflating-rate-limit":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusTooManyRequests)
			zw := gzip.NewWriter(w)
			chunk := bytes.Repeat([]byte(" "), 1<<20)
			for r.Context().Err() == nil {
				if _, err := zw.Write(chunk); err != nil {
					return
				}
				if err := zw.Flush(); err != nil {
					return
				}
			}
		}
	}))
	defer srv.Close()
	res := testRes(srv.URL, registry.AuthBearer)
	call := func(path string) *Call {
		return &Call{Operation: "responses.create", Method: http.MethodPost, URL: srv.URL + path, Body: map[string]any{}, Req: llm.Request{Model: "m"}, Res: res, Client: srv.Client()}
	}

	// An unbounded read of the inflating body runs until this deadline and
	// then fails as a timeout, never as a rate limit.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, path := range []string{"/large-rate-limit", "/inflating-rate-limit"} {
		if _, err := Stream(ctx, call(path), nil); llm.Kind(err) != llm.KindRateLimit {
			t.Fatalf("%s: stream error = %v (kind %v), want a rate limit", path, err, llm.Kind(err))
		}
		if err := Do(ctx, call(path), nil); llm.Kind(err) != llm.KindRateLimit {
			t.Fatalf("%s: error = %v (kind %v), want a rate limit", path, err, llm.Kind(err))
		}
	}
}
