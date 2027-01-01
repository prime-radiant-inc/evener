package agent

import (
	"primeradiant.com/evener/llm/registry"
)

// stubResidentHistoryLocked releases every decoded payload from the hydration
// memo, then reduces every eligible resident turn to its priced residue through
// the context manager. Callers hold attentionMu and s.mu, the order every
// transcript writer follows; the sweep runs at the processed boundary alone, so
// a turn still in flight is either absent from history or inside the recent
// tail, and no floor argument is needed.
//
// The memo reset comes first so the turn that just finished is over and its
// decoded payloads go before the next turn's stubs arrive: what stays resident
// between turns is the stubs, and hydration re-decodes each stub once for the
// turn that asks. The returned count is how many turns were reduced.
func (s *Session) stubResidentHistoryLocked(res registry.Resolved) int {
	s.hydration.Reset()
	if s.contextMgr == nil {
		return 0
	}
	cutoff, _ := attentionTransparentRecentCutoff(s.history, s.contextMgr.PreserveRecentTurns)
	if cutoff <= 0 {
		return 0
	}
	return s.contextMgr.StubResidentHistory(s.history, cutoff, res, s.profile)
}
