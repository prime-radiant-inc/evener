package askargs

import (
	"reflect"
	"strings"
	"testing"
)

type normalizeAskUserCase struct {
	name       string
	input      map[string]any
	want       map[string]any
	wantFields map[string]any
	unchanged  map[string]any
}

func TestNormalizeAskUserArgs(t *testing.T) {
	valid := []normalizeAskUserCase{
		{
			name: "batch form",
			input: map[string]any{
				"questions": []any{
					map[string]any{
						"question": "Which?",
						"options":  []any{map[string]any{"label": "A", "description": "first"}},
					},
				},
			},
			want: map[string]any{
				"questions": []any{
					map[string]any{
						"question": "Which?",
						"options":  []any{map[string]any{"label": "A", "description": "first"}},
					},
				},
			},
			unchanged: map[string]any{
				"questions": []any{
					map[string]any{
						"question": "Which?",
						"options":  []any{map[string]any{"label": "A", "description": "first"}},
					},
				},
			},
		},
		{
			name: "shorthand form",
			input: map[string]any{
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
			want: map[string]any{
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
			},
			unchanged: map[string]any{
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
		{
			name: "minimal shorthand drops empty optionals",
			input: map[string]any{
				"question":      "q",
				"options":       []any{},
				"why":           "",
				"if_unanswered": "",
				"multi_select":  false,
				"header":        "",
			},
			want: map[string]any{
				"questions": []any{
					map[string]any{"question": "q", "options": []any{}},
				},
			},
			unchanged: map[string]any{
				"question":      "q",
				"options":       []any{},
				"why":           "",
				"if_unanswered": "",
				"multi_select":  false,
				"header":        "",
			},
		},
		{
			name: "shorthand preserves extra top-level keys",
			input: map[string]any{
				"question":    "Which?",
				"options":     []any{map[string]any{"label": "A", "description": "first"}},
				"intent":      "clarify option choice",
				"extra_field": "preserved",
			},
			wantFields: map[string]any{
				"intent":      "clarify option choice",
				"extra_field": "preserved",
			},
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			out, err := NormalizeAskUserArgs(tc.input)
			if err != nil {
				t.Fatalf("NormalizeAskUserArgs: %v", err)
			}
			if tc.want != nil && !reflect.DeepEqual(out, tc.want) {
				t.Fatalf("normalized to %#v, want %#v", out, tc.want)
			}
			for field, want := range tc.wantFields {
				if out[field] != want {
					t.Fatalf("out[%s] = %v, want %q", field, out[field], want)
				}
			}
			if tc.unchanged != nil && !reflect.DeepEqual(tc.input, tc.unchanged) {
				t.Fatalf("normalization mutated input: got %#v, want original %#v", tc.input, tc.unchanged)
			}
		})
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
