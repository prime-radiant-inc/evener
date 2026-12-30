package filetool

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
)

const (
	// defaultListDirLimit caps how many entries a list_dir call returns when the
	// caller gives no limit. The char budget below usually binds first on a large
	// directory; this is the ceiling for a directory of very short names.
	defaultListDirLimit = 1000
	// listDirCharBudget bounds the rendered listing so it stays well under list_dir's
	// tool-output char cap (registry defaultToolLimit, 20k) and never trips the
	// generic middle-truncator. list_dir is ls: truncation drops whole trailing
	// records, in record units, with an accurate count — not characters from the
	// middle.
	listDirCharBudget = 16_000
)

// listDirResult is a bounded page of directory entries plus the totals an agent
// needs to decide whether to page further or narrow the path/depth. It is
// rendered to plain text by formatDirListing.
type listDirResult struct {
	Path      string
	Entries   []execenv.DirEntry
	Total     int
	Returned  int
	Offset    int
	Truncated bool
	ToolName  string
	Depth     int
	// WalkTruncatedAt is the entry-visit cap that stopped the listing's walk
	// short of the whole requested subtree (#2375), 0 when the walk enumerated
	// everything. While set, Total is a lower bound — how far the walk got —
	// not the subtree's size, so the footer reports the cap instead of an
	// exhaustive total.
	WalkTruncatedAt int
	// HitWalkCap marks that maxListDirWalkEntries clamped the walk rather than
	// an ordinary page limit or rendered character budget.
	HitWalkCap bool
}

// dirEntrySize over-estimates an entry's rendered line length (name as
// formatDirListing writes it, an optional slash or tab-separated size, and a
// newline) so the running budget keeps the rendered listing under the cap.
func dirEntrySize(e execenv.DirEntry) int {
	return execenv.DirEntryRenderSize(e)
}

// formatDirListing renders a page as plain text, ls-style: one entry per line,
// directories suffixed with "/", files shown as "name\tsize", followed by a count
// footer that says how to page when the listing is truncated.
func formatDirListing(r listDirResult) string {
	var b strings.Builder
	for i, e := range r.Entries {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(execenv.OneLinePath(e.Name))
		switch {
		case e.IsDir:
			b.WriteByte('/')
		case e.IsSymlink:
			b.WriteByte('@')
		case e.IsExec:
			b.WriteByte('*')
		}
		if !e.IsDir {
			b.WriteByte('\t')
			b.WriteString(strconv.FormatInt(e.Size, 10))
		}
	}
	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	toolName := r.ToolName
	if toolName == "" {
		toolName = "list_dir"
	}
	nextOffset := r.Offset + r.Returned
	// A walk the budget stopped never learned the subtree's true size, so its
	// Total is a lower bound; printing "x of N" with it would read as the
	// exhaustive count the completed-walk footer prints. The cap line says
	// what actually stopped the listing and how to see more.
	switch {
	case r.WalkTruncatedAt > 0:
		switch {
		case r.Truncated:
			fmt.Fprintf(&b, "%d entries (offset %d) — more with %s(offset=%d)", r.Returned, r.Offset, toolName, nextOffset)
		case r.Offset > 0:
			fmt.Fprintf(&b, "%d entries (offset %d)", r.Returned, r.Offset)
		default:
			fmt.Fprintf(&b, "%d entries", r.Returned)
		}
		if r.HitWalkCap {
			if r.Depth > 1 {
				fmt.Fprintf(&b, "\nWalk cap (%d entries) reached; narrow path, reduce depth, or page with %s(offset=%d).", r.WalkTruncatedAt, toolName, nextOffset)
			} else {
				fmt.Fprintf(&b, "\nWalk cap (%d entries) reached; narrow path or page with %s(offset=%d).", r.WalkTruncatedAt, toolName, nextOffset)
			}
		} else {
			fmt.Fprintf(&b, "\nWalk stopped at %d entries (total unenumerated).", r.WalkTruncatedAt)
			if r.Depth > 1 {
				fmt.Fprintf(&b, " Page with %s(offset=%d), narrow the path, or reduce depth.", toolName, nextOffset)
			}
		}
	case r.Truncated:
		fmt.Fprintf(&b, "%d of %d entries (offset %d) — more with %s(offset=%d)", r.Returned, r.Total, r.Offset, toolName, nextOffset)
	case r.Offset > 0:
		fmt.Fprintf(&b, "%d of %d entries (offset %d)", r.Returned, r.Total, r.Offset)
	default:
		fmt.Fprintf(&b, "%d entries", r.Total)
	}
	return b.String()
}

// paginateDirEntries returns the entries starting at offset as a page bounded by
// both limit (entry count; <= 0 applies defaultListDirLimit, matching the
// strict-schema unset-as-zero convention) and listDirCharBudget (marshalled
// size), whichever binds first, and reports the totals. At least one entry is
// always returned when any remain past offset. The page is a non-nil slice so it
// serializes as [] rather than null when empty.
func paginateDirEntries(path string, entries []execenv.DirEntry, offset, limit int) listDirResult {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = defaultListDirLimit
	}
	total := len(entries)
	start := min(offset, total)
	// Cap the pre-allocation to the entries actually available past the offset: a
	// page can never exceed that, so sizing it by the raw (caller-supplied) limit
	// would let a huge limit (e.g. 1e10) allocate an enormous slice and OOM before
	// a single entry is read. The char budget and limit still bound what is filled.
	capHint := limit
	if remaining := total - start; capHint > remaining {
		capHint = remaining
	}
	page := make([]execenv.DirEntry, 0, capHint)
	used := 0
	end := start
	for end < total && len(page) < limit {
		sz := dirEntrySize(entries[end])
		if len(page) > 0 && used+sz > listDirCharBudget {
			break
		}
		page = append(page, entries[end])
		used += sz
		end++
	}
	return listDirResult{
		Path:      path,
		Entries:   page,
		Total:     total,
		Returned:  len(page),
		Offset:    offset,
		Truncated: end < total,
	}
}

// ListDir lists a directory as a bounded page and renders it with
// formatDirListing. toolName is the name the model knows list_dir by for the
// pagination footer; empty falls back to the canonical name.
func ListDir(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any, toolName string) (any, error) {
	path := tool.StringArg(args, "path")
	depth := 1
	if v, ok := args["depth"].(float64); ok && int(v) > 0 {
		depth = int(v)
	}
	offset := 0
	if v, ok := args["offset"].(float64); ok && int(v) > 0 {
		offset = int(v)
	}
	limit := 0
	if v, ok := args["limit"].(float64); ok && int(v) > 0 {
		limit = int(v)
	}
	// Resolved before the budget is built: the budgeted walk has to
	// collect for the same page size paginateDirEntries renders, so an
	// unset limit means defaultListDirLimit in both.
	if limit <= 0 {
		limit = defaultListDirLimit
	}
	var entries []execenv.DirEntry
	var res listDirResult
	switch ld := env.(type) {
	case execenv.DirListBudgeter:
		budget := execenv.NewDirListBudget(offset, limit, listDirCharBudget)
		var err error
		entries, err = ld.ListDirectoryWithBudget(ctx, path, depth, budget)
		if err != nil {
			return nil, err
		}
		// The budgeted walk returns only the page window — the offset
		// prefix was charged and discarded — so the page starts at the
		// window's head while the footer still displays the requested
		// offset, and a completed walk's exhaustive total is what it
		// charged in total, not what it retained.
		res = paginateDirEntries(path, entries, 0, limit)
		res.Offset = offset
		res.WalkTruncatedAt = budget.TruncatedAt()
		res.HitWalkCap = budget.HitWalkCap()
		if res.WalkTruncatedAt == 0 {
			res.Total = budget.Visited()
		}
	default:
		var err error
		entries, err = env.ListDirectory(path, depth)
		if err != nil {
			return nil, err
		}
		res = paginateDirEntries(path, entries, offset, limit)
	}
	if toolName != "" {
		res.ToolName = toolName
	}
	res.Depth = depth
	structuredEntries := res.Entries
	if structuredEntries == nil {
		structuredEntries = []execenv.DirEntry{}
	}
	return tool.StructuredResult{
		Output: formatDirListing(res),
		Value: map[string]any{
			"entries":   structuredEntries,
			"truncated": res.Truncated || res.WalkTruncatedAt > 0,
		},
	}, nil
}
