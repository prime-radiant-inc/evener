package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParsePluginHooks_WrapperFormat(t *testing.T) {
	data := []byte(`{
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
	}`)

	hooks, _, _, err := parsePluginHooksDiag(data, "/plugins/test", "test-plugin")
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
	if pre[0].Matcher != "Write|Edit" {
		t.Errorf("Matcher = %q, want %q", pre[0].Matcher, "Write|Edit")
	}
	if pre[0].Type != "command" {
		t.Errorf("Type = %q, want %q", pre[0].Type, "command")
	}
	if pre[0].Command != "echo check" {
		t.Errorf("Command = %q, want %q", pre[0].Command, "echo check")
	}
	if pre[0].Timeout != 30 {
		t.Errorf("Timeout = %d, want 30", pre[0].Timeout)
	}
	if pre[0].PluginName != "test-plugin" {
		t.Errorf("PluginName = %q, want %q", pre[0].PluginName, "test-plugin")
	}
	if pre[0].PluginDir != "/plugins/test" {
		t.Errorf("PluginDir = %q, want %q", pre[0].PluginDir, "/plugins/test")
	}
}

func TestParsePluginHooks_DirectFormat(t *testing.T) {
	data := []byte(`{
		"PreToolUse": [
			{
				"matcher": "*",
				"hooks": [
					{"type": "command", "command": "echo direct"}
				]
			}
		]
	}`)

	hooks, _, _, err := parsePluginHooksDiag(data, "/plugins/test", "test-plugin")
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
	if pre[0].Matcher != "*" {
		t.Errorf("Matcher = %q, want %q", pre[0].Matcher, "*")
	}
	if pre[0].Command != "echo direct" {
		t.Errorf("Command = %q, want %q", pre[0].Command, "echo direct")
	}
}

func TestParsePluginHooks_ExpandsPluginRoot(t *testing.T) {
	data := []byte(`{
		"PreToolUse": [
			{
				"matcher": "*",
				"hooks": [
					{"type": "command", "command": "${CLAUDE_PLUGIN_ROOT}/bin/check"}
				]
			}
		]
	}`)

	hooks, _, _, err := parsePluginHooksDiag(data, "/my/plugin", "test-plugin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	pre := hooks[HookPreToolUse]
	if len(pre) != 1 {
		t.Fatalf("got %d hooks, want 1", len(pre))
	}
	if pre[0].Command != "/my/plugin/bin/check" {
		t.Errorf("Command = %q, want %q", pre[0].Command, "/my/plugin/bin/check")
	}
}

func TestParsePluginHooks_PromptType(t *testing.T) {
	data := []byte(`{
		"PostToolUse": [
			{
				"matcher": "*",
				"hooks": [
					{"type": "prompt", "prompt": "Review $TOOL_RESULT for issues"}
				]
			}
		]
	}`)

	hooks, _, _, err := parsePluginHooksDiag(data, "/plugins/test", "test-plugin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	post := hooks[HookPostToolUse]
	if len(post) != 1 {
		t.Fatalf("got %d hooks, want 1", len(post))
	}
	if post[0].Type != "prompt" {
		t.Errorf("Type = %q, want %q", post[0].Type, "prompt")
	}
	if post[0].Prompt != "Review $TOOL_RESULT for issues" {
		t.Errorf("Prompt = %q", post[0].Prompt)
	}
}

func TestParsePluginHooks_DefaultTimeouts(t *testing.T) {
	data := []byte(`{
		"PreToolUse": [
			{
				"matcher": "*",
				"hooks": [
					{"type": "command", "command": "echo cmd"},
					{"type": "prompt", "prompt": "check this"}
				]
			}
		]
	}`)

	hooks, _, _, err := parsePluginHooksDiag(data, "/plugins/test", "test-plugin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	pre := hooks[HookPreToolUse]
	if len(pre) != 2 {
		t.Fatalf("got %d hooks, want 2", len(pre))
	}
	// Command default: 60s
	if pre[0].Timeout != 60 {
		t.Errorf("command timeout = %d, want 60", pre[0].Timeout)
	}
	// Prompt default: 30s
	if pre[1].Timeout != 30 {
		t.Errorf("prompt timeout = %d, want 30", pre[1].Timeout)
	}
}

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

// --- Phase 1: Characterization tests (lock current parser behavior) ---

// TestParsePluginHooks_FieldsNowCaptured documents that args/shell and other Claude
// handler fields are captured by the parser (Task 2 behavior flip from the original
// characterization test that asserted they were dropped).
func TestParsePluginHooks_FieldsNowCaptured(t *testing.T) {
	data := []byte(`{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"echo x","args":["a"],"shell":"bash"}]}]}`)
	hooks, _, _, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	h := hooks[HookPreToolUse][0]
	if h.Command != "echo x" {
		t.Fatalf("command parse drifted: %+v", h)
	}
	// Task 2: args and shell are now captured.
	if len(h.Args) != 1 || h.Args[0] != "a" {
		t.Fatalf("args not captured: %+v", h)
	}
	if h.Shell != "bash" {
		t.Fatalf("shell not captured: %+v", h)
	}
}

func TestParsePluginHooks_CapturesArgsShellAndMetadata(t *testing.T) {
	data := []byte(`{"PreToolUse":[{"matcher":"Bash","hooks":[
		{"type":"command","command":"x","args":["-c","y"],"shell":"bash","if":"Bash(rm *)","statusMessage":"checking","async":true,"asyncRewake":true}
	]}]}`)
	hooks, _, _, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	h := hooks[HookPreToolUse][0]
	if len(h.Args) != 2 || h.Args[0] != "-c" {
		t.Fatalf("args: %+v", h)
	}
	if h.Shell != "bash" || h.If != "Bash(rm *)" || h.StatusMessage != "checking" {
		t.Fatalf("fields: %+v", h)
	}
	if !h.Async || !h.AsyncRewake {
		t.Fatalf("async flags: %+v", h)
	}
	if h.Event != HookPreToolUse || h.GroupIndex != 0 || h.HandlerIndex != 0 {
		t.Fatalf("metadata: %+v", h)
	}
}

// TestParsePluginHooks_UnknownFieldsCapturedFromRaw verifies that unrecognized
// handler keys are recovered from the RAW handler JSON. encoding/json drops
// unknown keys when decoding into hookSpec, so the capture must read the original
// bytes, not a re-marshaled hookSpec (Fix 1).
func TestParsePluginHooks_UnknownFieldsCapturedFromRaw(t *testing.T) {
	data := []byte(`{"PreToolUse":[{"matcher":"*","hooks":[
		{"type":"command","command":"x","futureField":1,"url":"http://example","headers":{"k":"v"}}
	]}]}`)
	hooks, _, _, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	h := hooks[HookPreToolUse][0]
	want := map[string]bool{"futureField": true, "url": true, "headers": true}
	if len(h.UnknownFields) != len(want) {
		t.Fatalf("UnknownFields = %v, want exactly keys %v", h.UnknownFields, want)
	}
	for k := range want {
		if _, ok := h.UnknownFields[k]; !ok {
			t.Errorf("UnknownFields missing key %q; got %v", k, h.UnknownFields)
		}
	}
}

// TestParsePluginHooks_NoUnknownFieldsWhenClean verifies a handler using only
// known fields produces an empty UnknownFields (Fix 1).
func TestParsePluginHooks_NoUnknownFieldsWhenClean(t *testing.T) {
	data := []byte(`{"PreToolUse":[{"matcher":"*","hooks":[
		{"type":"command","command":"x","args":["-c","y"],"shell":"bash","timeout":10}
	]}]}`)
	hooks, _, _, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	h := hooks[HookPreToolUse][0]
	if len(h.UnknownFields) != 0 {
		t.Fatalf("clean handler UnknownFields = %v, want empty", h.UnknownFields)
	}
}

// TestParsePluginHooks_UnknownFieldsCaseInsensitiveKnownKeys verifies that a known
// handler key spelled with different casing (e.g. "Command", "TYPE") is NOT recorded
// in UnknownFields. encoding/json matches struct fields case-insensitively, so such
// a key populates the typed spec; the known-key membership check must fold case to
// match, or it would misreport a consumed key as unknown. A genuinely-unknown key is
// still captured (Fix 3).
func TestParsePluginHooks_UnknownFieldsCaseInsensitiveKnownKeys(t *testing.T) {
	data := []byte(`{"PreToolUse":[{"matcher":"*","hooks":[
		{"TYPE":"command","Command":"ls","futureField":1}
	]}]}`)
	hooks, _, _, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	h := hooks[HookPreToolUse][0]
	// The case-variant known keys populated their typed fields...
	if h.Type != "command" {
		t.Errorf("Type = %q, want %q (case-insensitive json match)", h.Type, "command")
	}
	if h.Command != "ls" {
		t.Errorf("Command = %q, want %q (case-insensitive json match)", h.Command, "ls")
	}
	// ...so they must NOT be reported as unknown; only the genuinely-unknown key is.
	if _, ok := h.UnknownFields["TYPE"]; ok {
		t.Errorf("known key \"TYPE\" (case variant) must not be in UnknownFields; got %v", h.UnknownFields)
	}
	if _, ok := h.UnknownFields["Command"]; ok {
		t.Errorf("known key \"Command\" (case variant) must not be in UnknownFields; got %v", h.UnknownFields)
	}
	if _, ok := h.UnknownFields["futureField"]; !ok {
		t.Errorf("genuinely-unknown key futureField must still be captured; got %v", h.UnknownFields)
	}
	if len(h.UnknownFields) != 1 {
		t.Fatalf("UnknownFields = %v, want exactly {futureField}", h.UnknownFields)
	}
}

// TestParsePluginHooks_UnknownFieldsCapturedFromFile verifies that the raw-bytes
// capture path also works when hooks are loaded from a wrapper-format file (the
// most common real-world layout), not just inline direct format (Fix 1).
func TestParsePluginHooks_UnknownFieldsWrapperFormat(t *testing.T) {
	data := []byte(`{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[
		{"type":"command","command":"x","futureField":1}
	]}]}}`)
	hooks, _, _, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	h := hooks[HookPreToolUse][0]
	if _, ok := h.UnknownFields["futureField"]; !ok {
		t.Fatalf("wrapper-format UnknownFields missing futureField; got %v", h.UnknownFields)
	}
}

// TestParsePluginHooks_ExpandsPluginRootInArgs verifies that ${CLAUDE_PLUGIN_ROOT}
// and ${PLUGIN_ROOT} are expanded in each Args element, matching the Command/Prompt
// substitution. Exec form has no shell, so without this the placeholder would reach
// the program literally despite the docs promising expansion (Fix 2).
func TestParsePluginHooks_ExpandsPluginRootInArgs(t *testing.T) {
	data := []byte(`{"PreToolUse":[{"matcher":"*","hooks":[
		{"type":"command","command":"check","args":["--data","${CLAUDE_PLUGIN_ROOT}/d","--alt","${PLUGIN_ROOT}/e"]}
	]}]}`)
	hooks, _, _, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	h := hooks[HookPreToolUse][0]
	if len(h.Args) != 4 {
		t.Fatalf("args length = %d, want 4: %v", len(h.Args), h.Args)
	}
	if h.Args[1] != "/p/d" {
		t.Errorf("Args[1] = %q, want %q", h.Args[1], "/p/d")
	}
	if h.Args[3] != "/p/e" {
		t.Errorf("Args[3] = %q, want %q", h.Args[3], "/p/e")
	}
	// Non-placeholder args pass through unchanged.
	if h.Args[0] != "--data" || h.Args[2] != "--alt" {
		t.Errorf("literal args mangled: %v", h.Args)
	}
}

// TestParsePluginHooks_DirectFormatIgnoresSchemaMeta verifies that a direct-format
// file with a "$schema" meta key (and other $-prefixed keys) is not classified as
// an unknown event, while real events still parse (Fix 6).
func TestParsePluginHooks_DirectFormatIgnoresSchemaMeta(t *testing.T) {
	data := []byte(`{
		"$schema": "https://example.com/hooks.schema.json",
		"$comment": "ignore me",
		"description": "my hooks",
		"PreToolUse": [{"matcher":"*","hooks":[{"type":"command","command":"x"}]}]
	}`)
	hooks, unsupported, unknown, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 0 {
		t.Fatalf("meta keys must not be unknown events; got unknown=%v", unknown)
	}
	if len(unsupported) != 0 {
		t.Fatalf("unexpected unsupported=%v", unsupported)
	}
	if len(hooks[HookPreToolUse]) != 1 {
		t.Fatalf("real event did not parse: %v", hooks)
	}
}

// TestParsePluginHooks_WrapperFormatIgnoresSchemaMeta verifies that a wrapper-format
// file with a "$schema" (and other meta) key INSIDE the hooks object is not
// classified as an unknown event, while real events still parse. The meta-key skip
// must run over the wrapper branch's event map too, not only the direct-format
// branch (Fix 2).
func TestParsePluginHooks_WrapperFormatIgnoresSchemaMeta(t *testing.T) {
	data := []byte(`{
		"hooks": {
			"$schema": "https://example.com/hooks.schema.json",
			"$comment": "ignore me",
			"description": "my hooks",
			"PreToolUse": [{"matcher":"*","hooks":[{"type":"command","command":"x"}]}]
		}
	}`)
	hooks, unsupported, unknown, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 0 {
		t.Fatalf("meta keys inside the hooks wrapper must not be unknown events; got unknown=%v", unknown)
	}
	if len(unsupported) != 0 {
		t.Fatalf("unexpected unsupported=%v", unsupported)
	}
	if len(hooks[HookPreToolUse]) != 1 {
		t.Fatalf("real event did not parse: %v", hooks)
	}
}

func TestParsePluginHooks_RecognizedButUnsupportedEvent(t *testing.T) {
	data := []byte(`{"WorktreeCreate":[{"matcher":"*","hooks":[{"type":"command","command":"x"}]}],
		"TotallyBogusEvent":[{"hooks":[{"type":"command","command":"y"}]}]}`)
	hooks, unsupported, unknown, err := parsePluginHooksDiag(data, "/p", "n")
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 0 {
		t.Fatalf("no supported events expected: %v", hooks)
	}
	if !unsupported[HookEvent("WorktreeCreate")] {
		t.Fatal("WorktreeCreate should be recognized-but-unsupported")
	}
	if !unknown["TotallyBogusEvent"] {
		t.Fatal("bogus event should be unknown")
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

func TestParsePluginHooks_DirectoryAddedIsReservedNotUnknown(t *testing.T) {
	data := []byte(`{"hooks":{"DirectoryAdded":[{"hooks":[{"type":"command","command":"true"}]}]}}`)
	hooks, unsupported, unknown, err := parsePluginHooksDiag(data, "/p", "p")
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 0 {
		t.Errorf("hooks = %v, want none", hooks)
	}
	if !unsupported["DirectoryAdded"] {
		t.Errorf("unsupported = %v, want DirectoryAdded", unsupported)
	}
	if unknown["DirectoryAdded"] {
		t.Errorf("unknown = %v, want none", unknown)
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

// A hooks file whose event groups or handlers have the wrong shape fails as a
// whole and returns no partial hooks or diagnostics.
func TestParsePluginHooks_WrongShapeReturnsNothing(t *testing.T) {
	for _, data := range []string{
		`{"PreToolUse":{}}`,
		`{"PreToolUse":[{"hooks":[1]}]}`,
	} {
		hooks, unsupported, unknown, err := parsePluginHooksDiag([]byte(data), "/p", "n")
		if err == nil || hooks != nil || unsupported != nil || unknown != nil {
			t.Fatalf("parsePluginHooksDiag(%s) = hooks:%v unsupported:%v unknown:%v err:%v, want only an error", data, hooks, unsupported, unknown, err)
		}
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
