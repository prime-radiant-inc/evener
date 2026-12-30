package webfetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func TestWebFetchCacheKey(t *testing.T) {
	t.Parallel()
	// Same URL must produce same key.
	k1 := webFetchCacheKey("https://example.com/docs")
	k2 := webFetchCacheKey("https://example.com/docs")
	if k1 != k2 {
		t.Fatalf("same URL produced different keys: %q vs %q", k1, k2)
	}
	// Different URLs must produce different keys.
	k3 := webFetchCacheKey("https://example.com/other")
	if k1 == k3 {
		t.Fatalf("different URLs produced same key: %q", k1)
	}
	// Key should be hex and a reasonable length.
	if len(k1) != 16 {
		t.Fatalf("expected 16-char hex key, got %d chars: %q", len(k1), k1)
	}
}

func TestWebFetchCachePath(t *testing.T) {
	t.Parallel()
	cacheDir := t.TempDir()

	// Sample dates before and after the SUT call to tolerate a midnight boundary crossing.
	dateBefore := time.Now().UTC().Format("2006-01-02")
	p := webFetchCachePath(cacheDir, "https://example.com/docs")
	dateAfter := time.Now().UTC().Format("2006-01-02")

	// Should contain a valid UTC date (either side of any midnight boundary).
	if !strings.Contains(p, dateBefore) && !strings.Contains(p, dateAfter) {
		t.Fatalf("cache path %q missing today's date (before=%q, after=%q)", p, dateBefore, dateAfter)
	}

	// Should be an absolute path under <cacheDir>/web_cache/date/hash.
	wantKey := webFetchCacheKey("https://example.com/docs")
	// Use whichever date the SUT actually embedded in the path.
	usedDate := dateBefore
	if strings.Contains(p, dateAfter) {
		usedDate = dateAfter
	}
	want := filepath.Join(cacheDir, "web_cache", usedDate, wantKey)
	if p != want {
		t.Fatalf("cache path:\n  got  %q\n  want %q", p, want)
	}
}

func TestExtFromContentType(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ct   string
		want string
	}{
		{"text/html; charset=utf-8", ".html"},
		{"text/HTML", ".html"},
		{"application/json", ".json"},
		{"text/plain", ".txt"},
		{"text/xml", ".xml"},
		{"application/xml", ".xml"},
		{"application/octet-stream", ".bin"},
		{"", ".bin"},
	}
	for _, tc := range cases {
		got := extFromContentType(tc.ct)
		if got != tc.want {
			t.Errorf("extFromContentType(%q) = %q, want %q", tc.ct, got, tc.want)
		}
	}
}

func TestWebFetch_Retries403WithAlternateUserAgentAndClosesBodies(t *testing.T) {
	const (
		firstBodySentinel = "WF403BODY3D80A6"
		pageSentinel      = "WF403PAGE8B14E7"
		modelSentinel     = "WF403MODEL2C96F1"
		questionSentinel  = "WF403QUESTION5A73D9"
	)
	recoveredHTML := fmt.Sprintf(`<html><body><h1>%s</h1></body></html>`, pageSentinel)
	var requestCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		if requestCount == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, firstBodySentinel)
			return
		}
		if got := r.Header.Get("User-Agent"); !strings.HasPrefix(got, "Mozilla/5.0") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, recoveredHTML)
	}))
	defer srv.Close()

	transport := &webFetchTrackingTransport{base: http.DefaultTransport}
	adapter := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant(modelSentinel)}, nil
		},
	}
	deps := fetchDeps(t, adapter, transport)

	got, err := fetch(context.Background(), deps, srv.URL, questionSentinel)
	if err != nil {
		t.Fatalf("webFetch: %v", err)
	}
	result, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("webFetch result = %T, want map[string]any", got)
	}
	if answer, ok := result["answer"].(string); !ok || answer == "" {
		t.Fatalf("answer field = %#v, want non-empty string", result["answer"])
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano"}; !slices.Equal(got, want) {
		t.Fatalf("models addressed = %v, want successful cheap-model route %v", got, want)
	}
	if requestCount != 2 || len(transport.requests) != 2 {
		t.Fatalf("HTTP requests = %d, transport requests = %d, want exactly one retry", requestCount, len(transport.requests))
	}
	if !transport.firstBodyClosedBeforeRetry {
		t.Fatal("403 response body was not closed before the alternate-UA retry")
	}
	for i, body := range transport.bodies {
		if !body.closed {
			t.Errorf("response body %d was not closed", i)
		}
	}
}

func TestWebFetch_DocWallRetryIsBoundedAndOtherStatusIsNotRetried(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "persistent 404", status: http.StatusNotFound},
		{name: "500 control", status: http.StatusInternalServerError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var requestCount int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestCount++
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, "WFSTATUSBODY1E64B9")
			}))
			t.Cleanup(srv.Close)

			adapter := &agenttest.ModelTrackingAdapter{
				Provider: "openai",
				Respond: func(req llm.Request) (llm.Response, error) {
					return agenttest.FinalResponse("WFUNEXPECTEDMODEL7F02C5"), nil
				},
			}
			deps := fetchDeps(t, adapter, nil)

			if _, err := fetch(context.Background(), deps, srv.URL, "WFSTATUSQUESTION4A93D8"); err == nil {
				t.Fatalf("webFetch succeeded for HTTP %d", tc.status)
			} else if !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", tc.status)) {
				t.Fatalf("webFetch error = %v, want HTTP %d", err, tc.status)
			}
			wantRequests := 1
			if tc.status == http.StatusNotFound {
				wantRequests = 2
			}
			if requestCount != wantRequests {
				t.Fatalf("HTTP request count = %d, want %d", requestCount, wantRequests)
			}
		})
	}
}

func TestWebFetch_RawFallbackWhenBothModelsRefuse(t *testing.T) {
	const (
		wantRawLimit     = 20_000
		sourceSentinel   = "WFRAWSOURCE6C18A4"
		fillerSentinel   = "WFRAWFILL9D32E7"
		questionSentinel = "WFRAWQUESTION5B70C1"
	)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, "<html><body><h1>%s</h1><p>%s</p></body></html>",
			sourceSentinel, strings.Repeat(fillerSentinel+" ", wantRawLimit))
	}))
	t.Cleanup(page.Close)

	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", http.StatusBadRequest,
			"The provided model identifier is invalid.", nil, nil)
	}
	deps := fetchDeps(t, adapter, nil)

	got, err := fetch(context.Background(), deps, page.URL, questionSentinel)
	if err != nil {
		t.Fatalf("webFetch: %v", err)
	}
	result, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("webFetch result = %T, want map[string]any", got)
	}
	if result["fallback"] != "raw" {
		t.Fatalf("fallback = %#v, want raw", result["fallback"])
	}
	if result["url"] != page.URL {
		t.Fatalf("url = %#v, want %q", result["url"], page.URL)
	}
	if result["content_source"] != "converted_markdown" {
		t.Fatalf("content_source = %#v, want converted_markdown", result["content_source"])
	}
	if result["fallback_reason"] != "both_models_refused" {
		t.Fatalf("fallback_reason = %#v, want both_models_refused", result["fallback_reason"])
	}
	if result["content_untrusted"] != true {
		t.Fatalf("content_untrusted = %#v, want true", result["content_untrusted"])
	}
	content, ok := result["content"].(string)
	if !ok {
		t.Fatalf("content = %T, want string", result["content"])
	}
	if got := len([]rune(content)); got != wantRawLimit {
		t.Fatalf("raw content length = %d, want deterministic limit %d", got, wantRawLimit)
	}
	if strings.Contains(content, "<h1>") || !strings.Contains(content, sourceSentinel) {
		t.Fatalf("raw fallback did not preserve opaque converted-content identity: %q", content[:min(len(content), 80)])
	}
	if result["content_truncated"] != true {
		t.Fatalf("content_truncated = %#v, want true", result["content_truncated"])
	}
	if result["content_limit"] != wantRawLimit {
		t.Fatalf("content_limit = %#v, want %d", result["content_limit"], wantRawLimit)
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano", "test-model"}; !slices.Equal(got, want) {
		t.Fatalf("models addressed = %v, want first and second refusals %v", got, want)
	}
}

func TestWebFetch_ToolsForbiddenReturnsBoundedRawFallback(t *testing.T) {
	const (
		sourceSentinel   = "WFTOOLSFORBIDDEN3A91C2"
		questionSentinel = "WFTOOLSFORBIDDENQ7B2E1"
	)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprint(w, sourceSentinel)
	}))
	t.Cleanup(page.Close)

	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		return llm.Response{}, &llm.ConfigurationError{
			ProviderInstance: "google-cheap",
			Message:          `request forbids tools, but wire body carries "google_search"`,
			Cause:            llm.ErrToolsForbidden,
		}
	}
	deps := fetchDeps(t, adapter, nil)

	got, err := fetch(context.Background(), deps, page.URL, questionSentinel)
	if err != nil {
		t.Fatalf("webFetch: %v", err)
	}
	result, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("webFetch result = %T, want map[string]any", got)
	}
	if result["fallback"] != "raw" {
		t.Fatalf("fallback = %#v, want raw", result["fallback"])
	}
	if result["fallback_reason"] != "tools_forbidden" {
		t.Fatalf("fallback_reason = %#v, want tools_forbidden", result["fallback_reason"])
	}
	if result["content_untrusted"] != true {
		t.Fatalf("content_untrusted = %#v, want true", result["content_untrusted"])
	}
	if result["content"] != sourceSentinel {
		t.Fatalf("content = %#v, want %q", result["content"], sourceSentinel)
	}
}

func TestWebFetch_NonRefusalModelErrorRemainsError(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, "WFNONREFUSALPAGE8E41D2")
	}))
	t.Cleanup(page.Close)

	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", http.StatusBadRequest,
			"invalid field: response_format", nil, nil)
	}
	deps := fetchDeps(t, adapter, nil)

	if _, err := fetch(context.Background(), deps, page.URL, "WFNONREFUSALQUESTION3C67A9"); err == nil {
		t.Fatal("webFetch succeeded, want non-refusal model error")
	}
	if got, want := adapter.Models(), []string{"gpt-4.1-nano"}; !slices.Equal(got, want) {
		t.Fatalf("models addressed = %v, want no fallback %v", got, want)
	}
}

// TestWebFetch_LocalFaults injects a failure into each local step of a fetch.
// A step the result depends on returns its own error; a page that cannot be
// converted is still answered, from the raw content and with no rendered file.
func TestWebFetch_LocalFaults(t *testing.T) {
	t.Parallel()
	const page = "<p>WFLOCALFAULTPAGE5D20B7</p>"
	injected := errors.New("injected web fetch fault")
	failWriteOf := func(name string) func(string, []byte, os.FileMode) error {
		return func(path string, data []byte, mode os.FileMode) error {
			if filepath.Base(path) == name {
				return injected
			}
			return os.WriteFile(path, data, mode)
		}
	}
	for _, tc := range []struct {
		name       string
		inject     func(*webFetchRuntime)
		wantAnswer bool
	}{
		{name: "request creation", inject: func(rt *webFetchRuntime) {
			rt.newRequest = func(context.Context, string, string, io.Reader) (*http.Request, error) { return nil, injected }
		}},
		{name: "cache directory", inject: func(rt *webFetchRuntime) {
			rt.mkdirAll = func(string, os.FileMode) error { return injected }
		}},
		{name: "raw file write", inject: func(rt *webFetchRuntime) { rt.writeFile = failWriteOf("raw.html") }},
		{name: "rendered file write", inject: func(rt *webFetchRuntime) { rt.writeFile = failWriteOf("rendered.md") }},
		{name: "markdown conversion", wantAnswer: true, inject: func(rt *webFetchRuntime) {
			rt.toMarkdown = func(string) (string, error) { return "", injected }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
			adapter.Respond = func(llm.Request) (llm.Response, error) {
				return llm.Response{Message: llm.Assistant("WFLOCALFAULTANSWER91C4")}, nil
			}
			deps := fetchDeps(t, adapter, nil)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, page)
			}))
			t.Cleanup(srv.Close)
			cache := t.TempDir()
			rt := webFetchRuntime{
				cachePath:  func(string) string { return cache },
				mkdirAll:   os.MkdirAll,
				writeFile:  os.WriteFile,
				toMarkdown: htmlToMarkdown,
				newRequest: http.NewRequestWithContext,
			}
			tc.inject(&rt)

			out, err := fetchWithRuntime(t.Context(), deps, srv.URL, "WFLOCALFAULTQUESTION", rt)
			if !tc.wantAnswer {
				if !errors.Is(err, injected) || out != nil {
					t.Fatalf("webFetch = (%v, %v), want no result and the injected fault", out, err)
				}
				if asked := adapter.Requests(); len(asked) != 0 {
					t.Fatalf("a failed fetch still asked the model %d times", len(asked))
				}
				return
			}
			if err != nil {
				t.Fatalf("webFetch: %v", err)
			}
			result, _ := out.(map[string]any)
			if result["answer"] != "WFLOCALFAULTANSWER91C4" {
				t.Fatalf("result = %v, want the model's answer", result)
			}
			if _, ok := result["markdown_file"]; ok {
				t.Fatalf("result names a rendered file that was never written: %v", result)
			}
			asked := adapter.Requests()
			if len(asked) != 1 || !strings.Contains(asked[0].Messages[len(asked[0].Messages)-1].Text(), page) {
				t.Fatalf("model requests = %+v, want one carrying the raw page", asked)
			}
		})
	}
}

// TestWebFetch_ModelContentTruncationNeverSplitsRune pins that the cheap-model
// content cap lands on a rune boundary. A raw byte cut would send invalid
// UTF-8 to the model: "ab" shifts the rune grid so byte webFetchMaxContent
// falls inside a 3-byte rune.
func TestWebFetch_ModelContentTruncationNeverSplitsRune(t *testing.T) {
	body := "ab" + strings.Repeat("€", 40000)
	if len(body) <= webFetchMaxContent {
		t.Fatalf("fixture is %d bytes, must exceed webFetchMaxContent=%d", len(body), webFetchMaxContent)
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(page.Close)

	var captured []llm.Request
	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		captured = append(captured, req)
		return agenttest.FinalResponse("ok"), nil
	}
	deps := fetchDeps(t, adapter, nil)

	if _, err := fetch(context.Background(), deps, page.URL, "q"); err != nil {
		t.Fatalf("webFetch: %v", err)
	}
	if len(captured) == 0 {
		t.Fatal("cheap model was never called")
	}
	for _, msg := range captured[0].Messages {
		if !utf8.ValidString(msg.Text()) {
			t.Fatalf("cheap-model request contains invalid UTF-8: the content cap split a rune")
		}
	}
}
