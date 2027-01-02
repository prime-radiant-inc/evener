package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/displaytool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/shorthash"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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

func TestWebSearch_GoogleSessionRegistersNoFunctionToolAndDispatchesNoSideGrounding(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	profile := withWebSearch(newGeminiProfile("gemini-3-pro"), true)
	if !profile.SupportsWebSearch() {
		t.Fatal("pre-condition: profile must carry WebSearch=true")
	}
	if profile.Protocol() != registry.ProtocolGoogle {
		t.Fatalf("pre-condition: Protocol() = %q, want %q", profile.Protocol(), registry.ProtocolGoogle)
	}

	fa := newFakeAdapter("google", func(req llm.Request) llm.Response {
		return agenttest.CommunicateResponse(true, "answered without side grounding")
	})
	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, withTestSessionNamer(c, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.reg.Get("web_search") != nil {
		t.Fatal("ProtocolGoogle session registered legacy web_search function tool")
	}
	for _, td := range sess.ToolDefinitions() {
		if td.Name == "web_search" {
			t.Fatal("ProtocolGoogle session advertised legacy web_search function tool")
		}
	}

	out, err := sess.ProcessInput(context.Background(), "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "answered without side grounding" {
		t.Fatalf("output = %q, want %q", out, "answered without side grounding")
	}

	reqs := fa.Requests()
	if len(reqs) != 1 {
		t.Fatalf("model calls = %d, want 1 (no side Grounding calls)", len(reqs))
	}
	if reqs[0].WebSearch {
		t.Fatal("ProtocolGoogle session set req.WebSearch=true on outbound request")
	}
}

func TestWebSearch_ExpandHistoryOmitsGoogleGroundingAndLegacyToolPairs(t *testing.T) {
	t.Parallel()

	t.Run("restore omits grounded output and unprefixed tool pairs while keeping transcript untouched", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		workDir := t.TempDir()
		sessionID := "google-grounding-restore"

		meta := schema.SessionMeta{
			ID:        sessionID,
			ProfileID: "google",
			Model:     "gemini-3-pro",
			Config:    minimalTestSessionConfig(t).toSnapshot(),
		}
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}

		tpath := schema.SessionTranscriptPath(stateDir, sessionID)

		legacyArgs := json.RawMessage(`{"query":"secret grounded query"}`)
		mcpArgs := json.RawMessage(`{"query":"mcp query"}`)
		pluginArgs := json.RawMessage(`{"query":"plugin query"}`)

		seededTurns := []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("search for go 1.24")),
			{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Go 1.24 was grounded and released."},
						{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{
							Query:   "go 1.24 release",
							Sources: []llm.WebSearchSource{{Title: "Go Blog", URL: "https://go.dev/blog"}},
						}},
					},
				},
				ResponseProvider: "google",
				ResponseProtocol: registry.ProtocolGoogle,
				ResponseModel:    "gemini-3-pro",
			},
			{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:                "ws-legacy-1",
								Name:              "web_search",
								Arguments:         legacyArgs,
								ArgumentsSpelling: llm.Spelling(`{ "query" : "secret grounded query" }`),
								RawArguments:      "raw-ws-bytes",
								Type:              "function",
							},
						},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "ws-mcp-1",
								Name:      "mcp__srv__web_search",
								Arguments: mcpArgs,
								Type:      "function",
							},
						},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "ws-plugin-1",
								Name:      "plugin_foo_web_search",
								Arguments: pluginArgs,
								Type:      "function",
							},
						},
					},
				},
				ResponseProvider: "google",
				ResponseProtocol: registry.ProtocolGoogle,
				ResponseModel:    "gemini-3-pro",
			},
			schema.NewTurn(schema.TurnToolResults, llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
						ToolCallID: "ws-legacy-1",
						Name:       "web_search",
						Content:    "secret grounded web search result",
					}},
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
						ToolCallID: "ws-mcp-1",
						Name:       "mcp__srv__web_search",
						Content:    "mcp output",
					}},
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
						ToolCallID: "ws-plugin-1",
						Name:       "plugin_foo_web_search",
						Content:    "plugin output",
					}},
				},
			}),
		}
		transcripttest.SeedTranscript(t, stateDir, meta, seededTurns...)

		prefixBytes, err := os.ReadFile(tpath)
		if err != nil {
			t.Fatalf("ReadFile before restore: %v", err)
		}

		fa := newFakeAdapter("google", func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "follow-up ok")
		})
		c := llm.NewClient()
		c.Register(fa)

		profile := withTestSessionNamer(c, newGeminiProfile("gemini-3-pro"))
		restored, err := RestoreSessionFromMetaWithConfig(c, profile, execenv.NewLocalExecutionEnvironment(workDir), meta, RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer restored.Close()

		if _, err := restored.ProcessInput(context.Background(), "follow up", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}

		reqs := fa.Requests()
		if len(reqs) != 1 {
			t.Fatalf("model calls = %d, want 1", len(reqs))
		}
		msgs := reqs[0].Messages

		var sawOmittedGroundedText, sawOmittedToolArgs, sawOmittedToolResult bool
		var sawMCPArgs, sawMCPResult, sawPluginArgs, sawPluginResult bool
		for _, msg := range msgs {
			for _, p := range msg.Content {
				switch p.Kind {
				case llm.ContentWebSearch:
					t.Fatal("outbound replay still contained ContentWebSearch from ProtocolGoogle turn")
				case llm.ContentText:
					if p.Text == "Go 1.24 was grounded and released." {
						t.Fatal("outbound replay leaked original grounded ProtocolGoogle assistant text")
					}
					if msg.Role == llm.RoleAssistant && strings.TrimSpace(p.Text) != "" && p.Text != "follow-up ok" {
						sawOmittedGroundedText = true
					}
				case llm.ContentToolCall:
					if p.ToolCall == nil {
						continue
					}
					switch p.ToolCall.Name {
					case "web_search":
						var argObj map[string]any
						if err := json.Unmarshal(p.ToolCall.Arguments, &argObj); err != nil || len(argObj) == 0 {
							t.Fatalf("expected non-empty JSON object for omitted web_search args, got %s (err=%v)", string(p.ToolCall.Arguments), err)
						}
						if bytes.Contains(p.ToolCall.Arguments, []byte("go 1.24")) || argObj["query"] != nil {
							t.Fatalf("outbound replay leaked original web_search arguments: %s", string(p.ToolCall.Arguments))
						}
						if p.ToolCall.ArgumentsSpelling != "" || p.ToolCall.RawArguments != "" {
							t.Fatalf("expected cleared ArgumentsSpelling/RawArguments, got spelling=%q raw=%q", p.ToolCall.ArgumentsSpelling, p.ToolCall.RawArguments)
						}
						sawOmittedToolArgs = true
					case "mcp__srv__web_search":
						if string(p.ToolCall.Arguments) != string(mcpArgs) {
							t.Fatalf("mcp__srv__web_search args mutated: %s", string(p.ToolCall.Arguments))
						}
						sawMCPArgs = true
					case "plugin_foo_web_search":
						if string(p.ToolCall.Arguments) != string(pluginArgs) {
							t.Fatalf("plugin_foo_web_search args mutated: %s", string(p.ToolCall.Arguments))
						}
						sawPluginArgs = true
					}
				case llm.ContentToolResult:
					if p.ToolResult == nil {
						continue
					}
					switch p.ToolResult.ToolCallID {
					case "ws-legacy-1":
						contentStr, ok := p.ToolResult.Content.(string)
						if !ok || strings.TrimSpace(contentStr) == "" || strings.Contains(contentStr, "secret grounded web search result") {
							t.Fatalf("expected non-empty omitted web_search result without original grounded payload, got %#v", p.ToolResult.Content)
						}
						sawOmittedToolResult = true
					case "ws-mcp-1":
						if p.ToolResult.Content != "mcp output" {
							t.Fatalf("mcp__srv__web_search result mutated: %#v", p.ToolResult.Content)
						}
						sawMCPResult = true
					case "ws-plugin-1":
						if p.ToolResult.Content != "plugin output" {
							t.Fatalf("plugin_foo_web_search result mutated: %#v", p.ToolResult.Content)
						}
						sawPluginResult = true
					}
				}
			}
		}
		if !sawOmittedGroundedText || !sawOmittedToolArgs || !sawOmittedToolResult {
			t.Fatalf("missing expected omissions: text=%v args=%v result=%v", sawOmittedGroundedText, sawOmittedToolArgs, sawOmittedToolResult)
		}
		if !sawMCPArgs || !sawMCPResult || !sawPluginArgs || !sawPluginResult {
			t.Fatalf("prefixed tools were not preserved: mcp=(%v,%v) plugin=(%v,%v)", sawMCPArgs, sawMCPResult, sawPluginArgs, sawPluginResult)
		}

		afterBytes, err := os.ReadFile(tpath)
		if err != nil {
			t.Fatalf("ReadFile after restore: %v", err)
		}
		if !bytes.HasPrefix(afterBytes, prefixBytes) {
			t.Fatal("transcript prefix on disk was modified; historical turns must remain untouched on disk")
		}
	})

	t.Run("ResultToolName web_search preserved on Google session and replay", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		profile := withWebSearch(newGeminiProfile("gemini-3-pro"), true)
		fa := newFakeAdapter("google",
			func(req llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "res-ws-1",
					Name:      "web_search",
					Arguments: json.RawMessage(`{"content":"final result","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`),
				})
			},
			func(req llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "res-ws-2",
					Name:      "web_search",
					Arguments: json.RawMessage(`{"content":"second result","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`),
				})
			},
		)
		c := llm.NewClient()
		c.Register(fa)
		sess, err := NewSession(c, withTestSessionNamer(c, profile), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			StateDir:       stateDir,
			ResultToolName: "web_search",
			testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession with ResultToolName=web_search on Google: %v", err)
		}
		defer sess.Close()
		requireResultToolShape(t, sess, "web_search")

		out1, err := sess.ProcessInput(context.Background(), "turn 1", nil)
		if err != nil {
			t.Fatalf("turn 1: %v", err)
		}
		if out1 != "final result" {
			t.Fatalf("turn 1 output = %q", out1)
		}
		out2, err := sess.ProcessInput(context.Background(), "turn 2", nil)
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}
		if out2 != "second result" {
			t.Fatalf("turn 2 output = %q", out2)
		}

		reqs := fa.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		var preservedCall bool
		for _, m := range reqs[1].Messages {
			for _, p := range m.Content {
				if p.Kind == llm.ContentToolCall && p.ToolCall != nil && p.ToolCall.ID == "res-ws-1" {
					if string(p.ToolCall.Arguments) == `{"content":"final result","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}` {
						preservedCall = true
					}
				}
			}
		}
		if !preservedCall {
			t.Fatal("SessionConfig{ResultToolName: web_search} call arguments were unexpectedly redacted on replay")
		}
	})
}

// A fork_context delegate pins the displays its inherited transcript records
// while gaining no authoring surface: the delegate's recorded reads and an
// aside from the delegate replay the display, and the delegate's own pin
// keeps it readable after the parent releases its pin. Drafts stay exclusive
// to eligible roots, so the delegate holds the pin but never a draft file.
func TestDelegateForkContextInheritsDisplayPins(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	if err := env.BindAppsDir(root.stateDir, "sessions/"+root.id+"/apps"); err != nil {
		t.Fatal(err)
	}
	path := "a/b.html"
	src := filepath.Join(env.AppsDir(), path)
	if err := os.MkdirAll(filepath.Dir(src), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("blue"), 0600); err != nil {
		t.Fatal(err)
	}
	published, err := displaytool.Tool(root.stateDir, root.id, callIDFromContext).Exec(context.WithValue(t.Context(), ctxToolCallID, "call1"), env, map[string]any{"path": path})
	if err != nil {
		t.Fatal(err)
	}
	result := published.(tool.StateResult)
	if result.IsError {
		t.Fatal(result)
	}
	display := result.State.(htmlapps.Display)
	root.appendTurn(schema.TurnAssistant, forkContextToolCall("call1", "display_html"))
	root.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "display_html", ToolCallID: "call1", ToolState: json.RawMessage(result.Output)}}}})
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("child-result-sentinel") }))
	delegate := root.createDelegate(context.Background(), delegateArgs{Task: "child-unit-sentinel", ForkContext: true, DelegationAllowance: new(0)})
	if delegate.Err != nil {
		t.Fatal(delegate.Err)
	}
	sub := root.getSub(delegate.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	testwait.Receive(t, "the child to complete", done)
	if _, b, err := htmlapps.ReadRecorded(t.Context(), root.stateDir, delegate.ChildSessionID, display.DisplayID); err != nil || string(b) != "blue" {
		t.Fatalf("delegate recorded read = %q, %v; want the pinned display's bytes", b, err)
	}
	aside, err := AsideSession(root.stateDir, delegate.ChildSessionID)
	if err != nil {
		t.Fatalf("aside from delegate: %v", err)
	}
	if _, b, err := htmlapps.ReadRecorded(t.Context(), root.stateDir, aside, display.DisplayID); err != nil || string(b) != "blue" {
		t.Fatalf("aside recorded read = %q, %v; want the replayed display's bytes", b, err)
	}
	if _, err := os.Stat(filepath.Join(schema.SessionWorkDir(root.stateDir, delegate.ChildSessionID), "apps", path)); !os.IsNotExist(err) {
		t.Fatalf("delegate holds an editable draft: %v", err)
	}
	if sub.sess.reg.Get("display_html") != nil {
		t.Fatal("delegate gained the display_html authoring tool")
	}
	if err := htmlapps.ReleaseSession(t.Context(), root.stateDir, root.id); err != nil {
		t.Fatal(err)
	}
	if _, b, err := htmlapps.ReadRecorded(t.Context(), root.stateDir, delegate.ChildSessionID, display.DisplayID); err != nil || string(b) != "blue" {
		t.Fatalf("delegate recorded read after parent release = %q, %v", b, err)
	}
	if _, err := AsideSession(root.stateDir, delegate.ChildSessionID); err != nil {
		t.Fatalf("aside from delegate after parent release: %v", err)
	}
}

func TestForkKeepsHealthyHTMLDisplay(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}, MaxSubagentDepth: 1, ForceRealIO: true}
	parent := newSession(t, withDir(workspace), withConfig(cfg), withSteps(
		fixedStep(agenttest.ToolCallResponse(
			mkToolCall("good", "display_html", map[string]any{"path": "good.html", "intent": "Preview"}),
			mkToolCall("empty", "display_html", map[string]any{"path": "empty.html", "intent": "Preview"}),
			mkToolCall("older", "display_html", map[string]any{"path": "bad.html", "intent": "Preview"}),
		)), replyStep("first"),
		fixedStep(agenttest.ToolCallResponse(mkToolCall("bad", "display_html", map[string]any{"path": "bad.html", "intent": "Preview"}))),
		replyStep("parent"), replyStep("intact child"), replyStep("missing source child"),
	))
	apps := filepath.Join(schema.SessionWorkDir(state, parent.id), "apps")
	writeTestFile(t, filepath.Join(apps, "good.html"), "<p>1</p>")
	writeTestFile(t, filepath.Join(apps, "empty.html"), "")
	writeTestFile(t, filepath.Join(apps, "bad.html"), "<p>0</p>")
	if _, err := parent.ProcessInput(tripwireCtx(t), "first", nil); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(apps, "bad.html"), "<p>2</p>")
	if _, err := parent.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
		t.Fatal(err)
	}
	entries := transcriptEntries(t, parent)
	var good, empty, older, bad htmlapps.Display
	for call, d := range map[string]*htmlapps.Display{"good": &good, "empty": &empty, "older": &older, "bad": &bad} {
		r, ok := findToolResultInEntries(entries, call)
		if err := json.Unmarshal(r.ToolState, d); !ok || r.IsError || err != nil {
			t.Fatalf("display %s: %+v, %v", call, r, err)
		}
	}
	checkSnapshot := func(t *testing.T, session string, d htmlapps.Display, want string) {
		t.Helper()
		if got, b, err := htmlapps.ReadRecorded(t.Context(), state, session, d.DisplayID); err != nil || got != d || string(b) != want {
			t.Fatalf("%s snapshot %s = %+v, %q, %v", session, d.Path, got, b, err)
		}
	}
	checkChildren := func(t *testing.T, missing bool) []string {
		var children []string
		checkPins := func(t *testing.T, child string) {
			children = append(children, child)
			checkSnapshot(t, child, good, "<p>1</p>")
			checkSnapshot(t, child, empty, "")
			checkSnapshot(t, child, older, "<p>0</p>")
			if !missing {
				checkSnapshot(t, child, bad, "<p>2</p>")
			} else if _, b, err := htmlapps.ReadRecorded(t.Context(), state, child, bad.DisplayID); !errors.Is(err, htmlapps.ErrStorage) || b != nil {
				t.Fatalf("unavailable snapshot = %q, %v", b, err)
			}
		}
		t.Run("Aside", func(t *testing.T) {
			child, err := AsideSession(state, parent.id)
			if err != nil {
				t.Fatal(err)
			}
			checkPins(t, child)
			apps := filepath.Join(schema.SessionWorkDir(state, child), "apps")
			for path, want := range map[string]string{good.Path: "<p>1</p>", empty.Path: "", bad.Path: "<p>2</p>"} {
				b, err := os.ReadFile(filepath.Join(apps, path))
				if missing && path == bad.Path {
					if !os.IsNotExist(err) {
						t.Fatalf("substitute draft = %q, %v", b, err)
					}
				} else if err != nil || string(b) != want {
					t.Fatalf("Aside draft %q = %q, %v", path, b, err)
				}
			}
		})
		t.Run("fork_context", func(t *testing.T) {
			d := parent.createDelegate(t.Context(), delegateArgs{Task: "child", ForkContext: true, DelegationAllowance: new(0)})
			if d.Err != nil {
				t.Fatal(d.Err)
			}
			sub := parent.getSub(d.ChildSessionID)
			waitSubagentRun(t, sub)
			checkPins(t, d.ChildSessionID)
			if _, err := os.Stat(filepath.Join(schema.SessionWorkDir(state, d.ChildSessionID), "apps")); !os.IsNotExist(err) || sub.sess.reg.Get("display_html") != nil {
				t.Fatalf("delegate gained authoring access: apps stat = %v", err)
			}
		})
		return children
	}
	checkSnapshot(t, parent.id, bad, "<p>2</p>")
	t.Run("intact", func(t *testing.T) { checkChildren(t, false) })
	t.Run("missing", func(t *testing.T) {
		// Confine the loss to the loose object named by this test's pinned source.
		repo := filepath.Join(state, "html-apps.git")
		ref := "refs/evener/displays/" + parent.id + "/" + bad.DisplayID
		oid := gittest.Run(t, repo, "rev-parse", "--verify", ref+":source.html")
		if oid != bad.BlobOID || oid == good.BlobOID {
			t.Fatalf("unexpected source object %s", oid)
		}
		store, err := os.OpenRoot(repo)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.Close() }()
		object := filepath.Join("objects", oid[:2], oid[2:])
		if info, err := store.Lstat(object); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("loose source %s: %v, %v", object, info, err)
		}
		if err := store.Rename(object, "saved-source"); err != nil {
			t.Fatal(err)
		}
		var pinned htmlapps.Display
		raw := gittest.Run(t, repo, "cat-file", "blob", ref+":display.json")
		if err := json.Unmarshal([]byte(raw), &pinned); err != nil || pinned != bad {
			t.Fatalf("parent pin = %+v, %v", pinned, err)
		}
		if _, _, err := htmlapps.ReadRecorded(t.Context(), state, parent.id, bad.DisplayID); !errors.Is(err, htmlapps.ErrStorage) {
			t.Fatalf("missing source read = %v", err)
		}
		checkSnapshot(t, parent.id, good, "<p>1</p>")
		children := checkChildren(t, true)
		tree := gittest.Run(t, repo, "rev-parse", "--verify", ref)
		for _, child := range children {
			if got := gittest.Run(t, repo, "rev-parse", "--verify", "refs/evener/displays/"+child+"/"+bad.DisplayID); got != tree {
				t.Fatalf("child tree = %s, want %s", got, tree)
			}
		}
		if err := htmlapps.ReleaseSession(t.Context(), state, parent.id); err != nil {
			t.Fatal(err)
		}
		if err := store.Rename("saved-source", object); err != nil {
			t.Fatal(err)
		}
		for _, child := range children {
			checkSnapshot(t, child, bad, "<p>2</p>")
		}
	})
}

func TestForkPreservesLeadingSpaceInHTMLDraftNames(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	var apps string
	drafts := []struct{ id, path, body string }{
		{"spaced", " chart.html", "<p>1</p>"},
		{"plain", "chart.html", "<p>2</p>"},
		{"nested", " plots.html/detail.html", "<p>3</p>"},
		{"file", "plots.html", "<p>4</p>"},
	}
	var steps []func(llm.Request) llm.Response
	for _, d := range drafts {
		steps = append(steps, func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(mkToolCall("write_"+d.id, "write_file", map[string]any{
				"file_path": filepath.Join(apps, d.path), "content": d.body, "intent": "Write draft",
			}))
		}, func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(mkToolCall(d.id, "display_html", map[string]any{"path": d.path, "intent": "Preview draft"}))
		})
	}
	steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(steps...))
	apps = s.currentEnv().(*execenv.LocalExecutionEnvironment).AppsDir()
	if !filepath.IsAbs(apps) {
		t.Fatalf("authoring root = %q", apps)
	}
	if _, err := s.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
		t.Fatal(err)
	}
	s.appendTurn(schema.TurnUserInput, llm.User("fork here"))
	s.Close()
	entries := transcripttest.ReadPersistedEntries(t, state, s.id)
	child, err := ForkSession(state, s.id, len(entries), "forked task", "")
	if err != nil {
		t.Fatal(err)
	}
	childApps := filepath.Join(schema.SessionWorkDir(state, child), "apps")
	for _, d := range drafts {
		if b, err := os.ReadFile(filepath.Join(apps, d.path)); err != nil || string(b) != d.body {
			t.Fatalf("parent draft %q = %q, %v", d.path, b, err)
		}
		r, ok := findToolResultInEntries(entries, d.id)
		var published htmlapps.Display
		if err := json.Unmarshal(r.ToolState, &published); !ok || r.IsError || err != nil {
			t.Fatalf("publish %q: %+v, %v", d.path, r, err)
		}
		display, b, err := htmlapps.ReadRecorded(t.Context(), state, child, published.DisplayID)
		if err != nil || display.Path != d.path || string(b) != d.body {
			t.Fatalf("child snapshot %s = %q: %q, %v", d.id, display.Path, b, err)
		}
		if draft, err := os.ReadFile(filepath.Join(childApps, d.path)); err != nil || string(draft) != d.body {
			t.Errorf("child draft %q = %q, %v; pinned bytes = %q", d.path, draft, err, b)
		}
	}
}

// TestForkInheritsFileDirectoryCollision proves that pins recorded in both
// publish orders of a.html and a.html/b.html — each publish individually
// valid against the real storage — still fork: replaying the retained
// displays must not fail when the source replaced a file with a directory or
// the other way around.
func TestForkInheritsFileDirectoryCollision(t *testing.T) {
	t.Parallel()
	for _, order := range []struct{ first, second string }{
		{"a.html", "a.html/b.html"},
		{"a.html/b.html", "a.html"},
		// Case-insensitive volumes treat these as one file, so the
		// replayed older pin must not clobber the newer draft's bytes.
		{"Chart.html", "chart.html"},
		{"chart.html", "Chart.html"},
		{"a.html", "a.html/sub/b.html"},
		{"a.html/sub/b.html", "a.html"},
	} {
		root := t.TempDir()
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		if err := env.BindAppsDir(root, "sessions/parent/apps"); err != nil {
			t.Fatal(err)
		}
		rt := displaytool.Tool(root, "parent", callIDFromContext)
		publish := func(path string) (llm.ContentPart, htmlapps.Display) {
			src := filepath.Join(env.AppsDir(), path)
			if err := os.MkdirAll(filepath.Dir(src), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, []byte(path), 0600); err != nil {
				t.Fatal(err)
			}
			v, err := rt.Exec(context.WithValue(t.Context(), ctxToolCallID, "call_"+path), env, map[string]any{"path": path})
			if err != nil {
				t.Fatal(err)
			}
			res := v.(tool.StateResult)
			if res.IsError {
				t.Fatalf("publish %s: %s", path, res.Output)
			}
			if err := os.RemoveAll(filepath.Join(env.AppsDir(), "a.html")); err != nil {
				t.Fatal(err)
			}
			var d htmlapps.Display
			if err := json.Unmarshal([]byte(res.Output), &d); err != nil {
				t.Fatal(err)
			}
			return llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "display_html", ToolCallID: "call_" + path, ToolState: json.RawMessage(res.Output)}}, d
		}
		first, d1 := publish(order.first)
		second, d2 := publish(order.second)
		entry := transcript.Entry{Turn: schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{first, second}})}
		if err := schema.SaveSessionMeta(root, schema.SessionMeta{ID: "parent", ProfileID: "openai", Model: "gpt-5.2", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		transcripttest.SeedTranscript(t, root, schema.SessionMeta{ID: "parent"},
			entry.Turn, schema.NewTurn(schema.TurnUserInput, llm.User("fork me")))
		child, err := ForkSession(root, "parent", 2, "forked task", "")
		if err != nil {
			t.Fatalf("fork with pins %s then %s: %v", order.first, order.second, err)
		}
		for _, d := range []htmlapps.Display{d1, d2} {
			if _, b, err := htmlapps.ReadRecorded(t.Context(), root, child, d.DisplayID); err != nil || string(b) != d.Path {
				t.Errorf("child pin %s: read %q, err %v", d.DisplayID, b, err)
			}
		}
		apps := filepath.Join(schema.SessionWorkDir(root, child), "apps")
		seeded, err := os.ReadFile(filepath.Join(apps, order.second))
		if err != nil || string(seeded) != order.second {
			t.Errorf("child editable %s = %q, err %v; want the latest draft's bytes", order.second, seeded, err)
		}
	}
}
