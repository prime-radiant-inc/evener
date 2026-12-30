package protocolhttp

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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

// boundTestCall is a completion call to path on srv.
func boundTestCall(srv *httptest.Server, path string) *Call {
	return &Call{Operation: "responses.create", Method: http.MethodPost, URL: srv.URL + path, Body: map[string]any{}, Req: llm.Request{Model: "m"}, Res: testRes(srv.URL, registry.AuthBearer), Client: srv.Client()}
}

// gzipMember compresses data once. A gzip body may be many members in a row, so a
// server can send a large body by repeating one small member.
func gzipMember(t *testing.T, data string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A buffered 2xx body is bounded after decompression. A large real body, a
// completion carrying multi-image output above 64 MiB, decodes whole; a longer
// one ends with a permanent stream error so DefaultRetryPolicy stops after one
// attempt instead of repeating the same oversized download eleven times.
func TestBufferedReplyBodiesAreBounded(t *testing.T) {
	t.Parallel()
	skipProductionSizeUnderRace(t)
	const imageParts = 80
	imagePart := strings.Repeat("iVBORw0KGgo", 1<<20/11)
	imageLen := imageParts * len(imagePart)
	large := slices.Concat(gzipMember(t, `{"id":"r1","image":"`), bytes.Repeat(gzipMember(t, imagePart), imageParts), gzipMember(t, `"}`))
	oversized := bytes.Repeat(gzipMember(t, strings.Repeat("x", 1<<20)), maxResponseBodyBytes>>20+1)
	var oversizedHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		switch r.URL.Path {
		case "/large":
			_, _ = w.Write(large)
		case "/oversized":
			oversizedHits++
			_, _ = w.Write(oversized)
		}
	}))
	defer srv.Close()

	var gotImage int
	err := Do(context.Background(), boundTestCall(srv, "/large"), func(r *Result) (*llm.Response, error) {
		s, _ := r.Raw["image"].(string)
		gotImage = len(s)
		return &llm.Response{}, nil
	})
	if err != nil || gotImage != imageLen {
		t.Fatalf("large body: image = %d bytes, err = %v; want %d bytes decoded", gotImage, err, imageLen)
	}

	noSleep := func(context.Context, time.Duration) error { return nil }
	_, err = llm.Retry(context.Background(), llm.DefaultRetryPolicy(), noSleep, nil, func() (*llm.Response, error) {
		return nil, Do(context.Background(), boundTestCall(srv, "/oversized"), func(*Result) (*llm.Response, error) {
			t.Error("an oversized body must not reach the decoder")
			return nil, nil
		})
	})
	if !errors.Is(err, transport.ErrResponseTooLarge) {
		t.Fatalf("oversized body error = %v, want ErrResponseTooLarge", err)
	}
	if llm.Classify(err) != llm.ErrorClassPermanent {
		t.Fatalf("oversized body error = %v classifies as %v, want permanent", err, llm.Classify(err))
	}
	if oversizedHits != 1 {
		t.Fatalf("oversized body attempted %d times under DefaultRetryPolicy, want 1", oversizedHits)
	}
	want := testRes(srv.URL, registry.AuthBearer).Instance
	if typed, ok := errors.AsType[llm.Error](err); !ok || typed.Provider() != want || typed.Retryable() {
		t.Fatalf("oversized body error = %T (%v), want a non-retryable llm.Error attributed to %q", err, err, want)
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
	echoed := bytes.Repeat(gzipMember(t, strings.Repeat("x", 1<<20)), 8)
	cases := map[string]struct {
		status        int
		before, after string
		want          llm.ErrorKind
	}{
		"/context-length": {http.StatusBadRequest, `{"input":"`, `","error":{"code":"context_length_exceeded"}}`, llm.KindContextLength},
		"/usage-limit":    {http.StatusTooManyRequests, `{"error":{"type":"usage_limit_reached","resets_in_seconds":3600},"input":"`, `"}`, llm.KindQuotaExceeded},
	}
	bodies := map[string][]byte{}
	for path, tc := range cases {
		bodies[path] = slices.Concat(gzipMember(t, tc.before), echoed, gzipMember(t, tc.after))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(cases[r.URL.Path].status)
		_, _ = w.Write(bodies[r.URL.Path])
	}))
	defer srv.Close()
	for path, tc := range cases {
		c := boundTestCall(srv, path)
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
	spaces := gzipMember(t, strings.Repeat(" ", 1<<20))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large-rate-limit":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write(largeError)
		case "/inflating-rate-limit":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusTooManyRequests)
			for r.Context().Err() == nil {
				if _, err := w.Write(spaces); err != nil {
					return
				}
			}
		}
	}))
	defer srv.Close()

	// An unbounded read of the inflating body runs until this deadline and
	// then fails as a timeout, never as a rate limit.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, path := range []string{"/large-rate-limit", "/inflating-rate-limit"} {
		if _, err := Stream(ctx, boundTestCall(srv, path), nil); llm.Kind(err) != llm.KindRateLimit {
			t.Fatalf("%s: stream error = %v (kind %v), want a rate limit", path, err, llm.Kind(err))
		}
		if err := Do(ctx, boundTestCall(srv, path), nil); llm.Kind(err) != llm.KindRateLimit {
			t.Fatalf("%s: error = %v (kind %v), want a rate limit", path, err, llm.Kind(err))
		}
	}
}
