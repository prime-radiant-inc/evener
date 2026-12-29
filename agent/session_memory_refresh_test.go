package agent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/memoryview"
	"primeradiant.com/evener/agent/memorypages"
	"primeradiant.com/evener/agent/schema"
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

// Another session's page write during a turn reaches no later model call of
// that turn.
func TestMemoryRefreshSkipsLaterRoundsOfATurn(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "a.md", "opaque-round-1")
	var first int
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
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
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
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
	for range 12 {
		s.appendTurnWithTranscriptMessage(schema.TurnUserInput, llm.User("opaque-old"), llm.User("opaque-old"))
	}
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

// A first scope with no pages projects nothing and leaves the session without
// a baseline, so a page another session adds later arrives as the full index
// at the next turn.
func TestMemoryRefreshNoPagesThenAPageDeliversFullIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 0 {
				t.Fatalf("a scope with no pages produced %d memory contexts, want 0", got)
			}
			return agenttest.FinalResponse("first")
		},
		func(req llm.Request) llm.Response {
			state, body, _ := memoryRequestIndex(t, req, "personal")
			if want := memoryExpectedIndex(t, root, "memory"); state != "current" || body != want || !strings.Contains(body, "opaque-later-1") {
				t.Fatalf("personal index state=%s body=%q, want current %q", state, body, want)
			}
			return agenttest.FinalResponse("second")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	memorySeedPage(t, root, "memory", "fact.md", "opaque-later-1")
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
}

// With no pages at start, the session's own memory_write of a page becomes
// its baseline: neither the next round nor the next turn echoes it back.
func TestMemoryRefreshIgnoresOwnPageWriteWithoutPages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const when = "opaque-own-page-1"
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_write", map[string]any{"scope": "personal", "file_path": "fact.md", "when": when, "content": ""})
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 0 {
				t.Fatalf("round after the write carries %d memory contexts, want 0", got)
			}
			return agenttest.FinalResponse("written")
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 0 {
				t.Fatalf("next turn carries %d memory contexts, want 0", got)
			}
			return agenttest.FinalResponse("next")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "write", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProcessInput(context.Background(), "next", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "memory", "fact.md")); err != nil || string(got) != "---\nwhen: "+when+"\n"+memoryOwnStamps(s)+"---\n\n" {
		t.Fatalf("page=%q err=%v, want the write applied", got, err)
	}
}

// The session's own memory_delete of its only page is not echoed back as a
// missing index at the next turn.
func TestMemoryRefreshIgnoresOwnPageDelete(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-doomed-1")
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "fact.md"})
		},
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_delete", map[string]any{"scope": "personal", "file_path": "fact.md"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("deleted") },
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("next turn carries %d memory contexts, want only the first full index", got)
			}
			return agenttest.FinalResponse("next")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "delete", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("page still present after delete: %v", err)
	}
	if _, err := s.ProcessInput(context.Background(), "next", nil); err != nil {
		t.Fatal(err)
	}
}

// A file whose name holds a newline, put there outside the tools, is one
// index line, and the session's own memory_delete of it is not echoed back
// at the next turn.
func TestMemoryRefreshIgnoresOwnDeleteOfAControlCharacterPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-kept-1")
	path := memorySeedPage(t, root, "memory", "bad\nname.md", "opaque-doomed-2")
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(req llm.Request) llm.Response {
			if _, index, _ := memoryRequestIndex(t, req, "personal"); strings.Count(index, "\n") != 2 {
				t.Fatalf("index %q is not one line per page", index)
			}
			return memoryCallResponse("memory_delete", map[string]any{"scope": "personal", "file_path": "bad\nname.md"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("deleted") },
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("next turn carries %d memory contexts, want only the first full index", got)
			}
			return agenttest.FinalResponse("next")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "delete", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("file still present after delete: %v", err)
	}
	if _, err := s.ProcessInput(context.Background(), "next", nil); err != nil {
		t.Fatal(err)
	}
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
	}, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))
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
	for range 12 {
		s.appendTurnWithTranscriptMessage(schema.TurnUserInput, llm.User("opaque-old"), llm.User("opaque-old"))
	}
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
func memorySeedManyPages(t *testing.T, root, dir string, count int, updated string) []memorypages.Page {
	t.Helper()
	for i := range count {
		memorySeedPage(t, root, dir, fmt.Sprintf("p%03d.md", i), fmt.Sprintf("opaque-filler-%03d-%s", i, strings.Repeat("x", 40)), memorySeedUpdated(updated))
	}
	return memoryListedPages(t, root, dir)
}

// The baseline holds the whole rendered index, past the projection budget, so
// a page moving past the budget is never a change.
func TestMemoryRefreshBaselineIsTheFullRenderedIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pages := memorySeedManyPages(t, root, "memory", 200, "2026-10-01")
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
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
	// TRIPWIRE: the fixture settles on its own channels; only a genuine hang
	// reaches these bounds (see stalledRefreshTripwire).
	awaitWithin(t, stalledRefreshTripwire, "the stalled personal index read reaching the boundary's I/O seam", func() { <-r.started })
	// The 250ms is a literal, not memoryBoundaryBudget: the fixture advances
	// exactly the production budget, so raising that budget leaves the boundary
	// waiting on the parked read and the bound below is where the break shows.
	r.clk.Advance(250 * time.Millisecond)
	awaitWithin(t, stalledRefreshTripwire, "the turn-start memory boundary returning over the stalled personal index read (memoryBoundaryBudget no longer expires)", func() { <-done })
	r.s.memoryMu.Lock()
	defer r.s.memoryMu.Unlock()
	flight, _ := r.s.memoryView.Flight("personal")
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
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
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

// A boundary delivers every scope's news in one memory-context message: when
// another session changes both scopes' indexes, the next turn carries one new
// message with both change sections.
func TestMemoryRefreshDeliversEveryScopeInOneMessage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "kept.md", "opaque-personal-kept")
	memorySeedPage(t, root, "projects/fixture-project/memory", "kept.md", "opaque-project-kept")
	var latest string
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root, MemoryProjectID: "fixture-project"}), withSteps(
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("first turn carries %d memory contexts, want both indexes in one", got)
			}
			return agenttest.FinalResponse("first")
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 2 {
				t.Fatalf("turn after both changes carries %d memory contexts, want 2", got)
			}
			latest = latestMemoryContextMessage(req)
			return agenttest.FinalResponse("second")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	memorySeedPage(t, root, "memory", "added.md", "opaque-personal-added")
	memorySeedPage(t, root, "projects/fixture-project/memory", "added.md", "opaque-project-added")
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	for scope, want := range map[string]string{"personal": "opaque-personal-added", "project": "opaque-project-added"} {
		sections, _ := memoryScopeSections(latest, scope)
		if len(sections) != 1 || sections[0].Kind != apptranscript.MemoryContextChanges || !strings.Contains(sections[0].Text, want) {
			t.Fatalf("%s sections=%+v, want one change section naming %s", scope, sections, want)
		}
	}
}

// A change too large to list is summarized: the delta stays near its cap and
// carries none of the changed lines.
func TestMemoryRefreshCapsLargeIndexDelta(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-small-1")
	var delta string
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response { return agenttest.FinalResponse("first") },
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 2 {
				t.Fatalf("turn after the change carries %d memory contexts, want 2", got)
			}
			delta = latestMemoryContext(req, "personal")
			return agenttest.FinalResponse("second")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		memorySeedPage(t, root, "memory", fmt.Sprintf("bulk-%03d.md", i), fmt.Sprintf("opaque-bulk-line-%03d-%s", i, strings.Repeat("x", 20)))
	}
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	if delta == "" || len(delta) > memoryview.DeltaCap || strings.Contains(delta, "opaque-bulk-line-") {
		t.Fatalf("large delta len=%d lists its lines or is missing: %q", len(delta), delta)
	}
}

// Change blocks compare the whole rendered index: a page added outside the
// projected window and a description change each deliver a block, while a
// page that merely moved past the budget delivers nothing about itself.
func TestMemoryRefreshIndexDeltaComparesTheFullIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedManyPages(t, root, "memory", 200, "2026-01-01")
	var deltas []string
	var firstTruncated bool
	deltaTurn := func(want int) func(llm.Request) llm.Response {
		return func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != want {
				t.Fatalf("turn carries %d memory contexts, want %d", got, want)
			}
			if len(deltas) == 0 {
				_, _, firstTruncated = memoryRequestIndex(t, req, "personal")
			}
			deltas = append(deltas, latestMemoryContext(req, "personal"))
			return agenttest.FinalResponse("observed")
		}
	}
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		deltaTurn(1), deltaTurn(2), deltaTurn(3), deltaTurn(4),
	))
	turn := func() {
		t.Helper()
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
	turn()
	if !firstTruncated {
		t.Fatal("fixture index fits the projection; it must outgrow it")
	}
	// The oldest page sorts last, outside the projected window.
	memorySeedPage(t, root, "memory", "old.md", "opaque-old-page", memorySeedUpdated("2025-01-01"))
	turn()
	// p000 is the newest page: stamps tie, and ties sort by path.
	memorySeedPage(t, root, "memory", "p000.md", "opaque-head-2", memorySeedUpdated("2026-01-01"))
	turn()
	// A new newest page pushes the last shown page past the budget.
	memorySeedPage(t, root, "memory", "new.md", "opaque-new-page", memorySeedUpdated("2026-06-01"))
	turn()
	if !strings.Contains(deltas[1], `added "- [old.md](old.md) — opaque-old-page`) || strings.Contains(deltas[1], `removed "`) {
		t.Fatalf("a page outside the window should arrive as one added line: %q", deltas[1])
	}
	if strings.Contains(deltas[2], `removed "`) || !strings.Contains(deltas[2], `added "- [p000.md](p000.md) — opaque-head-2`) {
		t.Fatalf("a description change should arrive as its new line only: %q", deltas[2])
	}
	if !strings.Contains(deltas[3], "opaque-new-page") || strings.Count(deltas[3], `added "`) != 1 {
		t.Fatalf("a page pushed past the budget should not appear as a change: %q", deltas[3])
	}
}

// A page's when line is its index line: changing it delivers the new line,
// and changing the description of a page that has one changes no line.
func TestMemoryRefreshIndexDeltaFollowsTheWhenLine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "a.md", "opaque-when-page", memorySeedWhen("opaque-when-1"))
	var deltas []string
	deltaTurn := func(want int) func(llm.Request) llm.Response {
		return func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != want {
				t.Fatalf("turn carries %d memory contexts, want %d", got, want)
			}
			deltas = append(deltas, latestMemoryContext(req, "personal"))
			return agenttest.FinalResponse("observed")
		}
	}
	// The third turn adds no memory context: the index did not change.
	unchangedTurn := deltaTurn(2)
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(deltaTurn(1), deltaTurn(2), unchangedTurn))
	turn := func() {
		t.Helper()
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
	turn()
	memorySeedPage(t, root, "memory", "a.md", "opaque-when-page", memorySeedWhen("opaque-when-2"))
	turn()
	if !strings.Contains(deltas[1], `added "- [a.md](a.md) — opaque-when-2`) || strings.Contains(deltas[1], "opaque-when-1") || strings.Contains(deltas[1], "opaque-when-page") {
		t.Fatalf("a changed when should arrive as its new line: %q", deltas[1])
	}
	memorySeedPage(t, root, "memory", "a.md", "opaque-when-page-edited", memorySeedWhen("opaque-when-2"))
	turn()
	if deltas[2] != deltas[1] {
		t.Fatalf("a changed description under a when changed the index: %q", deltas[2])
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

func writeMemoryPage(t *testing.T, root, name, body string) string {
	t.Helper()
	path := filepath.Join(root, "memory", name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A page the session read and another session then changed gets a notice at
// the next turn, naming the page but never carrying its contents. A page the
// session never read is never mentioned, a page another session removed is not
// reported, and an unchanged turn after a notice carries nothing.
func TestMemoryRefreshNoticesChangedReadPages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
	page := writeMemoryPage(t, root, "opaque-read-page.md", describedMemoryPage("opaque-page-body-1\n"))
	writeMemoryPage(t, root, "opaque-unread-page.md", describedMemoryPage("opaque-unread-body-1\n"))
	var notices []string
	noticeTurn := func(want int) func(llm.Request) llm.Response {
		return func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != want {
				t.Fatalf("turn carries %d memory contexts, want %d", got, want)
			}
			notices = append(notices, latestMemoryContext(req, "personal"))
			return agenttest.FinalResponse("observed")
		}
	}
	// Removing the read page also removes its index line: neither the page nor
	// the line is reported, so the removal turn and the one after add nothing.
	changedTurn, removedTurn, unchangedTurn := noticeTurn(2), noticeTurn(2), noticeTurn(2)
	var restoredSections []apptranscript.MemoryContextSection
	restoredTurn := func(req llm.Request) llm.Response {
		if got := memoryContextMessages(req); got != 3 {
			t.Fatalf("turn after the page returns carries %d memory contexts, want 3", got)
		}
		restoredSections, _ = memoryScopeSections(latestMemoryContextMessage(req), "personal")
		return agenttest.FinalResponse("observed")
	}
	afterRestoreTurn := noticeTurn(3)
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "opaque-read-page.md"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("read") },
		changedTurn, removedTurn, unchangedTurn, restoredTurn, afterRestoreTurn,
	))
	turn := func() {
		t.Helper()
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
	turn()
	writeMemoryPage(t, root, "opaque-read-page.md", describedMemoryPage("opaque-page-body-2\n"))
	writeMemoryPage(t, root, "opaque-unread-page.md", describedMemoryPage("opaque-unread-body-2\n"))
	turn()
	if err := os.Remove(page); err != nil {
		t.Fatal(err)
	}
	turn()
	turn()
	// The removal advanced the page's record, so restoring the exact
	// pre-deletion contents is a change, and the turn after it adds nothing.
	writeMemoryPage(t, root, "opaque-read-page.md", describedMemoryPage("opaque-page-body-2\n"))
	turn()
	turn()
	if !slices.ContainsFunc(restoredSections, func(section apptranscript.MemoryContextSection) bool {
		return section.Kind == apptranscript.MemoryContextPages && strings.Contains(section.Text, "opaque-read-page.md")
	}) {
		t.Fatalf("restored page not reported as changed: %+v", restoredSections)
	}
	if !strings.Contains(notices[0], "opaque-read-page.md") {
		t.Fatalf("notice does not name the read page: %q", notices[0])
	}
	for i, notice := range notices {
		if strings.Contains(notice, "opaque-unread-page.md") || strings.Contains(notice, "opaque-page-body") || strings.Contains(notice, "opaque-unread-body") {
			t.Fatalf("notice %d names an unread page or carries page contents: %q", i, notice)
		}
	}
}

// A page the session read and then edited itself is its own baseline: the
// next turn carries no notice for it.
func TestMemoryRefreshIgnoresOwnPageEdit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
	page := writeMemoryPage(t, root, "opaque-own-page.md", "opaque-own-body-1\n")
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "opaque-own-page.md"})
		},
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_edit", map[string]any{"scope": "personal", "file_path": "opaque-own-page.md", "edits": []any{map[string]any{"old_string": "opaque-own-body-1", "new_string": "opaque-own-body-2"}}})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("edited") },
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
	if got, err := os.ReadFile(page); err != nil || string(got) != "---\n"+memoryOwnStamps(s)+"---\nopaque-own-body-2\n" {
		t.Fatalf("page=%q err=%v, want the edit applied", got, err)
	}
	if _, err := s.ProcessInput(context.Background(), "next", nil); err != nil {
		t.Fatal(err)
	}
}

// Two sessions share a memory root. After B changes the first line of a
// two-line target, A's stale edit still shows the actual lines and their first
// difference, and A can merge them without another read.
func TestMemoryEditShowsInterveningText(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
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

// A stalled read delivers no page notice; the next completed read notices a
// changed page the session read, once.
func TestMemoryRefreshStalledReadDefersPageNotice(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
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
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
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
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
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
	if got := len(r.s.memoryReadPagesFor("personal")); got != memoryview.ReadPageLimit {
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
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
	writeMemoryPage(t, root, "opaque-kept-page.md", describedMemoryPage("opaque-kept-body-1\n"))
	s := newScriptedSummaryCompactSession(t, "memory-page-summary", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nopaque-page-fold")}
	}, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))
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
	for range 12 {
		s.appendTurnWithTranscriptMessage(schema.TurnUserInput, llm.User("opaque-old"), llm.User("opaque-old"))
	}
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

// A resumed session starts with no page records: a page read only before the
// resume gets no notice after it.
func TestMemoryRefreshPageRecordsDoNotSurviveResume(t *testing.T) {
	t.Parallel()
	root, history, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
	writeMemoryPage(t, root, "opaque-forgotten-page.md", "opaque-forgotten-body-1\n")
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: history, MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "opaque-forgotten-page.md"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("read") },
	))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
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
	writeMemoryPage(t, root, "opaque-forgotten-page.md", "opaque-forgotten-body-2\n")
	var sections []apptranscript.MemoryContextSection
	r.client.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		for _, msg := range req.Messages {
			scoped, _ := memoryScopeSections(msg.Text(), "personal")
			sections = append(sections, scoped...)
		}
		return agenttest.FinalResponse("resumed")
	}))
	if _, err := r.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	for _, section := range sections {
		// The index itself lists the page; only a notice would name it outside one.
		if section.Kind != apptranscript.MemoryContextIndex && strings.Contains(section.Text, "opaque-forgotten-page.md") {
			t.Fatalf("resumed session noticed a page read only before the resume: %q", section.Text)
		}
	}
}

// A page whose record read fails, before any page is tracked, is simply left
// untracked: the session neither panics nor starts tracking it.
func TestMemoryRefreshUnreadablePageStaysUntracked(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))
	s.memoryMu.Lock()
	s.memoryView.RecordContent("personal", "opaque-unreadable.md", nil, os.ErrPermission, true)
	s.memoryMu.Unlock()
	if got := s.memoryReadPagesFor("personal"); len(got) != 0 {
		t.Fatalf("tracked %v, want nothing", got)
	}
}

// Once Close has begun, a page notice is not appended, like every other
// memory-context append.
func TestMemoryRefreshPageNoticeNotAppendedAfterClose(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
	writeMemoryPage(t, root, "opaque-closing-page.md", "opaque-closing-body-1\n")
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))
	if res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "opaque-closing-page.md"}); res.IsError {
		t.Fatal(res.Output)
	}
	before := memoryContextCount(s)
	s.Close()
	s.appendMemoryContext([]memoryContextSection{s.memoryPageChangesSection("personal", map[string]memoryview.PageRecord{"opaque-closing-page.md": {Absent: true}})})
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
	memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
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
			memorySeedManyPages(t, root, "memory", tc.pages, "2026-10-01")
			var text, state string
			var truncated bool
			s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(func(req llm.Request) llm.Response {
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

// The size note never reports a long page as no bigger than the limit: sizes
// round up to the next KB.
func TestMemoryPageSizeNoteRoundsUp(t *testing.T) {
	t.Parallel()
	for size, want := range map[int]string{memoryPageSizeLimit + 1: "(5 KB)", 5 * 1024: "(5 KB)", 5*1024 + 1: "(6 KB)"} {
		for _, withSkill := range []bool{true, false} {
			if note := memoryPageSizeNote(size, withSkill); !strings.Contains(note, want) {
				t.Errorf("memoryPageSizeNote(%d, %t) = %q, want %s", size, withSkill, note, want)
			}
		}
	}
}

// memory_read of a page longer than 4096 bytes ends with the size note the
// session builds for it; a shorter page and the index never get one. The note
// points at the gardening-memory skill only while the session can use it.
func TestMemoryReadNotesALongPage(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("opaque-long-page-line\n", 230) // 5060 bytes
	for _, tc := range []struct {
		name      string
		file      string
		body      string
		withSkill bool
		noted     bool
	}{
		{"long-page", "opaque-long.md", long, true, true},
		{"long-page-without-skills", "opaque-long.md", long, false, true},
		{"short-page", "opaque-short.md", "opaque-short-page\n", true, false},
		// The index never gets a page's size note. memory_read does not
		// render the index yet, so this reads a raw root MEMORY.md.
		{"long-index", "MEMORY.md", long, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			memorySeedPage(t, root, "memory", "fact.md", "opaque-index-1")
			writeMemoryPage(t, root, tc.file, tc.body)
			s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}))
			if !tc.withSkill {
				s.reg.Remove("use_skill")
			}
			res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": tc.file})
			if res.IsError {
				t.Fatal(res.Output)
			}
			out := res.Output
			note := memoryPageSizeNote(len(tc.body), tc.withSkill)
			if strings.HasSuffix(out, note) != tc.noted {
				t.Fatalf("result ends with the size note=%t, want %t: %.300s", !tc.noted, tc.noted, out[max(0, len(out)-300):])
			}
			if tc.noted && strings.Contains(note, "gardening-memory") != tc.withSkill {
				t.Fatalf("note names gardening-memory=%t, want %t: %q", !tc.withSkill, tc.withSkill, note)
			}
		})
	}
}

// The first projection of a scope that still has a hand-written MEMORY.md
// migrates it: its descriptions move into the pages and the projection is
// the generated index.
func TestMemoryProjectionMigratesAHandWrittenIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scope := filepath.Join(root, "memory")
	if err := os.MkdirAll(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	writeMemoryPage(t, root, "MEMORY.md", "- [Cents](cents.md) — opaque-migrated-description\n")
	writeMemoryPage(t, root, "cents.md", "# Cents\n")
	var text string
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(func(req llm.Request) llm.Response {
		text = latestMemoryContextMessage(req)
		return agenttest.FinalResponse("observed")
	}))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	display, ok := memoryIndexSectionOf(text, "personal")
	if !ok || !strings.Contains(display.Content, "- [cents.md](cents.md) — opaque-migrated-description") {
		t.Fatalf("projection=%+v ok=%t", display, ok)
	}
	if _, err := os.Stat(filepath.Join(scope, memorypages.LegacyIndexBackup)); err != nil {
		t.Fatal(err)
	}
}

// A migration that fails does not block the turn, and the failure is logged at
// warning level so it is not silent.
func TestMemoryProjectionLogsAFailedMigration(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not bind root")
	}
	root := t.TempDir()
	scope := filepath.Join(root, "memory")
	if err := os.MkdirAll(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	writeMemoryPage(t, root, "MEMORY.md", "- [Cents](cents.md) — opaque-migrated-description\n")
	writeMemoryPage(t, root, "cents.md", "# Cents\n")
	if err := os.Chmod(scope, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(scope, 0o700) })

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(func(llm.Request) llm.Response {
		return agenttest.FinalResponse("observed")
	}))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `"level":"WARN"`) {
		t.Fatalf("no warning logged for the failed migration: %q", logs.String())
	}
}

// A page another session deletes is not reported; a description change
// arrives as the new line only; the tag header never appears in a change
// section.
func TestMemoryRefreshDeltaListsPageLinesOnly(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "kept.md", "opaque-kept")
	gone := memorySeedPage(t, root, "memory", "gone.md", "opaque-gone")
	memorySeedPage(t, root, "memory", "changed.md", "opaque-before")
	var delta string
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response { return agenttest.FinalResponse("first") },
		func(req llm.Request) llm.Response {
			delta = latestMemoryContext(req, "personal")
			return agenttest.FinalResponse("second")
		},
	))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	memorySeedPage(t, root, "memory", "changed.md", "opaque-after", memorySeedTags("newtag"))
	if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	if want := `added "- [changed.md](changed.md) — opaque-after [newtag]`; !strings.Contains(delta, want) {
		t.Fatalf("delta lacks %q: %s", want, delta)
	}
	if strings.Contains(delta, "opaque-kept") || strings.Contains(delta, "Tags:") || strings.Contains(delta, "opaque-gone") || strings.Contains(delta, "opaque-before") {
		t.Fatalf("delta lists an unchanged line or the header: %s", delta)
	}
}

// The session's own write of any page becomes its baseline: the next turn
// carries no change section for it.
func TestMemoryRefreshIgnoresOwnPageWriteOfAnyPage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "kept.md", "opaque-kept")
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_write", map[string]any{"scope": "personal", "file_path": "new.md", "when": "opaque-own-page", "content": ""})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("wrote") },
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("next turn carries %d memory contexts, want only the first projection", got)
			}
			return agenttest.FinalResponse("next")
		},
	))
	for range 2 {
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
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

// The session's own page write patches its baseline with that page's line
// only: pages another session added or deleted since the last boundary still
// reach the next turn as change lines, and the own page is not echoed.
func TestMemoryRefreshOwnPageWriteKeepsOtherSessionsChanges(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "kept.md", "opaque-kept")
	gone := memorySeedPage(t, root, "memory", "gone.md", "opaque-gone")
	var delta string
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response { return agenttest.FinalResponse("first") },
		func(llm.Request) llm.Response {
			// Another session changes the scope after this turn's boundary.
			memorySeedPage(t, root, "memory", "other.md", "opaque-other")
			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
			return memoryCallResponse("memory_write", map[string]any{"scope": "personal", "file_path": "mine.md", "when": "opaque-mine", "content": ""})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("wrote") },
		func(req llm.Request) llm.Response {
			delta = latestMemoryContext(req, "personal")
			return agenttest.FinalResponse("next")
		},
	))
	for range 3 {
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
	if want := `added "- [other.md](other.md) — opaque-other`; !strings.Contains(delta, want) {
		t.Fatalf("delta lacks %q: %s", want, delta)
	}
	if strings.Contains(delta, "opaque-mine") || strings.Contains(delta, "opaque-kept") || strings.Contains(delta, "opaque-gone") {
		t.Fatalf("delta echoes the own page or an unchanged line: %s", delta)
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
			s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(func(req llm.Request) llm.Response {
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

// On a case-insensitive filesystem a write or delete naming a page in
// another case is still the session's own: the page's listed line is
// patched, so neither the write nor the delete is echoed back.
func TestMemoryRefreshIgnoresOwnPageWriteInAnotherCase(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := memorySeedPage(t, root, "memory", "fact.md", "opaque-cased-1")
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "FACT.md")); err != nil {
		t.Skip("the filesystem is case-sensitive")
	}
	nextTurn := func(after string) func(llm.Request) llm.Response {
		return func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("turn after the %s carries %d memory contexts, want only the first full index", after, got)
			}
			return agenttest.FinalResponse("next")
		}
	}
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "Fact.md"})
		},
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_write", map[string]any{"scope": "personal", "file_path": "Fact.md", "when": "opaque-cased-2", "content": ""})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("wrote") },
		nextTurn("write"),
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_delete", map[string]any{"scope": "personal", "file_path": "Fact.md"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("deleted") },
		nextTurn("delete"),
	))
	for _, input := range []string{"write", "next", "delete", "next"} {
		if _, err := s.ProcessInput(context.Background(), input, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// A page whose path holds a Markdown link is still matched by its own path
// when the session rewrites it, so the rewrite replaces its line and is not
// echoed back.
func TestMemoryRefreshIgnoresOwnRewriteOfPageNamedWithALink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "kept.md", "opaque-kept")
	write := func(description string) func(llm.Request) llm.Response {
		return func(llm.Request) llm.Response {
			return memoryCallResponse("memory_write", map[string]any{"scope": "personal", "file_path": "Use [Cents](money.md) ) — here.md", "when": description, "content": "# Cents\n"})
		}
	}
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		write("opaque-linked-1"),
		func(llm.Request) llm.Response { return agenttest.FinalResponse("wrote") },
		write("opaque-linked-2"),
		func(llm.Request) llm.Response { return agenttest.FinalResponse("rewrote") },
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("turn after the rewrites carries %d memory contexts, want only the first full index", got)
			}
			return agenttest.FinalResponse("next")
		},
	))
	for range 3 {
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
}

// On a case-insensitive filesystem a page read under one spelling and
// written under another, directories included, is one page: the write
// replaces its listed line and its read record, so the next turn carries
// neither a change section nor a page notice.
func TestMemoryRefreshOwnWriteMatchesPageReadInAnotherCase(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := memorySeedPage(t, root, "memory", "notes/fact.md", "opaque-nested-1")
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "FACT.md")); err != nil {
		t.Skip("the filesystem is case-sensitive")
	}
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_read", map[string]any{"scope": "personal", "file_path": "notes/fact.md"})
		},
		func(llm.Request) llm.Response {
			return memoryCallResponse("memory_write", map[string]any{"scope": "personal", "file_path": "Notes/Fact.md", "when": "opaque-nested-2", "content": ""})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("wrote") },
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("turn after the write carries %d memory contexts, want only the first full index: %s", got, latestMemoryContext(req, "personal"))
			}
			return agenttest.FinalResponse("next")
		},
	))
	for range 2 {
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
}

// A boundary whose only change is a removed page appends nothing, yet the
// baseline advances: a later add reports only the add, and the removed page
// is never reported afterwards.
func TestMemoryRefreshRemovalOnlyBoundaryEmitsNothingThenAddReportsOnlyTheAdd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	memorySeedPage(t, root, "memory", "kept.md", "opaque-kept")
	gone := memorySeedPage(t, root, "memory", "gone.md", "opaque-gone")
	var delta, returned string
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MemoryStateRoot: root}), withSteps(
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("first turn carries %d memory contexts, want the full index", got)
			}
			return agenttest.FinalResponse("first")
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 1 {
				t.Fatalf("removal-only turn carries %d memory contexts, want none new", got)
			}
			return agenttest.FinalResponse("second")
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 2 {
				t.Fatalf("turn after the add carries %d memory contexts, want one new", got)
			}
			delta = latestMemoryContext(req, "personal")
			return agenttest.FinalResponse("third")
		},
		func(req llm.Request) llm.Response {
			if got := memoryContextMessages(req); got != 3 {
				t.Fatalf("turn after the page returns carries %d memory contexts, want one new", got)
			}
			returned = latestMemoryContext(req, "personal")
			return agenttest.FinalResponse("fourth")
		},
	))
	turn := func() {
		t.Helper()
		if _, err := s.ProcessInput(context.Background(), "go", nil); err != nil {
			t.Fatal(err)
		}
	}
	turn()
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	turn()
	memorySeedPage(t, root, "memory", "added.md", "opaque-added")
	turn()
	if !strings.Contains(delta, "opaque-added") || strings.Contains(delta, "opaque-gone") || strings.Contains(delta, "removed") {
		t.Fatalf("delta after the add should name only the add: %q", delta)
	}
	// The removal advanced the baseline, so the page returning is an add.
	memorySeedPage(t, root, "memory", "gone.md", "opaque-gone")
	turn()
	if !strings.Contains(returned, "opaque-gone") || strings.Contains(returned, "opaque-added") {
		t.Fatalf("a returned page should arrive as an added line only: %q", returned)
	}
}
