package filetool

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
)

func TestS3Cov_FormatDirListing(t *testing.T) {
	t.Parallel()

	t.Run("markers and full-count footer", func(t *testing.T) {
		t.Parallel()
		r := listDirResult{
			Entries: []execenv.DirEntry{
				{Name: "dir", IsDir: true},
				{Name: "link", IsSymlink: true, Size: 3},
				{Name: "prog", IsExec: true, Size: 9},
				{Name: "plain.txt", Size: 12},
			},
			Total: 4,
		}
		got := formatDirListing(r)
		for _, want := range []string{"dir/", "link@", "prog*", "plain.txt\t12", "4 entries"} {
			if !strings.Contains(got, want) {
				t.Errorf("listing missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("control character name stays on one line", func(t *testing.T) {
		t.Parallel()
		// A newline in a name is written as a JSON string, as grep and glob
		// write it (#4156), so the entry never splits into two.
		got := formatDirListing(listDirResult{
			Entries: []execenv.DirEntry{{Name: "bad\nname.md", Size: 1}, {Name: "sub\ndir", IsDir: true}},
			Total:   2,
		})
		if want := "\"bad\\nname.md\"\t1\n\"sub\\ndir\"/\n\n2 entries"; got != want {
			t.Fatalf("listing = %q, want %q", got, want)
		}
		// The page budget sizes the quoted name, never the shorter raw one.
		ctrl := execenv.DirEntry{Name: "\x01\x02\x03\x04\x05\x06", Size: 1}
		if line := formatDirListing(listDirResult{Entries: []execenv.DirEntry{ctrl}}); dirEntrySize(ctrl) < len(strings.SplitN(line, "\n", 2)[0])+1 {
			t.Fatalf("dirEntrySize(%q) = %d, under its rendered line %q", ctrl.Name, dirEntrySize(ctrl), line)
		}
		// A colon is ordinary here too: list_dir has no following field a
		// colon could blur, so its output stays a usable path (#4526).
		colon := formatDirListing(listDirResult{Entries: []execenv.DirEntry{{Name: "a:1:b.md", Size: 1}}})
		if !strings.HasPrefix(colon, "a:1:b.md\t1\n") {
			t.Fatalf("colon listing = %q, want the raw name", colon)
		}
	})

	t.Run("truncated footer", func(t *testing.T) {
		t.Parallel()
		got := formatDirListing(listDirResult{
			Entries:   []execenv.DirEntry{{Name: "a"}},
			Total:     10,
			Returned:  1,
			Offset:    0,
			Truncated: true,
		})
		if !strings.Contains(got, "1 of 10 entries") || !strings.Contains(got, "list_dir(offset=1)") {
			t.Fatalf("truncated footer wrong:\n%s", got)
		}
	})

	t.Run("offset footer", func(t *testing.T) {
		t.Parallel()
		got := formatDirListing(listDirResult{
			Entries:  []execenv.DirEntry{{Name: "a"}},
			Total:    10,
			Returned: 1,
			Offset:   5,
		})
		if !strings.Contains(got, "1 of 10 entries (offset 5)") {
			t.Fatalf("offset footer wrong:\n%s", got)
		}
	})
}

func TestS3Cov_PaginateDirEntries(t *testing.T) {
	t.Parallel()

	entries := make([]execenv.DirEntry, 5)
	for i := range entries {
		entries[i] = execenv.DirEntry{Name: string(rune('a' + i))}
	}

	// Offset past the end yields an empty non-nil page.
	r := paginateDirEntries("p", entries, 100, 0)
	if r.Returned != 0 || r.Entries == nil || r.Truncated {
		t.Fatalf("offset-past-end: %+v", r)
	}

	// A small limit truncates.
	r = paginateDirEntries("p", entries, 0, 2)
	if r.Returned != 2 || !r.Truncated {
		t.Fatalf("limited page: %+v", r)
	}

	// Negative offset normalizes to 0.
	r = paginateDirEntries("p", entries, -3, 0)
	if r.Offset != 0 || r.Returned != 5 {
		t.Fatalf("negative offset: %+v", r)
	}
}

// An entry larger than the whole character budget is still returned as the
// page's first entry, so a page never comes back empty while entries remain.
func TestPaginateDirEntriesReturnsAnEntryLargerThanTheBudget(t *testing.T) {
	t.Parallel()
	entries := []execenv.DirEntry{{Name: strings.Repeat("x", listDirCharBudget)}, {Name: "tail"}}
	got := paginateDirEntries(".", entries, 0, 0)
	if len(got.Entries) != 1 || got.Entries[0].Name != entries[0].Name || !got.Truncated {
		t.Fatalf("page = %+v, want the oversized first entry alone and truncated", got)
	}
}

func TestFormatDirListingHitWalkCapOffersNextPageAtEveryDepth(t *testing.T) {
	t.Parallel()
	entries := []execenv.DirEntry{{Name: "a.txt", Size: 1}, {Name: "b.txt", Size: 1}}
	for _, depth := range []int{1, 3} {
		out := formatDirListing(listDirResult{
			Entries:         entries,
			Returned:        2,
			Offset:          0,
			Depth:           depth,
			ToolName:        "list_directory",
			WalkTruncatedAt: 2,
			HitWalkCap:      true,
		})
		_, footer, _ := strings.Cut(out, "\n\n")
		if !strings.Contains(footer, "list_directory(offset=2)") {
			t.Fatalf("HitWalkCap footer at depth=%d must offer list_directory(offset=2), got:\n%s", depth, footer)
		}
		if strings.Contains(footer, "list_dir(") {
			t.Fatalf("HitWalkCap footer at depth=%d leaked canonical list_dir name:\n%s", depth, footer)
		}
	}
}
