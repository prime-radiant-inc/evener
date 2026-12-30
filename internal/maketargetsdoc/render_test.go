package main

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/maketargetsdoc/makefile"
)

// TestRenderWideTableForTargetsWithFields is the populated shape: a target
// carrying all four structured fields renders as one row of the six-column
// wide table, command wrapped in backticks as `make <name>`, with the
// summary in the second column (ruling R25 — spec §3's own example predates
// it and shows five).
func TestRenderWideTableForTargetsWithFields(t *testing.T) {
	targets := []makefile.Target{{
		Name:      "lint",
		Summary:   "Go lint, formatting, tagged floors, generated outputs, and secrets.",
		Proves:    "TOML naming; gofmt over every tracked .go file.",
		Trigger:   "required CI; local pre-merge.",
		Requires:  "golangci-lint, gitleaks.",
		FailsWhen: "any member of LINT_TARGETS exits nonzero.",
	}}
	got := Render(targets)
	want := "| Command | Summary | What it proves | Trigger | Requires | Fails when |\n" +
		"| --- | --- | --- | --- | --- | --- |\n" +
		"| `make lint` | Go lint, formatting, tagged floors, generated outputs, and secrets. | TOML naming; gofmt over every tracked .go file. | required CI; local pre-merge. | golangci-lint, gitleaks. | any member of LINT_TARGETS exits nonzero. |"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestRenderWideTablePublishesTheSummary is ruling R25's regression guard,
// stated on its own rather than left implicit in the shape assertion above.
// Before R25 the wide table carried only the four structured fields, so a
// gate target's summary reached no doc and lint-generated could not see it
// drift: mutating coverage-floor's summary left every generated region
// byte-identical and `make lint` passed. Keep the summary in a published
// column, or that hole reopens for every fielded target in the repository.
func TestRenderWideTablePublishesTheSummary(t *testing.T) {
	targets := []makefile.Target{{
		Name:    "coverage-floor",
		Summary: "The repo's one coverage ratchet.",
		Proves:  "Per-module statement coverage against its floor.",
	}}
	got := Render(targets)
	// Both assertions are load-bearing. Presence alone would still pass if a
	// hasFields() regression demoted a fielded target into the COMPACT list,
	// where its summary is published but its four structured fields are not
	// — the summary would be there, in the wrong table. Pin the wide header
	// too, so this test can only pass when a fielded target renders wide AND
	// carries its summary.
	if !strings.Contains(got, wideTableHeader) {
		t.Fatalf("a target with fields did not render in the wide table:\n%s", got)
	}
	if !strings.Contains(got, "The repo's one coverage ratchet.") {
		t.Fatalf("wide table dropped the summary, so nothing gates it:\n%s", got)
	}
}

// TestRenderCompactListForSummaryOnlyTargets: a target with only a summary
// (no structured fields) must not get four empty wide-table cells (spec
// §3). It renders as a two-column Command/Summary list instead. No wide
// table exists here for it to be "other" than, so the family gets no
// "Other targets" subheading — see
// TestRenderMixedFamilyPutsCompactListAfterWideTable for the shape where
// the heading is warranted.
func TestRenderCompactListForSummaryOnlyTargets(t *testing.T) {
	targets := []makefile.Target{{
		Name:    "clean",
		Summary: "Remove the built binaries from the repo root.",
	}}
	got := Render(targets)
	want := "| Command | Summary |\n" +
		"| --- | --- |\n" +
		"| `make clean` | Remove the built binaries from the repo root. |"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestRenderMixedFamilyPutsCompactListAfterWideTable: a family with both
// shapes puts every fielded target in the wide table (in file order),
// followed by a blank line, then the "Other targets" section for every
// summary-only target (also in file order) — never mixed into the same
// table, and never appearing as empty cells in the wide one.
func TestRenderMixedFamilyPutsCompactListAfterWideTable(t *testing.T) {
	targets := []makefile.Target{
		{Name: "build", Summary: "Build the binary.", Proves: "It compiles.", Trigger: "CI.", Requires: "Go.", FailsWhen: "Build fails."},
		{Name: "clean", Summary: "Remove the built binary."},
	}
	got := Render(targets)
	want := "| Command | Summary | What it proves | Trigger | Requires | Fails when |\n" +
		"| --- | --- | --- | --- | --- | --- |\n" +
		"| `make build` | Build the binary. | It compiles. | CI. | Go. | Build fails. |\n" +
		"\n" +
		"### Other targets\n\n" +
		"| Command | Summary |\n" +
		"| --- | --- |\n" +
		"| `make clean` | Remove the built binary. |"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestRenderAllTargetsLackFieldsEmitsNoEmptyWideTable pins spec §3's
// sharpest edge: a family whose targets ALL lack structured fields emits
// only the compact list, never an empty (header-only) wide table above it
// — and, since there is no wide table for it to be "other" than, no
// "Other targets" subheading either. make/repo.mk turned out to be exactly
// this case for real once annotated: every target there is a summary-only
// repo chore, none a gate, so its README.md region is the compact list with
// no heading at all.
func TestRenderAllTargetsLackFieldsEmitsNoEmptyWideTable(t *testing.T) {
	targets := []makefile.Target{
		{Name: "fuzz-ledger", Summary: "Pretty-print the triage ledger."},
		{Name: "fuzz-nightly", Summary: "Run the unbounded coverage-guided search."},
	}
	got := Render(targets)
	// The compact list's header is a PREFIX of the wide table's since R25 put
	// Summary second in both ("| Command | Summary |" vs
	// "| Command | Summary | What it proves | …"), so tell them apart on the
	// wide table's full header rather than on a shared prefix.
	if strings.HasPrefix(got, "| Command | Summary | What it proves |") {
		t.Fatalf("got an empty wide table header when no target has fields:\n%s", got)
	}
	if strings.Contains(got, "Other targets") {
		t.Fatalf("got an \"Other targets\" heading with no wide table for it to be other than:\n%s", got)
	}
	want := "| Command | Summary |\n" +
		"| --- | --- |\n" +
		"| `make fuzz-ledger` | Pretty-print the triage ledger. |\n" +
		"| `make fuzz-nightly` | Run the unbounded coverage-guided search. |"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestRenderEscapesPipeInCellText: no annotation in make/*.mk currently
// contains a literal "|", but a table cell that did would otherwise split
// into extra (broken) columns. Defend against that rather than assume it
// never happens.
func TestRenderEscapesPipeInCellText(t *testing.T) {
	targets := []makefile.Target{{
		Name:    "build",
		Summary: "Build A | B.",
	}}
	got := Render(targets)
	want := "| Command | Summary |\n" +
		"| --- | --- |\n" +
		"| `make build` | Build A \\| B. |"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestRenderEncodesTargetNamesInsideCommandCells keeps valid Make target names
// from splitting a Markdown table or terminating its inline-code span.
func TestRenderEncodesTargetNamesInsideCommandCells(t *testing.T) {
	tests := map[string]struct {
		name        string
		wantCommand string
	}{
		"pipe":     {name: "build|test", wantCommand: "`make build\\|test`"},
		"backtick": {name: "build`test", wantCommand: "``make build`test``"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := Render([]makefile.Target{{Name: tt.name, Summary: "Run it."}})
			want := "| Command | Summary |\n" +
				"| --- | --- |\n" +
				"| " + tt.wantCommand + " | Run it. |"
			if got != want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// TestRenderEmptyTargetsIsEmptyString: no real family is ever empty, but
// Render should not panic or emit stray headings for a zero-target input.
func TestRenderEmptyTargetsIsEmptyString(t *testing.T) {
	if got := Render(nil); got != "" {
		t.Fatalf("got %q, want empty string", got)
	}
}

const testDocTemplate = `# Some Family

Hand-written prose above the region, including a pipe | for good measure.

## Targets

<!-- BEGIN GENERATED: make targets. Edit make/%s.mk, then run ` + "`make generate`" + `. -->
%s<!-- END GENERATED -->

More hand-written prose below the region.
`

// TestRewriteRegionReplacesOnlyMarkedSpan is the property that matters most
// per task-11-brief.md: everything outside the BEGIN/END markers, including
// the family-specific marker lines themselves, survives byte-for-byte.
func TestRewriteRegionReplacesOnlyMarkedSpan(t *testing.T) {
	doc := fmt.Appendf(nil, testDocTemplate, "building", "")
	got, err := RewriteRegion(doc, "building", "| Command |\n| --- |\n| `make build` | ... |")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Appendf(nil, testDocTemplate, "building", "| Command |\n| --- |\n| `make build` | ... |\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestRewriteRegionOnEmptyRegionInsertsBody matches the six real docs'
// current committed state: BEGIN immediately followed by END, nothing
// between them yet.
func TestRewriteRegionOnEmptyRegionInsertsBody(t *testing.T) {
	doc := fmt.Appendf(nil, testDocTemplate, "linting", "")
	got, err := RewriteRegion(doc, "linting", "body line one\nbody line two")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Appendf(nil, testDocTemplate, "linting", "body line one\nbody line two\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestRewriteRegionReplacingExistingBodyIsIdempotentInputShape: calling
// RewriteRegion again on output that already carries a body (rather than
// the pristine empty-region form) still replaces only the marked span, not
// just the empty case.
func TestRewriteRegionReplacingExistingBodyIsIdempotentInputShape(t *testing.T) {
	doc := fmt.Appendf(nil, testDocTemplate, "coverage", "stale body\n")
	got, err := RewriteRegion(doc, "coverage", "fresh body")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Appendf(nil, testDocTemplate, "coverage", "fresh body\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestRewriteRegionMarkerTextInsideBodyIsIdempotent keeps annotation prose
// from masquerading as the structural END marker. Rendered table rows may
// contain the literal marker text, but only a standalone marker line closes
// the generated region.
func TestRewriteRegionMarkerTextInsideBodyIsIdempotent(t *testing.T) {
	doc := fmt.Appendf(nil, testDocTemplate, "building", "")
	body := "| `make build` | Text <!-- END GENERATED --> tail. |"

	first, err := RewriteRegion(doc, "building", body)
	if err != nil {
		t.Fatal(err)
	}
	second, err := RewriteRegion(first, "building", body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("rewrite changed on the second run:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
}

// TestRewriteRegionRejectsMultipleGeneratedRegions prevents a second stale
// region from surviving every regeneration. Each family doc owns exactly one
// generated region, so another BEGIN/END pair is malformed input.
func TestRewriteRegionRejectsMultipleGeneratedRegions(t *testing.T) {
	doc := fmt.Appendf(nil, testDocTemplate, "building", "")
	doc = append(doc, fmt.Appendf(nil, testDocTemplate, "ghost", "")...)
	if _, err := RewriteRegion(doc, "building", "body"); err == nil {
		t.Fatal("expected an error for a doc with multiple generated regions")
	}
}

// TestRewriteRegionRejectsUnpairedEndMarker keeps a stray delimiter from
// surviving outside the one structurally paired generated region.
func TestRewriteRegionRejectsUnpairedEndMarker(t *testing.T) {
	doc := fmt.Appendf(nil, testDocTemplate, "building", "")
	doc = append(doc, []byte(endMarker+"\n")...)
	if _, err := RewriteRegion(doc, "building", "body"); err == nil {
		t.Fatal("expected an error for an unpaired END marker")
	}
}

// TestRewriteRegionPreservesCRLF lets the generator run in a checkout whose
// Markdown files were converted to CRLF without rewriting the hand-written
// document or introducing mixed line endings inside the generated region.
func TestRewriteRegionPreservesCRLF(t *testing.T) {
	doc := bytes.ReplaceAll(fmt.Appendf(nil, testDocTemplate, "building", ""), []byte("\n"), []byte("\r\n"))
	got, err := RewriteRegion(doc, "building", "first\nsecond")
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.ReplaceAll(fmt.Appendf(nil, testDocTemplate, "building", "first\nsecond\n"), []byte("\n"), []byte("\r\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
}

// TestRewriteRegionMissingMarkerPairIsAnError: a doc with no GENERATED
// marker at all for the requested family is a hard error, not a silent
// no-op — task-11-brief.md Step 1.
func TestRewriteRegionMissingMarkerPairIsAnError(t *testing.T) {
	doc := []byte("# A doc with no marked region at all.\n")
	if _, err := RewriteRegion(doc, "building", "body"); err == nil {
		t.Fatal("expected an error: doc has no marked region")
	}
}

// TestRewriteRegionFamilyMismatchIsAnError: a marker present in the doc but
// naming a different family than the one requested must not be silently
// treated as a match — this is what would let a stale or misspelled marker
// vanish undetected.
func TestRewriteRegionFamilyMismatchIsAnError(t *testing.T) {
	doc := fmt.Appendf(nil, testDocTemplate, "testing", "")
	if _, err := RewriteRegion(doc, "building", "body"); err == nil {
		t.Fatal("expected an error: the doc's marker names make/testing.mk, not make/building.mk")
	}
}

// TestRewriteRegionUnterminatedRegionIsAnError: a BEGIN marker with no
// matching END before EOF is a hard error — task-11-brief.md Step 1.
func TestRewriteRegionUnterminatedRegionIsAnError(t *testing.T) {
	doc := []byte("<!-- BEGIN GENERATED: make targets. Edit make/building.mk, then run `make generate`. -->\nno end marker here\n")
	if _, err := RewriteRegion(doc, "building", "body"); err == nil {
		t.Fatal("expected an error: no END GENERATED marker before EOF")
	}
}

// TestRewriteRegionRejectionReasons pins which sentinel each malformed doc is
// rejected with, so callers can tell the rejections apart with errors.Is.
func TestRewriteRegionRejectionReasons(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want error
	}{
		{"no marker at all", "# Prose only.\n", errNoMarkedRegion},
		{"region belongs to another family", beginMarker("linting") + endMarker + "\n", errRegionForOtherFamily},
		{"two regions", beginMarker("building") + endMarker + "\n" + beginMarker("ghost") + endMarker + "\n", errRegionCount},
		{"begin without end", beginMarker("building") + "body\n", errEndMarkerCount},
		{"begin at end of file without a line ending", strings.TrimSuffix(beginMarker("building"), "\n"), errEndMarkerCount},
		{"stray end after a complete region", beginMarker("building") + endMarker + "\n" + endMarker + "\n", errEndBeforeBegin},
		{"end before begin", endMarker + "\n" + beginMarker("building") + endMarker + "\n", errEndBeforeBegin},
		{"begin marker without a family", beginMarkerPrefix + beginMarkerSuffix + "\n" + endMarker + "\n", errMalformedBeginMarker},
		{"begin marker without its suffix", beginMarkerPrefix + "building\n" + endMarker + "\n", errMalformedBeginMarker},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := RewriteRegion([]byte(tt.doc), "building", "body")
			if !errors.Is(err, tt.want) {
				t.Fatalf("RewriteRegion error = %v, want one wrapping %v", err, tt.want)
			}
		})
	}
}

// TestRewriteRegionLayouts covers region layouts the template-based tests do
// not: an empty body clears the region without leaving a blank line, and the
// END marker may be the last line of a doc that has no trailing newline.
func TestRewriteRegionLayouts(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		body string
		want string
	}{
		{
			name: "empty body clears the old body",
			doc:  "# Prose\n" + beginMarker("building") + "old\n" + endMarker + "\nmore\n",
			body: "",
			want: "# Prose\n" + beginMarker("building") + endMarker + "\nmore\n",
		},
		{
			name: "END marker is the last line without a newline",
			doc:  beginMarker("building") + "old\n" + endMarker,
			body: "new",
			want: beginMarker("building") + "new\n" + endMarker,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RewriteRegion([]byte(tt.doc), "building", tt.body)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.want {
				t.Fatalf("got:\n%q\nwant:\n%q", got, tt.want)
			}
		})
	}
}

// TestWalkSourceLines: every line is reported without its terminator, the
// terminator is reported separately so a rewrite can preserve it, and a visit
// returning false ends the walk.
func TestWalkSourceLines(t *testing.T) {
	type seen struct{ text, ending string }
	tests := []struct {
		name string
		src  string
		want []seen
	}{
		{"empty input", "", nil},
		{"LF lines", "a\nb\n", []seen{{"a", "\n"}, {"b", "\n"}}},
		{"CRLF lines", "a\r\nb\r\n", []seen{{"a", "\r\n"}, {"b", "\r\n"}}},
		{"last line without a newline", "a\nb", []seen{{"a", "\n"}, {"b", ""}}},
		{"blank line", "\n", []seen{{"", "\n"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []seen
			walkSourceLines([]byte(tt.src), func(line sourceLine) bool {
				got = append(got, seen{string(line.text), line.ending})
				return true
			})
			if !slices.Equal(got, tt.want) {
				t.Fatalf("lines = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("a visit returning false stops the walk", func(t *testing.T) {
		visits := 0
		walkSourceLines([]byte("a\nb\nc\n"), func(sourceLine) bool {
			visits++
			return false
		})
		if visits != 1 {
			t.Fatalf("visited %d lines, want 1", visits)
		}
	})
}
