package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func callRegisteredTool(t *testing.T, reg *tool.Registry, env execenv.ExecutionEnvironment, name, args string) tool.ExecResult {
	t.Helper()
	return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "call-" + name, Name: name, Arguments: json.RawMessage(args)})
}

func s3cov_exec(t *testing.T, s *Session, name, argsJSON string) tool.ExecResult {
	t.Helper()
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c",
		Name:      name,
		Arguments: json.RawMessage(argsJSON),
	})
	return res
}

func w3sub_shellReg(t *testing.T, s *Session) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	deps := &toolDeps{cmdTimeouts: func() (int, int) { return 5000, 30000 }}
	if err := registerShellTools(reg, s, deps); err != nil {
		t.Fatalf("registerShellTools: %v", err)
	}
	if err := registerListingTools(reg, s, deps); err != nil {
		t.Fatalf("registerListingTools: %v", err)
	}
	return reg
}

func w3sub_call(t *testing.T, reg *tool.Registry, env execenv.ExecutionEnvironment, name string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, _ := json.Marshal(args)
	return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "c1", Name: name, Arguments: raw})
}

func TestApplyPatchRejectsMalformedPatchOnLocalEnvironment(t *testing.T) {
	reg := tool.NewRegistry()
	deps := &toolDeps{}
	if err := registerShellTools(reg, nil, deps); err != nil {
		t.Fatal(err)
	}
	if err := registerListingTools(reg, nil, deps); err != nil {
		t.Fatal(err)
	}
	result := callRegisteredTool(t, reg, execenv.NewLocalExecutionEnvironment(t.TempDir()), "apply_patch", `{"patch":"invalid"}`)
	if !result.IsError {
		t.Fatalf("malformed patch succeeded: %#v", result)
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

// The shell handler rejects a negative max_runtime_ms in parseShellToolArgs
// before it ever touches the environment.
func TestW3Sub_RegisterShellTools_ParseError(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil)
	res := w3sub_call(t, reg, &captureEnv{wd: "/work"}, "shell", map[string]any{
		"command": "echo hi", "max_runtime_ms": -5,
	})
	if !res.IsError {
		t.Fatalf("expected a parse error, got: %q", res.Output)
	}
}

// A StreamingExecutor environment with no initialized JobManager fails fast. The local execenv is a StreamingExecutor.
func TestW3Sub_RegisterShellTools_StreamingNoJobManager(t *testing.T) {
	t.Parallel()
	reg := w3sub_shellReg(t, nil) // nil session -> nil jobManager
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	res := w3sub_call(t, reg, env, "shell", map[string]any{"command": "echo hi"})
	if !res.IsError || !strings.Contains(res.Output, "JobManager") {
		t.Fatalf("expected an uninitialized-JobManager error, got: %q", res.Output)
	}
}

// searchEnv lists entries and records the search it was asked for.
type searchEnv struct {
	captureEnv
	entries  []execenv.DirEntry
	listed   string
	depth    int
	searched []any
}

func (e *searchEnv) ListDirectory(path string, depth int) ([]execenv.DirEntry, error) {
	e.listed, e.depth = path, depth
	return e.entries, nil
}

func (e *searchEnv) Grep(_ context.Context, pattern, path, glob string, caseInsensitive bool, maxResults int, outputMode string, _ ...int) (string, error) {
	e.searched = []any{pattern, path, glob, caseInsensitive, maxResults, outputMode}
	return "matched", nil
}

func TestW3Sub_RegisterShellTools_ListDirOffsetLimit(t *testing.T) {
	t.Parallel()
	env := &searchEnv{wd: "/work"}
	for i := range 10 {
		env.entries = append(env.entries, execenv.DirEntry{Name: fmt.Sprintf("entry-%d", i), IsDir: true})
	}
	res := w3sub_call(t, w3sub_shellReg(t, nil), env, "list_dir", map[string]any{
		"path": "/work", "depth": 2.0, "offset": 3.0, "limit": 5.0,
	})
	if res.IsError || env.listed != "/work" || env.depth != 2 {
		t.Fatalf("list_dir = %q (error %t) over %s at depth %d", res.Output, res.IsError, env.listed, env.depth)
	}
	for i := range 10 {
		if got, want := strings.Contains(res.Output, fmt.Sprintf("entry-%d/", i)), i >= 3 && i < 8; got != want {
			t.Errorf("entry-%d listed = %t, want %t: %q", i, got, want, res.Output)
		}
	}
}

func TestW3Sub_RegisterShellTools_GrepArgs(t *testing.T) {
	t.Parallel()
	env := &searchEnv{wd: "/work"}
	res := w3sub_call(t, w3sub_shellReg(t, nil), env, "grep", map[string]any{
		"pattern": "x", "path": "/work", "case_insensitive": true, "max_results": 5.0, "output_mode": "content",
	})
	if want := []any{"x", "/work", "", true, 5, "content"}; res.IsError || !reflect.DeepEqual(env.searched, want) {
		t.Fatalf("grep = %q (error %t), searched %v, want %v", res.Output, res.IsError, env.searched, want)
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
