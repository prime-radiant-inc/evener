package agent

import (
	"bytes"
	"context"
	"encoding/json"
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

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/codemode"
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
	xdg := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", xdg)

	// Sample dates before and after the SUT call to tolerate a midnight boundary crossing.
	dateBefore := time.Now().UTC().Format("2006-01-02")
	p := webFetchCachePath("https://example.com/docs")
	dateAfter := time.Now().UTC().Format("2006-01-02")

	// Should contain a valid UTC date (either side of any midnight boundary).
	if !strings.Contains(p, dateBefore) && !strings.Contains(p, dateAfter) {
		t.Fatalf("cache path %q missing today's date (before=%q, after=%q)", p, dateBefore, dateAfter)
	}

	// Should be an absolute path under $XDG_CACHE_HOME/evener/web_cache/date/hash.
	wantKey := webFetchCacheKey("https://example.com/docs")
	// Use whichever date the SUT actually embedded in the path.
	usedDate := dateBefore
	if strings.Contains(p, dateAfter) {
		usedDate = dateAfter
	}
	want := filepath.Join(xdg, "evener", "web_cache", usedDate, wantKey)
	if p != want {
		t.Fatalf("cache path:\n  got  %q\n  want %q", p, want)
	}
}

func TestWebFetchHTMLToMarkdown(t *testing.T) {
	t.Parallel()
	html := `<html><body><h1>Hello</h1><p>World</p><ul><li>one</li><li>two</li></ul></body></html>`
	md, err := htmlToMarkdown(html)
	if err != nil {
		t.Fatalf("htmlToMarkdown: %v", err)
	}
	if !strings.Contains(md, "Hello") {
		t.Fatalf("markdown missing heading text: %s", md)
	}
	if !strings.Contains(md, "World") {
		t.Fatalf("markdown missing paragraph text: %s", md)
	}
	// Should not contain raw HTML tags.
	if strings.Contains(md, "<h1>") || strings.Contains(md, "<p>") {
		t.Fatalf("markdown still contains HTML tags: %s", md)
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
		{"application/pdf", ".pdf"},
		{"application/pdf; charset=binary", ".pdf"},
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

func TestWebFetchTool_Integration(t *testing.T) {
	const titleSentinel = "WFTITLE9B4E21"
	// Serve HTML via httptest.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<html><head><title>%s</title></head><body><h1>Test Page</h1><p>This is a test document about Go programming.</p></body></html>`, titleSentinel)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)

	// Set up fake adapter that captures requests and returns a canned answer.
	var capturedReqs []llm.Request
	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "wf1",
			Name:      "web_fetch",
			Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": "What is this page about?"}`, srv.URL)),
		})
	}, func(req llm.Request) llm.Response {
		capturedReqs = append(capturedReqs, req)
		return agenttest.FinalResponse("This page is about Go programming.")
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("The page is about Go programming.")
	})

	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Sample date before the fetch so we can tolerate a midnight boundary crossing.
	dateBefore := time.Now().UTC().Format("2006-01-02")
	out, err := sess.ProcessInput(context.Background(), "Fetch the test page", nil)
	dateAfter := time.Now().UTC().Format("2006-01-02")
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(out, "Go programming") {
		t.Fatalf("unexpected output: %s", out)
	}

	// Verify the cheap model call used CheapModel().
	if len(capturedReqs) == 0 {
		t.Fatalf("expected at least one cheap model request")
	}
	cheapReq := capturedReqs[0]
	if cheapReq.Model != "gpt-4.1-nano" {
		t.Fatalf("cheap model request used model %q, want %q", cheapReq.Model, "gpt-4.1-nano")
	}
	// Verify the cheap model request includes the question and content.
	var sysTextSb171 strings.Builder
	var userTextSb171 strings.Builder
	for _, m := range cheapReq.Messages {
		if m.Role == "system" {
			sysTextSb171.WriteString(m.Text())
		}
		if m.Role == "user" {
			userTextSb171.WriteString(m.Text())
		}
	}
	sysText := sysTextSb171.String()
	userText := userTextSb171.String()
	if !strings.Contains(sysText, "web content") {
		t.Fatalf("cheap model system prompt missing expected text: %s", sysText)
	}
	if !strings.Contains(userText, "What is this page about?") {
		t.Fatalf("cheap model user message missing question: %s", userText)
	}
	if !strings.Contains(userText, "Test Page") {
		t.Fatalf("cheap model user message missing page content: %s", userText)
	}
	if !strings.Contains(userText, titleSentinel) {
		t.Fatalf("cheap model user message missing <title> %s: %s", titleSentinel, userText)
	}

	// Verify cache files use date-bucketed directory structure under XDG cache.
	// Try both dates to tolerate a midnight boundary crossing during the fetch.
	cacheKey := webFetchCacheKey(srv.URL)
	fetchDir := filepath.Join(cacheHome, "evener", "web_cache", dateBefore, cacheKey)
	if _, err := os.Stat(filepath.Join(fetchDir, "raw.html")); os.IsNotExist(err) {
		fetchDir = filepath.Join(cacheHome, "evener", "web_cache", dateAfter, cacheKey)
	}

	rawPath := filepath.Join(fetchDir, "raw.html")
	if _, err := os.Stat(rawPath); os.IsNotExist(err) {
		t.Fatalf("raw.html not found at %s", rawPath)
	}

	mdPath := filepath.Join(fetchDir, "rendered.md")
	if _, err := os.Stat(mdPath); os.IsNotExist(err) {
		t.Fatalf("rendered.md not found at %s", mdPath)
	}

	// Verify rendered.md contains converted content, not raw HTML.
	mdContent, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("reading rendered.md: %v", err)
	}
	if strings.Contains(string(mdContent), "<h1>") {
		t.Fatalf("rendered.md contains raw HTML tags")
	}
	if !strings.Contains(string(mdContent), "Test Page") {
		t.Fatalf("rendered.md missing page content")
	}
	if !strings.Contains(string(mdContent), titleSentinel) {
		t.Fatalf("rendered.md missing <title> %s: %s", titleSentinel, string(mdContent))
	}
}

func TestWebFetchTool_ResultContainsFilePaths(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<html><body><h1>Paths Test</h1></body></html>`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "wf1",
			Name:      "web_fetch",
			Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": "test"}`, srv.URL)),
		})
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("answer")
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})

	c := llm.NewClient()
	c.Register(fa)
	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Execute the web_fetch tool directly via the registry so we can inspect the output.
	ctx := context.Background()
	res := sess.reg.ExecuteCall(ctx, sess.env, llm.ToolCallData{
		ID:        "wf1",
		Name:      "web_fetch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": "test"}`, srv.URL)),
	})
	if res.IsError {
		t.Fatalf("web_fetch returned error: %s", res.Output)
	}

	// The tool output should contain file paths and the answer.
	if !strings.Contains(res.Output, "raw_file") {
		t.Fatalf("output missing raw_file key: %s", res.Output)
	}
	if !strings.Contains(res.Output, "markdown_file") {
		t.Fatalf("output missing markdown_file key: %s", res.Output)
	}
	if !strings.Contains(res.Output, "rendered.md") {
		t.Fatalf("output missing rendered.md path: %s", res.Output)
	}
	if !strings.Contains(res.Output, "raw.html") {
		t.Fatalf("output missing raw.html path: %s", res.Output)
	}
	if !strings.Contains(res.Output, "answer") {
		t.Fatalf("output missing answer key: %s", res.Output)
	}
}

func TestWebFetchTool_JSONContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status": "ok", "data": [1, 2, 3]}`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)

	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "wf1",
			Name:      "web_fetch",
			Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": "What is the status?"}`, srv.URL)),
		})
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("The status is ok.")
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("Status is ok.")
	})

	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Sample date before the fetch so we can tolerate a midnight boundary crossing.
	dateBefore := time.Now().UTC().Format("2006-01-02")
	out, err := sess.ProcessInput(context.Background(), "Check the JSON API", nil)
	dateAfter := time.Now().UTC().Format("2006-01-02")
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(out, "ok") {
		t.Fatalf("unexpected output: %s", out)
	}

	// Verify raw.json was written (no rendered.md for JSON).
	// Try both dates to tolerate a midnight boundary crossing during the fetch.
	cacheKey := webFetchCacheKey(srv.URL)
	fetchDir := filepath.Join(cacheHome, "evener", "web_cache", dateBefore, cacheKey)
	if _, err := os.Stat(filepath.Join(fetchDir, "raw.json")); os.IsNotExist(err) {
		fetchDir = filepath.Join(cacheHome, "evener", "web_cache", dateAfter, cacheKey)
	}

	rawPath := filepath.Join(fetchDir, "raw.json")
	if _, err := os.Stat(rawPath); os.IsNotExist(err) {
		t.Fatalf("raw.json not found at %s", rawPath)
	}

	mdPath := filepath.Join(fetchDir, "rendered.md")
	if _, err := os.Stat(mdPath); !os.IsNotExist(err) {
		t.Fatalf("rendered.md should not exist for JSON content, but found at %s", mdPath)
	}
}

func TestWebFetchTool_InvalidURL(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	fa := &fakeAdapter{name: "openai"}
	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Execute web_fetch directly with an invalid scheme.
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "wf1",
		Name:      "web_fetch",
		Arguments: json.RawMessage(`{"url": "ftp://example.com", "question": "test"}`),
	})
	if !res.IsError {
		t.Fatalf("expected error for ftp:// URL, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, "unsupported URL scheme") {
		t.Fatalf("error should mention unsupported scheme: %s", res.Output)
	}
}

func TestWebFetchTool_HTTP404RetriesWithAlternateUserAgent(t *testing.T) {
	const (
		firstBodySentinel = "WF404BODY7A19C2"
		pageSentinel      = "WF404PAGE6E31B8"
		modelSentinel     = "WF404MODEL4D20F5"
		questionSentinel  = "WF404QUESTION9C57A1"
	)
	recoveredHTML := fmt.Sprintf(`<html><body><h1>%s</h1></body></html>`, pageSentinel)
	var requestCount int
	var userAgents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		userAgents = append(userAgents, r.Header.Get("User-Agent"))
		if requestCount == 1 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, firstBodySentinel)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, recoveredHTML)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(modelSentinel)}
	})
	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "wf1",
		Name:      "web_fetch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": %q}`, srv.URL, questionSentinel)),
	})
	if res.IsError {
		t.Fatalf("web_fetch returned error after alternate-UA recovery: %s", res.Output)
	}
	if got := len(fa.Requests()); got != 1 {
		t.Fatalf("model request count = %d, want 1 after successful retry", got)
	}
	if requestCount != 2 {
		t.Fatalf("HTTP request count = %d, want one retry after 404", requestCount)
	}
	if len(userAgents) != 2 || userAgents[0] != "evener/1.0" {
		t.Fatalf("User-Agent sequence = %q, want initial evener/1.0 then alternate", userAgents)
	}
	if !strings.HasPrefix(userAgents[1], "Mozilla/5.0") {
		t.Fatalf("alternate User-Agent = %q, want browser-shaped User-Agent", userAgents[1])
	}
	rawPaths, err := filepath.Glob(filepath.Join(cacheHome, "evener", "web_cache", "*", "*", "raw.html"))
	if err != nil {
		t.Fatalf("glob recovered cache: %v", err)
	}
	if len(rawPaths) != 1 {
		t.Fatalf("recovered raw cache paths = %v, want one successful-response cache", rawPaths)
	}
	raw, err := os.ReadFile(rawPaths[0])
	if err != nil {
		t.Fatalf("read recovered raw cache: %v", err)
	}
	if got := string(raw); got != recoveredHTML {
		t.Fatalf("raw cache identity mismatch: got %q, want opaque fixture %q", got, recoveredHTML)
	}
}

type webFetchTrackingBody struct {
	io.ReadCloser
	closed bool
}

func (b *webFetchTrackingBody) Close() error {
	b.closed = true
	return b.ReadCloser.Close()
}

type webFetchTrackingTransport struct {
	base                       http.RoundTripper
	requests                   []*http.Request
	bodies                     []*webFetchTrackingBody
	firstBodyClosedBeforeRetry bool
}

func (t *webFetchTrackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(t.requests) == 1 && len(t.bodies) == 1 {
		t.firstBodyClosedBeforeRetry = t.bodies[0].closed
	}
	t.requests = append(t.requests, req)
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body := &webFetchTrackingBody{ReadCloser: resp.Body}
	t.bodies = append(t.bodies, body)
	resp.Body = body
	return resp, nil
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
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("test-model"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	sess.httpClient = &http.Client{Transport: transport}

	got, err := sess.webFetch(context.Background(), srv.URL, questionSentinel)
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
			client := llm.NewClient()
			client.Register(adapter)
			sess, err := NewSession(client, NewOpenAIProfile("test-model"),
				execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			t.Cleanup(sess.Close)

			if _, err := sess.webFetch(context.Background(), srv.URL, "WFSTATUSQUESTION4A93D8"); err == nil {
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
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("test-model"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	got, err := sess.webFetch(context.Background(), page.URL, questionSentinel)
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
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("test-model"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	got, err := sess.webFetch(context.Background(), page.URL, questionSentinel)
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
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("test-model"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	if _, err := sess.webFetch(context.Background(), page.URL, "WFNONREFUSALQUESTION3C67A9"); err == nil {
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
			client := llm.NewClient()
			client.Register(adapter)
			sess, err := NewSession(client, NewOpenAIProfile("test-model"),
				execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			t.Cleanup(sess.Close)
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

			out, err := sess.webFetchWithRuntime(t.Context(), srv.URL, "WFLOCALFAULTQUESTION", rt)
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
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("test-model"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	result, err := sess.webFetch(context.Background(), page.URL, "q")
	if err != nil {
		t.Fatalf("webFetch: %v", err)
	}
	m, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("webFetch result type = %T, want map[string]any", result)
	}
	if m["truncated"] != true {
		t.Fatalf("truncated = %#v, want true", m["truncated"])
	}
	if got, want := m["content_chars"], len([]rune(body)); got != want {
		t.Fatalf("content_chars = %#v, want %d", got, want)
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

func TestWebFetch_PDFReturnsRawFileWithoutSummary(t *testing.T) {
	pdfBody := []byte("%PDF-1.4\n% binary fixture\n")
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdfBody)
	}))
	t.Cleanup(page.Close)

	var calls int
	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		calls++
		return agenttest.FinalResponse("must not summarize binary"), nil
	}
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("test-model"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	result, err := sess.webFetch(context.Background(), page.URL, "Read the equations")
	if err != nil {
		t.Fatalf("webFetch: %v", err)
	}
	m, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("webFetch result type = %T, want map[string]any", result)
	}
	if calls != 0 {
		t.Fatalf("cheap model called %d times for PDF, want 0", calls)
	}
	if m["fallback"] != "raw" || m["fallback_reason"] != "binary_content" {
		t.Fatalf("PDF fallback = %#v/%#v, want raw/binary_content", m["fallback"], m["fallback_reason"])
	}
	rawPath, _ := m["raw_file"].(string)
	if !strings.HasSuffix(rawPath, "raw.pdf") {
		t.Fatalf("raw_file = %q, want a raw.pdf path", rawPath)
	}
	gotRaw, err := os.ReadFile(rawPath)
	if err != nil || !slices.Equal(gotRaw, pdfBody) {
		t.Fatalf("raw.pdf = %q (err=%v), want original bytes", gotRaw, err)
	}
}

func TestWebFetch_PDFMagicBytesAndBodyTruncation(t *testing.T) {
	pdfBody := append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("A"), webFetchMaxBytes+100)...)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(pdfBody)
	}))
	t.Cleanup(page.Close)

	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		t.Fatal("cheap model must not be called for a PDF")
		return agenttest.FinalResponse(""), nil
	}
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("test-model"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	result, err := sess.webFetch(context.Background(), page.URL, "Read the formulas")
	if err != nil {
		t.Fatalf("webFetch: %v", err)
	}
	m, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("webFetch result type = %T, want map[string]any", result)
	}
	if m["fallback_reason"] != "binary_content" {
		t.Fatalf("fallback_reason = %#v, want binary_content", m["fallback_reason"])
	}
	if m["truncated"] != true {
		t.Fatalf("truncated = %#v, want true for a body over webFetchMaxBytes", m["truncated"])
	}
	rawPath, _ := m["raw_file"].(string)
	if !strings.HasSuffix(rawPath, "raw.pdf") {
		t.Fatalf("raw_file = %q, want a raw.pdf path from PDF magic bytes", rawPath)
	}
	info, err := os.Stat(rawPath)
	if err != nil || info.Size() != int64(webFetchMaxBytes) {
		t.Fatalf("raw.pdf size = %v (err=%v), want %d", info, err, webFetchMaxBytes)
	}
}

func TestWebFetch_BridgeReturnsObjectFields(t *testing.T) {
	longBody := strings.Repeat("a", webFetchMaxContent+50)
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, longBody)
	}))
	t.Cleanup(page.Close)

	adapter := &agenttest.ModelTrackingAdapter{Provider: "openai"}
	adapter.Respond = func(req llm.Request) (llm.Response, error) {
		return agenttest.FinalResponse("summary"), nil
	}
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, NewOpenAIProfile("test-model"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	host := sess.newCodeBridgeHost(context.Background(), "outer-wf", "cell-wf", nil)
	args, _ := json.Marshal(map[string]any{"url": page.URL, "question": "q", "intent": "read"})
	res := host.ExecTool(context.Background(), codemode.BridgeToolRequest{
		CallID: "wf-bridge", Name: "web_fetch", Args: args,
	})
	if !res.OK {
		t.Fatalf("web_fetch bridge failed: code=%q msg=%q", res.ErrorCode, res.ErrorMessage)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("bridge Value type = %T, want map[string]any", res.Value)
	}
	if _, hasAnswer := m["answer"]; !hasAnswer || m["raw_file"] == nil || m["truncated"] != true {
		t.Fatalf("bridge Value = %#v, want top-level answer/raw_file/truncated fields", m)
	}
	if res.ArtifactRef != "" {
		t.Fatalf("web_fetch bridge ArtifactRef = %q, want empty (raw_file already retained)", res.ArtifactRef)
	}
}

func TestWebFetchHTMLToMarkdown_PreservesTitleWhenAbsentFromBody(t *testing.T) {
	t.Parallel()
	const (
		jsTitleSentinel     = "WFJSTITLE8C14A2"
		entityTitlePartA    = "WFENTITYA21F"
		entityTitlePartB    = "WFENTITYB32E"
		svgTitleSentinel    = "WFSVGTITLE77D1"
		scriptTitleSentinel = "WFSCRIPTTITLE55B9"
		matchedHeading      = "WFMATCHHEAD44C8"
	)

	t.Run("empty_or_js_body_keeps_title", func(t *testing.T) {
		t.Parallel()
		raw := fmt.Sprintf(`<!doctype html><html><head><title>%s</title></head><body><div><script src="/s.js"></script></div></body></html>`, jsTitleSentinel)
		md, err := htmlToMarkdown(raw)
		if err != nil {
			t.Fatalf("htmlToMarkdown: %v", err)
		}
		if md != "# "+jsTitleSentinel {
			t.Fatalf("htmlToMarkdown(js shell) = %q, want %q", md, "# "+jsTitleSentinel)
		}
	})

	t.Run("short_title_not_suppressed_by_body_substring", func(t *testing.T) {
		t.Parallel()
		raw := `<html><head><title>Go</title></head><body><p>Supported by Google.</p></body></html>`
		md, err := htmlToMarkdown(raw)
		if err != nil {
			t.Fatalf("htmlToMarkdown: %v", err)
		}
		if md != "# Go\n\nSupported by Google." {
			t.Fatalf("htmlToMarkdown(short title) = %q, want title heading plus body", md)
		}
	})

	t.Run("collapses_whitespace_and_unescapes_entities", func(t *testing.T) {
		t.Parallel()
		raw := fmt.Sprintf("<html><head><title>\n  %s &amp;\t%s  </title></head><body><p>Body42.</p></body></html>", entityTitlePartA, entityTitlePartB)
		md, err := htmlToMarkdown(raw)
		if err != nil {
			t.Fatalf("htmlToMarkdown: %v", err)
		}
		wantPrefix := fmt.Sprintf("# %s & %s\n\n", entityTitlePartA, entityTitlePartB)
		if !strings.HasPrefix(md, wantPrefix) {
			t.Fatalf("htmlToMarkdown = %q, want prefix %q", md, wantPrefix)
		}
	})

	t.Run("ignores_svg_template_comment_and_script_titles", func(t *testing.T) {
		t.Parallel()
		const templateTitleSentinel = "WFTEMPLATETITLE66E2"
		raw := fmt.Sprintf(`<html><head><!-- <title>%s</title> --><script>var x = "<title>%s</title>";</script><template><title>%s</title></template></head><body><svg><title>%s</title></svg><p>Body99.</p></body></html>`,
			scriptTitleSentinel, scriptTitleSentinel, templateTitleSentinel, svgTitleSentinel)
		md, err := htmlToMarkdown(raw)
		if err != nil {
			t.Fatalf("htmlToMarkdown: %v", err)
		}
		if strings.Contains(md, scriptTitleSentinel) || strings.Contains(md, templateTitleSentinel) {
			t.Fatalf("comment/script/template title leaked into markdown: %q", md)
		}
		if strings.HasPrefix(md, "# "+svgTitleSentinel) {
			t.Fatalf("SVG <title> was promoted to document heading: %q", md)
		}
	})

	t.Run("does_not_duplicate_matching_heading", func(t *testing.T) {
		t.Parallel()
		for _, bodyHeading := range []string{
			fmt.Sprintf("<h1>%s</h1>", strings.ToLower(matchedHeading)),
			"<h1>WFBR44A<br>WFBR44B</h1>",
			"<h1><div>WFBR44A</div><div>WFBR44B</div></h1>",
			"<h1>WFBR44A <textarea>WFIGNORE99</textarea> WFBR44B</h1>",
			`<h1>WFBR44A WFBR44B <a href="#anchor" aria-hidden="true">#</a></h1>`,
			`<h1>WFBR44A WFBR44B<a href="#anchor">¶</a></h1>`,
			"<h1><code>WFBR44A WFBR44B</code></h1>",
			"<h1><em>WFBR44A</em> WFBR44B</h1>",
		} {
			title := "WFBR44A WFBR44B"
			needle := "WFBR44A WFBR44B"
			if strings.Contains(bodyHeading, strings.ToLower(matchedHeading)) {
				title = matchedHeading
				needle = matchedHeading
			}
			raw := fmt.Sprintf(`<html><head><title>%s</title></head><body>%s<p>Body88.</p></body></html>`, title, bodyHeading)
			md, err := htmlToMarkdown(raw)
			if err != nil {
				t.Fatalf("htmlToMarkdown(%s): %v", bodyHeading, err)
			}
			plain := strings.NewReplacer("*", "", "`", "").Replace(strings.ToUpper(md))
			if got := strings.Count(plain, needle); got != 1 {
				t.Fatalf("matching <title> and %s emitted %d occurrences of %s, want 1:\n%s", bodyHeading, got, needle, md)
			}
		}
	})

	t.Run("fenced_code_comment_or_partial_link_heading_keeps_title", func(t *testing.T) {
		t.Parallel()
		const (
			codeTitle    = "WFCODEINSTALL91"
			partialTitle = "WFPARTIAL77"
		)
		for _, raw := range []string{
			fmt.Sprintf("<html><head><title>%s</title></head><body><pre><code># %s\necho ok</code></pre></body></html>", codeTitle, codeTitle),
			fmt.Sprintf("<html><head><title>%s</title></head><body><ul><li><p>Step:</p><pre><code># %s</code></pre></li></ul></body></html>", codeTitle, codeTitle),
		} {
			md, err := htmlToMarkdown(raw)
			if err != nil {
				t.Fatalf("htmlToMarkdown: %v", err)
			}
			if !strings.HasPrefix(md, "# "+codeTitle+"\n\n") {
				t.Fatalf("fenced code comment suppressed <title>: %q", md)
			}
		}

		partial := fmt.Sprintf(`<html><head><title>%s</title></head><body><h1>%s <a href="#a">Part 1</a> extra (note)</h1></body></html>`, partialTitle, partialTitle)
		mdPartial, err := htmlToMarkdown(partial)
		if err != nil {
			t.Fatalf("htmlToMarkdown(partial): %v", err)
		}
		if !strings.HasPrefix(mdPartial, "# "+partialTitle+"\n\n") {
			t.Fatalf("non-trailing fragment link falsely suppressed <title>: %q", mdPartial)
		}
	})

	t.Run("escapes_markdown_atx_and_rcdata_html_in_title", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			title    string
			wantHead string
		}{
			{title: "WFTRAIL11 #", wantHead: `# WFTRAIL11 \#`},
			{title: "###", wantHead: `# ##\#`},
			{title: "WFRCDATA22 <script>alert(1)</script> [x](https://x.invalid)", wantHead: `# WFRCDATA22 &lt;script&gt;alert(1)&lt;/script&gt; \[x](https://x.invalid)`},
		} {
			raw := fmt.Sprintf("<html><head><title>%s</title></head><body><p>Body77.</p></body></html>", tc.title)
			md, err := htmlToMarkdown(raw)
			if err != nil {
				t.Fatalf("htmlToMarkdown(%q): %v", tc.title, err)
			}
			if !strings.HasPrefix(md, tc.wantHead+"\n\n") {
				t.Fatalf("htmlToMarkdown(%q) = %q, want heading %q", tc.title, md, tc.wantHead)
			}
		}
	})

	t.Run("scopes_to_first_head_title_only", func(t *testing.T) {
		t.Parallel()
		const (
			secondTitle = "WFSECONDTITLE31A"
			bodyTitle   = "WFBODYTITLE52B"
		)
		emptyFirst := fmt.Sprintf("<html><head><title>   </title><title>%s</title></head><body><p>Body66.</p></body></html>", secondTitle)
		md, err := htmlToMarkdown(emptyFirst)
		if err != nil {
			t.Fatalf("htmlToMarkdown(empty first): %v", err)
		}
		if strings.Contains(md, secondTitle) {
			t.Fatalf("second <title> promoted past empty first <title>: %q", md)
		}

		inBody := fmt.Sprintf("<html><head></head><body><title>%s</title><p>Body55.</p></body></html>", bodyTitle)
		mdBody, err := htmlToMarkdown(inBody)
		if err != nil {
			t.Fatalf("htmlToMarkdown(body title): %v", err)
		}
		if strings.HasPrefix(mdBody, "# "+bodyTitle) {
			t.Fatalf("<body> <title> was promoted to document heading: %q", mdBody)
		}
	})
}
