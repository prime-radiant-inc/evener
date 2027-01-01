package agent

// Tool-surface tests for the budgeted list_dir walk (#2375): the list_dir
// handler must stop discarding its context, drive the environment's budgeted
// walk, and render the walk's truncation honestly — no exhaustive total when
// the budget stopped the walk, the cap reported instead, and pages that stay
// consecutive slices of the one canonical listing.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	toolpkg "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// listdirBudget_call runs one list_dir tool call over env with an explicit
// context, the way the session dispatches it.
func listdirBudget_call(ctx context.Context, t *testing.T, reg *toolpkg.Registry, env execenv.ExecutionEnvironment, args map[string]any) toolpkg.ExecResult {
	t.Helper()
	raw, _ := json.Marshal(args)
	return reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "c1", Name: "list_dir", Arguments: raw})
}

// listdirBudget_flat builds a directory of six one-byte files, a..f.txt, so
// every page boundary and footer count is stable and no name carries a
// standalone digit.
func listdirBudget_flat(t *testing.T) (env *execenv.LocalExecutionEnvironment, root string) {
	t.Helper()
	root = t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "f.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return execenv.NewLocalExecutionEnvironment(root), root
}

// listdirBudget_fixture pairs the listing-tool registry with a flat six-entry
// directory for list_dir tool-boundary budget checks.
func listdirBudget_fixture(t *testing.T) (*toolpkg.Registry, *execenv.LocalExecutionEnvironment, string) {
	t.Helper()
	env, root := listdirBudget_flat(t)
	return w3sub_shellReg(t, nil), env, root
}

// listdirBudget_body splits a rendered listing into its entry lines and its
// footer, the way formatDirListing assembles them (entries, blank line,
// footer).
func listdirBudget_body(out string) (lines []string, footer string) {
	body, footer, found := strings.Cut(out, "\n\n")
	if !found {
		return strings.Split(out, "\n"), ""
	}
	return strings.Split(body, "\n"), footer
}

// TestListDirToolSurfacesTheWalkBudgetNote pins the honest partial total: a
// page whose walk was stopped by the budget must not claim an exhaustive
// "of N" total it never computed — the model would read it as the subtree's
// size — and must say which cap the walk stopped at, the same TruncatedAt
// convention glob's budget reports through.
func TestListDirToolSurfacesTheWalkBudgetNote(t *testing.T) {
	t.Parallel()
	reg, env, root := listdirBudget_fixture(t)

	res := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "limit": 2.0})
	if res.IsError {
		t.Fatalf("list_dir over a six-entry directory errored: %s", res.Output)
	}
	_, footer := listdirBudget_body(res.Output)
	if !strings.Contains(footer, "list_dir(offset=2)") {
		t.Fatalf("footer must offer the next page:\n%s", footer)
	}
	if !descriptionMentions(footer, 3) {
		t.Fatalf("footer must report the walk's cap of 3 entries (page of 2 plus the one that proves more exist):\n%s", footer)
	}
	if descriptionMentions(footer, 6) {
		t.Fatalf("footer claimed an exhaustive total of 6 from a walk the budget stopped at 3:\n%s", footer)
	}
}

// TestListDirToolPagesCoherentlyUnderTheBudget pins the pagination contract
// under the budget: every page's entries are the consecutive slice of the one
// canonical listing — the same sequence an exhaustive walk produces — and a
// page whose walk completes reverts to the exact-total footer with no cap
// note.
func TestListDirToolPagesCoherentlyUnderTheBudget(t *testing.T) {
	t.Parallel()
	reg, env, root := listdirBudget_fixture(t)

	full := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "limit": 1000.0})
	if full.IsError {
		t.Fatalf("list_dir control page errored: %s", full.Output)
	}
	fullLines, _ := listdirBudget_body(full.Output)
	if len(fullLines) != 6 {
		t.Fatalf("control listing has %d entry lines, want 6:\n%s", len(fullLines), full.Output)
	}

	for i, page := range []struct{ offset, limit float64 }{{0, 2}, {2, 2}, {4, 2}} {
		res := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "offset": page.offset, "limit": page.limit})
		if res.IsError {
			t.Fatalf("page %d errored: %s", i, res.Output)
		}
		lines, footer := listdirBudget_body(res.Output)
		if !slices.Equal(lines, fullLines[int(page.offset):int(page.offset+page.limit)]) {
			t.Fatalf("page %d entries = %v, want the consecutive slice %v (footer: %s)", i, lines, fullLines[int(page.offset):int(page.offset+page.limit)], footer)
		}
		if i < 2 {
			if !descriptionMentions(footer, int(page.offset+page.limit)+1) {
				t.Fatalf("capped page %d must report the walk's cap of %d:\n%s", i, int(page.offset+page.limit)+1, footer)
			}
			continue
		}
		// The final page's walk completes, so its footer states the exhaustive
		// total of 6 — asserted as a count read, not footer wording — and no
		// cap to report: a wrong cap here would carry this page's own need
		// of 7.
		if !descriptionMentions(footer, 6) {
			t.Fatalf("completed page must state the exact total of 6:\n%s", footer)
		}
		if descriptionMentions(footer, 7) {
			t.Fatalf("completed page reported a walk cap it never hit:\n%s", footer)
		}
	}
}

// TestListDirToolClampsModelSuppliedDepth pins the depth bound through the
// tool: a model-supplied depth of 1000 lists exactly what the enforced
// maximum lists, and no more.
func TestListDirToolClampsModelSuppliedDepth(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)
	root := t.TempDir()
	dir := root
	for i := 1; i <= 24; i++ {
		dir = filepath.Join(dir, "sub")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := execenv.NewLocalExecutionEnvironment(root)

	clamped, err := env.ListDirectory(root, execenv.MaxListDirDepth)
	if err != nil {
		t.Fatalf("legacy walk at the clamp: %v", err)
	}
	deep, err := env.ListDirectory(root, 24)
	if err != nil {
		t.Fatalf("legacy walk past the clamp: %v", err)
	}

	toolOut := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "depth": 1000.0})
	if toolOut.IsError {
		t.Fatalf("list_dir at depth 1000 errored: %s", toolOut.Output)
	}
	want := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root, "depth": float64(execenv.MaxListDirDepth)})
	if want.IsError {
		t.Fatalf("list_dir at the clamp errored: %s", want.Output)
	}
	if toolOut.Output != want.Output {
		t.Fatalf("depth 1000 listing differs from the depth-%d listing the clamp enforces:\n%s\n---\n%s", execenv.MaxListDirDepth, toolOut.Output, want.Output)
	}
	if !descriptionMentions(toolOut.Output, len(clamped)) || descriptionMentions(toolOut.Output, len(deep)) {
		t.Fatalf("depth 1000 must list the %d entries of the clamped walk, not the %d of a full descent:\n%s", len(clamped), len(deep), toolOut.Output)
	}
}

// TestListDirToolPassesCancellationThroughToTheWalk pins the ctx wiring the
// old handler discarded: a cancelled context must abort the walk and surface
// the cancellation as the tool call's error.
func TestListDirToolPassesCancellationThroughToTheWalk(t *testing.T) {
	t.Parallel()
	reg, env, root := listdirBudget_fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	res := listdirBudget_call(ctx, t, reg, env, map[string]any{"path": root})
	if !res.IsError || !errors.Is(res.Err, context.Canceled) {
		t.Fatalf("list_dir under a cancelled context = (isError=%t, err=%v), want the walk's context.Canceled", res.IsError, res.Err)
	}
}

// TestDefListDirDepthProseMatchesEnforcedClamp pins list_dir's advertised
// depth clamp to the constant the walk enforces: a model sizing a depth
// against the advertised maximum must not work from a wrong number, the same
// contract the limit prose pin holds.
func TestDefListDirDepthProseMatchesEnforcedClamp(t *testing.T) {
	t.Parallel()
	def := toolpkg.DefListDir()
	props, ok := def.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("list_dir properties = %T, want map[string]any", def.Parameters["properties"])
	}
	depth, ok := props["depth"].(map[string]any)
	if !ok {
		t.Fatalf("list_dir missing depth property; got properties: %v", props)
	}
	desc, _ := depth["description"].(string)
	if !descriptionMentions(desc, execenv.MaxListDirDepth) {
		t.Errorf("list_dir depth description should state the enforced clamp of %d, got: %q", execenv.MaxListDirDepth, desc)
	}
}

// TestListDirToolStopsTheWalkAtTheRenderedCharacterBudget pins the tool-level
// half of the character contract: the walk the tool budgets must stop at the
// same rendered-size bound the footer's page enforces, so a page that fills
// the character budget well before the entry limit reports the walk's own
// stop position instead of walking on toward a page it will never render.
func TestListDirToolStopsTheWalkAtTheRenderedCharacterBudget(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)
	root := t.TempDir()
	// Seventy 250-character names: each renders as 266 budgeted characters,
	// so the 16k-character page fits 60 entries and the walk stops on the
	// 61st as its lookahead.
	for i := 1; i <= 70; i++ {
		name := fmt.Sprintf("long%04d%s", i, strings.Repeat("x", 242))
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := execenv.NewLocalExecutionEnvironment(root)

	res := listdirBudget_call(t.Context(), t, reg, env, map[string]any{"path": root})
	if res.IsError {
		t.Fatalf("list_dir over long names errored: %s", res.Output)
	}
	_, footer := listdirBudget_body(res.Output)
	if !strings.Contains(footer, "list_dir(offset=60)") {
		t.Fatalf("footer must offer the next page where the rendered page cut:\n%s", footer)
	}
	if !descriptionMentions(footer, 61) {
		t.Fatalf("footer must report the walk's stop position of 61 (60 rendered entries plus the lookahead):\n%s", footer)
	}
	if descriptionMentions(footer, 70) {
		t.Fatalf("footer claimed the exhaustive total of 70 from a walk the character budget stopped at 61:\n%s", footer)
	}
}

func TestListDirToolUsesProviderWireNameInPaginationFooter(t *testing.T) {
	t.Parallel()
	env, root := listdirBudget_flat(t)
	sess := newSession(t, withDir(root), withProfile(newGeminiProfile("gemini-2.5-pro")))

	shallow := listdirBudget_call(t.Context(), t, sess.reg, env, map[string]any{"path": root, "limit": 2.0, "depth": 1.0})
	if shallow.IsError {
		t.Fatalf("list_dir on Gemini profile errored: %s", shallow.Output)
	}
	_, shallowFooter := listdirBudget_body(shallow.Output)
	if strings.Count(shallowFooter, "list_directory(offset=2)") != 1 {
		t.Fatalf("depth=1 Gemini pagination footer must carry one wire-name next-page call, got:\n%s", shallowFooter)
	}
	if strings.Contains(shallowFooter, "list_dir(") {
		t.Fatalf("Gemini pagination footer leaked canonical list_dir name:\n%s", shallowFooter)
	}

	deep := listdirBudget_call(t.Context(), t, sess.reg, env, map[string]any{"path": root, "limit": 2.0, "depth": 2.0})
	if deep.IsError {
		t.Fatalf("depth=2 list_dir on Gemini profile errored: %s", deep.Output)
	}
	_, deepFooter := listdirBudget_body(deep.Output)
	if len(deepFooter) <= len(shallowFooter) {
		t.Fatalf("depth=2 footer should add recursive guidance absent at depth=1:\ndepth=1: %s\ndepth=2: %s", shallowFooter, deepFooter)
	}
	if strings.Count(deepFooter, "list_directory(offset=2)") != 2 {
		t.Fatalf("depth=2 Gemini pagination footer must use wire name in both header and note, got:\n%s", deepFooter)
	}
	if strings.Contains(deepFooter, "list_dir(") {
		t.Fatalf("depth=2 Gemini pagination footer leaked canonical list_dir name:\n%s", deepFooter)
	}
}

// Arm-selection tests for the optional execenv budget capabilities. Each
// capability must be asserted on its own: the glob tool's budgeted arm and
// list_dir's budgeted walk are independent, so an environment that implements
// only one must still take that one while the other tool falls back. Merging
// the two into a single multi-method interface would silently drop both
// budgeted paths for such a double, which these tests catch at the tool
// boundary rather than inside execenv.

// globBudgetOnlyEnv implements execenv.GlobBudgeter and nothing else: its
// ListDirectory is the plain ExecutionEnvironment entry the fallback calls.
type globBudgetOnlyEnv struct {
	agenttest.FakeEnv
	globBudgetCalls int
	legacyListCalls int
}

func (e *globBudgetOnlyEnv) GlobWithBudget(_ context.Context, _, _ string, _ bool, _ *execenv.GlobBudget) ([]string, int, error) {
	e.globBudgetCalls++
	return nil, 0, nil
}

func (e *globBudgetOnlyEnv) ListDirectory(_ string, _ int) ([]execenv.DirEntry, error) {
	e.legacyListCalls++
	return nil, nil
}

// dirListBudgetOnlyEnv implements execenv.DirListBudgeter and nothing else:
// its Glob is the plain ExecutionEnvironment entry the fallback calls.
type dirListBudgetOnlyEnv struct {
	agenttest.FakeEnv
	plainGlobCalls  int
	listBudgetCalls int
}

func (e *dirListBudgetOnlyEnv) ListDirectoryWithBudget(_ context.Context, _ string, _ int, _ *execenv.DirListBudget) ([]execenv.DirEntry, error) {
	e.listBudgetCalls++
	return nil, nil
}

func (e *dirListBudgetOnlyEnv) Glob(_ context.Context, _, _ string, _ ...bool) ([]string, error) {
	e.plainGlobCalls++
	return nil, nil
}

// TestGlobAndListDirBudgetsAreIndependentArms proves each budget capability
// selects its own tool arm: an environment implementing only one of them takes
// the budgeted arm for that tool and the legacy path for the other, in both
// directions.
func TestGlobAndListDirBudgetsAreIndependentArms(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)

	// GlobWithBudget only: glob is budgeted, list_dir walks the legacy path.
	globOnly := &globBudgetOnlyEnv{}
	if res := w3sub_call(t, reg, globOnly, "glob", map[string]any{"pattern": "*.go", "path": "."}); res.IsError {
		t.Fatalf("glob with a GlobBudgeter-only environment: %v", res.Output)
	}
	if res := w3sub_call(t, reg, globOnly, "list_dir", map[string]any{"path": ".", "depth": 1}); res.IsError {
		t.Fatalf("list_dir with a GlobBudgeter-only environment: %v", res.Output)
	}
	if globOnly.globBudgetCalls != 1 {
		t.Fatalf("glob called GlobWithBudget %d times, want 1: the budgeted arm must be selected on its own", globOnly.globBudgetCalls)
	}
	if globOnly.legacyListCalls != 1 {
		t.Fatalf("list_dir called the legacy ListDirectory %d times, want 1: it must not require the glob capability", globOnly.legacyListCalls)
	}

	// ListDirectoryWithBudget only: list_dir is budgeted, glob falls back.
	listOnly := &dirListBudgetOnlyEnv{}
	if res := w3sub_call(t, reg, listOnly, "glob", map[string]any{"pattern": "*.go", "path": "."}); res.IsError {
		t.Fatalf("glob with a DirListBudgeter-only environment: %v", res.Output)
	}
	if res := w3sub_call(t, reg, listOnly, "list_dir", map[string]any{"path": ".", "depth": 1}); res.IsError {
		t.Fatalf("list_dir with a DirListBudgeter-only environment: %v", res.Output)
	}
	if listOnly.plainGlobCalls != 1 {
		t.Fatalf("glob called the plain Glob %d times, want 1: it must not require the list capability", listOnly.plainGlobCalls)
	}
	if listOnly.listBudgetCalls != 1 {
		t.Fatalf("list_dir called ListDirectoryWithBudget %d times, want 1: the budgeted walk must be selected on its own", listOnly.listBudgetCalls)
	}
}

func TestS3Cov_ShellTools_ListGrepGlob(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"alpha.go":     "package main\nfunc needleFn() {}\n",
		"beta.txt":     "no match here\n",
		"sub/gamma.go": "package sub\n// needleFn referenced\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := newSession(t, withDir(dir))

	t.Run("list_dir", func(t *testing.T) {
		res := s3cov_exec(t, s, "list_dir", `{"path":".","depth":1}`)
		if res.IsError {
			t.Fatalf("list_dir error: %v", res.Output)
		}
		out := res.Output
		if !strings.Contains(out, "alpha.go") || !strings.Contains(out, "sub/") {
			t.Fatalf("list_dir output: %s", out)
		}
	})

	t.Run("grep", func(t *testing.T) {
		res := s3cov_exec(t, s, "grep", `{"pattern":"needleFn","path":"."}`)
		if res.IsError {
			t.Fatalf("grep error: %v", res.Output)
		}
		if !strings.Contains(res.Output, "needleFn") {
			t.Fatalf("grep output: %s", res.Output)
		}
	})

	t.Run("glob", func(t *testing.T) {
		res := s3cov_exec(t, s, "glob", `{"pattern":"**/*.go","path":"."}`)
		if res.IsError {
			t.Fatalf("glob error: %v", res.Output)
		}
		if !strings.Contains(res.Output, ".go") {
			t.Fatalf("glob output: %s", res.Output)
		}
	})
}

// TestS3Cov_GlobTool_FullyExcludedResultExplainsRatherThanEmpties proves D2 at
// the tool-registration boundary (not just execenv's Glob/GlobWithExclusions):
// a glob call whose only candidate matches all live under a gitignored
// directory must return an explanatory message through the actual "glob"
// tool's Exec, not a bare "" that a model can't distinguish from "nothing
// matched at all".
func TestS3Cov_GlobTool_FullyExcludedResultExplainsRatherThanEmpties(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("node_modules/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "index.js"), []byte("module.exports = {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := newSession(t, withDir(dir))
	res := s3cov_exec(t, s, "glob", `{"pattern":"node_modules/**/*.js","path":"."}`)
	if res.IsError {
		t.Fatalf("glob error: %v", res.Output)
	}
	if res.Output == "" {
		t.Fatal("expected an explanatory message for a fully-excluded glob, got a bare empty string")
	}
	if !strings.Contains(res.Output, "0 matches") || !strings.Contains(res.Output, "include_ignored") {
		t.Fatalf("expected an exclusion explanation naming include_ignored, got: %q", res.Output)
	}

	// Sanity: include_ignored=true actually finds the match, proving the
	// explanation's own suggestion works.
	res = s3cov_exec(t, s, "glob", `{"pattern":"node_modules/**/*.js","path":".","include_ignored":true}`)
	if res.IsError {
		t.Fatalf("glob include_ignored error: %v", res.Output)
	}
	if !strings.Contains(res.Output, "index.js") {
		t.Fatalf("expected include_ignored=true to find the match, got: %q", res.Output)
	}
}

// TestS3Cov_GlobTool_TruncationNoteNamesTheCapWithoutDroppingMatches proves
// the glob tool boundary surfaces GlobBudgeter's truncation (#497): when a
// glob call hits the match cap, the tool result must still contain every
// match collected before the cap tripped *and* say the listing was capped,
// so a model cannot mistake a partial result for the whole answer. A bare
// strings.Join(matches, "\n") is indistinguishable from an uncapped result,
// which is exactly the failure mode this guards against.
//
// This drives the real environment rather than a fake: GlobBudget's
// truncation accounting is only ever mutated from inside package execenv, so
// a fake outside it has no way to make a caller-supplied budget report
// truncation without actually tripping the walk. Not parallel: it lowers
// execenv's package-level match cap for its duration.
func TestS3Cov_GlobTool_TruncationNoteNamesTheCapWithoutDroppingMatches(t *testing.T) {
	dir := t.TempDir()

	const capAt = 7
	const fileCount = capAt + 3
	names := make([]string, fileCount)
	for i := range names {
		// Digit-free names: the cap-number assertion below must be satisfiable
		// only by the note, never by a filename that happens to contain the
		// cap's digits.
		names[i] = fmt.Sprintf("match%c%c.txt", 'a'+i/26, 'a'+i%26)
		if err := os.WriteFile(filepath.Join(dir, names[i]), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(execenv.SetMaxGlobMatchesForTesting(capAt))

	s := newSession(t, withDir(dir))
	res := s3cov_exec(t, s, "glob", `{"pattern":"*.txt","path":"."}`)
	if res.IsError {
		t.Fatalf("glob error: %v", res.Output)
	}
	// The note is a separate section after a blank line, so splitting there is
	// what tells "matches plus a note" apart from a bare match list. Asserting
	// on the whole output instead would let a match list with no note at all
	// satisfy every check below.
	matchList, note, hasNote := strings.Cut(res.Output, "\n\n")
	if !hasNote || strings.TrimSpace(note) == "" {
		t.Fatalf("truncated glob result carries no note, so a model cannot tell truncation happened: %q", res.Output)
	}
	for _, name := range names[:capAt] {
		if !strings.Contains(matchList, name) {
			t.Fatalf("truncated glob result dropped match %q: %q", name, res.Output)
		}
	}
	if !strings.Contains(note, strconv.Itoa(capAt)) {
		t.Fatalf("the truncation note does not name the cap (%d): %q", capAt, note)
	}
}

// globMarkdownMatches writes one file per name into a fresh workspace and
// returns the sorted result lines of a glob over the workspace's Markdown files.
func globMarkdownMatches(t *testing.T, names ...string) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := newSession(t, withDir(dir))
	res := s3cov_exec(t, s, "glob", `{"pattern":"*.md","path":"."}`)
	if res.IsError {
		t.Fatalf("glob error: %v", res.Output)
	}
	lines := strings.Split(res.Output, "\n")
	slices.Sort(lines)
	return dir, lines
}

// TestS3Cov_GlobTool_QuotesAControlCharacterPath pins the glob tool to the
// one-path-per-line naming grep uses (#4156): a matched name holding a
// newline is written as a JSON string on one line, so it never prints as two
// results neither of which names a real file.
func TestS3Cov_GlobTool_QuotesAControlCharacterPath(t *testing.T) {
	t.Parallel()
	const badName = "bad\nname.md"
	dir, lines := globMarkdownMatches(t, badName, "ok.md")
	want := []string{execenv.QuoteControlPath(filepath.Join(dir, badName)), filepath.Join(dir, "ok.md")}
	slices.Sort(want)
	if !slices.Equal(lines, want) {
		t.Fatalf("glob lines = %q, want %q", lines, want)
	}
}

// Issue #4526: a colon is ordinary in a glob path; only a grep result's
// path:line:text form needs quoting. Quoting here would turn every Windows
// drive-letter match, and any match under a colon-bearing root, into non-path
// text a model cannot pass back to read_file or apply_patch.
func TestS3Cov_GlobTool_KeepsAColonPathRaw(t *testing.T) {
	t.Parallel()
	const colonName = "a:1:b.md"
	dir, lines := globMarkdownMatches(t, colonName, "ok.md")
	want := []string{filepath.Join(dir, colonName), filepath.Join(dir, "ok.md")}
	slices.Sort(want)
	if !slices.Equal(lines, want) {
		t.Fatalf("glob lines = %q, want raw paths %q", lines, want)
	}
}

// glob surfaces an environment error from its lookup.
func TestW3Sub_RegisterShellTools_GlobError(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)
	res := w3sub_call(t, reg, &captureEnv{wd: "/work"}, "glob", map[string]any{
		"pattern": "*.go", "path": "/work",
	})
	if !res.IsError {
		t.Fatalf("expected a glob error, got: %q", res.Output)
	}
}
