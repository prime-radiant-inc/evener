package transcriptindex

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// Window is one item-window read.
type Window struct {
	// Candidates are the items, oldest first. Each carries its whole turn's
	// scalars (Turn.Items is empty) and whether the turn has items before or
	// after it.
	Candidates []appitempaging.TranscriptItemCandidate
	// HasOlder reports whether items remain before the first candidate.
	HasOlder bool
	// Incarnation and Length are the window's snapshot identity: the index
	// incarnation and the transcript bytes it covered. Within one incarnation
	// the length only grows; a rebuild mints a new incarnation.
	Incarnation string
	Length      int64
	// LatestExecutionTurnID is the newest recorded execution span at this
	// window's snapshot, even when later gap or delivery spans exist.
	LatestExecutionTurnID string
}

// Latest returns the newest limit items for the legacy item view (see
// appwire.NormalizeTranscriptItemLimit).
func (x *Index) Latest(limit int) (Window, error) {
	return x.LatestForView(limit, "")
}

// LatestForView returns the newest limit items for the request's items view,
// so a full or fragment page keeps the raised limit its request validation
// accepted instead of re-clamping to the legacy page size.
func (x *Index) LatestForView(limit int, itemsView string) (Window, error) {
	limit, err := appwire.NormalizeTranscriptItemLimitForView(limit, itemsView)
	if err != nil {
		return Window{}, err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.readWindow(func(r *reader) (Window, error) {
		flush, err := x.pendingFlush(r)
		if err != nil {
			return Window{}, err
		}
		window, err := x.window(r, x.preludeCount()+x.items.n+uint64(len(flush)), limit, flush)
		if err != nil {
			return Window{}, err
		}
		window.LatestExecutionTurnID, err = x.latestExecutionTurnID()
		return window, err
	})
}

// latestExecutionTurnID reads the exact summary named by committed metadata;
// it does not scan transcript bodies or trailing non-execution summaries.
func (x *Index) latestExecutionTurnID() (string, error) {
	record, found, err := latestExecutionRecord(x.meta.LatestExecutionTurnSlot, x.turns.n, func(slot uint64) (turnRecord, error) {
		buf, err := x.turns.read(slot, 1)
		if err != nil {
			return turnRecord{}, err
		}
		return decodeTurn(buf), nil
	})
	if err != nil || !found {
		return "", err
	}
	id, err := x.strings.get(record.ID)
	if err != nil {
		return "", err
	}
	return string(id), nil
}

// latestExecutionRecord validates the one-based locator and invokes read once
// regardless of how many non-execution summaries trail the execution.
func latestExecutionRecord(slot, turnCount uint64, read func(uint64) (turnRecord, error)) (turnRecord, bool, error) {
	if slot == 0 {
		return turnRecord{}, false, nil
	}
	if slot > turnCount {
		return turnRecord{}, false, fmt.Errorf("locator %d exceeds %d turn records", slot, turnCount)
	}
	record, err := read(slot - 1)
	if err != nil {
		return turnRecord{}, false, err
	}
	if record.Kind != turnKindExecution || record.ID.Len == 0 {
		return turnRecord{}, false, fmt.Errorf("slot %d is not an identified execution record", slot)
	}
	return record, true, nil
}

// ErrDerivedTotalsUnavailable reports that the sidecar cannot answer the
// session's derived totals — the covered file held a line that did not decode.
// A caller falls back to the transcript scan, which reports the same figures
// unknown for the same reason, rather than present a value read past the damage.
var ErrDerivedTotalsUnavailable = errors.New("transcript index cannot derive totals")

// DerivedTotals returns the session's own-span token total and failed-tool-call
// count from the turn records, for entries at or after fromEntryOrdinal (the
// 1-based entry ordinal at which the session's own history begins, i.e. a fork
// child's DivergenceTurn; 0 or 1 counts the whole file). Both figures were
// computed by the build with the shared rules — usage summed per entry, failures
// by agent/transcript.FailureCounter — so a cold read answers without rescanning
// the transcript. Usage is nil when the counted span carried no token data,
// matching UsageTotalFromFile.
func (x *Index) DerivedTotals(fromEntryOrdinal int) (*appwire.EvenerUsage, int, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	sum, failed, err := x.derivedLocked(fromEntryOrdinal)
	if err != nil {
		return nil, 0, err
	}
	cacheRead := int(sum[2])
	return appwire.EvenerUsageFromLLM(llm.Usage{
		InputTokens:     int(sum[0]),
		OutputTokens:    int(sum[1]),
		CacheReadTokens: &cacheRead,
		TotalTokens:     int(sum[3]),
	}), failed, nil
}

// derivedLocked performs the DerivedTotals walk, reusing the previous answer
// when the turn table has not changed since.
//
// The walk sums every turn record, and a past-thread read asks for the same cut
// on each request, so repeating it is the cost this removes. The memo is keyed
// on the table's mutation epoch AND its count: stampTurn rewrites a turn's own
// slot in place as later entries arrive, which leaves the count unchanged, so
// the epoch is what proves the summed records are still the ones present.
func (x *Index) derivedLocked(fromEntryOrdinal int) ([4]int64, int, error) {
	// The hit test and the scan both live inside x.locked, because that is what
	// refreshes the table. A key read before the refresh would compare this
	// handle's stale counts against a memo of the same stale counts and call a
	// stale answer current.
	const chunk = 256
	var sum [4]int64
	failed := 0
	unavailable := false
	hit := false
	err := x.locked(false, func() error {
		if m := x.derivedStore(); m.valid && m.epoch == x.turns.epoch && m.turns == x.turns.n && m.from == fromEntryOrdinal {
			sum, failed, unavailable, hit = m.usage, m.failed, m.unavailable, true
			return nil
		}
		for start := uint64(0); start < x.turns.n; start += chunk {
			count := min(uint64(chunk), x.turns.n-start)
			buf, err := x.turns.read(start, int(count))
			if err != nil {
				return err
			}
			for i := range count {
				record := decodeTurn(buf[i*turnRecordSize:])
				if record.Kind == turnKindUnreadable {
					// A line that did not decode; the scan errors on it, so the
					// totals are unknown.
					unavailable = true
					return nil
				}
				first := int(record.FirstOrdinal) + 1
				if first < fromEntryOrdinal {
					// record.Version is the turn's last entry ordinal (stampTurn
					// writes ordinal+1 for every entry it folds in). A cut
					// between the turn's first and last entry would need a
					// suffix this record cannot express, so refuse and let the
					// scan answer rather than drop or over-count the turn.
					if fromEntryOrdinal <= int(record.Version) {
						unavailable = true
						return nil
					}
					continue
				}
				for j := range sum {
					sum[j] += record.Usage[j]
				}
				if record.FailedInexact {
					// This turn's failure count was computed without a name it
					// needed, so the total cannot match the scan. The bit rides
					// in the same record as the count, so a crash cannot leave
					// the count authoritative without it.
					unavailable = true
					return nil
				}
				failed += int(record.FailedToolCalls)
			}
		}
		return nil
	})
	if err != nil {
		return [4]int64{}, 0, err
	}
	if !hit {
		x.derivedCounter().derivedWalks++
		*x.derivedStore() = derivedMemo{valid: true, epoch: x.turns.epoch, turns: x.turns.n, from: fromEntryOrdinal, usage: sum, failed: failed, unavailable: unavailable}
	}
	if unavailable {
		return [4]int64{}, 0, ErrDerivedTotalsUnavailable
	}
	return sum, failed, nil
}

// LatestSince is Latest together with what changed since held, read under one
// lock so both describe the same snapshot: a reader that took them apart could
// miss a change another handle extended over between the two. The changes
// are nil when held names another incarnation; the caller then sends the
// window as a full replacement. When held names the current incarnation but
// predates the kept update log, LatestSince returns ErrUpdateLogTruncated:
// the window alone cannot be trusted, since held items outside it may have
// changed and the caller has no way to tell.
func (x *Index) LatestSince(limit int, held appwire.SnapshotIdentity) (Window, *Changes, error) {
	return x.LatestSinceForView(limit, held, "")
}

// LatestSinceForView is LatestSince for the request's items view, so a full
// or fragment page keeps the raised limit its request validation accepted
// instead of re-clamping to the legacy page size.
func (x *Index) LatestSinceForView(limit int, held appwire.SnapshotIdentity, itemsView string) (Window, *Changes, error) {
	limit, err := appwire.NormalizeTranscriptItemLimitForView(limit, itemsView)
	if err != nil {
		return Window{}, nil, err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	var window Window
	var changes *Changes
	window, err = x.readWindow(func(r *reader) (Window, error) {
		flush, ferr := x.pendingFlush(r)
		if ferr != nil {
			return Window{}, ferr
		}
		window, err := x.window(r, x.preludeCount()+x.items.n+uint64(len(flush)), limit, flush)
		if err != nil {
			return Window{}, err
		}
		window.LatestExecutionTurnID, err = x.latestExecutionTurnID()
		return window, err
	})
	if err != nil || held.Incarnation != x.meta.Incarnation {
		return window, nil, err
	}
	err = x.locked(false, func() error {
		since, sinceErr := x.changedSince(held.Length)
		if sinceErr != nil {
			return sinceErr
		}
		changes = &since
		return nil
	})
	return window, changes, err
}

// Incarnation is the index's current incarnation, as the sidecar holds it:
// a backfill cursor naming any other is stale.
func (x *Index) Incarnation() (string, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	var incarnation string
	err := x.locked(false, func() error {
		incarnation = x.meta.Incarnation
		return nil
	})
	return incarnation, err
}

// Before returns up to limit items immediately before the exclusive position
// for the legacy item view. A position that names no item is
// appwire.TranscriptItemCursorStale().
func (x *Index) Before(before appwire.ThreadItemPosition, limit int) (Window, error) {
	return x.BeforeForView(before, limit, "")
}

// BeforeForView returns up to limit items immediately before the exclusive
// position for the request's items view.
func (x *Index) BeforeForView(before appwire.ThreadItemPosition, limit int, itemsView string) (Window, error) {
	limit, err := appwire.NormalizeTranscriptItemLimitForView(limit, itemsView)
	if err != nil {
		return Window{}, err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.readWindow(func(r *reader) (Window, error) {
		flush, err := x.pendingFlush(r)
		if err != nil {
			return Window{}, err
		}
		rank, err := x.rank(before, flush)
		if err != nil {
			return Window{}, err
		}
		window, err := x.window(r, rank, limit, flush)
		if err != nil {
			return Window{}, err
		}
		window.LatestExecutionTurnID, err = x.latestExecutionTurnID()
		return window, err
	})
}

// CandidateAt returns the complete item at position from this index view.
func (x *Index) CandidateAt(position appwire.ThreadItemPosition) (appitempaging.TranscriptItemCandidate, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	window, err := x.readWindow(func(r *reader) (Window, error) {
		flush, err := x.pendingFlush(r)
		if err != nil {
			return Window{}, err
		}
		rank, err := x.rank(position, flush)
		if err != nil {
			return Window{}, err
		}
		window, err := x.window(r, rank+1, 1, flush)
		if err != nil {
			return Window{}, err
		}
		if len(window.Candidates) != 1 || window.Candidates[0].Position != position {
			return Window{}, appwire.TranscriptItemCursorStale()
		}
		return window, nil
	})
	if err != nil {
		return appitempaging.TranscriptItemCandidate{}, err
	}
	return window.Candidates[0], nil
}

// readWindow runs compute under a shared lock, the common case for a read.
// compute must not run when the builder is stale (adopt sets builderStale
// without repairing x.builder — see repairBuilder), so a stale builder skips
// straight to repair under the exclusive lock that can need, then retries.
// The non-stale case — every read once a staleness is repaired — takes the
// shared lock exactly once.
func (x *Index) readWindow(compute func(r *reader) (Window, error)) (Window, error) {
	for {
		var window Window
		stale := false
		err := x.locked(false, func() error {
			if x.builderStale {
				stale = true
				return nil
			}
			w, err := compute(newReader(x))
			window = w
			return err
		})
		if err != nil {
			return Window{}, err
		}
		if !stale {
			return window, nil
		}
		if err := x.locked(true, func() error { return x.repairBuilder(x.meta.Length) }); err != nil {
			return Window{}, err
		}
	}
}

func (x *Index) preludeCount() uint64 {
	if x.prelude == nil {
		return 0
	}
	return uint64(len(x.prelude.Items))
}

// rank is the position's index among all items: prelude items first, then
// item records, then flush's pending-communicate items, if any, at the very
// end (see window).
func (x *Index) rank(position appwire.ThreadItemPosition, flush []appitempaging.TranscriptItemCandidate) (uint64, error) {
	prelude := x.preludeCount()
	// Checked before the Entry==0 prelude case below: a flushed item can
	// itself sit at Entry 0 when the transcript's tail flushes into the
	// prelude turn (no item record exists yet; see pendingFlush).
	for i, f := range flush {
		if f.Position == position {
			return prelude + x.items.n + uint64(i), nil
		}
	}
	if position.Entry == 0 {
		if uint64(position.Item) < prelude {
			return uint64(position.Item), nil
		}
		return 0, appwire.TranscriptItemCursorStale()
	}
	slot, found, err := x.findItem(position)
	if err != nil {
		return 0, x.fail(err)
	}
	if !found {
		if err := x.itemsInOrder(); err != nil {
			return 0, x.fail(err)
		}
		return 0, appwire.TranscriptItemCursorStale()
	}
	return prelude + slot, nil
}

// itemsInOrder reports errCorrupt when the item records do not ascend by
// position within the entries read: a search that probed such a record can
// miss an item the transcript holds.
func (x *Index) itemsInOrder() error {
	const chunk = 256
	var last itemRecord
	for start := uint64(0); start < x.items.n; start += chunk {
		count := min(uint64(chunk), x.items.n-start)
		buf, err := x.items.read(start, int(count))
		if err != nil {
			return err
		}
		for i := range count {
			record := decodeItem(buf[i*itemRecordSize:])
			if record.Entry > x.meta.Entries || record.Entry < last.Entry || (record.Entry == last.Entry && record.Part <= last.Part) {
				return fmt.Errorf("%w: item records out of order at %d", errCorrupt, start+i)
			}
			last = record
		}
	}
	return nil
}

// findItem binary-searches the item records for the item at position.
func (x *Index) findItem(position appwire.ThreadItemPosition) (uint64, bool, error) {
	slot, err := x.items.search(func(buf []byte) bool {
		record := decodeItem(buf)
		return record.Entry < position.Entry || (record.Entry == position.Entry && record.Part < position.Item)
	})
	if err != nil || slot >= x.items.n {
		return 0, false, err
	}
	buf, err := x.items.read(slot, 1)
	if err != nil {
		return 0, false, err
	}
	record := decodeItem(buf)
	return slot, record.Entry == position.Entry && record.Part == position.Item, nil
}

// window reads the items ranked [end-limit, end): prelude items, then item
// records, then flush's pending-communicate items, if any, at the very end
// (see rank). end may reach past prelude+items.n by up to len(flush).
func (x *Index) window(r *reader, end uint64, limit int, flush []appitempaging.TranscriptItemCandidate) (Window, error) {
	start := end - min(end, uint64(limit))
	window := Window{Candidates: make([]appitempaging.TranscriptItemCandidate, 0, end-start), HasOlder: start > 0, Incarnation: x.meta.Incarnation, Length: x.meta.Length}
	prelude := x.preludeCount()
	for rank := start; rank < min(end, prelude); rank++ {
		window.Candidates = append(window.Candidates, x.preludeCandidate(int(rank)))
	}
	if x.items.n == 0 && len(flush) > 0 && end >= prelude && len(window.Candidates) > 0 {
		// No item record exists at all: the flushed items continue directly
		// from the prelude (see pendingFlush), the same rule the real-items
		// branch below applies for its own last candidate.
		window.Candidates[len(window.Candidates)-1].HasLaterItems = true
	}
	indexed := prelude + x.items.n
	realEnd := min(end, indexed)
	if start < realEnd {
		candidates, err := x.span(r, max(start, prelude)-prelude, realEnd-prelude)
		if err != nil {
			return Window{}, err
		}
		if realEnd == indexed && len(flush) > 0 && len(candidates) > 0 {
			// The last real item's turn continues into the flushed
			// items, whether or not this window's limit reaches them.
			candidates[len(candidates)-1].HasLaterItems = true
		}
		window.Candidates = append(window.Candidates, candidates...)
	}
	if end > indexed {
		window.Candidates = append(window.Candidates, flush[max(start, indexed)-indexed:end-indexed]...)
	}
	return window, nil
}

// span projects item records [lo, hi). Each candidate's HasEarlierItems and
// HasLaterItems follow the item's ordinal within its logical turn, so a turn a
// later entry reopens (whose fragments are not physically adjacent) reports
// completeness at its fragment boundaries.
func (x *Index) span(r *reader, lo, hi uint64) ([]appitempaging.TranscriptItemCandidate, error) {
	buf, err := x.items.read(lo, int(hi-lo))
	if err != nil {
		return nil, x.fail(err)
	}
	records := make([]itemRecord, hi-lo)
	for i := range records {
		records[i] = decodeItem(buf[i*itemRecordSize:])
	}
	candidates := make([]appitempaging.TranscriptItemCandidate, 0, hi-lo)
	for slot := lo; slot < hi; slot++ {
		record := records[slot-lo]
		stamped, err := r.turn(record.Turn)
		if err != nil {
			return nil, x.fail(err)
		}
		turn := stamped.turn
		item, err := r.item(record, turn.ID)
		if err != nil {
			return nil, x.fail(err)
		}
		item.Version = record.Version
		candidates = append(candidates, appitempaging.TranscriptItemCandidate{
			TurnID:          turn.ID,
			Turn:            turn,
			Item:            item,
			Position:        *item.Position,
			HasEarlierItems: record.ItemIndex > 0,
			HasLaterItems:   uint64(record.ItemIndex)+1 < uint64(stamped.count),
			Model:           stamped.model,
		})
	}
	return candidates, nil
}

// Changes is what changed after a snapshot: the current form of every item
// and turn a later entry created or updated in place, in record order, each
// once.
type Changes struct {
	Items       []appitempaging.TranscriptItemCandidate
	Turns       []appwire.Turn
	Incarnation string
	Length      int64
}

// ChangedSince returns the items and turns whose record an entry at or past
// length created or touched: an item a later entry opened or a call a later
// TOOL_RESULTS completed, a turn a later entry opened or restamped. A reader
// holding a snapshot at length learns everything past it changed, without
// re-reading what it already holds. Items are in position order, turns in
// slot order (the order their first entry created them), each once.
func (x *Index) ChangedSince(length int64) (Changes, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	var changes Changes
	err := x.locked(false, func() (err error) {
		changes, err = x.changedSince(length)
		return err
	})
	return changes, err
}

func (x *Index) changedSince(length int64) (Changes, error) {
	itemSlots, turnSlots, err := x.changedSlots(length)
	if err != nil {
		return Changes{}, err
	}
	changes := Changes{Incarnation: x.meta.Incarnation, Length: x.meta.Length}
	r := newReader(x)
	for _, slot := range itemSlots {
		candidates, err := x.span(r, slot, slot+1)
		if err != nil {
			return Changes{}, err
		}
		x.attachOutlineMeta(candidates)
		changes.Items = append(changes.Items, candidates...)
	}
	for _, slot := range turnSlots {
		stamped, err := r.turn(uint32(slot))
		if err != nil {
			return Changes{}, x.fail(err)
		}
		changes.Turns = append(changes.Turns, stamped.turn)
	}
	return changes, nil
}

// changedSlots returns the item and turn record slots an entry at or past
// length created or touched, in slot order and each once, without reading any
// transcript body.
func (x *Index) changedSlots(length int64) (itemSlots, turnSlots []uint64, err error) {
	if length < x.meta.UpdatesFrom {
		return nil, nil, ErrUpdateLogTruncated
	}
	first, err := x.firstUpdateAt(length)
	if err != nil {
		return nil, nil, err
	}
	items, turns := map[uint64]bool{}, map[uint64]bool{}
	buf, err := x.updates.read(first, int(x.updates.n-first))
	if err != nil {
		return nil, nil, x.fail(err)
	}
	for at := 0; at < len(buf); at += updateRecordSize {
		switch update := decodeUpdate(buf[at:]); update.Kind {
		case updatedItem:
			items[update.Slot] = true
		case updatedTurn:
			turns[update.Slot] = true
		}
	}
	firstItem, err := x.firstItemCreatedAt(length)
	if err != nil {
		return nil, nil, err
	}
	for slot := firstItem; slot < x.items.n; slot++ {
		items[slot] = true
	}
	firstTurn, err := x.firstTurnCreatedAt(length)
	if err != nil {
		return nil, nil, err
	}
	for slot := firstTurn; slot < x.turns.n; slot++ {
		turns[slot] = true
	}
	return slices.Sorted(maps.Keys(items)), slices.Sorted(maps.Keys(turns)), nil
}

// firstUpdateAt binary-searches the update log for the first update an entry
// at or past offset caused.
func (x *Index) firstUpdateAt(offset int64) (uint64, error) {
	slot, err := x.updates.search(func(buf []byte) bool { return decodeUpdate(buf).Offset < offset })
	if err != nil {
		return 0, x.fail(err)
	}
	return slot, nil
}

// firstItemCreatedAt binary-searches the item records, sorted by position and
// so by their opener's offset, for the first one an entry at or past offset
// opened.
func (x *Index) firstItemCreatedAt(offset int64) (uint64, error) {
	slot, err := x.items.search(func(buf []byte) bool { return decodeItem(buf).Opener.Offset < offset })
	if err != nil {
		return 0, x.fail(err)
	}
	return slot, nil
}

// firstTurnCreatedAt binary-searches the turn summaries, appended in the file
// order their first entry created them, for the first one an entry at or past
// offset opened.
func (x *Index) firstTurnCreatedAt(offset int64) (uint64, error) {
	slot, err := x.turns.search(func(buf []byte) bool { return decodeTurn(buf).FirstOffset < offset })
	if err != nil {
		return 0, x.fail(err)
	}
	return slot, nil
}

// fail marks the index for a rebuild when a read found it inconsistent.
func (x *Index) fail(err error) error {
	if errors.Is(err, errCorrupt) {
		x.stale = true
		if x.refusing {
			// The refusal, not the raw error, so the repair registers
			// immediately; the stale mark survives it for an ordinary
			// handle's next extension.
			return x.refuseRebuild()
		}
	}
	return err
}

func (x *Index) preludeCandidate(i int) appitempaging.TranscriptItemCandidate {
	turn := *x.prelude
	turn.Items = nil
	item := x.prelude.Items[i]
	position := appwire.ThreadItemPosition{Entry: 0, Item: uint32(i)}
	item.Position = &position
	item.TranscriptKey = ItemKey(turn.ID, position)
	return appitempaging.TranscriptItemCandidate{
		TurnID:          turn.ID,
		Turn:            turn,
		Item:            item,
		Position:        position,
		HasEarlierItems: i > 0,
		HasLaterItems:   i+1 < len(x.prelude.Items),
	}
}

// lastCandidate is the very last item overall (prelude or indexed), or nil
// when the index holds none yet.
func (x *Index) lastCandidate(r *reader) (*appitempaging.TranscriptItemCandidate, error) {
	total := x.preludeCount() + x.items.n
	if total == 0 {
		return nil, nil
	}
	if x.items.n == 0 {
		c := x.preludeCandidate(int(total - 1))
		return &c, nil
	}
	candidates, err := x.span(r, x.items.n-1, x.items.n)
	if err != nil {
		return nil, x.fail(err)
	}
	return &candidates[0], nil
}

// lastTurnItemCount is how many items the last item's turn holds overall
// (not just within its opening entry): apptranscript.FlushUnpairedCommunicates
// positions a flushed item at this count, matching the full-file projection's
// appwire.Turn.Items length, which — unlike every other item's entry-relative
// Position.Item — counts every item the turn has accumulated. Items are
// appended in file order, so the last turn's are exactly the table's tail;
// counting backward from x.items.n-1 while the turn slot matches is bounded
// by that one turn's own item count.
func (x *Index) lastTurnItemCount(turnSlot uint32) (uint64, error) {
	var count uint64
	for slot := x.items.n; slot > 0; slot-- {
		buf, err := x.items.read(slot-1, 1)
		if err != nil {
			return 0, x.fail(err)
		}
		if decodeItem(buf).Turn != turnSlot {
			break
		}
		count++
	}
	return count, nil
}

// remapFlushPositions reassigns flushed's positions from
// apptranscript.FlushUnpairedCommunicates' own dense count (last.Items'
// append order) to a namespace reserved for this package's v2 positions.
// That count is not a safe Item value here: content parts can be sparse (a
// hidden echoed communicate call, an empty text part), so the same count can
// already be a persisted item's real part index within the entry — e.g. a
// single assistant entry [communicate, read_file] flushing its deferred
// communicate alongside its own part-1 read_file item. Real part indices
// never approach the top of uint32, so a flushed item positioned there can
// never collide with a persisted {Entry, Part} position (roborev finding on
// PR #2303, round 4). Scoped to this package: FlushUnpairedCommunicates'
// own numbering is production's v1 contract (server/appwire_turns.go and
// the bounded item-window/turn-window readers agree on it independently),
// left untouched.
func remapFlushPositions(turnID string, flushed []appwire.ThreadItem) {
	base := uint32(math.MaxUint32) - uint32(len(flushed)) + 1
	for i := range flushed {
		position := appwire.ThreadItemPosition{Entry: flushed[i].Position.Entry, Item: base + uint32(i)}
		flushed[i].Position = &position
		flushed[i].TranscriptKey = ItemKey(turnID, position)
	}
}

// pendingFlush computes the trailing items a communicate call the transcript
// ends on (no result yet) contributes: the same rendering
// apptranscript.FlushUnpairedCommunicates gives the whole-file projection,
// reproduced here so Latest/Before can include it — matching every production
// reader (server/appwire_turns.go, cmd/evener-hub/app_threadread.go), which
// all flush a read that reaches the transcript's tail. Returns nil when
// nothing is pending. Not persisted: recomputed from the builder's live
// commCalls/lastAssistant* state, which a pending call forces extend to keep
// accurate (see meta.PendingCommunicate).
func (x *Index) pendingFlush(r *reader) ([]appitempaging.TranscriptItemCandidate, error) {
	if len(x.builder.commCalls) == 0 {
		return nil, nil
	}
	var turnID, model string
	var stub appwire.Turn
	var items []appwire.ThreadItem
	if x.items.n == 0 {
		// No item record exists yet: every entry so far produced no visible
		// item — for instance the transcript opens on a bare deferred
		// communicate call. The whole-file projection still flushes into
		// the prelude turn when one exists (a system prompt); with neither
		// a prelude nor any item, there is nothing for
		// FlushUnpairedCommunicates to attach to, matching its own
		// len(*turns)==0 no-op.
		if x.prelude == nil {
			return nil, nil
		}
		turnID = x.prelude.ID
		stub = *x.prelude
		stub.Items = nil
		items = append([]appwire.ThreadItem(nil), x.prelude.Items...)
	} else {
		last, err := x.lastCandidate(r)
		if err != nil || last == nil {
			return nil, err
		}
		buf, err := x.items.read(x.items.n-1, 1)
		if err != nil {
			return nil, x.fail(err)
		}
		record := decodeItem(buf)
		itemCount, err := x.lastTurnItemCount(record.Turn)
		if err != nil {
			return nil, err
		}
		if record.Flags&itemUnpaired != 0 {
			// That item holds the reserved positions of its entry. No entry
			// after it has an item, so the next one's are free.
			last.Item.Position = &appwire.ThreadItemPosition{Entry: record.Entry + 1}
		}
		turnID = last.TurnID
		stub = last.Turn
		model = last.Model
		items = make([]appwire.ThreadItem, itemCount)
		items[itemCount-1] = last.Item
	}
	reg, err := x.pendingRegistry(r)
	if err != nil {
		return nil, err
	}
	before := len(items)
	turns := []appwire.Turn{{ID: turnID, Items: items}}
	if !apptranscript.FlushUnpairedCommunicates(&turns, reg) {
		return nil, nil
	}
	flushed := turns[0].Items[before:]
	remapFlushPositions(turnID, flushed)
	candidates := make([]appitempaging.TranscriptItemCandidate, len(flushed))
	for i := range flushed {
		candidates[i] = appitempaging.TranscriptItemCandidate{
			TurnID:          turnID,
			Turn:            stub,
			Item:            flushed[i],
			Position:        *flushed[i].Position,
			HasEarlierItems: true,
			HasLaterItems:   i+1 < len(flushed),
			Model:           model,
		}
	}
	return candidates, nil
}

// pendingRegistry rebuilds the ToolCallRegistry state pendingFlush needs by
// replaying, in file order, every still-open communicate call's assistant
// entry (for CommRawArgs) and the entry that most recently set
// LastAssistantText (for the echo check) — the same replay projectWithContext
// does for one item's Context, generalized to the builder's whole live
// pending state.
func (x *Index) pendingRegistry(r *reader) (*apptranscript.ToolCallRegistry, error) {
	type pending struct {
		pos    contributor
		turnID string
	}
	seen := map[int64]bool{}
	var replay []pending
	add := func(pos contributor, turnID string) {
		if pos.Length == 0 || seen[pos.Offset] {
			return
		}
		seen[pos.Offset] = true
		replay = append(replay, pending{pos, turnID})
	}
	for _, state := range x.builder.commCalls {
		add(state.pos, state.turnID)
	}
	if x.builder.lastAssistantKnown {
		add(x.builder.lastAssistantPos, x.builder.lastAssistantTurnID)
	}
	slices.SortFunc(replay, func(a, b pending) int { return cmp.Compare(a.pos.Ordinal, b.pos.Ordinal) })
	reg := apptranscript.NewToolCallRegistry()
	for _, p := range replay {
		entry, err := r.entry(p.pos.Offset, p.pos.Length)
		if err != nil {
			return nil, err
		}
		apptranscript.ProjectEntryParts(p.turnID, int(p.pos.Ordinal)+1, *entry, reg, nil, apptranscript.ToolResultOutputImages)
	}
	// The lastAssistant entry replayed above for its text may itself carry a
	// communicate call that a later (unreplayed) result entry already
	// consumed — replaying it in isolation reintroduces that resolved call's
	// CommRawArgs, since ProjectEntryParts cannot know a later entry deleted
	// it. Prune to exactly the calls commCalls still tracks as pending.
	for id := range reg.CommRawArgs {
		if _, ok := x.builder.commCalls[id]; !ok {
			delete(reg.CommRawArgs, id)
			delete(reg.CommAuthorship, id)
		}
	}
	if x.builder.lastAssistantKnown {
		reg.LastAssistantText = x.builder.lastAssistantText
		reg.LastAssistantTurnID = x.builder.lastAssistantTurnID
	}
	return reg, nil
}

func newReader(x *Index) *reader {
	return &reader{x: x, entries: map[int64]*schema.Turn{}, projections: map[projectionKey]projection{}, turns: map[uint32]stampedTurn{}}
}

// reader projects one read's items, decoding each entry, projecting each
// contributor and stamping each turn once.
type reader struct {
	x           *Index
	entries     map[int64]*schema.Turn
	projections map[projectionKey]projection
	turns       map[uint32]stampedTurn
}

// stampedTurn is a turn stamped from its summary, and the turn's model.
type stampedTurn struct {
	turn  appwire.Turn
	model string
	// count is the turn's recorded item count across all its fragments, so an
	// item inside a reopened turn can report whether later items follow it.
	count uint32
}

// projectionKey is one projection of an entry: its seed is the tool name of
// callID, when the contributor carries one.
type projectionKey struct {
	offset int64
	callID string
	named  bool
}

type projection struct {
	items []appwire.ThreadItem
	parts []int
}

func (r *reader) entry(offset int64, length uint32) (*schema.Turn, error) {
	if entry, ok := r.entries[offset]; ok {
		return entry, nil
	}
	entry, err := r.x.readEntry(offset, length)
	if err != nil {
		return nil, err
	}
	r.entries[offset] = entry
	return entry, nil
}

// readLine reads the transcript line of length bytes at offset. A damaged
// record can name any place, so a long line must lie within the transcript
// before it sizes a buffer.
func (x *Index) readLine(offset int64, length uint32) ([]byte, error) {
	if length > longLineBytes {
		info, err := x.transcript.Stat()
		if err != nil {
			return nil, fmt.Errorf("stat transcript: %w", err)
		}
		if offset < 0 || int64(length) > info.Size()-offset {
			return nil, fmt.Errorf("%w: transcript entry past the transcript's end", errCorrupt)
		}
	}
	line := make([]byte, length)
	if _, err := x.transcript.ReadAt(line, offset); err != nil {
		return nil, fmt.Errorf("%w: read transcript entry: %w", errCorrupt, err)
	}
	return line, nil
}

// longLineBytes is the line length from which readLine checks the transcript's
// size first.
const longLineBytes = 1 << 20

// readEntry reads and decodes the entry line of length bytes at offset.
func (x *Index) readEntry(offset int64, length uint32) (*schema.Turn, error) {
	line, err := x.readLine(offset, length)
	if err != nil {
		return nil, err
	}
	// The index strictly decoded this line when it indexed it, and
	// validation proves the bytes unchanged since.
	entry, err := transcript.DecodeValidatedEntry(bytes.TrimSpace(line))
	if err != nil {
		return nil, fmt.Errorf("%w: decode transcript entry at %d: %w", errCorrupt, offset, err)
	}
	return &entry.Turn, nil
}

// turn stamps a turn from its summary: a legacy turn as
// apptranscript.StampGroupedTurn stamps it from its entries, a new-format
// turn by the read model's status rules.
func (r *reader) turn(slot uint32) (stampedTurn, error) {
	if stamped, ok := r.turns[slot]; ok {
		return stamped, nil
	}
	buf, err := r.x.turns.read(uint64(slot), 1)
	if err != nil {
		return stampedTurn{}, err
	}
	record := decodeTurn(buf)
	id, err := r.x.strings.get(record.ID)
	if err != nil {
		return stampedTurn{}, err
	}
	model, err := r.x.strings.get(record.Model)
	if err != nil {
		return stampedTurn{}, err
	}
	turn := appwire.Turn{ID: string(id), ItemsView: appwire.TurnItemsViewFull, Status: appwire.TurnStatusCompleted, Version: record.Version}
	switch record.Status {
	case statusFailed:
		turn.Status = appwire.TurnStatusFailed
		if record.FailureLength > 0 {
			failure, err := r.entry(record.FailureOffset, record.FailureLength)
			if err != nil {
				return stampedTurn{}, err
			}
			apptranscript.StampTurnFailure(&turn, *failure)
		}
	case statusInterrupted:
		turn.Status = appwire.TurnStatusInterrupted
	case statusOpen:
		turn.Status = appwire.TurnStatusInProgress
	}
	if record.HasCompletion {
		duration := record.DurationMS
		turn.DurationMS = &duration
		if record.CompletedAt != 0 {
			completedAt := record.CompletedAt
			turn.CompletedAt = &completedAt
		}
	}
	if record.Started {
		startedAt := record.StartedAt
		turn.StartedAt = &startedAt
	}
	cacheRead := int(record.Usage[2])
	turn.Usage = appwire.EvenerUsageFromLLM(llm.Usage{
		InputTokens:     int(record.Usage[0]),
		OutputTokens:    int(record.Usage[1]),
		CacheReadTokens: &cacheRead,
		TotalTokens:     int(record.Usage[3]),
	})
	stamped := stampedTurn{turn: turn, model: string(model), count: record.ItemCount}
	r.turns[slot] = stamped
	return stamped, nil
}

// item projects one item from its contributor entries: the opener's item at
// the record's part, folded with every later item of the same call.
func (r *reader) item(record itemRecord, turnID string) (appwire.ThreadItem, error) {
	if record.Flags&itemUnreadable != 0 {
		return r.unreadable(record, turnID)
	}
	if record.Flags&itemUnpaired != 0 {
		return r.unpaired(record, turnID)
	}
	callID := ""
	if record.Call.Len > 0 {
		call, err := r.x.strings.get(record.Call)
		if err != nil {
			return appwire.ThreadItem{}, err
		}
		callID = string(call)
	}
	var items []appwire.ThreadItem
	var parts []int
	var err error
	if record.Context.Len > 0 {
		items, parts, err = r.projectWithContext(record, turnID)
	} else {
		items, parts, err = r.project(record.Opener, callID, turnID)
	}
	if err != nil {
		return appwire.ThreadItem{}, err
	}
	at := -1
	for i, part := range parts {
		if part == int(record.Part) {
			at = i
		}
	}
	if at < 0 {
		return appwire.ThreadItem{}, fmt.Errorf("%w: entry %d projects no item at part %d", errCorrupt, record.Entry-1, record.Part)
	}
	item := items[at]
	openerID, openerRoundID := item.ID, item.RoundID
	if callID != "" {
		opener, err := r.entry(record.Opener.Offset, record.Opener.Length)
		if err != nil {
			return appwire.ThreadItem{}, err
		}
		// A legacy entry's later items of the same call merge into its
		// first; each new-format item is its own part's.
		identity := opener.Format == schema.TurnFormatIdentity
		if !identity {
			item = foldCall(item, items[at+1:], callID)
		}
		later, err := r.x.strings.get(record.Middle)
		if err != nil {
			return appwire.ThreadItem{}, err
		}
		contributors, err := decodeContributors(later)
		if err != nil {
			return appwire.ThreadItem{}, err
		}
		if record.Completer.Length > 0 {
			contributors = append(contributors, record.Completer)
		}
		var echoes []appwire.ThreadItem
		var completedAtEntry uint64
		cutOff := false
		for _, c := range contributors {
			entry, err := r.entry(c.Offset, c.Length)
			if err != nil {
				return appwire.ThreadItem{}, err
			}
			if entry.Kind == schema.TurnCommunicate && item.Type == "agentMessage" {
				projected, _, err := r.project(c, callID, turnID)
				if err != nil {
					return appwire.ThreadItem{}, err
				}
				for _, communication := range projected {
					if communication.Observation != nil {
						echoes = append(echoes, communication)
					}
				}
				continue
			}
			if completion := entry.Completion; entry.Kind == schema.TurnCompletion && completion != nil && completion.AcceptedCommunicateCallID != "" && item.Type == "agentMessage" {
				if item.Observation != nil && item.CallID == completion.AcceptedCommunicateCallID {
					item.Observation.TerminalAccepted = new(true)
				}
				for i := range echoes {
					if echoes[i].CallID == completion.AcceptedCommunicateCallID {
						echoes[i].Observation.TerminalAccepted = new(true)
					}
				}
				if completion.ReplacementReply != nil {
					item.Text = *completion.ReplacementReply
				}
				continue
			}
			if len(echoes) > 0 && (entry.Kind == schema.TurnToolResults || entry.Kind == schema.TurnTool) {
				for i := range echoes {
					if echoes[i].Observation.EndTurn {
						if accepted := apptranscript.CommunicateTerminalAccepted(*entry, echoes[i].CallID); accepted != nil {
							echoes[i].Observation.TerminalAccepted = accepted
						}
					}
				}
				continue
			}
			if item.Observation != nil && item.Observation.EndTurn && (entry.Kind == schema.TurnToolResults || entry.Kind == schema.TurnTool) {
				if accepted := apptranscript.CommunicateTerminalAccepted(*entry, callID); accepted != nil {
					item.Observation.TerminalAccepted = accepted
				}
				// The communicate message is not a tool item. Its result can
				// change observation evidence, but must not fold its output
				// into the displayed message or change the item type.
				continue
			}
			if !identity && apptranscript.EndsWaitForResults(entry) {
				// The session moved on without a result for a legacy call
				// (builder.endWait). One recorded after all, as a later
				// contributor, still says how the call ended.
				item.Status = appwire.TurnStatusInterrupted
				continue
			}
			switch entry.Kind {
			case schema.TurnCompletion, schema.TurnReopen:
				// The execution's run ended with no results for the call:
				// the call was interrupted (builder.interruptAwaitedCalls).
				cutOff = true
				item.Status = appwire.TurnStatusInterrupted
				continue
			case schema.TurnTool, schema.TurnToolResults:
				completedAtEntry = c.Ordinal + 1
			}
			items, _, err := r.project(c, callID, turnID)
			if err != nil {
				return appwire.ThreadItem{}, err
			}
			item = foldCall(item, items, callID)
			if cutOff {
				// A result recorded once the run had ended says why the call
				// has no outcome of its own. It does not change how it ended.
				item.Status = appwire.TurnStatusInterrupted
			}
		}
		if len(echoes) > 0 {
			winner := echoes[0]
			for _, echo := range echoes {
				if accepted := echo.Observation.TerminalAccepted; echo.Observation.EndTurn && accepted != nil && *accepted {
					winner = echo
					break
				}
			}
			item.CallID, item.Observation = winner.CallID, winner.Observation
		}
		finishCommandFold(&item, openerID, openerRoundID, identity, completedAtEntry)
	}
	if item.ConversationProvenance != nil {
		stampConversationProvenance(&item)
	}
	item.TurnID = turnID
	position := appwire.ThreadItemPosition{Entry: record.Entry, Item: record.Part}
	item.Position = &position
	item.TranscriptKey = ItemKey(turnID, position)
	return item, nil
}

// unreadable projects a quarantined entry: one error notice naming its
// ordinal and why it does not decode, which decoding the line again tells.
func (r *reader) unreadable(record itemRecord, turnID string) (appwire.ThreadItem, error) {
	ordinal := record.Opener.Ordinal
	line, err := r.x.readLine(record.Opener.Offset, record.Opener.Length)
	if err != nil {
		return appwire.ThreadItem{}, err
	}
	reason := "it does not decode"
	if _, err := transcript.DecodeEntry(bytes.TrimSpace(line)); err != nil {
		reason = err.Error()
	}
	position := appwire.ThreadItemPosition{Entry: record.Entry, Item: record.Part}
	return appwire.ThreadItem{
		Type:          "systemMessage",
		ID:            fmt.Sprintf("item_unreadable_%d", ordinal),
		TranscriptKey: ItemKey(turnID, position),
		Position:      &position,
		TurnID:        turnID,
		Description:   "Unreadable transcript entry",
		Text:          fmt.Sprintf("transcript entry %d could not be read: %s", ordinal, reason),
		Status:        appwire.TurnStatusCompleted,
		EventKind:     appwire.ThreadItemEventKindError,
		Version:       record.Version,
	}, nil
}

// unpaired projects the message of a communicate call no result answered, from
// the entries that hold it (see builder.settleUnpaired).
func (r *reader) unpaired(record itemRecord, turnID string) (appwire.ThreadItem, error) {
	call, err := r.x.strings.get(record.Call)
	if err != nil {
		return appwire.ThreadItem{}, err
	}
	reg, err := r.contextRegistry(record)
	if err != nil {
		return appwire.ThreadItem{}, err
	}
	maps.DeleteFunc(reg.CommRawArgs, func(id, _ string) bool { return id != string(call) })
	turns := []appwire.Turn{{ID: turnID}}
	if !apptranscript.FlushUnpairedCommunicates(&turns, reg) {
		return appwire.ThreadItem{}, fmt.Errorf("%w: no message at entry %d part %d", errCorrupt, record.Entry-1, record.Part)
	}
	item := turns[0].Items[0]
	position := appwire.ThreadItemPosition{Entry: record.Entry, Item: record.Part}
	item.Position = &position
	item.TranscriptKey = ItemKey(turnID, position)
	return item, nil
}

// project projects a contributor entry with the tool name the whole-file
// projection held for the call when it projected the entry.
func (r *reader) project(c contributor, callID, turnID string) ([]appwire.ThreadItem, []int, error) {
	key := projectionKey{offset: c.Offset, callID: callID, named: c.Name.Len > 0}
	if cached, ok := r.projections[key]; ok {
		return cached.items, cached.parts, nil
	}
	entry, err := r.entry(c.Offset, c.Length)
	if err != nil {
		return nil, nil, err
	}
	seed := map[string]string{}
	if key.named {
		name, err := r.x.strings.get(c.Name)
		if err != nil {
			return nil, nil, err
		}
		seed[callID] = string(name)
	}
	items, parts := apptranscript.ProjectEntryParts(turnID, int(c.Ordinal)+1, *entry, &apptranscript.ToolCallRegistry{Names: seed}, apptranscript.AddressedImageProjector, apptranscript.ToolResultOutputImages)
	r.projections[key] = projection{items: items, parts: parts}
	return items, parts, nil
}

// projectWithContext projects record.Opener for a deferred communicate result
// item: unlike project, Opener alone never carries enough ToolCallRegistry
// state (the assistant entry that issued the call renders no item of its
// own, so Names/CommRawArgs/LastAssistantText/LastAssistantTurnID are not
// recoverable from Opener). It replays record.Context's entries first — in
// file order, exactly as the whole-file projection's single threaded
// registry would have processed them — discarding their own items, then
// projects Opener with the registry those replays built. Not cached: these
// items are a small, rare subset of a read, from legacy or inherited identity
// calls. Format-aware replay preserves identity text runs for echo suppression.
func (r *reader) projectWithContext(record itemRecord, turnID string) ([]appwire.ThreadItem, []int, error) {
	reg, err := r.contextRegistry(record)
	if err != nil {
		return nil, nil, err
	}
	entry, err := r.entry(record.Opener.Offset, record.Opener.Length)
	if err != nil {
		return nil, nil, err
	}
	items, parts := apptranscript.ProjectEntryParts(turnID, int(record.Opener.Ordinal)+1, *entry, reg, nil, apptranscript.ToolResultOutputImages)
	return items, parts, nil
}

// contextRegistry replays record.Context's entries, in file order, into the
// registry the whole-file projection held after them.
func (r *reader) contextRegistry(record itemRecord) (*apptranscript.ToolCallRegistry, error) {
	buf, err := r.x.strings.get(record.Context)
	if err != nil {
		return nil, err
	}
	context, err := decodeContextEntries(buf)
	if err != nil {
		return nil, err
	}
	reg := apptranscript.NewToolCallRegistry()
	for _, ce := range context {
		entry, err := r.entry(ce.Offset, ce.Length)
		if err != nil {
			return nil, err
		}
		turnID, err := r.x.strings.get(ce.TurnID)
		if err != nil {
			return nil, err
		}
		apptranscript.ProjectEntryParts(string(turnID), int(ce.Ordinal)+1, *entry, reg, nil, apptranscript.ToolResultOutputImages)
	}
	return reg, nil
}

func foldCall(item appwire.ThreadItem, later []appwire.ThreadItem, callID string) appwire.ThreadItem {
	for _, next := range later {
		if apptranscript.MergesByCallID(next) && next.CallID == callID {
			item = apptranscript.MergeThreadItems(item, next)
		}
	}
	return item
}

// finishCommandFold stamps what the reader derives from a command's
// contributor entries. A new-format item that spans entries keeps its
// opener's identity, which the per-part result item does not carry.
func finishCommandFold(item *appwire.ThreadItem, openerID, openerRoundID string, identity bool, completedAtEntry uint64) {
	item.CompletedAtEntry = completedAtEntry
	if identity {
		item.ID, item.RoundID = openerID, openerRoundID
	}
}

// stampConversationProvenance names the folded item itself as the durable
// source of its conversation provenance: a fold adopts the completer's
// provenance (or borrows the opener's) but keeps the opener's durable ID.
func stampConversationProvenance(item *appwire.ThreadItem) {
	if item.ConversationProvenance == nil {
		return
	}
	item.ConversationProvenance = appwire.ClonePointer(item.ConversationProvenance)
	item.ConversationProvenance.SourceItemID = item.ID
}

// Outline reads the newest outline window. The window is pre-budgeted against
// byteBudget (default 1 MiB) using the stored outline sizes, and it includes
// the stripped prelude and any pending-communicate flush. Like Latest, the
// returned window carries the snapshot's latest execution frontier.
func (x *Index) Outline(limit int, byteBudget int) (Window, error) {
	limit, err := appwire.NormalizeTranscriptItemLimitForView(limit, appwire.ItemsViewOutline)
	if err != nil {
		return Window{}, err
	}
	budget := normalizeOutlineBudget(byteBudget)
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.readWindow(func(r *reader) (Window, error) {
		flush, err := x.pendingFlush(r)
		if err != nil {
			return Window{}, err
		}
		window, err := x.outlineWindow(r, x.preludeCount()+x.items.n+uint64(len(flush)), limit, budget, flush)
		if err != nil {
			return Window{}, err
		}
		window.LatestExecutionTurnID, err = x.latestExecutionTurnID()
		return window, err
	})
}

// OutlineBefore reads the outline window ending just before the position. Like
// Before, the returned window carries the snapshot's latest execution
// frontier.
func (x *Index) OutlineBefore(before appwire.ThreadItemPosition, limit int, byteBudget int) (Window, error) {
	limit, err := appwire.NormalizeTranscriptItemLimitForView(limit, appwire.ItemsViewOutline)
	if err != nil {
		return Window{}, err
	}
	budget := normalizeOutlineBudget(byteBudget)
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.readWindow(func(r *reader) (Window, error) {
		flush, err := x.pendingFlush(r)
		if err != nil {
			return Window{}, err
		}
		end, err := x.rank(before, flush)
		if err != nil {
			return Window{}, err
		}
		window, err := x.outlineWindow(r, end, limit, budget, flush)
		if err != nil {
			return Window{}, err
		}
		window.LatestExecutionTurnID, err = x.latestExecutionTurnID()
		return window, err
	})
}

// OutlineSince returns the current outline form of everything that changed at
// or after length. deltaFits is false when the update log cannot answer, a
// communicate call is pending, or the delta exceeds limit or byteBudget.
func (x *Index) OutlineSince(length int64, limit int, byteBudget int) (Changes, bool, error) {
	limit, err := appwire.NormalizeTranscriptItemLimitForView(limit, appwire.ItemsViewOutline)
	if err != nil {
		return Changes{}, false, err
	}
	budget := normalizeOutlineBudget(byteBudget)
	x.mu.Lock()
	defer x.mu.Unlock()
	var changes Changes
	fits := true
	err = x.locked(false, func() error {
		if x.meta.PendingCommunicate {
			fits = false
			return nil
		}
		itemSlots, turnSlots, err := x.changedSlots(length)
		if errors.Is(err, ErrUpdateLogTruncated) {
			fits = false
			return nil
		}
		if err != nil {
			return err
		}
		if len(itemSlots) > limit {
			fits = false
			return nil
		}
		r := newReader(x)
		prelude := x.preludeCount()
		bytesUsed := 0
		outlined := make([]appitempaging.TranscriptItemCandidate, 0, len(itemSlots))
		for _, slot := range itemSlots {
			candidate, size, err := x.outlineCandidateAt(r, prelude+slot, nil)
			if err != nil {
				return err
			}
			if bytesUsed+size > budget {
				fits = false
				return nil
			}
			outlined = append(outlined, candidate)
			bytesUsed += size
		}
		delta := Changes{Incarnation: x.meta.Incarnation, Length: x.meta.Length}
		delta.Items = outlined
		bytesUsed = 0
		for i := range outlined {
			data, err := json.Marshal(outlined[i].Item)
			if err != nil {
				return x.fail(err)
			}
			bytesUsed += len(data)
		}
		for _, slot := range turnSlots {
			stamped, err := r.turn(uint32(slot))
			if err != nil {
				return x.fail(err)
			}
			data, err := json.Marshal(stamped.turn)
			if err != nil {
				return x.fail(err)
			}
			bytesUsed += len(data)
			delta.Turns = append(delta.Turns, stamped.turn)
		}
		if bytesUsed > budget {
			fits = false
			return nil
		}
		changes = delta
		return nil
	})
	return changes, fits, err
}

// PendingCommunicate reports whether the transcript's tail is a communicate
// call with no result yet.
func (x *Index) PendingCommunicate() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	pending := false
	_ = x.locked(false, func() error {
		pending = x.meta.PendingCommunicate
		return nil
	})
	return pending
}

// CandidatesAt returns the full projected items at positions, plus the
// positions the snapshot does not hold, under one shared lock.
func (x *Index) CandidatesAt(positions []appwire.ThreadItemPosition) ([]appitempaging.TranscriptItemCandidate, []appwire.ThreadItemPosition, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	var found []appitempaging.TranscriptItemCandidate
	var missing []appwire.ThreadItemPosition
	err := x.locked(false, func() error {
		r := newReader(x)
		flush, err := x.pendingFlush(r)
		if err != nil {
			return err
		}
		seen := make(map[appwire.ThreadItemPosition]bool, len(positions))
		for _, position := range positions {
			if seen[position] {
				continue
			}
			seen[position] = true
			rank, err := x.rank(position, flush)
			if errors.Is(err, errCorrupt) || errors.Is(err, ErrRebuildRequired) {
				return err
			}
			if err != nil {
				missing = append(missing, position)
				continue
			}
			prelude := x.preludeCount()
			switch {
			case rank < prelude:
				found = append(found, x.preludeCandidate(int(rank)))
			case rank < prelude+x.items.n:
				candidates, err := x.span(r, rank-prelude, rank-prelude+1)
				if err != nil {
					return err
				}
				found = append(found, candidates...)
			default:
				index := rank - (prelude + x.items.n)
				if index >= uint64(len(flush)) {
					missing = append(missing, position)
					continue
				}
				found = append(found, flush[index])
			}
		}
		return nil
	})
	return found, missing, err
}

// outlineWindow reads outline candidates ranked [end-limit, end), keeping the
// newest suffix that fits byteBudget so a budgeted page never hides the rows
// nearest the requested boundary. At least one candidate is always served.
func (x *Index) outlineWindow(r *reader, end uint64, limit, byteBudget int, flush []appitempaging.TranscriptItemCandidate) (Window, error) {
	window := Window{Incarnation: x.meta.Incarnation, Length: x.meta.Length}
	var err error
	window.LatestExecutionTurnID, err = x.latestExecutionTurnID()
	if err != nil {
		return Window{}, err
	}
	if end == 0 {
		return window, nil
	}
	start := end - min(end, uint64(limit))
	first := end
	bytesUsed := 0
	for rank := end; rank > start; rank-- {
		candidate, size, err := x.outlineCandidateAt(r, rank-1, flush)
		if err != nil {
			return Window{}, err
		}
		if len(window.Candidates) > 0 && bytesUsed+size > byteBudget {
			break
		}
		window.Candidates = append(window.Candidates, candidate)
		bytesUsed += size
		first = rank - 1
	}
	slices.Reverse(window.Candidates)
	window.HasOlder = first > 0
	return window, nil
}

// outlineCandidateAt reads and strips the outline candidate at rank.
func (x *Index) outlineCandidateAt(r *reader, rank uint64, flush []appitempaging.TranscriptItemCandidate) (appitempaging.TranscriptItemCandidate, int, error) {
	prelude := x.preludeCount()
	if rank < prelude {
		candidate := x.preludeCandidate(int(rank))
		candidate.Item = apptranscript.StripToOutline(candidate.Item)
		return candidate, outlineJSONSize(candidate.Item), nil
	}
	if rank < prelude+x.items.n {
		slot := rank - prelude
		buf, err := x.items.read(slot, 1)
		if err != nil {
			return appitempaging.TranscriptItemCandidate{}, 0, x.fail(err)
		}
		record := decodeItem(buf)
		stamped, err := r.turn(record.Turn)
		if err != nil {
			return appitempaging.TranscriptItemCandidate{}, 0, x.fail(err)
		}
		item, err := x.outlineItem(r, record, stamped.turn.ID)
		if err != nil {
			return appitempaging.TranscriptItemCandidate{}, 0, err
		}
		position := appwire.ThreadItemPosition{Entry: record.Entry, Item: record.Part}
		if item.Position != nil {
			position = *item.Position
		}
		candidate := appitempaging.TranscriptItemCandidate{
			TurnID:          stamped.turn.ID,
			Turn:            stamped.turn,
			Item:            item,
			Position:        position,
			HasEarlierItems: record.ItemIndex > 0,
			HasLaterItems:   uint64(record.ItemIndex)+1 < uint64(stamped.count),
			Model:           stamped.model,
		}
		size := int(record.Outline.Len)
		if size == 0 {
			size = outlineJSONSize(item)
		}
		return candidate, size, nil
	}
	index := rank - (prelude + x.items.n)
	candidate := flush[index]
	candidate.Item = apptranscript.StripToOutline(candidate.Item)
	candidate.Item.EphemeralFlush = true
	return candidate, outlineJSONSize(candidate.Item), nil
}

// outlineItem reads the stored stripped item when the record names one and
// falls back to projecting and stripping the live item otherwise.
func (x *Index) outlineItem(r *reader, record itemRecord, turnID string) (appwire.ThreadItem, error) {
	if record.Outline.Len > 0 && x.outlines.file != nil {
		data, err := x.outlines.get(record.Outline)
		if err == nil {
			var item appwire.ThreadItem
			if json.Unmarshal(data, &item) == nil {
				position := appwire.ThreadItemPosition{Entry: record.Entry, Item: record.Part}
				item.TurnID = turnID
				item.Position = &position
				item.TranscriptKey = ItemKey(turnID, position)
				item.Version = record.Version
				return item, nil
			}
		}
	}
	item, err := r.item(record, turnID)
	if err != nil {
		return appwire.ThreadItem{}, err
	}
	item = apptranscript.StripToOutline(item)
	item.Version = record.Version
	return item, nil
}

// attachOutlineMeta adds the pre-extracted display metadata the live
// history/updated frame needs, without touching any full body field.
func (x *Index) attachOutlineMeta(candidates []appitempaging.TranscriptItemCandidate) {
	if len(candidates) == 0 {
		return
	}
	item := &candidates[0].Item
	item.ExitCode = apptranscript.PromoteLegacyExitCode(*item).ExitCode
	var meta *appwire.ThreadItemOutlineMeta
	position := item.Position
	if position == nil && len(candidates) == 1 {
		position = &candidates[0].Position
	}
	if position != nil {
		if slot, found, err := x.findItem(*position); err == nil && found {
			if buf, err := x.items.read(slot, 1); err == nil {
				meta = x.storedOutlineMeta(decodeItem(buf))
			}
		}
	}
	if meta == nil {
		meta = apptranscript.ExtractOutlineMeta(*item)
	}
	if meta != nil {
		item.OutlineMeta = meta
	}
}

// storedOutlineMeta reads an item record's stored outline metadata.
func (x *Index) storedOutlineMeta(record itemRecord) *appwire.ThreadItemOutlineMeta {
	if record.Outline.Len == 0 || x.outlines.file == nil {
		return nil
	}
	data, err := x.outlines.get(record.Outline)
	if err != nil {
		return nil
	}
	var item appwire.ThreadItem
	if json.Unmarshal(data, &item) != nil {
		return nil
	}
	return item.OutlineMeta
}

func normalizeOutlineBudget(byteBudget int) int {
	if byteBudget <= 0 {
		return 1 << 20
	}
	return byteBudget
}

func outlineJSONSize(item appwire.ThreadItem) int {
	data, err := json.Marshal(item)
	if err != nil {
		return 0
	}
	return len(data)
}
