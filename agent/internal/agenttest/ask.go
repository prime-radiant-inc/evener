package agenttest

import (
	"encoding/json"

	"primeradiant.com/evener/llm"
)

// AskUserArgsValid builds one valid ask_user question (spec §4.2's own example).
func AskUserArgsValid() map[string]any {
	return map[string]any{
		"questions": []any{
			map[string]any{
				"header":   "DB choice",
				"question": "Which datastore for the ingest path?",
				"options": []any{
					map[string]any{"label": "Postgres", "description": "matches prod; heavier local setup", "recommended": true},
					map[string]any{"label": "SQLite", "description": "zero setup; diverges from prod"},
				},
			},
		},
	}
}

// AskUserArgsTwoQuestions builds a single ask_user call carrying two distinct
// valid questions, so tests can assert the pending set accumulates per
// question, not per call.
func AskUserArgsTwoQuestions() map[string]any {
	return map[string]any{
		"questions": []any{
			map[string]any{
				"header":   "DB choice",
				"question": "Which datastore for the ingest path?",
				"options": []any{
					map[string]any{"label": "Postgres", "description": "matches prod"},
					map[string]any{"label": "SQLite", "description": "zero setup"},
				},
			},
			map[string]any{
				"header":   "Naming",
				"question": "What should we call the new package?",
				"options": []any{
					map[string]any{"label": "short names", "description": "terse"},
					map[string]any{"label": "descriptive names", "description": "verbose"},
				},
			},
		},
	}
}

// AskUserArgsDuplicateLabels builds one question whose two options share a
// label — a semantic violation the JSON schema cannot express (spec §4.2).
func AskUserArgsDuplicateLabels() map[string]any {
	return map[string]any{
		"questions": []any{
			map[string]any{
				"header":   "DB choice",
				"question": "Which datastore for the ingest path?",
				"options": []any{
					map[string]any{"label": "Postgres", "description": "matches prod"},
					map[string]any{"label": "Postgres", "description": "a different detail"},
				},
			},
		},
	}
}

// AskUserArgsTwoRecommended builds one question with two options both marked
// recommended — the other semantic violation schema validation cannot catch.
func AskUserArgsTwoRecommended() map[string]any {
	return map[string]any{
		"questions": []any{
			map[string]any{
				"header":   "DB choice",
				"question": "Which datastore for the ingest path?",
				"options": []any{
					map[string]any{"label": "Postgres", "description": "matches prod", "recommended": true},
					map[string]any{"label": "SQLite", "description": "zero setup", "recommended": true},
				},
			},
		},
	}
}

// AskUserCall builds an ask_user tool call from an args map.
func AskUserCall(id string, args map[string]any) llm.ToolCallData {
	raw, _ := json.Marshal(args)
	return llm.ToolCallData{ID: id, Name: "ask_user", Arguments: raw, Type: "function"}
}
