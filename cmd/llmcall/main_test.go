package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

type fakeAdapter struct {
	name  string
	resp  llm.Response
	err   error
	check func(req llm.Request)
}

func (a *fakeAdapter) Name() string { return a.name }

func (a *fakeAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_ = ctx
	if a.check != nil {
		a.check(req)
	}
	if a.err != nil {
		return llm.Response{}, a.err
	}
	if a.resp.Message.Role == "" {
		a.resp.Model = req.Model
		a.resp.Provider = a.name
		a.resp.Message = llm.Assistant("OK")
		a.resp.Finish = llm.FinishReason{Reason: llm.FinishReasonStop}
	}
	return a.resp, nil
}

func (a *fakeAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, errors.New("not implemented")
}

func TestRunLLMCall_DefaultsToNoSystemPrompt(t *testing.T) {
	c := llm.NewClient()
	c.Register(&fakeAdapter{
		name: "fake",
		check: func(req llm.Request) {
			if len(req.Messages) < 1 {
				t.Fatalf("expected at least 1 message")
			}
			if req.Messages[0].Role != llm.RoleUser {
				t.Fatalf("expected first message role=user, got %q", req.Messages[0].Role)
			}
		},
	})

	var stdout, stderr bytes.Buffer
	err := runLLMCall(context.Background(), llmCallConfig{
		prompt:   "hello",
		provider: "fake",
		model:    "m1",
		format:   "text",
		stdout:   &stdout,
		stderr:   &stderr,
		client:   c,
	})
	if err != nil {
		t.Fatalf("runLLMCall: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "OK" {
		t.Fatalf("expected stdout %q, got %q", "OK", stdout.String())
	}
}

func TestRunLLMCall_SetsToolChoiceNoneAndNoTools(t *testing.T) {
	c := llm.NewClient()
	c.Register(&fakeAdapter{
		name: "fake",
		check: func(req llm.Request) {
			if req.ToolChoice == nil || req.ToolChoice.Mode != "none" {
				t.Fatalf("expected tool_choice.mode=none, got %#v", req.ToolChoice)
			}
			if len(req.Tools) != 0 {
				t.Fatalf("expected no tools, got %d", len(req.Tools))
			}
		},
		resp: llm.Response{
			Model:    "m1",
			Provider: "fake",
			Message:  llm.Assistant("PONG"),
			Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
		},
	})

	var stdout, stderr bytes.Buffer
	err := runLLMCall(context.Background(), llmCallConfig{
		prompt:   "Reply with PONG",
		provider: "fake",
		model:    "m1",
		format:   "text",
		stdout:   &stdout,
		stderr:   &stderr,
		client:   c,
	})
	if err != nil {
		t.Fatalf("runLLMCall: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "PONG" {
		t.Fatalf("expected PONG, got %q", stdout.String())
	}
}

func TestRunLLMCall_ErrorsOnToolCalls(t *testing.T) {
	c := llm.NewClient()
	c.Register(&fakeAdapter{
		name: "fake",
		resp: llm.Response{
			Model:    "m1",
			Provider: "fake",
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID:        "t1",
							Name:      "write_file",
							Arguments: json.RawMessage(`{"file_path":"x","content":"y"}`),
							Type:      "function",
						},
					},
				},
			},
			Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
		},
	})

	var stdout, stderr bytes.Buffer
	err := runLLMCall(context.Background(), llmCallConfig{
		prompt:   "cause tool calls",
		provider: "fake",
		model:    "m1",
		format:   "text",
		stdout:   &stdout,
		stderr:   &stderr,
		client:   c,
	})
	if err == nil {
		t.Fatal("expected error when tool calls are returned")
	}
	if !errors.Is(err, errToolCallsForbidden) {
		t.Fatalf("expected tool-call error, got: %v", err)
	}
}

func TestRunLLMCall_JSONFormat_ParsesAndPrints(t *testing.T) {
	c := llm.NewClient()
	c.Register(&fakeAdapter{
		name: "fake",
		check: func(req llm.Request) {
			if req.ResponseFormat == nil || req.ResponseFormat.Type != "json" {
				t.Fatalf("expected response_format.type=json, got %#v", req.ResponseFormat)
			}
		},
		resp: llm.Response{
			Model:    "m1",
			Provider: "fake",
			Message:  llm.Assistant(`{"a": 1}`),
			Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
		},
	})

	var stdout, stderr bytes.Buffer
	err := runLLMCall(context.Background(), llmCallConfig{
		prompt:   "Return JSON",
		provider: "fake",
		model:    "m1",
		format:   "json",
		stdout:   &stdout,
		stderr:   &stderr,
		client:   c,
	})
	if err != nil {
		t.Fatalf("runLLMCall: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != `{"a":1}` {
		t.Fatalf("expected compact JSON, got %q", stdout.String())
	}
}

func TestRunLLMCall_Schema_ValidatesAndPrints(t *testing.T) {
	schema := `{
  "type": "object",
  "properties": { "ok": { "type": "boolean" } },
  "required": ["ok"],
  "additionalProperties": false
}`
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "schema.json")
	if err := os.WriteFile(schemaPath, []byte(schema), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	c := llm.NewClient()
	c.Register(&fakeAdapter{
		name: "fake",
		check: func(req llm.Request) {
			if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" {
				t.Fatalf("expected response_format.type=json_schema, got %#v", req.ResponseFormat)
			}
			if req.ResponseFormat.JSONSchema == nil {
				t.Fatalf("expected json_schema in response_format, got %#v", req.ResponseFormat)
			}
		},
		resp: llm.Response{
			Model:    "m1",
			Provider: "fake",
			Message:  llm.Assistant(`{"ok": true}`),
			Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
		},
	})

	var stdout, stderr bytes.Buffer
	err := runLLMCall(context.Background(), llmCallConfig{
		prompt:   "Return JSON matching schema",
		provider: "fake",
		model:    "m1",
		format:   "text",
		schema:   schemaPath,
		stdout:   &stdout,
		stderr:   &stderr,
		client:   c,
	})
	if err != nil {
		t.Fatalf("runLLMCall: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != `{"ok":true}` {
		t.Fatalf("expected JSON output, got %q", stdout.String())
	}
}

func TestRunLLMCall_WebSearchRejectedOnProtocolGoogleBeforeHTTP(t *testing.T) {
	called := false
	c := llm.NewClient()
	c.Register(&fakeAdapter{
		name:  "google",
		check: func(llm.Request) { called = true },
	})
	var stdout, stderr bytes.Buffer
	err := runLLMCall(context.Background(), llmCallConfig{
		prompt:    "search something",
		provider:  "google",
		model:     "gemini-3.8-flash",
		format:    "text",
		webSearch: true,
		stdout:    &stdout,
		stderr:    &stderr,
		client:    c,
	})
	if err == nil || called {
		t.Fatalf("expected pre-HTTP error for --web-search on ProtocolGoogle; err=%v called=%v", err, called)
	}
}

func TestRunLLMCall_WebSearchPreflightSkipsCommandCredential(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	googleMarker := filepath.Join(dir, "google-cred-ran")
	openaiMarker := filepath.Join(dir, "openai-cred-ran")
	cfgPath := filepath.Join(dir, "providers.toml")
	cfg := fmt.Sprintf(
		"[providers.google-cmd]\nbase = \"google\"\napi_key = '''$(sh -c 'printf x >> %q; printf test-key')'''\n\n[providers.openai-cmd]\nbase = \"openai\"\napi_key = '''$(sh -c 'printf x >> %q; printf test-key')'''\nweb_search = true\n",
		googleMarker,
		openaiMarker,
	)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
	r, err := registry.Load(
		registry.WithOffline(true),
		registry.WithoutCache(),
		registry.WithConfigPath(cfgPath),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
	)
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	credRuns := func(marker string) int {
		b, err := os.ReadFile(marker)
		if err != nil {
			return 0
		}
		return len(b)
	}

	googleCalled := false
	openaiCalled := false
	c := llm.NewClient(llm.WithRegistry(r))
	c.Register(&fakeAdapter{
		name:  "google-cmd",
		check: func(llm.Request) { googleCalled = true },
	})
	c.Register(&fakeAdapter{
		name:  "openai-cmd",
		check: func(llm.Request) { openaiCalled = true },
	})

	var stdout, stderr bytes.Buffer
	err = runLLMCall(context.Background(), llmCallConfig{
		prompt:    "search something",
		provider:  "google-cmd",
		model:     "gemini-3.8-flash",
		format:    "text",
		webSearch: true,
		stdout:    &stdout,
		stderr:    &stderr,
		client:    c,
	})
	if !errors.Is(err, errWebSearchGoogle) || googleCalled {
		t.Fatalf("expected errWebSearchGoogle before dispatch; err=%v called=%v", err, googleCalled)
	}
	if runs := credRuns(googleMarker); runs != 0 {
		t.Fatalf("google --web-search rejection executed credential command %d times, want 0", runs)
	}

	err = runLLMCall(context.Background(), llmCallConfig{
		prompt:    "search something",
		provider:  "openai-cmd",
		model:     "gpt-5.6",
		format:    "text",
		webSearch: true,
		stdout:    &stdout,
		stderr:    &stderr,
		client:    c,
	})
	if err != nil || !openaiCalled {
		t.Fatalf("allowed openai --web-search dispatch failed: err=%v called=%v", err, openaiCalled)
	}
	if runs := credRuns(openaiMarker); runs != 1 {
		t.Fatalf("allowed openai --web-search dispatch executed credential command %d times, want 1", runs)
	}
}

func writeSchemaText(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunLLMCallRequestCases(t *testing.T) {
	tests := []struct {
		name       string
		cfg        llmCallConfig
		resp       llm.Response
		schemaJSON string
		check      func(t *testing.T, req llm.Request)
		wantStdout string
		stdoutHas  string
		wantStderr bool
	}{
		{
			name: "defaults to no system prompt",
			cfg:  llmCallConfig{prompt: "hello", provider: "fake", model: "m1", format: "text"},
			check: func(t *testing.T, req llm.Request) {
				if len(req.Messages) < 1 {
					t.Fatalf("expected at least 1 message")
				}
				if req.Messages[0].Role != llm.RoleUser {
					t.Fatalf("expected first message role=user, got %q", req.Messages[0].Role)
				}
			},
			wantStdout: "OK",
		},
		{
			name: "sets tool choice none and no tools",
			cfg:  llmCallConfig{prompt: "Reply with PONG", provider: "fake", model: "m1", format: "text"},
			resp: llm.Response{
				Model:    "m1",
				Provider: "fake",
				Message:  llm.Assistant("PONG"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
			},
			check: func(t *testing.T, req llm.Request) {
				if req.ToolChoice == nil || req.ToolChoice.Mode != "none" {
					t.Fatalf("expected tool_choice.mode=none, got %#v", req.ToolChoice)
				}
				if len(req.Tools) != 0 {
					t.Fatalf("expected no tools, got %d", len(req.Tools))
				}
			},
			wantStdout: "PONG",
		},
		{
			name: "json format parses and prints",
			cfg:  llmCallConfig{prompt: "Return JSON", provider: "fake", model: "m1", format: "json"},
			resp: llm.Response{
				Model:    "m1",
				Provider: "fake",
				Message:  llm.Assistant(`{"a": 1}`),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
			},
			check: func(t *testing.T, req llm.Request) {
				if req.ResponseFormat == nil || req.ResponseFormat.Type != "json" {
					t.Fatalf("expected response_format.type=json, got %#v", req.ResponseFormat)
				}
			},
			wantStdout: `{"a":1}`,
		},
		{
			name: "schema validates and prints",
			cfg:  llmCallConfig{prompt: "Return JSON matching schema", provider: "fake", model: "m1", format: "text"},
			schemaJSON: `{
  "type": "object",
  "properties": { "ok": { "type": "boolean" } },
  "required": ["ok"],
  "additionalProperties": false
}`,
			resp: llm.Response{
				Model:    "m1",
				Provider: "fake",
				Message:  llm.Assistant(`{"ok": true}`),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
			},
			check: func(t *testing.T, req llm.Request) {
				if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_schema" {
					t.Fatalf("expected response_format.type=json_schema, got %#v", req.ResponseFormat)
				}
				if req.ResponseFormat.JSONSchema == nil {
					t.Fatalf("expected json_schema in response_format, got %#v", req.ResponseFormat)
				}
			},
			wantStdout: `{"ok":true}`,
		},
		{
			name: "verbose system prompt and metadata",
			cfg: llmCallConfig{
				prompt: "hi", provider: "fake", model: "m1", format: "text",
				systemText: "sys!", metadata: []string{"k=v"}, verbose: true,
			},
			resp: llm.Response{
				Model:    "m1",
				Provider: "fake",
				Message:  llm.Assistant("hi there"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
			},
			check: func(t *testing.T, req llm.Request) {
				if len(req.Messages) == 0 || req.Messages[0].Role != llm.RoleSystem {
					t.Errorf("expected a leading system message, got %#v", req.Messages)
				} else if txt := req.Messages[0].Content[0].Text; txt != "sys!" {
					t.Errorf("expected system prompt %q, got %q", "sys!", txt)
				}
				if req.Metadata["k"] != "v" {
					t.Errorf("expected metadata k=v, got %#v", req.Metadata)
				}
			},
			wantStdout: "hi there",
			wantStderr: true,
		},
		{
			name: "all sampling options",
			cfg: llmCallConfig{
				prompt: "hi", provider: "fake", model: "m1", format: "text",
				temperature: 0.25, topP: 0.9, maxTokens: 42, reasoningEffort: " high ",
				stopSequences: []string{"STOP"}, webSearch: true,
			},
			check: func(t *testing.T, req llm.Request) {
				if req.Temperature == nil || *req.Temperature != 0.25 {
					t.Errorf("temperature = %v", req.Temperature)
				}
				if req.TopP == nil || *req.TopP != 0.9 {
					t.Errorf("top_p = %v", req.TopP)
				}
				if req.MaxTokens == nil || *req.MaxTokens != 42 {
					t.Errorf("max_tokens = %v", req.MaxTokens)
				}
				if req.ReasoningEffort == nil || *req.ReasoningEffort != "high" {
					t.Errorf("reasoning_effort = %v", req.ReasoningEffort)
				}
				if len(req.StopSequences) != 1 || req.StopSequences[0] != "STOP" {
					t.Errorf("stop_sequences = %v", req.StopSequences)
				}
				if !req.WebSearch {
					t.Errorf("expected web_search enabled")
				}
			},
		},
		{
			name: "schema verbose pretty",
			cfg: llmCallConfig{
				prompt: "hi", provider: "fake", model: "m1", format: "json",
				verbose: true, pretty: true,
			},
			schemaJSON: `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`,
			resp: llm.Response{
				Model:    "m1",
				Provider: "fake",
				Message:  llm.Assistant(`{"ok": true}`),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
			},
			stdoutHas:  `"ok": true`,
			wantStderr: true,
		},
		{
			name: "all options set",
			cfg: llmCallConfig{
				prompt: "p", provider: "fake", model: "m", format: "text",
				verbose: true, noSystem: true, temperature: 1, topP: .5, maxTokens: 4,
				reasoningEffort: " low ", metadata: []string{"k=v"},
				stopSequences: []string{"s"}, webSearch: true,
			},
			wantStderr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			if tt.schemaJSON != "" {
				cfg.schema = writeSchemaText(t, tt.schemaJSON)
			}
			var stdout, stderr bytes.Buffer
			cfg.stdout = &stdout
			cfg.stderr = &stderr
			adapter := &fakeAdapter{name: "fake", resp: tt.resp}
			if tt.check != nil {
				adapter.check = func(req llm.Request) { tt.check(t, req) }
			}
			c := llm.NewClient()
			c.Register(adapter)
			cfg.client = c
			if err := runLLMCall(context.Background(), cfg); err != nil {
				t.Fatalf("runLLMCall: %v", err)
			}
			if tt.wantStdout != "" && strings.TrimSpace(stdout.String()) != tt.wantStdout {
				t.Fatalf("expected stdout %q, got %q", tt.wantStdout, stdout.String())
			}
			if tt.stdoutHas != "" && !strings.Contains(stdout.String(), tt.stdoutHas) {
				t.Fatalf("expected stdout containing %q, got %q", tt.stdoutHas, stdout.String())
			}
			if tt.wantStderr && stderr.Len() == 0 {
				t.Fatal("expected verbose usage on stderr, got nothing")
			}
		})
	}
}

func TestRunLLMCallErrorCases(t *testing.T) {
	tests := []struct {
		name          string
		cfg           llmCallConfig
		adapterName   string
		resp          llm.Response
		adapterErr    error
		schemaJSON    string
		missingSchema bool
		newClient     func() (*llm.Client, error)
		canceled      bool
		wantNotCalled bool
		wantErr       error
		wantSyntaxErr bool
		wantAnyErr    bool
	}{
		{
			name: "tool calls are forbidden",
			cfg:  llmCallConfig{prompt: "cause tool calls", provider: "fake", model: "m1", format: "text"},
			resp: llm.Response{
				Model:    "m1",
				Provider: "fake",
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "t1",
								Name:      "write_file",
								Arguments: json.RawMessage(`{"file_path":"x","content":"y"}`),
								Type:      "function",
							},
						},
					},
				},
				Finish: llm.FinishReason{Reason: llm.FinishReasonToolCalls},
			},
			wantErr: errToolCallsForbidden,
		},
		{
			name:    "invalid format",
			cfg:     llmCallConfig{prompt: "hi", provider: "fake", model: "m1", format: "xml"},
			wantErr: errInvalidFormat,
		},
		{
			name:          "schema rejects invalid format before dispatch",
			cfg:           llmCallConfig{prompt: "hi", provider: "fake", model: "m1", format: "bogus"},
			schemaJSON:    `{"type":"object"}`,
			wantNotCalled: true,
			wantErr:       errInvalidFormat,
		},
		{
			name:    "bad metadata",
			cfg:     llmCallConfig{prompt: "hi", provider: "fake", model: "m1", format: "text", metadata: []string{"=novalue"}},
			wantErr: errInvalidMetadata,
		},
		{
			name:          "schema read error",
			cfg:           llmCallConfig{prompt: "hi", provider: "fake", model: "m1", format: "json"},
			missingSchema: true,
			wantErr:       fs.ErrNotExist,
		},
		{
			name: "json format parse error",
			cfg:  llmCallConfig{prompt: "hi", provider: "fake", model: "m1", format: "json"},
			resp: llm.Response{
				Model:    "m1",
				Provider: "fake",
				Message:  llm.Assistant("not json at all"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
			},
			wantSyntaxErr: true,
		},
		{
			name:          "web search rejected on protocol google before HTTP",
			cfg:           llmCallConfig{prompt: "search something", provider: "google", model: "gemini-3.8-flash", format: "text", webSearch: true},
			adapterName:   "google",
			wantNotCalled: true,
			wantAnyErr:    true,
		},
		{
			name: "base config succeeds",
			cfg:  llmCallConfig{prompt: "p", provider: "fake", model: "m", format: "text"},
		},
		{
			name:       "client setup error",
			cfg:        llmCallConfig{prompt: "p", provider: "fake", model: "m", format: "text"},
			newClient:  func() (*llm.Client, error) { return nil, errors.New("setup") },
			wantAnyErr: true,
		},
		{
			name: "system text and file conflict",
			cfg: llmCallConfig{
				prompt: "p", provider: "fake", model: "m", format: "text",
				systemText: "x", systemFile: "y",
			},
			wantAnyErr: true,
		},
		{
			name:       "bad metadata key",
			cfg:        llmCallConfig{prompt: "p", provider: "fake", model: "m", format: "text", metadata: []string{"bad"}},
			wantAnyErr: true,
		},
		{
			name:       "missing schema file",
			cfg:        llmCallConfig{prompt: "p", provider: "fake", model: "m", format: "text", schema: "missing"},
			wantAnyErr: true,
		},
		{
			name:       "object generation error",
			cfg:        llmCallConfig{prompt: "p", provider: "fake", model: "m", format: "text"},
			schemaJSON: `{"type":"object"}`,
			adapterErr: errors.New("complete"),
			canceled:   true,
			wantAnyErr: true,
		},
		{
			name:       "object tool call forbidden",
			cfg:        llmCallConfig{prompt: "p", provider: "fake", model: "m", format: "text"},
			schemaJSON: `{"type":"object"}`,
			resp: llm.Response{
				Model:    "m",
				Provider: "fake",
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: `{"ok":true}`},
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "x"}},
					},
				},
			},
			wantErr: errToolCallsForbidden,
		},
		{
			name:       "generate error",
			cfg:        llmCallConfig{prompt: "p", provider: "fake", model: "m", format: "text"},
			adapterErr: errors.New("complete"),
			canceled:   true,
			wantAnyErr: true,
		},
		{
			name: "json parse error",
			cfg:  llmCallConfig{prompt: "p", provider: "fake", model: "m", format: "json"},
			resp: llm.Response{
				Model:    "m",
				Provider: "fake",
				Message:  llm.Assistant("bad"),
			},
			wantAnyErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			if tt.schemaJSON != "" {
				cfg.schema = writeSchemaText(t, tt.schemaJSON)
			}
			if tt.missingSchema {
				cfg.schema = filepath.Join(t.TempDir(), "missing.json")
			}
			var stdout, stderr bytes.Buffer
			cfg.stdout = &stdout
			cfg.stderr = &stderr
			called := false
			if tt.newClient != nil {
				old := newLLMClient
				t.Cleanup(func() { newLLMClient = old })
				newLLMClient = tt.newClient
			} else {
				name := tt.adapterName
				if name == "" {
					name = "fake"
				}
				adapter := &fakeAdapter{name: name, resp: tt.resp, err: tt.adapterErr}
				if tt.wantNotCalled {
					adapter.check = func(llm.Request) { called = true }
				}
				c := llm.NewClient()
				c.Register(adapter)
				cfg.client = c
			}
			ctx := context.Background()
			if tt.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			err := runLLMCall(ctx, cfg)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("runLLMCall error = %v, want %v", err, tt.wantErr)
				}
			case tt.wantSyntaxErr:
				if !errors.As(err, new(*json.SyntaxError)) {
					t.Fatalf("runLLMCall error = %v, want JSON syntax error", err)
				}
			case tt.wantAnyErr:
				if err == nil {
					t.Fatal("runLLMCall: expected an error")
				}
			default:
				if err != nil {
					t.Fatalf("runLLMCall: %v", err)
				}
			}
			if tt.wantNotCalled && called {
				t.Fatal("provider was called when it should not have been")
			}
		})
	}
}
