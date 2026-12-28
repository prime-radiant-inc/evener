package agent

import (
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// turnRecorder tracks the persisted side of a conversation. Session.mu protects
// its state except for owed, which is ordered by attentionMu. Pair changes take
// both, attentionMu first. A fold can snapshot position under mu during a write.
type turnRecorder struct {
	// A ready session can have no writer by choice. Only a missing header
	// requires a served session to keep holding entries until creation succeeds.
	ready   bool
	missing *transcript.Header
	held    []schema.Turn

	base  int // total pairs pruned by published folds
	pairs []persistedPairRef
	last  recordedOrdinal // meaningful only inside the write's attentionMu hold
	owed  []owedResults
}

func (r *turnRecorder) hold(t schema.Turn, served bool) bool {
	if r.ready && (r.missing == nil || !served) {
		return false
	}
	r.held = append(r.held, t)
	return true
}

func (r *turnRecorder) attach() []schema.Turn {
	r.ready = true
	if r.missing != nil {
		return nil
	}
	held := r.held
	r.held = nil
	return held
}

// Keep only the identity and range. Retaining the whole record here would
// keep the last turn's payload alive even after history evicts it.
type recordedOrdinal struct {
	recorded bool
	ordinal  uint64
	offset   int64
	length   int64
}

func (r *turnRecorder) noteRecord(rec transcript.Record) {
	r.last = recordedOrdinal{recorded: rec.Recorded, ordinal: rec.Ordinal, offset: rec.Offset, length: rec.Length}
}

// A recorded pair names the entry the fold will reread. Before the write
// settles, or while a result is owed, the persisted form is its only copy.
// The zero value is a tombstone and contributes nothing to a rewrite.
type persistedPairRef struct {
	ordinal  uint64
	recorded bool
	form     *schema.Turn
}

func (r *turnRecorder) position() int {
	return r.base + len(r.pairs)
}

func (r *turnRecorder) tail(position int) []persistedPairRef {
	start := max(0, min(position-r.base, len(r.pairs)))
	return r.pairs[start:]
}

// A publishing fold keeps its slice of the tail until its markers land.
func (r *turnRecorder) prune() {
	r.base = r.position()
	r.pairs = nil
}

func (r *turnRecorder) logPair(persisted schema.Turn) {
	r.pairs = append(r.pairs, persistedPairRef{form: &persisted})
}

func (r *turnRecorder) settlePair() {
	if n := len(r.pairs); n > 0 && r.last.recorded {
		r.pairs[n-1] = persistedPairRef{ordinal: r.last.ordinal, recorded: true}
	}
}

// Removing a failed pair would shift the next entry below a fold boundary
// captured while its write was in flight. Leave the slot empty instead.
func (r *turnRecorder) discardPair() {
	if n := len(r.pairs); n > 0 {
		r.pairs[n-1] = persistedPairRef{}
	}
}

// A round can end before the disk accepts its results. Retry with the same
// persisted form and turn placement, before recording any later entry.
type owedResults struct {
	turn  *schema.Turn
	place transcript.Placement
}

func (r *turnRecorder) oweResults(persisted schema.Turn, running string) {
	owed := owedResults{turn: &persisted, place: transcript.PlaceSession}
	if running != "" {
		owed.place = transcript.PlaceInTurn(running)
	}
	r.owed = append(r.owed, owed)
	if n := len(r.pairs); n > 0 {
		r.pairs[n-1].form = owed.turn
	}
}

func (r *turnRecorder) settleOwed(rec transcript.Record) {
	owed := r.owed[0]
	r.owed = r.owed[1:]
	for i := range r.pairs {
		if ref := &r.pairs[i]; ref.form == owed.turn {
			*ref = persistedPairRef{ordinal: rec.Ordinal, recorded: rec.Recorded}
		}
	}
}
