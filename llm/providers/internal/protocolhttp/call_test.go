package protocolhttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestPrepare_ForbidTools(t *testing.T) {
	t.Parallel()

	t.Run("rejects transport-constant and wire tool or search fields before send", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name      string
			body      map[string]any
			constants map[string]any
			finalize  func(context.Context, map[string]any) error
		}{
			{
				name:      "transport constant injects web_search tool",
				body:      map[string]any{"model": "m", "input": []any{}},
				constants: map[string]any{"tools": []any{map[string]any{"type": "web_search"}}},
			},
			{
				name:      "transport constant injects tool_choice string",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"tool_choice": "auto"},
			},
			{
				name:      "transport constant injects tool_choice object",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"tool_choice": map[string]any{"type": "any"}},
			},
			{
				name:      "transport constant injects tool_config",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"tool_config": map[string]any{"mode": "ANY"}},
			},
			{
				name:      "transport constant injects camelCase toolConfig",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"toolConfig": map[string]any{"mode": "ANY"}},
			},
			{
				name:      "transport constant injects web_search_options with config",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"web_search_options": map[string]any{"search_context_size": "medium"}},
			},
			{
				name:      "transport constant injects empty web_search_options object",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"web_search_options": map[string]any{}},
			},
			{
				name:      "transport constant injects empty google_search object",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"google_search": map[string]any{}},
			},
			{
				name:      "transport constant injects google_search true",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"google_search": true},
			},
			{
				name:      "transport constant injects google generation_config.tool_choice",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"generation_config.tool_choice": "validated"},
			},
			{
				name:      "transport constant injects google generation_config.google_search",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"generation_config.google_search": map[string]any{}},
			},
			{
				name:      "transport constant injects legacy functions",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"functions": []any{map[string]any{"name": "f"}}},
			},
			{
				name:      "transport constant injects legacy function_call",
				body:      map[string]any{"model": "m"},
				constants: map[string]any{"function_call": "auto"},
			},
			{
				name: "body carries non-empty codex lite additional_tools",
				body: map[string]any{
					"model": "m",
					"input": []any{
						map[string]any{
							"type":  "additional_tools",
							"role":  "developer",
							"tools": []any{map[string]any{"type": "function", "name": "f"}},
						},
					},
				},
			},
			{
				name: "body carries json.RawMessage input with non-empty codex lite additional_tools",
				body: map[string]any{
					"model": "m",
					"input": json.RawMessage(`[{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"f"}]}]`),
				},
			},
			{
				name: "body carries non-empty raw json tools",
				body: map[string]any{
					"model": "m",
					"tools": json.RawMessage(`[{"type":"google_search"}]`),
				},
			},
			{
				name: "FinalizeBody injects tools after ApplyBodyConstants",
				body: map[string]any{"model": "m"},
				finalize: func(_ context.Context, b map[string]any) error {
					b["tools"] = []map[string]any{{"type": "web_search"}}
					return nil
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				res := registry.Resolved{
					Instance: "inst-strict",
					Protocol: registry.ProtocolOpenAIResponses,
					Transport: registry.Transport{
						Auth: registry.AuthNone,
						Body: tc.constants,
					},
					Caps: registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIResponses)},
				}
				_, err := Prepare(context.Background(), &Call{
					Method:       http.MethodPost,
					URL:          "https://api.example.test/v1/responses",
					Body:         tc.body,
					Req:          llm.Request{RequireNoTools: true},
					Res:          res,
					FinalizeBody: tc.finalize,
				})
				cfgErr, ok := errors.AsType[*llm.ConfigurationError](err)
				if !ok {
					t.Fatalf("Prepare err = %T (%v), want *llm.ConfigurationError", err, err)
				}
				if cfgErr.Provider() != "inst-strict" {
					t.Fatalf("Provider() = %q, want inst-strict", cfgErr.Provider())
				}
				if !errors.Is(err, llm.ErrToolsForbidden) {
					t.Fatalf("Prepare err = %v, want errors.Is(_, llm.ErrToolsForbidden)", err)
				}
			})
		}
	})

	t.Run("allows ordinary zero-tool bodies without false positives", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name        string
			forbidTools bool
			body        map[string]any
			constants   map[string]any
			finalize    func(context.Context, map[string]any) error
		}{
			{
				name:        "ordinary completion fields with parallel_tool_calls false",
				forbidTools: true,
				body: map[string]any{
					"model":           "m",
					"messages":        []map[string]any{{"role": "user", "content": "hi"}},
					"response_format": map[string]any{"type": "json_object"},
					"reasoning":       map[string]any{"effort": "medium"},
				},
				constants: map[string]any{
					"parallel_tool_calls": false,
					"text.verbosity":      "low",
				},
			},
			{
				name:        "empty tools array",
				forbidTools: true,
				body: map[string]any{
					"model": "m",
					"tools": []any{},
				},
			},
			{
				name:        "codex lite empty additional_tools item",
				forbidTools: true,
				body: map[string]any{
					"model": "m",
					"input": []any{
						map[string]any{
							"type":  "additional_tools",
							"role":  "developer",
							"tools": []any{},
						},
					},
				},
				constants: map[string]any{"parallel_tool_calls": false},
			},
			{
				name:        "codex lite json.RawMessage empty additional_tools item",
				forbidTools: true,
				body: map[string]any{
					"model": "m",
					"input": json.RawMessage(`[{"type":"additional_tools","role":"developer","tools":[]}]`),
				},
				constants: map[string]any{"parallel_tool_calls": false},
			},
			{
				name:        "google_search explicitly false",
				forbidTools: true,
				body:        map[string]any{"model": "m"},
				constants:   map[string]any{"google_search": false},
			},
			{
				name:        "ForbidTools false permits injected tools",
				forbidTools: false,
				body:        map[string]any{"model": "m"},
				constants:   map[string]any{"tools": []any{map[string]any{"type": "web_search"}}},
			},
			{
				name:        "FinalizeBody strips pinned tool_choice before final check",
				forbidTools: true,
				body:        map[string]any{"model": "m"},
				constants:   map[string]any{"generation_config.tool_choice": "validated"},
				finalize: func(_ context.Context, b map[string]any) error {
					if genCfg, ok := b["generation_config"].(map[string]any); ok {
						delete(genCfg, "tool_choice")
					}
					return nil
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				res := registry.Resolved{
					Instance: "inst-ok",
					Protocol: registry.ProtocolOpenAIResponses,
					Transport: registry.Transport{
						Auth: registry.AuthNone,
						Body: tc.constants,
					},
					Caps: registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIResponses)},
				}
				p, err := Prepare(context.Background(), &Call{
					Method:       http.MethodPost,
					URL:          "https://api.example.test/v1/responses",
					Body:         tc.body,
					Req:          llm.Request{RequireNoTools: tc.forbidTools},
					Res:          res,
					FinalizeBody: tc.finalize,
				})
				if err != nil {
					t.Fatalf("Prepare returned unexpected error: %v", err)
				}
				if p == nil || p.Request == nil {
					t.Fatal("Prepare returned nil Prepared or Request")
				}
			})
		}
	})
}

func TestPrepare_AuthoritativeToolsStripsNativeSearchWhenWebSearchDisabled(t *testing.T) {
	t.Parallel()

	t.Run("strips body and transport native search fields while keeping tools and other settings", func(t *testing.T) {
		t.Parallel()
		res := registry.Resolved{
			Instance: "inst-auth",
			Protocol: registry.ProtocolOpenAIChat,
			Transport: registry.Transport{
				Auth: registry.AuthNone,
				Body: map[string]any{
					"tools":                                 []any{map[string]any{"type": "web_search"}},
					"web_search_options":                    map[string]any{"search_context_size": "medium"},
					"web_search_options.user_location.type": "approximate",
					"google_search":                         map[string]any{},
					"generation_config.google_search":       map[string]any{},
					"generation_config.temperature":         0.2,
					"seed":                                  7,
				},
			},
			Caps: registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)},
		}
		body := map[string]any{
			"model":              "m",
			"tools":              []any{map[string]any{"type": "function", "function": map[string]any{"name": "run_code"}}},
			"web_search_options": map[string]any{"search_context_size": "high"},
			"google_search":      true,
			"temperature":        0.5,
		}
		p, err := Prepare(context.Background(), &Call{
			Method: http.MethodPost,
			URL:    "https://api.example.test/v1/chat/completions",
			Body:   body,
			Req:    llm.Request{AuthoritativeTools: true, WebSearch: false},
			Res:    res,
		})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		var wire map[string]any
		if err := json.Unmarshal(p.Body, &wire); err != nil {
			t.Fatalf("unmarshal wire body: %v", err)
		}
		for _, k := range []string{"web_search_options", "google_search"} {
			if _, exists := wire[k]; exists {
				t.Fatalf("wire body unexpectedly kept native search field %q: %s", k, p.Body)
			}
		}
		if genCfg, ok := wire["generation_config"].(map[string]any); ok {
			if _, exists := genCfg["google_search"]; exists {
				t.Fatalf("wire body unexpectedly kept generation_config.google_search: %s", p.Body)
			}
			if genCfg["temperature"] != 0.2 {
				t.Fatalf("generation_config.temperature = %#v, want 0.2", genCfg["temperature"])
			}
		} else {
			t.Fatalf("generation_config missing non-search temperature setting: %s", p.Body)
		}
		toolsSlice, _ := wire["tools"].([]any)
		if len(toolsSlice) != 1 {
			t.Fatalf("prepared tools catalog altered: %#v", wire["tools"])
		}
		if wire["seed"] != float64(7) || wire["temperature"] != 0.5 {
			t.Fatalf("unrelated provider settings altered: seed=%#v temperature=%#v", wire["seed"], wire["temperature"])
		}
	})

	t.Run("preserves native search fields when WebSearch is enabled", func(t *testing.T) {
		t.Parallel()
		res := registry.Resolved{
			Instance: "inst-auth-search",
			Protocol: registry.ProtocolOpenAIChat,
			Transport: registry.Transport{
				Auth: registry.AuthNone,
				Body: map[string]any{
					"web_search_options": map[string]any{"search_context_size": "low"},
				},
			},
			Caps: registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)},
		}
		p, err := Prepare(context.Background(), &Call{
			Method: http.MethodPost,
			URL:    "https://api.example.test/v1/chat/completions",
			Body:   map[string]any{"model": "m"},
			Req:    llm.Request{AuthoritativeTools: true, WebSearch: true},
			Res:    res,
		})
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		var wire map[string]any
		if err := json.Unmarshal(p.Body, &wire); err != nil {
			t.Fatalf("unmarshal wire body: %v", err)
		}
		if _, exists := wire["web_search_options"]; !exists {
			t.Fatalf("expected web_search_options preserved when WebSearch=true: %s", p.Body)
		}
	})
}
