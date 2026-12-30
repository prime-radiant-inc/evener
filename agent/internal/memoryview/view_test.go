package memoryview

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/memorypages"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// project feeds p to the view as a boundary would and reports the section
// text it produced with the baseline it left.
func project(v *View, p Projection) (string, Baseline, bool) {
	prior, _ := v.Baseline(p.Scope)
	text := v.Project(prior, p)
	baseline, ok := v.Baseline(p.Scope)
	return text, baseline, ok
}

// section decodes the one memory-context section text carries, or fails the
// test.
func section(t *testing.T, text string) apptranscript.MemoryContextSection {
	t.Helper()
	sections, ok := apptranscript.ParseMemoryContext(llm.SystemNotificationOpenTag + apptranscript.MemoryContextBody([]string{text}) + llm.SystemNotificationCloseTag)
	if !ok || len(sections) != 1 {
		t.Fatalf("text is not one memory-context section: %q", text)
	}
	return sections[0]
}

// line is the index line of the page at path with description desc.
func line(path, desc string) string {
	return memorypages.IndexLine(memorypages.Page{Path: path, Description: desc})
}

// index is the index holding exactly these page lines.
func index(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

func current(scope, content string) Projection {
	return Projection{Scope: scope, Status: "current", Content: content, Index: content}
}

func completedFlight(v *View, scope string, p Projection, pages map[string]PageRecord) {
	flight := v.StartFlight(scope)
	flight.Projection, flight.Pages = p, pages
	close(flight.Done)
}

// An own write, a compaction and a revoked scope each stale the read in
// flight; nothing that read found reaches the model or the baseline
// afterwards, and the own write's baseline stands.
func TestStaleReadsNeverSupersedeTheOwnWriteOrCompaction(t *testing.T) {
	t.Parallel()
	const scope = "personal"
	v := &View{}
	a, b, c := line("a.md", "a"), line("b.md", "b"), line("c.md", "c")
	if _, baseline, ok := project(v, current(scope, index(a))); !ok || baseline != (Baseline{Status: "current", Index: index(a)}) {
		t.Fatalf("first projection left %+v known=%v", baseline, ok)
	}

	// A refresh starts, then the session writes its own page.
	flight := v.StartFlight(scope)
	v.RecordOwnIndex(scope, true, "b.md", b, nil)
	if !flight.Stale {
		t.Fatal("own write left the earlier read fresh")
	}
	if got, ready := v.ReusableFlight(scope); got != flight || ready {
		t.Fatal("stale read must hold its slot while running")
	}
	flight.Projection = current(scope, index(line("a.md", "stale")))
	close(flight.Done)
	if p, pages, observed := v.Settle(scope); observed || p.Status != "unavailable" || pages != nil {
		t.Fatalf("a stale completed read published %+v %v", p, pages)
	}
	if baseline, ok := v.Baseline(scope); !ok || baseline != (Baseline{Status: "current", Index: index(a, b)}) {
		t.Fatalf("own write lost the baseline: %+v known=%v", baseline, ok)
	}
	if _, ok := v.Flight(scope); ok {
		t.Fatal("settled flight kept its slot")
	}

	// A fresh read after the own write delivers only lines added since it.
	completedFlight(v, scope, current(scope, index(a, b, c)), nil)
	p, _, observed := v.Settle(scope)
	if !observed {
		t.Fatal("fresh completed read was not observed")
	}
	text, baseline, ok := project(v, p)
	if !ok || baseline.Index != p.Index {
		t.Fatalf("delta did not advance the index: %+v known=%v", baseline, ok)
	}
	got := section(t, text)
	if got.Kind != apptranscript.MemoryContextChanges || got.Scope != scope || !strings.Contains(got.Text, strconv.Quote(c)) || strings.Contains(got.Text, strconv.Quote(b)) {
		t.Fatalf("fresh read after own write reported %+v", got)
	}

	// Compaction forgets the baseline and stales whatever is still reading.
	running := v.StartFlight(scope)
	v.ResetAfterCompaction()
	if _, ok := v.Baseline(scope); ok {
		t.Fatal("compaction kept the baseline")
	}
	if !running.Stale {
		t.Fatal("compaction left an earlier read fresh")
	}
	running.Projection = current(scope, index(a))
	close(running.Done)
	if _, _, observed := v.Settle(scope); observed {
		t.Fatalf("a read from before compaction published %+v", p)
	}
	if _, ok := v.Baseline(scope); ok {
		t.Fatal("a stale read restored the compacted baseline")
	}

	// A revoked scope stales its read without any read at all.
	revoked := v.StartFlight("project")
	v.MarkStale("project")
	revoked.Projection = current("project", index(c))
	close(revoked.Done)
	if _, _, observed := v.Settle("project"); observed {
		t.Fatalf("a revoked scope's read published %+v", p)
	}

	// A stale result arriving between boundaries must allow a new read.
	completedFlight(v, scope, current(scope, index(a)), nil)
	v.ResetAfterCompaction()
	if got, ready := v.ReusableFlight(scope); got != nil || ready {
		t.Fatal("completed stale read prevented a fresh read")
	}
	if _, ok := v.Flight(scope); ok {
		t.Fatal("completed stale read still occupies the slot")
	}
}

// A running flight keeps its slot and projects nothing; the next boundary
// takes its result once it has completed.
func TestRunningFlightKeepsItsSlotUntilDone(t *testing.T) {
	t.Parallel()
	const scope = "project"
	v := &View{}
	flight := v.StartFlight(scope)
	if _, _, observed := v.Settle(scope); observed {
		t.Fatal("running flight was observed")
	}
	if got, ok := v.Flight(scope); !ok || got != flight {
		t.Fatal("running flight lost its slot")
	}
	p := current(scope, index(line("x.md", "x")))
	pages := map[string]PageRecord{"x.md": {Sum: sha256.Sum256([]byte("x"))}}
	flight.Projection, flight.Pages = p, pages
	close(flight.Done)
	if got, ready := v.ReusableFlight(scope); got != flight || !ready {
		t.Fatal("late fresh result was unavailable at the next boundary")
	}
	got, gotPages, observed := v.Settle(scope)
	if !observed || got != p || !maps.Equal(gotPages, pages) {
		t.Fatalf("completed flight published %+v %v", got, gotPages)
	}
	if _, ok := v.Flight(scope); ok {
		t.Fatal("settled flight kept its slot")
	}
}

// A first missing, revoked or empty index is not shown but is remembered, so
// the model hears about a page it then writes without hearing the empty
// index first; only a missing scope lets an own write set its baseline, and
// any state the model never saw as an index leaves the scope unknown.
func TestSuppressedProjectionIsRememberedAsTheScopeState(t *testing.T) {
	t.Parallel()
	v := &View{}
	if text, _, ok := project(v, Projection{Scope: "personal", Status: "missing"}); text != "" || ok {
		t.Fatalf("first missing projection produced %q known=%v", text, ok)
	}
	if !v.OwnWriteAdoptsBaseline("personal") {
		t.Fatal("own write after a first missing projection does not set the baseline")
	}
	if text, _, ok := project(v, Projection{Scope: "project", Status: "revoked"}); text != "" || ok {
		t.Fatalf("first revoked projection produced %q known=%v", text, ok)
	}
	if v.OwnWriteAdoptsBaseline("project") {
		t.Fatal("own write after a first revoked projection sets the baseline")
	}
	if text, _, ok := project(v, current("project", "")); text != "" || ok {
		t.Fatalf("first empty current projection produced %q known=%v", text, ok)
	}
	if _, _, ok := project(v, Projection{Scope: "project", Status: "unavailable"}); ok {
		t.Fatal("unavailable projection left a baseline")
	}
	if v.OwnWriteAdoptsBaseline("project") {
		t.Fatal("own write after an unavailable projection sets the baseline")
	}
	// A scope shown an index before now has its empty states announced, and
	// a missing state forgets the baseline.
	x := line("x.md", "x")
	if text, _, ok := project(v, current("project", index(x))); text == "" || !ok {
		t.Fatalf("current projection produced %q known=%v", text, ok)
	}
	text, _, _ := project(v, Projection{Scope: "project", Status: "missing"})
	if got := section(t, text); got.Kind != apptranscript.MemoryContextIndex || got.Index.State != "missing" {
		t.Fatalf("missing after current projected %+v", got)
	}
	if _, ok := v.Baseline("project"); ok {
		t.Fatal("missing projection kept a current baseline")
	}
	// Scopes are independent: personal was never shown an index, and the
	// empty current index of a scope observed missing is still suppressed.
	if text, _, _ := project(v, current("personal", "")); text != "" {
		t.Fatalf("personal empty index was shown: %q", text)
	}
}

// A projection already in context is delivered again as nothing, and the
// baseline it leaves is the whole index, not the budgeted content.
func TestRepeatedProjectionSaysNothingAndBaselinesTheWholeIndex(t *testing.T) {
	t.Parallel()
	v := &View{}
	p := Projection{Scope: "personal", Status: "current", Content: "shown", Index: "whole index", Truncated: true}
	text, _, _ := project(v, p)
	if got := section(t, text); text == "" || got.Kind != apptranscript.MemoryContextIndex || !got.Index.Truncated || got.Index.Content != "shown" {
		t.Fatalf("first projection produced %+v", got)
	}
	if text, _, ok := project(v, p); text != "" || !ok {
		t.Fatalf("repeated projection produced %q known=%v", text, ok)
	}
	if baseline, _ := v.Baseline(p.Scope); baseline != (Baseline{Status: "current", Index: "whole index"}) {
		t.Fatalf("baseline is %+v", baseline)
	}
}

// An own write replaces the written page's line, a deleted last page makes
// the scope missing, a write that does not adopt leaves the baseline alone,
// and a failed read-back forgets the scope.
func TestOwnWritePatchesTheBaseline(t *testing.T) {
	t.Parallel()
	v := &View{}
	a, b := line("a.md", "a"), line("b.md", "b")
	project(v, current("personal", index(a)))
	v.RecordOwnIndex("personal", true, "b.md", b, nil)
	if baseline, _ := v.Baseline("personal"); baseline != (Baseline{Status: "current", Index: index(a, b)}) {
		t.Fatalf("own write left %+v", baseline)
	}
	v.RecordOwnIndex("personal", true, "a.md", "", nil)
	v.RecordOwnIndex("personal", true, "b.md", "", nil)
	if baseline, ok := v.Baseline("personal"); !ok || baseline != (Baseline{Status: "missing"}) {
		t.Fatalf("deleting every page left %+v known=%v", baseline, ok)
	}
	if text, baseline, ok := project(v, Projection{Scope: "personal", Status: "missing"}); text != "" || !ok || baseline.Status != "missing" {
		t.Fatalf("own deletion echoed or lost the baseline: %q %+v known=%v", text, baseline, ok)
	}
	v.RecordOwnIndex("personal", false, "a.md", a, nil)
	if baseline, _ := v.Baseline("personal"); baseline != (Baseline{Status: "missing"}) {
		t.Fatalf("a write that does not adopt changed the baseline to %+v", baseline)
	}
	project(v, current("personal", index(a)))
	v.RecordOwnIndex("personal", true, "a.md", a, errors.New("read refused"))
	if _, ok := v.Baseline("personal"); ok {
		t.Fatal("failed read-back kept the baseline")
	}
}

// Only a page read with memory_read is tracked; its record advances with
// each observed change, a failed read untracks it, and one scope's pages
// never surface in another's change section.
func TestPageChangesFollowTrackedPages(t *testing.T) {
	t.Parallel()
	v := &View{}
	if pages := v.ReadPages("personal"); len(pages) != 0 {
		t.Fatalf("a fresh view tracks %v", pages)
	}
	v.RecordContent("personal", "a.md", []byte("a"), nil, true)
	v.RecordContent("personal", "b.md", []byte("b"), nil, true)
	if !v.Tracks("personal", "a.md") || v.Tracks("project", "a.md") {
		t.Fatal("tracking is not per scope")
	}
	changed := sha256.Sum256([]byte("a2"))
	if got := v.PageChanges("personal", map[string]PageRecord{"a.md": {Sum: changed}, "b.md": {Sum: sha256.Sum256([]byte("b"))}, "c.md": {Sum: changed}}); !slices.Equal(got, []string{"a.md"}) {
		t.Fatalf("first observation named %v", got)
	}
	// A removed page is never named, and its record advances so it is not
	// reported while it stays gone; its return is.
	observed := map[string]PageRecord{"a.md": {Sum: changed}, "b.md": {Absent: true}}
	if got := v.PageChanges("personal", observed); len(got) != 0 {
		t.Fatalf("a removal or an unchanged page was reported: %v", got)
	}
	if got := v.PageChanges("personal", observed); len(got) != 0 {
		t.Fatalf("an unchanged removal was reported: %v", got)
	}
	observed["b.md"] = PageRecord{Sum: sha256.Sum256([]byte("b"))}
	if got := v.PageChanges("personal", observed); !slices.Equal(got, []string{"b.md"}) {
		t.Fatalf("a returning page was not reported: %v", got)
	}
	if got := v.PageChanges("project", map[string]PageRecord{"a.md": {Sum: changed}}); len(got) != 0 {
		t.Fatalf("another scope's page was reported: %v", got)
	}
	v.RecordContent("personal", "a.md", nil, errors.New("read failed"), true)
	if v.Tracks("personal", "a.md") {
		t.Fatal("a failed read kept the page tracked")
	}
	if got := v.PageChanges("personal", map[string]PageRecord{"a.md": {Sum: changed}}); len(got) != 0 {
		t.Fatalf("an untracked page was reported: %v", got)
	}
}

// Past the read-page limit the least recently read page stops being tracked;
// an own write to a tracked page does not count as reading it.
func TestReadPageLimitDropsTheLeastRecentlyReadPage(t *testing.T) {
	t.Parallel()
	v := &View{}
	names := make([]string, ReadPageLimit)
	for i := range names {
		names[i] = fmt.Sprintf("p%02d.md", i)
		v.RecordContent("personal", names[i], []byte("x"), nil, true)
	}
	v.RecordContent("personal", names[0], []byte("own write"), nil, false)
	if !v.Tracks("personal", names[0]) {
		t.Fatal("an own write untracked the page")
	}
	v.RecordContent("personal", "zz.md", []byte("x"), nil, true)
	if v.Tracks("personal", names[0]) || !v.Tracks("personal", names[1]) || !v.Tracks("personal", "zz.md") {
		t.Fatalf("limit dropped the wrong page: %v", v.ReadPages("personal"))
	}
	if got := v.ReadPages("personal"); len(got) != ReadPageLimit || !slices.IsSorted(got) {
		t.Fatalf("tracked pages are %v", got)
	}
}

// Restored history seeds only which scopes were shown an index, so a first
// missing or revoked storage state is announced rather than suppressed.
func TestRestoreSeedsObservedScopes(t *testing.T) {
	t.Parallel()
	v := &View{}
	v.Restore([]string{"personal"})
	if text, _, _ := project(v, Projection{Scope: "project", Status: "missing"}); text != "" {
		t.Fatalf("unobserved scope's first missing state was shown: %q", text)
	}
	text, _, _ := project(v, Projection{Scope: "personal", Status: "missing"})
	if got := section(t, text); got.Kind != apptranscript.MemoryContextIndex || got.Index.State != "missing" {
		t.Fatalf("observed scope's missing state was not announced: %+v", got)
	}
}
