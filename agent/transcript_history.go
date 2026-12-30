package agent

import (
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// ResumeHistory extracts the history needed for session resume from transcript entries.
// If a compaction turn (CHECKPOINT or SUMMARY) exists, returns [last compaction turn, ...subsequent turns].
// Otherwise returns all turns.
func ResumeHistory(entries []transcript.Entry) []schema.Turn {
	all := transcript.EntriesOf(entries)
	return conversation.Resume(all, verifiedAttention(all)).Turns
}

// A corrupt ledger cannot authorize any omissions from history. The ledger's
// own reader reports the error. Skip the fold entirely for ordinary histories.
func verifiedAttention(entries *transcript.Entries) conversation.VerifiedAttention {
	for _, entry := range entries.All() {
		if entry.Turn.AttentionID == "" {
			continue
		}
		fold, err := attentionfold.Extend(attentionfold.New(), entries.All())
		if err != nil {
			break
		}
		return conversation.VerifiedAttention{Generations: fold.ResumeGenerations, Messages: fold.Content}
	}
	return conversation.VerifiedAttention{}
}
