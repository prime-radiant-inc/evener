package tool

import (
	"reflect"
	"strings"
	"testing"
)

func TestCovNormalizeAskUserArgs(t *testing.T) {
	batch := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which?",
				"options":  []any{map[string]any{"label": "A", "description": "first"}},
			},
		},
	}
	batchBefore := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which?",
				"options":  []any{map[string]any{"label": "A", "description": "first"}},
			},
		},
	}
	wantBatch := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which?",
				"options":  []any{map[string]any{"label": "A", "description": "first"}},
			},
		},
	}
	out, err := NormalizeAskUserArgs(batch)
	if err != nil {
		t.Fatalf("batch form: %v", err)
	}
	if !reflect.DeepEqual(out, wantBatch) {
		t.Fatalf("batch form normalized to %#v, want %#v", out, wantBatch)
	}
	if !reflect.DeepEqual(batch, batchBefore) {
		t.Fatalf("batch normalization mutated input: got %#v, want original %#v", batch, batchBefore)
	}

	options := []any{
		map[string]any{"label": "A", "description": "first"},
		map[string]any{"label": "B", "description": "second"},
	}
	shorthand := map[string]any{
		"question":      "Which one?",
		"options":       options,
		"why":           "need to know",
		"if_unanswered": "skip",
		"multi_select":  true,
		"header":        "Choose",
	}
	shorthandBefore := map[string]any{
		"question": "Which one?",
		"options": []any{
			map[string]any{"label": "A", "description": "first"},
			map[string]any{"label": "B", "description": "second"},
		},
		"why":           "need to know",
		"if_unanswered": "skip",
		"multi_select":  true,
		"header":        "Choose",
	}
	want := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which one?",
				"options": []any{
					map[string]any{"label": "A", "description": "first"},
					map[string]any{"label": "B", "description": "second"},
				},
				"why":           "need to know",
				"if_unanswered": "skip",
				"multi_select":  true,
				"header":        "Choose",
			},
		},
	}
	out, err = NormalizeAskUserArgs(shorthand)
	if err != nil {
		t.Fatalf("shorthand form: %v", err)
	}
	if !reflect.DeepEqual(out, want) {
		t.Fatalf("shorthand normalized to %#v, want %#v", out, want)
	}
	if !reflect.DeepEqual(shorthand, shorthandBefore) {
		t.Fatalf("shorthand normalization mutated input: got %#v, want original %#v", shorthand, shorthandBefore)
	}

	minimal := map[string]any{
		"question":      "q",
		"options":       []any{},
		"why":           "",
		"if_unanswered": "",
		"multi_select":  false,
		"header":        "",
	}
	minimalBefore := map[string]any{
		"question":      "q",
		"options":       []any{},
		"why":           "",
		"if_unanswered": "",
		"multi_select":  false,
		"header":        "",
	}
	wantMinimal := map[string]any{
		"questions": []any{
			map[string]any{"question": "q", "options": []any{}},
		},
	}
	out, err = NormalizeAskUserArgs(minimal)
	if err != nil {
		t.Fatalf("minimal shorthand: %v", err)
	}
	if !reflect.DeepEqual(out, wantMinimal) {
		t.Fatalf("minimal shorthand normalized to %#v, want %#v", out, wantMinimal)
	}
	if !reflect.DeepEqual(minimal, minimalBefore) {
		t.Fatalf("minimal shorthand normalization mutated input: got %#v, want original %#v", minimal, minimalBefore)
	}

	// Shorthand normalization must preserve extra top-level keys such as intent.
	withExtra := map[string]any{
		"question":    "Which?",
		"options":     options,
		"intent":      "clarify option choice",
		"extra_field": "preserved",
	}
	out, err = NormalizeAskUserArgs(withExtra)
	if err != nil {
		t.Fatalf("shorthand with extra fields: %v", err)
	}
	if out["intent"] != "clarify option choice" {
		t.Fatalf("out[intent] = %v, want %q", out["intent"], "clarify option choice")
	}
	if out["extra_field"] != "preserved" {
		t.Fatalf("out[extra_field] = %v, want %q", out["extra_field"], "preserved")
	}

	invalid := []struct {
		name string
		args map[string]any
		want string
	}{
		{
			name: "both forms",
			args: map[string]any{"questions": []any{}, "question": "q"},
			want: "both 'questions' and 'question'",
		},
		{
			name: "shorthand without options",
			args: map[string]any{"question": "q"},
			want: "'options' is required",
		},
		{
			name: "neither form",
			args: map[string]any{},
			want: "'questions' is required",
		},
		{
			name: "options without question",
			args: map[string]any{"options": []any{map[string]any{"label": "A"}}},
			want: "'questions' is required",
		},
		{
			name: "batch plus top-level options",
			args: map[string]any{"questions": []any{}, "options": []any{}},
			want: "'questions' is required",
		},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeAskUserArgs(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NormalizeAskUserArgs() = (%#v, %v), want nil and error containing %q", got, err, tc.want)
			}
			if got != nil {
				t.Fatalf("invalid arguments returned %#v, want nil", got)
			}
		})
	}
}
