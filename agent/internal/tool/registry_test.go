package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/llm"
)

func TestWithIntentParameter_AdvertisesIntentPropertyWithDescription(t *testing.T) {
	td := WithIntentParameter(llm.ToolDefinition{Name: "demo"})
	props, _ := td.Parameters["properties"].(map[string]any)
	if props == nil {
		t.Fatalf("intent injection produced no properties: %#v", td.Parameters)
	}
	intent, _ := props["intent"].(map[string]any)
	if intent == nil {
		t.Fatalf("intent property missing: %#v", props)
	}
	desc, _ := intent["description"].(string)
	if desc == "" {
		t.Fatalf("intent property has no description: %#v", intent)
	}
}

func TestWithIntentParameter_LeavesRequiredUntouched(t *testing.T) {
	// WithIntentParameter adds the intent PROPERTY only. The registry
	// compiles its dispatch-validation schema from this form (Register calls
	// it before compileSchema), so a required intent here would fail every
	// model call that omits the rationale at dispatch — and the retry
	// breaker would then park repeated legacy-shaped calls. Requiredness is
	// the advertise edge's job (WithIntentParameterRequired below).
	td := WithIntentParameter(llm.ToolDefinition{
		Name:       "demo",
		Parameters: map[string]any{"type": "object", "required": []string{"file_path"}},
	})
	if got := td.Parameters["required"]; !reflect.DeepEqual(got, []string{"file_path"}) {
		t.Fatalf("required = %#v, want the list unchanged: [file_path]", got)
	}
}

func TestWithIntentParameterRequired_MarksIntentRequired(t *testing.T) {
	// The wire schema carries the mandate, not just prose: an optional-looking
	// rationale gets dropped by models exactly where the hub's row grammar
	// wants it most (plain file reads). WithIntentParameterRequired lists
	// intent in required on the ADVERTISE edge only — the registry's
	// validation schema keeps the property-optional form — and the required
	// list's element type is preserved so callers handing back []any keep
	// receiving []any.
	cases := []struct {
		name string
		def  llm.ToolDefinition
		want any
	}{
		{"string slice", llm.ToolDefinition{Name: "demo", Parameters: map[string]any{"type": "object", "required": []string{"file_path"}}}, []string{"file_path", "intent"}},
		{"any slice", llm.ToolDefinition{Name: "demo", Parameters: map[string]any{"type": "object", "required": []any{"pattern"}}}, []any{"pattern", "intent"}},
		{"absent", llm.ToolDefinition{Name: "demo"}, []string{"intent"}},
		{"already listed", llm.ToolDefinition{Name: "demo", Parameters: map[string]any{"type": "object", "required": []string{"intent", "file_path"}}}, []string{"intent", "file_path"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := WithIntentParameterRequired(tc.def).Parameters["required"]
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("required = %#v, want %#v", got, tc.want)
			}
		})
	}
	// Self-contained: applied to a bare definition it also injects the
	// intent PROPERTY, because the advertise edges call it without the
	// property-only pass (rebuildToolDefsCache's final loop is the only
	// place profile tools gain the property at all).
	wire := WithIntentParameterRequired(llm.ToolDefinition{Name: "demo"})
	props, _ := wire.Parameters["properties"].(map[string]any)
	if _, ok := props["intent"]; !ok {
		t.Fatalf("bare definition did not gain the intent property: %#v", wire.Parameters)
	}
}

func TestToolRegistryRequiresOutputRecoveryUsesRegisteredGenericLimits(t *testing.T) {
	reg := NewRegistry()
	register := func(name string, limit schema.ToolOutputLimit) {
		t.Helper()
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{Name: name, Description: "test tool"},
			Limit:      limit,
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return "ok", nil
			},
		}); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	register("limited_chars", schema.ToolOutputLimit{MaxChars: 7})
	register("limited_lines", schema.ToolOutputLimit{MaxChars: -1, MaxLines: 2})
	register("unlimited_control", schema.ToolOutputLimit{MaxChars: -1})
	register("read_transcript", schema.ToolOutputLimit{MaxChars: 1})

	for _, tc := range []struct {
		name  string
		names []string
		want  bool
	}{
		{name: "character limited", names: []string{"limited_chars"}, want: true},
		{name: "line limited", names: []string{"limited_lines"}, want: true},
		{name: "unlimited", names: []string{"unlimited_control"}},
		{name: "unknown", names: []string{"not_registered"}},
		{name: "reader itself", names: []string{"read_transcript"}},
		{name: "already present beside limited", names: []string{"read_transcript", "limited_chars"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reg.RequiresOutputRecovery(tc.names); got != tc.want {
				t.Fatalf("RequiresOutputRecovery(%v) = %v, want %v", tc.names, got, tc.want)
			}
		})
	}
}

func TestToolRegistry_ToolStateResult_CarriesStateAsSideChannel(t *testing.T) {
	r := NewRegistry()
	mustRegister(t, r, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "snap"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			_ = args
			return StateResult{
				Output: "terse summary for LLM",
				State: []map[string]any{
					{"id": 1, "description": "first", "status": "done"},
					{"id": 2, "description": "second", "status": "open"},
				},
			}, nil
		},
	})
	res := r.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "snap",
		Arguments: json.RawMessage(`{}`),
	})
	if res.IsError {
		t.Fatalf("unexpected error: %q", res.Output)
	}
	if res.Output != "terse summary for LLM" {
		t.Errorf("Output: got %q, want %q", res.Output, "terse summary for LLM")
	}
	if len(res.ToolState) == 0 {
		t.Fatalf("expected ToolState to be populated")
	}
	var parsed []map[string]any
	if err := json.Unmarshal(res.ToolState, &parsed); err != nil {
		t.Fatalf("ToolState not valid JSON: %v", err)
	}
	if len(parsed) != 2 {
		t.Fatalf("expected 2 state entries, got %d", len(parsed))
	}
	if parsed[0]["description"] != "first" {
		t.Errorf("first entry description: got %v, want first", parsed[0]["description"])
	}
}

// A State snapshot that cannot be marshaled is dropped with a warning: the
// model still gets the tool's output and the call is not turned into an error.
func TestToolRegistry_ToolStateResult_UnmarshalableStateKeepsOutputAndWarns(t *testing.T) {
	var logged bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	r := NewRegistry()
	mustRegister(t, r, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "state_bad"},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return StateResult{Output: "ok", State: make(chan int)}, nil
		},
	})
	logged.Reset() // registering a tool without a description logs a warning of its own
	res := r.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "state_bad",
		Arguments: json.RawMessage(`{}`),
	})
	if res.IsError || res.Output != "ok" {
		t.Fatalf("result = {IsError: %v, Output: %q}, want the tool output untouched", res.IsError, res.Output)
	}
	if len(res.ToolState) != 0 {
		t.Fatalf("ToolState = %q, want none for a state that cannot be marshaled", res.ToolState)
	}
	if !strings.Contains(logged.String(), "level=WARN") || !strings.Contains(logged.String(), "tool=state_bad") {
		t.Fatalf("dropped state was not reported; log: %q", logged.String())
	}
}

// A model that sends `null` for a tool that takes no arguments runs the tool
// with an empty argument map.
func TestToolRegistry_NullArgumentsRunToolWithEmptyArguments(t *testing.T) {
	r := NewRegistry()
	var got map[string]any
	mustRegister(t, r, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "no_args"},
		Exec: func(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			got = args
			return "done", nil
		},
	})
	res := r.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "no_args",
		Arguments: json.RawMessage(`null`),
	})
	if res.IsError || res.Output != "done" {
		t.Fatalf("result = {IsError: %v, Output: %q}", res.IsError, res.Output)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("tool received arguments %#v, want an empty non-nil map", got)
	}
}

func TestToolRegistry_AddsAndStripsUniversalIntent(t *testing.T) {
	r := NewRegistry()
	var gotArgs map[string]any
	mustRegister(t, r, RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "echo",
			Description: "echo args",
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"value": map[string]any{"type": "string"},
				},
				"required": []string{"value"},
			},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			gotArgs = args
			return "ok", nil
		},
	})
	defs := r.Definitions()
	props, _ := defs[0].Parameters["properties"].(map[string]any)
	if _, ok := props["intent"]; !ok {
		t.Fatal("registered schema missing universal intent")
	}
	res := r.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "echo",
		Arguments: json.RawMessage(`{"value":"x","intent":"checking behavior"}`),
	})
	if res.IsError {
		t.Fatalf("unexpected error: %q", res.Output)
	}
	if _, ok := gotArgs["intent"]; ok {
		t.Fatalf("intent should be stripped before non-read_file execution: %#v", gotArgs)
	}
}

func TestToolRegistry_OmitIntentLeavesSchemaStrict(t *testing.T) {
	r := NewRegistry()
	mustRegister(t, r, RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "result",
			Description: "report a result",
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"message": map[string]any{"type": "string"},
				},
				"required": []string{"message"},
			},
		},
		OmitIntent: true,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			_ = args
			return "ok", nil
		},
	})
	defs := r.Definitions()
	props, _ := defs[0].Parameters["properties"].(map[string]any)
	if _, ok := props["intent"]; ok {
		t.Fatalf("schema should omit intent: %#v", props["intent"])
	}
	res := r.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "result",
		Arguments: json.RawMessage(`{"message":"done","intent":"final_result"}`),
	})
	if !res.IsError {
		t.Fatalf("intent should be rejected by strict schema, got: %q", res.Output)
	}
	if !strings.Contains(res.Output, "additionalProperties") || !strings.Contains(res.Output, "intent") {
		t.Fatalf("expected intent schema error, got: %s", res.Output)
	}
}

// Definitions feeds the provider's tool list and the system prompt's
// "Currently callable tools", so its order has to be stable across calls.
func TestToolRegistry_DefinitionsOrderIsStable(t *testing.T) {
	r := NewRegistry()
	want := []string{"compact_context", "echo", "list_dir", "notes_agent_set", "update_goal", "urls_add"}
	// Register in reverse order: the expectation below is sorted, so this pins
	// sort-by-name rather than the registration sequence.
	register := slices.Clone(want)
	slices.Reverse(register)
	for _, name := range register {
		if err := r.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        name,
				Description: "a tool",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return "ok", nil
			},
		}); err != nil {
			t.Fatalf("Register(%s): %v", name, err)
		}
	}
	// Ranging a map re-randomizes per call. Five calls is enough: a single
	// unsorted call already fails with probability 719/720, so five passes
	// would need (1/720)^5 by chance.
	for range 5 {
		got := make([]string, 0, len(want))
		for _, d := range r.Definitions() {
			got = append(got, d.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("Definitions order = %v, want stable sorted %v", got, want)
		}
	}
}

func TestToolRegistry_CloneCopiesToolsWithoutSharingMap(t *testing.T) {
	r := NewRegistry()
	strict := true
	mustRegister(t, r, RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "echo",
			Description: "echo args",
			Strict:      &strict,
			Parameters: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"value":      map[string]any{"type": "string"},
					"agent_type": map[string]any{"type": "string", "description": "agent kind"},
				},
			},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			return args["value"], nil
		},
	})

	clone := r.Clone()
	orig := r.Get("echo")
	copied := clone.Get("echo")
	if orig == nil || copied == nil {
		t.Fatal("clone missing registered tool")
	}
	if orig.Schema == nil || copied.Schema == nil || orig.Schema != copied.Schema {
		t.Fatal("clone should preserve compiled schema pointer")
	}
	origProps := orig.Definition.Parameters["properties"].(map[string]any)
	cloneProps := copied.Definition.Parameters["properties"].(map[string]any)
	cloneProps["clone_only"] = map[string]any{"type": "boolean"}
	if _, ok := origProps["clone_only"]; ok {
		t.Fatal("clone top-level properties mutation changed original")
	}
	origProps["original_only"] = map[string]any{"type": "boolean"}
	if _, ok := cloneProps["original_only"]; ok {
		t.Fatal("original top-level properties mutation changed clone")
	}
	origAgentType := origProps["agent_type"].(map[string]any)
	cloneAgentType := cloneProps["agent_type"].(map[string]any)
	cloneAgentType["description"] = "changed by clone"
	if got := origAgentType["description"]; got != "agent kind" {
		t.Fatalf("clone nested properties mutation changed original: description = %v", got)
	}
	*copied.Definition.Strict = false
	if !*orig.Definition.Strict {
		t.Fatal("clone Strict mutation changed original")
	}
	clone.Remove("echo")
	if clone.Get("echo") != nil {
		t.Fatal("clone Remove did not update clone")
	}
	if r.Get("echo") == nil {
		t.Fatal("clone Remove mutated original registry")
	}
}

func TestToolRegistry_ExecError_IsReturnedToModel(t *testing.T) {
	r := NewRegistry()
	mustRegister(t, r, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "t"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			_ = args
			return "", context.DeadlineExceeded
		},
	})
	res := r.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "t",
		Arguments: json.RawMessage(`{}`),
	})
	if !res.IsError {
		t.Fatalf("expected error")
	}
	// The executor returned context.DeadlineExceeded; its error text must flow
	// through to the model so the model knows what went wrong.
	if !strings.Contains(res.Output, "deadline") {
		t.Fatalf("expected error output to contain %q (from context.DeadlineExceeded), got: %q", "deadline", res.Output)
	}
}

// mustRegister registers the tool or fails the test with the
// package-standard Register fatal.
func mustRegister(t *testing.T, r *Registry, tool RegisteredTool) {
	t.Helper()
	if err := r.Register(tool); err != nil {
		t.Fatalf("Register: %v", err)
	}
}

func registerResultTool(t *testing.T, reg *Registry, result any, limit schema.ToolOutputLimit) {
	t.Helper()
	mustRegister(t, reg, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "t"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return result, nil
		},
		Limit: limit,
	})
}

func executeTestTool(t *testing.T, reg *Registry) ExecResult {
	t.Helper()
	got := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "t",
		Arguments: json.RawMessage(`{}`),
	})
	if got.IsError {
		t.Fatalf("unexpected error: %q", got.Output)
	}
	return got
}

func TestToolRegistry_TruncatedTextResultKeepsModelSource(t *testing.T) {
	reg := NewRegistry()
	large := strings.Repeat("model-facing\n", 3000)
	event := "different event-facing body"
	registerResultTool(t, reg, TextResult{Output: large, FullOutput: event},
		schema.ToolOutputLimit{MaxChars: 100, Strategy: schema.TruncHeadTail})

	got := executeTestTool(t, reg)
	if !got.Truncated {
		t.Fatal("expected Truncated")
	}
	if got.RecoverableOutput != large {
		t.Fatal("recoverable bytes changed")
	}
	if got.FullOutput != event {
		t.Fatal("event-facing output changed")
	}
}

func TestToolRegistry_TruncatedResultsKeepRecoverableSource(t *testing.T) {
	tests := []struct {
		name            string
		model           string
		limit           schema.ToolOutputLimit
		wantMarker      string
		plain           bool
		wantContains    []string
		wantNotContains []string
		maxOutputChars  int
	}{
		{
			name:       "head-tail characters",
			model:      "0123456789abcdef",
			limit:      schema.ToolOutputLimit{MaxChars: 10, Strategy: schema.TruncHeadTail},
			wantMarker: "[Output truncated: 6 characters removed from the middle.]",
		},
		{
			name:       "tail characters",
			model:      "0123456789abcdef",
			limit:      schema.ToolOutputLimit{MaxChars: 10, Strategy: schema.TruncTail},
			wantMarker: "[Output truncated: 6 characters removed from the beginning.]",
		},
		{
			name:       "head count",
			model:      "l0\nl1\nl2\nl3\nl4\nl5",
			limit:      schema.ToolOutputLimit{MaxChars: 1000, MaxLines: 2, Strategy: schema.TruncHeadCount},
			wantMarker: "[6 total lines; showing first 2; 4 lines omitted]",
		},
		{
			name:       "head count character cap",
			model:      strings.Repeat("x", 100),
			limit:      schema.ToolOutputLimit{MaxChars: 80, MaxLines: 10, Strategy: schema.TruncHeadCount},
			wantMarker: "[Output truncated: 77 characters removed from the end.]",
		},
		{
			name:       "lines",
			model:      "l0\nl1\nl2\nl3\nl4\nl5\nl6\nl7",
			limit:      schema.ToolOutputLimit{MaxChars: 1000, MaxLines: 4, Strategy: schema.TruncHeadTail},
			wantMarker: "[... 4 lines omitted ...]",
		},
		{
			name:           "plain tail characters keep full output and bound",
			model:          strings.Repeat("x", 2000),
			limit:          schema.ToolOutputLimit{MaxChars: 200, Strategy: schema.TruncTail},
			wantMarker:     "[Output truncated: 1800 characters removed from the beginning.]",
			plain:          true,
			maxOutputChars: 400,
		},
		{
			name:            "head-tail lines keep both ends",
			model:           "l0\nl1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9",
			limit:           schema.ToolOutputLimit{MaxChars: 10_000, MaxLines: 4, Strategy: schema.TruncHeadTail},
			wantMarker:      "[... 6 lines omitted ...]",
			plain:           true,
			wantContains:    []string{"l0", "l1", "l8", "l9"},
			wantNotContains: []string{"l2", "l7"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := NewRegistry()
			result := any(tt.model)
			wantFullOutput := tt.model
			if !tt.plain {
				wantFullOutput = "event-facing " + tt.name
				result = TextResult{Output: tt.model, FullOutput: wantFullOutput}
			}
			registerResultTool(t, reg, result, tt.limit)

			got := executeTestTool(t, reg)
			if !got.Truncated {
				t.Fatal("expected Truncated")
			}
			if got.Output == tt.model {
				t.Fatal("model-facing output was not truncated")
			}
			if got.RecoverableOutput != tt.model {
				t.Fatalf("RecoverableOutput changed: got %q, want %q", got.RecoverableOutput, tt.model)
			}
			if got.FullOutput != wantFullOutput {
				t.Fatalf("FullOutput = %q, want %q", got.FullOutput, wantFullOutput)
			}
			if !strings.Contains(got.Output, tt.wantMarker) {
				t.Fatalf("Output missing neutral count marker %q: %q", tt.wantMarker, got.Output)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(got.Output, want) {
					t.Fatalf("Output missing %q: %q", want, got.Output)
				}
			}
			for _, forbidden := range tt.wantNotContains {
				if strings.Contains(got.Output, forbidden) {
					t.Fatalf("Output contains omitted content %q: %q", forbidden, got.Output)
				}
			}
			if tt.maxOutputChars > 0 && len(got.Output) > tt.maxOutputChars {
				t.Fatalf("Output length = %d, want at most %d: %q", len(got.Output), tt.maxOutputChars, got.Output)
			}
			lowerOutput := strings.ToLower(got.Output)
			for _, forbidden := range []string{"event stream", "re-run", "rerun", "narrow", "target"} {
				if strings.Contains(lowerOutput, forbidden) {
					t.Fatalf("Output contains forbidden recovery recommendation %q: %q", forbidden, got.Output)
				}
			}
		})
	}
}

// TestToolRegistry_SearchTruncationMarkersAreNotes pins the registry's
// head-count markers to the search-result shape: a note after a blank line
// (agent/searchresult), so compaction counts the shown entries, never a
// marker, as a hit.
func TestToolRegistry_SearchTruncationMarkersAreNotes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		model string
		limit schema.ToolOutputLimit
		want  int
	}{
		{"line cap", "a\nb\nc\nd", schema.ToolOutputLimit{MaxChars: 1000, MaxLines: 2, Strategy: schema.TruncHeadCount}, 2},
		{"character cap", "aaaa\nbbbb\ncccc\ndddd" + strings.Repeat("e", 100), schema.ToolOutputLimit{MaxChars: 80, MaxLines: 10, Strategy: schema.TruncHeadCount}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry()
			registerResultTool(t, reg, TextResult{Output: tc.model}, tc.limit)
			got := executeTestTool(t, reg)
			if !got.Truncated {
				t.Fatal("expected Truncated")
			}
			if n := searchresult.EntryCount(got.Output); n != tc.want {
				t.Fatalf("EntryCount(%q) = %d, want %d", got.Output, n, tc.want)
			}
		})
	}
}

// TestToolRegistry_IsTruncatedOutput pins the text predicate doctor's
// transcript health uses to the output each truncation strategy really emits
// through a Registry dispatch. Plain text is not counted, including
// apply_patch's own compacted-diff note, which is not a registry limit.
func TestToolRegistry_IsTruncatedOutput(t *testing.T) {
	cases := []struct {
		name  string
		limit schema.ToolOutputLimit
	}{
		{"tail_chars", schema.ToolOutputLimit{MaxChars: 200, Strategy: schema.TruncTail}},
		{"head_tail_chars", schema.ToolOutputLimit{MaxChars: 200, Strategy: schema.TruncHeadTail}},
		{"head_tail_lines", schema.ToolOutputLimit{MaxChars: 100_000, MaxLines: 10, Strategy: schema.TruncHeadTail}},
		{"head_count_lines", schema.ToolOutputLimit{MaxChars: 20_000, MaxLines: 10, Strategy: schema.TruncHeadCount}},
		{"head_count_chars", schema.ToolOutputLimit{MaxChars: 200, MaxLines: 20, Strategy: schema.TruncHeadCount}},
	}
	body := strings.Repeat("body\n", 400)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry()
			registerResultTool(t, reg, TextResult{Output: body}, tc.limit)
			got := executeTestTool(t, reg)
			if !got.Truncated {
				t.Fatal("expected Truncated")
			}
			if !IsTruncatedOutput(got.Output) {
				t.Fatalf("IsTruncatedOutput(%q) = false, want true", got.Output)
			}
		})
	}

	for _, plain := range []string{"", "file contents\n", "  ... 3 more lines omitted\n", "narrow the pattern to see the rest"} {
		if IsTruncatedOutput(plain) {
			t.Errorf("IsTruncatedOutput(%q) = true, want false", plain)
		}
	}
	if !IsTruncatedOutput("[WARNING: Tool output was truncated. First 100 characters were removed.]") {
		t.Error("legacy truncation wording is not recognized")
	}
}

func TestToolRegistry_TruncatedMarkerCollisionsStillReportLimiting(t *testing.T) {
	tests := []struct {
		name  string
		model string
		limit schema.ToolOutputLimit
	}{
		{
			name:  "tail",
			model: "[Output truncated: 63 characters removed from the beginning.]\n\nZ",
			limit: schema.ToolOutputLimit{MaxChars: 1, Strategy: schema.TruncTail},
		},
		{
			name:  "head-tail",
			model: "A\n\n[Output truncated: 62 characters removed from the middle.]\n\nZ",
			limit: schema.ToolOutputLimit{MaxChars: 2, Strategy: schema.TruncHeadTail},
		},
		{
			name:  "lines",
			model: "a\n[... 1 lines omitted ...]\nz",
			limit: schema.ToolOutputLimit{MaxChars: 1000, MaxLines: 2, Strategy: schema.TruncHeadTail},
		},
		{
			name:  "head count",
			model: "a\nb\n\n[4 total lines; showing first 2; 2 lines omitted]",
			limit: schema.ToolOutputLimit{MaxChars: 1000, MaxLines: 2, Strategy: schema.TruncHeadCount},
		},
		{
			name:  "head count secondary cap",
			model: "\n\n[Output truncated: 57 characters removed from the end.]",
			limit: schema.ToolOutputLimit{MaxChars: 55, MaxLines: 3, Strategy: schema.TruncHeadCount},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := NewRegistry()
			registerResultTool(t, reg, TextResult{Output: tt.model, FullOutput: "event-facing body"}, tt.limit)

			got := executeTestTool(t, reg)
			if !got.Truncated {
				t.Fatal("limiter transformed source but Truncated is false")
			}
			if got.Output != tt.model {
				t.Fatalf("fixture is not a marker collision: Output = %q, source = %q", got.Output, tt.model)
			}
			if got.RecoverableOutput != tt.model {
				t.Fatalf("RecoverableOutput changed: got %q, want %q", got.RecoverableOutput, tt.model)
			}
		})
	}
}

func TestToolRegistry_UntruncatedSplitTextResultKeepsModelSource(t *testing.T) {
	reg := NewRegistry()
	model := "model-facing body"
	event := "different event-facing body"
	registerResultTool(t, reg, TextResult{Output: model, FullOutput: event},
		schema.ToolOutputLimit{MaxChars: 100, Strategy: schema.TruncHeadTail})

	got := executeTestTool(t, reg)
	if got.Truncated {
		t.Fatal("intentional TextResult split must not report generic truncation")
	}
	if got.Output != model {
		t.Fatalf("Output = %q, want %q", got.Output, model)
	}
	if got.RecoverableOutput != model {
		t.Fatalf("RecoverableOutput = %q, want %q", got.RecoverableOutput, model)
	}
	if got.FullOutput != event {
		t.Fatalf("FullOutput = %q, want %q", got.FullOutput, event)
	}
}

func TestToolRegistry_TextResultKeepsFullOutput(t *testing.T) {
	reg := NewRegistry()
	registerResultTool(t, reg, TextResult{Output: "short", FullOutput: strings.Repeat("x", 2000)},
		schema.ToolOutputLimit{MaxChars: 10, Strategy: schema.TruncTail})
	res := executeTestTool(t, reg)
	if res.Output != "short" {
		t.Fatalf("Output = %q, want short", res.Output)
	}
	if len(res.FullOutput) != 2000 {
		t.Fatalf("FullOutput length = %d, want 2000", len(res.FullOutput))
	}
}

func TestToolRegistry_TruncationOrder_CharsFirstThenLines(t *testing.T) {
	full := strings.Repeat("0123456789\n", 100) // ~1100 chars, many lines
	reg := NewRegistry()
	registerResultTool(t, reg, full, schema.ToolOutputLimit{MaxChars: 200, MaxLines: 2, Strategy: schema.TruncTail})
	res := executeTestTool(t, reg)
	if !strings.Contains(res.Output, "characters removed from the beginning") {
		t.Fatalf("expected character truncation marker (chars-first), got:\n%s", res.Output)
	}
	if !strings.Contains(res.Output, "lines omitted") {
		t.Fatalf("expected line truncation marker (lines-second), got:\n%s", res.Output)
	}
}

func TestToolRegistry_Remove(t *testing.T) {
	r := NewRegistry()
	_ = r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "foo", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	})
	r.Remove("foo")
	if r.Get("foo") != nil {
		t.Fatal("expected nil after Remove")
	}
}

func TestToolRegistry_Get(t *testing.T) {
	r := NewRegistry()
	_ = r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "bar", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	})
	got := r.Get("bar")
	if got == nil {
		t.Fatal("expected non-nil from Get")
	}
	if got.Definition.Name != "bar" {
		t.Fatalf("got name %q, want bar", got.Definition.Name)
	}
	if r.Get("nonexistent") != nil {
		t.Fatal("expected nil for unknown tool")
	}
}

func TestToolRegistry_Names(t *testing.T) {
	r := NewRegistry()
	_ = r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "alpha", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "", nil
		},
	})
	_ = r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "beta", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "", nil
		},
	})
	names := r.Names()
	if len(names) != 2 {
		t.Fatalf("names count = %d, want 2", len(names))
	}
	// Names should be sorted for determinism
	if names[0] != "alpha" || names[1] != "beta" {
		t.Fatalf("unexpected names: %v", names)
	}
}

func TestToolRegistry_Register_RejectsNonObjectRootSchema(t *testing.T) {
	reg := NewRegistry()
	err := reg.Register(RegisteredTool{
		Definition: llm.ToolDefinition{
			Name: "bad_tool",
			Parameters: map[string]any{
				"type": "string",
			},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	})
	if err == nil {
		t.Fatal("expected error for non-object root schema type")
	}
	if !strings.Contains(err.Error(), "object") {
		t.Fatalf("error should mention 'object': %v", err)
	}
}

func TestToolRegistry_Register_LatestWinsOnNameCollision(t *testing.T) {
	reg := NewRegistry()
	first := RegisteredTool{
		Definition: llm.ToolDefinition{Name: "my_tool", Description: "first"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "first", nil
		},
	}
	second := RegisteredTool{
		Definition: llm.ToolDefinition{Name: "my_tool", Description: "second"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "second", nil
		},
	}
	if err := reg.Register(first); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(second); err != nil {
		t.Fatal(err)
	}
	got := reg.Get("my_tool")
	if got == nil || got.Definition.Description != "second" {
		t.Fatalf("expected latest-wins: got description=%q", got.Definition.Description)
	}
}

func TestTruncateChars_UTF8Aware(t *testing.T) {
	// 5 emoji characters, each 4 bytes in UTF-8: 20 bytes but 5 runes.
	input := "😀😁😂🤣😃"
	if utf8.RuneCountInString(input) != 5 {
		t.Fatal("test setup: expected 5 runes")
	}
	if len(input) != 20 {
		t.Fatal("test setup: expected 20 bytes")
	}

	// Truncate to 3 characters (runes), not 3 bytes.
	result, _ := truncateChars(input, 3, schema.TruncHeadTail)
	// Should contain valid UTF-8 (no broken characters).
	if !utf8.ValidString(result) {
		t.Error("truncated result must be valid UTF-8")
	}
	// The marker separates head and tail. With max=3, head=1, tail=2.
	// So we should see the first emoji and last two emojis, with a marker in between.
	if !strings.Contains(result, "😀") {
		t.Error("expected first emoji in head portion")
	}
	if !strings.Contains(result, "😃") {
		t.Error("expected last emoji in tail portion")
	}

	// schema.TruncTail: keep last 3 characters
	result2, _ := truncateChars(input, 3, schema.TruncTail)
	if !utf8.ValidString(result2) {
		t.Error("schema.TruncTail result must be valid UTF-8")
	}
	if !strings.Contains(result2, "😂🤣😃") {
		t.Error("schema.TruncTail should keep last 3 emojis")
	}
}

func TestToolRegistry_Register_WarnsOnEmptyDescription(t *testing.T) {
	reg := NewRegistry()
	// Capture the process logger the warning rides.
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	err := reg.Register(RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "no_desc_tool",
			Description: "",
			Parameters:  map[string]any{"type": "object"},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("expected registration to succeed, got: %v", err)
	}

	// Tool should still be registered.
	tool := reg.Get("no_desc_tool")
	if tool == nil {
		t.Error("tool should still be registered despite empty description")
	}

	// Should have logged a warning naming the tool.
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "tool=no_desc_tool") {
		t.Errorf("expected warning about empty description, got log: %q", buf.String())
	}
}

func TestCompileSchemaCachedAcrossCalls(t *testing.T) {
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
		},
		"required": []any{"name"},
	}
	s1, err := compileSchema(params)
	if err != nil {
		t.Fatalf("compile first: %v", err)
	}
	// A distinct map with identical content must reuse the cached compilation
	// (same JSON key), so the returned schema is the very same instance.
	s2, err := compileSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
		},
		"required": []any{"name"},
	})
	if err != nil {
		t.Fatalf("compile second: %v", err)
	}
	if s1 != s2 {
		t.Fatal("identical params should return the cached compiled schema")
	}
	// The cached schema validates exactly as a freshly compiled one would.
	if err := s1.Validate(map[string]any{"name": "ok"}); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	if err := s1.Validate(map[string]any{}); err == nil {
		t.Fatal("input missing the required field should fail validation")
	}

	// A different schema must not collide with the cached one.
	other, err := compileSchema(map[string]any{
		"type":       "object",
		"properties": map[string]any{"age": map[string]any{"type": "integer"}},
	})
	if err != nil {
		t.Fatalf("compile other: %v", err)
	}
	if other == s1 {
		t.Fatal("distinct params must not share a cached schema")
	}
}

func TestToolRegistry_Register_RecoversPanicInSchemaCompilation(t *testing.T) {
	// compileSchema wraps the jsonschema library which has multiple panic()
	// sites. A recover() in compileSchema must convert panics to errors so
	// that a malformed MCP or plugin tool schema doesn't crash the process.

	reg := NewRegistry()

	// nil-property-value: the jsonschema library rejects a null property schema
	// during meta-schema validation. Register must propagate the compilation
	// error to the caller — registering a tool with a broken schema silently
	// would let the process serve un-validatable tool calls.
	err := reg.Register(RegisteredTool{
		Definition: llm.ToolDefinition{
			Name: "test_nil_property",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"x": nil},
			},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return nil, nil
		},
	})
	if err == nil {
		t.Error("Register must return a non-nil error for a nil property schema")
	}

	// The remaining inputs must not panic — error returns are acceptable,
	// but a process crash is not.
	nocrash := []struct {
		name   string
		params map[string]any
	}{
		{"empty-map", map[string]any{}},
		{"nested-self-ref", map[string]any{
			"type":       "object",
			"properties": map[string]any{"x": map[string]any{"$ref": "#"}},
		}},
		{"deeply-nested", func() map[string]any {
			inner := map[string]any{"type": "string"}
			for range 50 {
				inner = map[string]any{
					"type":       "object",
					"properties": map[string]any{"x": inner},
				}
			}
			return inner
		}()},
	}
	for _, tc := range nocrash {
		t.Run(tc.name, func(t *testing.T) {
			// This must not panic — error return is acceptable.
			_ = reg.Register(RegisteredTool{
				Definition: llm.ToolDefinition{
					Name:       "test_" + tc.name,
					Parameters: tc.params,
				},
				Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
					return nil, nil
				},
			})
		})
	}
}

func TestRegister_KeepsExecuteThatIsAlreadySet(t *testing.T) {
	var executeCalls, execCalls int
	r := NewRegistry()
	if err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "preset_execute", Description: "x"},
		Execute: func(context.Context, any) (any, error) {
			executeCalls++
			return "direct", nil
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			execCalls++
			return "from-exec", nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	got := r.Get("preset_execute")
	if got == nil {
		t.Fatal("tool not registered")
	}
	out, err := got.Execute(context.Background(), map[string]any{})
	if err != nil || out != "direct" {
		t.Fatalf("Execute = %v, %v, want the preset Execute's result", out, err)
	}
	if executeCalls != 1 || execCalls != 0 {
		t.Fatalf("calls: Execute=%d Exec=%d, want 1 and 0", executeCalls, execCalls)
	}
}

func TestRegister_BridgedExecuteRejectsNonMapArgs(t *testing.T) {
	var execCalls int
	r := NewRegistry()
	if err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "bridge_reject", Description: "x"},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			execCalls++
			return "ok", nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	got := r.Get("bridge_reject")
	if got == nil {
		t.Fatal("tool not registered")
	}
	for _, args := range []any{"not-a-map", nil, []any{"x"}} {
		if _, err := got.Execute(context.Background(), args); err == nil {
			t.Errorf("Execute(%#v) succeeded, want an error for non-map arguments", args)
		}
	}
	if execCalls != 0 {
		t.Fatalf("Exec ran %d times for rejected arguments, want 0", execCalls)
	}
}

func TestRegister_ReusesCompiledSchemaOnReregistration(t *testing.T) {
	// Regression test: registerCoreTools re-registers tools that were already
	// registered by NewRegistry. Previously, each Register call recompiled
	// the schema from scratch. If the jsonschema library panicked transiently
	// (e.g. os.Getwd() failure in a deleted worktree), the re-registration
	// failed even though the first registration succeeded. Register should
	// reuse the already-compiled Schema when re-registering a tool with
	// identical parameters.
	reg := NewRegistry()
	params := map[string]any{
		"type":       "object",
		"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
		"required":   []string{"file_path"},
	}
	noop := func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		return nil, nil
	}

	// First registration compiles the schema.
	if err := reg.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "read_file", Parameters: params},
		Exec:       noop,
	}); err != nil {
		t.Fatalf("first Register: %v", err)
	}

	// Verify schema was compiled.
	reg.mu.RLock()
	first := reg.tools["read_file"]
	reg.mu.RUnlock()
	if first.Schema == nil {
		t.Fatal("expected compiled schema after first registration")
	}

	// Re-register the same tool (as registerCoreTools does) without Schema.
	// Register should reuse the compiled Schema from the first registration.
	if err := reg.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "read_file", Parameters: params},
		Exec:       noop,
	}); err != nil {
		t.Fatalf("second Register: %v", err)
	}

	reg.mu.RLock()
	second := reg.tools["read_file"]
	reg.mu.RUnlock()
	if second.Schema == nil {
		t.Fatal("expected compiled schema after second registration")
	}
	if first.Schema != second.Schema {
		t.Fatal("Register should reuse the compiled schema from the first registration, got a different pointer")
	}
}

// A re-registration that changes the parameters validates against its own
// schema, not the one compiled for the earlier parameters.
func TestRegister_CompilesChangedParametersOnReregistration(t *testing.T) {
	reg := NewRegistry()
	closed := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"message": map[string]any{"type": "string"}},
	}
	noop := func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return nil, nil }
	if err := reg.Register(RegisteredTool{Definition: llm.ToolDefinition{Name: "say", Parameters: closed}, Exec: noop}); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	widened := CloneSchemaMap(closed)
	widened["properties"].(map[string]any)["reason"] = map[string]any{"type": "string"}
	if err := reg.Register(RegisteredTool{Definition: llm.ToolDefinition{Name: "say", Parameters: widened}, Exec: noop}); err != nil {
		t.Fatalf("second Register: %v", err)
	}
	if err := reg.Get("say").Schema.Validate(map[string]any{"message": "hi", "reason": "why"}); err != nil {
		t.Fatalf("the widened parameters do not validate: %v", err)
	}
}

func TestExecuteCall_ImageResult_PopulatesImageFields(t *testing.T) {
	reg := NewRegistry()
	imgData := encodeRasterFixture(t, "png")
	if err := reg.Register(RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:       "read_file",
			Parameters: map[string]any{"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}}, "required": []string{"file_path"}},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return ImageResult{
				Text:      "Image file: photo.png (PNG, 4 bytes)",
				Data:      imgData,
				MediaType: "image/png",
			}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "read_file",
		Arguments: json.RawMessage(`{"file_path": "photo.png"}`),
	})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "Image file: photo.png") {
		t.Fatalf("expected text in output, got: %q", res.Output)
	}
	if !bytes.Equal(res.ImageData, imgData) {
		t.Fatalf("ImageData mismatch: got %v, want %v", res.ImageData, imgData)
	}
	if res.ImageMediaType != "image/png" {
		t.Fatalf("ImageMediaType = %q, want image/png", res.ImageMediaType)
	}
}

func TestDefaultToolLimit_MatchesSpecTable(t *testing.T) {
	type want struct {
		tool     string
		chars    int
		lines    int
		strategy schema.TruncationStrategy
	}
	cases := []want{
		{tool: "read_file", chars: 50_000, lines: 0, strategy: schema.TruncHead},
		{tool: "shell", chars: 6_000, lines: 120, strategy: schema.TruncHeadTail},
		{tool: "grep", chars: 20_000, lines: 200, strategy: schema.TruncHeadCount},
		{tool: "glob", chars: 20_000, lines: 500, strategy: schema.TruncHeadCount},
		{tool: "edit_file", chars: 10_000, lines: 0, strategy: schema.TruncTail},
		{tool: "apply_patch", chars: 10_000, lines: 0, strategy: schema.TruncTail},
		{tool: "write_file", chars: 1_000, lines: 0, strategy: schema.TruncTail},
		{tool: "delegate", chars: 20_000, lines: 0, strategy: schema.TruncHeadTail},
	}
	for _, tc := range cases {
		lim := defaultToolLimit(tc.tool)
		if lim.MaxChars != tc.chars || lim.MaxLines != tc.lines || lim.Strategy != tc.strategy {
			t.Fatalf("%s: got=%+v want MaxChars=%d MaxLines=%d Strategy=%s", tc.tool, lim, tc.chars, tc.lines, tc.strategy)
		}
	}
}

func TestTruncateHeadCount_KeepsFirstEntriesWithSummary(t *testing.T) {
	var lines []string
	for i := range 30 {
		lines = append(lines, fmt.Sprintf("/repo/file-%02d.go", i))
	}
	full := strings.Join(lines, "\n")

	got, _ := truncateHeadCountReason(full, 10, 0)

	// No front-truncation: the first 10 entries must all be present, in order.
	for i := range 10 {
		if !strings.Contains(got, lines[i]) {
			t.Fatalf("expected head entry %q to survive truncation, got:\n%s", lines[i], got)
		}
	}
	// The dropped tail entries must genuinely be gone.
	if strings.Contains(got, lines[29]) {
		t.Fatalf("expected last entry to be dropped, got:\n%s", got)
	}
	// The summary must describe LINES, not matches: context_lines can emit
	// several output lines per real match, so a "matches" count would be false.
	if strings.Contains(got, "total matches") {
		t.Fatalf("summary must not claim a match count it doesn't have, got:\n%s", got)
	}
	if !strings.Contains(got, "30 total lines") || !strings.Contains(got, "showing first 10") {
		t.Fatalf("expected structural summary with total and shown line counts, got:\n%s", got)
	}
}

func TestTruncateHeadCount_UnderLimitReturnsUnchanged(t *testing.T) {
	full := "a\nb\nc"
	got, _ := truncateHeadCountReason(full, 10, 0)
	if got != full {
		t.Fatalf("expected unchanged output under the cap, got:\n%s", got)
	}
}

// TestTruncateHeadCount_AppliesCharCapAfterLineCap proves I1: a grep/glob
// result that survives the line-count bound but is still far too many
// characters (e.g. every "line" is one giant minified-bundle match) gets a
// further character cap, and that cap trims from the TAIL — the head (and
// the line-count summary) is never dropped.
func TestTruncateHeadCount_AppliesCharCapAfterLineCap(t *testing.T) {
	longLine := strings.Repeat("x", 5_000)
	lines := []string{longLine, longLine, longLine, longLine, longLine} // 5 lines, well under maxEntries
	full := strings.Join(lines, "\n")

	got, _ := truncateHeadCountReason(full, 100, 8_000)

	if len([]rune(got)) > 8_000 {
		t.Fatalf("expected char cap to hold, got %d chars", len([]rune(got)))
	}
	if !strings.HasPrefix(got, longLine[:100]) {
		t.Fatalf("expected the head to survive the char cap, got prefix:\n%s", got[:min(200, len(got))])
	}
	if !strings.Contains(got, "truncated") {
		t.Fatalf("expected a truncation warning, got:\n%s", got)
	}
}

// TestTruncateHeadCount_CharCapAppliesEvenUnderLineCap proves the char bound
// is not conditional on the line-count bound having fired: a short list of
// lines that's already within maxEntries can still be too many characters.
func TestTruncateHeadCount_CharCapAppliesEvenUnderLineCap(t *testing.T) {
	full := strings.Repeat("y", 50_000)
	got, _ := truncateHeadCountReason(full, 500, 20_000)
	if len([]rune(got)) > 20_000 {
		t.Fatalf("expected char cap to hold even though line count never exceeded maxEntries, got %d chars", len([]rune(got)))
	}
}

func TestToolRegistry_GlobAndGrep_HeadFirstBoundedNoFrontTruncation(t *testing.T) {
	for _, toolName := range []string{"glob", "grep"} {
		t.Run(toolName, func(t *testing.T) {
			r := NewRegistry()
			var lines []string
			for i := range 700 {
				lines = append(lines, fmt.Sprintf("/repo/pkg/file-%03d.go", i))
			}
			full := strings.Join(lines, "\n")
			mustRegister(t, r, RegisteredTool{
				Definition: llm.ToolDefinition{Name: toolName},
				Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
					_ = ctx
					_ = env
					_ = args
					return full, nil
				},
				Limit: defaultToolLimit(toolName),
			})
			res := r.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
				ID:        "c1",
				Name:      toolName,
				Arguments: json.RawMessage(`{}`),
			})
			if res.IsError {
				t.Fatalf("unexpected error: %+v", res)
			}
			// The very first result must survive (front, not tail, is kept).
			if !strings.Contains(res.Output, lines[0]) {
				t.Fatalf("%s: expected first match to survive head-first bounding, got:\n%s", toolName, res.Output)
			}
			// A late result must be dropped, proving the cap actually bit.
			if strings.Contains(res.Output, lines[len(lines)-1]) {
				t.Fatalf("%s: expected last match to be dropped, got:\n%s", toolName, res.Output)
			}
			if !strings.Contains(res.Output, "700 total lines") {
				t.Fatalf("%s: expected total-line count in summary, got:\n%s", toolName, res.Output)
			}
			if strings.Contains(res.Output, "removed from the") || strings.Contains(res.Output, "characters were removed") {
				t.Fatalf("%s: expected no char-truncation marker (front-truncation), got:\n%s", toolName, res.Output)
			}
		})
	}
}

// Complete-or-fail shaping: a StateResult opting into RequireCompleteOutput
// fails with the typed complete-delivery error when the configured output
// policy would truncate its content, instead of returning partial content.
func TestToolRegistry_RequireCompleteOutputFailsOnTruncation(t *testing.T) {
	r := NewRegistry()
	body := strings.Repeat("complete-content-line\n", 400)
	registerResultTool(t, r, StateResult{Output: body, RequireCompleteOutput: true, State: map[string]any{"id": 1}},
		schema.ToolOutputLimit{MaxChars: 128, Strategy: schema.TruncTail})
	res := r.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID: "c1", Name: "t", Arguments: json.RawMessage(`{}`),
	})
	if !res.IsError {
		t.Fatalf("expected complete-delivery failure, got output of %d chars", len(res.Output))
	}
	if !errors.Is(res.Err, ErrCompleteOutputExceedsLimit) {
		t.Fatalf("Err = %v, want ErrCompleteOutputExceedsLimit", res.Err)
	}
	if res.Output != ErrCompleteOutputExceedsLimit.Error() || res.FullOutput != "" || res.RecoverableOutput != "" || res.Truncated {
		t.Fatalf("failure shape = %+v", res)
	}
	// The typed state still rides along for the session's failure record.
	if len(res.ToolState) == 0 {
		t.Fatal("failure dropped the tool-state side channel")
	}
}

// A complete output under the configured limit passes through untouched.
func TestToolRegistry_RequireCompleteOutputWithinLimit(t *testing.T) {
	r := NewRegistry()
	registerResultTool(t, r, StateResult{Output: "complete", RequireCompleteOutput: true},
		schema.ToolOutputLimit{MaxChars: 128, Strategy: schema.TruncTail})
	res := executeTestTool(t, r)
	if res.Truncated || res.Output != "complete" || res.FullOutput != "complete" {
		t.Fatalf("complete in-limit result = %+v", res)
	}
}

// Without the opt-in, the same over-limit StateResult keeps the existing
// truncation behavior.
func TestToolRegistry_StateResultWithoutOptInStillTruncates(t *testing.T) {
	r := NewRegistry()
	body := strings.Repeat("partial-content-line\n", 400)
	registerResultTool(t, r, StateResult{Output: body}, schema.ToolOutputLimit{MaxChars: 128, Strategy: schema.TruncTail})
	res := executeTestTool(t, r)
	if !res.Truncated || len(res.Output) >= len(body) {
		t.Fatalf("ordinary over-limit result = error=%v truncated=%v outputLen=%d", res.IsError, res.Truncated, len(res.Output))
	}
}

// use_skill carries no default character limit: skill content is
// complete-or-fail at the operation level, so the registry default must not
// silently truncate a large body.
func TestToolRegistry_UseSkillHasNoDefaultTailLimit(t *testing.T) {
	if lim := defaultToolLimit("use_skill"); lim.MaxChars != 0 || lim.MaxLines != 0 {
		t.Fatalf("defaultToolLimit(use_skill) = %+v, want no default limit", lim)
	}
	r := NewRegistry()
	body := strings.Repeat("skill-body-line\n", 4000)
	mustRegister(t, r, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "use_skill"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return StateResult{Output: body, RequireCompleteOutput: true}, nil
		},
	})
	res := r.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID: "c1", Name: "use_skill", Arguments: json.RawMessage(`{"skill_name":"x"}`),
	})
	if res.IsError || res.Truncated || res.Output != body {
		t.Fatalf("default use_skill dispatch truncated complete content: error=%v truncated=%v", res.IsError, res.Truncated)
	}
}

func TestToolRegistry_ExecuteCall_AskUserShorthandPreservesIntent(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	var capturedIntent string
	mustRegister(t, r, RegisteredTool{
		Definition: DefAskUser(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			capturedIntent = IntentFromContext(ctx)
			return "ok", nil
		},
	})
	args := json.RawMessage(`{
		"question": "Which option?",
		"options": [
			{"label": "A", "description": "first"},
			{"label": "B", "description": "second"}
		],
		"intent": "clarify user choice"
	}`)
	res := r.ExecuteCall(context.Background(), nil, llm.ToolCallData{
		ID: "c1", Name: "ask_user", Arguments: args,
	})
	if res.IsError {
		t.Fatalf("ExecuteCall failed: %s", res.Output)
	}
	if capturedIntent != "clarify user choice" {
		t.Fatalf("captured intent = %q, want %q", capturedIntent, "clarify user choice")
	}
}

// TestRegistry_MarksPreExecutionRejections proves Rejected names exactly the
// calls a pre-execution gate refused: the breaker park, unknown tool,
// ValidateRawArguments, invalid arguments JSON, the ask_user shorthand
// normalization, NormalizeArgs, PreValidate, and schema validation — the eight
// gates ExecResult.Rejected's doc names. A tool that RAN and returned an error
// is not a rejection, so the hook partition can tell a refusal from a failure.
//
// From a real session execTool, an unknown name is refused one layer earlier by
// prepareToolCall, so it arrives as PrevalOnly and ExecuteCall never sees it —
// which is why the session-level partition test
// (TestPostToolUseFailure_FiresForExecutedFailureOnly) exercises the breaker
// park as its Rejected case instead, and does not claim unknown-tool coverage.
func TestRegistry_MarksPreExecutionRejections(t *testing.T) {
	// registerProbe registers a tool that counts its own executions, so a
	type probeOpts struct {
		parameters    map[string]any
		preValidate   func(map[string]any) error
		normalizeArgs func(map[string]any) (map[string]any, error)
	}
	registerProbe := func(t *testing.T, r *Registry, name string, opts probeOpts) *int {
		t.Helper()
		calls := 0
		if err := r.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        name,
				Description: "rejection probe",
				Parameters:  opts.parameters,
			},
			PreValidate:   opts.preValidate,
			NormalizeArgs: opts.normalizeArgs,
			// Arguments are dropped on purpose: the run must be counted even
			// when the call reaches only the schema gate.
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				calls++
				return "ran", nil
			},
		}); err != nil {
			t.Fatalf("Register(%s): %v", name, err)
		}
		return &calls
	}
	probeParameters := map[string]any{
		"type":       "object",
		"properties": map[string]any{"path": map[string]any{"type": "string"}},
		"required":   []string{"path"},
	}
	// assertRejectedRefusal checks the refusal named its flag and that the tool
	// never executed.
	assertRejectedRefusal := func(t *testing.T, res ExecResult, calls *int) {
		t.Helper()
		if !res.IsError || !res.Rejected {
			t.Fatalf("result = %+v, want IsError and Rejected", res)
		}
		if calls != nil && *calls != 0 {
			t.Fatalf("tool ran %d time(s) for a pre-execution refusal; want 0", *calls)
		}
	}

	oversized := json.RawMessage(strings.Repeat("a", MaxToolArgumentBytes+1))
	atSizeCap := json.RawMessage(strings.Repeat("a", MaxToolArgumentBytes))
	for _, tc := range []struct {
		name            string
		registerName    string
		parameters      map[string]any
		preValidate     func(map[string]any) error
		normalizeArgs   func(map[string]any) (map[string]any, error)
		call            llm.ToolCallData
		wantSubstrings  []string
		wantOutput      string
		wantNotContains []string
	}{
		{
			name:           "unknown_tool",
			call:           llm.ToolCallData{Name: "unknown_tool", ID: "id", Arguments: json.RawMessage(`{}`)},
			wantSubstrings: []string{"unknown tool"},
		},
		{
			name:         "validate_raw_arguments",
			registerName: "probe",
			parameters:   probeParameters,
			call:         llm.ToolCallData{Name: "probe", ID: "id", Arguments: oversized},
			wantOutput:   fmt.Sprintf("tool arguments too large: %d bytes exceeds the %d byte limit", len(oversized), MaxToolArgumentBytes),
		},
		{
			name:            "arguments_at_size_cap",
			registerName:    "t",
			call:            llm.ToolCallData{Name: "t", ID: "c1", Arguments: atSizeCap},
			wantSubstrings:  []string{"invalid tool arguments JSON"},
			wantNotContains: []string{"too large"},
		},
		{
			name:           "invalid_arguments_json",
			registerName:   "probe",
			parameters:     probeParameters,
			call:           llm.ToolCallData{Name: "probe", ID: "id", Arguments: json.RawMessage(`{"path":`)},
			wantSubstrings: []string{"invalid tool arguments JSON"},
		},
		{
			// A question without its options is the incomplete-shorthand refusal.
			name:         "ask_user_shorthand_normalization",
			registerName: "ask_user",
			parameters:   probeParameters,
			call:         llm.ToolCallData{Name: "ask_user", ID: "id", Arguments: json.RawMessage(`{"question":"q"}`)},
		},
		{
			name:         "normalize_args",
			registerName: "probe",
			parameters:   probeParameters,
			normalizeArgs: func(map[string]any) (map[string]any, error) {
				return nil, errors.New("normalize refused")
			},
			call: llm.ToolCallData{Name: "probe", ID: "id", Arguments: json.RawMessage(`{"path":"x"}`)},
		},
		{
			name:         "prevalidate",
			registerName: "probe",
			parameters:   probeParameters,
			preValidate: func(map[string]any) error {
				return errors.New("prevalidate refused")
			},
			call: llm.ToolCallData{Name: "probe", ID: "id", Arguments: json.RawMessage(`{"path":"x"}`)},
		},
		{
			name:           "schema_validation",
			registerName:   "probe",
			parameters:     probeParameters,
			call:           llm.ToolCallData{Name: "probe", ID: "id", Arguments: json.RawMessage(`{}`)},
			wantSubstrings: []string{"schema validation failed"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry()
			var calls *int
			if tc.registerName != "" {
				calls = registerProbe(t, reg, tc.registerName, probeOpts{
					parameters:    tc.parameters,
					preValidate:   tc.preValidate,
					normalizeArgs: tc.normalizeArgs,
				})
			}
			res := reg.ExecuteCall(context.Background(), nil, tc.call)
			assertRejectedRefusal(t, res, calls)
			for _, want := range tc.wantSubstrings {
				if !strings.Contains(res.Output, want) {
					t.Fatalf("Output = %q, want substring %q", res.Output, want)
				}
			}
			if tc.wantOutput != "" && res.Output != tc.wantOutput {
				t.Fatalf("Output = %q, want %q", res.Output, tc.wantOutput)
			}
			for _, forbidden := range tc.wantNotContains {
				if strings.Contains(res.Output, forbidden) {
					t.Fatalf("Output = %q, must not contain %q", res.Output, forbidden)
				}
			}
		})
	}

	t.Run("breaker_park", func(t *testing.T) {
		reg := NewRegistry()
		// The call must FAIL to build a streak; only failures park.
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "flaky",
				Description: "fails every time",
				Parameters:  map[string]any{"type": "object"},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return nil, errors.New("same failure")
			},
		}); err != nil {
			t.Fatalf("Register(flaky): %v", err)
		}
		call := llm.ToolCallData{Name: "flaky", ID: "id", Arguments: json.RawMessage(`{"path":"same"}`)}
		// breakerThreshold failures park the next identical call; each of the
		// first two runs is the tool's own failure, not a rejection.
		for i := range breakerThreshold {
			res := reg.ExecuteCall(context.Background(), nil, call)
			if !res.IsError || res.Rejected {
				t.Fatalf("pre-park run %d = %+v, want IsError and Rejected=false", i, res)
			}
		}
		res := reg.ExecuteCall(context.Background(), nil, call)
		if !res.IsError || !res.Rejected {
			t.Fatalf("parked run = %+v, want IsError and Rejected", res)
		}
	})

	t.Run("executed_failure_is_not_rejected", func(t *testing.T) {
		reg := NewRegistry()
		reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "boom",
				Description: "fails after running",
				Parameters:  map[string]any{"type": "object"},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return nil, errors.New("ran and failed")
			},
		})
		res := reg.ExecuteCall(context.Background(), nil, llm.ToolCallData{Name: "boom", ID: "id", Arguments: json.RawMessage(`{}`)})
		if !res.IsError {
			t.Fatalf("result = %+v, want IsError", res)
		}
		if res.Rejected {
			t.Fatalf("a tool that ran and returned an error is not a rejection: %+v", res)
		}
	})
}

func TestToolRegistry_SizeCapMeasuresReplayedArguments(t *testing.T) {
	runs := 0
	r := NewRegistry()
	mustRegister(t, r, RegisteredTool{Definition: llm.ToolDefinition{Name: "t"}, Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
		runs++
		return "ok", nil
	}})
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	for i, raw := range []string{`{"a":"` + strings.Repeat("<&>", MaxToolArgumentBytes/6+1) + `"}`, `{"a":1}` + strings.Repeat(" ", MaxToolArgumentBytes)} {
		call := llm.ToolCallData{ID: "c1", Name: "t"}
		call.Arguments, call.ArgumentsSpelling = llm.NormalizeToolArguments([]byte(raw))
		r.ExecuteCall(context.Background(), env, call)
		if ran := runs == i+1; ran != (i == 0) {
			t.Fatalf("call %d executed = %v, want %v", i, ran, i == 0)
		}
	}
}

func TestRegistryRestrict(t *testing.T) {
	registerAll := func(t *testing.T, names ...string) *Registry {
		t.Helper()
		reg := NewRegistry()
		for _, name := range names {
			if err := reg.Register(RegisteredTool{
				Definition: llm.ToolDefinition{Name: name, Description: name},
				Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
					return "ok", nil
				},
			}); err != nil {
				t.Fatal(err)
			}
		}
		return reg
	}
	for _, tc := range []struct {
		name       string
		registered []string
		allowed    []string
		resultTool string
		want       []string
	}{
		{"keeps the allowed tools and communicate", []string{"read_file", "write_file", "grep", "shell", "communicate"}, []string{"read_file", "grep"}, "", []string{"communicate", "grep", "read_file"}},
		{"an empty allowlist keeps only communicate", []string{"read_file", "shell", "communicate"}, nil, "", []string{"communicate"}},
		{"communicate already allowed", []string{"shell", "communicate"}, []string{"shell", "communicate"}, "", []string{"communicate", "shell"}},
		{"a named result tool is kept in place of communicate", []string{"read_file", "report_done", "communicate"}, []string{"read_file"}, "report_done", []string{"read_file", "report_done"}},
		{"an allowed name that is not registered adds nothing", []string{"shell", "communicate"}, []string{"grep"}, "", []string{"communicate"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := registerAll(t, tc.registered...)
			allowed := map[string]bool{}
			for _, name := range tc.allowed {
				allowed[name] = true
			}

			reg.Restrict(allowed, tc.resultTool)

			if got := slices.Sorted(maps.Keys(reg.RegisteredNames())); !slices.Equal(got, tc.want) {
				t.Errorf("tools after Restrict = %v, want %v", got, tc.want)
			}
		})
	}
}

// BenchmarkRegistryExecuteCall measures one dispatch of a representative
// argument body. It pins the dispatch path's parse count: the semantic ledger
// key and the handler's argument map read one decode.
func BenchmarkRegistryExecuteCall(b *testing.B) {
	reg := NewRegistry()
	var calls int
	if err := reg.Register(RegisteredTool{
		Definition: llm.ToolDefinition{Name: "demo"},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			calls++
			// A distinct body each dispatch keeps the repetition nudge out of
			// the measurement.
			return TextResult{Output: fmt.Sprintf("done %d", calls)}, nil
		},
	}); err != nil {
		b.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(b.TempDir())
	call := llm.ToolCallData{
		ID:   "c1",
		Name: "demo",
		Arguments: json.RawMessage(`{"path":"src/main.go","mode":"read","options":{"limit":200,"recursive":true,` +
			`"pattern":"^func ","filters":["a","b","c"],"labels":{"team":"core","tier":"primary"}},` +
			`"intent":"Read the function declarations in the entrypoint"}`),
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = reg.ExecuteCall(context.Background(), env, call)
	}
}

// grepThroughRegistry runs the real grep producer behind a registry whose
// grep tool carries the default output limit, over a single file of lines.
func grepThroughRegistry(t *testing.T, lines []string, args string) ExecResult {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "matches.txt"), []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(dir)
	reg := NewRegistry()
	if err := reg.Register(RegisteredTool{
		Definition: DefGrep(),
		ReadOnly:   true,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			limit := execenv.DefaultGrepMaxResults
			if v, ok := args["max_results"].(float64); ok {
				limit = int(v)
			}
			return env.Grep(ctx, "x", "matches.txt", "", false, limit, "content")
		},
		Limit: defaultToolLimit("grep"),
	}); err != nil {
		t.Fatal(err)
	}
	return reg.ExecuteCall(t.Context(), env, llm.ToolCallData{ID: "g", Name: "grep", Arguments: json.RawMessage(args)})
}

func repeatLines(n int, line string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = line
	}
	return out
}

func TestGrepRaisedMaxResultsIsNotRecappedByRegistry(t *testing.T) {
	t.Parallel()
	got := grepThroughRegistry(t, repeatLines(400, "x"), `{"pattern":"x","max_results":400}`)
	if got.IsError || got.Truncated {
		t.Fatalf("raised max_results was recapped: error=%v truncated=%v", got.IsError, got.Truncated)
	}
	if n := searchresult.EntryCount(got.Output); n != 400 {
		t.Fatalf("entries = %d, want 400", n)
	}
}

func TestGrepRegistryTruncationReasonDistinguishesLineCapFromCharCap(t *testing.T) {
	t.Parallel()
	byChars := grepThroughRegistry(t, repeatLines(400, "x"+strings.Repeat("y", 100)), `{"pattern":"x","max_results":400}`)
	if !byChars.Truncated || byChars.TruncatedBy != TruncatedByChars {
		t.Fatalf("char-cap truncation: truncated=%v by=%q", byChars.Truncated, byChars.TruncatedBy)
	}

	reg := NewRegistry()
	if err := reg.Register(RegisteredTool{
		Definition: DefGrep(),
		ReadOnly:   true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return strings.Join(repeatLines(300, "x"), "\n"), nil
		},
		Limit: defaultToolLimit("grep"),
	}); err != nil {
		t.Fatal(err)
	}
	lineCapped := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{ID: "g", Name: "grep", Arguments: json.RawMessage(`{"pattern":"x"}`)})
	if !lineCapped.Truncated || lineCapped.TruncatedBy != TruncatedByLines {
		t.Fatalf("line-cap truncation: truncated=%v by=%q", lineCapped.Truncated, lineCapped.TruncatedBy)
	}
	if lineCapped.TruncatedBy == byChars.TruncatedBy {
		t.Fatal("line cap and char cap are indistinguishable")
	}
}

// TestExecuteCallParsesArgumentsOnce pins the dispatch path to a single JSON
// parse per call: the semantic failure fingerprint and the handler's argument
// map read the same decode.
func TestExecuteCallParsesArgumentsOnce(t *testing.T) {
	reg := NewRegistry()
	mustRegister(t, reg, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "demo"},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return TextResult{Output: "ok"}, nil
		},
	})
	var parses int
	reg.argumentParseObserver = func() { parses++ }

	res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "demo",
		Arguments: json.RawMessage(`{"path":"a","nested":{"count":3},"items":[1,2]}`),
	})
	if res.IsError {
		t.Fatalf("dispatch failed: %q", res.Output)
	}
	if parses != 1 {
		t.Fatalf("argument parses = %d, want 1", parses)
	}
}

// TestExecuteCallReusesParsedArgumentsForTheHandler proves the reused decode
// reaches the handler with encoding/json's own types: numbers are float64 and
// the top-level intent the fingerprint drops survives for the registry to
// thread onto the context.
func TestExecuteCallReusesParsedArgumentsForTheHandler(t *testing.T) {
	reg := NewRegistry()
	var got map[string]any
	var intent string
	mustRegister(t, reg, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "demo"},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			got = args
			intent = IntentFromContext(ctx)
			return TextResult{Output: "ok"}, nil
		},
	})

	res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID:        "c1",
		Name:      "demo",
		Arguments: json.RawMessage(`{"intent":"check","count":3,"ratio":1.5,"items":[1,2]}`),
	})
	if res.IsError {
		t.Fatalf("dispatch failed: %q", res.Output)
	}
	if intent != "check" {
		t.Fatalf("intent = %q, want the parsed argument", intent)
	}
	if _, isNumber := got["count"].(json.Number); isNumber {
		t.Fatalf("handler saw json.Number, want encoding/json's float64: %#v", got["count"])
	}
	if count, ok := got["count"].(float64); !ok || count != 3 {
		t.Fatalf("count = %#v, want float64(3)", got["count"])
	}
	if ratio, ok := got["ratio"].(float64); !ok || ratio != 1.5 {
		t.Fatalf("ratio = %#v, want float64(1.5)", got["ratio"])
	}
	items, ok := got["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("items = %#v, want two decoded elements", got["items"])
	}
	if first, ok := items[0].(float64); !ok || first != 1 {
		t.Fatalf("items[0] = %#v, want float64(1)", items[0])
	}
}

// TestExecuteCallNonObjectArgumentsKeepTheDecoderDiagnostic covers the paths
// that cannot reuse the parsed value: the tool's own decoder stays in charge of
// the rejection, so a non-object root and a number encoding/json refuses keep
// their existing diagnostics.
func TestExecuteCallNonObjectArgumentsKeepTheDecoderDiagnostic(t *testing.T) {
	for _, arguments := range []string{`[]`, `"text"`, `{"n":1e400}`} {
		t.Run(arguments, func(t *testing.T) {
			reg := NewRegistry()
			mustRegister(t, reg, RegisteredTool{
				Definition: llm.ToolDefinition{Name: "demo"},
				Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
					return TextResult{Output: "ok"}, nil
				},
			})
			res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
				ID:        "c1",
				Name:      "demo",
				Arguments: json.RawMessage(arguments),
			})
			if !res.IsError {
				t.Fatalf("expected a rejection for %s", arguments)
			}
			if !strings.Contains(res.Output, "invalid tool arguments JSON") {
				t.Fatalf("output = %q, want the decoder diagnostic", res.Output)
			}
		})
	}
}

// TestExecuteCallAllocationBudgetKeepsOneDecode pins the measured reduction the
// shared parse buys, not just the observer count: the handler's second decode
// would allocate its own map, strings and decoded values per call, so the
// per-call allocation count is the observable that regresses when it returns.
// The bound is the measured count (76 plain, 81 under the race detector) with
// room for unrelated growth on the path; the second decode alone adds tens of
// allocations.
const executeCallAllocationBudget = 90

func TestExecuteCallAllocationBudgetKeepsOneDecode(t *testing.T) {
	reg := NewRegistry()
	mustRegister(t, reg, RegisteredTool{
		Definition: llm.ToolDefinition{Name: "demo"},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return TextResult{Output: "ok"}, nil
		},
	})
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	call := llm.ToolCallData{ID: "c1", Name: "demo", Arguments: json.RawMessage(`{"path":"a","nested":{"count":3},"items":[1,2,3]}`)}
	ctx := context.Background()
	var failed string
	allocs := testing.AllocsPerRun(100, func() {
		if res := reg.ExecuteCall(ctx, env, call); res.IsError {
			failed = res.Output
		}
	})
	if failed != "" {
		t.Fatalf("dispatch failed: %q", failed)
	}
	if allocs > executeCallAllocationBudget {
		t.Fatalf("ExecuteCall allocated %v per run, want at most %v: the handler decoded the arguments a second time", allocs, executeCallAllocationBudget)
	}
}

// A read_file or memory_read result cut by the character cap names the lines it
// dropped as an offset/limit window, so the model can fetch what it is missing.
func TestTruncatedReadFileExposesOmittedLineRange(t *testing.T) {
	t.Parallel()
	const total = 5000
	buildNumbered := func(sep string) string {
		var sb strings.Builder
		for i := 1; i <= total; i++ {
			fmt.Fprintf(&sb, "%d%ssome source line of moderate length\n", i, sep)
		}
		return sb.String()
	}
	for _, tc := range []struct {
		name string
		def  llm.ToolDefinition
		args string
		sep  string
	}{
		{name: "read_file_tab", def: DefReadFile(), args: `{"file_path":"f"}`, sep: "\t"},
		{name: "read_file_colon", def: DefReadFile(), args: `{"file_path":"f"}`, sep: ":"},
		{name: "memory_read_tab", def: DefMemoryRead(), args: `{"scope":"personal","file_path":"f.md"}`, sep: "\t"},
		{name: "memory_read_colon", def: DefMemoryRead(), args: `{"scope":"personal","file_path":"f.md"}`, sep: ":"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			text := buildNumbered(tc.sep)
			reg := NewRegistry()
			if err := reg.Register(RegisteredTool{
				Definition: tc.def,
				ReadOnly:   true,
				Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
					return text, nil
				},
			}); err != nil {
				t.Fatal(err)
			}
			reg.OverrideLimits(map[string]schema.ToolOutputLimit{
				tc.def.Name: {MaxChars: 50_000, Strategy: schema.TruncHeadTail},
			})
			got := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{ID: "r", Name: tc.def.Name, Arguments: json.RawMessage(tc.args)})
			if !got.Truncated || got.OmittedLines == nil {
				t.Fatalf("truncated=%v omitted=%v", got.Truncated, got.OmittedLines)
			}
			from, to := got.OmittedLines.From, got.OmittedLines.To
			if from <= 1 || to >= total || from > to {
				t.Fatalf("omitted range %d-%d is not interior to 1-%d", from, to, total)
			}
			// The rendered output must tell the model what it cut: the window's
			// own numbers, from the structured field — never the hint's wording.
			if !strings.Contains(got.Output, strconv.Itoa(from)+"-"+strconv.Itoa(to)) {
				t.Fatalf("truncated output must name the omitted window %d-%d: %.300q", from, to, got.Output)
			}
			// Every line outside the window must be present whole; the window is
			// exactly what offset/limit must refetch.
			shown := map[int]bool{}
			for line := range strings.SplitSeq(got.Output, "\n") {
				num, _, ok := strings.Cut(line, tc.sep)
				if n, err := strconv.Atoi(strings.TrimSpace(num)); ok && err == nil {
					shown[n] = true
				}
			}
			for n := 1; n <= total; n++ {
				inWindow := n >= from && n <= to
				if !inWindow && !shown[n] {
					t.Fatalf("line %d is outside the omitted window %d-%d but missing from output", n, from, to)
				}
			}
		})
	}
}

func TestReadFileDefaultLimitUsesTruncHead(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	body := "1\tfirst line sentinel\n" + strings.Repeat("2\tmiddle padding line\n", 3000) + "3002\ttail line sentinel\n"
	if err := reg.Register(RegisteredTool{
		Definition: DefReadFile(),
		ReadOnly:   true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return body, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	got := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{ID: "r", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"f"}`)})
	if !got.Truncated || got.TruncatedBy != TruncatedByChars {
		t.Fatalf("truncated=%v by=%q, want true/%q", got.Truncated, got.TruncatedBy, TruncatedByChars)
	}
	if !strings.Contains(got.Output, "first line sentinel") {
		t.Fatalf("TruncHead must preserve line 1: %.200q", got.Output)
	}
	if strings.Contains(got.Output, "tail line sentinel") {
		t.Fatalf("TruncHead must drop the tail, not keep it")
	}
}

func TestTextResultPassesThroughReadMetadata(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	if err := reg.Register(RegisteredTool{
		Definition: DefReadFile(),
		ReadOnly:   true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return TextResult{
				Output:        "1\ta\n",
				ReadStartLine: 1,
				ReadEndLine:   40,
				ReadClamped:   true,
			}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	got := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{ID: "r", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"f"}`)})
	if got.Output != "1\ta\n" {
		t.Fatalf("Output = %q, want %q unchanged", got.Output, "1\ta\n")
	}
	if got.Truncated || got.ReadStartLine != 1 || got.ReadEndLine != 40 || !got.ReadClamped {
		t.Fatalf("ExecResult metadata = truncated=%v start=%d end=%d clamped=%v", got.Truncated, got.ReadStartLine, got.ReadEndLine, got.ReadClamped)
	}
}

func TestReadFileLongPathDoesNotTripRegistryTruncHead(t *testing.T) {
	t.Parallel()
	// The fixture path is ~2,500 bytes, past macOS PATH_MAX (1024), so it lives
	// in an in-memory filesystem where that length is legal on every platform.
	baseDir := "/work"
	memfs := afero.NewMemMapFs()
	seg := strings.Repeat("d", 100)
	var relParts []string
	for len(filepath.Join(relParts...)) < 2450 {
		relParts = append(relParts, seg)
	}
	relPath := filepath.Join(append(relParts, "target.txt")...)
	fullPath := filepath.Join(baseDir, relPath)
	if err := memfs.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(memfs, fullPath, []byte(strings.Repeat("x", 60000)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(baseDir).SetFs(memfs)
	t.Cleanup(env.Cleanup)

	reg := NewRegistry()
	if err := reg.Register(RegisteredTool{
		Definition: DefReadFile(),
		ReadOnly:   true,
		Exec: func(ctx context.Context, e execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			off, lim := 1, 1
			out, meta, err := e.(execenv.RichFileReader).ReadFileRichCtx(ctx, args["file_path"].(string), &off, &lim)
			if err != nil {
				return nil, err
			}
			return TextResult{
				Output:        out,
				ReadStartLine: meta.StartLine,
				ReadEndLine:   meta.EndLine,
			}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	rawArgs, _ := json.Marshal(map[string]any{"file_path": relPath, "offset": 1, "limit": 1})
	got := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{ID: "r", Name: "read_file", Arguments: rawArgs})
	if got.IsError {
		t.Fatalf("unexpected error: %s", got.Output)
	}
	if utf8.RuneCountInString(got.Output) > 50_000 {
		t.Fatalf("output runes = %d, want <= 50000", utf8.RuneCountInString(got.Output))
	}
	if !strings.Contains(got.Output, relPath) || !strings.Contains(got.Output, "60000") {
		t.Fatalf("registry TruncHead chopped off execenv footer")
	}
	if got.Output != got.RecoverableOutput {
		t.Fatalf("registry TruncHead modified execenv output (output len=%d recoverable len=%d)", len(got.Output), len(got.RecoverableOutput))
	}
	if got.Truncated {
		t.Fatalf("registry marked long-path output truncated when it fit under 50,000 chars")
	}
}

func TestCompileSchema_RejectsExternalFileRef(t *testing.T) {
	t.Parallel()

	secret := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(secret, []byte(`{"type":"string"}`), 0o600); err != nil {
		t.Fatalf("write temp schema: %v", err)
	}

	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"x": map[string]any{"$ref": "file://" + secret},
		},
	}
	if _, err := compileSchema(params); !errors.Is(err, llm.ErrExternalSchemaRef) {
		t.Fatalf("compileSchema(file ref) error = %v, want errors.Is(_, llm.ErrExternalSchemaRef)", err)
	}
}

func TestCompileSchema_EnforcesRegistrySizeCapAndAllowsDeepMCPSchema(t *testing.T) {
	t.Parallel()

	if llm.MaxRegistrySchemaBytes != MaxToolArgumentBytes {
		t.Fatalf("llm.MaxRegistrySchemaBytes = %d, want MaxToolArgumentBytes (%d)", llm.MaxRegistrySchemaBytes, MaxToolArgumentBytes)
	}

	t.Run("allows 96 KiB depth-20 nested object schema", func(t *testing.T) {
		t.Parallel()
		// 9 nested properties levels + additionalProperties = JSON depth 20.
		inner := map[string]any{
			"type":                 "object",
			"additionalProperties": map[string]any{"type": "string"},
		}
		for range 9 {
			inner = map[string]any{
				"type": "object",
				"properties": map[string]any{
					"n": inner,
				},
			}
		}
		inner["description"] = strings.Repeat("a", 96<<10)

		schema, err := compileSchema(inner)
		if err != nil {
			t.Fatalf("compileSchema(96 KiB depth-20) error = %v", err)
		}
		if err := schema.Validate(map[string]any{}); err != nil {
			t.Fatalf("Validate(empty object) error = %v", err)
		}
	})

	t.Run("rejects schema over 2 MiB", func(t *testing.T) {
		t.Parallel()
		oversize := map[string]any{
			"type":        "object",
			"description": strings.Repeat("x", llm.MaxRegistrySchemaBytes),
		}
		if _, err := compileSchema(oversize); !errors.Is(err, llm.ErrSchemaTooLarge) {
			t.Fatalf("compileSchema(>2 MiB) error = %v, want errors.Is(_, llm.ErrSchemaTooLarge)", err)
		}
	})
}

// Keeping a prefix of the notes instead of dropping their whole suffix must
// fail this test. The real grep producer supplies the note, not copied prose.
func TestToolRegistry_GrepCharacterCapDropsWholeNotes(t *testing.T) {
	t.Parallel()
	// The issue reported sixteen reachable sizes. Include that whole window,
	// the wider window with today's producer, and its neighboring boundaries.
	for size := 19_999; size <= 20_024; size++ {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "matches.go")
			env := execenv.NewLocalExecutionEnvironment(dir)
			rows := make([]string, 198)
			for i := range rows {
				rows[i] = "x"
			}
			grep := func(ctx context.Context) (string, error) {
				return env.Grep(ctx, "x", path, "", false, 197, "content")
			}
			writeRows := func() {
				t.Helper()
				if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			writeRows()
			baseline, err := grep(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			rows[0] += strings.Repeat("x", size-utf8.RuneCountInString(baseline))
			writeRows()
			raw, err := grep(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			entries, notes := searchresult.Split(raw)
			if utf8.RuneCountInString(raw) != size || notes == "" || searchresult.EntryCount(raw) != 197 {
				t.Fatalf("invalid fixture: size=%d, entries=%d, notes=%q", utf8.RuneCountInString(raw), searchresult.EntryCount(raw), notes)
			}
			reg := NewRegistry()
			limit := defaultToolLimit("grep")
			if err := reg.Register(RegisteredTool{
				Definition: llm.ToolDefinition{Name: "grep", Description: "Search the fixture"},
				Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
					return grep(ctx)
				},
				Limit: limit,
			}); err != nil {
				t.Fatal(err)
			}
			got := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{ID: "grep-note", Name: "grep", Arguments: json.RawMessage(`{}`)})
			if got.IsError || got.FullOutput != raw || got.RecoverableOutput != raw {
				t.Fatal("dispatch failed or original output was not preserved")
			}
			if size <= limit.MaxChars {
				if got.Truncated || got.Output != raw {
					t.Fatalf("fitting result changed: truncated=%v", got.Truncated)
				}
				return
			}
			shown, suffix := searchresult.Split(got.Output)
			if !got.Truncated || shown != entries {
				t.Fatalf("entry prefix changed or truncation not reported: truncated=%v, shown=%d runes, entries=%d runes", got.Truncated, utf8.RuneCountInString(shown), utf8.RuneCountInString(entries))
			}
			if blocks := strings.Split(suffix, "\n\n"); len(blocks) != 1 {
				t.Fatalf("source note survived the character cut: notes=%q", suffix)
			}
			marker, _, _ := strings.Cut(suffix, "\n") // The registry indicator follows the character marker.
			if n := utf8.RuneCountInString(shown + "\n\n" + marker); n > limit.MaxChars {
				t.Fatalf("character cutter exceeded cap: %d > %d", n, limit.MaxChars)
			}
			assertRemovedRunes(t, marker, size-utf8.RuneCountInString(shown))
		})
	}
}

func TestHasTrailingGrepTimeoutNote(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		text string
		want bool
	}{
		{name: "final note", text: searchresult.WithNotes("a.go:1:x", "other", searchresult.GrepTimeoutNote), want: true},
		{name: "not final", text: searchresult.WithNotes("a.go:1:x", searchresult.GrepTimeoutNote, "other"), want: false},
		{name: "raw tail line", text: searchresult.WithNotes("a.go:1:x", "tail:\n"+searchresult.GrepTimeoutNote+"\nfile.txt\x001:x"), want: false},
		{name: "match text only", text: "a.go:1:" + searchresult.GrepTimeoutNote, want: false},
	}
	for _, tc := range cases {
		if got := HasTrailingGrepTimeoutNote(tc.text); got != tc.want {
			t.Errorf("%s: HasTrailingGrepTimeoutNote = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestGrepTimeoutNoteSurvivesClipping: a successful grep partial's timeout
// note is reattached once when clipping drops the original notes, while
// structured matches/truncated and the original full text remain intact.
func TestGrepTimeoutNoteSurvivesClipping(t *testing.T) {
	t.Parallel()
	lim := defaultToolLimit("grep")

	t.Run("below character limit unchanged", func(t *testing.T) {
		t.Parallel()
		full := searchresult.WithNotes("a.go:1:needle", "other note", searchresult.GrepTimeoutNote)
		got := dispatchedResult("grep", "id", lim, StructuredResult{
			Output: full,
			Value:  map[string]any{"matches": []any{"a.go"}, "truncated": true},
		}, nil)
		if got.IsError || got.Truncated || got.Output != full || got.FullOutput != full || got.RecoverableOutput != full {
			t.Fatalf("fitting result changed: %+v", got)
		}
		if _, notes := searchresult.Split(got.Output); strings.Count(notes, searchresult.GrepTimeoutNote) != 1 {
			t.Fatalf("notes = %q, want one timeout note", notes)
		}
	})

	for _, tc := range []struct {
		name  string
		entry string
		lines int
	}{
		{name: "above character limit", entry: "a.go:1:" + strings.Repeat("x", 30_000), lines: 1},
		{name: "past line cap", entry: "a.go:1:needle", lines: 260},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			entries := strings.Repeat(tc.entry+"\n", tc.lines)
			entries = strings.TrimSuffix(entries, "\n")
			full := searchresult.WithNotes(entries, "other note", searchresult.GrepTimeoutNote)
			got := dispatchedResult("grep", "id", lim, StructuredResult{
				Output: full,
				Value:  map[string]any{"matches": []any{"a.go"}, "truncated": true},
			}, nil)
			if got.IsError || !got.Truncated || got.FullOutput != full || got.RecoverableOutput != full {
				t.Fatalf("clipped result = %+v, want success with original full output", got)
			}
			if got.StructuredValue == nil {
				t.Fatal("structured value was lost")
			}
			if strings.Count(got.Output, searchresult.GrepTimeoutNote) != 1 {
				t.Fatalf("output has %d timeout notes, want exactly 1:\n%s", strings.Count(got.Output, searchresult.GrepTimeoutNote), got.Output)
			}
			_, notes := searchresult.Split(got.Output)
			if !strings.HasSuffix(notes, searchresult.GrepTimeoutNote) {
				t.Fatalf("timeout note is not the final note: %q", notes)
			}
		})
	}

	t.Run("phrase in a match never triggers a note", func(t *testing.T) {
		t.Parallel()
		entry := "a.go:1:" + searchresult.GrepTimeoutNote + " " + strings.Repeat("x", 21_000)
		full := searchresult.WithNotes(entry, "other note")
		got := dispatchedResult("grep", "id", lim, StructuredResult{
			Output: full,
			Value:  map[string]any{"matches": []any{"a.go"}, "truncated": false},
		}, nil)
		if got.IsError || !got.Truncated {
			t.Fatalf("clipped match result = %+v, want truncated success", got)
		}
		_, notes := searchresult.Split(got.Output)
		if strings.Contains(notes, searchresult.GrepTimeoutNote) {
			t.Fatalf("a match phrase triggered a timeout note: %q", notes)
		}
	})

	t.Run("error summary keeps IsError and Err", func(t *testing.T) {
		t.Parallel()
		cause := context.DeadlineExceeded
		const diagnostic = "opaque-grep-timeout-diagnostic-7c1f"
		got := dispatchedResult("grep", "id", lim, diagnostic, cause)
		if !strings.Contains(got.Output, diagnostic) {
			t.Fatalf("error output = %q, want diagnostic %q", got.Output, diagnostic)
		}
		if !got.IsError || !errors.Is(got.Err, cause) {
			t.Fatalf("error result = %+v, want IsError and preserved deadline cause", got)
		}
	})
}

// The prefix must stop before the notes even if the marker's count grows a
// digit, the separator is only partly in budget, or the notes contain blocks.
func TestTruncateCharsFromTail_AtomicNotes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		entries string
		notes   string
		limit   int
		kept    int
	}{
		{name: "cut before separator", entries: strings.Repeat("x", 105), notes: strings.Repeat("N", 80), limit: 160, kept: 103},
		{name: "cut at separator", entries: strings.Repeat("x", 103), notes: strings.Repeat("N", 80), limit: 160, kept: 103},
		{name: "cut inside separator", entries: strings.Repeat("x", 102), notes: strings.Repeat("N", 80), limit: 160, kept: 102},
		{name: "cut inside unbracketed note", entries: strings.Repeat("x", 90), notes: strings.Repeat("N", 80), limit: 160, kept: 90},
		{name: "multiple note blocks", entries: strings.Repeat("x", 90), notes: strings.Repeat("N", 40) + "\n" + strings.Repeat("Q", 40) + "\n\n" + strings.Repeat("R", 40), limit: 160, kept: 90},
		{name: "notes only", notes: strings.Repeat("N", 200), limit: 80, kept: 0},
		{name: "unicode entries and notes", entries: strings.Repeat("界", 90), notes: strings.Repeat("語", 80), limit: 160, kept: 90},
		{name: "removed count gains digits", entries: strings.Repeat("x", 100), notes: strings.Repeat("N", 98), limit: 199, kept: 100},
		{name: "no notes", entries: strings.Repeat("x", 100), limit: 80, kept: 23},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := tc.entries
			if tc.notes != "" {
				source = searchresult.WithNotes(tc.entries, tc.notes)
			}
			got, truncated := truncateCharsFromTailWithStatus(source, tc.limit)
			shown, marker := searchresult.Split(got)
			wantPrefix := string([]rune(tc.entries)[:tc.kept])
			if !truncated || shown != wantPrefix {
				t.Fatalf("wrong source prefix: truncated=%v, shown=%q, want=%q", truncated, shown, wantPrefix)
			}
			if strings.Contains(marker, "\n") {
				t.Fatalf("a source note or separator fragment survived: %q", marker)
			}
			if n := utf8.RuneCountInString(got); n > tc.limit {
				t.Fatalf("output exceeded character cap: %d > %d", n, tc.limit)
			}
			assertRemovedRunes(t, marker, utf8.RuneCountInString(source)-tc.kept)
		})
	}
}

func TestTruncateCharsFromTail_FittingNotesRemainWhole(t *testing.T) {
	t.Parallel()
	source := searchresult.WithNotes("a.go:1:x", "SENTINEL-NOTE", "SECOND-NOTE")
	for _, limit := range []int{-1, 0, utf8.RuneCountInString(source), utf8.RuneCountInString(source) + 1} {
		got, truncated := truncateCharsFromTailWithStatus(source, limit)
		if truncated || got != source {
			t.Fatalf("limit %d changed a fitting result: truncated=%v, got=%q", limit, truncated, got)
		}
	}
}

func TestTruncateHeadCount_CharacterCutDropsLineSummary(t *testing.T) {
	t.Parallel()
	// A large line count makes the summary wider than the character marker.
	// Cutting just one rune off the assembled result used to keep its "[".
	source := strings.Repeat("x\n", 9_999) + "x"
	assembled, _ := truncateHeadCountReason(source, 5_000, 0)
	got, reason := truncateHeadCountReason(source, 5_000, utf8.RuneCountInString(assembled)-1)
	truncated := reason != ""
	shown, marker := searchresult.Split(got)
	wantEntries := strings.Repeat("x\n", 4_999) + "x"
	if !truncated || shown != wantEntries || strings.Contains(marker, "\n") {
		t.Fatalf("partial line summary survived: truncated=%v, shown=%d runes, notes=%q", truncated, utf8.RuneCountInString(shown), marker)
	}
	assertRemovedRunes(t, marker, utf8.RuneCountInString(assembled)-utf8.RuneCountInString(wantEntries))
}

// The marker's numeric field, not its English wording, describes the cut.
func assertRemovedRunes(t *testing.T, marker string, want int) {
	t.Helper()
	fields := strings.FieldsFunc(marker, func(r rune) bool { return !unicode.IsDigit(r) })
	if len(fields) != 1 {
		t.Fatalf("marker must describe one removal count: %q", marker)
	}
	got, err := strconv.Atoi(fields[0])
	if err != nil || got != want {
		t.Fatalf("removed runes = %s (%v), want %d, marker=%q", fields[0], err, want, marker)
	}
	if !strings.HasPrefix(marker, "[") || !strings.HasSuffix(marker, "]") {
		t.Fatalf("marker is not complete: %q", marker)
	}
}

func encodeMinimalPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestDispatchedResult_StructuredResultPreservesTextAndValue(t *testing.T) {
	t.Parallel()

	t.Run("success preserves exact output and structured value", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		wantVal := map[string]any{
			"items":     []string{"alpha", "beta"},
			"truncated": false,
		}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "structured_probe",
				Description: "Returns a structured result",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			ReadOnly: true,
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return StructuredResult{
					Output: "alpha\nbeta",
					Value:  wantVal,
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		res := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_ok",
			Name:      "structured_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if res.IsError {
			t.Fatalf("unexpected error: %v (%q)", res.Err, res.Output)
		}
		if res.Output != "alpha\nbeta" {
			t.Fatalf("Output = %q, want %q", res.Output, "alpha\nbeta")
		}
		if !reflect.DeepEqual(res.StructuredValue, wantVal) {
			t.Fatalf("StructuredValue = %#v, want %#v", res.StructuredValue, wantVal)
		}
		if res.BreakerHint != "" {
			t.Fatalf("BreakerHint = %q, want empty on first call", res.BreakerHint)
		}

		// Side-channel fields must carry json:"-" so JSON serialization omits them.
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatalf("json.Marshal(ExecResult): %v", err)
		}
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		for _, omitted := range []string{"StructuredValue", "ImageSourcePath", "BreakerHint"} {
			if _, exists := wire[omitted]; exists {
				t.Errorf("JSON output unexpectedly included %q: %s", omitted, raw)
			}
		}
	})

	t.Run("error with err!=nil preserves both Err and StructuredValue", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		sentinelErr := errors.New("tool_level_err")
		wantVal := map[string]any{"code": 429, "retry": true}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "mcp_err_probe",
				Description: "Returns StructuredResult alongside an error",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return StructuredResult{
					Output: "[MCP Error] rate limited",
					Value:  wantVal,
				}, sentinelErr
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		res := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_err",
			Name:      "mcp_err_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if !res.IsError {
			t.Fatal("IsError = false, want true")
		}
		if !errors.Is(res.Err, sentinelErr) {
			t.Fatalf("Err = %v, want %v", res.Err, sentinelErr)
		}
		if res.Output != "[MCP Error] rate limited" {
			t.Fatalf("Output = %q, want %q", res.Output, "[MCP Error] rate limited")
		}
		if !reflect.DeepEqual(res.StructuredValue, wantVal) {
			t.Fatalf("StructuredValue = %#v, want %#v", res.StructuredValue, wantVal)
		}
	})

	t.Run("ImageResult propagates ImageSourcePath and TextResult propagates StructuredValue", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		pngBytes := encodeMinimalPNG(t)
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "img_probe",
				Description: "Returns ImageResult with SourcePath",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return ImageResult{
					Text:       "[image: png]",
					Data:       pngBytes,
					MediaType:  "image/png",
					SourcePath: "assets/logo.png",
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register img_probe: %v", err)
		}

		imgRes := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_img",
			Name:      "img_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if imgRes.IsError {
			t.Fatalf("unexpected img error: %s", imgRes.Output)
		}
		if imgRes.ImageSourcePath != "assets/logo.png" {
			t.Fatalf("ImageSourcePath = %q, want %q", imgRes.ImageSourcePath, "assets/logo.png")
		}

		wantTextVal := map[string]any{"path": "a.txt", "offset": 1, "truncated": false}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "text_probe",
				Description: "Returns TextResult with StructuredValue",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return TextResult{
					Output:          "1\thello",
					FullOutput:      "1\thello",
					ReadStartLine:   1,
					ReadEndLine:     1,
					StructuredValue: wantTextVal,
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register text_probe: %v", err)
		}

		textRes := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_txt",
			Name:      "text_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if textRes.Output != "1\thello" || textRes.ReadStartLine != 1 || textRes.ReadEndLine != 1 {
			t.Fatalf("TextResult output/meta = %+v", textRes)
		}
		if !reflect.DeepEqual(textRes.StructuredValue, wantTextVal) {
			t.Fatalf("TextResult StructuredValue = %#v, want %#v", textRes.StructuredValue, wantTextVal)
		}

		wantStateVal := map[string]any{"stdout": "full output", "exit_code": 0}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "state_probe",
				Description: "Returns StateResult with StructuredValue",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return StateResult{
					Output:          "compact digest",
					State:           map[string]any{"job_id": "job_1"},
					StructuredValue: wantStateVal,
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register state_probe: %v", err)
		}

		stateRes := reg.ExecuteCall(t.Context(), nil, llm.ToolCallData{
			ID:        "call_state",
			Name:      "state_probe",
			Arguments: json.RawMessage(`{}`),
		})
		if stateRes.IsError {
			t.Fatalf("state_probe error: %s", stateRes.Output)
		}
		if stateRes.Output != "compact digest" {
			t.Fatalf("StateResult Output = %q, want %q", stateRes.Output, "compact digest")
		}
		if !reflect.DeepEqual(stateRes.StructuredValue, wantStateVal) {
			t.Fatalf("StateResult StructuredValue = %#v, want %#v", stateRes.StructuredValue, wantStateVal)
		}
		// Ensure StructuredValue stays json:"-" on StateResult.
		rawState, _ := json.Marshal(StateResult{Output: "ok", StructuredValue: wantStateVal})
		if strings.Contains(string(rawState), "StructuredValue") || strings.Contains(string(rawState), "full output") {
			t.Fatalf("StateResult JSON leaked StructuredValue: %s", string(rawState))
		}
	})

	t.Run("repetition breaker sets BreakerHint alongside appended Output nudge", func(t *testing.T) {
		t.Parallel()
		reg := NewRegistry()
		wantVal := map[string]any{"count": 1}
		if err := reg.Register(RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        "repeat_probe",
				Description: "Always returns the same structured result",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			ReadOnly: true,
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return StructuredResult{
					Output: "same-body",
					Value:  wantVal,
				}, nil
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		call := llm.ToolCallData{ID: "c1", Name: "repeat_probe", Arguments: json.RawMessage(`{}`)}
		r1 := reg.ExecuteCall(t.Context(), nil, call)
		if r1.BreakerHint != "" {
			t.Fatalf("call 1 BreakerHint = %q, want empty", r1.BreakerHint)
		}
		if r1.Output != "same-body" {
			t.Fatalf("call 1 Output = %q, want %q", r1.Output, "same-body")
		}

		call.ID = "c2"
		r2 := reg.ExecuteCall(t.Context(), nil, call)
		if r2.BreakerHint == "" {
			t.Fatalf("call 2 BreakerHint = empty, want non-empty repetition nudge")
		}
		if !IsBreakerNudge(r2.BreakerHint) {
			t.Fatalf("call 2 BreakerHint %q does not satisfy IsBreakerNudge", r2.BreakerHint)
		}
		if !strings.HasSuffix(r2.Output, "\n\n"+r2.BreakerHint) {
			t.Fatalf("call 2 Output %q does not end with BreakerHint %q", r2.Output, r2.BreakerHint)
		}
		if !reflect.DeepEqual(r2.StructuredValue, wantVal) {
			t.Fatalf("call 2 StructuredValue = %#v, want %#v", r2.StructuredValue, wantVal)
		}
	})
}
