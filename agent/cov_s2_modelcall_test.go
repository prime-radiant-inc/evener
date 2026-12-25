package agent

import (
	"testing"

	"primeradiant.com/evener/llm"
)

// The recorded input count is the provider's whole input, cached parts
// included, and never less than the full history the request stood for. A
// server-side web search inflates the provider's count, so it records nothing.
func TestS2Cov_RecordResponseUsage(t *testing.T) {
	t.Parallel()
	cacheRead, cacheWrite := 10, 5
	usage := llm.Usage{InputTokens: 100, CacheReadTokens: &cacheRead, CacheWriteTokens: &cacheWrite}
	for _, tc := range []struct {
		name    string
		content llm.ContentPart
		req     llm.Request
		want    int
	}{
		{name: "server web search", content: llm.ContentPart{Kind: llm.ContentWebSearch}},
		{name: "cached input", content: llm.ContentPart{Kind: llm.ContentText, Text: "done"}, want: 115},
		{name: "full history estimate is larger", content: llm.ContentPart{Kind: llm.ContentText, Text: "done"}, req: llm.Request{FullHistoryInputTokensEstimate: 9000}, want: 9000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t)
			sess.mu.Lock()
			sess.history = pricedTurns(3, 40)
			sess.mu.Unlock()
			prepareRoundRequest(t, sess)
			sess.recordResponseUsage(llm.Response{
				Usage:   usage,
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{tc.content}},
			}, tc.req, sess.currentProfile())
			if got := sess.contextMgr.LastInputTokens(); got != tc.want {
				t.Fatalf("recorded input tokens = %d, want %d", got, tc.want)
			}
		})
	}
}
