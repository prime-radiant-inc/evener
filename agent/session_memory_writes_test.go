package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/artifactstore"
	"primeradiant.com/evener/agent/internal/frontmatter"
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
