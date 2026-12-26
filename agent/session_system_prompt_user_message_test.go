package agent

import (
	"testing"

	"primeradiant.com/evener/llm"
)

// The system prompt is sent as a leading text part of the user message, and the
// caller's message is left as it was.
func TestPrependSystemPromptToUserMessage(t *testing.T) {
	t.Parallel()
	user := llm.User("question")

	withPrompt := prependSystemPromptToUserMessage("be brief", user)
	if len(withPrompt.Content) != 2 || withPrompt.Content[0].Kind != llm.ContentText ||
		withPrompt.Content[0].Text != "be brief\n\n" || withPrompt.Content[1].Text != "question" {
		t.Fatalf("combined content = %+v, want the prompt part then the user part", withPrompt.Content)
	}
	if len(user.Content) != 1 {
		t.Fatalf("the caller's message grew to %d parts", len(user.Content))
	}

	withoutPrompt := prependSystemPromptToUserMessage("", user)
	if len(withoutPrompt.Content) != 1 || withoutPrompt.Content[0].Text != "question" {
		t.Fatalf("empty prompt content = %+v, want the user part alone", withoutPrompt.Content)
	}
}
