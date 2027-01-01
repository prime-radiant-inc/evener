package contextmgr

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// ErrFoldPairEntryMissing reports that a recorded pair's entry ordinal is
// absent from the transcript snapshot the fold re-appends from.
var ErrFoldPairEntryMissing = errors.New("transcript is missing pair entry")

// ErrPendingAskSourceMissing reports that a pending ask's assistant source
// turn is absent from the transcript.
var ErrPendingAskSourceMissing = errors.New("pending ask execution absent from transcript")

// FoldReplaySelection is what one transcript scan retains for a fold's replay:
// persisted pair forms by ordinal, the retained fold tail in published order,
// and pending-ask replay custody.
type FoldReplaySelection struct {
	PairEntries  map[uint64]schema.Turn
	RetainedTail []schema.Turn
	PendingAsk   []schema.Turn
}

// HasNewPendingAskID reports whether after names a pending-ask turn ID that
// before did not.
func HasNewPendingAskID(before, after []string) bool {
	for _, id := range after {
		if !slices.Contains(before, id) {
			return true
		}
	}
	return false
}

// SelectFoldReplayEntries streams the transcript once and retains only the
// entries needed for pair re-appends, the retained fold tail, and (when
// pendingAskIDs is non-empty) pending-ask replay custody.
func SelectFoldReplayEntries(ctx context.Context, path, root string, pairTail []conversation.PairRef, folded []schema.Turn, pendingAskIDs []string) (FoldReplaySelection, error) {
	pairNeed := make(map[uint64]bool, len(pairTail))
	for _, ref := range pairTail {
		if ref.Recorded() {
			pairNeed[ref.Ordinal()] = true
		}
	}
	pairEntries := make(map[uint64]schema.Turn, len(pairNeed))
	retainedSel := newRetainedFoldReplaySelector(folded)
	pendingSel := newPendingAskReplaySelector(pendingAskIDs)
	_, _, err := transcriptview.ScanTranscript(ctx, path, root, func(ordinal uint64, entry transcript.Entry) error {
		if pairNeed[ordinal] {
			pairEntries[ordinal] = entry.Turn
		}
		retainedSel.observe(ordinal, entry.Turn)
		if pendingSel != nil {
			pendingSel.observe(ordinal, entry.Turn)
		}
		return nil
	})
	if err != nil {
		return FoldReplaySelection{}, fmt.Errorf("read retained compaction tail: %w", err)
	}
	// Every recorded pair this fold can re-append must be present in the
	// snapshot, checked before any publication happens: a missing ordinal
	// means the transcript lost an entry its own write reported, the damage
	// class refuseOnUnhealthyTranscript gates, and the rewrite cannot
	// proceed without the forms.
	for _, ref := range pairTail {
		if ref.Recorded() {
			if _, ok := pairEntries[ref.Ordinal()]; !ok {
				return FoldReplaySelection{}, fmt.Errorf("%w %d for the fold rewrite tail", ErrFoldPairEntryMissing, ref.Ordinal())
			}
		}
	}
	var pendingAsk []schema.Turn
	if pendingSel != nil {
		pendingAsk, err = pendingSel.finish()
		if err != nil {
			return FoldReplaySelection{}, err
		}
	}
	return FoldReplaySelection{
		PairEntries:  pairEntries,
		RetainedTail: retainedSel.finish(),
		PendingAsk:   pendingAsk,
	}, nil
}

type retainedFoldKey struct {
	kind, mutation string
	timestamp      time.Time
}

func retainedFoldKeyOf(turn schema.Turn) retainedFoldKey {
	// Persisted timestamps have no monotonic reading. Canonicalizing the
	// location and stripping that reading preserves Timestamp.Equal matching.
	return retainedFoldKey{string(turn.Kind), turn.ClientMutationID, turn.Timestamp.Round(0).UTC()}
}

type retainedCandidate struct {
	ordinal uint64
	turn    schema.Turn
}

// retainedCandidateRing keeps at most limit most-recently observed candidates
// in arrival order. push overwrites evicted slots immediately and popNewest
// clears popped slots so dropped turns become unreachable for GC. All push
// calls must complete before popNewest is called.
type retainedCandidateRing struct {
	buf   []retainedCandidate
	start int
	count int
}

func (r *retainedCandidateRing) push(cand retainedCandidate, limit int) {
	if limit <= 0 {
		return
	}
	if len(r.buf) < limit {
		r.buf = append(r.buf, cand)
		r.count++
		return
	}
	r.buf[r.start] = cand
	r.start = (r.start + 1) % limit
}

func (r *retainedCandidateRing) popNewest() (retainedCandidate, bool) {
	if r.count == 0 {
		return retainedCandidate{}, false
	}
	idx := (r.start + r.count - 1) % len(r.buf)
	cand := r.buf[idx]
	r.buf[idx] = retainedCandidate{}
	r.count--
	return cand, true
}

// retainedFoldReplaySelector selects persisted forms in the fold's published
// order while retaining only explicitly requested ordinals and at most the
// newest matching original per fallback key. Never serialize live tool results:
// they can contain private evidence absent from the durable form. An original
// ordinal is identity, not chronology.
type retainedFoldReplaySelector struct {
	folded        []schema.Turn
	reserved      map[uint64]bool // true = explicitly needed, false = reserved only
	explicitTurns map[uint64]schema.Turn
	fallbackNeed  map[retainedFoldKey]int
	fallback      map[retainedFoldKey]*retainedCandidateRing
}

func newRetainedFoldReplaySelector(folded []schema.Turn) *retainedFoldReplaySelector {
	reserved := make(map[uint64]bool)
	fallbackNeed := make(map[retainedFoldKey]int)
	// Reserve explicit identities before fallback matching equal timestamps.
	// When an ordinal appears on both a retained turn and a skipped turn,
	// true (explicitly needed) wins.
	for _, live := range folded {
		keep := !live.Kind.TranscriptOnly() && !live.Kind.IsCompaction()
		if live.OriginalOrdinal != nil {
			ord := *live.OriginalOrdinal
			if keep {
				reserved[ord] = true
			} else if _, exists := reserved[ord]; !exists {
				reserved[ord] = false
			}
			continue
		}
		if keep {
			fallbackNeed[retainedFoldKeyOf(live)]++
		}
	}
	return &retainedFoldReplaySelector{
		folded:        folded,
		reserved:      reserved,
		explicitTurns: make(map[uint64]schema.Turn),
		fallbackNeed:  fallbackNeed,
		fallback:      make(map[retainedFoldKey]*retainedCandidateRing, len(fallbackNeed)),
	}
}

func (r *retainedFoldReplaySelector) observe(ordinal uint64, turn schema.Turn) {
	if need, isReserved := r.reserved[ordinal]; isReserved {
		if need {
			r.explicitTurns[ordinal] = turn
		}
		return
	}
	if turn.OriginalOrdinal != nil {
		return
	}
	k := retainedFoldKeyOf(turn)
	if limit := r.fallbackNeed[k]; limit > 0 {
		ring := r.fallback[k]
		if ring == nil {
			ring = &retainedCandidateRing{}
			r.fallback[k] = ring
		}
		ring.push(retainedCandidate{ordinal: ordinal, turn: turn}, limit)
	}
}

func (r *retainedFoldReplaySelector) finish() []schema.Turn {
	var tail []schema.Turn
	for _, live := range slices.Backward(r.folded) {
		if live.Kind.TranscriptOnly() || live.Kind.IsCompaction() {
			continue
		}
		if live.OriginalOrdinal != nil {
			original := *live.OriginalOrdinal
			if persisted, ok := r.explicitTurns[original]; ok {
				persisted.OriginalOrdinal = &original
				tail = append(tail, persisted)
			}
			continue
		}
		ring := r.fallback[retainedFoldKeyOf(live)]
		if ring == nil {
			continue
		}
		if cand, ok := ring.popNewest(); ok {
			original := cand.ordinal
			persisted := cand.turn
			persisted.OriginalOrdinal = &original
			tail = append(tail, persisted)
		}
	}
	slices.Reverse(tail)
	return tail
}

// MergeFoldReplayTail keeps retained records in published order. Pending-only
// custody records go before their next shared retained record, or at the end.
// Concurrent pairs belong after new steering, never in this pre-steering tail.
func MergeFoldReplayTail(retained, pending []schema.Turn, concurrent map[uint64]bool) []schema.Turn {
	shared := make(map[uint64]bool, len(retained))
	for _, turn := range retained {
		shared[*turn.OriginalOrdinal] = true
	}
	before := make(map[uint64][]schema.Turn)
	var extra []schema.Turn
	seen := make(map[uint64]bool)
	for _, turn := range pending {
		id := *turn.OriginalOrdinal
		if concurrent[id] || seen[id] {
			continue
		}
		seen[id] = true
		if shared[id] {
			before[id] = extra
			extra = nil
		} else {
			extra = append(extra, turn)
		}
	}
	var merged []schema.Turn
	seen = make(map[uint64]bool)
	for _, turn := range retained {
		id := *turn.OriginalOrdinal
		if concurrent[id] || seen[id] {
			continue
		}
		seen[id] = true
		merged = append(merged, before[id]...)
		merged = append(merged, turn)
	}
	return append(merged, extra...)
}

// pendingAskReplaySelector streams persisted pending-ask entries without
// retaining entries before the first matching turn ID.
type pendingAskReplaySelector struct {
	ids     []string
	found   map[string]bool
	started bool
	tail    []schema.Turn
}

func newPendingAskReplaySelector(ids []string) *pendingAskReplaySelector {
	if len(ids) == 0 {
		return nil
	}
	found := make(map[string]bool, len(ids))
	for _, id := range ids {
		found[id] = false
	}
	return &pendingAskReplaySelector{
		ids:   ids,
		found: found,
	}
}

func (s *pendingAskReplaySelector) observe(ordinal uint64, turn schema.Turn) {
	if turn.OriginalOrdinal != nil {
		return
	}
	if _, wanted := s.found[turn.TurnID]; wanted {
		s.started = true
		if turn.Kind == schema.TurnAssistant {
			s.found[turn.TurnID] = true
		}
	}
	if !s.started || turn.Kind.TranscriptOnly() || turn.Kind.IsCompaction() {
		return
	}
	orig := ordinal
	turn.OriginalOrdinal = &orig
	s.tail = append(s.tail, turn)
}

func (s *pendingAskReplaySelector) finish() ([]schema.Turn, error) {
	for _, id := range s.ids {
		if !s.found[id] {
			return nil, fmt.Errorf("%w: %s", ErrPendingAskSourceMissing, id)
		}
	}
	return s.tail, nil
}

// SelectPendingAskEntries streams the transcript for pending-ask replay
// custody alone, for the rescan after the pending set gained a turn ID while
// the fold's single scan ran.
func SelectPendingAskEntries(ctx context.Context, path, root string, ids []string) ([]schema.Turn, error) {
	sel := newPendingAskReplaySelector(ids)
	if sel == nil {
		return nil, nil
	}
	_, _, err := transcriptview.ScanTranscript(ctx, path, root, func(ordinal uint64, entry transcript.Entry) error {
		sel.observe(ordinal, entry.Turn)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read retained compaction tail: %w", err)
	}
	return sel.finish()
}
