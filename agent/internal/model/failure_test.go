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
			got := (&Recovery{}).ClassifyError(tt.isCancellation, tt.kind, true)
			if got.Action != tt.wantAction {
				t.Fatalf("Action = %v, want %v", got.Action, tt.wantAction)
			}
			if tt.wantAction == ErrorTerminal && got.EmitContextLenWarn != tt.wantWarn {
				t.Fatalf("EmitContextLenWarn = %v, want %v", got.EmitContextLenWarn, tt.wantWarn)
			}
		})
	}
}

func TestTurnRunAttemptRecoveryDecisions(t *testing.T) {
	t.Parallel()
	docRequest := llm.Request{Messages: []llm.Message{{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID:     "doc-1",
				ImageData:      []byte("%PDF-1.7"),
				ImageMediaType: "application/pdf",
			},
		}},
	}}}
	tooLarge := llm.ErrorFromHTTPStatus("openai", 413, "payload too large", nil, nil)
	localCompaction := &llm.ContextBudgetError{Limit: "max_input"}

	for _, tc := range []struct {
		name  string
		check func(*Recovery) bool
	}{
		{"local admission compaction claims once", func(run *Recovery) bool {
			if !run.ClaimLocalAdmissionCompaction(localCompaction, true) {
				return false
			}
			return !run.ClaimLocalAdmissionCompaction(localCompaction, true)
		}},
		{"local admission compaction needs a context manager", func(run *Recovery) bool {
			return !run.ClaimLocalAdmissionCompaction(localCompaction, false)
		}},
		{"preview context retry needs an uncached tail", func(*Recovery) bool {
			if !NeedsPreviewContextRetry(tooLarge, llm.Request{UncachedTailMessages: 1}) {
				return false
			}
			return !NeedsPreviewContextRetry(tooLarge, llm.Request{})
		}},
		{"document payload retry claims once and names the document", func(run *Recovery) bool {
			if _, retry := run.ClaimDocumentRetry(false, docRequest); retry {
				return false
			}
			ids, retry := run.ClaimDocumentRetry(IsDocumentPayloadSizeRejection(tooLarge), docRequest)
			if !retry || len(ids) != 1 || ids[0] != "doc-1" {
				return false
			}
			_, retry = run.ClaimDocumentRetry(IsDocumentPayloadSizeRejection(tooLarge), docRequest)
			return !retry
		}},
		{"provider context recovery claims once and needs a context manager", func(run *Recovery) bool {
			if run.ClaimProviderContextRecovery(tooLarge, false) {
				return false
			}
			if !run.ClaimProviderContextRecovery(tooLarge, true) {
				return false
			}
			return !run.ClaimProviderContextRecovery(tooLarge, true)
		}},
		{"context-length document retry claims once", func(run *Recovery) bool {
			ids, retry := run.ClaimDocumentRetry(IsProviderContextLengthError(tooLarge), docRequest)
			if !retry || len(ids) != 1 || ids[0] != "doc-1" {
				return false
			}
			_, retry = run.ClaimDocumentRetry(IsProviderContextLengthError(tooLarge), docRequest)
			return !retry
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &Recovery{}
			if !tc.check(run) {
				t.Fatal("recovery decision did not hold")
			}
		})
	}
	t.Run("only image cap retries reset with the recovery loop", func(t *testing.T) {
		var run Recovery
		if !run.ClaimLocalAdmissionCompaction(localCompaction, true) || !run.ClaimProviderContextRecovery(tooLarge, true) {
			t.Fatal("first compaction refused")
		}
		if _, retry := run.ClaimDocumentRetry(true, docRequest); !retry {
			t.Fatal("first document retry refused")
		}
		if run.ClassifyError(false, llm.KindContentFilter, true).Action != ErrorContentFilterRetry {
			t.Fatal("first filtered response refused recovery")
		}
		capErr := llm.ErrorFromHTTPStatus("gw", 400, "too many images", nil, nil)
		images := llm.Request{Messages: []llm.Message{toolImageMessage()}}
		var first ImageCapRetries
		for i := range 64 {
			if ids := first.Claim(capErr, images); len(ids) != 1 || ids[0] != "img-1" {
				t.Fatalf("image retry %d: evictions = %v", i+1, ids)
			}
		}
		if len(first.Claim(capErr, images)) > 0 {
			t.Fatal("image retries exceeded the recovery loop budget")
		}
		var next ImageCapRetries
		if len(next.Claim(capErr, images)) != 1 {
			t.Fatal("new recovery loop refused image retry")
		}
		if _, retry := run.ClaimDocumentRetry(true, docRequest); retry || run.ClaimLocalAdmissionCompaction(localCompaction, true) || run.ClaimProviderContextRecovery(tooLarge, true) {
			t.Fatal("reopened a spent input claim")
		}
		if run.ClassifyError(false, llm.KindContentFilter, true).Action != ErrorTerminal || run.ClassifyError(false, llm.KindContextLength, true).EmitContextLenWarn {
			t.Fatal("repeated content filter recovery or provider warning")
		}
	})
}
