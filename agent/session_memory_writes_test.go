package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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

// Writing, editing or deleting the root MEMORY.md, in any letter case, is
// refused; sub/MEMORY.md is an ordinary page.
func TestMemoryIndexWritesRefused(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	for _, name := range []string{"MEMORY.md", "./MEMORY.md", "memory.md"} {
		for tool, args := range map[string]map[string]any{
			"memory_write":  {"scope": "personal", "file_path": name, "when": "w", "content": "x"},
			"memory_edit":   {"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "x", "new_string": "y"}}},
			"memory_delete": {"scope": "personal", "file_path": name},
		} {
			res := memoryExec(t, s, tool, args)
			if !res.IsError || !strings.Contains(res.Output, "MEMORY.md is generated from each page's frontmatter; edit a page's when line or tags instead") {
				t.Fatalf("%s %s: %+v", tool, name, res)
			}
		}
	}
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "sub/MEMORY.md", "when": "w", "content": "# Nested\n"}); res.IsError {
		t.Fatalf("sub/MEMORY.md is a page: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(scope, "MEMORY.md")); !os.IsNotExist(err) {
		t.Fatalf("root MEMORY.md exists: %v", err)
	}
}

// memory_write and memory_edit refuse a path holding an ASCII control
// character other than tab, in any segment, and change nothing; memory_delete
// still removes such a file, which can arrive from outside the tools, and
// memory_search names it as a JSON string on one line. A tab is an ordinary
// path character.
func TestMemoryControlCharacterPathsRefused(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	for name, searched := range map[string]string{
		"bad\nname.md": `"bad\nname.md"`,
		"dir\r/x.md":   `"dir\r/x.md"`,
		"bell\a.txt":   `"bell\u0007.txt"`,
		"del\x7f.md":   `"del\u007f.md"`,
	} {
		path := filepath.Join(scope, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for tool, args := range map[string]map[string]any{
			"memory_write": {"scope": "personal", "file_path": name, "when": "w", "content": "y"},
			"memory_edit":  {"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "x", "new_string": "y"}}},
		} {
			res := memoryExec(t, s, tool, args)
			if !res.IsError || res.Output != ErrMemoryPathControlCharacter.Error() {
				t.Fatalf("%s %q: %+v", tool, name, res)
			}
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "x" {
			t.Fatalf("%q changed: %q, %v", name, raw, err)
		}
		for mode, want := range map[string]string{"files_with_matches": searched, "content": searched + ":1:x", "count": searched + ":1"} {
			if res := memoryExec(t, s, "memory_search", map[string]any{"scope": "personal", "pattern": "^x$", "output_mode": mode}); res.IsError || res.Output != want {
				t.Fatalf("search %s for %q: %+v, want %q", mode, name, res, want)
			}
		}
		if res := memoryExec(t, s, "memory_delete", map[string]any{"scope": "personal", "file_path": name}); res.IsError {
			t.Fatalf("delete %q: %+v", name, res)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%q still present after delete: %v", name, err)
		}
	}
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "tab\there.md", "when": "w", "content": "# Tabbed\n"}); res.IsError {
		t.Fatalf("tab refused: %+v", res)
	}
}

// A successful write or edit of a page stamps updated and by and keeps every
// other byte; a failed edit stamps nothing.
func TestMemoryWriteStampsThePage(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "cents.md", "when": "When code handles money", "content": "# Cents\nbody\n"}); res.IsError {
		t.Fatal(res.Output)
	}
	raw, _ := os.ReadFile(filepath.Join(scope, "cents.md"))
	want := "---\nwhen: When code handles money\n" + memoryOwnStamps(s) + "---\n\n# Cents\nbody\n"
	if string(raw) != want {
		t.Fatalf("got %q\nwant %q", raw, want)
	}
	before := string(raw)
	if res := memoryExec(t, s, "memory_edit", map[string]any{"scope": "personal", "file_path": "cents.md", "edits": []any{map[string]any{"old_string": "absent", "new_string": "y"}}}); !res.IsError {
		t.Fatal("edit of an absent string succeeded")
	}
	if raw, _ := os.ReadFile(filepath.Join(scope, "cents.md")); string(raw) != before {
		t.Fatalf("failed edit changed the page: %q", raw)
	}
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": "notes.txt", "when": "w", "content": "plain"}); res.IsError {
		t.Fatal(res.Output)
	}
	if raw, _ := os.ReadFile(filepath.Join(scope, "notes.txt")); string(raw) != "---\nwhen: w\n---\n\nplain" {
		t.Fatalf("non-Markdown file stamped: %q", raw)
	}
	if res := memoryExec(t, s, "memory_write", map[string]any{"scope": "personal", "file_path": ".drafts/x.md", "when": "w", "content": "draft"}); res.IsError {
		t.Fatal(res.Output)
	}
	if raw, _ := os.ReadFile(filepath.Join(scope, ".drafts", "x.md")); string(raw) != "---\nwhen: w\n---\n\ndraft" {
		t.Fatalf("dot path stamped: %q", raw)
	}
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

// memory_edit stamps a page with a description and no when, keeps its
// description, and notes the missing when; a page with neither gets the same
// note.
func TestMemoryEditNotesMissingWhen(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	seedMemoryPage(t, scope, "described.md", "---\ndescription: has one\n---\n# Described\nold\n")
	seedMemoryPage(t, scope, "bare.md", "# Bare\nold\n")
	seedMemoryPage(t, scope, "when.md", "---\nwhen: Writing a commit message\n---\n# When\nold\n")
	for name, wantNote := range map[string]bool{"described.md": true, "bare.md": true, "when.md": false} {
		res := memoryExec(t, s, "memory_edit", map[string]any{"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "old", "new_string": "new"}}})
		if res.IsError || strings.HasSuffix(res.Output, memoryMissingWhenNote) != wantNote || strings.Contains(res.Output, "description") {
			t.Fatalf("%s: %+v", name, res)
		}
	}
}

// An edited page whose frontmatter is not valid YAML, for a reason the edit
// can't repair, gets a note asking to fix it, and its frontmatter is left as
// written apart from the stamps.
func TestMemoryEditNotesUnreadableFrontmatter(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	for name, block := range map[string]string{
		"flow.md":      "description: Fix: use cents\ntags: [money\n",
		"other-key.md": "description: Fix: use cents\nsummary: Fix: use cents\n",
		"indented.md":  "description: Fix: use cents\n  continued: here\n",
	} {
		seedMemoryPage(t, scope, name, "---\n"+block+"---\n# Cents\nold\n")
		res := memoryExec(t, s, "memory_edit", map[string]any{"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "old", "new_string": "new"}}})
		if res.IsError || !strings.HasSuffix(res.Output, memoryUnreadableFrontmatterNote) {
			t.Fatalf("%s: %+v", name, res)
		}
		if raw, _ := os.ReadFile(filepath.Join(scope, name)); string(raw) != "---\n"+block+memoryOwnStamps(s)+"---\n# Cents\nnew\n" {
			t.Fatalf("%s: frontmatter changed: %q", name, raw)
		}
	}
}

// memory_edit quotes a top-level description, when or evidence value YAML
// can't read as written, such as an unquoted scalar holding ": ", ending in
// ":", or starting with a YAML indicator, so the page parses with no second
// call. A valid line beside it is left as written.
func TestMemoryEditQuotesAnUnquotedColonValue(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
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
		seedMemoryPage(t, scope, name, "---\n"+tc.block+"---\n# Page\nold\n")
		res := memoryExec(t, s, "memory_edit", map[string]any{"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "old", "new_string": "new"}}})
		if res.IsError || strings.Contains(res.Output, "\n\n") {
			t.Fatalf("%s: %+v", name, res)
		}
		if raw, _ := os.ReadFile(filepath.Join(scope, name)); string(raw) != "---\n"+tc.want+memoryOwnStamps(s)+"---\n# Page\nnew\n" {
			t.Fatalf("%s: got %q", name, raw)
		}
	}
}

// A page whose valid frontmatter can't take another key line (a flow
// mapping, or a block closed by "...") is left unstamped by an edit rather
// than made unreadable, and keeps its when.
func TestMemoryEditLeavesUnextendableFrontmatterUnstamped(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	for name, body := range map[string]string{
		"flow.md":  "---\n{description: Flow page, when: w}\n---\n# Flow\n",
		"ended.md": "---\ndescription: Ended page\nwhen: w\n...\n---\n# Ended\n",
	} {
		seedMemoryPage(t, scope, name, body)
		res := memoryExec(t, s, "memory_edit", map[string]any{"scope": "personal", "file_path": name, "edits": []any{map[string]any{"old_string": "#", "new_string": "##"}}})
		if res.IsError || strings.Contains(res.Output, "\n\n") {
			t.Fatalf("%s: %+v", name, res)
		}
		if raw, err := os.ReadFile(filepath.Join(scope, name)); err != nil || string(raw) != strings.Replace(body, "#", "##", 1) {
			t.Fatalf("%s: got %q, %v", name, raw, err)
		}
	}
}

// memory_read of MEMORY.md renders the whole index, paged by offset and
// limit; with no pages it says so.
func TestMemoryReadRendersTheIndex(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	if res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md"}); res.IsError || res.Output != "This scope has no pages yet." {
		t.Fatalf("%+v", res)
	}
	for i := range 300 {
		path := filepath.Join(scope, "p", string(rune('a'+i%26))+strings.Repeat("x", i/26)+".md")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("---\ndescription: opaque page\ntags: [t]\nupdated: 2026-10-01\n---\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md"})
	if res.IsError || !strings.HasPrefix(res.Output, "1\tTags: t (300)\n") || strings.Count(res.Output, "\n") != 301 || strings.Contains(res.Output, "Not shown") {
		t.Fatalf("full index: %d lines, %.200q", strings.Count(res.Output, "\n"), res.Output)
	}
	sliced := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md", "offset": 1, "limit": 40})
	if sliced.IsError {
		t.Fatalf("sliced MEMORY.md errored: %s", sliced.Output)
	}
	slicedBody, slicedFooter, hasFooter := strings.Cut(sliced.Output, "\n\n")
	if !hasFooter || strings.Count(slicedBody, "\n") != 39 || !strings.Contains(slicedFooter, "offset=41") || !descriptionMentions(slicedFooter, 301) {
		t.Fatalf("sliced MEMORY.md missing continuation footer (hasFooter=%t):\n%s", hasFooter, sliced.Output)
	}
	paged := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md", "offset": 300, "limit": 5})
	if paged.IsError || !strings.HasPrefix(paged.Output, "300\t- [") || strings.Count(paged.Output, "\n") != 2 {
		t.Fatalf("paged: %q", paged.Output)
	}
	for _, huge := range []map[string]any{
		{"scope": "personal", "file_path": "MEMORY.md", "offset": 10, "limit": (1 << 63) - 1024},
		{"scope": "personal", "file_path": "MEMORY.md", "offset": 3 << 61, "limit": 3 << 61},
	} {
		got := memoryExec(t, s, "memory_read", huge)
		if got.IsError || strings.Contains(got.Output, "offset=-") || strings.Contains(got.Output, "MEMORY.md") {
			t.Fatalf("huge bounds %v produced bogus continuation footer: %q", huge, got.Output)
		}
	}
	// memory_search never matches the virtual index.
	if res := memoryExec(t, s, "memory_search", map[string]any{"scope": "personal", "pattern": `\(updated 2026`}); strings.Contains(res.Output, "MEMORY.md") || strings.Contains(res.Output, "(updated") {
		t.Fatalf("search matched the virtual index: %q", res.Output)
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
			seedMemoryIndexBaseline(t, root)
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

// memory_edit applies its edit and sets the stamps in one write, and notes a
// page the edit leaves with no when.
func TestMemoryEditStampsInItsOwnWrite(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	page := filepath.Join(scope, "a.md")
	if err := os.MkdirAll(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(page, []byte("---\nwhen: old fact\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := memoryExec(t, s, "memory_edit", map[string]any{"scope": "personal", "file_path": "a.md", "edits": []any{map[string]any{"old_string": "old fact", "new_string": "new fact"}}})
	if res.IsError || strings.Contains(res.Output, "\n\n") {
		t.Fatalf("%+v", res)
	}
	want := "---\nwhen: new fact\n" + memoryOwnStamps(s) + "---\nbody\n"
	if raw, _ := os.ReadFile(page); string(raw) != want {
		t.Fatalf("got %q\nwant %q", raw, want)
	}
	res = memoryExec(t, s, "memory_edit", map[string]any{"scope": "personal", "file_path": "a.md", "edits": []any{map[string]any{"old_string": "when: new fact\n", "new_string": ""}}})
	if res.IsError || !strings.HasSuffix(res.Output, memoryMissingWhenNote) {
		t.Fatalf("%+v", res)
	}
}

// A page saved with CRLF line endings outside the tools is edited in place:
// its description is repaired and stamped in its one frontmatter block, never
// pushed into the body under a second block, and the index reads it.
func TestMemoryEditStampsACRLFPageInPlace(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	page := filepath.Join(scope, "a.md")
	if err := os.MkdirAll(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(page, []byte("---\r\ndescription: Rule 7: whole numbers\r\n---\r\n# Rule\r\nold body\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := memoryExec(t, s, "memory_edit", map[string]any{"scope": "personal", "file_path": "a.md", "edits": []any{map[string]any{"old_string": "old body", "new_string": "new body"}}})
	if res.IsError || strings.Contains(res.Output, "no description") || strings.Contains(res.Output, "not valid YAML") {
		t.Fatalf("%+v", res)
	}
	want := "---\ndescription: 'Rule 7: whole numbers'\n" + memoryOwnStamps(s) + "---\n# Rule\nnew body\n"
	if raw, _ := os.ReadFile(page); string(raw) != want {
		t.Fatalf("got %q\nwant %q", raw, want)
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

// memory_search never reports the physical hand-written root index that a
// session without memory_write leaves unmigrated: memory_read renders the
// generated index under that name instead. Files whose names merely start
// like the index's are still searched, and the index never uses up a
// search's result cap.
func TestMemorySearchSkipsTheLegacyRootIndex(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	s.reg.Remove("memory_write")
	refreshModelFacingCaches(s)
	if err := os.MkdirAll(filepath.Join(scope, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"MEMORY.md":            "- [p](p.md) — opaque-needle\n",
		"MEMORY.md-1-notes.md": "opaque-needle\n",
		"memory.md-notes.md":   "opaque-needle\n",
		"p.md":                 "---\ndescription: d\n---\nopaque-needle\n",
		"sub/MEMORY.md":        "opaque-needle\n",
	} {
		if err := os.WriteFile(filepath.Join(scope, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	search := func(extra map[string]any) string {
		t.Helper()
		args := map[string]any{"scope": "personal", "pattern": "opaque-needle"}
		maps.Copy(args, extra)
		res := memoryExec(t, s, "memory_search", args)
		if res.IsError {
			t.Fatalf("%v: %+v", extra, res)
		}
		return res.Output
	}
	files := []string{"MEMORY.md-1-notes.md", "memory.md-notes.md", "p.md", filepath.Join("sub", "MEMORY.md")}
	if got := strings.Split(search(map[string]any{"output_mode": "files_with_matches"}), "\n"); !slices.Equal(got, files) {
		t.Fatalf("files: got %q, want %q", got, files)
	}
	if got := search(map[string]any{"output_mode": "count"}); got != strings.Join(files, ":1\n")+":1" {
		t.Fatalf("count: %q", got)
	}
	if got := search(map[string]any{"output_mode": "content", "context_lines": 1}); strings.Contains(got, "[p](p.md)") {
		t.Fatalf("content: root index reported: %q", got)
	}
	capped := files[0] + "\n\n[results truncated at 1; narrow the path or glob_filter, or raise max_results]"
	if got := search(map[string]any{"output_mode": "files_with_matches", "max_results": float64(1)}); got != capped {
		t.Fatalf("capped: got %q, want %q", got, capped)
	}
	if got := search(map[string]any{"path": "MEMORY.md"}); got != "" {
		t.Fatalf("search of the root index itself: %q", got)
	}
	// A confined scope searches one named page (#4137).
	if got := search(map[string]any{"path": "p.md", "output_mode": "files_with_matches"}); got != "p.md" {
		t.Fatalf("search of one named page: %q", got)
	}
	// Naming the index still checks the pattern and the glob's braces.
	for _, bad := range []map[string]any{{"pattern": "["}, {"glob_filter": "{a,b"}} {
		args := map[string]any{"scope": "personal", "pattern": "opaque-needle", "path": "memory.md"}
		maps.Copy(args, bad)
		if res := memoryExec(t, s, "memory_search", args); !res.IsError {
			t.Fatalf("%v over the root index answered %+v", bad, res)
		}
	}
	if err := os.Remove(filepath.Join(scope, "MEMORY.md")); err != nil {
		t.Fatal(err)
	}
	if got := search(map[string]any{"path": "Memory.md"}); got != "" {
		t.Fatalf("search of a missing root index: %q", got)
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
		if got := s.memoryScopeRoot(scope); got != filepath.Dir(want) {
			t.Fatalf("%s root=%q want %q", scope, got, filepath.Dir(want))
		}
		if res := memoryExec(t, s, "memory_write", map[string]any{"scope": scope, "file_path": "mine.md", "when": scope, "content": ""}); res.IsError {
			t.Fatalf("%s write: %s", scope, res.Output)
		}
		if _, err := os.Stat(want); err != nil {
			t.Fatalf("%s page not at %s: %v", scope, want, err)
		}
		env, release, err := s.acquireMemoryEnvironment(scope)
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

// scopeRelativeText names the scope root "." and a path under it by its
// relative path where the text sets them off as a path, and leaves the text
// as it is wherever the match could be part of a longer name.
func TestScopeRelativeText(t *testing.T) {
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
		if got := scopeRelativeText(root, in); got != want {
			t.Errorf("scopeRelativeText(%q) = %q, want %q", in, got, want)
		}
	}
}

// A memory tool's error, and any output returned with it, name the scope
// root's paths relative to it, whichever step produced them.
func TestMemoryToolErrorsAndTheirOutputAreScopeRelative(t *testing.T) {
	t.Parallel()
	stateRoot := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: stateRoot, MemoryProjectID: "fixture-project"}))
	root := filepath.Join(stateRoot, "projects", "fixture-project", "memory")
	cause := errors.New("opaque cause")
	exec := s.scopeRelativeMemoryErrors(func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
		return "rg: " + filepath.Join(root, "missing") + ": No such file", fmt.Errorf("searching %q: %w", root, cause)
	})
	out, err := exec(context.Background(), nil, map[string]any{"scope": "project"})
	if out != "rg: missing: No such file" || err == nil || err.Error() != `searching ".": opaque cause` || !errors.Is(err, cause) {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

func TestMemoryDeleteIdempotentOutcome(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"personal", "project"} {
		for _, state := range []string{"present", "missing_leaf", "missing_parent"} {
			t.Run(scope+"/"+state, func(t *testing.T) {
				s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}))
				env, err := s.openMemoryEnvironment(scope)
				if err != nil {
					t.Fatal(err)
				}
				relative := "page"
				if state == "missing_parent" {
					relative = "absent-parent/page"
				}
				path := filepath.Join(env.WorkingDirectory(), relative)
				if state == "present" {
					if err := os.WriteFile(path, []byte("opaque-delete-outcome-3730"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				res := memoryExec(t, s, "memory_delete", map[string]any{"scope": scope, "file_path": relative})
				if res.IsError {
					t.Fatal(res.Output)
				}
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("file remains after delete: %v", err)
				}
			})
		}
	}
}

// Deleting a page removes the directories it leaves empty, up to but never
// including the scope root, since no memory tool can remove a directory. A
// directory still holding anything, a dot file included, is kept, and so is
// an empty one named by the delete of a file that is not there.
func TestMemoryDeletePrunesEmptiedDirectories(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"personal", "project"} {
		t.Run(scope, func(t *testing.T) {
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}))
			env, err := s.openMemoryEnvironment(scope)
			if err != nil {
				t.Fatal(err)
			}
			root := env.WorkingDirectory()
			for _, rel := range []string{"lone/nested/page.md", "kept/sub/page.md", "kept/other.md", "hidden/sub/page.md", "hidden/.keep", "top.md"} {
				path := filepath.Join(root, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("opaque-prune-4176"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, rel := range []string{"lone/nested/page.md", "kept/sub/page.md", "hidden/sub/page.md", "top.md"} {
				if res := memoryExec(t, s, "memory_delete", map[string]any{"scope": scope, "file_path": rel}); res.IsError {
					t.Fatal(res.Output)
				}
			}
			for _, rel := range []string{"lone", "kept/sub", "hidden/sub"} {
				if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); !os.IsNotExist(err) {
					t.Fatalf("emptied directory %s remains: %v", rel, err)
				}
			}
			// Deleting a missing file is a no-op: an empty directory it names stays.
			if err := os.Mkdir(filepath.Join(root, "empty"), 0o700); err != nil {
				t.Fatal(err)
			}
			if res := memoryExec(t, s, "memory_delete", map[string]any{"scope": scope, "file_path": "empty/missing.md"}); res.IsError {
				t.Fatal(res.Output)
			}
			for _, rel := range []string{".", "kept/other.md", "hidden/.keep", "empty"} {
				if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
					t.Fatalf("%s removed: %v", rel, err)
				}
			}
		})
	}
}

// The native tool must not read a page's body merely to delete it.
func TestMemoryDeleteUnreadable(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"personal", "project"} {
		t.Run(scope, func(t *testing.T) {
			s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir(), MemoryProjectID: "fixture-project"}))
			env, err := s.openMemoryEnvironment(scope)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(env.WorkingDirectory(), "unreadable")
			if err := os.WriteFile(path, []byte("opaque-unreadable-374"), 0o000); err != nil {
				t.Fatal(err)
			}
			if os.Getuid() != 0 {
				if _, err := os.ReadFile(path); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("fixture is not unreadable: %v", err)
				}
			}
			key := s.resolveFilePath(path)
			s.readFilesMu.RLock()
			trackedBefore := s.readHistory.WasRead(key)
			s.readFilesMu.RUnlock()
			if trackedBefore {
				t.Fatal("unreadable fixture already tracked as read")
			}
			result := memoryExec(t, s, "memory_delete", map[string]any{"scope": scope, "file_path": "unreadable"})
			if result.IsError {
				t.Fatal(result.Output)
			}
			s.readFilesMu.RLock()
			trackedAfter := s.readHistory.WasRead(key)
			s.readFilesMu.RUnlock()
			if trackedAfter {
				t.Fatal("deletion tracked unreadable page as read")
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("page not removed: %v", err)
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
	quoted := "see " + filepath.Join(s.memoryScopeRoot("personal"), "sub", "page.md")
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

func TestMemorySearchPathsQuotedFilenames(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{MemoryStateRoot: t.TempDir()}))
	name := "sub\nquoted/page\n.md"
	memorySeedSearchPath(t, s, "personal", name, "opaque-quoted-hit\n")
	for _, path := range []string{"sub\nquoted", name} {
		res := memoryExec(t, s, "memory_search", map[string]any{"scope": "personal", "path": path, "pattern": "opaque-quoted-hit", "output_mode": "files_with_matches"})
		var got string
		if res.IsError || json.Unmarshal([]byte(res.Output), &got) != nil || got != name {
			t.Fatalf("quoted search path=%q: %+v decoded=%q", path, res, got)
		}
		read := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": got})
		if read.IsError || !strings.Contains(read.Output, "opaque-quoted-hit") {
			t.Fatalf("read quoted result: %+v", read)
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
	memoryEvalWrite(t, filepath.Join(s.memoryScopeRoot(scope), name), body)
}
