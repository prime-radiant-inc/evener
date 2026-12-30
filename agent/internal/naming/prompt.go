package naming

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const sessionNamerSystemPrompt = `You generate concise session titles for a developer assistant.
The title is a durable label a human uses to find this session in a list, so it
must name the session's overarching goal: the problem the user wants solved
across the whole session.
Return only JSON matching the requested schema.
Rules:
- 2 to 6 words.
- Maximum 60 characters.
- Use Title Case.
- No ending punctuation.
- No quotes or markdown.
- Name the overall goal, not what was happening at one moment. Do not title the
  session after the current activity, the file being edited, or the test being
  debugged.`

func sessionNamerUserPrompt(source, text, currentTitle string) string {
	currentTitle = strings.TrimSpace(currentTitle)
	var label string
	switch NormalizeSource(source) {
	case SourceCompaction:
		label = "Use this compaction summary/checkpoint to refresh the session title. The title must still name the session's overarching goal, not the momentary activity. Keep the current title unless it no longer names the goal. Find the goal in the user's original request and the conversation timeline."
		if currentTitle != "" {
			// Some naming providers run in JSON mode without schema
			// enforcement, so the reply contract must also travel in the
			// prompt or the model cannot know the refresh schema's fields.
			label += " Reply with JSON: {\"changed\": true|false, \"name\": \"\"}. Set \"changed\" to false and leave \"name\" empty when the current title still names the goal. Set \"changed\" to true and give a 2-6 word Title Case replacement in \"name\" only when the goal genuinely changed."
		}
	default:
		label = "Use this initial user prompt to name the session"
	}
	prompt := label + ":\n\n"
	if currentTitle != "" {
		prompt += "Current title: " + currentTitle + "\n\n"
	}
	return prompt + trimForSessionNamer(text)
}

func sessionNameSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "A short human-readable session title.",
			},
		},
		"required": []string{"name"},
	}
}

// compactionSessionNameSchema asks a compaction refresh whether the session's
// goal changed. Both properties are required because strict structured-output
// modes on several providers reject optional properties; an unchanged refresh
// answers changed=false with an empty name, which also removes the prompt
// pressure that made models fabricate a replacement title.
func compactionSessionNameSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"changed": map[string]any{
				"type":        "boolean",
				"description": "True only if the session's overarching goal genuinely changed and the current title is now misleading. Default false.",
			},
			"name": map[string]any{
				"type":        "string",
				"description": "Replacement title (2 to 6 words, Title Case, <=60 chars). Always present in the response; keep empty when changed is false.",
			},
		},
		"required": []string{"changed", "name"},
	}
}

func trimForSessionNamer(text string) string {
	text = strings.TrimSpace(text)
	const maxRunes = 4000
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	runes := []rune(text)
	return string(runes[:maxRunes]) + "\n...[truncated]"
}

func sanitizeSessionName(name string) string {
	const boundaryQuotes = "\"'`“”‘’"
	trimTrailingBoundary := func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r) || strings.ContainsRune(boundaryQuotes, r)
	}
	trimLeadingBoundary := func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(boundaryQuotes, r)
	}

	name = strings.TrimSpace(name)
	name = strings.Trim(name, boundaryQuotes)
	name = strings.Join(strings.Fields(name), " ")
	name = strings.TrimLeftFunc(name, trimLeadingBoundary)
	name = strings.TrimRightFunc(name, trimTrailingBoundary)
	if utf8.RuneCountInString(name) > sessionNameMaxRunes {
		runes := []rune(name)
		name = strings.TrimSpace(string(runes[:sessionNameMaxRunes]))
		name = strings.TrimRightFunc(name, trimTrailingBoundary)
	}
	return name
}
