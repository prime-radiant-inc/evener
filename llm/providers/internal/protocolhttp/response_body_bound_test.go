package protocolhttp

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/transport"
	"primeradiant.com/evener/llm/registry"
)

// gzipped compresses body for a Content-Encoding: gzip response.
func gzipped(body []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(body)
	_ = zw.Close()
	return buf.Bytes()
}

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
// completion carrying a generated image, decodes whole; a longer one ends the
// request with an error the retry chain does not repeat, since the same
// request would outgrow the bound again.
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
	if llm.Classify(err) != llm.ErrorClassPermanent {
		t.Fatalf("oversized body error = %v classifies as %v, want permanent", err, llm.Classify(err))
	}
	if typed, ok := errors.AsType[llm.Error](err); !ok || typed.Provider() != res.Instance {
		t.Fatalf("oversized body error = %T (%v), want an llm.Error attributed to %q", err, err, res.Instance)
	}
}

// An error body is classified by its status whether it is large or inflates
// past its bound, so the retry path sees a rate limit as a rate limit.
func TestBufferedErrorBodiesAreBounded(t *testing.T) {
	t.Parallel()
	largeError := []byte(`{"error":{"message":"slow down","type":"rate_limit_error","detail":"` + strings.Repeat("x", 256<<10) + `"}}`)
	oversizedError := gzipped(bytes.Repeat([]byte(" "), maxErrorBodyBytes+1))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large-rate-limit":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write(largeError)
		case "/oversized-rate-limit":
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write(oversizedError)
		}
	}))
	defer srv.Close()
	res := testRes(srv.URL, registry.AuthBearer)
	call := func(path string) *Call {
		return &Call{Operation: "responses.create", Method: http.MethodPost, URL: srv.URL + path, Body: map[string]any{}, Req: llm.Request{Model: "m"}, Res: res, Client: srv.Client()}
	}

	for _, path := range []string{"/large-rate-limit", "/oversized-rate-limit"} {
		if _, err := Stream(context.Background(), call(path), nil); llm.Kind(err) != llm.KindRateLimit {
			t.Fatalf("%s: error = %v (kind %v), want a rate limit", path, err, llm.Kind(err))
		}
		if err := Do(context.Background(), call(path), nil); llm.Kind(err) != llm.KindRateLimit {
			t.Fatalf("%s: error = %v (kind %v), want a rate limit", path, err, llm.Kind(err))
		}
	}
}
