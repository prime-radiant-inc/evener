package filetool

import (
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
)

func TestPaginateDirEntries(t *testing.T) {
	t.Parallel()
	entries := []execenv.DirEntry{
		{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}, {Name: "e"},
	}

	// First page of 2 of 5: truncated, total reported so the agent knows more exists.
	r := paginateDirEntries("/x", entries, 0, 2)
	if r.Path != "/x" || r.Total != 5 || r.Returned != 2 || len(r.Entries) != 2 || !r.Truncated || r.Offset != 0 {
		t.Fatalf("first page = %+v", r)
	}
	if r.Entries[0].Name != "a" || r.Entries[1].Name != "b" {
		t.Fatalf("first page entries = %+v", r.Entries)
	}

	// Middle page via offset.
	r = paginateDirEntries("/x", entries, 2, 2)
	if r.Returned != 2 || r.Entries[0].Name != "c" || !r.Truncated {
		t.Fatalf("offset page = %+v", r)
	}

	// Last page: exactly reaches the end, not truncated.
	r = paginateDirEntries("/x", entries, 4, 2)
	if r.Returned != 1 || r.Entries[0].Name != "e" || r.Truncated {
		t.Fatalf("last page = %+v", r)
	}

	// Offset past the end: empty page, not truncated.
	r = paginateDirEntries("/x", entries, 10, 2)
	if r.Returned != 0 || r.Truncated {
		t.Fatalf("past-end page = %+v", r)
	}

	// Unset limit (0, as strict-schema providers send) applies the default cap;
	// a small dir is returned whole and untruncated.
	r = paginateDirEntries("/x", entries, 0, 0)
	if r.Returned != 5 || r.Truncated {
		t.Fatalf("default-limit page = %+v", r)
	}
}

func TestFormatDirListing(t *testing.T) {
	t.Parallel()
	entries := []execenv.DirEntry{
		{Name: "alpha", Size: 10},
		{Name: "sub", IsDir: true},
		{Name: "link", IsSymlink: true, Size: 7},
		{Name: "run", IsExec: true, Size: 99},
		{Name: "zeta", Size: 2048},
	}

	// A whole small directory renders like ls -F: one entry per line, with a type
	// sigil — '/' for directories, '@' for symlinks, '*' for executables — files
	// show their size, and there is no JSON scaffolding.
	out := formatDirListing(paginateDirEntries("/d", entries, 0, 0))
	if strings.Contains(out, "{") || strings.Contains(out, `"name"`) || strings.Contains(out, "is_dir") {
		t.Fatalf("listing must be plain text, not JSON:\n%s", out)
	}
	if !strings.Contains(out, "sub/") {
		t.Fatalf("directory entry must end with a slash:\n%s", out)
	}
	if !strings.Contains(out, "link@\t7") {
		t.Fatalf("symlink entry must carry an @ sigil:\n%s", out)
	}
	if !strings.Contains(out, "run*\t99") {
		t.Fatalf("executable entry must carry a * sigil:\n%s", out)
	}
	if !strings.Contains(out, "alpha\t10") || !strings.Contains(out, "zeta\t2048") {
		t.Fatalf("plain file entry must show name and size with no sigil:\n%s", out)
	}
	if !strings.Contains(out, "5 entries") {
		t.Fatalf("a complete listing reports the total count:\n%s", out)
	}

	// A truncated page reports the count and how to fetch the next page.
	many := make([]execenv.DirEntry, 50)
	for i := range many {
		many[i] = execenv.DirEntry{Name: fmt.Sprintf("f%02d", i)}
	}
	out = formatDirListing(paginateDirEntries("/d", many, 0, 10))
	if !strings.Contains(out, "10 of 50 entries") || !strings.Contains(out, "offset=10") {
		t.Fatalf("truncated listing must report count and next offset:\n%s", out)
	}
}

func TestPaginateDirEntriesStaysUnderToolCap(t *testing.T) {
	t.Parallel()
	// list_dir's tool-output cap (registry defaultToolLimit) — the marshalled page
	// must stay under it so the generic char truncator never guts the entries array.
	const toolCap = 20_000

	// A large directory of realistically-named entries whose full listing would
	// blow past the cap many times over.
	var entries []execenv.DirEntry
	for range 5000 {
		entries = append(entries, execenv.DirEntry{Name: "some-package-binary-name-" + strings.Repeat("x", 12), Size: 12345})
	}

	// Even with no caller limit (the strict-zero default), the page is bounded by a
	// record budget: returned < total, truncated true, and at least one entry.
	r := paginateDirEntries("/usr/bin", entries, 0, 0)
	if r.Total != 5000 {
		t.Fatalf("total = %d, want 5000", r.Total)
	}
	if !r.Truncated || r.Returned >= r.Total || r.Returned == 0 {
		t.Fatalf("budget-bounded page = {returned:%d total:%d truncated:%v}, want a bounded non-empty prefix", r.Returned, r.Total, r.Truncated)
	}
	out := formatDirListing(r)
	if len(out) > toolCap {
		t.Fatalf("rendered page is %d chars, exceeds the %d tool cap — would be middle-truncated", len(out), toolCap)
	}

	// Paging from the returned offset advances through the directory.
	next := paginateDirEntries("/usr/bin", entries, r.Returned, 0)
	if next.Offset != r.Returned || next.Returned == 0 || next.Entries[0].Name == "" {
		t.Fatalf("second page = {offset:%d returned:%d}, want continuation", next.Offset, next.Returned)
	}
}

// TestDefListDirLimitProseMatchesEnforcedDefault pins list_dir's advertised
// default limit to the constant the handler enforces: a model sizing an
// explicit limit against the advertised default must not work from a wrong
// cap, and the char-budget effect that makes ~500 the typical page must not
// masquerade as the enforced ceiling.
func TestDefListDirLimitProseMatchesEnforcedDefault(t *testing.T) {
	t.Parallel()
	def := tool.DefListDir()
	props, ok := def.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("list_dir properties = %T, want map[string]any", def.Parameters["properties"])
	}
	limit, ok := props["limit"].(map[string]any)
	if !ok {
		t.Fatalf("list_dir missing limit property; got properties: %v", props)
	}
	if deflt, ok := limit["default"].(int); !ok || deflt != defaultListDirLimit {
		t.Errorf("list_dir limit default = %v (%T), want enforced default %d", limit["default"], limit["default"], defaultListDirLimit)
	}
}
