package memoryview

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/tool"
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

type fakeHost struct {
	root        string
	projectID   string
	sessionID   string
	disabled    bool
	saveEnabled bool
	withSkill   bool
	closing     bool
	realBudget  bool
	now         time.Time
	beforeIO    func(scope, op string) error
	appended    []llm.Message

	mu   sync.Mutex
	read map[string]bool
}

func newFakeHost(t *testing.T, projectID string) *fakeHost {
	t.Helper()
	return &fakeHost{
		root:        t.TempDir(),
		projectID:   projectID,
		sessionID:   "test-session",
		saveEnabled: true,
		withSkill:   true,
		now:         time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC),
		read:        map[string]bool{},
	}
}

func (h *fakeHost) Disabled() bool                   { return h.disabled || h.root == "" }
func (h *fakeHost) StateRoot() string                { return h.root }
func (h *fakeHost) ProjectID() string                { return h.projectID }
func (h *fakeHost) SessionID() string                { return h.sessionID }
func (h *fakeHost) ContextEnabled() bool             { return !h.Disabled() }
func (h *fakeHost) SaveInstructionsEnabled() bool    { return h.saveEnabled }
func (h *fakeHost) GardeningSkillAvailable() bool    { return h.withSkill }
func (h *fakeHost) ProviderToolName(n string) string { return n }
func (h *fakeHost) IsClosing() bool                  { return h.closing }
func (h *fakeHost) SessionDone() <-chan struct{}     { return nil }
func (h *fakeHost) Now() time.Time                   { return h.now }
func (h *fakeHost) NewTimer(d time.Duration) clock.Timer {
	return clock.Real().NewTimer(d)
}
func (h *fakeHost) AppendMemoryContext(msg llm.Message) { h.appended = append(h.appended, msg) }
func (h *fakeHost) BeforeIO(scope, op string) error {
	if h.beforeIO != nil {
		return h.beforeIO(scope, op)
	}
	return nil
}
func (h *fakeHost) RealBudget() bool { return h.realBudget }
func (h *fakeHost) ownStamps() string {
	return "updated: " + h.now.UTC().Format(time.DateOnly) + "\n" + frontmatter.YAMLField("by", h.sessionID)
}
func (h *fakeHost) wasRead(path string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.read[filepath.Clean(path)]
}
func (h *fakeHost) FileToolTracker(_ *execenv.LocalExecutionEnvironment) filetool.Tracker {
	return filetool.Tracker{
		TrackRead: func(path string) {
			h.mu.Lock()
			h.read[filepath.Clean(path)] = true
			h.mu.Unlock()
		},
		TrackChange: func(string, bool) {},
		ReadBeforeWriteWarning: func(path string) string {
			if h.wasRead(path) {
				return ""
			}
			return "WARNING: file was not read first\n"
		},
	}
}

func testSeedFile(t *testing.T, dir, rel, content string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newToolRegistry(t *testing.T, r *Runtime, h *fakeHost) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	if err := RegisterTools(reg, r, h); err != nil {
		t.Fatal(err)
	}
	return reg
}

func execRegistered(t *testing.T, reg *tool.Registry, name string, args map[string]any) (string, error) {
	t.Helper()
	rt := reg.Get(name)
	if rt == nil {
		t.Fatalf("tool %s not registered", name)
	}
	out, err := rt.Exec(context.Background(), nil, args)
	if tr, ok := out.(tool.TextResult); ok {
		return tr.Output, err
	}
	return fmt.Sprint(out), err
}

func TestScopeRelativeTextAndErrors(t *testing.T) {
	t.Parallel()
	root := filepath.Join(string(filepath.Separator)+"state", "memory")
	sep := string(filepath.Separator)
	for in, want := range map[string]string{
		"wrote 3 bytes to " + root + sep + "dir" + sep + "a.md": "wrote 3 bytes to dir" + sep + "a.md",
		"is outside working directory \"" + root + "\"":         "is outside working directory \".\"",
		"scope " + root: "scope .",
		root + sep + "a.md and " + root + sep + "b.md":              "a.md and b.md",
		root + "-2" + sep + "a.md":                                  root + "-2" + sep + "a.md",
		root + "s":                                                  root + "s",
		"x" + root + sep + "page.md":                                "x" + root + sep + "page.md",
		"open " + root + "~archive" + sep + "note.md: no such file": "open " + root + "~archive" + sep + "note.md: no such file",
		root + "+x":                            root + "+x",
		root + ",x":                            root + ",x",
		"open " + root + ": permission denied": "open .: permission denied",
		root + sep + ":page.md":                ":page.md",
		"wrote to " + root + sep + " page.md":  "wrote to  page.md",
		"removed " + root + sep:                "removed .",
		"(" + root + sep + "a.md)":             "(a.md)",
		"no host path here":                    "no host path here",
	} {
		if got := ScopeRelativeText(root, in); got != want {
			t.Errorf("ScopeRelativeText(%q) = %q, want %q", in, got, want)
		}
	}

	h := newFakeHost(t, "fixture-project")
	projRoot := filepath.Join(h.root, "projects", "fixture-project", "memory")
	cause := errors.New("opaque cause")
	exec := ScopeRelativeErrors(h, func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
		return "rg: " + filepath.Join(projRoot, "missing") + ": No such file", fmt.Errorf("searching %q: %w", projRoot, cause)
	})
	out, err := exec(context.Background(), nil, map[string]any{"scope": "project"})
	if out != "rg: missing: No such file" || err == nil || err.Error() != `searching ".": opaque cause` || !errors.Is(err, cause) {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestPageSizeNoteRoundsUp(t *testing.T) {
	t.Parallel()
	for size, want := range map[int]string{PageSizeLimit + 1: "(5 KB)", 5 * 1024: "(5 KB)", 5*1024 + 1: "(6 KB)"} {
		for _, withSkill := range []bool{true, false} {
			note := PageSizeNote(size, withSkill)
			if !strings.Contains(note, want) {
				t.Errorf("PageSizeNote(%d, %t) = %q, want %s", size, withSkill, note, want)
			}
			if strings.Contains(note, "gardening-memory") != withSkill {
				t.Errorf("PageSizeNote(%d, %t) skill link mismatch: %q", size, withSkill, note)
			}
		}
	}
}

func TestWriteAndStampPages(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "fixture-project")
	var r Runtime
	t.Cleanup(r.Close)
	reg := newToolRegistry(t, &r, h)
	scope := r.ScopeRoot(h, "personal")

	// Write from fields, stamp, index line, replace.
	out, err := execRegistered(t, reg, "memory_write", map[string]any{"scope": "personal", "file_path": "cents.md", "when": "When code handles money", "content": "# Money is integer cents\n\nMoney is integer cents.\n"})
	if err != nil || strings.Contains(out, "\n\n") {
		t.Fatalf("write: out=%q err=%v", out, err)
	}
	raw, _ := os.ReadFile(filepath.Join(scope, "cents.md"))
	want := "---\nwhen: When code handles money\n" + h.ownStamps() + "---\n\n# Money is integer cents\n\nMoney is integer cents.\n"
	if string(raw) != want {
		t.Fatalf("got %q\nwant %q", raw, want)
	}
	if page := memorypages.ParsePage("cents.md", raw, time.Time{}); !strings.HasPrefix(memorypages.IndexLine(page), "- [cents.md](cents.md) — When code handles money (updated ") || strings.Contains(page.Description, memorypages.NoDescription) {
		t.Fatalf("unexpected page parse: %+v", page)
	}
	// Replace existing page.
	if _, err := execRegistered(t, reg, "memory_write", map[string]any{"scope": "personal", "file_path": "cents.md", "when": "When w", "content": "# New\n"}); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(scope, "cents.md")); string(raw) != "---\nwhen: When w\n"+h.ownStamps()+"---\n\n# New\n" {
		t.Fatalf("replace got %q", raw)
	}
	// Refused field inputs leave no file.
	if props := tool.DefMemoryWrite().Parameters["properties"].(map[string]any); len(props) != 4 {
		t.Fatalf("DefMemoryWrite properties = %v, want 4 fields", props)
	}
	if req := tool.DefMemoryWrite().Parameters["required"].([]string); len(req) != 4 {
		t.Fatalf("DefMemoryWrite required = %v, want 4 fields", req)
	}
	for _, args := range []map[string]any{
		{"when": "w", "content": "---\ndescription: d\n---\n"},
		{"when": " ", "content": "# T\nfact\n"},
	} {
		args["scope"], args["file_path"] = "personal", "refused.md"
		if _, err := execRegistered(t, reg, "memory_write", args); err == nil {
			t.Fatalf("%v accepted", args)
		}
		if _, err := os.Stat(filepath.Join(scope, "refused.md")); !os.IsNotExist(err) {
			t.Fatalf("refused write left file: %v", err)
		}
	}
	// Non-Markdown and dot paths pass through unstamped.
	for _, rel := range []string{"notes.txt", ".drafts/x.md"} {
		if _, err := execRegistered(t, reg, "memory_write", map[string]any{"scope": "personal", "file_path": rel, "when": "w", "content": "plain"}); err != nil {
			t.Fatal(err)
		}
		if raw, _ := os.ReadFile(filepath.Join(scope, filepath.FromSlash(rel))); string(raw) != "---\nwhen: w\n---\n\nplain" {
			t.Fatalf("%s stamped: %q", rel, raw)
		}
	}
	// Failed edit stamps nothing.
	before, _ := os.ReadFile(filepath.Join(scope, "cents.md"))
	if _, err := execRegistered(t, reg, "memory_edit", map[string]any{"scope": "personal", "file_path": "cents.md", "edits": []any{map[string]any{"old_string": "absent", "new_string": "y"}}}); err == nil {
		t.Fatal("edit of absent string succeeded")
	}
	if after, _ := os.ReadFile(filepath.Join(scope, "cents.md")); string(after) != string(before) {
		t.Fatalf("failed edit changed page: %q", after)
	}
}

func TestIndexAndControlCharPathsRefused(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "")
	var r Runtime
	t.Cleanup(r.Close)
	reg := newToolRegistry(t, &r, h)
	scope := r.ScopeRoot(h, "personal")

	for _, name := range []string{"MEMORY.md", "./MEMORY.md", "memory.md"} {
		for toolName, args := range map[string]map[string]any{
			"memory_write":  {"scope": "personal", "file_path": name, "when": "w", "content": "x"},
			"memory_edit":   {"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "x", "new_string": "y"}}},
			"memory_delete": {"scope": "personal", "file_path": name},
		} {
			if _, err := execRegistered(t, reg, toolName, args); !errors.Is(err, ErrIndexGenerated) {
				t.Fatalf("%s %s: err=%v, want ErrIndexGenerated", toolName, name, err)
			}
		}
	}
	if _, err := execRegistered(t, reg, "memory_write", map[string]any{"scope": "personal", "file_path": "sub/MEMORY.md", "when": "w", "content": "# Nested\n"}); err != nil {
		t.Fatalf("sub/MEMORY.md refused: %v", err)
	}

	for name, searched := range map[string]string{
		"bad\nname.md": `"bad\nname.md"`,
		"dir\r/x.md":   `"dir\r/x.md"`,
		"bell\a.txt":   `"bell\u0007.txt"`,
		"del\x7f.md":   `"del\u007f.md"`,
	} {
		path := testSeedFile(t, scope, name, "x")
		for toolName, args := range map[string]map[string]any{
			"memory_write": {"scope": "personal", "file_path": name, "when": "w", "content": "y"},
			"memory_edit":  {"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "x", "new_string": "y"}}},
		} {
			if _, err := execRegistered(t, reg, toolName, args); !errors.Is(err, ErrPathControlCharacter) {
				t.Fatalf("%s %q: err=%v, want ErrPathControlCharacter", toolName, name, err)
			}
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "x" {
			t.Fatalf("%q changed: %q %v", name, raw, err)
		}
		for mode, want := range map[string]string{"files_with_matches": searched, "content": searched + ":1:x", "count": searched + ":1"} {
			if out, err := execRegistered(t, reg, "memory_search", map[string]any{"scope": "personal", "pattern": "^x$", "output_mode": mode}); err != nil || out != want {
				t.Fatalf("search %s for %q: out=%q err=%v want=%q", mode, name, out, err, want)
			}
		}
		if _, err := execRegistered(t, reg, "memory_delete", map[string]any{"scope": "personal", "file_path": name}); err != nil {
			t.Fatalf("delete %q: %v", name, err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%q still present: %v", name, err)
		}
	}
	if _, err := execRegistered(t, reg, "memory_write", map[string]any{"scope": "personal", "file_path": "tab\there.md", "when": "w", "content": "# Tabbed\n"}); err != nil {
		t.Fatalf("tab refused: %v", err)
	}
}

func TestEditFrontmatterNotesAndRepair(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "")
	var r Runtime
	t.Cleanup(r.Close)
	reg := newToolRegistry(t, &r, h)
	scope := r.ScopeRoot(h, "personal")

	t.Run("missing-when-notes", func(t *testing.T) {
		testSeedFile(t, scope, "described.md", "---\ndescription: has one\n---\n# Described\nold\n")
		testSeedFile(t, scope, "bare.md", "# Bare\nold\n")
		testSeedFile(t, scope, "when.md", "---\nwhen: Writing a commit message\n---\n# When\nold\n")
		for name, wantNote := range map[string]bool{"described.md": true, "bare.md": true, "when.md": false} {
			out, err := execRegistered(t, reg, "memory_edit", map[string]any{"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "old", "new_string": "new"}}})
			if err != nil || strings.HasSuffix(out, MissingWhenNote) != wantNote {
				t.Fatalf("%s: out=%q err=%v wantNote=%t", name, out, err, wantNote)
			}
		}
		// Removing when: via edit triggers the missing-when note.
		out, err := execRegistered(t, reg, "memory_edit", map[string]any{"scope": "personal", "file_path": "when.md", "edits": []any{map[string]any{"old_string": "when: Writing a commit message\n", "new_string": ""}}})
		if err != nil || !strings.HasSuffix(out, MissingWhenNote) {
			t.Fatalf("removed when: out=%q err=%v", out, err)
		}
	})

	t.Run("unreadable-frontmatter-note", func(t *testing.T) {
		for name, block := range map[string]string{
			"flow.md":      "description: Fix: use cents\ntags: [money\n",
			"other-key.md": "description: Fix: use cents\nsummary: Fix: use cents\n",
			"indented.md":  "description: Fix: use cents\n  continued: here\n",
		} {
			testSeedFile(t, scope, name, "---\n"+block+"---\n# Cents\nold\n")
			out, err := execRegistered(t, reg, "memory_edit", map[string]any{"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "old", "new_string": "new"}}})
			if err != nil || !strings.HasSuffix(out, UnreadableFrontmatterNote) {
				t.Fatalf("%s: out=%q err=%v", name, out, err)
			}
			if raw, _ := os.ReadFile(filepath.Join(scope, name)); string(raw) != "---\n"+block+h.ownStamps()+"---\n# Cents\nnew\n" {
				t.Fatalf("%s: frontmatter changed: %q", name, raw)
			}
		}
	})

	t.Run("repairs-unquoted-colons", func(t *testing.T) {
		for name, tc := range map[string]struct{ block, want string }{
			"inner-colon.md": {"description: like `shop: add Count`\nwhen: w\n", "description: 'like `shop: add Count`'\nwhen: w\n"},
			"trailing.md":    {"description: Fix:\nwhen: w\n", "description: 'Fix:'\nwhen: w\n"},
			"colon-tab.md":   {"description: a:\tb\nwhen: w\n", "description: \"a:\\tb\"\nwhen: w\n"},
			"spaced-key.md":  {"description : a: b\nwhen: w\n", "description: 'a: b'\nwhen: w\n"},
			"quoted-key.md":  {"description: d\n\"evidence\": a: b\nwhen: w\n", "description: d\nevidence: 'a: b'\nwhen: w\n"},
			"indicator.md":   {"description: d\nevidence: `a.go`: line 3\nwhen: w\n", "description: d\nevidence: '`a.go`: line 3'\nwhen: w\n"},
			"both.md": {
				"description: Fix: use cents\ntags: [money]\nevidence: file: price.go\nwhen: w\n",
				"description: 'Fix: use cents'\ntags: [money]\nevidence: 'file: price.go'\nwhen: w\n",
			},
			"when.md":        {"description: d\nwhen: Running `make: test`\n", "description: d\nwhen: 'Running `make: test`'\n"},
			"quoted-kept.md": {"evidence: \"file: a.go\"\ndescription: a: b\nwhen: w\n", "evidence: \"file: a.go\"\ndescription: 'a: b'\nwhen: w\n"},
		} {
			testSeedFile(t, scope, name, "---\n"+tc.block+"---\n# Page\nold\n")
			out, err := execRegistered(t, reg, "memory_edit", map[string]any{"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "old", "new_string": "new"}}})
			if err != nil || strings.Contains(out, "\n\n") {
				t.Fatalf("%s: out=%q err=%v", name, out, err)
			}
			if raw, _ := os.ReadFile(filepath.Join(scope, name)); string(raw) != "---\n"+tc.want+h.ownStamps()+"---\n# Page\nnew\n" {
				t.Fatalf("%s: got %q", name, raw)
			}
		}
	})

	t.Run("unextendable-and-crlf", func(t *testing.T) {
		for name, body := range map[string]string{
			"flow-closed.md": "---\n{description: Flow page, when: w}\n---\n# Flow\n",
			"ended.md":       "---\ndescription: Ended page\nwhen: w\n...\n---\n# Ended\n",
		} {
			testSeedFile(t, scope, name, body)
			out, err := execRegistered(t, reg, "memory_edit", map[string]any{"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "#", "new_string": "##"}}})
			if err != nil || strings.Contains(out, "\n\n") {
				t.Fatalf("%s: out=%q err=%v", name, out, err)
			}
			if raw, err := os.ReadFile(filepath.Join(scope, name)); err != nil || string(raw) != strings.Replace(body, "#", "##", 1) {
				t.Fatalf("%s: got %q %v", name, raw, err)
			}
		}
		testSeedFile(t, scope, "crlf.md", "---\r\ndescription: Rule 7: whole numbers\r\n---\r\n# Rule\r\nold body\r\n")
		out, err := execRegistered(t, reg, "memory_edit", map[string]any{"scope": "personal", "file_path": "crlf.md", "edits": []any{map[string]any{"old_string": "old body", "new_string": "new body"}}})
		if err != nil || strings.Contains(out, "no description") || strings.Contains(out, "not valid YAML") {
			t.Fatalf("crlf: out=%q err=%v", out, err)
		}
		want := "---\ndescription: 'Rule 7: whole numbers'\n" + h.ownStamps() + "---\n# Rule\nnew body\n"
		if raw, _ := os.ReadFile(filepath.Join(scope, "crlf.md")); string(raw) != want {
			t.Fatalf("crlf got %q\nwant %q", raw, want)
		}
	})
}

func TestReadRendersIndexAndLongPageNote(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "")
	var r Runtime
	t.Cleanup(r.Close)
	reg := newToolRegistry(t, &r, h)
	scope := r.ScopeRoot(h, "personal")

	if out, err := execRegistered(t, reg, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md"}); err != nil || out != "This scope has no pages yet." {
		t.Fatalf("empty index: out=%q err=%v", out, err)
	}
	for i := range 300 {
		testSeedFile(t, scope, "p/"+string(rune('a'+i%26))+strings.Repeat("x", i/26)+".md", "---\ndescription: opaque page\ntags: [t]\nupdated: 2026-10-01\n---\n")
	}
	out, err := execRegistered(t, reg, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md"})
	if err != nil || !strings.HasPrefix(out, "1\tTags: t (300)\n") || strings.Count(out, "\n") != 301 {
		t.Fatalf("full index: %d lines err=%v", strings.Count(out, "\n"), err)
	}
	sliced, err := execRegistered(t, reg, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md", "offset": float64(1), "limit": float64(40)})
	if err != nil {
		t.Fatal(err)
	}
	body, footer, ok := strings.Cut(sliced, "\n\n")
	if !ok || strings.Count(body, "\n") != 39 || !strings.Contains(footer, "offset=41") || !strings.Contains(footer, "301") {
		t.Fatalf("sliced footer mismatch: %q", sliced)
	}
	paged, err := execRegistered(t, reg, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md", "offset": float64(300), "limit": float64(5)})
	if err != nil || !strings.HasPrefix(paged, "300\t- [") || strings.Count(paged, "\n") != 2 {
		t.Fatalf("paged: out=%q err=%v", paged, err)
	}
	for _, huge := range []map[string]any{
		{"scope": "personal", "file_path": "MEMORY.md", "offset": float64(10), "limit": float64((1 << 63) - 1024)},
		{"scope": "personal", "file_path": "MEMORY.md", "offset": float64(3 << 61), "limit": float64(3 << 61)},
	} {
		got, err := execRegistered(t, reg, "memory_read", huge)
		if err != nil || strings.Contains(got, "offset=-") || strings.Contains(got, "MEMORY.md") {
			t.Fatalf("huge bounds %v: out=%q err=%v", huge, got, err)
		}
	}
	long := strings.Repeat("opaque-long-page-line\n", 230)
	testSeedFile(t, scope, "long.md", long)
	testSeedFile(t, scope, "short.md", "short\n")
	for _, withSkill := range []bool{true, false} {
		h.withSkill = withSkill
		out, err := execRegistered(t, reg, "memory_read", map[string]any{"scope": "personal", "file_path": "long.md"})
		if err != nil || !strings.HasSuffix(out, PageSizeNote(len(long), withSkill)) {
			t.Fatalf("withSkill=%t missing size note: err=%v", withSkill, err)
		}
		shortOut, err := execRegistered(t, reg, "memory_read", map[string]any{"scope": "personal", "file_path": "short.md"})
		if err != nil || strings.HasSuffix(shortOut, PageSizeNote(len("short\n"), withSkill)) {
			t.Fatalf("short page unexpectedly got size note: out=%q err=%v", shortOut, err)
		}
	}
}

func TestDeleteSemantics(t *testing.T) {
	t.Parallel()
	for _, scope := range Scopes {
		t.Run(scope, func(t *testing.T) {
			t.Parallel()
			h := newFakeHost(t, "fixture-project")
			var r Runtime
			t.Cleanup(r.Close)
			reg := newToolRegistry(t, &r, h)
			dir := r.ScopeRoot(h, scope)

			// Idempotent on missing leaf and missing parent.
			for _, rel := range []string{"page", "absent-parent/page"} {
				if _, err := execRegistered(t, reg, "memory_delete", map[string]any{"scope": scope, "file_path": rel}); err != nil {
					t.Fatalf("delete missing %s: %v", rel, err)
				}
			}
			// Prunes emptied parent dirs while preserving non-empty and dotfile dirs.
			for _, rel := range []string{"lone/nested/page.md", "kept/sub/page.md", "kept/other.md", "hidden/sub/page.md", "hidden/.keep", "top.md"} {
				testSeedFile(t, dir, rel, "opaque")
			}
			for _, rel := range []string{"lone/nested/page.md", "kept/sub/page.md", "hidden/sub/page.md", "top.md"} {
				if _, err := execRegistered(t, reg, "memory_delete", map[string]any{"scope": scope, "file_path": rel}); err != nil {
					t.Fatal(err)
				}
			}
			for _, rel := range []string{"lone", "kept/sub", "hidden/sub"} {
				if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
					t.Fatalf("empty dir %s remains: %v", rel, err)
				}
			}
			if err := os.Mkdir(filepath.Join(dir, "empty"), 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := execRegistered(t, reg, "memory_delete", map[string]any{"scope": scope, "file_path": "empty/missing.md"}); err != nil {
				t.Fatal(err)
			}
			for _, rel := range []string{".", "kept/other.md", "hidden/.keep", "empty"} {
				if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
					t.Fatalf("%s removed: %v", rel, err)
				}
			}
			// Delete does not read an unreadable file or mark it read.
			unreadable := testSeedFile(t, dir, "unreadable", "opaque")
			if err := os.Chmod(unreadable, 0o000); err != nil {
				t.Fatal(err)
			}
			if _, err := execRegistered(t, reg, "memory_delete", map[string]any{"scope": scope, "file_path": "unreadable"}); err != nil {
				t.Fatal(err)
			}
			if h.wasRead(unreadable) {
				t.Fatal("delete tracked unreadable file as read")
			}
			if _, err := os.Lstat(unreadable); !os.IsNotExist(err) {
				t.Fatalf("unreadable file remains: %v", err)
			}
		})
	}
}

func TestSearchSkipsLegacyIndexAndFormatsPaths(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "fixture-project")
	h.saveEnabled = false
	var r Runtime
	t.Cleanup(r.Close)
	reg := newToolRegistry(t, &r, h)
	scope := r.ScopeRoot(h, "personal")

	for name, body := range map[string]string{
		"MEMORY.md":            "- [p](p.md) — opaque-needle\n",
		"MEMORY.md-1-notes.md": "opaque-needle\n",
		"memory.md-notes.md":   "opaque-needle\n",
		"p.md":                 "---\ndescription: d\n---\nopaque-needle\n",
		"sub/MEMORY.md":        "opaque-needle\n",
	} {
		testSeedFile(t, scope, name, body)
	}
	search := func(extra map[string]any) string {
		t.Helper()
		args := map[string]any{"scope": "personal", "pattern": "opaque-needle"}
		maps.Copy(args, extra)
		out, err := execRegistered(t, reg, "memory_search", args)
		if err != nil {
			t.Fatalf("%v: %v", extra, err)
		}
		return out
	}
	files := []string{"MEMORY.md-1-notes.md", "memory.md-notes.md", "p.md", filepath.Join("sub", "MEMORY.md")}
	if got := strings.Split(search(map[string]any{"output_mode": "files_with_matches"}), "\n"); !slices.Equal(got, files) {
		t.Fatalf("files: got %q, want %q", got, files)
	}
	if got := search(map[string]any{"output_mode": "count"}); got != strings.Join(files, ":1\n")+":1" {
		t.Fatalf("count: %q", got)
	}
	if got := search(map[string]any{"output_mode": "content", "context_lines": 1}); strings.Contains(got, "[p](p.md)") {
		t.Fatalf("content leaked root index: %q", got)
	}
	capped := files[0] + "\n\n[results truncated at 1; narrow the path or glob_filter, or raise max_results]"
	if got := search(map[string]any{"output_mode": "files_with_matches", "max_results": float64(1)}); got != capped {
		t.Fatalf("capped: got %q, want %q", got, capped)
	}
	if got := search(map[string]any{"path": "MEMORY.md"}); got != "" {
		t.Fatalf("root index search: %q", got)
	}
	if got := search(map[string]any{"path": "p.md", "output_mode": "files_with_matches"}); got != "p.md" {
		t.Fatalf("named page search: %q", got)
	}
	for _, bad := range []map[string]any{{"pattern": "["}, {"glob_filter": "{a,b"}} {
		args := map[string]any{"scope": "personal", "pattern": "opaque-needle", "path": "memory.md"}
		maps.Copy(args, bad)
		if _, err := execRegistered(t, reg, "memory_search", args); err == nil {
			t.Fatalf("%v accepted over root index", bad)
		}
	}
	if err := os.Remove(filepath.Join(scope, "MEMORY.md")); err != nil {
		t.Fatal(err)
	}
	if got := search(map[string]any{"path": "Memory.md"}); got != "" {
		t.Fatalf("missing root index search: %q", got)
	}

	// Quoted filename round-trip.
	quoted := "sub\nquoted/page\n.md"
	testSeedFile(t, scope, quoted, "opaque-quoted-hit\n")
	for _, target := range []string{"sub\nquoted", quoted} {
		out, err := execRegistered(t, reg, "memory_search", map[string]any{"scope": "personal", "path": target, "pattern": "opaque-quoted-hit", "output_mode": "files_with_matches"})
		var got string
		if err != nil || json.Unmarshal([]byte(out), &got) != nil || got != quoted {
			t.Fatalf("quoted search path=%q: out=%q err=%v", target, out, err)
		}
		readOut, err := execRegistered(t, reg, "memory_read", map[string]any{"scope": "personal", "file_path": got})
		if err != nil || !strings.Contains(readOut, "opaque-quoted-hit") {
			t.Fatalf("read quoted result: out=%q err=%v", readOut, err)
		}
	}

	// ReadIsMedia / DecodeEdits / RegisterTools disabled no-op.
	if ReadIsMedia("note.md", "plain text") {
		t.Fatal("plain text classified as media")
	}
	if _, err := DecodeEdits(map[string]any{"edits": []any{map[string]any{"old_string": "a", "new_string": "b"}}}); err != nil {
		t.Fatalf("DecodeEdits: %v", err)
	}
	h.disabled = true
	disabledReg := newToolRegistry(t, &r, h)
	if len(disabledReg.RegisteredNames()) != 0 {
		t.Fatalf("disabled registered tools: %v", disabledReg.RegisteredNames())
	}
}

func TestRuntimeOpenCloseAndAppendGuards(t *testing.T) {
	t.Parallel()
	h := newFakeHost(t, "fixture-project")
	var r Runtime
	if _, err := r.OpenEnvironment(h, "unknown"); err == nil {
		t.Fatal("unknown scope opened")
	}
	env, err := r.OpenEnvironment(h, "personal")
	if err != nil || env == nil {
		t.Fatalf("open personal: env=%v err=%v", env, err)
	}
	r.Close()
	if stats := r.Stats(); stats.Envs != 0 || stats.Roots != 0 {
		t.Fatalf("stats after Close: %+v", stats)
	}
	if _, err := r.OpenEnvironment(h, "personal"); err == nil {
		t.Fatal("closed runtime reopened scope")
	}
	r.AppendContext(h, []ContextSection{func() string { t.Fatal("closed runtime ran section"); return "x" }})
	if len(h.appended) != 0 {
		t.Fatalf("closed runtime appended %d messages", len(h.appended))
	}
}
