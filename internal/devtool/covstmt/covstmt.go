// Package covstmt counts statements in a Go coverage profile. It is the one
// definition of that count in the repo: coverage-floor.sh and the other shell
// coverage runners invoke it through the `evener-dev dev covstmt` subcommand, so
// the numbers the scripts report and the numbers these tests pin can never
// drift apart.
//
// Two properties are the heart of the algorithm:
//
//   - Blocks are deduped BY POSITION. A -coverpkg run emits the same block once
//     per test binary, so summing raw lines multiplies the denominator.
//   - A block counts as covered if ANY occurrence hit it. That is what makes it
//     valid to concatenate several profiles — the per-binary duplicates of one
//     run, or the test-track and fuzz-track profiles of the same package — and
//     count the union by reading the concatenation.
package covstmt

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// blockLine matches a single Go coverage profile block line:
//
//	file.go:startLine.startCol,endLine.endCol stmtCount count
//
// The file path is matched non-greedily; the trailing position and count fields
// are unambiguous since they are digits and dots.
var blockLine = regexp.MustCompile(`^(.+?):(\d+)\.(\d+),(\d+)\.(\d+) (\d+) (\d+)$`)

// Block is one coverage block after position dedup: the file and position span
// it covers, its statement count, and whether ANY occurrence of its position was
// hit. It is the per-block view of the same parse StmtCounts folds into two
// totals; the gaps report (coverage-gaps.sh, via `evener-dev dev covstmt --gaps`)
// ranks these rather than inventing a second parser.
type Block struct {
	File      string
	StartLine int
	StartCol  int
	EndLine   int
	EndCol    int
	StmtCount int
	Covered   bool
}

// blockPos is the dedup identity of a block: the whole (file, start, end)
// position, since the same position in two files is two blocks.
type blockPos struct {
	file                                 string
	startLine, startCol, endLine, endCol int
}

// blockEntry is what every occurrence of one position folds into.
type blockEntry struct {
	stmtCount int
	covered   bool
}

// parseProfile reads a Go coverage profile into seen, deduped by position and
// covered if any occurrence was hit. Lines that are not blocks (the mode
// header, blank lines) are skipped.
func parseProfile(r io.Reader, seen map[blockPos]blockEntry) error {
	scanner := bufio.NewScanner(r)
	const bufSize = 1 << 20 // 1 MiB
	scanner.Buffer(make([]byte, bufSize), bufSize)

	fields := [...]string{"start line", "start column", "end line", "end column", "stmt count", "count"}
	for scanner.Scan() {
		// Trimmed, so a CRLF profile's blocks are not silently skipped.
		m := blockLine.FindStringSubmatch(strings.TrimSpace(scanner.Text()))
		if m == nil {
			continue
		}
		// A number out of range fails the parse: carried on as zero, it could
		// merge two positions into one and change the total silently.
		var n [len(fields)]int
		for i, field := range fields {
			v, err := strconv.Atoi(m[i+2])
			if err != nil {
				return fmt.Errorf("covstmt: parsing %s %q: %w", field, m[i+2], err)
			}
			n[i] = v
		}
		key := blockPos{file: m[1], startLine: n[0], startCol: n[1], endLine: n[2], endCol: n[3]}
		seen[key] = blockEntry{stmtCount: n[4], covered: n[5] > 0 || seen[key].covered}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("covstmt: scanning profile: %w", err)
	}
	return nil
}

// count sums the statements of blocks.
func count(seen map[blockPos]blockEntry) (covered, total int) {
	for _, e := range seen {
		total += e.stmtCount
		if e.covered {
			covered += e.stmtCount
		}
	}
	return covered, total
}

// StmtCounts opens the coverage profile at path and reports the covered and
// total statement counts. A missing or unreadable file is an error rather
// than a silent zero.
func StmtCounts(path string) (covered, total int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = f.Close() }()
	return StmtCountsReader(f)
}

// StmtCountsReader parses a Go coverage profile from r and reports the covered
// and total statement counts.
func StmtCountsReader(r io.Reader) (covered, total int, err error) {
	seen := make(map[blockPos]blockEntry)
	if err := parseProfile(r, seen); err != nil {
		return 0, 0, err
	}
	covered, total = count(seen)
	return covered, total, nil
}

// StmtCountsUnion counts several profiles as one: a block is deduped by
// position across all of them and counts as covered if ANY profile hit it —
// the same arithmetic as concatenating the files, without the concatenation.
// That matters because a profile whose final line lacks a newline would fuse
// with the next profile's header under plain concatenation, and the parser
// would skip both lines and silently drop a block.
func StmtCountsUnion(paths []string) (covered, total int, err error) {
	seen, err := unionProfiles(paths)
	if err != nil {
		return 0, 0, err
	}
	covered, total = count(seen)
	return covered, total, nil
}

// unionProfiles merges the profiles at paths into one set of blocks.
func unionProfiles(paths []string) (map[blockPos]blockEntry, error) {
	seen := make(map[blockPos]blockEntry)
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		err = parseProfile(f, seen)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
	}
	return seen, nil
}

// Count is a covered and total statement count.
type Count struct {
	Covered, Total int
}

// PackageCounts counts several profiles as one, as StmtCountsUnion does, and
// splits the result by the import path each block's file is in.
func PackageCounts(paths []string) (map[string]Count, error) {
	seen, err := unionProfiles(paths)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]Count)
	for k, e := range seen {
		c := counts[path.Dir(k.file)]
		c.Total += e.stmtCount
		if e.covered {
			c.Covered += e.stmtCount
		}
		counts[path.Dir(k.file)] = c
	}
	return counts, nil
}

// Blocks opens the coverage profile at path and returns its deduped blocks in
// a stable (file, start line, end line) order. A missing or unreadable file is
// an error rather than a silent empty list.
func Blocks(path string) ([]Block, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return BlocksReader(f)
}

// BlocksReader parses a Go coverage profile from r and returns its deduped
// blocks. It is the per-block companion to StmtCountsReader, built on the same
// parse so the two can never disagree about what a block is or whether it is
// covered.
func BlocksReader(r io.Reader) ([]Block, error) {
	seen := make(map[blockPos]blockEntry)
	if err := parseProfile(r, seen); err != nil {
		return nil, err
	}
	out := make([]Block, 0, len(seen))
	for p, e := range seen {
		out = append(out, Block{
			File:      p.file,
			StartLine: p.startLine,
			StartCol:  p.startCol,
			EndLine:   p.endLine,
			EndCol:    p.endCol,
			StmtCount: e.stmtCount,
			Covered:   e.covered,
		})
	}
	// Order by the full position, columns included: blocks can share a file and
	// line span and differ only in a column.
	slices.SortFunc(out, func(a, b Block) int {
		return cmp.Or(
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.StartLine, b.StartLine),
			cmp.Compare(a.StartCol, b.StartCol),
			cmp.Compare(a.EndLine, b.EndLine),
			cmp.Compare(a.EndCol, b.EndCol),
		)
	})
	return out, nil
}
