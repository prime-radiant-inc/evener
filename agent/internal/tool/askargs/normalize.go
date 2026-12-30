package askargs

import (
	"encoding/json"
	"errors"
)

// MinimalExampleQuestionsArray returns a minimal valid example for ask_user error messages.
func MinimalExampleQuestionsArray() string {
	minimalExample := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which option?",
				"options": []any{
					map[string]any{"label": "Option A", "description": "First choice"},
					map[string]any{"label": "Option B", "description": "Second choice"},
				},
			},
		},
	}
	exBytes, _ := json.MarshalIndent(minimalExample, "", "  ")
	return string(exBytes)
}

// NormalizeAskUserArgs normalizes ask_user arguments by wrapping the shorthand
// form (question + options) into the canonical batch form (questions array).
// When questions is absent but question + options are present (plus optional
// why, if_unanswered, multi_select, header), wraps them into a one-element
// questions array. Preserves any non-shorthand keys (such as intent). Returns
// normalized args or an error if the shape is invalid.
func NormalizeAskUserArgs(args map[string]any) (map[string]any, error) {
	_, hasQuestions := args["questions"]
	question, hasQuestion := args["question"]
	options, hasOptions := args["options"]

	// Case 1: questions present, question/options absent → use as-is (batch form)
	if hasQuestions && !hasQuestion && !hasOptions {
		return args, nil
	}

	// Case 2: question + options present, questions absent → wrap into batch form
	if !hasQuestions && hasQuestion && hasOptions {
		// Collect optional fields
		wrapped := map[string]any{
			"question": question,
			"options":  options,
		}
		if why, ok := args["why"].(string); ok && why != "" {
			wrapped["why"] = why
		}
		if ifUnanswered, ok := args["if_unanswered"].(string); ok && ifUnanswered != "" {
			wrapped["if_unanswered"] = ifUnanswered
		}
		if multiSelect, ok := args["multi_select"].(bool); ok && multiSelect {
			wrapped["multi_select"] = multiSelect
		}
		if header, ok := args["header"].(string); ok && header != "" {
			wrapped["header"] = header
		}

		// Create normalized args with wrapped questions, preserving non-shorthand keys.
		out := make(map[string]any, len(args))
		for k, v := range args {
			if k != "question" && k != "options" && k != "why" && k != "if_unanswered" &&
				k != "multi_select" && k != "header" {
				out[k] = v
			}
		}
		out["questions"] = []any{wrapped}
		return out, nil
	}

	// Case 3: distinguish sub-cases within invalid shapes
	example := MinimalExampleQuestionsArray()

	// Sub-case 3a: both questions and question/options present
	if hasQuestions && hasQuestion {
		errorMsg := "ask_user: both 'questions' and 'question'/'options' given — supply exactly one form. Minimal example:\n" + example
		return nil, errors.New(errorMsg)
	}

	// Sub-case 3b: question present but options missing (shorthand attempted but incomplete)
	if hasQuestion && !hasOptions {
		errorMsg := "ask_user: 'options' is required when using the 'question' shorthand. Minimal example:\n" + example
		return nil, errors.New(errorMsg)
	}

	// Sub-case 3c: neither questions nor question+options present
	errorMsg := "ask_user: 'questions' is required (or use the 'question'+'options' shorthand for a single question). Minimal example:\n" + example
	return nil, errors.New(errorMsg)
}
