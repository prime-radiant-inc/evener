package apptranscript

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// toolCall describes one tool result to write into a fixture transcript: the tool
// that produced it, whether the result itself errored, and the process exit
// code its ToolState carries (nil for a tool that has none).
type toolCall struct {
	tool     string
	isError  bool
	exitCode *int64
}

// writeToolCallTranscript writes one ASSISTANT entry announcing the calls
// followed by one TOOL_RESULTS entry carrying their results, per element of
// `rounds`. That is the real on-disk shape: a tool result's name is resolvable
// from its own record, and also from the announcing call it answers.
func writeToolCallTranscript(t testing.TB, rounds [][]toolCall) string {
	t.Helper()
	var turns []schema.Turn
	callID := 0
	for roundIndex, round := range rounds {
		announce := llm.Message{Role: llm.RoleAssistant}
		results := llm.Message{Role: llm.RoleTool}
		for _, c := range round {
			callID++
			id := "call_" + itoa(callID)
			announce.Content = append(announce.Content, llm.ContentPart{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: id, Name: c.tool, Arguments: json.RawMessage(`{}`)},
			})
			result := &llm.ToolResultData{ToolCallID: id, Name: c.tool, Content: "output", IsError: c.isError}
			if c.exitCode != nil {
				state, err := json.Marshal(map[string]any{"exit_code": *c.exitCode})
				if err != nil {
					t.Fatal(err)
				}
				result.ToolState = state
			}
			results.Content = append(results.Content, llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: result})
		}
		stamp := time.Unix(1_700_000_000+int64(roundIndex*2), 0).UTC()
		turns = append(turns, schema.Turn{
			Kind: schema.TurnAssistant, Message: announce, Timestamp: stamp,
		}, schema.Turn{
			Kind: schema.TurnToolResults, Message: results, Timestamp: stamp,
		})
	}
	return writeProjectionFixture(t, transcript.Header{SessionID: "failures"}, turns...)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf []byte
	for n > 0 {
		buf = append([]byte{byte('0' + n%10)}, buf...)
		n /= 10
	}
	return string(buf)
}

func requireFailedToolCalls(t testing.TB, cache *TurnCache, path string, fromEntryOrdinal int) int {
	t.Helper()
	got, err := cache.FailedToolCallsFromFile(path, testMaxLineBytes, fromEntryOrdinal)
	if err != nil {
		t.Fatalf("FailedToolCallsFromFile: %v", err)
	}
	return got
}

// stripResultNames rewrites every tool_result's own `name` to empty, leaving
// only the announcing tool_call to resolve it from — the shape a producer that
// omits the redundant name writes.
func stripResultNames(t testing.TB, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, line := range splitLines(data) {
		if len(line) == 0 {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if turn, ok := rec["turn"].(map[string]any); ok {
			if msg, ok := turn["message"].(map[string]any); ok {
				if content, ok := msg["content"].([]any); ok {
					for _, part := range content {
						p, ok := part.(map[string]any)
						if !ok {
							continue
						}
						if result, ok := p["tool_result"].(map[string]any); ok {
							delete(result, "name")
						}
					}
				}
			}
		}
		encoded, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, encoded...)
		out = append(out, '\n')
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

func splitLines(data []byte) [][]byte {
	var lines [][]byte
	start := 0
	for i, b := range data {
		if b == '\n' {
			lines = append(lines, data[start:i])
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, data[start:])
	}
	return lines
}

type failedToolCallsRow struct {
	name             string
	rounds           [][]toolCall
	fromEntryOrdinal int
	stripResultNames bool
	want             int
}

func TestFailedToolCallsFromFile(t *testing.T) {
	exitZero := int64(0)
	exitOne := int64(1)
	exit127 := int64(127)
	exit254 := int64(254)
	for _, tc := range []failedToolCallsRow{
		{
			name: "counts_every_failure_in_the_transcript",
			rounds: [][]toolCall{
				{{tool: "shell", exitCode: &exitZero}},
				{{tool: "read_file", isError: true}},
				// A nonzero exit alone is NOT a failure (Jesse, 2026-10-16).
				{{tool: "shell", exitCode: &exitOne}, {tool: "grep", isError: true}},
				{{tool: "grep"}},
				{{tool: "shell", exitCode: &exit127}},
			},
			want: 2,
		},
		{
			// A clean session is a real measurement, not an absence: the
			// transcript records every tool result and none of them failed.
			name: "reports_zero_for_a_clean_session",
			rounds: [][]toolCall{
				{{tool: "shell", exitCode: &exitZero}},
				{{tool: "read_file"}},
			},
			want: 0,
		},
		{
			name:   "ignores_a_nonzero_shell_exit_even_though_the_tool_result_is_clean",
			rounds: [][]toolCall{{{tool: "shell", exitCode: &exit254}}},
			want:   0,
		},
		{
			name:   "counts_an_errored_shell_result",
			rounds: [][]toolCall{{{tool: "shell", isError: true, exitCode: &exitOne}}},
			want:   1,
		},
		{
			name:   "ignores_an_exit_code_on_a_non_shell_tool",
			rounds: [][]toolCall{{{tool: "read_file", exitCode: &exitOne}}},
			want:   0,
		},
		{
			name:   "ignores_a_shell_call_with_no_exit_code_recorded",
			rounds: [][]toolCall{{{tool: "shell"}}},
			want:   0,
		},
		{
			name: "counts_an_errored_result_on_every_shell_alias",
			rounds: [][]toolCall{{
				{tool: "shell", isError: true},
				{tool: "exec_command", isError: true},
				{tool: "run_shell_command", isError: true},
			}},
			want: 3,
		},
		{
			name:   "ignores_a_communicate_result",
			rounds: [][]toolCall{{{tool: "communicate", isError: true}}},
			want:   0,
		},
		{
			name: "resolves_an_unnamed_result_from_the_call_that_announced_it",
			rounds: [][]toolCall{{
				{tool: "read_file", isError: true},
				{tool: "communicate", isError: true},
			}},
			stripResultNames: true,
			want:             1,
		},
		{
			name: "skips_the_inherited_fork_prefix",
			rounds: [][]toolCall{
				{{tool: "read_file", isError: true}}, // entries 1-2: the parent's
				{{tool: "read_file", isError: true}}, // entries 3-4: the parent's
				{{tool: "read_file", isError: true}}, // entries 5-6: the child's own
			},
			fromEntryOrdinal: 5,
			want:             1,
		},
		{
			name:             "reports_zero_for_an_empty_own_span",
			rounds:           [][]toolCall{{{tool: "read_file", isError: true}}},
			fromEntryOrdinal: 99,
			want:             0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeToolCallTranscript(t, tc.rounds)
			if tc.stripResultNames {
				stripResultNames(t, path)
			}
			if got := requireFailedToolCalls(t, NewTurnCache(), path, tc.fromEntryOrdinal); got != tc.want {
				t.Fatalf("failed tool calls = %d, want %d", got, tc.want)
			}
		})
	}
}
