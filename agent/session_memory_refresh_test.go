package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/memoryview"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/memorypages"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// The memory refresh delivers a scope's full generated index only when the
// session has no baseline for it (start, resume, compaction) and never echoes
// the session's own page writes. These tests drive the real turn loop with a
// scripted provider and play other sessions by writing pages under the
// memory root between model calls.

// memoryContextMessages counts the memory-context messages a request carries.
func memoryContextMessages(req llm.Request) int {
	n := 0
	for _, msg := range req.Messages {
		if _, ok := apptranscript.ParseMemoryContext(msg.Text()); ok {
			n++
		}
	}
	return n
}

// memoryScopeSections decodes a memory-context message and returns its
// sections for scope; ok is false when text is not a memory-context message.
func memoryScopeSections(text, scope string) (sections []apptranscript.MemoryContextSection, ok bool) {
	all, ok := apptranscript.ParseMemoryContext(text)
	for _, section := range all {
		if section.Scope == scope {
			sections = append(sections, section)
		}
	}
	return sections, ok
}

// memoryIndexSectionOf returns scope's index observation in a memory-context
// message, if it has one.
func memoryIndexSectionOf(text, scope string) (apptranscript.MemoryContextDisplay, bool) {
	sections, _ := memoryScopeSections(text, scope)
	for _, section := range sections {
		if section.Index != nil {
			return *section.Index, true
		}
	}
	return apptranscript.MemoryContextDisplay{}, false
}

// Decode only core framing and quoted opaque data, never use steering prose as
// an oracle. Change and page sections are skipped: this returns the latest
// full index observation of scope.
func memoryRequestIndex(t *testing.T, req llm.Request, scope string) (string, string, bool) {
	t.Helper()
	var latest *apptranscript.MemoryContextDisplay
	for _, msg := range req.Messages {
		section, ok := memoryIndexSectionOf(msg.Text(), scope)
		if !ok {
			continue
		}
		if msg.Role != llm.RoleUser {
			t.Fatalf("scope %s role=%s", scope, msg.Role)
		}
		latest = &section
	}
	if latest == nil {
		return "", "", false
	}
	return latest.State, latest.Content, latest.Truncated
}

// withMemoryRefreshSessionConfig gives a memory refresh test a fresh state
// directory and its memory root at root.
func withMemoryRefreshSessionConfig(t *testing.T, root string) sessionOpt {
	t.Helper()
	return withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root})
}

// newMemoryRefreshSession builds a session with withMemoryRefreshSessionConfig
// and applies opts.
func newMemoryRefreshSession(t *testing.T, root string, opts ...sessionOpt) *Session {
	t.Helper()
	return newSession(t, append([]sessionOpt{withMemoryRefreshSessionConfig(t, root)}, opts...)...)
}

// Another session's page write during a turn reaches no later model call of
// that turn.
func TestMemoryRefreshSkipsLaterRoundsOfATurn(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "a.md", "opaque-round-1")
	var first int
	s := newMemoryRefreshSession(t, root, withSteps(
		func(req llm.Request) llm.Response {
			first = memoryContextMessages(req)
			memorySeedPage(t, root, "memory", "b.md", "opaque-round-2")
			return memoryCallResponse("memory_search", map[string]any{"scope": "personal", "pattern": "opaque-absent"})
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != first {
				t.Fatalf("second round carries %d memory contexts, first carried %d", got, first)
			}
			return agenttest.FinalResponse("done")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	if first != 1 || memoryContextCount(s) != 1 {
		t.Fatalf("first round contexts=%d, history contexts=%d, want 1 and 1", first, memoryContextCount(s))
	}
}

// The session's own memory_edit of a page's description becomes its baseline:
// neither the rest of the turn nor the next turn carries a refresh of it.
func TestMemoryRefreshIgnoresOwnPageDescriptionEdit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-own-1")
	s := newMemoryRefreshSession(t, root, withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "fact.md"})
		},
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_edit", map[string]any{"scope": "personal", "file_path": "fact.md", "edits": []any{map[string]any{"old_string": "opaque-own-1", "new_string": "opaque-own-2"}}})
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("round after the edit carries %d memory contexts, want 1", got)
			}
			return agenttest.FinalResponse("edited")
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("next turn carries %d memory contexts, want 1", got)
			}
			return agenttest.FinalResponse("next")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "edit", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || !strings.Contains(string(got), "description: opaque-own-2\n") {
		t.Fatalf("page=%q err=%v, want the edit applied", got, err)
	}
	if _, err := s.ProcessInput(context.Background(), "next", nil); err != nil {
		t.Fatal(err)
	}
	if got := memoryContextCount(s); got != 1 {
		t.Fatalf("history contexts=%d, want 1", got)
	}
}

// Compaction and resume each deliver the current full index once, and the
// unchanged turn after each delivers nothing.
func TestMemoryRefreshFullIndexAfterCompactionAndResume(t *testing.T) {
	t.Parallel()
	root, history, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-full-1")
	s := newScriptedSummaryCompactSession(t, "memory-refresh-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nopaque-refresh-fold")}
	}, withDir(workspace), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root}))
	wantFull := func(marker string) func(llm.Request) llm.Response {
		return func(req llm.Request) llm.Response {
			state, got, _ := memoryRequestIndex(t, req, "personal")
			if want := memoryExpectedIndex(t, root, "memory"); state != "current" || got != want || !strings.Contains(got, marker) {
				t.Fatalf("personal index state=%s body=%q, want current %q with %s", state, got, want, marker)
			}
			return agenttest.FinalResponse("observed")
		}
	}
	s.client.Register(newFakeAdapter("openai", append([]func(llm.Request) llm.Response{wantFull("opaque-full-1")}, agenttest.RepeatSteps(wantFull("opaque-full-2"), 2)...)...))
	turn := func(sess *Session, wantContexts int) {
		t.Helper()
		if _, err := sess.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
		if got := memoryContextCount(sess); got != wantContexts {
			t.Fatalf("history contexts=%d, want %d", got, wantContexts)
		}
	}
	turn(s, 1)
	memorySeedPage(t, root, "memory", "fact.md", "opaque-full-2")
	appendMemoryCompactionTurns(s, "opaque-old")
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := memoryContextCount(s); got != 0 {
		t.Fatalf("compaction kept %d memory contexts", got)
	}
	turn(s, 1)
	turn(s, 1)
	s.Close()

	meta, err := schema.LoadSessionMeta(history, s.id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: history, MemoryStateRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(wantFull("opaque-full-2"), 2)...))
	restored := memoryContextCount(r)
	turn(r, restored+1)
	turn(r, restored+1)
}

// A scope whose pages are gone when compaction re-delivers it is projected
// as missing and becomes no baseline, so a page another session adds
// afterwards arrives as the full index at the next turn.
func TestMemoryRefreshNoPagesAfterCompactionThenPageDeliversFullIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-before-fold-1")
	s := newScriptedSummaryCompactSession(t, "memory-refresh-empty-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nopaque-empty-fold")}
	}, withMemoryRefreshSessionConfig(t, root))
	wantFull := func(wantState, marker string) func(llm.Request) llm.Response {
		return func(req llm.Request) llm.Response {
			state, got, _ := memoryRequestIndex(t, req, "personal")
			want := ""
			if wantState == "current" {
				want = memoryExpectedIndex(t, root, "memory")
			}
			if state != wantState || got != want || !strings.Contains(got, marker) {
				t.Fatalf("personal index state=%s body=%q, want %s %q with %q", state, got, wantState, want, marker)
			}
			return agenttest.FinalResponse("observed")
		}
	}
	s.client.Register(newFakeAdapter("openai", wantFull("current", "opaque-before-fold-1"), wantFull("missing", ""), wantFull("current", "opaque-after-fold-2")))
	turn := func() {
		t.Helper()
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
	turn()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	appendMemoryCompactionTurns(s, "opaque-old")
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	turn()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-after-fold-2")
	turn()
}

// memorySeedManyPages writes count pages into the scope directory dir, each
// stamped updated and with a description long enough that the rendered index
// outgrows the projection budget, and returns them as listed.
func memorySeedManyPages(t *testing.T, root, dir string, count int) []memorypages.Page {
	t.Helper()
	for i := range count {
		memorySeedPage(t, root, dir, fmt.Sprintf("p%03d.md", i), fmt.Sprintf("opaque-filler-%03d-%s", i, strings.Repeat("x", 40)))
	}
	return memoryListedPages(t, root, dir)
}

// memoryExpectedIndex is the rendered index of the scope directory dir,
// relative to the state root, as the session would project it, read straight
// from disk.
func memoryExpectedIndex(t *testing.T, root, dir string) string {
	t.Helper()
	content, _, _ := memorypages.ProjectIndex(memoryListedPages(t, root, dir), memorypages.ProjectionCap)
	return content
}

// memoryListedPages lists the pages of the scope directory dir, relative to
// the state root, straight from disk.
func memoryListedPages(t *testing.T, root, dir string) []memorypages.Page {
	t.Helper()
	env, err := execenv.NewConfinedFileEnvironment(root, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	pages, err := memorypages.ListPagesCtx(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	return pages
}

// memorySeedScopedFacts seeds a fact page in both personal and project memory
// for fixture-project and returns the personal page path and both indexes.
func memorySeedScopedFacts(t *testing.T, root, personalDescription, projectDescription string) (personalPath, personalIndex, projectIndex string) {
	t.Helper()
	personalPath = memorySeedPage(t, root, "memory", "fact.md", personalDescription)
	memorySeedPage(t, root, "projects/fixture-project/memory", "fact.md", projectDescription)
	return personalPath, memoryExpectedIndex(t, root, "memory"), memoryExpectedIndex(t, root, "projects/fixture-project/memory")
}

// The baseline holds the whole rendered index, past the projection budget, so
// a page moving past the budget is never a change.
func TestMemoryRefreshBaselineIsTheFullRenderedIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pages := memorySeedManyPages(t, root, "memory", 200)
	s := newMemoryRefreshSession(t, root, withSteps(
		func(llm.Request) llm.Response { return agenttest.FinalResponse("observed") },
	))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	baseline, known := s.memoryBaselineFor("personal")
	if want := memorypages.RenderIndex(pages); !known || baseline.Index != want || len(want) <= memorypages.ProjectionCap {
		t.Fatalf("baseline known=%t holds %d bytes, want the whole %d-byte rendering past the %d-byte budget", known, len(baseline.Index), len(want), memorypages.ProjectionCap)
	}
}

// stalledMemoryRefresh drives refresh boundaries directly against a fake
// clock, with a latch that can hold a scope's index read before its I/O.
type stalledMemoryRefresh struct {
	s       *Session
	clk     *agenttest.FakeClock
	stall   atomic.Bool
	started chan string
	release chan struct{}
	// reads counts the personal index reads begun.
	reads atomic.Int32
}

func newStalledMemoryRefresh(t *testing.T, root string) *stalledMemoryRefresh {
	t.Helper()
	r := &stalledMemoryRefresh{clk: agenttest.NewFakeClock(), started: make(chan string, 1), release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-r.release:
		default:
			close(r.release)
		}
	})
	r.s = newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root, clock: r.clk, testOnly: testConfig{memoryRealBudget: true, memoryBeforeIO: func(scope, op string) error {
		if op == "index_read" && scope == "personal" {
			r.reads.Add(1)
			if r.stall.Load() {
				r.started <- scope
				<-r.release
			}
		}
		return nil
	}}}))
	return r
}

// stalledRefreshTripwire bounds each blocking step of the stalled-read fixture
// (the parked read reaching the boundary's I/O seam, the boundary returning,
// the read completing after release), so a break fails here naming the wait
// instead of hanging to the package timeout. The fixture is deterministic — a
// frozen fake clock and hand-synchronized channels — so a step still blocked
// here is a genuine hang in the boundary wait, never contention: a hang guard,
// never a speed assertion. 30s matches this package's standing whole-operation
// tripwire for in-process work (stallHandshakeTimeout, awaitSignal,
// retirementCreateBarrierTripwire).
const stalledRefreshTripwire = 30 * time.Second

// boundary runs one turn-start refresh to completion.
func (r *stalledMemoryRefresh) boundary() {
	r.s.maybeAppendMemoryContext(context.Background(), true)
}

// stalledBoundary runs a turn-start refresh whose personal read stalls past
// the boundary budget, and returns that read's flight.
func (r *stalledMemoryRefresh) stalledBoundary(t *testing.T) *memoryview.IndexFlight {
	t.Helper()
	r.stall.Store(true)
	done := make(chan struct{})
	go func() { r.boundary(); close(done) }()
	awaitWithin(t, stalledRefreshTripwire, "the stalled personal index read reaching the boundary's I/O seam", func() { <-r.started })
	// The 250ms is a literal, not memoryBoundaryBudget: the fixture advances
	// exactly the production budget, so raising that budget leaves the boundary
	// waiting on the parked read and the bound below is where the break shows.
	r.clk.Advance(250 * time.Millisecond)
	awaitWithin(t, stalledRefreshTripwire, "the turn-start memory boundary returning over the stalled personal index read (memoryBoundaryBudget no longer expires)", func() { <-done })
	flight, _ := r.s.memory.Flight("personal")
	return flight
}

// finish lets the stalled read complete and waits for it.
func (r *stalledMemoryRefresh) finish(t *testing.T, flight *memoryview.IndexFlight) {
	t.Helper()
	r.stall.Store(false)
	close(r.release)
	if flight != nil {
		awaitWithin(t, stalledRefreshTripwire, "the stalled personal index read completing after release", func() { <-flight.Done })
	}
}

// A turn-start read that outlives the boundary budget is no observation for
// a scope the session already knows: nothing is appended, the baseline stays,
// and the next boundary over the unchanged index appends nothing.
func TestMemoryRefreshStalledReadOfKnownScopeAppendsNothing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-stall-1")
	r := newStalledMemoryRefresh(t, root)
	r.boundary()
	if got := memoryContextCount(r.s); got != 1 {
		t.Fatalf("first boundary contexts=%d, want the full index", got)
	}
	flight := r.stalledBoundary(t)
	if got := memoryContextCount(r.s); got != 1 {
		t.Fatalf("stalled boundary appended %d contexts, want none", got-1)
	}
	if _, known := r.s.memoryBaselineFor("personal"); !known {
		t.Fatal("stalled boundary dropped the baseline")
	}
	r.finish(t, flight)
	r.boundary()
	if got := memoryContextCount(r.s); got != 1 {
		t.Fatalf("boundary after the stall appended %d contexts, want none", got-1)
	}
}

// The session's own page write while its turn-start read is still in flight
// is not echoed back by any later boundary.
func TestMemoryRefreshOwnPageWriteDuringStalledReadIsNotEchoed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-before-write-1")
	r := newStalledMemoryRefresh(t, root)
	r.boundary()
	flight := r.stalledBoundary(t)
	if res := memoryExec(t, r.s, "memory_write", map[string]any{"scope": "personal", "file_path": "fact.md", "when": "opaque-own-write-2", "content": ""}); res.IsError {
		t.Fatal(res.Output)
	}
	// The next boundary meets the read the write made stale and lets it
	// finish inside its budget; a later boundary reads afresh.
	done := make(chan struct{})
	go func() { r.boundary(); close(done) }()
	r.finish(t, flight)
	<-done
	r.boundary()
	if got := memoryContextCount(r.s); got != 1 {
		t.Fatalf("own write during a stalled read produced %d more contexts, want none", got-1)
	}
}

// latestMemoryContextMessage returns the newest memory-context message in the
// request, or "" when there is none.
func latestMemoryContextMessage(req llm.Request) string {
	latest := ""
	for _, msg := range req.Messages {
		if _, ok := apptranscript.ParseMemoryContext(msg.Text()); ok {
			latest = msg.Text()
		}
	}
	return latest
}

// latestMemoryContext returns scope's sections in the newest memory-context
// message that has any, blank-line separated, or "" when there is none.
func latestMemoryContext(req llm.Request, scope string) string {
	latest := ""
	for _, msg := range req.Messages {
		sections, _ := memoryScopeSections(msg.Text(), scope)
		var texts []string
		for _, section := range sections {
			texts = append(texts, section.Text)
		}
		if len(texts) > 0 {
			latest = strings.Join(texts, "\n\n")
		}
	}
	return latest
}

// Another session's page changes reach the next turn as the changed index
// lines only, never the full index again; the unchanged turn after it
// carries nothing new.
func TestMemoryRefreshDeliversIndexDeltaOncePerTurn(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "kept.md", "opaque-kept-1")
	dropped := memorySeedPage(t, root, "memory", "dropped.md", "opaque-dropped-2")
	var delta string
	s := newMemoryRefreshSession(t, root, withSteps(
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("first turn carries %d memory contexts, want the full index", got)
			}
			return agenttest.FinalResponse("first")
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 2 {
				t.Fatalf("turn after the change carries %d memory contexts, want 2", got)
			}
			delta = latestMemoryContext(req, "personal")
			return agenttest.FinalResponse("second")
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 2 {
				t.Fatalf("unchanged turn carries %d memory contexts, want 2", got)
			}
			return agenttest.FinalResponse("third")
		},
	))
	turn := func() {
		t.Helper()
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
	turn()
	if err := os.Remove(dropped); err != nil {
		t.Fatal(err)
	}
	memorySeedPage(t, root, "memory", "added.md", "opaque-added-3")
	turn()
	if !strings.Contains(delta, "opaque-added-3") {
		t.Fatalf("delta lacks the added line: %q", delta)
	}
	if strings.Contains(delta, "opaque-kept-1") || strings.Contains(delta, "opaque-dropped-2") || strings.Contains(delta, `removed "`) {
		t.Fatalf("delta repeats the unchanged line or reports the removed one: %q", delta)
	}
	turn()
	if got := memoryContextCount(s); got != 2 {
		t.Fatalf("history contexts=%d, want 2", got)
	}
}

// A stalled read of a known index delivers no change section; the next
// completed read delivers the other session's change once.
func TestMemoryRefreshStalledReadDefersIndexDelta(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "a.md", "opaque-defer-1")
	r := newStalledMemoryRefresh(t, root)
	r.boundary()
	memorySeedPage(t, root, "memory", "b.md", "opaque-defer-2")
	flight := r.stalledBoundary(t)
	if got := memoryContextCount(r.s); got != 1 {
		t.Fatalf("stalled boundary appended %d contexts, want none", got-1)
	}
	r.finish(t, flight)
	r.boundary()
	if got := memoryContextCount(r.s); got != 2 {
		t.Fatalf("completed boundary appended %d contexts, want one change section", got-1)
	}
	r.boundary()
	if got := memoryContextCount(r.s); got != 2 {
		t.Fatalf("unchanged boundary appended %d contexts, want none", got-2)
	}
}

// describedMemoryPage is a page body with a fixed description, so another
// session changing its body changes no index line: the session hears of it
// only through a page notice.
func describedMemoryPage(body string) string {
	return "---\ndescription: opaque-described-page\n---\n" + body
}

// A stalled read delivers no page notice; the next completed read notices a
// changed page the session read, once.
func TestMemoryRefreshStalledReadDefersPageNotice(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedMemoryIndexBaseline(t, root)
	writeMemoryPage(t, root, "opaque-deferred-page.md", describedMemoryPage("opaque-page-body-1\n"))
	r := newStalledMemoryRefresh(t, root)
	r.boundary()
	if res := memoryExec(t, r.s, "memory_read", map[string]any{"scope": "personal", "file_path": "opaque-deferred-page.md"}); res.IsError {
		t.Fatal(res.Output)
	}
	writeMemoryPage(t, root, "opaque-deferred-page.md", describedMemoryPage("opaque-page-body-2\n"))
	flight := r.stalledBoundary(t)
	if got := memoryContextCount(r.s); got != 1 {
		t.Fatalf("stalled boundary appended %d contexts, want none", got-1)
	}
	r.finish(t, flight)
	r.boundary()
	if got := memoryContextCount(r.s); got != 2 {
		t.Fatalf("completed boundary appended %d contexts, want one page notice", got-1)
	}
	r.boundary()
	if got := memoryContextCount(r.s); got != 2 {
		t.Fatalf("unchanged boundary appended %d contexts, want none", got-2)
	}
}

// lastMemoryContextText returns the newest memory-context body in history.
func lastMemoryContextText(s *Session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range slices.Backward(s.history) {
		if turn.Kind == schema.TurnMemoryContext {
			return turn.Message.Text()
		}
	}
	return ""
}

// A read that missed one boundary's budget and completed before the next is
// still a genuine read: the next boundary publishes it without reading again.
func TestMemoryRefreshPublishesALateReadAtTheNextBoundary(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedMemoryIndexBaseline(t, root)
	writeMemoryPage(t, root, "opaque-late-page.md", describedMemoryPage("opaque-late-body-1\n"))
	r := newStalledMemoryRefresh(t, root)
	r.boundary()
	if res := memoryExec(t, r.s, "memory_read", map[string]any{"scope": "personal", "file_path": "opaque-late-page.md"}); res.IsError {
		t.Fatal(res.Output)
	}
	writeMemoryPage(t, root, "opaque-late-page.md", describedMemoryPage("opaque-late-body-2\n"))
	flight := r.stalledBoundary(t)
	r.finish(t, flight)
	readsBefore := r.reads.Load()
	r.boundary()
	if got := r.reads.Load() - readsBefore; got != 0 {
		t.Fatalf("next boundary began %d new reads, want it to use the completed late read", got)
	}
	if got := memoryContextCount(r.s); got != 2 || !strings.Contains(lastMemoryContextText(r.s), "opaque-late-page.md") {
		t.Fatalf("contexts=%d last=%q, want the late read's page notice", got, lastMemoryContextText(r.s))
	}
}

// A read the session's own page write made stale is discarded even once it
// has completed: the next boundary reads again and echoes nothing.
func TestMemoryRefreshDiscardsAStaleReadEvenWhenComplete(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-stale-1")
	r := newStalledMemoryRefresh(t, root)
	r.boundary()
	flight := r.stalledBoundary(t)
	if res := memoryExec(t, r.s, "memory_write", map[string]any{"scope": "personal", "file_path": "fact.md", "when": "opaque-stale-own-2", "content": ""}); res.IsError {
		t.Fatal(res.Output)
	}
	r.finish(t, flight)
	readsBefore := r.reads.Load()
	r.boundary()
	if got := r.reads.Load() - readsBefore; got != 1 {
		t.Fatalf("next boundary began %d reads, want one fresh read in place of the stale one", got)
	}
	if got := memoryContextCount(r.s); got != 1 {
		t.Fatalf("stale read produced %d more contexts, want none", got-1)
	}
}

// The session tracks at most memoryview.ReadPageLimit pages per scope, dropping the
// least recently read: a page pushed out gets no notice, a page still tracked
// does.
func TestMemoryRefreshTracksAtMostTheMostRecentlyReadPages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedMemoryIndexBaseline(t, root)
	r := newStalledMemoryRefresh(t, root)
	r.boundary()
	pages := memoryview.ReadPageLimit + 1
	for i := range pages {
		name := fmt.Sprintf("opaque-capped-%02d.md", i)
		writeMemoryPage(t, root, name, "opaque-capped-body-1\n")
		if res := memoryExec(t, r.s, "memory_read", map[string]any{"scope": "personal", "file_path": name}); res.IsError {
			t.Fatal(res.Output)
		}
	}
	if got := len(r.s.memory.ReadPagesFor("personal")); got != memoryview.ReadPageLimit {
		t.Fatalf("tracked %d pages, want %d", got, memoryview.ReadPageLimit)
	}
	writeMemoryPage(t, root, "opaque-capped-00.md", "opaque-capped-body-2\n")
	last := fmt.Sprintf("opaque-capped-%02d.md", pages-1)
	writeMemoryPage(t, root, last, "opaque-capped-body-2\n")
	r.boundary()
	notice := lastMemoryContextText(r.s)
	if !strings.Contains(notice, last) || strings.Contains(notice, "opaque-capped-00.md") {
		t.Fatalf("notice should name only the tracked page: %q", notice)
	}
}

// Page records survive compaction: a page read before it still gets a notice
// when another session changes it afterwards.
func TestMemoryRefreshPageRecordsSurviveCompaction(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedMemoryIndexBaseline(t, root)
	writeMemoryPage(t, root, "opaque-kept-page.md", describedMemoryPage("opaque-kept-body-1\n"))
	s := newScriptedSummaryCompactSession(t, "memory-page-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nopaque-page-fold")}
	}, withMemoryRefreshSessionConfig(t, root))
	var notice string
	s.client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "opaque-kept-page.md"})
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("read") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("after fold") }, func(req llm.Request) llm.Response {
		notice = latestMemoryContext(req, "personal")
		return agenttest.FinalResponse("noticed")
	}))
	turn := func() {
		t.Helper()
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
	turn()
	appendMemoryCompactionTurns(s, "opaque-old")
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	turn()
	writeMemoryPage(t, root, "opaque-kept-page.md", describedMemoryPage("opaque-kept-body-2\n"))
	turn()
	if !strings.Contains(notice, "opaque-kept-page.md") {
		t.Fatalf("no notice for a page read before compaction: %q", notice)
	}
}

// A page whose record read fails, before any page is tracked, is simply left
// untracked: the session neither panics nor starts tracking it.
func TestMemoryRefreshUnreadablePageStaysUntracked(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedMemoryIndexBaseline(t, root)
	s := newMemoryRefreshSession(t, root)
	s.memory.RecordContent("personal", "opaque-unreadable.md", nil, os.ErrPermission, true)
	if got := s.memory.ReadPagesFor("personal"); len(got) != 0 {
		t.Fatalf("tracked %v, want nothing", got)
	}
}

// Once Close has begun, a page notice is not appended, like every other
// memory-context append.
func TestMemoryRefreshPageNoticeNotAppendedAfterClose(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedMemoryIndexBaseline(t, root)
	writeMemoryPage(t, root, "opaque-closing-page.md", "opaque-closing-body-1\n")
	s := newMemoryRefreshSession(t, root)
	if res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "opaque-closing-page.md"}); res.IsError {
		t.Fatal(res.Output)
	}
	before := memoryContextCount(s)
	s.Close()
	s.appendMemoryContext([]memoryContextSection{s.memory.PageChangesSection("personal", map[string]memoryview.PageRecord{"opaque-closing-page.md": {Absent: true}})})
	if got := memoryContextCount(s); got != before {
		t.Fatalf("closed session appended %d page notices", got-before)
	}
}

// A change another session makes right after memory_read returns is noticed
// at the next turn: the page's record is what the read itself saw, never a
// later re-read that could already hold the change.
func TestMemoryRefreshRecordsWhatMemoryReadSaw(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedMemoryIndexBaseline(t, root)
	page := writeMemoryPage(t, root, "opaque-raced-page.md", describedMemoryPage("opaque-raced-body-1\n"))
	var changed atomic.Bool
	change := func() {
		if changed.CompareAndSwap(false, true) {
			if err := os.WriteFile(page, []byte(describedMemoryPage("opaque-raced-body-2\n")), 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root, testOnly: testConfig{memoryBeforeIO: func(scope, op string) error {
		// memory_read's seam between its read and the page's record: another
		// session's change lands here.
		if op == "record" {
			change()
		}
		return nil
	}}}))
	s.maybeAppendMemoryContext(context.Background(), true)
	if res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "opaque-raced-page.md"}); res.IsError {
		t.Fatal(res.Output)
	}
	if !changed.Load() {
		t.Fatal("memory_read never reached its record seam")
	}
	before := memoryContextCount(s)
	s.maybeAppendMemoryContext(context.Background(), true)
	if got := memoryContextCount(s); got != before+1 || !strings.Contains(lastMemoryContextText(s), "opaque-raced-page.md") {
		t.Fatalf("contexts=%d last=%q, want a notice for the raced page", got-before, lastMemoryContextText(s))
	}
}

// A page notice is not an index projection: a resumed session whose only
// memory context for a scope was a page notice still suppresses its first
// missing index, as a fresh session does.
func TestMemoryRefreshResumeIgnoresPageNoticesWhenSeedingObservedScopes(t *testing.T) {
	t.Parallel()
	root, history, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A dot file is never a page, so the scope's index stays missing while the
	// session reads the file and is told it changed.
	page := writeMemoryPage(t, root, ".opaque-noticed-page.md", "opaque-noticed-body-1\n")
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": ".opaque-noticed-page.md"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("read") },
		func(req llm.Request) llm.Response {
			if !strings.Contains(latestMemoryContext(req, "personal"), ".opaque-noticed-page.md") {
				t.Fatal("fixture produced no page notice")
			}
			return agenttest.FinalResponse("noticed")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "read", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(page, []byte("opaque-noticed-body-2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProcessInput(context.Background(), "notice", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	meta, err := schema.LoadSessionMeta(history, s.id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: history, MemoryStateRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	before := memoryContextCount(r)
	r.maybeAppendMemoryContext(context.Background(), true)
	if got := memoryContextCount(r); got != before {
		t.Fatalf("resume projected %d memory contexts for a missing index never projected before, want none: %q", got-before, lastMemoryContextText(r))
	}
}

// A full index projection reports size only when it leaves pages out, with
// the partial sentence, and decodes as truncated. It never points at the
// gardening-memory skill, whether or not the session can load it. No
// projection carries an explicit truncated flag any more.
func TestMemoryProjectionReportsOnlyAPartialIndex(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		pages     int
		truncated bool
		withSkill bool
	}{
		{"short", 1, false, true},
		{"partial", 200, true, true},
		{"partial-without-skills", 200, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			memorySeedManyPages(t, root, "memory", tc.pages)
			var text, state string
			var truncated bool
			s := newMemoryRefreshSession(t, root, withSteps(func(req llm.Request) llm.Response {
				text = latestMemoryContext(req, "personal")
				state, _, truncated = memoryRequestIndex(t, req, "personal")
				return agenttest.FinalResponse("observed")
			}))
			if !tc.withSkill {
				s.reg.Remove("use_skill")
			}
			if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
				t.Fatal(err)
			}
			if state != "current" || truncated != tc.truncated {
				t.Fatalf("state=%q truncated=%t, want current and truncated=%t", state, truncated, tc.truncated)
			}
			if strings.Contains(text, "gardening-memory") {
				t.Fatalf("projection points at gardening-memory: %q", text[:min(len(text), 400)])
			}
		})
	}
}

// An own page write while the model was last told the scope is unavailable
// does not make the rendering a baseline: the model never saw the index, so
// the next completed boundary delivers it in full, other pages included.
func TestMemoryRefreshOwnPageWriteAfterUnavailableDeliversFullIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "other.md", "opaque-other-page")
	r := newStalledMemoryRefresh(t, root)
	flight := r.stalledBoundary(t)
	if got := memoryContextCount(r.s); got != 1 {
		t.Fatalf("stalled first boundary appended %d contexts, want the unavailable projection", got)
	}
	if res := memoryExec(t, r.s, "memory_write", map[string]any{"scope": "personal", "file_path": "mine.md", "when": "opaque-mine-page", "content": ""}); res.IsError {
		t.Fatal(res.Output)
	}
	r.finish(t, flight)
	r.boundary()
	r.boundary()
	text := lastMemoryContextText(r.s)
	display, ok := memoryIndexSectionOf(text, "personal")
	if got := memoryContextCount(r.s); got != 2 || !ok || display.State != "current" || !strings.Contains(display.Content, "opaque-other-page") {
		t.Fatalf("contexts=%d last=%q, want the full index after the unavailable one", got, text)
	}
}

// A session that cannot write, edit and delete memory never migrates: its
// projection renders the pages as they are, with fallback descriptions, and
// neither writes a page nor moves the hand-written index.
func TestMemoryReadOnlySessionDoesNotMigrate(t *testing.T) {
	t.Parallel()
	for _, denied := range []string{"memory_write", "memory_edit", "memory_delete"} {
		t.Run(denied, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			scope := filepath.Join(root, "memory")
			if err := os.MkdirAll(scope, 0o700); err != nil {
				t.Fatal(err)
			}
			const legacy = "- [Cents](cents.md) — opaque-legacy-description\n"
			writeMemoryPage(t, root, "MEMORY.md", legacy)
			writeMemoryPage(t, root, "cents.md", "# Cents\n")
			var text string
			s := newMemoryRefreshSession(t, root, withSteps(func(req llm.Request) llm.Response {
				text = latestMemoryContextMessage(req)
				return agenttest.FinalResponse("observed")
			}))
			s.reg.Remove(denied)
			refreshModelFacingCaches(s)
			if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
				t.Fatal(err)
			}
			display, ok := memoryIndexSectionOf(text, "personal")
			if !ok || !strings.Contains(display.Content, "- [cents.md](cents.md) — Cents (no description)") {
				t.Fatalf("projection=%+v ok=%t", display, ok)
			}
			if raw, err := os.ReadFile(filepath.Join(scope, "cents.md")); err != nil || string(raw) != "# Cents\n" {
				t.Fatalf("cents.md=%q, %v", raw, err)
			}
			if raw, err := os.ReadFile(filepath.Join(scope, "MEMORY.md")); err != nil || string(raw) != legacy {
				t.Fatalf("MEMORY.md=%q, %v", raw, err)
			}
		})
	}
}

// The provider is scripted only at the LLM boundary. Index reads, memory turns,
// anchor selection and request construction all run through the real session.
func TestMemoryContextContinuationRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		boundary  schema.TurnKind
		newAnchor bool
		wantDelta bool
	}{
		{name: "active_anchor", wantDelta: true},
		{name: "checkpoint_without_new_anchor", boundary: schema.TurnCheckpoint},
		{name: "summary_without_new_anchor", boundary: schema.TurnSummary},
		{name: "checkpoint_with_new_anchor", boundary: schema.TurnCheckpoint, newAnchor: true, wantDelta: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, dir := t.TempDir(), t.TempDir()
			memorySeedPage(t, root, "memory", "fact.md", "opaque-memory-personal-3730")
			memorySeedPage(t, root, "projects/fixture-project/memory", "fact.md", "opaque-memory-project-3730")
			adapter := &agenttest.FakeAdapter{
				Provider: "openai",
				PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
					return phase4DIContinuationPlan(req), nil
				},
			}
			adapter.SetSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }})
			client := llm.NewClient()
			client.Register(adapter)
			sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.4")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
				StateDir:                    dir,
				MemoryStateRoot:             root,
				MemoryProjectID:             "fixture-project",
				OpenAIResponsesContinuation: "auto",
				testOnly: testConfig{responsesContinuationSupportRegistry: map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
					llm.ResponsesEndpointFamilyOpenAIPublic: phase4DIEnabledSupport(),
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			drainSessionEvents(sess)
			anchor := phase9MatchingAnchor("resp_memory_3730")
			anchor.Timestamp = time.Now()
			sess.history = append(sess.history, schema.NewTurn(schema.TurnUserInput, llm.User("opaque-pre-anchor-3730")), anchor)
			if tc.boundary != "" {
				sess.history = append(sess.history, schema.NewTurn(tc.boundary, llm.User("opaque-context-boundary-3730")))
			}
			if tc.newAnchor {
				sess.history = append(sess.history, anchor)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "opaque-current-input-3730", nil); err != nil {
				t.Fatal(err)
			}
			requests := adapter.Requests()
			if len(requests) != 1 {
				t.Fatalf("requests=%d, want 1", len(requests))
			}
			req := requests[0]
			if tc.wantDelta {
				if req.HistoryMode != llm.HistoryModeResponsesDelta || req.PreviousResponseID != "resp_memory_3730" {
					t.Fatalf("mode=%s previous_response_id=%q, want memory delta", req.HistoryMode, req.PreviousResponseID)
				}
				for _, msg := range req.Messages {
					if strings.Contains(msg.Text(), "opaque-pre-anchor-3730") || strings.Contains(msg.Text(), "opaque-context-boundary-3730") {
						t.Fatal("delta replayed pre-anchor history")
					}
				}
			} else {
				if req.HistoryMode != llm.HistoryModeFullHistory || req.PreviousResponseID != "" {
					t.Fatalf("mode=%s previous_response_id=%q, want full history without new anchor", req.HistoryMode, req.PreviousResponseID)
				}
				if !requestMessagesContainText(req.Messages, "opaque-context-boundary-3730") {
					t.Fatal("full history lost its context boundary")
				}
			}
			for scope, sentinel := range map[string]string{"personal": "opaque-memory-personal-3730", "project": "opaque-memory-project-3730"} {
				count := 0
				for _, msg := range req.Messages {
					if section, ok := memoryIndexSectionOf(msg.Text(), scope); ok && strings.Contains(section.Content, sentinel) {
						if msg.Role != llm.RoleUser {
							t.Fatalf("memory role=%s, want user", msg.Role)
						}
						count++
					}
				}
				if count != 1 {
					t.Fatalf("request carries %d %s projections, want 1", count, scope)
				}
			}
			if !requestMessagesContainText(req.Messages, "opaque-current-input-3730") {
				t.Fatal("request lost current input")
			}
		})
	}
}

func TestMemoryContextProjection(t *testing.T) {
	t.Parallel()
	root, history := t.TempDir(), t.TempDir()
	const opaque = "opaque-projection-76"
	memorySeedPage(t, root, "memory", "fact.md", opaque)
	s := newSession(t, withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root}), withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("complete") }))
	if _, err := s.ProcessInput(context.Background(), "opaque-input-77", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	w, entries, err := transcript.OpenWriterForSession(transcriptPath(s.stateDir, s.id), s.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	seen := false
	for i, entry := range entries {
		if entry.Turn.Kind != schema.TurnMemoryContext {
			continue
		}
		seen = true
		if entry.Turn.Message.Role != llm.RoleUser || !entry.Turn.Message.Content[0].Machinery {
			t.Fatalf("source=%+v", entry.Turn.Message)
		}
		items, _ := apptranscript.ProjectTurnParts("memory-turn", i, entry.Turn, apptranscript.NewToolCallRegistry(), nil, nil)
		t.Run("app", func(t *testing.T) {
			if len(items) != 1 || items[0].Type != "systemMessage" || items[0].ID != fmt.Sprintf("item_memory_context_%d", i) || !strings.Contains(items[0].Text, opaque) {
				t.Fatalf("projection=%+v", items)
			}
		})
		t.Run("CLI", func(t *testing.T) {
			cli := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})
			if !strings.Contains(cli, fmt.Sprintf("## Turn %d — Memory context", i)) {
				t.Fatal("CLI lost memory context display identity")
			}
			full := i
			exact := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{ExpandTurn: &full})
			if !strings.Contains(exact, opaque) {
				t.Fatal("CLI exact expansion lost persisted memory data")
			}
		})
	}
	if !seen {
		t.Fatal("no persisted memory context")
	}
}

func TestMemoryScopeRootRecovery(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"personal", "project"} {
		t.Run(scope, func(t *testing.T) {
			root := t.TempDir()
			dirs := map[string]string{"personal": "memory", "project": "projects/fixture-project/memory"}
			paths := map[string]string{
				"personal": memorySeedPage(t, root, dirs["personal"], "fact.md", "opaque-personal-before-701"),
				"project":  memorySeedPage(t, root, dirs["project"], "fact.md", "opaque-project-before-702"),
			}
			other := "personal"
			if scope == other {
				other = "project"
			}
			wantState, wantBody := "current", memoryExpectedIndex(t, root, dirs[scope])
			wantRead := "opaque-" + scope + "-before-701"
			if scope == "project" {
				wantRead = "opaque-project-before-702"
			}
			healthy := memoryExpectedIndex(t, root, dirs[other])
			step := func(req llm.Request) llm.Response {
				state, body, _ := memoryRequestIndex(t, req, scope)
				t.Logf("%s state=%s body=%q want=%s %q", scope, state, body, wantState, wantBody)
				if state != wantState || body != wantBody {
					t.Fatalf("restored scope not visible: state=%s body=%q want=%s %q", state, body, wantState, wantBody)
				}
				state, body, _ = memoryRequestIndex(t, req, other)
				if state != "current" || body != healthy {
					t.Fatalf("healthy scope=%s %q", state, body)
				}
				return agenttest.FinalResponse("ordinary work completed")
			}
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project"}), withSteps(append(slices.Repeat([]func(llm.Request) llm.Response{step}, 4), func(req llm.Request) llm.Response {
				step(req)
				return memoryCallResponse("memory_read", map[string]any{"scope": scope, "file_path": "fact.md"})
			}, func(req llm.Request) llm.Response {
				memoryRequireResult(t, req, "memory_read", wantRead)
				return agenttest.FinalResponse("restored native read completed")
			})...))
			run := func() {
				t.Helper()
				if _, err := s.ProcessInput(context.Background(), "opaque-recovery-input-703", nil); err != nil {
					t.Fatal(err)
				}
			}
			run()
			path := paths[scope]
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			wantState, wantBody = "missing", ""
			run()
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			wantRead = "opaque-recovered-704"
			if err := os.WriteFile(path, []byte(wantRead), 0o600); err != nil {
				t.Fatal(err)
			}
			wantState, wantBody = "current", memoryExpectedIndex(t, root, dirs[scope])
			run()
			result, err := s.memory.ExecRead(context.Background(), s.memoryHost(), s.memoryDeps(), map[string]any{"scope": scope, "file_path": "fact.md"})
			if err != nil || !strings.Contains(fmt.Sprint(result), wantRead) {
				t.Fatalf("native recovered read=%v err=%v", result, err)
			}
			outside := t.TempDir()
			outsidePage := filepath.Join(outside, "fact.md")
			if err := os.WriteFile(outsidePage, []byte("opaque-outside-705"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, remove := range []string{path, filepath.Dir(path)} {
				if err := os.Remove(remove); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(outside, filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			wantState, wantBody = "unavailable", ""
			run()
			for _, name := range []string{"memory_read", "memory_write", "memory_delete"} {
				args := map[string]any{"scope": scope, "file_path": "fact.md"}
				if name == "memory_write" {
					args["when"], args["content"] = "w", "bad"
				}
				if res := memoryExec(t, s, name, args); !res.IsError {
					t.Fatalf("symlink replacement accepted %s", name)
				}
			}
			if got, err := os.ReadFile(outsidePage); err != nil || string(got) != "opaque-outside-705" {
				t.Fatalf("outside bytes=%q err=%v", got, err)
			}
			if err := os.Remove(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			wantRead = "opaque-after-symlink-706"
			if err := os.WriteFile(path, []byte(wantRead), 0o600); err != nil {
				t.Fatal(err)
			}
			wantState, wantBody = "current", memoryExpectedIndex(t, root, dirs[scope])
			run()
		})
	}
}

func TestMemoryScopeRootRecoveryDeleteLease(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-delete-713")
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root}))
	env, err := s.openMemoryEnvironment("personal")
	if err != nil {
		t.Fatal(err)
	}
	if result := memoryExec(t, s, "memory_delete", map[string]any{"scope": "personal", "file_path": "fact.md"}); result.IsError {
		t.Fatal(result.Output)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("deleted file remains: %v", err)
	}
	s.Close()
	if !reflect.ValueOf(env).Elem().FieldByName("sbfs").IsNil() {
		t.Fatal("native delete did not drain its environment lease")
	}
	remaining := s.memory.Stats().EnvUsers
	if remaining != 0 {
		t.Fatalf("native delete left lease entries=%d", remaining)
	}
}

func TestMemoryScopeRootRecoveryRetirement(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"read", "index_read"} {
		t.Run(operation, func(t *testing.T) {
			root := t.TempDir()
			path := memorySeedPage(t, root, "memory", "fact.md", "opaque-admitted-old-711")
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var armed atomic.Bool
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, testOnly: testConfig{memoryBeforeIO: func(scope, op string) error {
				if scope == "personal" && op == operation && armed.CompareAndSwap(true, false) {
					close(started)
					<-release
				}
				return nil
			}}}))
			old, err := s.openMemoryEnvironment("personal")
			if err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			type observation struct {
				body string
				err  error
			}
			done := make(chan observation, 1)
			go func() {
				if operation == "index_read" {
					p := s.readMemoryIndex("personal")
					if p.Status != "current" {
						done <- observation{err: fmt.Errorf("index status=%s", p.Status)}
						return
					}
					done <- observation{body: p.Content}
					return
				}
				result, err := s.memory.ExecRead(context.Background(), s.memoryHost(), s.memoryDeps(), map[string]any{"scope": "personal", "file_path": "fact.md"})
				done <- observation{body: fmt.Sprint(result), err: err}
			}()
			<-started
			if err := os.Rename(filepath.Dir(path), filepath.Dir(path)+"-old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("opaque-replacement-712"), 0o600); err != nil {
				t.Fatal(err)
			}
			result, err := s.memory.ExecRead(context.Background(), s.memoryHost(), s.memoryDeps(), map[string]any{"scope": "personal", "file_path": "fact.md"})
			if err != nil || !strings.Contains(fmt.Sprint(result), "opaque-replacement-712") {
				t.Fatalf("replacement read=%v err=%v", result, err)
			}
			closed := make(chan struct{})
			go func() { s.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(3 * time.Second):
				unblock()
				<-closed
				t.Fatal("Close waited for admitted memory operation")
			}
			unblock()
			observed := <-done
			if observed.err != nil || !strings.Contains(observed.body, "opaque-admitted-old-711") || strings.Contains(observed.body, "opaque-replacement-712") {
				t.Fatalf("admitted operation lost original authority: %+v", observed)
			}
			if !reflect.ValueOf(old).Elem().FieldByName("sbfs").IsNil() {
				t.Fatal("replaced environment was not retired after its last admitted operation")
			}
			stats := s.memory.Stats()
			remaining := stats.EnvUsers + stats.Roots + stats.Envs + stats.IndexReaders
			if remaining != 0 {
				t.Fatalf("memory lifetime entries after drain=%d", remaining)
			}
		})
	}
}

func TestMemoryContextTransitions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path, wantBody, wantProjectBody := memorySeedScopedFacts(t, root, "opaque-first-18", "opaque-project-19")
	var fault atomic.Bool
	wantState, wantProjectState := "current", "current"
	step := func(req llm.Request) llm.Response {
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != wantState || body != wantBody {
			t.Fatalf("personal state=%s body=%q want=%s %q", state, body, wantState, wantBody)
		}
		state, body, _ = memoryRequestIndex(t, req, "project")
		if state != wantProjectState || body != wantProjectBody {
			t.Fatalf("project state=%s body=%q want=%s %q", state, body, wantProjectState, wantProjectBody)
		}
		return agenttest.FinalResponse("ordinary result")
	}
	steps := make([]func(llm.Request) llm.Response, 9)
	for i := range steps {
		steps[i] = step
	}
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root, MemoryProjectID: "fixture-project", testOnly: testConfig{memoryBeforeIO: func(scope, op string) error {
		if scope == "personal" && op == "index_read" && fault.Load() {
			return os.ErrPermission
		}
		return nil
	}}}), withSteps(steps...))
	run := func(want int) {
		t.Helper()
		if _, err := s.ProcessInput(context.Background(), "opaque-input", nil); err != nil {
			t.Fatal(err)
		}
		if got := memoryContextCount(s); got != want {
			t.Fatalf("memory turns=%d want=%d", got, want)
		}
	}
	run(1)
	run(1)
	// Both scopes' indexes arrive in one message. Another session's page
	// changes, an emptied page included, arrive as change sections; the
	// latest full index observation stays the first one.
	if err := os.WriteFile(path, []byte("opaque-second-28"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(2)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	run(3)
	wantState, wantBody = "missing", ""
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	run(4)
	wantState = "unavailable"
	fault.Store(true)
	run(5)
	fault.Store(false)
	if err := os.WriteFile(path, []byte("opaque-recovered-38"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantState, wantBody = "current", memoryExpectedIndex(t, root, "memory")
	run(6)
	// Revocation happens on the owner loop between requests, never in a worker.
	s.cfg.MemoryProjectID = ""
	// Not asserted here: keeps the prompt consistent with the revoked binding.
	refreshModelFacingCaches(s)
	wantProjectState, wantProjectBody = "revoked", ""
	run(7)
	s.reg.Remove("memory_read")
	// Not asserted here: keeps tool definitions and prompt consistent with the revoked tool.
	refreshModelFacingCaches(s)
	wantState, wantBody = "revoked", ""
	run(8)
	s.Close()
	writer, entries, err := transcript.OpenWriterForSession(transcriptPath(s.stateDir, s.id), s.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	contexts, original := 0, false
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnMemoryContext {
			contexts++
			original = original || strings.Contains(entry.Turn.Message.Text(), "opaque-first-18")
		}
	}
	if contexts != 8 || !original {
		t.Fatalf("durable contexts=%d original preserved=%t", contexts, original)
	}
}

func TestMemoryContextLifecycle(t *testing.T) {
	t.Parallel()
	root, history, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-before-fold-48")
	memorySeedPage(t, root, "projects/fixture-project/memory", "fact.md", "opaque-project-fold-49")
	// Topic/log are real fixture files whose opaque bytes must not be preloaded:
	// the index carries their names and log.md's description, never their bodies.
	pages := map[string]string{"topic": "opaque-not-preloaded-406", "log.md": "---\ndescription: opaque-log-description\n---\nopaque-not-preloaded-406"}
	for name, body := range pages {
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wantPersonal, wantProject := memoryExpectedIndex(t, root, "memory"), memoryExpectedIndex(t, root, "projects/fixture-project/memory")
	s := newScriptedSummaryCompactSession(t, "memory-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nopaque-fold-58")}
	}, withDir(workspace), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root, MemoryProjectID: "fixture-project"}))
	assertIndexes := func(req llm.Request) llm.Response {
		for _, msg := range req.Messages {
			if strings.Contains(msg.Text(), "opaque-not-preloaded-406") {
				t.Fatal("topic/log preloaded")
			}
		}
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != "current" || body != wantPersonal {
			t.Fatalf("root index=%s %q", state, body)
		}
		state, body, _ = memoryRequestIndex(t, req, "project")
		if state != "current" || body != wantProject {
			t.Fatalf("root project index=%s %q", state, body)
		}
		return agenttest.FinalResponse("root observed indexes")
	}
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(assertIndexes, 2)...))
	if _, err := s.ProcessInput(context.Background(), "startup", nil); err != nil {
		t.Fatal(err)
	}
	appendMemoryCompactionTurns(s, "opaque-old-68")
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(s.history) >= 14 {
		t.Fatal("history did not fold")
	}
	if _, err := s.ProcessInput(context.Background(), "after fold", nil); err != nil {
		t.Fatal(err)
	}
	if memoryContextCount(s) != 1 {
		t.Fatalf("post-fold contexts=%d, want both indexes in one", memoryContextCount(s))
	}
	s.Close()
	if err := os.WriteFile(path, []byte("opaque-restored-78"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantRestored := memoryExpectedIndex(t, root, "memory")
	meta, err := schema.LoadSessionMeta(history, s.id)
	if err != nil {
		t.Fatal(err)
	}
	r, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: history, MemoryStateRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != "current" || body != wantRestored {
			t.Fatalf("restored state=%s body=%q", state, body)
		}
		return agenttest.FinalResponse("restored result")
	}))
	if _, err := r.ProcessInput(context.Background(), "resume", nil); err != nil {
		t.Fatal(err)
	}
	r.Close()
	meta, err = schema.LoadSessionMeta(history, r.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fact.md", "topic", "log.md"} {
		if err := os.Remove(filepath.Join(filepath.Dir(path), name)); err != nil {
			t.Fatal(err)
		}
	}
	r2, err := RestoreSessionFromMetaWithConfig(r.client, r.profile, execenv.NewLocalExecutionEnvironment(workspace), meta, RestoreSessionConfig{StateDir: history, MemoryStateRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	r2.client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != "missing" || body != "" {
			t.Fatalf("restore after deletion state=%s body=%q", state, body)
		}
		return agenttest.FinalResponse("missing index observed")
	}))
	if _, err := r2.ProcessInput(context.Background(), "resume missing", nil); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryContextLifecycleDelegate(t *testing.T) {
	t.Parallel()
	workspace, project := memoryGitFixture(t)
	root, history := t.TempDir(), t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-child-start-401")
	memorySeedPage(t, root, filepath.Join("projects", project.ID, "memory"), "fact.md", "opaque-child-project-402")
	want, wantProject := memoryExpectedIndex(t, root, "memory"), memoryExpectedIndex(t, root, filepath.Join("projects", project.ID, "memory"))
	step := func(req llm.Request) llm.Response {
		state, body, _ := memoryRequestIndex(t, req, "personal")
		if state != "current" || body != want {
			t.Fatalf("child personal=%s %q want=%q", state, body, want)
		}
		state, body, _ = memoryRequestIndex(t, req, "project")
		if state != "current" || body != wantProject {
			t.Fatalf("child project=%s %q", state, body)
		}
		return agenttest.FinalResponse("child observed indexes")
	}
	s := newScriptedSummaryCompactSession(t, "memory-child-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nopaque-child-summary-403")}
	}, withDir(workspace), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root, MemoryProjectID: project.ID, Project: project, MaxSubagentDepth: 2, AcquireSessionOwnership: func(string) error { return nil }, testOnly: testConfig{disableDelegateIdleRelease: true}}))
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(step, 2)...))
	res := s.createDelegate(context.Background(), delegateArgs{Task: "fixture enabled child", AgentType: "explorer", DelegationAllowance: new(0)})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	child := memoryWaitChild(t, s, res.ChildSessionID)
	appendMemoryCompactionTurns(child.sess, "opaque-child-old-404")
	if err := child.sess.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(child.sess.history) >= 14 {
		t.Fatal("child history did not fold")
	}
	if _, err := child.sess.ProcessInput(context.Background(), "after child fold", nil); err != nil {
		t.Fatal(err)
	}
	if memoryContextCount(child.sess) != 1 {
		t.Fatalf("child post-fold contexts=%d, want both indexes in one", memoryContextCount(child.sess))
	}
	if !child.sess.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("child did not retire")
	}
	oldSession := child.sess
	if err := os.WriteFile(path, []byte("opaque-child-cold-405"), 0o600); err != nil {
		t.Fatal(err)
	}
	want = memoryExpectedIndex(t, root, "memory")
	s.client.Register(newFakeAdapter("openai", step))
	sent := (delegateRuntime{owner: s}).send(context.Background(), res.DelegateID, "cold child recall", 0).result
	if sent.Err != nil {
		t.Fatal(sent.Err)
	}
	cold := memoryWaitChild(t, s, res.ChildSessionID)
	if cold.sess == oldSession {
		t.Fatal("child reused retired runtime")
	}
}

func TestMemoryContextForkInvalidation(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"missing", "changed", "read-revoked"} {
		t.Run(mode, func(t *testing.T) {
			workspace, project := memoryGitFixture(t)
			root, history := t.TempDir(), t.TempDir()
			dirs := map[string]string{"personal": "memory", "project": filepath.Join("projects", project.ID, "memory")}
			paths := []string{
				memorySeedPage(t, root, dirs["personal"], "fact.md", "opaque-parent-personal-601"),
				memorySeedPage(t, root, dirs["project"], "fact.md", "opaque-parent-project-602"),
			}
			requests := make(chan llm.Request, 2)
			step := func(req llm.Request) llm.Response {
				requests <- req
				return agenttest.FinalResponse("fixture completed")
			}
			var indexReads atomic.Int32
			s := newSession(t, withDir(workspace), withConfig(SessionConfig{
				StateDir: history, MemoryStateRoot: root, MemoryProjectID: project.ID, Project: project,
				MaxSubagentDepth: 2, AcquireSessionOwnership: func(string) error { return nil },
				testOnly: testConfig{disableDelegateIdleRelease: true, memoryBeforeIO: func(_, op string) error {
					if op == "index_read" {
						indexReads.Add(1)
					}
					return nil
				}},
			}), withSteps(slices.Repeat([]func(llm.Request) llm.Response{step}, 2)...))
			if _, err := s.ProcessInput(context.Background(), "parent observes indexes", nil); err != nil {
				t.Fatal(err)
			}
			parentReq := <-requests
			var original string
			for _, msg := range parentReq.Messages {
				_, personal := memoryIndexSectionOf(msg.Text(), "personal")
				_, project := memoryIndexSectionOf(msg.Text(), "project")
				if personal && project {
					original = msg.Text()
				}
			}
			if original == "" {
				t.Fatal("parent did not observe both indexes in one message")
			}
			parentBefore, err := os.ReadFile(transcriptPath(s.stateDir, s.id))
			if err != nil {
				t.Fatal(err)
			}
			wantState, wantBody := "missing", map[string]string{}
			switch mode {
			case "missing":
				for _, path := range paths {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
			case "changed":
				wantState = "current"
				for _, path := range paths {
					if err := os.WriteFile(path, []byte("opaque-forked-change-603"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				for scope, dir := range dirs {
					wantBody[scope] = memoryExpectedIndex(t, root, dir)
				}
			case "read-revoked":
				wantState = "revoked"
				s.reg.Remove("memory_read")
			}
			readsBeforeFork := indexReads.Load()
			res := s.createDelegate(context.Background(), delegateArgs{Task: "forked memory fixture", AgentType: "explorer", ForkContext: true, DelegationAllowance: new(0)})
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			child := memoryWaitChild(t, s, res.ChildSessionID)
			var childReq llm.Request
			select {
			case childReq = <-requests:
			default:
				t.Fatal("forked child did not reach the model request")
			}
			data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(child.sess.stateDir, child.sess.id), "")
			if err != nil {
				t.Fatal(err)
			}
			var observations []string
			for _, msg := range childReq.Messages {
				if _, ok := apptranscript.ParseMemoryContext(msg.Text()); ok {
					observations = append(observations, msg.Text())
				}
			}
			if len(observations) != 2 || observations[0] != original {
				t.Fatalf("forked child carries %d memory contexts, want the inherited one unchanged and one current", len(observations))
			}
			for _, scope := range []string{"personal", "project"} {
				state, body, _ := memoryRequestIndex(t, childReq, scope)
				if state != wantState || body != wantBody[scope] {
					t.Errorf("forked %s latest=%s %q want=%s %q", scope, state, body, wantState, wantBody[scope])
				}
			}
			var recorded []string
			for _, entry := range data.Entries {
				if entry.Turn.Kind == schema.TurnMemoryContext {
					recorded = append(recorded, entry.Turn.Message.Text())
				}
			}
			if !slices.Equal(recorded, observations) {
				t.Error("child transcript did not preserve the inherited observation and append its current state")
			}
			if mode == "read-revoked" && (child.sess.reg.Get("memory_read") != nil || indexReads.Load() != readsBeforeFork) {
				t.Error("forked child regained revoked memory_read or performed index I/O")
			}
			parentAfter, err := os.ReadFile(transcriptPath(s.stateDir, s.id))
			if err != nil || !bytes.HasPrefix(parentAfter, parentBefore) {
				t.Fatalf("parent transcript prefix changed: %v", err)
			}
		})
	}
}

func TestMemoryStorageWaitAndRecovery(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"setup", "index_read"} {
		t.Run(operation, func(t *testing.T) {
			root := t.TempDir()
			_, wantStalled, wantHealthy := memorySeedScopedFacts(t, root, "opaque-stalled-98", "opaque-healthy-99")
			clk := agenttest.NewFakeClock()
			started, release := make(chan struct{}), make(chan struct{})
			healthyStarted := make(chan struct{}, 1)
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			var reads atomic.Int32
			var indexReads atomic.Int32
			cfg := SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project", clock: clk, testOnly: testConfig{memoryRealBudget: true, memoryBeforeIO: func(scope, op string) error {
				if scope == "project" && op == "index_read" {
					healthyStarted <- struct{}{}
				}
				if scope == "personal" && op == "index_read" {
					indexReads.Add(1)
				}
				if scope == "personal" && op == operation && reads.Add(1) == 1 {
					close(started)
					<-release
				}
				return nil
			}}}
			want := "unavailable"
			step := func(req llm.Request) llm.Response {
				state, body, _ := memoryRequestIndex(t, req, "personal")
				if state != want || (want == "unavailable" && body != "") || (want == "current" && body != wantStalled) {
					t.Errorf("personal state=%s body=%q want=%s", state, body, want)
				}
				_, healthy, _ := memoryRequestIndex(t, req, "project")
				if healthy != wantHealthy {
					t.Errorf("healthy=%q", healthy)
				}
				return agenttest.FinalResponse("ordinary work finished")
			}
			s := newSession(t, withConfig(cfg), withSteps(slices.Repeat([]func(llm.Request) llm.Response{step}, 4)...))
			for i := range 3 {
				done := make(chan error, 1)
				go func() { _, err := s.ProcessInput(context.Background(), "continue", nil); done <- err }()
				if i == 0 {
					<-started
				}
				<-healthyStarted
				healthyFlight := s.memoryFlightOf("project")
				<-healthyFlight.Done
				armed := make(chan struct{})
				go func() { clk.BlockUntil(1); close(armed) }()
				select {
				case <-armed:
				case <-time.After(3 * time.Second):
					unblock()
					<-done
					t.Fatal("refresh never armed finite wait")
				}
				clk.Advance(250 * time.Millisecond)
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					unblock()
					<-done
					t.Fatal("ordinary request froze")
				}
				if reads.Load() != 1 {
					t.Fatalf("overlapping %s reads=%d", operation, reads.Load())
				}
			}
			// The completion barrier is the actual flight, not the pre-read hook.
			flight := s.memoryFlightOf("personal")
			unblock()
			<-flight.Done
			// The late read completed, so recovery publishes it rather than
			// reading again.
			want = "current"
			if _, err := s.ProcessInput(context.Background(), "recover", nil); err != nil {
				t.Fatal(err)
			}
			if indexReads.Load() != 1 {
				t.Fatalf("recovery index reads=%d, want the late read published without another", indexReads.Load())
			}
		})
	}
}

func TestMemoryStorageSharedWaitAndClose(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"shared-deadline", "cancel", "close-setup", "close-index_read"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			_, wantPersonal, wantProject := memorySeedScopedFacts(t, root, "opaque-held-personal-501", "opaque-held-project-502")
			clk := agenttest.NewFakeClock()
			started := make(chan string, 2)
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			operation := "index_read"
			if mode == "close-setup" {
				operation = "setup"
			}
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project", clock: clk, testOnly: testConfig{memoryRealBudget: true, memoryBeforeIO: func(scope, op string) error {
				if op == operation {
					started <- scope
					<-release
				}
				return nil
			}}}))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() { s.maybeAppendMemoryContext(ctx, true); close(done) }()
			<-started
			<-started
			personal, project := s.memoryFlightOf("personal"), s.memoryFlightOf("project")
			var heldEnvs []*execenv.LocalExecutionEnvironment
			if mode == "close-index_read" {
				for _, env := range s.memory.ActiveEnvs() {
					heldEnvs = append(heldEnvs, env)
					t.Cleanup(env.Cleanup)
				}
			}
			switch mode {
			case "shared-deadline":
				clk.Advance(250 * time.Millisecond)
			case "cancel":
				cancel()
			default:
				closed := make(chan struct{})
				go func() { s.Close(); close(closed) }()
				select {
				case <-closed:
				case <-time.After(3 * time.Second):
					unblock()
					<-closed
					t.Fatal("Close waited for filesystem read")
				}
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				unblock()
				<-done
				t.Fatal("boundary exceeded shared budget")
			}
			want := 1
			if strings.HasPrefix(mode, "close-") {
				want = 0
			}
			if got := memoryContextCount(s); got != want {
				t.Fatalf("contexts=%d want=%d", got, want)
			}
			unblock()
			<-personal.Done
			<-project.Done
			if got := memoryContextCount(s); got != want {
				t.Fatalf("worker appended late context=%d", got)
			}
			if strings.HasPrefix(mode, "close-") {
				stats := s.memory.Stats()
				remaining := stats.Envs + stats.EnvFlights + stats.IndexReaders
				if remaining != 0 {
					t.Fatalf("late environment leaked=%d", remaining)
				}
			}
			if mode == "close-index_read" {
				if personal.Projection.Status != "current" || personal.Projection.Content != wantPersonal || project.Projection.Status != "current" || project.Projection.Content != wantProject {
					t.Fatal("Close interrupted an admitted read instead of leaving it responsible for retirement")
				}
				if len(heldEnvs) != 2 {
					t.Fatalf("paused reader environments=%d want=2", len(heldEnvs))
				}
				for _, env := range heldEnvs {
					// After Close and both completion barriers, no operation can
					// mutate this layer. Inspect the real cache without adding an
					// execenv API or mistaking an empty session map for retirement.
					if !reflect.ValueOf(env).Elem().FieldByName("sbfs").IsNil() {
						t.Errorf("late reader left a confined layer cached for %s", env.WorkingDirectory())
					}
				}
			}
		})
	}
}

func TestMemoryIndexProjection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	wiki := filepath.Join(root, "memory")
	if err := os.MkdirAll(wiki, 0o700); err != nil {
		t.Fatal(err)
	}
	// The shown page sorts first; the long page's line does not fit the
	// projection, so none of its bytes may appear, even cut.
	shown := memorySeedPage(t, root, "memory", "a.md", "opaque-shown-48")
	long := memorySeedPage(t, root, "memory", "b.md", strings.Repeat("x", 8184)+"opaque-"+"三"+"opaque-cut-49")
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root}), withSteps(func(req llm.Request) llm.Response {
		found := 0
		for _, msg := range req.Messages {
			if _, ok := memoryIndexSectionOf(msg.Text(), "personal"); ok {
				found++
				if msg.Role != llm.RoleUser || !utf8.ValidString(msg.Text()) {
					t.Fatalf("invalid projection=%+v", msg)
				}
				if !strings.Contains(msg.Text(), "opaque-shown-48") || strings.Contains(msg.Text(), "opaque-cut-49") || strings.Contains(msg.Text(), "三") {
					t.Fatal("index byte boundary not honored")
				}
			}
		}
		if found != 1 {
			t.Fatalf("personal contexts=%d", found)
		}
		return agenttest.FinalResponse("seen")
	}))
	if _, err := s.ProcessInput(context.Background(), "continue", nil); err != nil {
		t.Fatal(err)
	}
	s.maybeAppendMemoryContext(context.Background(), true)
	count := func() int {
		s.mu.Lock()
		defer s.mu.Unlock()
		n := 0
		for _, turn := range s.history {
			if turn.Kind == schema.TurnMemoryContext {
				n++
			}
		}
		return n
	}
	if n := count(); n != 1 {
		t.Fatalf("unchanged contexts=%d", n)
	}
	// Emptying a known page is a content change, delivered as a change
	// block; a scope with no pages is still projected as missing.
	if err := os.WriteFile(shown, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.maybeAppendMemoryContext(context.Background(), true)
	if n := count(); n != 2 {
		t.Fatalf("empty transition contexts=%d", n)
	}
	for _, path := range []string{shown, long} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	s.maybeAppendMemoryContext(context.Background(), true)
	if n := count(); n != 3 {
		t.Fatalf("missing transition contexts=%d", n)
	}
}

// Catches classifying setup/pre-read ENOENT as an absent index and hiding recovery.
func TestMemoryAutomaticSetupRecovery(t *testing.T) {
	t.Parallel()
	for _, failingScope := range []string{"personal", "project"} {
		for _, operation := range []string{"setup", "index_read", "missing_index"} {
			t.Run(failingScope+"/"+operation, func(t *testing.T) {
				root := t.TempDir()
				dirs := map[string]string{"personal": "memory", "project": "projects/fixture-project/memory"}
				descriptions := map[string]string{"personal": "opaque-personal-retry-47", "project": "opaque-project-retry-93"}
				bodies := map[string]string{}
				for scope, dir := range dirs {
					if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
						t.Fatal(err)
					}
					if scope != failingScope || operation != "missing_index" {
						memorySeedPage(t, root, dir, "fact.md", descriptions[scope])
						bodies[scope] = memoryExpectedIndex(t, root, dir)
					}
				}
				fault := true
				cfg := SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project"}
				cfg.testOnly.memoryBeforeIO = func(scope, op string) error {
					if fault && scope == failingScope && op == operation {
						return fmt.Errorf("fixture %s fault: %w", op, os.ErrNotExist)
					}
					return nil
				}
				assertRequest := func(req llm.Request, wantState string) llm.Response {
					t.Helper()
					for _, scope := range []string{"personal", "project"} {
						gotState, got, _ := memoryRequestIndex(t, req, scope)
						state, body := "current", bodies[scope]
						if scope == failingScope {
							state = wantState
							if state != "current" {
								body = ""
							}
						}
						if gotState != state || got != body {
							t.Fatalf("%s latest index=(%q, %q), want (%q, %q)", scope, gotState, got, state, body)
						}
					}
					return agenttest.FinalResponse("seen")
				}
				initialState := "unavailable"
				if operation == "missing_index" {
					initialState = ""
				}
				steps := []func(llm.Request) llm.Response{
					func(req llm.Request) llm.Response { return assertRequest(req, initialState) },
					func(req llm.Request) llm.Response { return assertRequest(req, "current") },
				}
				if operation == "index_read" {
					// Historical current data must not remain the latest claim during a new fault.
					steps = append(steps,
						func(req llm.Request) llm.Response { return assertRequest(req, "unavailable") },
						func(req llm.Request) llm.Response { return assertRequest(req, "current") },
					)
				}
				s := newSession(t, withConfig(cfg), withSteps(steps...))
				if _, err := s.ProcessInput(context.Background(), "read indexes", nil); err != nil {
					t.Fatal(err)
				}
				if operation == "missing_index" {
					if _, err := os.Stat(filepath.Join(root, dirs[failingScope], "MEMORY.md")); !os.IsNotExist(err) {
						t.Fatalf("automatic index creation: %v", err)
					}
					memorySeedPage(t, root, dirs[failingScope], "fact.md", descriptions[failingScope])
					bodies[failingScope] = memoryExpectedIndex(t, root, dirs[failingScope])
				}
				fault = false
				if _, err := s.ProcessInput(context.Background(), "retry indexes", nil); err != nil {
					t.Fatal(err)
				}
				if operation == "index_read" {
					fault = true
					if _, err := s.ProcessInput(context.Background(), "read during new fault", nil); err != nil {
						t.Fatal(err)
					}
					fault = false
					if _, err := s.ProcessInput(context.Background(), "retry again", nil); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func TestMemorySetupRecoveryAndScopeIsolation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fail := true
	cfg := SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project"}
	cfg.testOnly.memoryBeforeIO = func(scope, operation string) error {
		if fail && scope == "project" && operation == "setup" {
			return errors.New("fixture fault")
		}
		return nil
	}
	s := newSession(t, withConfig(cfg))
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "project", "file_path": "data", "when": "w", "content": "opaque-project-89"}); !res.IsError {
		t.Fatal("fault not surfaced")
	}
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "data", "when": "w", "content": "opaque-personal-23"}); res.IsError {
		t.Fatal(res.Output)
	}
	fail = false
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "project", "file_path": "data", "when": "w", "content": "opaque-project-89"}); res.IsError {
		t.Fatal(res.Output)
	}
	other := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "other-project"}))
	if res := memoryExec(t, other, "memory_read", map[string]any{"scope": "project", "file_path": "data"}); !res.IsError {
		t.Fatal("project binding crossed")
	}
	if res := memoryExec(t, other, "memory_read", map[string]any{"scope": "personal", "file_path": "data"}); res.IsError || !strings.Contains(res.Output, "opaque-personal-23") {
		t.Fatalf("personal=%+v", res)
	}
	personalOnly := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root}))
	if res := memoryExec(t, personalOnly, "memory_read", map[string]any{"scope": "personal", "file_path": "data"}); res.IsError {
		t.Fatal(res.Output)
	}
	if res := memoryExec(t, personalOnly, "memory_read", map[string]any{"scope": "project", "file_path": "data"}); !res.IsError {
		t.Fatal("unbound project accepted")
	}
}

func memoryWritesSession(t *testing.T) (*Session, string) {
	t.Helper()
	root := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root, clock: agenttest.NewFakeClock()}))
	return s, filepath.Join(root, "memory")
}

// memoryWhenBlock is the frontmatter and blank line memory_write puts before
// the body of a page written with the when line "w".
const memoryWhenBlock = "---\nwhen: w\n---\n\n"

// memoryOwnStamps is the frontmatter a session's own write of a page sets:
// today's updated date and the session's id.
func memoryOwnStamps(s *Session) string {
	return "updated: " + s.sclock().Now().UTC().Format(time.DateOnly) + "\n" + frontmatter.YAMLField("by", s.ID())
}

// seedMemoryPage writes a page into scope outside the tools, as a page left
// by an older Evener or edited by hand.
func seedMemoryPage(t *testing.T, scope, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(scope, name)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Two sessions share a memory root. After B changes the first line of a
// two-line target, A's stale edit still shows the actual lines and their first
// difference, and A can merge them without another read.
func TestMemoryEditShowsInterveningText(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	seedMemoryIndexBaseline(t, root)
	page := writeMemoryPage(t, root, "opaque-stale-page.md",
		"---\ndescription: stale-edit-page\nupdated: 2026-10-01\n---\nowner: old\nship Friday\nbody line\n")
	a := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))
	b := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))

	if res := memoryExec(t, a, "memory_read", map[string]any{"scope": "personal", "file_path": "opaque-stale-page.md"}); res.IsError {
		t.Fatalf("A memory_read: %s", res.Output)
	}
	if res := memoryExec(t, b, "memory_edit", map[string]any{
		"scope": "personal", "file_path": "opaque-stale-page.md",
		"edits": []any{map[string]any{"old_string": "owner: old", "new_string": "owner: new"}},
	}); res.IsError {
		t.Fatalf("B memory_edit: %s", res.Output)
	}
	postB, err := os.ReadFile(page)
	if err != nil {
		t.Fatal(err)
	}
	if body := string(postB); !strings.Contains(body, "owner: new\nship Friday\nbody line\n") || !strings.Contains(body, memoryOwnStamps(b)) {
		t.Fatalf("B's edit did not leave its body and stamp:\n%s", body)
	}
	before, _, ok := bytes.Cut(postB, []byte("owner: new"))
	if !ok {
		t.Fatal("B's edit did not write owner: new")
	}
	ownerLine := 1 + bytes.Count(before, []byte("\n"))

	res := memoryExec(t, a, "memory_edit", map[string]any{
		"scope": "personal", "file_path": "opaque-stale-page.md",
		"edits": []any{map[string]any{"old_string": "owner: old\nship Friday", "new_string": "owner: old\nship Saturday"}},
	})
	if !res.IsError {
		t.Fatal("expected A's stale memory_edit to fail")
	}
	wantDetail := fmt.Sprintf("first difference at L%d, column 8: wanted 'o', got 'n'", ownerLine)
	wantRegion := fmt.Sprintf("L%d:\nowner: new\nship Friday", ownerLine)
	prompt := "nearest text in the file (check the target and preserve intervening edits):\n" + wantRegion
	if !strings.Contains(res.Output, wantDetail) || !strings.Contains(res.Output, prompt) {
		t.Fatalf("A's stale edit output missing detail %q or region %q:\n%s", wantDetail, prompt, res.Output)
	}
	afterMiss, err := os.ReadFile(page)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterMiss, postB) {
		t.Fatalf("failed edit changed the page: got %q, want %q", afterMiss, postB)
	}
	if res := memoryExec(t, a, "memory_edit", map[string]any{
		"scope": "personal", "file_path": "opaque-stale-page.md",
		"edits": []any{map[string]any{"old_string": "owner: new\nship Friday", "new_string": "owner: new\nship Saturday"}},
	}); res.IsError {
		t.Fatalf("A merged memory_edit: %s", res.Output)
	}
	final, err := os.ReadFile(page)
	if err != nil {
		t.Fatal(err)
	}
	if body := string(final); !strings.Contains(body, "owner: new\nship Saturday\nbody line\n") || !strings.Contains(body, memoryOwnStamps(a)) {
		t.Fatalf("A's merge did not preserve the intervening edit:\n%s", body)
	}
}

// Personal memory is the state root's memory directory itself, and project
// memory sits in the project's own state directory, beside its sessions. Each
// scope lists only its own pages: the project's sessions and the other
// projects' memory are no part of either.
func TestMemoryScopesLiveInTheirStateDirectories(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	for rel, body := range map[string]string{
		"projects/fixture-project/sessions/s.transcript.jsonl": "{}\n",
		"projects/other-project/memory/theirs.md":              "---\ndescription: other project\n---\n",
	} {
		path := filepath.Join(stateRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: stateRoot, MemoryProjectID: "fixture-project"}))
	for scope, want := range map[string]string{
		"personal": filepath.Join(stateRoot, "memory", "mine.md"),
		"project":  filepath.Join(stateRoot, "projects", "fixture-project", "memory", "mine.md"),
	} {
		if got := s.memory.ScopeRoot(s.memoryDeps(), scope); got != filepath.Dir(want) {
			t.Fatalf("%s root=%q want %q", scope, got, filepath.Dir(want))
		}
		if res := memoryExec(t, s, "memory_write", map[string]any{"scope": scope, "file_path": "mine.md", "when": scope, "content": ""}); res.IsError {
			t.Fatalf("%s write: %s", scope, res.Output)
		}
		if _, err := os.Stat(want); err != nil {
			t.Fatalf("%s page not at %s: %v", scope, want, err)
		}
		env, release, err := s.memory.AcquireEnvironment(s.memoryHost(), s.memoryDeps(), scope)
		if err != nil {
			t.Fatal(err)
		}
		pages, err := memorypages.ListPagesCtx(context.Background(), env)
		release()
		if err != nil {
			t.Fatal(err)
		}
		if len(pages) != 1 || pages[0].Path != "mine.md" {
			t.Fatalf("%s pages=%+v want only mine.md", scope, pages)
		}
	}
}

func memoryExec(t *testing.T, s *Session, name string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return s.execTool(context.Background(), llm.ToolCallData{ID: "memory-direct", Name: name, Arguments: raw}, "")
}

// Memory tools take paths relative to the scope root, so their results and
// errors name pages the same way and never show the host path of the scope:
// a model that copied one back would be refused.
func TestMemoryToolResultsNameScopeRelativePaths(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"personal", "project"} {
		t.Run(scope, func(t *testing.T) {
			stateRoot := t.TempDir()
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: stateRoot, MemoryProjectID: "fixture-project"}))
			env, err := s.openMemoryEnvironment(scope)
			if err != nil {
				t.Fatal(err)
			}
			root := env.WorkingDirectory()
			for _, call := range []struct {
				tool    string
				args    map[string]any
				isError bool
			}{
				{"memory_write", map[string]any{"file_path": "dir/page.md", "when": "d", "content": "opaque-needle\n"}, false},
				{"memory_edit", map[string]any{"file_path": "dir/page.md", "edits": []any{map[string]any{"old_string": "opaque-needle", "new_string": "opaque-needle-2"}}}, false},
				{"memory_edit", map[string]any{"file_path": "dir/page.md", "edits": []any{map[string]any{"old_string": "absent-text", "new_string": "x"}}}, true},
				{"memory_edit", map[string]any{"file_path": "missing.md", "edits": []any{map[string]any{"old_string": "a", "new_string": "b"}}}, true},
				{"memory_read", map[string]any{"file_path": "missing.md"}, true},
				{"memory_search", map[string]any{"pattern": "opaque-needle"}, false},
				{"memory_search", map[string]any{"pattern": "opaque-needle", "output_mode": "files_with_matches"}, false},
				{"memory_write", map[string]any{"file_path": "dir/other.md", "when": "w", "content": "x"}, false},
				{"memory_delete", map[string]any{"file_path": "dir/page.md"}, false},
			} {
				call.args["scope"] = scope
				res := memoryExec(t, s, call.tool, call.args)
				if res.IsError != call.isError {
					t.Fatalf("%s %v: IsError=%v: %s", call.tool, call.args, res.IsError, res.Output)
				}
				for _, hostPath := range []string{root, stateRoot} {
					if strings.Contains(res.Output, hostPath) {
						t.Fatalf("%s %v names the host path %s: %s", call.tool, call.args, hostPath, res.Output)
					}
				}
			}
			// A page's own text is never rewritten, even where it quotes a host path.
			quoted := "see " + filepath.Join(root, "quoted.md") + "\n"
			if res := memoryExec(t, s, "memory_write", map[string]any{"scope": scope, "file_path": "quoting.txt", "when": "w", "content": quoted}); res.IsError {
				t.Fatal(res.Output)
			}
			for _, call := range []struct {
				tool string
				args map[string]any
			}{
				{"memory_read", map[string]any{"scope": scope, "file_path": "quoting.txt"}},
				{"memory_search", map[string]any{"scope": scope, "pattern": "quoted"}},
			} {
				if res := memoryExec(t, s, call.tool, call.args); res.IsError || !strings.Contains(res.Output, strings.TrimSuffix(quoted, "\n")) {
					t.Fatalf("%s rewrote page text: %+v", call.tool, res)
				}
			}
		})
	}
}

func TestMemoryDeleteReadGuard(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"personal", "project"} {
		for _, read := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/read=%t", scope, read), func(t *testing.T) {
				s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}))
				env, err := s.openMemoryEnvironment(scope)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(env.WorkingDirectory(), "page")
				if err := os.WriteFile(path, []byte("opaque-read-381"), 0o600); err != nil {
					t.Fatal(err)
				}
				assertTracked := func(want bool) {
					t.Helper()
					key := s.resolveFilePath(path)
					s.readFilesMu.RLock()
					tracked := s.readHistory.WasRead(key)
					s.readFilesMu.RUnlock()
					if tracked != want {
						t.Fatalf("tracked as read=%t, want %t", tracked, want)
					}
				}
				assertTracked(false)
				if read {
					if res := memoryExec(t, s, "memory_read", map[string]any{"scope": scope, "file_path": "page"}); res.IsError {
						t.Fatal(res.Output)
					}
				}
				assertTracked(read)
				res := memoryExec(t, s, "memory_delete", map[string]any{"scope": scope, "file_path": "page"})
				if res.IsError {
					t.Fatal(res.Output)
				}
				assertTracked(read)
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("page survived: %v", err)
				}
			})
		}
	}
}

func TestMemoryFreeFormOperations(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project"}))
	for _, tc := range []struct{ path, body string }{
		{"plain.txt", "arbitrary prose\n"}, {"no-date", "No date\n"}, {"odd-date.txt", "date: yesterday-ish\n"},
		{"layout.bin", "not a canonical layout\n[broken](absent)\n"}, {"empty", ""}, {"nested/unusual name.txt", "opaque-nested-52\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res := memoryExec(t, s, "memory_write", map[string]any{"scope": "project", "file_path": tc.path, "when": "w", "content": tc.body})
			if res.IsError {
				t.Fatal(res.Output)
			}
			got, err := os.ReadFile(filepath.Join(root, "projects", "fixture-project", "memory", tc.path))
			if err != nil || string(got) != memoryWhenBlock+tc.body {
				t.Fatalf("bytes=%q err=%v", got, err)
			}
		})
	}
	// Independent page calls leave incomplete organization intact.
	res := memoryExec(t, s, "memory_write", map[string]any{"scope": "project", "file_path": "overview.md", "when": "w", "content": "opaque-index-94\n"})
	if res.IsError {
		t.Fatal(res.Output)
	}
	got, err := os.ReadFile(filepath.Join(root, "projects", "fixture-project", "memory", "nested", "unusual name.txt"))
	if err != nil || string(got) != memoryWhenBlock+"opaque-nested-52\n" {
		t.Fatalf("page=%q err=%v", got, err)
	}
	res = memoryExec(t, s, "memory_write", map[string]any{"scope": "project", "file_path": "duplicate.txt", "when": "w", "content": "before\nToken\nToken\nafter\n"})
	if res.IsError {
		t.Fatal(res.Output)
	}
	res = memoryExec(t, s, "memory_read", map[string]any{"scope": "project", "file_path": "duplicate.txt", "offset": 6, "limit": 1})
	if res.IsError || oneLine(res.Output, 6) != "Token" {
		t.Fatalf("window=%q error=%t", res.Output, res.IsError)
	}
	res = memoryExec(t, s, "memory_edit", map[string]any{"scope": "project", "file_path": "duplicate.txt", "edits": []any{map[string]any{"old_string": "Token", "new_string": "changed"}}})
	if !res.IsError {
		t.Fatal("duplicate edit accepted")
	}
	got, err = os.ReadFile(filepath.Join(root, "projects", "fixture-project", "memory", "duplicate.txt"))
	if err != nil || string(got) != memoryWhenBlock+"before\nToken\nToken\nafter\n" {
		t.Fatalf("failed edit changed bytes=%q err=%v", got, err)
	}
	res = memoryExec(t, s, "memory_edit", map[string]any{"scope": "project", "file_path": "duplicate.txt", "edits": []any{map[string]any{"old_string": "Token", "new_string": "changed", "replace_all": true}}})
	if res.IsError {
		t.Fatal(res.Output)
	}
	got, err = os.ReadFile(filepath.Join(root, "projects", "fixture-project", "memory", "duplicate.txt"))
	if err != nil || string(got) != memoryWhenBlock+"before\nchanged\nchanged\nafter\n" {
		t.Fatalf("edit bytes=%q err=%v", got, err)
	}
	for _, tc := range []struct {
		mode         string
		max, context int
		want         string
	}{
		{"content", 5, 1, "duplicate.txt-5-before\nduplicate.txt:6:changed\nduplicate.txt:7:changed\nduplicate.txt-8-after"},
		{"files_with_matches", 5, 0, "duplicate.txt"}, {"count", 5, 0, "duplicate.txt:2"},
	} {
		res = memoryExec(t, s, "memory_search", map[string]any{"scope": "project", "path": "", "pattern": "^CHANG(E|ed)", "case_insensitive": true, "glob_filter": "*.txt", "output_mode": tc.mode, "max_results": tc.max, "context_lines": tc.context})
		if res.IsError || !strings.Contains(res.Output, tc.want) {
			t.Fatalf("%s search=%q error=%t", tc.mode, res.Output, res.IsError)
		}
	}
	res = memoryExec(t, s, "memory_delete", map[string]any{"scope": "project", "file_path": "duplicate.txt"})
	if res.IsError {
		t.Fatal(res.Output)
	}
	res = memoryExec(t, s, "memory_delete", map[string]any{"scope": "project", "file_path": "duplicate.txt"})
	if res.IsError {
		t.Fatal(res.Output)
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "fixture-project", "memory", "duplicate.txt")); !os.IsNotExist(err) {
		t.Fatalf("delete=%v", err)
	}
	got, err = os.ReadFile(filepath.Join(root, "projects", "fixture-project", "memory", "overview.md"))
	if want := "---\nwhen: w\n" + memoryOwnStamps(s) + "---\n\nopaque-index-94\n"; err != nil || string(got) != want {
		t.Fatalf("unrelated=%q err=%v", got, err)
	}
}

func TestMemoryPreservation(t *testing.T) {
	t.Parallel()
	t.Run("interrupted-page-and-uncertain-write", func(t *testing.T) {
		root := t.TempDir()
		index := memorySeedPage(t, root, "memory", "fact.md", "opaque-index-original-201")
		seeded, err := os.ReadFile(index)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var writes atomic.Int32
		s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root, StateDir: t.TempDir(), testOnly: testConfig{memoryBeforeIO: func(scope, op string) error {
			if op == "write" && writes.Add(1) == 2 {
				// Interrupt only at the real second write boundary, after the page
				// has committed. No storage result is supplied by the observer.
				cancel()
				return ctx.Err()
			}
			return nil
		}}}), withSteps(
			func(llm.Request) llm.Response {
				return memoryCallResponse("memory_write", map[string]any{"scope": "personal", "file_path": "page", "when": "w", "content": "opaque-page-202"})
			},
			func(llm.Request) llm.Response {
				return memoryCallResponse("memory_write", map[string]any{"scope": "personal", "file_path": "fact.md", "when": "w", "content": "opaque-page-replacement-203"})
			},
		))
		_, err = s.ProcessInput(ctx, "write one page then another", nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupt error=%v", err)
		}
		if writes.Load() != 2 {
			t.Fatalf("write boundaries=%d", writes.Load())
		}
		if got, err := os.ReadFile(index); err != nil || !bytes.Equal(got, seeded) {
			t.Fatalf("interrupted page=%q err=%v", got, err)
		}
		if res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "page"}); res.IsError || !strings.Contains(res.Output, "opaque-page-202") {
			t.Fatalf("page read=%+v", res)
		}

		// Drop the returned response after the ordinary single-file executor
		// committed. Reconciliation uses a fresh read, not a replay receipt.
		if _, err := s.reg.Get("memory_write").Exec(context.Background(), s.currentEnv(), map[string]any{"scope": "personal", "file_path": "uncertain", "when": "w", "content": "opaque-committed-204"}); err != nil {
			t.Fatal(err)
		}
		if res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "uncertain"}); res.IsError || strings.Count(res.Output, "opaque-committed-204") != 1 {
			t.Fatalf("reconciled=%+v", res)
		}
		if got, err := os.ReadFile(filepath.Join(filepath.Dir(index), "uncertain")); err != nil || string(got) != memoryWhenBlock+"opaque-committed-204" {
			t.Fatalf("committed=%q err=%v", got, err)
		}
	})

	t.Run("shared-missing-denied-error", func(t *testing.T) {
		root, outside := t.TempDir(), t.TempDir()
		index := memorySeedPage(t, root, "memory", "fact.md", "opaque-preserved-205")
		seeded, err := os.ReadFile(index)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(outside, "target")
		if err := os.WriteFile(target, []byte("opaque-denied-206"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(filepath.Dir(index), "denied")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(filepath.Dir(index), "directory"), 0o700); err != nil {
			t.Fatal(err)
		}
		s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: root}))
		for _, name := range []string{"memory_read", "memory_edit", "memory_delete"} {
			for _, path := range []string{"absent", "denied", "directory"} {
				res := memoryExec(t, s, name, map[string]any{"scope": "personal", "file_path": path, "old_string": "opaque", "new_string": "bad"})
				if name == "memory_delete" && path == "absent" {
					if res.IsError {
						t.Fatal(res.Output)
					}
					continue
				}
				if !res.IsError {
					t.Fatalf("%s %s unexpectedly succeeded", name, path)
				}
			}
		}
		if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "denied", "when": "w", "content": "bad"}); !res.IsError {
			t.Fatal("denied bytes replaced")
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "opaque-denied-206" {
			t.Fatalf("denied target=%q err=%v", got, err)
		}
		if got, err := os.ReadFile(index); err != nil || !bytes.Equal(got, seeded) {
			t.Fatalf("page=%q err=%v", got, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(index), "absent")); !os.IsNotExist(err) {
			t.Fatalf("missing file created err=%v", err)
		}
	})

	t.Run("logical-correction-and-removal", func(t *testing.T) {
		root, history := t.TempDir(), t.TempDir()
		index := memorySeedPage(t, root, "memory", "fact.md", "opaque-wrong-207 opaque-keep-index-208")
		wiki := filepath.Dir(index)
		original := map[string]string{"topic": "opaque-wrong-207\nopaque-keep-topic-209\n", "log.md": "opaque-wrong-207\nopaque-keep-log-210\n", "duplicate": "opaque-wrong-207\n", "unrelated": "opaque-unrelated-211\n"}
		for name, body := range original {
			if err := os.WriteFile(filepath.Join(wiki, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		other := memorySeedPage(t, root, "projects/fixture-project/memory", "fact.md", "opaque-other-212")
		otherSeeded, err := os.ReadFile(other)
		if err != nil {
			t.Fatal(err)
		}
		calls := []struct {
			name string
			args map[string]any
		}{
			{"memory_search", map[string]any{"scope": "personal", "pattern": "opaque-wrong-207"}},
			{"memory_edit", map[string]any{"scope": "personal", "file_path": "fact.md", "edits": []any{map[string]any{"old_string": "opaque-wrong-207", "new_string": "opaque-correct-213"}}}},
			{"memory_edit", map[string]any{"scope": "personal", "file_path": "topic", "edits": []any{map[string]any{"old_string": "opaque-wrong-207", "new_string": "opaque-correct-213"}}}},
			{"memory_edit", map[string]any{"scope": "personal", "file_path": "log.md", "edits": []any{map[string]any{"old_string": "opaque-wrong-207\n", "new_string": ""}}}},
			{"memory_delete", map[string]any{"scope": "personal", "file_path": "duplicate"}},
			{"memory_search", map[string]any{"scope": "personal", "pattern": "opaque-wrong-207"}},
		}
		stage := 0
		step := func(req llm.Request) llm.Response {
			if stage > 0 {
				var result *llm.ToolResultData
				for _, msg := range req.Messages {
					for _, part := range msg.Content {
						if part.ToolResult != nil {
							result = part.ToolResult
						}
					}
				}
				if result == nil || result.IsError {
					t.Fatalf("correction result=%+v", result)
				}
				if stage == 1 && strings.Count(fmt.Sprint(result.Content), "opaque-wrong-207") != 4 {
					t.Fatalf("search did not find all four fixture copies: %+v", result)
				}
				if stage == len(calls) && strings.Contains(fmt.Sprint(result.Content), "opaque-wrong-207") {
					t.Fatalf("removed fact still found: %+v", result)
				}
			}
			if stage == len(calls) {
				return agenttest.FinalResponse("correction completed")
			}
			call := calls[stage]
			stage++
			return memoryCallResponse(call.name, call.args)
		}
		steps := make([]func(llm.Request) llm.Response, len(calls)+1)
		for i := range steps {
			steps[i] = step
		}
		s := newSession(t, withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root, MemoryProjectID: "fixture-project"}), withSteps(steps...))
		s.appendTurnWithTranscriptMessage(schema.TurnUserInput, llm.User("opaque-original-transcript-214 opaque-wrong-207"), llm.User("opaque-original-transcript-214 opaque-wrong-207"))
		before, err := os.ReadFile(transcriptPath(history, s.id))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ProcessInput(context.Background(), "correct fixture fact", nil); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{"fact.md": "---\ndescription: opaque-correct-213 opaque-keep-index-208\n" + memoryOwnStamps(s) + "---\n", "topic": "opaque-correct-213\nopaque-keep-topic-209\n", "log.md": "---\n" + memoryOwnStamps(s) + "---\nopaque-keep-log-210\n", "unrelated": original["unrelated"]} {
			got, err := os.ReadFile(filepath.Join(wiki, name))
			if err != nil || string(got) != want {
				t.Fatalf("%s=%q want=%q err=%v", name, got, want, err)
			}
		}
		if _, err := os.Stat(filepath.Join(wiki, "duplicate")); !os.IsNotExist(err) {
			t.Fatalf("duplicate remains err=%v", err)
		}
		if got, err := os.ReadFile(other); err != nil || !bytes.Equal(got, otherSeeded) {
			t.Fatalf("other=%q err=%v", got, err)
		}
		s.Close()
		after, err := os.ReadFile(transcriptPath(history, s.id))
		if err != nil || !bytes.HasPrefix(after, before) || !bytes.Contains(after, []byte("opaque-original-transcript-214 opaque-wrong-207")) {
			t.Fatalf("original transcript changed err=%v", err)
		}
	})
}

func TestMemoryPathAuthority(t *testing.T) {
	t.Parallel()
	root, workspace, outside := t.TempDir(), t.TempDir(), t.TempDir()
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{MemoryStateRoot: root, MemoryProjectID: "fixture-project"}))
	env, err := s.openMemoryEnvironment("project")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "data"), []byte("opaque-outside-35"), 0o600); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(filepath.Dir(env.WorkingDirectory()), "data")
	if err := os.WriteFile(parent, []byte("opaque-parent-41"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "data"), filepath.Join(env.WorkingDirectory(), "leaf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(env.WorkingDirectory(), "middle")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(env.WorkingDirectory(), "empty-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(env.WorkingDirectory(), "full-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.WorkingDirectory(), "full-dir", "data"), []byte("opaque-directory-29"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"memory_read", "memory_write", "memory_edit", "memory_delete", "memory_search"} {
		for _, path := range []string{filepath.Join(outside, "data"), "../data", "leaf", "middle/data"} {
			args := map[string]any{"scope": "project"}
			switch name {
			case "memory_search":
				args["path"] = path
				args["pattern"] = "opaque"
			default:
				args["file_path"] = path
			}
			if name == "memory_write" {
				args["when"], args["content"] = "w", "bad"
			}
			if name == "memory_edit" {
				args["edits"] = []any{map[string]any{"old_string": "opaque", "new_string": "bad"}}
			}
			if res := memoryExec(t, s, name, args); !res.IsError {
				t.Fatalf("%s path=%q accepted: %s", name, path, res.Output)
			}
		}
	}
	for _, path := range []string{".", "empty-dir", "full-dir"} {
		if res := memoryExec(t, s, "memory_delete", map[string]any{"scope": "project", "file_path": path}); !res.IsError {
			t.Fatalf("deleted directory %s", path)
		}
	}
	for _, args := range []map[string]any{
		{"scope": "unknown", "file_path": "data"}, {"scope": "", "file_path": "data"}, {"file_path": "data"},
		{"scope": "project", "file_path": "data", "root": outside}, {"scope": "project", "file_path": "data", "project_id": "forged"},
	} {
		if res := memoryExec(t, s, "memory_read", args); !res.IsError {
			t.Fatalf("accepted forged args %v", args)
		}
	}
	got, err := os.ReadFile(filepath.Join(outside, "data"))
	if err != nil || string(got) != "opaque-outside-35" {
		t.Fatalf("outside changed=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(parent); err != nil || string(got) != "opaque-parent-41" {
		t.Fatalf("parent directory's file changed=%q err=%v", got, err)
	}
	// A pre-existing symlink in the scope root's relative tail must fail setup.
	for _, tc := range []struct{ relative, scope string }{
		{"memory", "personal"}, {"projects", "project"}, {"projects/fixture-project", "project"}, {"projects/fixture-project/memory", "project"},
	} {
		relative := tc.relative
		host := t.TempDir()
		link := filepath.Join(host, relative)
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		other := newSession(t, withConfig(SessionConfig{MemoryStateRoot: host, MemoryProjectID: "fixture-project"}))
		if res := memoryExec(t, other, "memory_write", map[string]any{"scope": tc.scope, "file_path": "data", "when": "w", "content": "bad"}); !res.IsError {
			t.Fatalf("symlink root %s accepted", relative)
		}
	}
}

func TestMemoryReadGuardIsolation(t *testing.T) {
	t.Parallel()
	host, workspace := t.TempDir(), t.TempDir()
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{MemoryStateRoot: host, MemoryProjectID: "fixture-project"}))
	local := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	local.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted, FileTool: sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{workspace}, WriteRoots: []string{workspace}}}
	if err := os.WriteFile(filepath.Join(workspace, "same.txt"), []byte("workspace"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"personal", "project"} {
		env, err := s.openMemoryEnvironment(scope)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.WriteFile("same.txt", "opaque-"+scope); err != nil {
			t.Fatal(err)
		}
	}
	if res := memoryExec(t, s, "read_file", map[string]any{"file_path": "same.txt"}); res.IsError {
		t.Fatal(res.Output)
	}
	for _, scope := range []string{"personal", "project"} {
		env, err := s.openMemoryEnvironment(scope)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(env.WorkingDirectory(), "same.txt")
		if local.FileExists(path) {
			t.Fatal("workspace can inspect memory")
		}
		if s.fileToolTracker(env).ReadBeforeWriteWarning(path) == "" {
			t.Fatalf("%s inherited read", scope)
		}
		if res := memoryExec(t, s, "memory_read", map[string]any{"scope": scope, "file_path": "same.txt"}); res.IsError {
			t.Fatal(res.Output)
		}
		if s.fileToolTracker(env).ReadBeforeWriteWarning(path) != "" {
			t.Fatalf("%s actual read not tracked", scope)
		}
		if scope == "personal" {
			project, _ := s.openMemoryEnvironment("project")
			if s.fileToolTracker(project).ReadBeforeWriteWarning(filepath.Join(project.WorkingDirectory(), "same.txt")) == "" {
				t.Fatal("project inherited personal read")
			}
		}
		if res := memoryExec(t, s, "memory_write", map[string]any{"scope": scope, "file_path": "same.txt", "when": "w", "content": "updated-" + scope}); res.IsError {
			t.Fatal(res.Output)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != memoryWhenBlock+"updated-"+scope {
			t.Fatalf("bytes=%q err=%v", got, err)
		}
	}
}

func TestMemoryOutputRecovery(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"memory_read", "memory_search"} {
		t.Run(name, func(t *testing.T) {
			host := t.TempDir()
			wiki := filepath.Join(host, "memory")
			if err := os.MkdirAll(wiki, 0o700); err != nil {
				t.Fatal(err)
			}
			var body, want strings.Builder
			// read_file and memory_read cap one text read at 48 KB, head only.
			// The page must fit that cap for one artifact to carry it whole;
			// the configured output limit below still cuts the result first.
			lineCount := 400
			if name == "memory_read" {
				lineCount = 100
			}
			for i := 1; i <= lineCount; i++ {
				line := fmt.Sprintf("opaque-artifact-%03d-%s", i, strings.Repeat("z", 170))
				body.WriteString(line + "\n")
				if name == "memory_read" {
					fmt.Fprintf(&want, "%d\t%s\n", i, line)
				} else {
					if i > 1 {
						want.WriteByte('\n')
					}
					fmt.Fprintf(&want, "large.txt:%d:%s", i, line)
				}
			}
			if err := os.WriteFile(filepath.Join(wiki, "large.txt"), []byte(body.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			store, err := artifactstore.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			var recovered strings.Builder
			stage := 0
			ref := ""
			pages := 0
			step := func(req llm.Request) llm.Response {
				if stage == 0 {
					stage++
					args := map[string]any{"scope": "personal", "file_path": "large.txt"}
					if name == "memory_search" {
						args = map[string]any{"scope": "personal", "pattern": "opaque-artifact", "max_results": 600}
					}
					return memoryCallResponse(name, args)
				}
				var result *llm.ToolResultData
				for _, msg := range req.Messages {
					for _, part := range msg.Content {
						if part.ToolResult != nil {
							result = part.ToolResult
						}
					}
				}
				if result == nil || result.IsError {
					t.Fatalf("result=%+v", result)
				}
				if stage == 1 {
					if result.Name != name {
						t.Fatalf("result name=%s", result.Name)
					}
					text := fmt.Sprint(result.Content)
					ref = regexp.MustCompile(`artifact:[a-zA-Z0-9]+`).FindString(text)
					if ref == "" {
						t.Fatalf("oversized result was not retained, length=%d", len(text))
					}
					if strings.Contains(text, "opaque-artifact-250-") {
						t.Fatal("middle sentinel not truncated")
					}
					stage++
					return memoryCallResponse("read_transcript", map[string]any{"transcript_ref": ref})
				}
				if result.Name != "read_transcript" {
					t.Fatalf("page name=%s", result.Name)
				}
				var envelope map[string]any
				if err := json.Unmarshal([]byte(fmt.Sprint(result.Content)), &envelope); err != nil {
					t.Fatal(err)
				}
				page, ok := envelope["page"].(map[string]any)
				if !ok {
					t.Fatalf("not a raw page: %v", envelope)
				}
				if page["offset_bytes"] != float64(recovered.Len()) {
					t.Fatalf("page offset=%v want=%d", page["offset_bytes"], recovered.Len())
				}
				data, ok := page["data"].(string)
				if !ok || len(data) == 0 {
					t.Fatalf("page data=%v", page)
				}
				recovered.WriteString(data)
				pages++
				if continuation, ok := envelope["continuation"].(map[string]any); ok {
					return memoryCallResponse("read_transcript", map[string]any{"transcript_ref": ref, "offset_bytes": continuation["offset_bytes"]})
				}
				if recovered.String() != want.String() {
					t.Fatalf("recovered bytes=%d want=%d", recovered.Len(), want.Len())
				}
				return agenttest.FinalResponse("recovered")
			}
			steps := make([]func(llm.Request) llm.Response, 16)
			for i := range steps {
				steps[i] = step
			}
			s := newSession(t, withConfig(SessionConfig{
				MemoryStateRoot: host,
				artifactStore:   store,
				ToolOutputLimits: map[string]schema.ToolOutputLimit{
					name: {MaxChars: 1024, Strategy: schema.TruncHeadTail},
				},
			}), withSteps(steps...))
			if name == "memory_read" {
				// The page is long, so its read ends with the size note.
				want.WriteString(memoryPageSizeNote(body.Len(), s.memoryGardeningSkillAvailable()))
			}
			if _, err := s.ProcessInput(context.Background(), "recover", nil); err != nil {
				t.Fatal(err)
			}
			if pages < 2 || recovered.String() != want.String() {
				t.Fatalf("pages=%d recovered=%d want=%d", pages, recovered.Len(), want.Len())
			}
		})
	}
}

// This corpus uses the existing toolwire envelope. Every call/result comes
// from ProcessInput, including retention and read_transcript recovery. Only
// random capability/session IDs and runtime timestamps are normalized for recording.
func TestMemoryGenericDelivery(t *testing.T) {
	t.Parallel()
	var items []appwire.ThreadItem
	for arm, name := range []string{"memory_read", "memory_search"} {
		host := t.TempDir()
		index := filepath.Join(host, "memory", "large.txt")
		if err := os.MkdirAll(filepath.Dir(index), 0o700); err != nil {
			t.Fatal(err)
		}
		var body strings.Builder
		for i := 1; i <= 40; i++ {
			fmt.Fprintf(&body, "opaque-delivery-%03d-%s\n", i, strings.Repeat("z", 40))
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(index), "large.txt"), []byte(body.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		store, err := artifactstore.New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		ref := ""
		call := func(toolName string, args map[string]any) llm.Response {
			response := memoryCallResponse(toolName, args)
			id := "call_" + name
			if toolName == "read_transcript" {
				id += "_recovery"
			}
			response.Message.Content[0].ToolCall.ID = id
			return response
		}
		s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: host, artifactStore: store, ToolOutputLimits: map[string]schema.ToolOutputLimit{
			name: {MaxChars: 1024, Strategy: schema.TruncHeadTail},
		}}), withSteps(
			func(llm.Request) llm.Response {
				args := map[string]any{"scope": "personal", "file_path": "large.txt"}
				if name == "memory_search" {
					args = map[string]any{"scope": "personal", "pattern": "opaque-delivery", "max_results": 100}
				}
				return call(name, args)
			},
			func(req llm.Request) llm.Response {
				memoryRequireResult(t, req, name, "opaque-delivery-001-")
				for _, msg := range req.Messages {
					for _, part := range msg.Content {
						if part.ToolResult != nil && part.ToolResult.Name == name {
							text := fmt.Sprint(part.ToolResult.Content)
							ref = regexp.MustCompile(`artifact:[a-zA-Z0-9]+`).FindString(text)
							if strings.Contains(text, "opaque-delivery-020-") {
								t.Fatal("oversized middle was not truncated")
							}
						}
					}
				}
				if ref == "" {
					t.Fatal("missing retained artifact reference")
				}
				return call("read_transcript", map[string]any{"transcript_ref": ref})
			},
			func(req llm.Request) llm.Response {
				memoryRequireResult(t, req, "read_transcript", "opaque-delivery-020-")
				return agenttest.FinalResponse("recovered")
			}))
		if _, err := s.ProcessInput(context.Background(), "opaque-delivery-input", nil); err != nil {
			t.Fatal(err)
		}
		s.Close()
		reg := apptranscript.NewToolCallRegistry()
		var entries []transcript.Entry
		for _, turn := range s.history {
			if !slices.ContainsFunc(turn.Message.Content, func(p llm.ContentPart) bool {
				return (p.ToolCall != nil && (p.ToolCall.Name == name || p.ToolCall.Name == "read_transcript")) || (p.ToolResult != nil && (p.ToolResult.Name == name || p.ToolResult.Name == "read_transcript"))
			}) {
				continue
			}
			turn.Timestamp = wireFixtureStart.Add(time.Duration(len(items)) * time.Second)
			turn.RoundID = ""
			index := len(entries) + 1
			entries = append(entries, transcript.Entry{Turn: turn})
			projected, _ := apptranscript.ProjectTurnParts("turn_1", index+arm*4, turn, reg, nil, nil)
			for i := range projected {
				projected[i].DurationMS = nil
				if authorship := projected[i].Authorship; authorship != nil {
					if authorship.Author.SessionRef != "local:"+s.ID() {
						t.Fatalf("memory tool author=%+v, want session %s", authorship.Author, s.ID())
					}
					authorship.Author.SessionRef = fmt.Sprintf("local:memoryFixture%d", arm+1)
				}
			}
			items = append(items, toolWireRelocated(t, projected, func(text string) string {
				return strings.ReplaceAll(text, ref, fmt.Sprintf("artifact:memoryFixture%d", arm+1))
			})...)
		}
		cli := renderEntriesPageMarkdown(t, entries, transcriptview.MarkdownOptions{})
		// The head sentinel and actual recovery route survive the ordinary CLI
		// preview. Full artifacts remain accessible through read_transcript.
		if !strings.Contains(cli, "opaque-delivery-001-") || !strings.Contains(cli, ref) {
			t.Fatal("CLI lost memory result or recovery reference")
		}
	}
	checkWireFixture(t, "testdata/toolwire/memory.json", struct {
		Note  string               `json:"note"`
		Cwd   string               `json:"cwd"`
		Notes map[string]string    `json:"notes"`
		Items []appwire.ThreadItem `json:"items"`
	}{
		Note:  "Real scripted ProcessInput memory_read and memory_search, each oversized at a configured 1024-character limit, followed by actual read_transcript artifact recovery. ProjectTurn projects recorded session turns. Only random IDs and times are normalized.",
		Cwd:   toolWireCwd,
		Notes: map[string]string{},
		Items: items,
	}, "the shared evidence, browser, native tool rows and TUI memory delivery tests")
}

func TestMemoryWarningDeliveryRestricted(t *testing.T) {
	t.Parallel()
	root, workspace := t.TempDir(), t.TempDir()
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{MemoryStateRoot: root}))
	local := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	local.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeReadOnly, FileTool: sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{workspace}}}
	env, err := s.openMemoryEnvironment("personal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.WriteFile("unread.txt", "opaque-before-62"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(env.WorkingDirectory(), "unread.txt")
	warn := s.fileToolTracker(env).ReadBeforeWriteWarning(path)
	if warn == "" || local.FileExists(path) {
		t.Fatal("scope warning not independent of workspace policy")
	}
	res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "unread.txt", "when": "w", "content": "opaque-after-78"})
	if res.IsError || !strings.HasPrefix(res.Output, warn) {
		t.Fatalf("unread memory write=%+v", res)
	}
	if res := memoryExec(t, s, "write_file", map[string]any{"file_path": "workspace.txt", "content": "bad"}); !res.IsError {
		t.Fatal("memory write widened workspace permission")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != memoryWhenBlock+"opaque-after-78" {
		t.Fatalf("bytes=%q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "workspace.txt")); !os.IsNotExist(err) {
		t.Fatalf("workspace effect=%v", err)
	}
}

// The returned filename must be directly usable by memory_read, even when
// another page at the scope root has the same basename and search pattern.
func TestMemorySearchPathsRoundTrip(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"personal", "project"} {
		t.Run(scope, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}))
			pages := map[string]string{
				"page.md":         "opaque-search-hit root-decoy",
				"sub/page.md":     "opaque-search-hit nested-target",
				"sibling/page.md": "opaque-search-hit sibling-decoy",
			}
			for name, body := range pages {
				memorySeedSearchPath(t, s, scope, name, body+"\n")
			}
			for _, tc := range []struct {
				path string
				want []string
			}{
				{"sub", []string{"sub/page.md"}},
				{"./sub", []string{"sub/page.md"}},
				{"sub/page.md", []string{"sub/page.md"}},
				{"./sub/page.md", []string{"sub/page.md"}},
				{"page.md", []string{"page.md"}},
				{"./page.md", []string{"page.md"}},
				{"", []string{"page.md", "sibling/page.md", "sub/page.md"}},
				{".", []string{"page.md", "sibling/page.md", "sub/page.md"}},
			} {
				t.Run(tc.path, func(t *testing.T) {
					res := memoryExec(t, s, "memory_search", map[string]any{"scope": scope, "pattern": "opaque-search-hit", "path": tc.path, "output_mode": "files_with_matches"})
					if res.IsError {
						t.Fatal(res.Output)
					}
					got := strings.Split(res.Output, "\n")
					if !slices.Equal(got, tc.want) {
						t.Fatalf("search path=%q filenames=%q, want %q", tc.path, got, tc.want)
					}
					for _, name := range got {
						read := memoryExec(t, s, "memory_read", map[string]any{"scope": scope, "file_path": name})
						if read.IsError || !strings.Contains(read.Output, pages[name]) {
							t.Fatalf("reading returned filename %q: %+v", name, read)
						}
					}
				})
			}
		})
	}
}

// These are grep's machine-readable path, line-number and count fields, not
// prose snapshots. Page text deliberately quotes a host path and a grep-like
// prefix so a whole-result string replacement cannot satisfy the test.
func TestMemorySearchPathsAllModes(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))
	quoted := "see " + filepath.Join(s.memory.ScopeRoot(s.memoryDeps(), "personal"), "sub", "page.md")
	body := "opaque-before\nopaque-search-hit " + quoted + "\nopaque-after\n"
	memorySeedSearchPath(t, s, "personal", "sub/page.md", body)
	memorySeedSearchPath(t, s, "personal", "page.md", "opaque-search-hit root-decoy\n")
	for _, path := range []string{"sub", "./sub", "sub/page.md", "./sub/page.md"} {
		for mode, want := range map[string]string{
			"files_with_matches": "sub/page.md",
			"count":              "sub/page.md:1",
			"content":            "sub/page.md-1-opaque-before\nsub/page.md:2:opaque-search-hit " + quoted + "\nsub/page.md-3-opaque-after",
		} {
			t.Run(path+"/"+mode, func(t *testing.T) {
				res := memoryExec(t, s, "memory_search", map[string]any{"scope": "personal", "path": path, "pattern": "opaque-search-hit", "output_mode": mode, "context_lines": 1})
				if res.IsError || res.Output != want {
					t.Fatalf("search=%+v, want %q", res, want)
				}
			})
		}
	}
	for mode, want := range map[string]string{
		"files_with_matches": "page.md",
		"count":              "page.md:1",
		"content":            "page.md:1:opaque-search-hit root-decoy",
	} {
		res := memoryExec(t, s, "memory_search", map[string]any{"scope": "personal", "path": "./page.md", "pattern": "opaque-search-hit", "output_mode": mode})
		if res.IsError || res.Output != want {
			t.Fatalf("root file %s search=%+v, want %q", mode, res, want)
		}
	}
}

func TestMemorySearchPathsPreserveSelectionAndLimits(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))
	memorySeedSearchPath(t, s, "personal", "sub/page.md", "opaque-hit\npadding\npadding\npadding\nopaque-hit\n")
	memorySeedSearchPath(t, s, "personal", "sub/other.txt", "opaque-hit\n")
	memorySeedSearchPath(t, s, "personal", "page.md", "opaque-hit root-decoy\n")
	args := map[string]any{"scope": "personal", "path": "sub", "pattern": "opaque-hit", "glob_filter": "*.md", "context_lines": 1}
	full := memoryExec(t, s, "memory_search", args)
	want := "sub/page.md:1:opaque-hit\nsub/page.md-2-padding\n--\nsub/page.md-4-padding\nsub/page.md:5:opaque-hit"
	if full.IsError || full.Output != want {
		t.Fatalf("filtered context search=%+v, want %q", full, want)
	}
	args["max_results"] = 2
	limited := memoryExec(t, s, "memory_search", args)
	rows, note, separated := strings.Cut(limited.Output, "\n\n")
	if limited.IsError || rows != strings.Join(strings.Split(full.Output, "\n")[:2], "\n") || !separated || note == "" {
		t.Fatalf("limited search=%+v", limited)
	}
}

// A file above the 16 MiB directory read cap takes a separate streaming
// renderer. Its filenames must follow the same memory-only contract.
func TestMemorySearchPathsStreamedFile(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))
	padding := strings.Repeat("padding ", 512) + "\n"
	body := "opaque-before\nopaque-stream-hit\nopaque-after\n" + strings.Repeat(padding, (17<<20)/len(padding))
	memorySeedSearchPath(t, s, "personal", "sub/large.txt", body)
	for mode, want := range map[string]string{
		"files_with_matches": "sub/large.txt",
		"count":              "sub/large.txt:1",
		"content":            "sub/large.txt-1-opaque-before\nsub/large.txt:2:opaque-stream-hit\nsub/large.txt-3-opaque-after",
	} {
		t.Run(mode, func(t *testing.T) {
			res := memoryExec(t, s, "memory_search", map[string]any{"scope": "personal", "path": "./sub/large.txt", "pattern": "opaque-stream-hit", "output_mode": mode, "context_lines": 1})
			if res.IsError || res.Output != want {
				t.Fatalf("streamed search=%+v, want %q", res, want)
			}
		})
	}
}

func memorySeedSearchPath(t *testing.T, s *Session, scope, name, body string) {
	t.Helper()
	memoryEvalWrite(t, filepath.Join(s.memory.ScopeRoot(s.memoryDeps(), scope), name), body)
}
