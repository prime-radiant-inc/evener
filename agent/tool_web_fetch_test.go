package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/internal/shorthash"
	"primeradiant.com/evener/llm"
)

func webFetchRawPath(t *testing.T, cacheHome, rawURL, name string, started time.Time) string {
	t.Helper()
	root := filepath.Join(cacheHome, "evener", "web_cache")
	paths, err := filepath.Glob(filepath.Join(root, "*", "*", name))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 {
		t.Fatalf("raw cache paths = %v, want one successful-response cache", paths)
	}
	// A fetch can cross midnight UTC.
	key := shorthash.Sum([]byte(rawURL))
	for _, stamp := range []time.Time{started, time.Now()} {
		if paths[0] == filepath.Join(root, stamp.UTC().Format(time.DateOnly), key, name) {
			return paths[0]
		}
	}
	t.Fatalf("raw cache path %q outside the fetch date and URL bucket %q", paths[0], key)
	return ""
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

	started := time.Now()
	out, err := sess.ProcessInput(context.Background(), "Fetch the test page", nil)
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

	rawPath := webFetchRawPath(t, cacheHome, srv.URL, "raw.html", started)
	if _, err := os.Stat(rawPath); os.IsNotExist(err) {
		t.Fatalf("raw.html not found at %s", rawPath)
	}

	mdPath := filepath.Join(filepath.Dir(rawPath), "rendered.md")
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

	started := time.Now()
	out, err := sess.ProcessInput(context.Background(), "Check the JSON API", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(out, "ok") {
		t.Fatalf("unexpected output: %s", out)
	}

	// Verify raw.json was written (no rendered.md for JSON).
	rawPath := webFetchRawPath(t, cacheHome, srv.URL, "raw.json", started)
	mdPath := filepath.Join(filepath.Dir(rawPath), "rendered.md")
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

	started := time.Now()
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
	raw, err := os.ReadFile(webFetchRawPath(t, cacheHome, srv.URL, "raw.html", started))
	if err != nil {
		t.Fatalf("read recovered raw cache: %v", err)
	}
	if got := string(raw); got != recoveredHTML {
		t.Fatalf("raw cache identity mismatch: got %q, want opaque fixture %q", got, recoveredHTML)
	}
}
