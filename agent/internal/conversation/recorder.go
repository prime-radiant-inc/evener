package conversation

import (
	"reflect"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// Recorder tracks the persisted side of a conversation. The session's mu
// protects its state except for owed, which is ordered by the session's
// transcript lock (attentionMu). Pair changes take both, attentionMu first. A
// fold can snapshot position under mu during a write.
type Recorder struct {
	// A ready session can have no writer by choice. Only a missing header
	// requires a served session to keep holding entries until creation
	// succeeds.
	ready   bool
	missing *transcript.Header
	held    []schema.Turn

	base  int // total pairs pruned by published folds
	pairs []PairRef
	last  ordinal // meaningful only inside the write's attentionMu hold
	owed  []owedResults
}

// Hold queues t until the transcript attaches and reports whether it did. A
// ready session keeps nothing: one with a writer records at once, and one that
// chose to have no writer discards its entries rather than retaining them for
// its lifetime. Only a served session that still owes its transcript keeps
// holding. The caller holds the session's mu.
func (r *Recorder) Hold(t schema.Turn, served bool) bool {
	if r.ready && (r.missing == nil || !served) {
		return false
	}
	r.held = append(r.held, t)
	return true
}

// Ready reports whether the session has reached Attach. A served session
// missing its header still holds turns. The caller holds the session's mu.
func (r *Recorder) Ready() bool {
	return r.ready
}

// Attach is the session's single readiness transition: it marks the recorder
// ready and releases the turns recorded before the transcript existed. A
// transcript still to be created keeps them held for the one that creates it.
// The caller holds the session's transcript lock and mu.
func (r *Recorder) Attach() []schema.Turn {
	r.ready = true
	if r.missing != nil {
		return nil
	}
	held := r.held
	r.held = nil
	return held
}

// CreateFailed keeps hdr, the header of a transcript that could not be created
// at launch, until the transcript it names is created. The caller holds the
// session's mu.
func (r *Recorder) CreateFailed(hdr transcript.Header) {
	r.missing = &hdr
}

// MissingHeader reports the header of the transcript the session still owes.
// The caller holds the session's mu.
func (r *Recorder) MissingHeader() (transcript.Header, bool) {
	if r.missing == nil {
		return transcript.Header{}, false
	}
	return *r.missing, true
}

// Created clears the owed header once the transcript it names exists, so the
// next Attach releases what was recorded without one. The caller holds the
// session's mu.
func (r *Recorder) Created() {
	r.missing = nil
}

// ordinal is the identity and range of the last write. Only that is kept:
// retaining the whole record here would keep the last turn's payload alive
// even after history evicts it.
type ordinal struct {
	recorded bool
	ordinal  uint64
	offset   int64
	length   int64
}

// NoteRecord keeps the identity and range of the write's record, for the pair
// it settles and the live turn it may let the transcript evict. The caller
// holds the session's mu inside the write's transcript-lock hold.
func (r *Recorder) NoteRecord(rec transcript.Record) {
	r.last = ordinal{recorded: rec.Recorded, ordinal: rec.Ordinal, offset: rec.Offset, length: rec.Length}
}

// BeginWrite forgets the last write's record before one: the pair this write
// settles is the one it records, never an earlier write's. The caller holds
// the session's mu inside the write's transcript-lock hold.
func (r *Recorder) BeginWrite() {
	r.last = ordinal{}
}

// PairRef is one pair's slot in the log a publishing fold re-appends after its
// markers. A recorded pair names the entry the fold rereads by ordinal. Before
// the write settles, or while a result is owed, the persisted form is its only
// copy. A PairRef that neither recorded nor holds a form is a tombstone and
// contributes nothing to a rewrite.
type PairRef struct {
	ordinal  uint64
	recorded bool
	form     *schema.Turn
}

// Recorded reports whether the pair's write recorded an entry, which the fold
// rereads by Ordinal.
func (p PairRef) Recorded() bool {
	return p.recorded
}

// Ordinal names the entry a recorded pair's write recorded.
func (p PairRef) Ordinal() uint64 {
	return p.ordinal
}

// UnrecordedForm is the form a pair holds because its write recorded nothing
// (a turn held until the transcript attaches, a placement with nothing to
// place), or ok=false for a tombstone whose write refused the entry.
func (p PairRef) UnrecordedForm() (schema.Turn, bool) {
	if p.recorded || p.form == nil {
		return schema.Turn{}, false
	}
	return *p.form, true
}

// Position is how many pairs the log has had, pruned ones included: it is the
// position a fold snapshots under mu, and a later Tail starts from. The caller
// holds the session's mu.
func (r *Recorder) Position() int {
	return r.base + len(r.pairs)
}

// Tail borrows the pairs logged since position, clamped to the remaining log.
// The caller holds the session's mu while taking the slice. Reading it after
// unlocking requires the transcript lock. Prune never reuses the storage.
func (r *Recorder) Tail(position int) []PairRef {
	start := max(0, min(position-r.base, len(r.pairs)))
	return r.pairs[start:]
}

// Prune drops the log's pairs once a publishing fold holds its tail, so the
// positions a later snapshot names start from here. The caller holds the
// session's mu and transcript lock.
func (r *Recorder) Prune() {
	r.base = r.Position()
	r.pairs = nil
}

// LogPair appends the pair a write records, or holds. The caller holds the
// session's mu inside the write's transcript-lock hold.
func (r *Recorder) LogPair(persisted schema.Turn) {
	r.pairs = append(r.pairs, PairRef{form: &persisted})
}

// SettlePair marks the last logged pair as recorded by the last write, which
// leaves the pair its ordinal and nothing else. The caller holds the session's
// mu inside the write's transcript-lock hold.
func (r *Recorder) SettlePair() {
	if n := len(r.pairs); n > 0 && r.last.recorded {
		r.pairs[n-1] = PairRef{ordinal: r.last.ordinal, recorded: true}
	}
}

// DiscardPair empties the last logged pair to a tombstone. Removing a failed
// pair would shift the next entry below a fold boundary captured while its
// write was in flight; the slot stays instead. The caller holds the session's
// mu inside the write's transcript-lock hold.
func (r *Recorder) DiscardPair() {
	if n := len(r.pairs); n > 0 {
		r.pairs[n-1] = PairRef{}
	}
}

// StampStored lets the last write's stored range evict the live turn at index,
// so the transcript supplies it on a later read. The live message must be the
// persisted projection byte for byte: a different projection on disk must
// never receive that permission, since the transcript would read back
// something other than what the model saw. The caller holds the session's mu
// inside the write's transcript-lock hold.
func (r *Recorder) StampStored(h History, index int, persisted llm.Message) {
	if !r.last.recorded || index < 0 || index >= len(h) {
		return
	}
	if !reflect.DeepEqual(h[index].Message, persisted) {
		return
	}
	h[index].Stored = &schema.TurnStored{Offset: r.last.offset, Length: r.last.length}
}

// owedResults is a tool round's results the disk refused. A round can end
// before the disk accepts them; they are written again with the same persisted
// form and turn placement, before any later entry.
type owedResults struct {
	turn  *schema.Turn
	place transcript.Placement
}

// OweResults keeps persisted owed until it is recorded, in the turn running
// names when there is one. The pair just logged holds the same form, so the
// rewrite tail names the results by their entry. The caller holds the session's
// mu and transcript lock.
func (r *Recorder) OweResults(persisted schema.Turn, running string) {
	owed := owedResults{turn: &persisted, place: transcript.PlaceSession}
	if running != "" {
		owed.place = transcript.PlaceInTurn(running)
	}
	r.owed = append(r.owed, owed)
	if n := len(r.pairs); n > 0 {
		r.pairs[n-1].form = owed.turn
	}
}

// Owed is the oldest results the disk still refuses, with the placement they
// keep until recorded; ok is false once none is owed. The caller holds the
// session's transcript lock.
func (r *Recorder) Owed() (schema.Turn, transcript.Placement, bool) {
	if len(r.owed) == 0 {
		return schema.Turn{}, transcript.Placement{}, false
	}
	owed := r.owed[0]
	return *owed.turn, owed.place, true
}

// SettleOwed forgets the oldest owed entry once rec records it, and marks
// every pair holding its form with that record: an entry no line can hold
// settles unrecorded, as a tombstone the fold skips. The caller holds the
// session's mu and transcript lock.
func (r *Recorder) SettleOwed(rec transcript.Record) {
	owed := r.owed[0]
	r.owed = r.owed[1:]
	for i := range r.pairs {
		if ref := &r.pairs[i]; ref.form == owed.turn {
			*ref = PairRef{ordinal: rec.Ordinal, recorded: rec.Recorded}
		}
	}
}
