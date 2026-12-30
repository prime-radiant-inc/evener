package admission

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/schema"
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
