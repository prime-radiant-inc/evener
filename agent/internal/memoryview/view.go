// Package memoryview holds what a session already knows of its memory: the
// index baseline of each scope, the pages it has read, the last projection
// each scope left, and the freshness of each index read in flight.
//
// View takes no locks, reads no files and starts no goroutines. The caller
// holds its own lock around every call, performs the reads, and hands View
// their results; View decides what those results mean for what the session
// knows. The zero value is ready to use.
package memoryview

import (
	"crypto/sha256"
	"errors"
	"maps"
	"os"
	"slices"

	"primeradiant.com/evener/agent/memorypages"
	"primeradiant.com/evener/internal/apptranscript"
)

// Baseline is the index the session already knows for a scope: the whole
// rendered index of a current scope, with the session's own page writes
// patched in, or that the scope has no pages. Its page lines are compared as
// a set, so their order carries no meaning. The zero value is an unknown scope.
type Baseline struct {
	Status, Index string
}

// Projection is a scope's index as one read found it. Content is the index as
// the model is shown it, within the projection budget; Index is the whole
// rendering, which baselines and change blocks compare, so a page moving
// past the budget is never a change.
type Projection struct {
	Scope, Status  string
	Content, Index string
	Truncated      bool
}

// ReadPageLimit bounds the pages per scope a session tracks for change
// notices, so each turn-start read stays within the refresh budget.
const ReadPageLimit = 32

// PageRecord is what the session last knew of a memory page it read: the
// content's digest, or that the page was absent.
type PageRecord struct {
	Sum    [sha256.Size]byte
	Absent bool
}

// RecordFromPage turns a page read into its record, reporting false when the
// read failed for any reason but absence.
func RecordFromPage(raw []byte, err error) (PageRecord, bool) {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return PageRecord{Absent: true}, true
	case err != nil:
		return PageRecord{}, false
	}
	return PageRecord{Sum: sha256.Sum256(raw)}, true
}

// IndexFlight is one scope's index read. Done closes once the worker has set
// Projection and Pages; the worker touches nothing else. Stale marks a result
// that no longer reflects what the session may rely on: the session's own
// write, compaction or revocation came after the read began. A stale flight
// keeps its slot until Done closes, then is discarded for a fresh read. Any
// other flight is a genuine read: one a boundary stopped waiting for keeps
// its slot, and once done the next boundary publishes it instead of reading
// again, so a slow read cannot keep every boundary from publishing.
type IndexFlight struct {
	Done chan struct{}
	// Projection and Pages are the result; guarded by the caller's lock
	// except for the worker's one write before it closes Done.
	Projection Projection
	// Pages holds the current record of each read page the flight checked.
	Pages map[string]PageRecord
	Stale bool
}

// View owns the memory knowledge of one session, per scope.
type View struct {
	lastProjected map[string]Projection
	everProjected map[string]bool
	// baseline holds, per scope, the index the session already knows: the
	// last current one projected to it, or the one it wrote or deleted
	// itself. Compaction and any non-current projection clear it; a
	// resumed session starts without one.
	baseline map[string]Baseline
	// readPages holds, per scope and page path, what the session last knew
	// of each page it read with memory_read; only these pages get change
	// notices. Compaction keeps them; a resumed session starts without any.
	readPages map[string]map[string]PageRecord
	// readPageOrder lists, per scope, the tracked pages from least to most
	// recently read with memory_read; it bounds readPages.
	readPageOrder map[string][]string
	flights       map[string]*IndexFlight
}

// OwnWriteAdoptsBaseline reports whether the session's own write to scope is
// patched into a baseline: the one it already has, or an empty one when the
// last projection found the scope missing, so the model knows it held nothing
// before the write. After any other state, such as unavailable, the model
// never saw the index; the scope stays unknown and the next boundary delivers
// it in full.
func (v *View) OwnWriteAdoptsBaseline(scope string) bool {
	_, known := v.baseline[scope]
	return known || v.lastProjected[scope].Status == "missing"
}

// Tracks reports whether page (the slash path the scope lists it at) is one
// of the scope's read pages.
func (v *View) Tracks(scope, page string) bool {
	_, tracked := v.readPages[scope][page]
	return tracked
}

// RecordOwnIndex records the session's own write of the page at rel in scope.
// A read already in flight started before the write, so its result is
// discarded. When adopt holds, line (the page's index line, or "" when it no
// longer exists) replaces the page's old line in the baseline; a scope left
// with no page lines is missing. A failed read-back forgets the scope, so the
// next boundary delivers it in full.
func (v *View) RecordOwnIndex(scope string, adopt bool, rel, line string, err error) {
	v.MarkStale(scope)
	if !adopt {
		return
	}
	if err != nil {
		delete(v.baseline, scope)
		return
	}
	index := memorypages.PatchIndex(v.baseline[scope].Index, rel, line)
	if index == "" {
		v.setBaseline(scope, Baseline{Status: "missing"})
		return
	}
	v.setBaseline(scope, Baseline{Status: "current", Index: index})
}

// RecordContent records raw, the result of reading page file in scope, as
// what the session knows of it. startTracking marks a page the session read
// with memory_read, which starts tracking it; raw is then exactly what that
// read loaded, so a change landing after it is noticed. A failed read
// untracks the page. A read already in flight started before this, so its
// result is discarded.
func (v *View) RecordContent(scope, file string, raw []byte, err error, startTracking bool) {
	v.MarkStale(scope)
	record, ok := RecordFromPage(raw, err)
	if !ok {
		v.untrack(scope, file)
		return
	}
	if v.readPages == nil {
		v.readPages = map[string]map[string]PageRecord{}
	}
	if v.readPages[scope] == nil {
		v.readPages[scope] = map[string]PageRecord{}
	}
	v.readPages[scope][file] = record
	if startTracking {
		v.noteRead(scope, file)
	}
}

// noteRead makes page the most recently read page of scope and, past
// ReadPageLimit, stops tracking the least recently read one. Only
// memory_read counts as reading; the session's own change to a tracked page
// updates its record without moving it.
func (v *View) noteRead(scope, page string) {
	order := slices.DeleteFunc(v.readPageOrder[scope], func(p string) bool { return p == page })
	order = append(order, page)
	for len(order) > ReadPageLimit {
		delete(v.readPages[scope], order[0])
		order = order[1:]
	}
	if v.readPageOrder == nil {
		v.readPageOrder = map[string][]string{}
	}
	v.readPageOrder[scope] = order
}

// untrack stops tracking page.
func (v *View) untrack(scope, page string) {
	delete(v.readPages[scope], page)
	if order, ok := v.readPageOrder[scope]; ok {
		v.readPageOrder[scope] = slices.DeleteFunc(order, func(p string) bool { return p == page })
	}
}

// ReadPages lists the pages of scope the session has read.
func (v *View) ReadPages(scope string) []string {
	return slices.Sorted(maps.Keys(v.readPages[scope]))
}

// PageChanges names each read page of scope whose content differs from the
// session's record among observed, a page found removed included, and
// advances those records so a removal is never reported later. Page
// contents are never named or returned.
func (v *View) PageChanges(scope string, observed map[string]PageRecord) []string {
	var changes []string
	for _, page := range slices.Sorted(maps.Keys(observed)) {
		known, tracked := v.readPages[scope][page]
		now := observed[page]
		if !tracked || known == now {
			continue
		}
		v.readPages[scope][page] = now
		if !now.Absent {
			changes = append(changes, page)
		}
	}
	return changes
}

// Baseline returns the index the session already knows for scope.
func (v *View) Baseline(scope string) (Baseline, bool) {
	baseline, known := v.baseline[scope]
	return baseline, known
}

func (v *View) setBaseline(scope string, baseline Baseline) {
	if v.baseline == nil {
		v.baseline = map[string]Baseline{}
	}
	v.baseline[scope] = baseline
}

// Project reports the index against the baseline captured when the read
// settled. It advances the baseline even if the index only lost lines and
// the model gets no change notice. A known deletion stays silent.
func (v *View) Project(baseline Baseline, p Projection) string {
	if baseline.Status != "" {
		switch p.Status {
		case "current":
			v.setBaseline(p.Scope, Baseline{Status: p.Status, Index: p.Index})
			return deltaSection(baseline.Index, p)
		case baseline.Status:
			return ""
		}
	}

	// Even a suppressed first observation determines whether an own write
	// can establish a baseline. Only a projected current index establishes
	// one here, and it uses the whole index rather than the budgeted text.
	prior, exists := v.lastProjected[p.Scope]
	inContext := exists && prior == p
	suppressed := !inContext && !v.everProjected[p.Scope] && (p.Status == "missing" || p.Status == "revoked" || (p.Status == "current" && p.Content == ""))
	if p.Status == "current" && p.Content != "" {
		v.setBaseline(p.Scope, Baseline{Status: p.Status, Index: p.Index})
	} else {
		delete(v.baseline, p.Scope)
	}
	if v.lastProjected == nil {
		v.lastProjected = map[string]Projection{}
	}
	v.lastProjected[p.Scope] = p
	if inContext || suppressed {
		return ""
	}
	if v.everProjected == nil {
		v.everProjected = map[string]bool{}
	}
	v.everProjected[p.Scope] = true
	return apptranscript.MemoryIndexSection(p.Scope, p.Status, p.Truncated, p.Content)
}

// DeltaCap bounds a change section in bytes. Larger changes report a count.
const DeltaCap = 2048

// deltaSection reports only lines added since the baseline.
func deltaSection(baseline string, p Projection) string {
	added := memorypages.IndexAddedLines(baseline, p.Index)
	if len(added) == 0 {
		return ""
	}
	if section := apptranscript.MemoryIndexChangesSection(p.Scope, added); len(section) <= DeltaCap {
		return section
	}
	return apptranscript.MemoryIndexChangeCountsSection(p.Scope, len(added))
}

// Flight returns the scope's index read in flight, if any.
func (v *View) Flight(scope string) (*IndexFlight, bool) {
	flight, ok := v.flights[scope]
	return flight, ok
}

// StartFlight opens the scope's index read; the caller runs the read and
// closes Done.
func (v *View) StartFlight(scope string) *IndexFlight {
	flight := &IndexFlight{Done: make(chan struct{})}
	if v.flights == nil {
		v.flights = map[string]*IndexFlight{}
	}
	v.flights[scope] = flight
	return flight
}

// DropFlight removes the scope's read in flight.
func (v *View) DropFlight(scope string) {
	delete(v.flights, scope)
}

// MarkStale marks the scope's read in flight, if any, as one whose result no
// longer reflects what the session may rely on.
func (v *View) MarkStale(scope string) {
	if flight := v.flights[scope]; flight != nil {
		flight.Stale = true
	}
}

// ReusableFlight returns the read to keep at this boundary and whether its
// result is ready. Even a stale read occupies its slot until the worker stops.
// A fresh late result stays available until Settle consumes it.
func (v *View) ReusableFlight(scope string) (flight *IndexFlight, ready bool) {
	flight, ok := v.Flight(scope)
	if !ok {
		return nil, false
	}
	select {
	case <-flight.Done:
		if flight.Stale {
			v.DropFlight(scope)
			return nil, false
		}
		return flight, true
	default:
		return flight, false
	}
}

// Settle takes what a boundary may publish from the scope's flight: a
// completed fresh read's projection and page records, which leaves the slot
// and reports observed; a completed stale read is discarded. A read still
// running keeps its slot for the next boundary. Nothing observed yields an
// unavailable projection and no records, never a degraded result presented
// as freshly read.
func (v *View) Settle(scope string) (p Projection, pages map[string]PageRecord, observed bool) {
	flight, ready := v.ReusableFlight(scope)
	if !ready {
		return Projection{Scope: scope, Status: "unavailable"}, nil, false
	}
	v.DropFlight(scope)
	return flight.Projection, flight.Pages, true
}

// ResetAfterCompaction forgets every projection and baseline, so the model,
// whose context was folded away, next sees each scope's index in full, and
// stales every read in flight. Page records stay: compaction does not change
// what the session read.
func (v *View) ResetAfterCompaction() {
	v.lastProjected = nil
	v.baseline = nil
	for _, flight := range v.flights {
		flight.Stale = true
	}
}

// Restore seeds the scopes an index was projected to in restored or forked
// history. Only an index section counts as an observation: change and page
// sections say nothing about the index's state, and a scope never observed
// has its first missing or revoked state still to announce. Historical bytes
// are never a current read.
func (v *View) Restore(observed []string) {
	v.everProjected = map[string]bool{}
	for _, scope := range observed {
		v.everProjected[scope] = true
	}
}
