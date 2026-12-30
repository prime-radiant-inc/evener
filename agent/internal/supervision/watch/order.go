package watch

import (
	"cmp"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// CompareState orders watch-send pending states by creation time, then update
// time, then update sequence, then key, so the oldest frame settles first.
func CompareState(a, b *jobstore.WatchSendState) int {
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c
	}
	if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
		return c
	}
	if c := cmp.Compare(a.UpdateSeq, b.UpdateSeq); c != 0 {
		return c
	}
	return CompareKey(a.Key, b.Key)
}

// CompareKey orders watch-send keys by visible session, target, watched
// identity, resolved send target, watch id and generation.
func CompareKey(a, b jobstore.WatchSendKey) int {
	if c := cmp.Compare(a.VisibleSessionID, b.VisibleSessionID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.WatchTarget, b.WatchTarget); c != 0 {
		return c
	}
	if c := cmp.Compare(a.ResolvedWatchedIdentity, b.ResolvedWatchedIdentity); c != 0 {
		return c
	}
	if c := cmp.Compare(a.ResolvedSendTo, b.ResolvedSendTo); c != 0 {
		return c
	}
	if c := cmp.Compare(a.WatchID, b.WatchID); c != 0 {
		return c
	}
	return cmp.Compare(a.WatchGeneration, b.WatchGeneration)
}
