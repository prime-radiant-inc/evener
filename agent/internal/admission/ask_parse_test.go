package admission

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestParseAskQuestions covers the semantic rule schema validation cannot
// express (at most one recommended option per question) and the tolerant
// shapes restore feeds it.
func TestParseAskQuestions(t *testing.T) {
	t.Parallel()
	ask := func(options ...any) map[string]any {
		return map[string]any{"questions": []any{map[string]any{"question": "Which?", "options": options}}}
	}
	tests := []struct {
		name    string
		args    map[string]any
		want    []AskQuestion
		wantErr bool
	}{
		{name: "empty questions", args: map[string]any{"questions": []any{}}},
		{name: "missing questions", args: map[string]any{}},
		{
			name: "question without header",
			args: ask(map[string]any{"label": "A"}),
			want: []AskQuestion{{Question: "Which?", Options: []string{"A"}}},
		},
		{
			name: "one recommended option is accepted",
			args: ask(map[string]any{"label": "A", "recommended": true}, map[string]any{"label": "B"}),
			want: []AskQuestion{{Question: "Which?", Options: []string{"A", "B"}}},
		},
		{
			name:    "two recommended options are rejected",
			args:    ask(map[string]any{"label": "A", "recommended": true}, map[string]any{"label": "B", "recommended": true}),
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseAskQuestions(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseAskQuestions err = %v, wantErr %v", err, tc.wantErr)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("ParseAskQuestions = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i].Header != tc.want[i].Header || got[i].Question != tc.want[i].Question || !slices.Equal(got[i].Options, tc.want[i].Options) {
					t.Fatalf("question %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// askToolCallContent builds llm.ContentPart entries for tool calls.
func askToolCallContent(id, name string, args map[string]any) llm.ContentPart {
	raw, _ := json.Marshal(args)
	return rawAskToolCallContent(id, name, raw)
}

func rawAskToolCallContent(id, name string, raw json.RawMessage) llm.ContentPart {
	return llm.ContentPart{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: id, Name: name, Arguments: raw, Type: "function"},
	}
}

func askToolResultContent(id, name string, isError bool) llm.ContentPart {
	return llm.ContentPart{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{ToolCallID: id, Name: name, IsError: isError},
	}
}

func askAssistantTurn(calls ...llm.ContentPart) schema.Turn {
	return schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Content: calls}}
}

func askToolResultsTurn(results ...llm.ContentPart) schema.Turn {
	return schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Content: results}}
}

// TestQuestionsFromAskCalls covers the backward scan from a tool-results turn
// to the assistant turn that made the calls, and which calls it keeps.
func TestQuestionsFromAskCalls(t *testing.T) {
	t.Parallel()
	valid := []AskQuestion{{Header: "DB choice", Question: "Which datastore for the ingest path?", Options: []string{"Postgres", "SQLite"}}}
	oneRecommended := map[string]any{"questions": []any{map[string]any{
		"question": "Which?",
		"options": []any{
			map[string]any{"label": "A", "recommended": true},
			map[string]any{"label": "B"},
		},
	}}}
	bothForms := map[string]any{
		"questions": []any{map[string]any{}},
		"question":  "Which?",
	}
	tests := []struct {
		name    string
		history []schema.Turn
		idx     int
		callIDs map[string]bool
		want    []AskQuestion
	}{
		{
			name: "keeps the wanted ask_user call, skips unparseable JSON, other tools and unwanted calls",
			history: []schema.Turn{
				askAssistantTurn(
					askToolCallContent("call_good", "ask_user", agenttest.AskUserArgsValid()),
					rawAskToolCallContent("call_bad", "ask_user", json.RawMessage(`not valid json`)),
					askToolCallContent("call_other", "communicate", agenttest.AskUserArgsValid()),
					askToolCallContent("call_unwanted", "ask_user", agenttest.AskUserArgsValid()),
				),
				askToolResultsTurn(
					askToolResultContent("call_good", "ask_user", false),
					askToolResultContent("call_bad", "ask_user", false),
					askToolResultContent("call_other", "communicate", false),
					askToolResultContent("call_unwanted", "ask_user", false),
				),
			},
			idx:     1,
			callIDs: map[string]bool{"call_good": true, "call_bad": true, "call_other": true},
			want:    valid,
		},
		{
			name:    "no preceding assistant turn",
			history: []schema.Turn{askToolResultsTurn(askToolResultContent("call1", "ask_user", false))},
			idx:     0,
			callIDs: map[string]bool{"call1": true},
		},
		{
			name: "call to a tool other than ask_user",
			history: []schema.Turn{
				askAssistantTurn(askToolCallContent("call1", "communicate", agenttest.AskUserArgsValid())),
				askToolResultsTurn(askToolResultContent("call1", "ask_user", false)),
			},
			idx:     1,
			callIDs: map[string]bool{"call1": true},
		},
		{
			name: "arguments that fail normalization",
			history: []schema.Turn{
				askAssistantTurn(askToolCallContent("call1", "ask_user", bothForms)),
				askToolResultsTurn(askToolResultContent("call1", "ask_user", false)),
			},
			idx:     1,
			callIDs: map[string]bool{"call1": true},
		},
		{
			name: "duplicate option labels",
			history: []schema.Turn{
				askAssistantTurn(askToolCallContent("call1", "ask_user", agenttest.AskUserArgsDuplicateLabels())),
				askToolResultsTurn(askToolResultContent("call1", "ask_user", false)),
			},
			idx:     1,
			callIDs: map[string]bool{"call1": true},
		},
		{
			name: "two recommended options",
			history: []schema.Turn{
				askAssistantTurn(askToolCallContent("call1", "ask_user", agenttest.AskUserArgsTwoRecommended())),
				askToolResultsTurn(askToolResultContent("call1", "ask_user", false)),
			},
			idx:     1,
			callIDs: map[string]bool{"call1": true},
		},
		{
			name: "one recommended option",
			history: []schema.Turn{
				askAssistantTurn(askToolCallContent("call1", "ask_user", oneRecommended)),
				askToolResultsTurn(askToolResultContent("call1", "ask_user", false)),
			},
			idx:     1,
			callIDs: map[string]bool{"call1": true},
			want:    []AskQuestion{{Question: "Which?", Options: []string{"A", "B"}}},
		},
		{
			name: "skips non-assistant turns between the calls and the results",
			history: []schema.Turn{
				askAssistantTurn(askToolCallContent("call1", "ask_user", agenttest.AskUserArgsValid())),
				{Kind: schema.TurnSystem},
				askToolResultsTurn(askToolResultContent("call1", "ask_user", false)),
			},
			idx:     2,
			callIDs: map[string]bool{"call1": true},
			want:    valid,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := questionsFromAskCalls(tc.history, tc.idx, tc.callIDs); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("questionsFromAskCalls = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestQuestionsFromAskCallsOutsideHistory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		history []schema.Turn
		index   int
	}{
		{name: "at-end", history: []schema.Turn{{Kind: schema.TurnUserInput}}, index: 1},
		{name: "empty", index: 0},
		{name: "before-start", history: []schema.Turn{{Kind: schema.TurnUserInput}}, index: -1},
		{name: "past-end", history: []schema.Turn{{Kind: schema.TurnUserInput}}, index: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := questionsFromAskCalls(tc.history, tc.index, map[string]bool{"x": true}); got != nil {
				t.Fatalf("questions from absent result: %+v", got)
			}
		})
	}
}
