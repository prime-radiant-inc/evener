package admission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/askargs"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// TestParseAskUserCallArgumentsBatchForm checks that a batch-form ask_user
// call's raw arguments (as events.ToolCallStartData.ArgumentsJSON captures
// them, before askargs.NormalizeAskUserArgs runs) parse into full questions, including
// each option's detail text — the piece AskQuestion and PendingQuestion
// deliberately omit, per session_tools_ask.go's own doc comments.
func TestParseAskUserCallArgumentsBatchForm(t *testing.T) {
	raw := `{"questions":[{"header":"DB choice","question":"Which database?","options":[{"label":"Postgres","description":"Battle-tested, relational"},{"label":"SQLite","description":"Zero ops, embedded"}]}]}`
	got, err := ParseAskUserCallArguments([]byte(raw))
	if err != nil {
		t.Fatalf("ParseAskUserCallArguments: %v", err)
	}
	want := []schema.AskUserQuestion{
		{
			Header:   "DB choice",
			Question: "Which database?",
			Options: []schema.AskUserOption{
				{Label: "Postgres", Description: "Battle-tested, relational"},
				{Label: "SQLite", Description: "Zero ops, embedded"},
			},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// TestParseAskUserCallArgumentsCarriesOptionalFields: a responder answers
// on the user's behalf, so it needs everything the model put in the call:
// whether several options may be chosen, the model's recommendation, why the
// answer matters, and the fallback it would take unanswered.
func TestParseAskUserCallArgumentsCarriesOptionalFields(t *testing.T) {
	raw := `{"questions":[{"question":"Which regions?","multi_select":true,"why":"Sets where we deploy.","if_unanswered":"Deploy to us-east only.","options":[{"label":"us-east","description":"Primary","recommended":true},{"label":"eu-west","description":"Secondary"}]}]}`
	got, err := ParseAskUserCallArguments([]byte(raw))
	if err != nil {
		t.Fatalf("ParseAskUserCallArguments: %v", err)
	}
	want := []schema.AskUserQuestion{
		{
			Question:     "Which regions?",
			MultiSelect:  true,
			Why:          "Sets where we deploy.",
			IfUnanswered: "Deploy to us-east only.",
			Options: []schema.AskUserOption{
				{Label: "us-east", Description: "Primary", Recommended: true},
				{Label: "eu-west", Description: "Secondary"},
			},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// TestParseAskUserCallArgumentsShorthandForm checks that the single-question
// shorthand (question+options at top level, no "questions" array) is
// normalized the same way the live tool call is before it parses — a model
// can use either form.
func TestParseAskUserCallArgumentsShorthandForm(t *testing.T) {
	raw := `{"question":"Ship today?","options":[{"label":"Yes","description":"Ready now"},{"label":"No","description":"Needs more time"}]}`
	got, err := ParseAskUserCallArguments([]byte(raw))
	if err != nil {
		t.Fatalf("ParseAskUserCallArguments: %v", err)
	}
	if len(got) != 1 || got[0].Question != "Ship today?" || len(got[0].Options) != 2 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Options[0].Description != "Ready now" {
		t.Fatalf("option description lost: %+v", got[0].Options[0])
	}
}

// TestParseAskUserCallArgumentsLegacyDetailKey: calls recorded before the
// 2026-12-04 rename keep the old `detail` key in their stored arguments, so
// the canonical `description` wins and `detail` is the legacy fallback a
// restored pre-rename pending ask reads.
func TestParseAskUserCallArgumentsLegacyDetailKey(t *testing.T) {
	raw := `{"questions":[{"question":"Ship today?","options":[{"label":"Yes","detail":"Ready now"},{"label":"No","description":"Needs more time"}]}]}`
	got, err := ParseAskUserCallArguments([]byte(raw))
	if err != nil {
		t.Fatalf("ParseAskUserCallArguments: %v", err)
	}
	if got[0].Options[0].Description != "Ready now" {
		t.Fatalf("legacy detail key lost: %+v", got[0].Options[0])
	}
	if got[0].Options[1].Description != "Needs more time" {
		t.Fatalf("canonical description key lost: %+v", got[0].Options[1])
	}
}

// TestParseAskUserCallArgumentsInvalidJSON: malformed arguments are an
// error, not a silent empty result — a caller (the ask-responder loop) must
// be able to tell "nothing was pending" apart from "the call's own
// arguments were unparseable".
func TestParseAskUserCallArgumentsInvalidJSON(t *testing.T) {
	if _, err := ParseAskUserCallArguments([]byte("not json")); err == nil {
		t.Fatal("want an error for invalid JSON")
	}
}

// TestParseAskUserCallArgumentsSemanticViolation propagates
// askargs.NormalizeAskUserArgs/ParseAskQuestions-style semantic errors (duplicate
// labels), the same rule the live Exec enforces.
func TestParseAskUserCallArgumentsSemanticViolation(t *testing.T) {
	raw := `{"questions":[{"question":"Which?","options":[{"label":"A","description":"x"},{"label":"A","description":"y"}]}]}`
	if _, err := ParseAskUserCallArguments([]byte(raw)); err == nil {
		t.Fatal("want an error for duplicate option labels")
	}
}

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

// The pending-question owner keeps the live ask set, the answer pause and the
// hold decisions that sample them together. These decisions must agree without
// reaching back into Session.
func TestPendingQuestionsProjectsLiveSetAndCombinedHolds(t *testing.T) {
	t.Parallel()
	var p PendingQuestions
	excerpt, state := p.Snapshot("session-instance", "boot-7")
	if excerpt != nil || state.Version != 1 || state.InstanceID != "session-instance" || state.BootGeneration != "boot-7" ||
		state.Revision != 0 || len(state.Calls) != 0 || state.CompositeTotal != 0 || state.CalllessCount != 0 {
		t.Fatalf("empty snapshot = (%+v, %+v)", excerpt, state)
	}
	if p.HasQuestions() || p.HasPendingAskOrAnswer() || p.HasPendingAnswerPrompt() || p.BlocksIdle() {
		t.Fatal("empty owner holds a question or answer")
	}

	args, err := json.Marshal(agenttest.AskUserArgsValid())
	if err != nil {
		t.Fatal(err)
	}
	p.AppendCall([]AskQuestion{{
		Header:   "DB choice",
		Question: "Which datastore for the ingest path?",
		Options:  []string{"Postgres", "SQLite"},
	}}, args, "turn-q1", "call-1")
	p.SetAwaitingAnswer(true, "turn-await")

	if got := len(p.Questions()); got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}
	if !p.HasQuestions() || !p.HasPendingAskOrAnswer() || !p.HasPendingAnswerPrompt() || !p.BlocksIdle() {
		t.Fatal("combined pending ask and awaiting answer holds are incomplete")
	}
	if awaiting, turnID := p.AwaitingAnswerState(); !awaiting || turnID != "turn-await" {
		t.Fatalf("awaitingAnswerState = (%t, %q), want (true, %q)", awaiting, turnID, "turn-await")
	}
	if askAwaiting, awaitingAnswer := p.DrainGates(false); !askAwaiting || !awaitingAnswer {
		t.Fatalf("combined drainGates = (%t, %t), want both holds", askAwaiting, awaitingAnswer)
	}
	if got := p.AskTurnIDs(); !slices.Equal(got, []string{"turn-q1"}) {
		t.Fatalf("askTurnIDs = %v, want [turn-q1]", got)
	}
	if got := p.AnswerTurnIDs(); !slices.Equal(got, []string{"turn-q1", "turn-await"}) {
		t.Fatalf("answerTurnIDs = %v, want [turn-q1 turn-await]", got)
	}
	if got := p.AppendAwaitingAnswerLink([]string{"turn-q1"}, "turn-await"); !slices.Equal(got, []string{"turn-q1"}) {
		t.Fatalf("answer link excluding active execution = %v", got)
	}
	if got := p.AppendAwaitingAnswerLink([]string{"turn-q1"}, "turn-other"); !slices.Equal(got, []string{"turn-q1", "turn-await"}) {
		t.Fatalf("answer link = %v", got)
	}
	if p.ClearAwaitingAnswerIfNoQuestions() {
		t.Fatal("clearing awaiting answer dropped the pause while a question is pending")
	}
	if got := p.AwaitingOriginFor(true, "turn-other"); got != "" {
		t.Fatalf("awaitingOriginFor with pending ask = %q, want empty", got)
	}
	if got := p.AwaitingOriginFor(true, "turn-await"); got != "" {
		t.Fatalf("awaitingOriginFor(same turn) = %q, want empty", got)
	}

	p.Replace(nil)
	if p.HasQuestions() || !p.HasPendingAskOrAnswer() || !p.HasPendingAnswerPrompt() || !p.BlocksIdle() {
		t.Fatal("awaiting-only owner lost its hold")
	}
	if got := p.AwaitingOriginFor(true, "turn-other"); got != "turn-await" {
		t.Fatalf("awaiting-only origin = %q, want %q", got, "turn-await")
	}
	if got := p.AwaitingOriginFor(true, "turn-await"); got != "" {
		t.Fatalf("awaiting-only origin for same turn = %q, want empty", got)
	}
	if askAwaiting, awaitingAnswer := p.DrainGates(true); askAwaiting || !awaitingAnswer {
		t.Fatalf("awaiting-only drainGates = (%t, %t), want answer hold only", askAwaiting, awaitingAnswer)
	}
	if !p.ClearAwaitingAnswerIfNoQuestions() {
		t.Fatal("clearing awaiting answer left the pause in place without pending questions")
	}
	if p.HasPendingAskOrAnswer() || p.HasPendingAnswerPrompt() || p.BlocksIdle() {
		t.Fatal("cleared awaiting-only owner still holds")
	}

	p.SetAwaitingAnswer(true, "turn-await")
	p.SetAwaitingAnswer(false, "ignored-turn")
	if awaiting, turnID := p.AwaitingAnswerState(); awaiting || turnID != "" {
		t.Fatalf("cleared awaitingAnswerState = (%t, %q), want (false, empty)", awaiting, turnID)
	}
	if askAwaiting, awaitingAnswer := p.DrainGates(true); !askAwaiting || awaitingAnswer {
		t.Fatalf("unparseable ask drainGates = (%t, %t), want ask hold only", askAwaiting, awaitingAnswer)
	}
}

func TestPendingQuestionsResolutionKeepsLiveCallArgumentsAndIdentity(t *testing.T) {
	t.Parallel()
	var p PendingQuestions
	args1, err := json.Marshal(agenttest.AskUserArgsValid())
	if err != nil {
		t.Fatal(err)
	}
	args2, err := json.Marshal(agenttest.AskUserArgsTwoQuestions())
	if err != nil {
		t.Fatal(err)
	}
	p.AppendCall([]AskQuestion{{
		Header:   "DB choice",
		Question: "Which datastore for the ingest path?",
		Options:  []string{"Postgres", "SQLite"},
	}}, args1, "turn-1", "call-1")
	p.AppendCall([]AskQuestion{
		{Header: "DB choice", Question: "Which datastore for the ingest path?", Options: []string{"Postgres", "SQLite"}},
		{Header: "Naming", Question: "What should the ingest job be called?", Options: []string{"Ingest", "Importer"}},
	}, args2, "turn-2", "call-2")
	p.SetAwaitingAnswer(true, "turn-await")

	excerpt, state := p.Snapshot("instance-1", "boot-9")
	if excerpt == nil || excerpt.Count != 3 || excerpt.Complete == nil || *excerpt.Complete || excerpt.Truncated == nil || *excerpt.Truncated ||
		state.InstanceID != "instance-1" || state.BootGeneration != "boot-9" || state.Revision != 2 ||
		state.CompositeTotal != 2 || len(state.Calls) != 2 || state.Calls[0].CallID != "call-1" || state.Calls[1].CallID != "call-2" {
		t.Fatalf("snapshot = (%+v, %+v)", excerpt, state)
	}
	gotArgs := p.Arguments()
	if len(gotArgs) != 2 || !bytes.Equal(gotArgs[0], args1) || !bytes.Equal(gotArgs[1], args2) {
		t.Fatalf("arguments = %q", gotArgs)
	}
	gotArgs[0][0] = 'x'
	if again := p.Arguments(); !bytes.Equal(again[0], args1) {
		t.Fatal("arguments snapshot aliases the owner")
	}

	revision := p.revision
	p.ClearResolution(&schema.AskResolution{Calls: []appwire.PendingAskCall{{TurnID: "turn-1", CallID: "call-1"}}})
	if awaiting, _ := p.AwaitingAnswerState(); awaiting {
		t.Fatal("resolving resolution left the awaiting answer pause")
	}
	if got := len(p.Questions()); got != 2 {
		t.Fatalf("surviving questions = %d, want 2", got)
	}
	if p.revision != revision+1 {
		t.Fatalf("revision after partial resolution = %d, want %d", p.revision, revision+1)
	}
	if got := p.Arguments(); len(got) != 1 || !bytes.Equal(got[0], args2) {
		t.Fatalf("surviving arguments = %q, want the live second call", got)
	}
	_, state = p.Snapshot("instance-1", "boot-9")
	if len(state.Calls) != 1 || state.Calls[0] != (appwire.PendingAskCall{TurnID: "turn-2", CallID: "call-2"}) || state.Revision != revision+1 {
		t.Fatalf("snapshot after partial resolution = %+v", state)
	}

	p.SetAwaitingAnswer(true, "turn-await-2")
	revision = p.revision
	p.ClearResolution(&schema.AskResolution{Calls: []appwire.PendingAskCall{{TurnID: "turn-missing", CallID: "call-missing"}}})
	if awaiting, _ := p.AwaitingAnswerState(); awaiting {
		t.Fatal("nonmatching resolution left the awaiting answer pause")
	}
	if len(p.Questions()) != 2 || p.revision != revision {
		t.Fatalf("nonmatching resolution changed pending set: count=%d revision=%d want revision=%d", len(p.Questions()), p.revision, revision)
	}
	if got := p.Arguments(); len(got) != 1 || !bytes.Equal(got[0], args2) {
		t.Fatalf("nonmatching resolution changed live arguments: %q", got)
	}

	p.RebindCallID("call-2", "real-2")
	if p.revision != revision+1 {
		t.Fatalf("revision after rebind = %d, want %d", p.revision, revision+1)
	}
	_, state = p.Snapshot("instance-1", "boot-9")
	if len(state.Calls) != 1 || state.Calls[0] != (appwire.PendingAskCall{TurnID: "turn-2", CallID: "real-2"}) {
		t.Fatalf("snapshot after rebind = %+v", state)
	}
	if got := p.Arguments(); len(got) != 1 || !bytes.Equal(got[0], args2) {
		t.Fatalf("rebind changed live arguments: %q", got)
	}

	p.Replace([]AskQuestion{{TurnID: "restored", CallID: "restored-call", Question: "Restored?"}})
	if got := p.Arguments(); len(got) != 0 {
		t.Fatalf("replace kept stale live arguments: %q", got)
	}
	_, state = p.Snapshot("instance-1", "boot-9")
	if len(state.Calls) != 1 || state.Calls[0] != (appwire.PendingAskCall{TurnID: "restored", CallID: "restored-call"}) {
		t.Fatalf("snapshot after replace = %+v", state)
	}

	p.Replace([]AskQuestion{{Question: "legacy one"}, {Question: "legacy two"}})
	p.ClearResolution(&schema.AskResolution{LegacyCount: 1})
	if got := len(p.Questions()); got != 1 {
		t.Fatalf("legacy resolution left %d questions, want 1", got)
	}
	p.ClearResolution(nil)
	if len(p.Questions()) != 0 || p.HasPendingAskOrAnswer() || len(p.Arguments()) != 0 {
		t.Fatalf("nil resolution left count=%d holds=%t args=%q", len(p.Questions()), p.HasPendingAskOrAnswer(), p.Arguments())
	}
}

// An ask round whose arguments cannot be parsed still owns the awaiting
// projection, with no questions to rebuild.
func TestRestoreAskRoundWithUnparseableArgumentsKeepsTheRoundWithoutQuestions(t *testing.T) {
	badJSON := llm.ToolCallData{ID: "bad-json", Name: "ask_user", Arguments: json.RawMessage(`{`)}
	duplicateLabels := llm.ToolCallData{ID: "bad-sem", Name: "ask_user", Arguments: json.RawMessage(`{"questions":[{"options":[{"label":"x"},{"label":"x"}]}]}`)}
	other := llm.ToolCallData{ID: "other", Name: "communicate", Arguments: json.RawMessage(`{}`)}
	history := []schema.Turn{
		restoreAssistantTurn(other, badJSON, duplicateLabels),
		restoreToolResultsTurn(restoreToolResult("bad-json", "ask_user"), restoreToolResult("bad-sem", "ask_user")),
	}
	pending, isAskRound := deriveRestoredAskPending(history, 0, nil)
	if !isAskRound || len(pending) != 0 {
		t.Fatalf("restored asks = %#v, ask round %v, want an ask round with no questions", pending, isAskRound)
	}
}

// TestDeriveRestoredAskPending_FailedAskPairNeverCollects pins the derivation
// rule that makes the #2057 phantom impossible for every fold interleaving:
// pending questions rebuild exclusively from a tool-results turn carrying a
// completed, non-error ask_user result (a posted question awaiting its
// answer). A failed ask leaves either no results turn at all (its record
// rolled back) or an error placeholder, and the assistant turn alone never
// collects -- so no transcript a rewrite tail can produce resurrects a failed
// ask as pending. Both shapes a failed ask pair can leave behind a fold's
// markers must derive idle and empty.
func TestDeriveRestoredAskPending_FailedAskPairNeverCollects(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	askTurn := schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &ask}},
	})
	base := []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nsummary\n[END SUMMARY]")),
		schema.NewTurn(schema.TurnUserInput, llm.User("which db should we use?")),
		askTurn,
	}
	errorResults := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: "ask1", Name: "ask_user", Content: "interrupted", IsError: true},
		}},
	})

	for name, history := range map[string][]schema.Turn{
		"no-results-turn":   base,
		"error-placeholder": append(append([]schema.Turn{}, base...), errorResults),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pending, isAskRound := deriveRestoredAskPending(history, 0, nil)
			if len(pending) != 0 || isAskRound {
				t.Fatalf("deriveRestoredAskPending = %d pending (isAskRound=%v), want 0: a failed ask has no completed non-error ask_user result to collect from", len(pending), isAskRound)
			}
			if got, _, _ := DeriveRestoredState(history, 0, nil); got != appwire.SessionStateIdle {
				t.Fatalf("DeriveRestoredState = %q, want %q", got, appwire.SessionStateIdle)
			}
		})
	}
}

// TestRoundEntryResolvesAskBoundary_SkipsBookkeepingTurnsToFindTheRealEntry
// covers a RoboRev #1907 round-2 Medium: roundEntryResolvesAskBoundary's
// backward walk only skips TurnAssistant/TurnToolResults on its way to the
// round's entry turn, so a non-decisive bookkeeping turn interleaved between
// them (TurnEnvironment, TurnNotesContext, TurnCheckpoint, TurnSummary,
// TurnModelSwitch, TurnHookCompleted, TurnSystem, or an unrelated non-carrier
// TurnFailure) is misread as the entry itself: turnResolvesAskBoundary's
// default case reports false for every one of these kinds, so the walk stops
// there and reports "did not resolve" even when the REAL entry turn, one
// step further back, is a genuine resolving TurnUserInput. The outer scan
// (deriveRestoredAskPending/DeriveRestoredState) already treats these same
// kinds as transparent pass-through (turnResolvesAskBoundary's own doc: "does
// not resolve... the round it happened to may have posted real content...
// still ahead in the scan"); the entry walk must match it. Builds a minimal
// history with a TurnEnvironment turn sitting between a resolving
// TurnUserInput entry and the round's own TurnAssistant/TurnToolResults pair.
func TestRoundEntryResolvesAskBoundary_SkipsBookkeepingTurnsToFindTheRealEntry(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("which db should we use?")),
		schema.NewTurn(schema.TurnEnvironment, llm.User("cwd: /repo")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("checking the schema")),
		schema.NewTurn(schema.TurnToolResults, llm.User("tool result")),
	}
	if !roundEntryResolvesAskBoundary(history, 3, 0, nil) {
		t.Fatal("roundEntryResolvesAskBoundary = false, want true (the real entry is a resolving TurnUserInput one step past the TurnEnvironment bookkeeping turn)")
	}
}

func TestRoundEntryResolvesAskBoundary_SkipsNonCarrierFailureToFindTheRealEntry(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("which db should we use?")),
		{Kind: schema.TurnFailure, Message: llm.System("provider failed"), Error: &schema.TurnFailureInfo{Message: "provider failed"}},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("checking the schema")),
		schema.NewTurn(schema.TurnToolResults, llm.User("tool result")),
	}
	if !roundEntryResolvesAskBoundary(history, 3, 0, nil) {
		t.Fatal("roundEntryResolvesAskBoundary = false, want true (a non-carrier TurnFailure is transparent bookkeeping before the resolving TurnUserInput entry)")
	}
}

// TestTurnResolvesAskBoundaryRejectsAgentAuthoredInput covers which turns count
// as the person answering a pending question: an input an agent session
// recorded is not a reply, so it cannot settle the ask.
func TestTurnResolvesAskBoundaryRejectsAgentAuthoredInput(t *testing.T) {
	t.Parallel()
	input := func(text string, author schema.TranscriptAuthor, inherited bool) schema.Turn {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
		turn.Authorship = &schema.TranscriptAuthorship{Author: author, Inherited: inherited}
		return turn
	}
	for name, tc := range map[string]struct {
		turn schema.Turn
		want bool
	}{
		"agent authorship": {turn: input("delegated assignment", schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "agent-session"}, false), want: false},
		"human authorship": {turn: input("yes, ship it", schema.TranscriptAuthor{Kind: schema.TranscriptAuthorHuman}, false), want: true},
		"nil authorship":   {turn: schema.NewTurn(schema.TurnUserInput, llm.User("yes, ship it")), want: true},
		// The fork's inherited copy of an unstamped reply is still the reply
		// that settles the ask, on the same predicate replay keeps it by.
		"inherited unknown authorship": {turn: input("yes, ship it", schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}, true), want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := turnResolvesAskBoundary(tc.turn, nil); got != tc.want {
				t.Fatalf("turnResolvesAskBoundary(%s) = %t, want %t", tc.turn.Kind, got, tc.want)
			}
		})
	}
}

func restoreAssistantTurn(calls ...llm.ToolCallData) schema.Turn {
	parts := make([]llm.ContentPart, 0, len(calls))
	for i := range calls {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &calls[i]})
	}
	return schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: parts}}
}

func restoreToolResultsTurn(parts ...llm.ContentPart) schema.Turn {
	return schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: parts}}
}

func restoreToolResult(id, name string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: name, Content: name + " result"}}
}

// restoreCommunicateResult is a communicate call's completed result. The call
// the input accepted carries its end reason in its tool state; a call that
// lost the terminal capture (reason "") carries none.
func restoreCommunicateResult(id, acceptedReason string) llm.ContentPart {
	part := restoreToolResult(id, "communicate")
	if acceptedReason != "" {
		part.ToolResult.ToolState = json.RawMessage(fmt.Sprintf(`{"communicate_end_reason":%q}`, acceptedReason))
	}
	return part
}

// A communicate reply never restores as an unanswered question, whatever its
// end reason: only ask_user rounds hold the session in the awaiting state.
func TestRestoreFromCommunicateHistoryNeverAwaitsAnAsk(t *testing.T) {
	call := func(id, args string) llm.ToolCallData {
		return llm.ToolCallData{ID: id, Name: "communicate", Arguments: json.RawMessage(args), Type: "function"}
	}
	in := func(turnID string, turns ...schema.Turn) []schema.Turn {
		for i := range turns {
			turns[i].TurnID = turnID
		}
		return turns
	}
	const (
		done          = `{"message":"done","end_turn":true}`
		needsResponse = `{"message":"which?","end_turn":true,"end_reason":"needs_response"}`
	)
	user := schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("go")}
	steer := schema.Turn{Kind: schema.TurnSteering, Message: llm.User("job finished")}
	erroredNeedsResponse := restoreCommunicateResult("c1", "needs_response")
	erroredNeedsResponse.ToolResult.IsError = true
	otherToolEndReason := restoreToolResult("w1", "job_watch")
	otherToolEndReason.ToolResult.ToolState = json.RawMessage(`{"end_reason":"needs_response"}`)

	for _, tc := range []struct {
		name  string
		turns []schema.Turn
	}{
		{"plain reply", in("t1", user, restoreAssistantTurn(call("c1", done)), restoreToolResultsTurn(restoreCommunicateResult("c1", "done")))},
		{"waiting on work", in("t1", user, restoreAssistantTurn(call("c1", done)), restoreToolResultsTurn(restoreCommunicateResult("c1", "waiting_on_work")))},
		{"needs response", in("t1", user, restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response"), restoreToolResult("other", "other")))},
		{"needs response that lost the capture", in("t1", user, restoreAssistantTurn(call("c1", done), call("c2", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "done"), restoreCommunicateResult("c2", "")))},
		{"needs response a Stop hook carried past", in("t1",
			user,
			restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response")),
			restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "")),
		)},
		{"needs response whose hook context failed", in("t1", user, restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(erroredNeedsResponse))},
		{"an attempt recovery reran under the same TurnID", in("t1",
			user,
			restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response")),
			restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "done")),
		)},
		{"needs response in an earlier input", append(
			in("t1", user, restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response"))),
			in("t2", user, restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "done")))...,
		)},
		{"needs response before a notification-opened input", append(
			in("t1", user, restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response"))),
			in("t2", steer, restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "done")))...,
		)},
		{"another tool's end_reason state", in("t1", user, restoreAssistantTurn(call("c1", done)), restoreToolResultsTurn(restoreCommunicateResult("c1", "done"), otherToolEndReason))},
		{"history without turn ids reads only the decisive round", []schema.Turn{
			user,
			restoreAssistantTurn(call("c1", needsResponse)), restoreToolResultsTurn(restoreCommunicateResult("c1", "needs_response")),
			restoreAssistantTurn(call("c2", done)), restoreToolResultsTurn(restoreCommunicateResult("c2", "")),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if state, _, _ := DeriveRestoredState(tc.turns, 0, nil); state != appwire.SessionStateIdle {
				t.Fatalf("restored as %q, want %q", state, appwire.SessionStateIdle)
			}
			if pending, isAskRound := deriveRestoredAskPending(tc.turns, 0, nil); isAskRound || len(pending) != 0 {
				t.Fatalf("created ask state: pending=%#v isAskRound=%v", pending, isAskRound)
			}
		})
	}
}

type fakeAskHost struct {
	beginErr   error
	abortErr   error
	hasPartner bool
	released   bool
	recorded   []recordedAskCall
}

type recordedAskCall struct {
	parsed   []AskQuestion
	argsJSON []byte
}

func (f *fakeAskHost) BeginRetirementMutation(string) (func(), error) {
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	return func() { f.released = true }, nil
}

func (f *fakeAskHost) Abort(context.Context) error { return f.abortErr }
func (f *fakeAskHost) HasHumanPartner() bool       { return f.hasPartner }
func (f *fakeAskHost) RecordPendingAsk(_ context.Context, parsed []AskQuestion, argsJSON []byte) {
	f.recorded = append(f.recorded, recordedAskCall{parsed: parsed, argsJSON: append([]byte(nil), argsJSON...)})
}

func registerAndExecAsk(t *testing.T, host *fakeAskHost, args map[string]any) tool.ExecResult {
	t.Helper()
	reg := tool.NewRegistry()
	if err := RegisterAskTool(reg, func(r *tool.Registry, rt tool.RegisteredTool) error { return r.Register(rt) }, host, tool.DefaultResultToolName, false); err != nil {
		t.Fatalf("RegisterAskTool: %v", err)
	}
	return reg.ExecuteCall(context.Background(), nil, agenttest.AskUserCall("c1", args))
}

func TestRegisterAskTool_AbortError(t *testing.T) {
	t.Parallel()
	host := &fakeAskHost{abortErr: errors.New("closing"), hasPartner: true}
	res := registerAndExecAsk(t, host, agenttest.AskUserArgsValid())
	if !res.IsError {
		t.Fatalf("expected abort error, got result=%+v", res)
	}
	if !host.released {
		t.Fatal("expected retirement mutation release on abort error")
	}
	if len(host.recorded) != 0 {
		t.Fatalf("recorded pending ask despite abort error: %+v", host.recorded)
	}
}

func TestRegisterAskTool_NonInteractive(t *testing.T) {
	t.Parallel()
	host := &fakeAskHost{hasPartner: false}
	res := registerAndExecAsk(t, host, agenttest.AskUserArgsValid())
	if !res.IsError {
		t.Fatal("expected unavailable error for non-interactive session")
	}
	if !host.released {
		t.Fatal("expected retirement mutation release on unavailable error")
	}
	if len(host.recorded) != 0 {
		t.Fatalf("recorded pending ask without human partner: %+v", host.recorded)
	}
}

func TestAskUserAcceptsItsOwnErrorExample(t *testing.T) {
	t.Parallel()
	var example map[string]any
	if err := json.Unmarshal([]byte(askargs.MinimalExampleQuestionsArray()), &example); err != nil {
		t.Fatalf("example is not a JSON object: %v", err)
	}
	host := &fakeAskHost{hasPartner: true}
	res := registerAndExecAsk(t, host, example)
	if res.IsError {
		t.Fatalf("ask_user rejected its own example: %+v", res)
	}
	if !host.released {
		t.Fatal("expected retirement mutation release after recording")
	}
	if len(host.recorded) != 1 || len(host.recorded[0].parsed) == 0 {
		t.Fatalf("expected one recorded call, got %+v", host.recorded)
	}
}
