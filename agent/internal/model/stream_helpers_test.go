package model

import "primeradiant.com/evener/llm"

func partialJSONStringField(raw, field string) (string, bool) {
	d := communicatePreviewDecoder{field: field}
	return d.message(raw)
}

func textPart(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentText, Text: text}
}

func thinkingPart(text string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: text}}
}

func responseWith(parts ...llm.ContentPart) *llm.Response {
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: parts}}
}
