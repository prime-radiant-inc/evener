package transcriptindex

import (
	"context"
	"errors"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
)

// Snapshot exposes reads at one recorded byte boundary. It is valid only
// inside ReadAt's callback. It cannot extend, rebuild, or close the sidecar.
type Snapshot struct{ index *Index }

func (s *Snapshot) Latest(limit int) (Window, error) { return s.index.Latest(limit) }
func (s *Snapshot) LatestForView(limit int, itemsView string) (Window, error) {
	return s.index.LatestForView(limit, itemsView)
}
func (s *Snapshot) Before(before appwire.ThreadItemPosition, limit int) (Window, error) {
	return s.index.Before(before, limit)
}
func (s *Snapshot) BeforeForView(before appwire.ThreadItemPosition, limit int, itemsView string) (Window, error) {
	return s.index.BeforeForView(before, limit, itemsView)
}
func (s *Snapshot) CandidateAt(position appwire.ThreadItemPosition) (appitempaging.TranscriptItemCandidate, error) {
	return s.index.CandidateAt(position)
}
func (s *Snapshot) Outline(limit int, byteBudget int) (Window, error) {
	return s.index.Outline(limit, byteBudget)
}
func (s *Snapshot) OutlineBefore(before appwire.ThreadItemPosition, limit int, byteBudget int) (Window, error) {
	return s.index.OutlineBefore(before, limit, byteBudget)
}
func (s *Snapshot) OutlineSince(length int64, limit int, byteBudget int) (Changes, bool, error) {
	return s.index.OutlineSince(length, limit, byteBudget)
}
func (s *Snapshot) CandidatesAt(positions []appwire.ThreadItemPosition) ([]appitempaging.TranscriptItemCandidate, []appwire.ThreadItemPosition, error) {
	return s.index.CandidatesAt(positions)
}
func (s *Snapshot) PendingCommunicate() bool { return s.index.PendingCommunicate() }
func (s *Snapshot) ResolveTurnWindow(selector appwire.ThreadTurnWindow) (ResolvedTurnWindow, error) {
	return s.index.ResolveTurnWindow(selector)
}
func (s *Snapshot) Incarnation() (string, error) { return s.index.Incarnation() }

// Identity reports the incarnation and recorded length this snapshot reads,
// without projecting an item.
func (s *Snapshot) Identity() appwire.SnapshotIdentity {
	s.index.mu.Lock()
	defer s.index.mu.Unlock()
	return appwire.SnapshotIdentity{Incarnation: s.index.meta.Incarnation, Length: s.index.meta.Length}
}
func (s *Snapshot) ChangedSince(length int64) (Changes, error) { return s.index.ChangedSince(length) }
func (s *Snapshot) LatestSince(limit int, held appwire.SnapshotIdentity) (Window, *Changes, error) {
	return s.index.LatestSince(limit, held)
}
func (s *Snapshot) LatestSinceForView(limit int, held appwire.SnapshotIdentity, itemsView string) (Window, *Changes, error) {
	return s.index.LatestSinceForView(limit, held, itemsView)
}
func (s *Snapshot) DerivedTotals(from int) (*appwire.EvenerUsage, int, error) {
	return s.index.DerivedTotals(from)
}
func (s *Snapshot) AnswerContinuation(ctx context.Context, ancestor, candidate string, held *appwire.SnapshotIdentity) (bool, appwire.SnapshotIdentity, error) {
	return s.index.AnswerContinuation(ctx, ancestor, candidate, held)
}

// ExecutionFrontier reports the newest recorded execution turn at this
// snapshot. A read answers it together with its continuation verdict so the
// advertised serving view comes from the same view, never from a row captured
// before the read.
func (s *Snapshot) ExecutionFrontier() (string, error) {
	return s.index.latestExecutionTurnID()
}

// ReadAt reads as of length even when an independently opened handle has
// extended the sidecar past it. The shared sidecar is never rolled back and
// its incarnation is retained. At the current boundary records are borrowed
// under the shared lock. An older boundary reconstructs private records from
// the committed state: contributor surgery at the cut on the item records,
// the turns the suffix stamped folded again over their own spans, the update
// log kept below the cut, and the deferred communicates and pending-communicate
// state the committed meta names. A cut that state cannot reproduce exactly
// falls back to the full prefix replay, including in-place summaries,
// contributors, and pending communicates, using the same canonical builder as
// the sidecar.
//
// The sidecar is derived data: a read that finds it damaged rebuilds it from
// the transcript and runs fn again, once. A refusing handle answers the
// refusal instead.
func (x *Index) ReadAt(length int64, fn func(*Snapshot) error) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	read := func() error {
		_, err := x.readWindow(func(_ *reader) (Window, error) {
			return Window{}, x.readAtLocked(length, fn)
		})
		return err
	}
	err := read()
	if !errors.Is(err, errCorrupt) {
		return err
	}
	if err := x.locked(true, func() error { return x.extend(max(length, x.meta.Length)) }); err != nil {
		return err
	}
	return read()
}

// readAtLocked runs with both the handle and sidecar locks held.
func (x *Index) readAtLocked(length int64, fn func(*Snapshot) error) error {
	// A current-boundary read is a fresh view per request over the handle's own
	// table, so it answers from the handle: a memo kept on the view would die
	// with it. The cut paths below build a view whose table is a private replay
	// and leave it owning its own memo.
	view := &Index{readView: true, transcript: x.transcript, path: x.path, derivedOwner: x,
		meta: x.meta, items: x.items, turns: x.turns, updates: x.updates,
		strings: x.strings, outlines: x.outlines, prelude: x.prelude, builder: x.builder,
		turnSlots: x.turnSlots, preludeOwner: x}
	// A read view never writes outlines back to the live sidecar.
	view.outlinesEnabled = false
	if length >= x.meta.Length {
		x.cutView = nil
	} else if cached := x.cutView; cached != nil && x.cutLength == length && cached.meta.Incarnation == x.meta.Incarnation {
		view = cached
		view.transcript = x.transcript
	} else {
		if derived := x.reconstructAtCut(length); derived != nil {
			view = derived
		} else {
			// The replay below replaces the table with a private prefix, so this
			// view must answer from its own memo: the parent's describes the
			// full records, and a private replay can reach the same epoch and
			// turn count from a different prefix, which would let a historical
			// read and a current read answer each other's totals.
			view.derivedOwner = nil
			view.meta = meta{Incarnation: x.meta.Incarnation}
			view.prelude = nil
			view.items = table{size: itemRecordSize, buf: []byte{}}
			view.turns = table{size: turnRecordSize, buf: []byte{}}
			view.turnSlots = nil
			view.preludeOwner = nil
			view.updates = table{size: updateRecordSize, buf: []byte{}}
			view.strings = blob{buf: []byte{}}
			view.outlines = blob{buf: []byte{}}
			view.outlinesEnabled = false
			view.builder = newBuilder(view)
			view.builder.global = map[string]string{}
			view.builder.lastAssistantKnown = true // as in buildNew
			if err := view.scan(length); err != nil {
				return err
			}
			// The replayed builder knows the calls still pending at the cut,
			// so the view answers that state the same way the surgical cut
			// does; without it OutlineSince would accept a delta that omits
			// the ephemeral message Outline returns here.
			view.meta.PendingCommunicate = len(view.builder.commCalls) > 0
		}
		x.cutView, x.cutLength = view, length
	}
	return fn(&Snapshot{index: view})
}
