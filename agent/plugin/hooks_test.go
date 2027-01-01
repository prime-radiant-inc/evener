package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParsePluginHooks_AllEvents(t *testing.T) {
	evs := []HookEvent{
		HookPreToolUse, HookPostToolUse, HookStop, HookSubagentStop,
		HookUserPromptSubmit, HookSessionStart, HookSessionEnd,
		HookPreCompact, HookNotification, HookSubagentStart,
		HookPostToolUseFailure, HookPostToolBatch, HookStopFailure,
		HookPostCompact,
	}

	// Build JSON with all event types
	inner := ""
	var innerSb186 strings.Builder
	for i, e := range evs {
		if i > 0 {
			innerSb186.WriteString(",")
		}
		innerSb186.WriteString(`"`)
		innerSb186.WriteString(string(e))
		innerSb186.WriteString(`": [{"matcher": "*", "hooks": [{"type": "command", "command": "echo `)
		innerSb186.WriteString(string(e))
		innerSb186.WriteString(`"}]}]`)
	}
	inner += innerSb186.String()
	data := []byte(`{` + inner + `}`)

	hooks, _, _, err := parsePluginHooksDiag(data, "/plugins/test", "test-plugin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, e := range evs {
		if _, ok := hooks[e]; !ok {
			t.Errorf("missing event %q", e)
		}
	}
}

func TestDiscoverPluginHooks_FromFile(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)
	hooksDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := []byte(`{
		"PreToolUse": [
			{
				"matcher": "*",
				"hooks": [{"type": "command", "command": "echo from-file"}]
			}
		]
	}`)
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), hooksJSON, 0644); err != nil {
		t.Fatal(err)
	}

	hooks, _, _, err := discoverPluginHooksDiag(dir, nil, "test-plugin", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	pre, ok := hooks[HookPreToolUse]
	if !ok {
		t.Fatal("expected PreToolUse hooks")
	}
	if len(pre) != 1 {
		t.Fatalf("got %d hooks, want 1", len(pre))
	}
	if pre[0].Command != "echo from-file" {
		t.Errorf("Command = %q, want %q", pre[0].Command, "echo from-file")
	}
	wantSourcePath := filepath.Join(dir, "hooks", "hooks.json")
	if pre[0].SourcePath == "" {
		t.Errorf("SourcePath is empty, want resolved hooks.json path")
	} else if pre[0].SourcePath != wantSourcePath {
		t.Errorf("SourcePath = %q, want %q", pre[0].SourcePath, wantSourcePath)
	}
}

func TestDiscoverPluginHooks_NoFile(t *testing.T) {
	dir := t.TempDir()
	dir, _ = filepath.EvalSymlinks(dir)

	hooks, _, _, err := discoverPluginHooksDiag(dir, nil, "test-plugin", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(hooks) != 0 {
		t.Errorf("expected empty map, got %d entries", len(hooks))
	}
}

func TestEventRegistry_NewEventsAreFired(t *testing.T) {
	for _, e := range []HookEvent{
		HookSubagentStart, HookPostToolUseFailure, HookPostToolBatch,
		HookStopFailure, HookPostCompact,
	} {
		if !validHookEvents[e] {
			t.Errorf("%s must be in validHookEvents", e)
		}
		if got := EventTier(e); got != "claude-compatible-subset" {
			t.Errorf("%s tier = %q, want claude-compatible-subset", e, got)
		}
	}
	if got := EventTier(HookEvent("NotARealEvent")); got != "" {
		t.Errorf("unknown event tier = %q, want empty", got)
	}
}

func TestEventRegistry_NewlyRecognizedClaudeEventsAreReserved(t *testing.T) {
	for _, e := range []HookEvent{"DirectoryAdded", "PreModelSwitch", "PostModelSwitch"} {
		if !recognizedClaudeEvents[e] {
			t.Errorf("%s must be recognized", e)
		}
		if validHookEvents[e] {
			t.Errorf("%s must not be fired yet", e)
		}
		if got := EventTier(e); got != "reserved-placeholder" {
			t.Errorf("%s tier = %q, want reserved-placeholder", e, got)
		}
	}
}

// The hook-event warnings carry the plugin and the event they are about, and a
// reserved event does not read as an unknown one: session load and the hub's
// plugin components read both build their notes from these.
func TestHookEventWarningsNameThePluginAndTheEvent(t *testing.T) {
	unsupported := UnsupportedHookEventWarning("demo-plugin", "Setup")
	unknown := UnknownHookEventWarning("demo-plugin", "TotallyMadeUp")
	for _, tc := range []struct{ warning, event string }{
		{unsupported, "Setup"},
		{unknown, "TotallyMadeUp"},
	} {
		if !strings.Contains(tc.warning, "demo-plugin") || !strings.Contains(tc.warning, tc.event) {
			t.Errorf("warning %q does not name plugin demo-plugin and event %s", tc.warning, tc.event)
		}
	}
	if UnsupportedHookEventWarning("demo-plugin", "Event") == UnknownHookEventWarning("demo-plugin", "Event") {
		t.Error("a reserved event and an unknown event produce the same warning")
	}
}

func TestCaptureUnknownFields_MalformedHandlerKeepsNone(t *testing.T) {
	if unknown := captureUnknownFields(json.RawMessage(`{`)); unknown != nil {
		t.Fatalf("captureUnknownFields(malformed) = %v, want nil", unknown)
	}
}

func TestParsePluginHooks(t *testing.T) {
	for _, tc := range []struct {
		name                string
		data                string
		pluginDir           string
		pluginName          string
		ignoreUnknownFields bool
		want                map[HookEvent][]RegisteredHook
	}{
		{
			name:       "wrapper_format",
			pluginDir:  "/plugins/test",
			pluginName: "test-plugin",
			data: `{
		"description": "My hooks",
		"hooks": {
			"PreToolUse": [
				{
					"matcher": "Write|Edit",
					"hooks": [
						{"type": "command", "command": "echo check", "timeout": 30}
					]
				}
			]
		}
	}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "Write|Edit", Type: "command", Command: "echo check", Timeout: 30,
					PluginName: "test-plugin", PluginDir: "/plugins/test", Event: HookPreToolUse,
				}},
			},
		},
		{
			name:       "direct_format",
			pluginDir:  "/plugins/test",
			pluginName: "test-plugin",
			data: `{
		"PreToolUse": [
			{
				"matcher": "*",
				"hooks": [
					{"type": "command", "command": "echo direct"}
				]
			}
		]
	}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "echo direct", Timeout: 60,
					PluginName: "test-plugin", PluginDir: "/plugins/test", Event: HookPreToolUse,
				}},
			},
		},
		{
			name:       "expands_plugin_root",
			pluginDir:  "/my/plugin",
			pluginName: "test-plugin",
			data: `{
		"PreToolUse": [
			{
				"matcher": "*",
				"hooks": [
					{"type": "command", "command": "${CLAUDE_PLUGIN_ROOT}/bin/check"}
				]
			}
		]
	}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "/my/plugin/bin/check", Timeout: 60,
					PluginName: "test-plugin", PluginDir: "/my/plugin", Event: HookPreToolUse,
				}},
			},
		},
		{
			name:       "prompt_type",
			pluginDir:  "/plugins/test",
			pluginName: "test-plugin",
			data: `{
		"PostToolUse": [
			{
				"matcher": "*",
				"hooks": [
					{"type": "prompt", "prompt": "Review $TOOL_RESULT for issues"}
				]
			}
		]
	}`,
			want: map[HookEvent][]RegisteredHook{
				HookPostToolUse: {{Matcher: "*", Type: "prompt", Prompt: "Review $TOOL_RESULT for issues", Timeout: 30,
					PluginName: "test-plugin", PluginDir: "/plugins/test", Event: HookPostToolUse,
				}},
			},
		},
		{
			name:       "default_timeouts",
			pluginDir:  "/plugins/test",
			pluginName: "test-plugin",
			data: `{
		"PreToolUse": [
			{
				"matcher": "*",
				"hooks": [
					{"type": "command", "command": "echo cmd"},
					{"type": "prompt", "prompt": "check this"}
				]
			}
		]
	}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {
					{Matcher: "*", Type: "command", Command: "echo cmd", Timeout: 60,
						PluginName: "test-plugin", PluginDir: "/plugins/test", Event: HookPreToolUse,
					},
					{Matcher: "*", Type: "prompt", Prompt: "check this", Timeout: 30,
						PluginName: "test-plugin", PluginDir: "/plugins/test", Event: HookPreToolUse,
						HandlerIndex: 1,
					},
				},
			},
		},
		{
			name:       "args_and_shell",
			pluginDir:  "/p",
			pluginName: "n",
			data:       `{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"echo x","args":["a"],"shell":"bash"}]}]}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "echo x", Timeout: 60,
					Args: []string{"a"}, Shell: "bash",
					PluginName: "n", PluginDir: "/p", Event: HookPreToolUse,
				}},
			},
		},
		{
			name:                "metadata_fields",
			pluginDir:           "/p",
			pluginName:          "n",
			ignoreUnknownFields: true,
			data: `{"PreToolUse":[{"matcher":"Bash","hooks":[
		{"type":"command","command":"x","args":["-c","y"],"shell":"bash","if":"Bash(rm *)","statusMessage":"checking","async":true,"asyncRewake":true}
	]}]}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "Bash", Type: "command", Command: "x", Timeout: 60,
					Args: []string{"-c", "y"}, Shell: "bash", If: "Bash(rm *)",
					Async: true, AsyncRewake: true, StatusMessage: "checking",
					PluginName: "n", PluginDir: "/p", Event: HookPreToolUse,
				}},
			},
		},
		{
			name:       "unknown_fields_from_raw",
			pluginDir:  "/p",
			pluginName: "n",
			data: `{"PreToolUse":[{"matcher":"*","hooks":[
		{"type":"command","command":"x","futureField":1,"url":"http://example","headers":{"k":"v"}}
	]}]}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "x", Timeout: 60,
					PluginName: "n", PluginDir: "/p", Event: HookPreToolUse,
					UnknownFields: map[string]json.RawMessage{
						"futureField": json.RawMessage("1"),
						"url":         json.RawMessage(`"http://example"`),
						"headers":     json.RawMessage(`{"k":"v"}`),
					},
				}},
			},
		},
		{
			name:       "no_unknown_fields_when_clean",
			pluginDir:  "/p",
			pluginName: "n",
			data: `{"PreToolUse":[{"matcher":"*","hooks":[
		{"type":"command","command":"x","args":["-c","y"],"shell":"bash","timeout":10}
	]}]}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "x", Timeout: 10,
					Args: []string{"-c", "y"}, Shell: "bash",
					PluginName: "n", PluginDir: "/p", Event: HookPreToolUse,
				}},
			},
		},
		{
			name:       "unknown_fields_case_insensitive_known_keys",
			pluginDir:  "/p",
			pluginName: "n",
			data: `{"PreToolUse":[{"matcher":"*","hooks":[
		{"TYPE":"command","Command":"ls","futureField":1}
	]}]}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "ls", Timeout: 60,
					PluginName: "n", PluginDir: "/p", Event: HookPreToolUse,
					UnknownFields: map[string]json.RawMessage{
						"futureField": json.RawMessage("1"),
					},
				}},
			},
		},
		{
			name:       "unknown_fields_wrapper_format",
			pluginDir:  "/p",
			pluginName: "n",
			data: `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[
		{"type":"command","command":"x","futureField":1}
	]}]}}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "x", Timeout: 60,
					PluginName: "n", PluginDir: "/p", Event: HookPreToolUse,
					UnknownFields: map[string]json.RawMessage{
						"futureField": json.RawMessage("1"),
					},
				}},
			},
		},
		{
			name:       "expands_plugin_root_in_args",
			pluginDir:  "/p",
			pluginName: "n",
			data: `{"PreToolUse":[{"matcher":"*","hooks":[
		{"type":"command","command":"check","args":["--data","${CLAUDE_PLUGIN_ROOT}/d","--alt","${PLUGIN_ROOT}/e"]}
	]}]}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "check", Timeout: 60,
					Args:       []string{"--data", "/p/d", "--alt", "/p/e"},
					PluginName: "n", PluginDir: "/p", Event: HookPreToolUse,
				}},
			},
		},
		{
			name:       "direct_format_ignores_schema_meta",
			pluginDir:  "/p",
			pluginName: "n",
			data: `{
		"$schema": "https://example.com/hooks.schema.json",
		"$comment": "ignore me",
		"description": "my hooks",
		"PreToolUse": [{"matcher":"*","hooks":[{"type":"command","command":"x"}]}]
	}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "x", Timeout: 60,
					PluginName: "n", PluginDir: "/p", Event: HookPreToolUse,
				}},
			},
		},
		{
			name:       "wrapper_format_ignores_schema_meta",
			pluginDir:  "/p",
			pluginName: "n",
			data: `{
		"hooks": {
			"$schema": "https://example.com/hooks.schema.json",
			"$comment": "ignore me",
			"description": "my hooks",
			"PreToolUse": [{"matcher":"*","hooks":[{"type":"command","command":"x"}]}]
		}
	}`,
			want: map[HookEvent][]RegisteredHook{
				HookPreToolUse: {{Matcher: "*", Type: "command", Command: "x", Timeout: 60,
					PluginName: "n", PluginDir: "/p", Event: HookPreToolUse,
				}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooks, unsupported, unknown, err := parsePluginHooksDiag([]byte(tc.data), tc.pluginDir, tc.pluginName)
			if err != nil {
				t.Fatalf("parsePluginHooksDiag error: %v", err)
			}
			if tc.ignoreUnknownFields {
				for _, hs := range hooks {
					for i := range hs {
						hs[i].UnknownFields = nil
					}
				}
			}
			if !reflect.DeepEqual(hooks, tc.want) {
				t.Errorf("hooks = %#v, want %#v", hooks, tc.want)
			}
			if len(unsupported) != 0 || len(unknown) != 0 {
				t.Errorf("unsupported = %v, unknown = %v, want both empty", unsupported, unknown)
			}
		})
	}
}

func TestParsePluginHooksRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
	}{
		{name: "event_groups_wrong_shape", data: `{"PreToolUse":{}}`},
		{name: "handler_wrong_shape", data: `{"PreToolUse":[{"hooks":[1]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooks, unsupported, unknown, err := parsePluginHooksDiag([]byte(tc.data), "/p", "n")
			if err == nil || hooks != nil || unsupported != nil || unknown != nil {
				t.Fatalf("parsePluginHooksDiag(%s) = hooks:%v unsupported:%v unknown:%v err:%v, want only an error", tc.data, hooks, unsupported, unknown, err)
			}
		})
	}
}

func TestParsePluginHooksEventClassification(t *testing.T) {
	for _, tc := range []struct {
		name            string
		data            string
		pluginDir       string
		pluginName      string
		wantUnsupported map[HookEvent]bool
		wantUnknown     map[string]bool
	}{
		{
			name:       "recognized_unsupported_and_unknown_events",
			pluginDir:  "/p",
			pluginName: "n",
			data: `{"WorktreeCreate":[{"matcher":"*","hooks":[{"type":"command","command":"x"}]}],
		"TotallyBogusEvent":[{"hooks":[{"type":"command","command":"y"}]}]}`,
			wantUnsupported: map[HookEvent]bool{"WorktreeCreate": true},
			wantUnknown:     map[string]bool{"TotallyBogusEvent": true},
		},
		{
			name:            "DirectoryAdded_is_reserved_not_unknown",
			pluginDir:       "/p",
			pluginName:      "p",
			data:            `{"hooks":{"DirectoryAdded":[{"hooks":[{"type":"command","command":"true"}]}]}}`,
			wantUnsupported: map[HookEvent]bool{"DirectoryAdded": true},
			wantUnknown:     map[string]bool{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooks, unsupported, unknown, err := parsePluginHooksDiag([]byte(tc.data), tc.pluginDir, tc.pluginName)
			if err != nil {
				t.Fatalf("parsePluginHooksDiag error: %v", err)
			}
			if len(hooks) != 0 {
				t.Errorf("hooks = %v, want none", hooks)
			}
			if !reflect.DeepEqual(unsupported, tc.wantUnsupported) {
				t.Errorf("unsupported = %v, want %v", unsupported, tc.wantUnsupported)
			}
			if !reflect.DeepEqual(unknown, tc.wantUnknown) {
				t.Errorf("unknown = %v, want %v", unknown, tc.wantUnknown)
			}
		})
	}
}
