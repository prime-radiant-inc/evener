package hub

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
)

func renumberCandidates(candidates []appitempaging.TranscriptItemCandidate, position func(int) appwire.ThreadItemPosition) {
	for index := range candidates {
		p := position(index)
		candidates[index].Position = p
		candidates[index].Item.Position = &p
	}
}

func captureContinuationCursor(t *testing.T, dst any, cursor string) func(transcriptWindowContinuation) (string, error) {
	return func(request transcriptWindowContinuation) (string, error) {
		switch target := dst.(type) {
		case *transcriptWindowContinuation:
			*target = request
		case *[]transcriptWindowContinuation:
			*target = append(*target, request)
		default:
			t.Fatalf("unsupported continuation capture %T", dst)
		}
		return cursor, nil
	}
}

func pendingAskCalls(count int, turnID string) []appwire.PendingAskCall {
	calls := make([]appwire.PendingAskCall, count)
	for i := range calls {
		calls[i] = appwire.PendingAskCall{TurnID: turnID, CallID: fmt.Sprintf("2b3c4d5e-6f70-4182-a3b4-%012x", i)}
	}
	return calls
}
