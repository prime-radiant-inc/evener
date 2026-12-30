package agent

import (
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// stubEligible reports whether every payload sub-value of t can be dropped and
// re-read unchanged. Text and media-free tool results are the parts a resolved
// row prices by length alone, and their dropped strings must survive the
// transcript's JSON encoding, which replaces invalid UTF-8 with U+FFFD: a
// payload carrying it would hydrate back to different bytes than the stub
// prices. A non-string tool result decodes as a different value, so it is not
// eligible either.
func stubEligible(t schema.Turn) bool {
	dropped := false
	for _, part := range t.Message.Content {
		switch part.Kind {
		case llm.ContentText:
			if !utf8.ValidString(part.Text) {
				return false
			}
			dropped = dropped || part.Text != ""
		case llm.ContentToolResult:
			result := part.ToolResult
			if result == nil || len(result.ImageData) > 0 || result.ImageMediaType != "" {
				return false
			}
			switch content := result.Content.(type) {
			case nil:
			case string:
				if !utf8.ValidString(content) {
					return false
				}
				dropped = true
			default:
				return false
			}
			dropped = dropped || len(result.ToolState) > 0
		default:
			return false
		}
	}
	return dropped
}

// stubPayloads drops the payload sub-values of t: a text part's Text and a tool
// result's Content and ToolState. Everything else stays, the tool result
// included, so its identity keeps answering the readers that need no bodies.
// Both the content slice and its tool results are fresh values, so a caller
// holding an earlier copy of the turn keeps its own payloads.
func stubPayloads(t *schema.Turn) {
	content := make([]llm.ContentPart, len(t.Message.Content))
	for i, part := range t.Message.Content {
		stubbed := part
		switch part.Kind {
		case llm.ContentText:
			stubbed.Text = ""
		case llm.ContentToolResult:
			if part.ToolResult != nil {
				result := *part.ToolResult
				result.Content = nil
				result.ToolState = nil
				stubbed.ToolResult = &result
			}
		}
		content[i] = stubbed
	}
	t.Message.Content = content
}

// stubResidentHistoryLocked reduces every eligible resident turn to its priced
// residue: identity and part skeletons stay, payload bytes are re-read from the
// transcript on demand. Callers hold attentionMu and s.mu, the order every
// transcript writer follows; the sweep runs at the processed boundary alone, so
// a turn still in flight is either absent from history or inside the recent
// tail, and no floor argument is needed.
//
// A turn stays resident when it has no recorded range (the licence to read its
// bytes back), when it holds a target-dependent part, when its payload could not
// survive the transcript encoding, when it is one of the last
// PreserveRecentTurns turns a fold keeps verbatim, when it is the turn the
// recorded input count is anchored to, when it is the environment block, and
// when it is the newest fold marker. The returned count is how many turns were
// reduced.
func (s *Session) stubResidentHistoryLocked(res registry.Resolved) int {
	// The turn that just finished is over, so its decoded payloads go before
	// the next turn's stubs arrive: what stays resident between turns is the
	// stubs, and hydration re-decodes each stub once for the turn that asks.
	s.hydration.Reset()
	if s.contextMgr == nil {
		return 0
	}
	cutoff, _ := attentionTransparentRecentCutoff(s.history, s.contextMgr.PreserveRecentTurns)
	if cutoff <= 0 {
		return 0
	}
	anchor := -1
	if _, measuredLen, want, _ := s.contextMgr.LastInputMeasurement(s.profile); want != "" && measuredLen > 0 &&
		contextmgr.PrefixAnchor(s.history, measuredLen) == want {
		anchor = measuredLen - 1
	}
	newestCheckpoint, newestSummary := -1, -1
	for i, turn := range s.history {
		switch turn.Kind {
		case schema.TurnCheckpoint:
			newestCheckpoint = i
		case schema.TurnSummary:
			newestSummary = i
		}
	}
	stubbed := 0
	for i := range cutoff {
		turn := s.history[i]
		if turn.Stored == nil || turn.BodyStub != nil || turn.Kind == schema.TurnEnvironment ||
			i == anchor || i == newestCheckpoint || i == newestSummary || !stubEligible(turn) {
			continue
		}
		parts := contextmgr.EstimateTokenPartsFor(res, []schema.Turn{turn})
		stubPayloads(&turn)
		turn.BodyStub = &schema.TurnBodyStub{Parts: parts}
		s.history[i] = turn
		stubbed++
	}
	return stubbed
}
