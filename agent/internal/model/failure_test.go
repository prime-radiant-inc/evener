package model

import (
	"testing"

	"primeradiant.com/evener/llm"
)

// handleModelError only reaches a terminal context-length warning for an error
// that no recovery handled, and only for the context-length kind. A turn that
// was cancelled while the provider answered with a content-filter error is a
// cancellation, never a compaction retry. Every production call passes the
// session's context manager, so haveContextMgr is always true here.
func TestClassifyModelErrorDecidesCancelRetryAndContextWarning(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		isCancellation bool
		kind           llm.ErrorKind
		wantAction     ErrorAction
		wantWarn       bool // only read for a terminal decision
	}{
		{"cancellation beats a content-filter retry", true, llm.KindContentFilter, ErrorCancel, false},
		{"content filter retries after compaction", false, llm.KindContentFilter, ErrorContentFilterRetry, false},
		{"context length ends the round with a warning", false, llm.KindContextLength, ErrorTerminal, true},
		{"rate limit ends the round without a warning", false, llm.KindRateLimit, ErrorTerminal, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := ClassifyError(tt.isCancellation, tt.kind, false, true)
			if got.Action != tt.wantAction {
				t.Fatalf("Action = %v, want %v", got.Action, tt.wantAction)
			}
			if tt.wantAction == ErrorTerminal && got.EmitContextLenWarn != tt.wantWarn {
				t.Fatalf("EmitContextLenWarn = %v, want %v", got.EmitContextLenWarn, tt.wantWarn)
			}
		})
	}
}
