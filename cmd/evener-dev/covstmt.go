// The covstmt subcommand counts statements in Go coverage profiles for the
// shell coverage runners (coverage-floor.sh, e2e-cover.sh). `--gaps` prints the
// ranking report behind coverage-gaps.sh from the same count, so the two cannot
// disagree about what a block is or whether it is covered.
package dev

import (
	"cmp"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"primeradiant.com/evener/internal/devtool/covstmt"
)

// covstmtMain implements `evener-dev dev covstmt PROFILE...`: one line per profile,
// "covered total" — the shape coverage-floor.sh and e2e-cover.sh read with
// `read -r covered total` for the test, fuzz, and union tracks at once.
func covstmtMain(args []string) int {
	return covstmtRun(args, os.Stdout, os.Stderr)
}

func covstmtRun(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("evener-dev dev covstmt", flag.ContinueOnError)
	fs.SetOutput(stderr)
	gaps := fs.Bool("gaps", false, "report ranked uncovered-statement gaps for one profile")
	union := fs.Bool("union", false, "count PROFILE... as ONE profile: per-position dedup, any-hit union")
	packages := fs.Bool("packages", false, "count PROFILE... as ONE profile, one line per Go package")
	by := fs.String("by", "package", "gaps grouping: package or file")
	top := fs.Int("top", 25, "gaps: show at most this many rows")
	zero := fs.Bool("zero", false, "gaps: only wholly-uncovered units")
	in := fs.String("in", "", "gaps: list uncovered blocks inside files matching this substring")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "usage: evener-dev dev covstmt PROFILE [PROFILE ...]")
		_, _ = fmt.Fprintln(stderr, "  prints \"covered total\" per profile, one line each")
		_, _ = fmt.Fprintln(stderr, "  --union  print ONE line counting all PROFILEs as a per-position union")
		_, _ = fmt.Fprintln(stderr, "  --packages  the same union, one \"package covered total\" line per Go package")
		_, _ = fmt.Fprintln(stderr, "  --gaps  rank where the profile's uncovered statements are (one PROFILE)")
		_, _ = fmt.Fprintln(stderr, "          --by package|file  --top N  --zero  --in SUBSTRING")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// The gaps-only flags have no meaning in count mode. Silently ignoring them
	// would let a forgotten --gaps print counts where the caller expected a
	// ranking, so a stray one is a usage error rather than a no-op.
	if !*gaps {
		var stray []string
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "by", "top", "zero", "in":
				stray = append(stray, "--"+f.Name)
			}
		})
		if len(stray) > 0 {
			slices.Sort(stray)
			_, _ = fmt.Fprintf(stderr, "evener-dev dev covstmt: --gaps is required for %s\n", strings.Join(stray, ", "))
			fs.Usage()
			return 2
		}
	}
	if (*gaps && *union) || (*gaps && *packages) || (*union && *packages) {
		_, _ = fmt.Fprintln(stderr, "evener-dev dev covstmt: --union, --packages and --gaps are mutually exclusive")
		fs.Usage()
		return 2
	}
	profiles := fs.Args()
	// The count mode takes one or more profiles; --gaps is a single profile's
	// ranking, so more than one is a usage error.
	if len(profiles) == 0 || (*gaps && len(profiles) != 1) {
		fs.Usage()
		return 2
	}
	if *gaps {
		return covstmtGapsRun(profiles[0], *by, *top, *zero, *in, stdout, stderr)
	}
	if *union {
		// One line for the whole set: a block deduped by position across every
		// profile, covered if ANY hit it. This replaces concatenating the files
		// and counting the concatenation, so a profile whose last line lacks a
		// newline cannot fuse with the next profile's header and drop a block.
		covered, total, err := covstmt.StmtCountsUnion(profiles)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "evener-dev dev covstmt: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "%d %d\n", covered, total)
		return 0
	}
	if *packages {
		counts, err := covstmt.PackageCounts(profiles)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "evener-dev dev covstmt: %v\n", err)
			return 1
		}
		for _, pkg := range slices.Sorted(maps.Keys(counts)) {
			_, _ = fmt.Fprintf(stdout, "%s %d %d\n", pkg, counts[pkg].Covered, counts[pkg].Total)
		}
		return 0
	}
	var lines []string
	// Count every profile before printing any line: stdout is all-or-nothing,
	// so a consumer reading N lines for N profiles either gets all N or
	// nothing plus a non-zero exit. Emitting as it counts would hand a
	// partial line set to a `read` that cannot tell it was short.
	for _, p := range profiles {
		covered, total, err := covstmt.StmtCounts(p)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "evener-dev dev covstmt: %s: %v\n", p, err)
			return 1
		}
		lines = append(lines, fmt.Sprintf("%d %d", covered, total))
	}
	for _, line := range lines {
		_, _ = fmt.Fprintln(stdout, line)
	}
	return 0
}

// covstmtGapsRun prints the ranking report behind
// scripts/coverage/coverage-gaps.sh.
func covstmtGapsRun(profile, by string, top int, zeroOnly bool, inPattern string, stdout, stderr io.Writer) int {
	if by != "package" && by != "file" {
		_, _ = fmt.Fprintf(stderr, "evener-dev dev covstmt: --by must be package or file (got %s)\n", by)
		return 2
	}
	if top < 0 {
		// A negative count is a typo, not "show nothing": clamping it to zero
		// would exit 0 with an empty report, which reads as a clean run. Reject
		// it like any other unusable flag value, so the caller sees the mistake.
		_, _ = fmt.Fprintf(stderr, "evener-dev dev covstmt: --top must not be negative (got %d)\n", top)
		return 2
	}
	blocks, err := covstmt.Blocks(profile)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "evener-dev dev covstmt: %s: %v\n", profile, err)
		return 1
	}
	if inPattern != "" {
		gapsIn(blocks, inPattern, top, stdout)
		return 0
	}
	gapsAggregate(blocks, by, top, zeroOnly, stdout)
	return 0
}

// gapsIn lists the uncovered BLOCKS inside files matching pattern, biggest
// first, so a file with a known gap turns straight into a list of line ranges
// to go read. Aggregates say which file to work on; this says where in it.
func gapsIn(blocks []covstmt.Block, pattern string, top int, w io.Writer) {
	type row struct {
		ns        int
		file      string
		startLine int
		endLine   int
	}
	var rows []row
	total := 0
	for _, b := range blocks {
		if b.Covered || !strings.Contains(b.File, pattern) {
			continue
		}
		rows = append(rows, row{ns: b.StmtCount, file: b.File, startLine: b.StartLine, endLine: b.EndLine})
		total += b.StmtCount
	}
	// Every field descending, so ties are totally ordered and the output is
	// stable.
	slices.SortFunc(rows, func(a, b row) int {
		if c := cmp.Compare(b.ns, a.ns); c != 0 {
			return c
		}
		if c := cmp.Compare(b.file, a.file); c != 0 {
			return c
		}
		if c := cmp.Compare(b.startLine, a.startLine); c != 0 {
			return c
		}
		return cmp.Compare(b.endLine, a.endLine)
	})
	if len(rows) == 0 {
		_, _ = fmt.Fprintf(w, "no uncovered blocks in files matching %q\n", pattern)
		return
	}
	_, _ = fmt.Fprintf(w, "%8s  %s\n", "STMTS", "location")
	for i, r := range rows {
		if i >= top {
			break
		}
		_, _ = fmt.Fprintf(w, "%8d  %s:%d-%d\n", r.ns, r.file, r.startLine, r.endLine)
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintf(w, "showing %d of %d uncovered blocks (%d statements) in files matching %q\n",
		min(top, len(rows)), len(rows), total, pattern)
}

// gapsAggregate ranks packages (or files) by their UNCOVERED statement count,
// not by percentage: a 40%-covered file holding 12 statements is noise next to
// a 90%-covered one holding 900.
func gapsAggregate(blocks []covstmt.Block, by string, top int, zeroOnly bool, w io.Writer) {
	type unit struct {
		covered int
		total   int
	}
	units := make(map[string]*unit)
	for _, b := range blocks {
		name := b.File
		if by != "file" {
			name = packageOf(b.File)
		}
		u := units[name]
		if u == nil {
			u = &unit{}
			units[name] = u
		}
		u.total += b.StmtCount
		if b.Covered {
			u.covered += b.StmtCount
		}
	}

	type row struct {
		missing int
		total   int
		covered int
		name    string
	}
	var rows []row
	grandMissing, grandTotal := 0, 0
	for name, u := range units {
		missing := u.total - u.covered
		grandMissing += missing
		grandTotal += u.total
		if missing == 0 {
			continue
		}
		if zeroOnly && u.covered != 0 {
			continue
		}
		rows = append(rows, row{missing: missing, total: u.total, covered: u.covered, name: name})
	}
	slices.SortFunc(rows, func(a, b row) int {
		if c := cmp.Compare(b.missing, a.missing); c != 0 {
			return c
		}
		if c := cmp.Compare(b.total, a.total); c != 0 {
			return c
		}
		if c := cmp.Compare(b.covered, a.covered); c != 0 {
			return c
		}
		return cmp.Compare(b.name, a.name)
	})

	_, _ = fmt.Fprintf(w, "%8s %8s %8s  %s\n", "MISSING", "total", "cov%", by)
	for i, r := range rows {
		if i >= top {
			break
		}
		_, _ = fmt.Fprintf(w, "%8d %8d %7.1f%%  %s\n", r.missing, r.total, pctOf(r.covered, r.total), r.name)
	}
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintf(w, "showing %d of %d %ss with gaps; %d uncovered of %d statements overall (%.1f%%)\n",
		min(top, len(rows)), len(rows), by, grandMissing, grandTotal, pctOf(grandTotal-grandMissing, grandTotal))
}

// packageOf is the directory containing a
// file, or the file path itself when it has no slash (so a top-level profile
// path groups as its own package rather than under ".").
func packageOf(file string) string {
	if dir, _, ok := strings.CutLast(file, "/"); ok {
		return dir
	}
	return file
}

// pctOf is covered as a percentage of total, and 0 of nothing.
func pctOf(covered, total int) float64 {
	if total == 0 {
		return 0
	}
	return 100.0 * float64(covered) / float64(total)
}
