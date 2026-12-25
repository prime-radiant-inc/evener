package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/internal/maketargetsdoc/makefile"
)

// writeFixtureDoc writes a doc under root/docs/developing-evener/<name>
// with a GENERATED marker for family and the given (possibly empty) body,
// wrapped in hand-written prose on both sides — the shape every real doc
// in docs/developing-evener has today.
func writeFixtureDoc(t *testing.T, root, name, family, body string) {
	t.Helper()
	docDir := filepath.Join(root, "docs", "developing-evener")
	if err := os.MkdirAll(docDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "# Prose above.\n\n## Targets\n\n" + beginMarker(family) + body + endMarker + "\nProse below.\n"
	if err := os.WriteFile(filepath.Join(docDir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeFixtureMk writes make/<stem>.mk under root with src as its content.
func writeFixtureMk(t *testing.T, root, stem, src string) {
	t.Helper()
	mkDir := filepath.Join(root, "make")
	if err := os.MkdirAll(mkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mkDir, stem+".mk"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestGenerateWritesAllFamilyDocs is the happy path: two annotated
// families, each with a destination doc carrying an empty marked region;
// generate fills both in and leaves the surrounding prose untouched.
func TestGenerateWritesAllFamilyDocs(t *testing.T) {
	root := t.TempDir()
	writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
	writeFixtureMk(t, root, "linting", "## Lint everything.\n## trigger: CI.\nlint:\n\t@true\n")
	writeFixtureDoc(t, root, "building.md", "building", "")
	writeFixtureDoc(t, root, "linting.md", "linting", "")

	if err := generate(root); err != nil {
		t.Fatal(err)
	}

	building, err := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "building.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(building), "`make build`") || !strings.Contains(string(building), "Build the binary.") {
		t.Fatalf("building.md missing generated content:\n%s", building)
	}
	if !strings.HasPrefix(string(building), "# Prose above.") || !strings.HasSuffix(string(building), "Prose below.\n") {
		t.Fatalf("building.md lost surrounding prose:\n%s", building)
	}

	linting, err := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "linting.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(linting), "| Command | Summary | What it proves | Trigger | Requires | Fails when |") {
		t.Fatalf("linting.md missing the wide table (lint has a trigger field):\n%s", linting)
	}
}

// TestGenerateErrorsOnMkWithNoDestinationDoc: a .mk file whose stem is not
// in stemToDoc is a hard error — task-11-brief.md Step 3.
func TestGenerateErrorsOnMkWithNoDestinationDoc(t *testing.T) {
	root := t.TempDir()
	writeFixtureMk(t, root, "mystery", "## Do something.\nmystery-target:\n\t@true\n")

	err := generate(root)
	if err == nil {
		t.Fatal("expected an error: make/mystery.mk has no destination doc")
	}
	if !errors.Is(err, errNoDestinationDoc) || !strings.Contains(err.Error(), "mystery") {
		t.Fatalf("error %q does not name the orphan family", err)
	}
}

// TestGenerateErrorsOnDocRegionWithNoMatchingMk: a doc's marked region can
// name a family whose make/*.mk does not exist (a stale or misspelled
// marker after a rename) — task-11-brief.md Step 3. A valid family
// alongside it must still be regenerated; one broken region does not block
// the rest.
func TestGenerateErrorsOnDocRegionWithNoMatchingMk(t *testing.T) {
	root := t.TempDir()
	writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
	writeFixtureDoc(t, root, "building.md", "building", "")
	writeFixtureDoc(t, root, "linting.md", "linting", "") // no make/linting.mk exists

	err := generate(root)
	if err == nil {
		t.Fatal("expected an error: linting.md's region names make/linting.mk, which does not exist")
	}
	if !errors.Is(err, errRegionForMissingFamily) || !strings.Contains(err.Error(), "linting") {
		t.Fatalf("error %q does not name the orphan region", err)
	}

	building, readErr := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "building.md"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(building), "`make build`") {
		t.Fatalf("building.md should still have been regenerated despite linting.md's orphan region:\n%s", building)
	}
}

// TestCheckOrphanRegionsInspectsEveryMarker catches an orphan hidden after a
// valid first region in a doc that no family directly rewrites.
func TestCheckOrphanRegionsInspectsEveryMarker(t *testing.T) {
	docDir := t.TempDir()
	doc := beginMarker("building") + endMarker + "\n" + beginMarker("ghost") + endMarker + "\n"
	if err := os.WriteFile(filepath.Join(docDir, "extra.md"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	errs := checkOrphanRegions(docDir, map[string]bool{"building": true})
	if len(errs) == 0 {
		t.Fatal("expected the second, orphaned ghost region to be reported")
	}
	foundGhost := false
	for _, err := range errs {
		if strings.Contains(err.Error(), "ghost") {
			foundGhost = true
			break
		}
	}
	if !foundGhost {
		t.Fatalf("orphan errors do not name ghost: %v", errs)
	}
}

// TestCheckOrphanRegionsTreatsDocDirectoryAsALiteralPath keeps orphan
// validation active when the checkout path itself contains glob syntax.
func TestCheckOrphanRegionsTreatsDocDirectoryAsALiteralPath(t *testing.T) {
	docDir := filepath.Join(t.TempDir(), "docs[1]")
	if err := os.Mkdir(docDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docDir, "extra.md"), []byte(beginMarker("ghost")+endMarker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	errs := checkOrphanRegions(docDir, map[string]bool{})
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "ghost") {
		t.Fatalf("literal-path orphan was not reported: %v", errs)
	}
}

// TestCheckOrphanRegionsRejectsUnpairedMarkers applies structural validation
// to marked docs that no family generator directly opens.
func TestCheckOrphanRegionsRejectsUnpairedMarkers(t *testing.T) {
	tests := map[string]string{
		"begin without end": beginMarker("building"),
		"end without begin": endMarker + "\n",
		"end before begin":  endMarker + "\n" + beginMarker("building"),
	}
	for name, doc := range tests {
		t.Run(name, func(t *testing.T) {
			docDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(docDir, "extra.md"), []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}

			errs := checkOrphanRegions(docDir, map[string]bool{"building": true})
			if len(errs) == 0 {
				t.Fatal("expected an unpaired marker error")
			}
		})
	}
}

// TestCheckOrphanRegionsRejectsMalformedBeginMarker keeps a marker-like line
// with no family name from bypassing both orphan and pairing validation.
func TestCheckOrphanRegionsRejectsMalformedBeginMarker(t *testing.T) {
	docDir := t.TempDir()
	doc := beginMarkerPrefix + beginMarkerSuffix + "\n" + endMarker + "\n"
	if err := os.WriteFile(filepath.Join(docDir, "extra.md"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	if errs := checkOrphanRegions(docDir, map[string]bool{}); len(errs) == 0 {
		t.Fatal("expected a malformed BEGIN marker error")
	}
}

// TestGenerateRejectsFamilyRegionOutsideCanonicalDoc prevents a second copy of
// one family's generated region from remaining stale in another Markdown file.
func TestGenerateRejectsFamilyRegionOutsideCanonicalDoc(t *testing.T) {
	root := t.TempDir()
	writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
	writeFixtureDoc(t, root, "building.md", "building", "")
	writeFixtureDoc(t, root, "extra.md", "building", "stale\n")

	err := generate(root)
	if err == nil {
		t.Fatal("expected the duplicate building region in extra.md to be rejected")
	}
	if !strings.Contains(err.Error(), "extra.md") || !strings.Contains(err.Error(), "building.md") {
		t.Fatalf("error does not name the duplicate and canonical docs: %v", err)
	}
}

// TestGenerateContinuesPastPerFamilyParseFailure is make/repo.mk's exact
// current shape: a family whose rules carry no ## annotations yet fails to
// parse, and that failure must not be treated as fatal to the whole run —
// task-11-brief.md's "handle a family file that fails to parse sensibly."
// The doc it would have fed is left untouched, but every other family
// still gets regenerated.
func TestGenerateContinuesPastPerFamilyParseFailure(t *testing.T) {
	root := t.TempDir()
	writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
	writeFixtureMk(t, root, "repo", "clean:\n\trm -f evener\n") // no ## block: unannotated, like the real make/repo.mk today
	writeFixtureDoc(t, root, "building.md", "building", "")
	writeFixtureDoc(t, root, "README.md", "repo", "")

	err := generate(root)
	if err == nil {
		t.Fatal("expected an error: make/repo.mk has no annotations")
	}
	if !strings.Contains(err.Error(), "repo.mk") {
		t.Fatalf("error %q does not name the unannotated family", err)
	}

	building, readErr := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "building.md"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(building), "`make build`") {
		t.Fatalf("building.md should still have been regenerated despite repo.mk's parse failure:\n%s", building)
	}

	readme, readErr := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "README.md"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	want := "# Prose above.\n\n## Targets\n\n" + beginMarker("repo") + endMarker + "\nProse below.\n"
	if string(readme) != want {
		t.Fatalf("README.md was modified despite repo.mk failing to parse:\ngot:\n%s\nwant:\n%s", readme, want)
	}
}

// TestGenerateIsIdempotent: running generate twice over the same fixture
// produces byte-identical output the second time — the property
// task-11-brief.md's verification step names explicitly, since a
// non-idempotent generator makes any future staleness gate flap.
func TestGenerateIsIdempotent(t *testing.T) {
	root := t.TempDir()
	writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
	writeFixtureMk(t, root, "linting", "## Lint everything.\n## trigger: CI.\nlint:\n\t@true\n")
	writeFixtureDoc(t, root, "building.md", "building", "")
	writeFixtureDoc(t, root, "linting.md", "linting", "")

	if err := generate(root); err != nil {
		t.Fatal(err)
	}
	firstBuilding, err := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "building.md"))
	if err != nil {
		t.Fatal(err)
	}
	firstLinting, err := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "linting.md"))
	if err != nil {
		t.Fatal(err)
	}

	if err := generate(root); err != nil {
		t.Fatal(err)
	}
	secondBuilding, err := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "building.md"))
	if err != nil {
		t.Fatal(err)
	}
	secondLinting, err := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "linting.md"))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(firstBuilding, secondBuilding) {
		t.Fatalf("building.md changed on the second run:\nfirst:\n%s\nsecond:\n%s", firstBuilding, secondBuilding)
	}
	if !bytes.Equal(firstLinting, secondLinting) {
		t.Fatalf("linting.md changed on the second run:\nfirst:\n%s\nsecond:\n%s", firstLinting, secondLinting)
	}
}

// TestGenerateTreatsRootAsALiteralPath keeps filepath glob metacharacters in
// a checkout name from changing which make and documentation files are read.
func TestGenerateTreatsRootAsALiteralPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo[1]")
	writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
	writeFixtureDoc(t, root, "building.md", "building", "")

	if err := generate(root); err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "building.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "`make build`") {
		t.Fatalf("generated target missing from literal-root doc:\n%s", doc)
	}
}

// TestGenerateRejectsDirectoryNamedLikeFamilyFile preserves the old loud
// failure for a non-file entry matching make/*.mk instead of silently omitting
// it while processing the valid families beside it.
func TestGenerateRejectsDirectoryNamedLikeFamilyFile(t *testing.T) {
	root := t.TempDir()
	writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
	writeFixtureDoc(t, root, "building.md", "building", "")
	badPath := filepath.Join(root, "make", "broken.mk")
	if err := os.Mkdir(badPath, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := generate(root); err == nil || !strings.Contains(err.Error(), "broken.mk") {
		t.Fatalf("matching directory was not reported: %v", err)
	}
}

// TestCheckOrphanRegionsRejectsDirectoryNamedLikeDoc preserves the same loud
// behavior for a docs entry matching *.md that cannot be read as a document.
func TestCheckOrphanRegionsRejectsDirectoryNamedLikeDoc(t *testing.T) {
	docDir := t.TempDir()
	badPath := filepath.Join(docDir, "broken.md")
	if err := os.Mkdir(badPath, 0o755); err != nil {
		t.Fatal(err)
	}

	errs := checkOrphanRegions(docDir, map[string]bool{})
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "broken.md") {
		t.Fatalf("matching directory was not reported: %v", errs)
	}
}

// TestGenerateErrorsWhenRootHoldsNoFamilyFiles pins the guard that keeps a
// wrong root loud. Reading a missing directory yields no family entries, so a
// generator pointed at the wrong tree — the mistake a //go:generate directive
// invites, since go generate runs it from the package's own directory — would
// rewrite nothing and exit zero, and lint-generated would then diff six
// unchanged docs and pass forever.
func TestGenerateErrorsWhenRootHoldsNoFamilyFiles(t *testing.T) {
	root := t.TempDir()
	writeFixtureDoc(t, root, "building.md", "building", "")

	err := generate(root)
	if err == nil {
		t.Fatal("generate succeeded with no make/*.mk under root; a wrong root must fail loudly, not regenerate nothing")
	}
	if !errors.Is(err, errNoFamilyFiles) {
		t.Fatalf("error does not name the empty family set: %v", err)
	}
}

// requireReadOnlyFileEnforced skips t when the host lets a write through a
// mode-0444 file, as root and CAP_DAC_OVERRIDE do, so a test that injects a
// write failure with a read-only doc never asserts a denial the host did not
// take. It performs the same access the test depends on against a scratch file.
func requireReadOnlyFileEnforced(t *testing.T) {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		t.Fatalf("create permission probe file: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(probe, 0o644) })
	if err := os.Chmod(probe, 0o444); err != nil {
		t.Fatalf("seal permission probe file: %v", err)
	}
	f, err := os.OpenFile(probe, os.O_WRONLY, 0)
	if err == nil {
		_ = f.Close()
		t.Skipf("POSIX file write denial not enforced (euid=%d)", os.Geteuid())
	}
}

// TestFilesWithSuffix: only entries carrying the suffix are returned, sorted by
// path; a missing directory is empty, while a path that is not a directory is
// an error.
func TestFilesWithSuffix(t *testing.T) {
	t.Run("missing directory is empty", func(t *testing.T) {
		paths, err := filesWithSuffix(filepath.Join(t.TempDir(), "nonexistent"), ".mk")
		if err != nil || paths != nil {
			t.Fatalf("filesWithSuffix = %v, %v; want nil, nil", paths, err)
		}
	})

	t.Run("no matching entries", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		paths, err := filesWithSuffix(dir, ".mk")
		if err != nil || len(paths) != 0 {
			t.Fatalf("filesWithSuffix = %v, %v; want no paths and no error", paths, err)
		}
	})

	t.Run("matches come back sorted and filtered", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{"c.mk", "a.mk", "z.txt", "b.mk"} {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		paths, err := filesWithSuffix(dir, ".mk")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{filepath.Join(dir, "a.mk"), filepath.Join(dir, "b.mk"), filepath.Join(dir, "c.mk")}
		if !slices.Equal(paths, want) {
			t.Fatalf("filesWithSuffix = %v, want %v", paths, want)
		}
	})

	t.Run("a file in place of the directory is an error", func(t *testing.T) {
		notADir := filepath.Join(t.TempDir(), "notadir")
		if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		paths, err := filesWithSuffix(notADir, ".mk")
		if err == nil || paths != nil {
			t.Fatalf("filesWithSuffix = %v, %v; want nil paths and an error", paths, err)
		}
	})
}

// TestFamilyDiscoveryFailures: a make/ directory that is absent or holds no
// .mk file is reported as no family files, while a make entry that cannot be
// read as a directory surfaces its own error instead of that reason. generate
// reports the same failure rather than regenerating nothing.
func TestFamilyDiscoveryFailures(t *testing.T) {
	tests := []struct {
		name         string
		setup        func(t *testing.T, root string)
		wantNoFamily bool
	}{
		{"make directory is absent", func(*testing.T, string) {}, true},
		{"make directory is empty", func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "make"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"make is a regular file", func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, "make"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			tt.setup(t, root)

			_, familyErr := familyFiles(root)
			generateErr := generate(root)
			for what, err := range map[string]error{"familyFiles": familyErr, "generate": generateErr} {
				if err == nil {
					t.Fatalf("%s succeeded; want an error", what)
				}
				if got := errors.Is(err, errNoFamilyFiles); got != tt.wantNoFamily {
					t.Fatalf("%s error = %v; errors.Is(errNoFamilyFiles) = %v, want %v", what, err, got, tt.wantNoFamily)
				}
			}
		})
	}
}

// TestGenerateOneMissingFiles: an unreadable family file or doc fails with the
// filesystem's own not-exist error, naming the path that was missing.
func TestGenerateOneMissingFiles(t *testing.T) {
	tests := []struct {
		name     string
		writeMk  bool
		writeDoc bool
		wantPath func(root string) string
	}{
		{"missing family file", false, true, func(root string) string { return filepath.Join(root, "make", "building.mk") }},
		{"missing doc", true, false, func(root string) string {
			return filepath.Join(root, "docs", "developing-evener", "building.md")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			docDir := filepath.Join(root, "docs", "developing-evener")
			if err := os.MkdirAll(docDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if tt.writeMk {
				writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
			}
			if tt.writeDoc {
				writeFixtureDoc(t, root, "building.md", "building", "")
			}

			err := generateOne(docDir, filepath.Join(root, "make", "building.mk"), "building")

			var pathErr *fs.PathError
			if !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &pathErr) {
				t.Fatalf("generateOne error = %v, want a not-exist path error", err)
			}
			if pathErr.Path != tt.wantPath(root) {
				t.Fatalf("not-exist error is for %q, want %q", pathErr.Path, tt.wantPath(root))
			}
		})
	}
}

// TestGenerateOneKeepsRejectionReasons: a family file the parser rejects and a
// doc whose region is malformed each fail with the underlying reason intact.
func TestGenerateOneKeepsRejectionReasons(t *testing.T) {
	tests := []struct {
		name string
		mk   string
		doc  string
		want error
	}{
		{"family file rejected by the parser", "## trigger: CI\n.PHONY: build\n", beginMarker("building") + endMarker + "\n", makefile.ErrBlockOnDirective},
		{"doc region has no END marker", "## Build the binary.\nbuild:\n\tgo build .\n", beginMarker("building") + "no end marker here\n", errEndMarkerCount},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeFixtureMk(t, root, "building", tt.mk)
			docDir := filepath.Join(root, "docs", "developing-evener")
			if err := os.MkdirAll(docDir, 0o755); err != nil {
				t.Fatal(err)
			}
			docPath := filepath.Join(docDir, "building.md")
			if err := os.WriteFile(docPath, []byte(tt.doc), 0o644); err != nil {
				t.Fatal(err)
			}

			err := generateOne(docDir, filepath.Join(root, "make", "building.mk"), "building")
			if !errors.Is(err, tt.want) {
				t.Fatalf("generateOne error = %v, want one wrapping %v", err, tt.want)
			}
			got, readErr := os.ReadFile(docPath)
			if readErr != nil || string(got) != tt.doc {
				t.Fatalf("a rejected run modified the doc: %q, %v", got, readErr)
			}
		})
	}
}

// TestGenerateOneReportsDocWriteFailure: a doc that needs new content but
// cannot be written is an error, not a silent skip.
func TestGenerateOneReportsDocWriteFailure(t *testing.T) {
	requireReadOnlyFileEnforced(t)
	root := t.TempDir()
	writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
	writeFixtureDoc(t, root, "building.md", "building", "")
	docDir := filepath.Join(root, "docs", "developing-evener")
	docPath := filepath.Join(docDir, "building.md")
	if err := os.Chmod(docPath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(docPath, 0o644) })

	err := generateOne(docDir, filepath.Join(root, "make", "building.mk"), "building")
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("generateOne error = %v, want a permission error", err)
	}
}

// TestGenerateOneLeavesUpToDateDocAlone: a doc whose region already matches is
// not rewritten, so its mtime does not move and anything watching it by
// timestamp is not woken.
func TestGenerateOneLeavesUpToDateDocAlone(t *testing.T) {
	root := t.TempDir()
	writeFixtureMk(t, root, "building", "## Build the binary.\nbuild:\n\tgo build .\n")
	writeFixtureDoc(t, root, "building.md", "building", "")
	docDir := filepath.Join(root, "docs", "developing-evener")
	docPath := filepath.Join(docDir, "building.md")
	mkPath := filepath.Join(root, "make", "building.mk")

	if err := generateOne(docDir, mkPath, "building"); err != nil {
		t.Fatal(err)
	}
	past := time.Date(2001, time.February, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(docPath, past, past); err != nil {
		t.Fatal(err)
	}

	if err := generateOne(docDir, mkPath, "building"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(docPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(past) {
		t.Fatalf("up-to-date doc was rewritten: mtime %v, want %v", info.ModTime(), past)
	}
}

// TestGenerateReportsEveryFailingFamily: one family that fails to parse does
// not stop later families from being regenerated, and every failure is
// reported, each with its own reason.
func TestGenerateReportsEveryFailingFamily(t *testing.T) {
	root := t.TempDir()
	writeFixtureMk(t, root, "building", "## Summary\n.PHONY: build\n")
	writeFixtureMk(t, root, "linting", "lint:\n\t@true\n")
	writeFixtureMk(t, root, "testing", "## Run the tests.\ntest:\n\tgo test ./...\n")
	writeFixtureDoc(t, root, "building.md", "building", "")
	writeFixtureDoc(t, root, "linting.md", "linting", "")
	writeFixtureDoc(t, root, "testing.md", "testing", "")

	err := generate(root)

	if !errors.Is(err, makefile.ErrBlockOnDirective) {
		t.Fatalf("generate error = %v, want it to include the building failure", err)
	}
	if !errors.Is(err, makefile.ErrTargetUnannotated) {
		t.Fatalf("generate error = %v, want it to include the linting failure", err)
	}
	testingDoc, readErr := os.ReadFile(filepath.Join(root, "docs", "developing-evener", "testing.md"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(testingDoc), "`make test`") {
		t.Fatalf("testing.md was not regenerated after earlier families failed:\n%s", testingDoc)
	}
}

// TestCheckOrphanRegionsReasons pins which reason each doc problem is reported
// with, and that a well-formed doc, or one with no region, reports nothing.
func TestCheckOrphanRegionsReasons(t *testing.T) {
	tests := []struct {
		name    string
		docName string
		doc     string
		want    error
	}{
		{"doc without a region", "plain.md", "# Just prose, no markers here.\n", nil},
		{"region in its canonical doc", "building.md", beginMarker("building") + endMarker + "\n", nil},
		{"region for a family with no make file", "extra.md", beginMarker("ghost") + endMarker + "\n", errRegionForMissingFamily},
		{"region in a doc other than its canonical one", "extra.md", beginMarker("building") + endMarker + "\n", errRegionInWrongDoc},
		{"begin marker without a family", "extra.md", beginMarkerPrefix + beginMarkerSuffix + "\n", errMalformedBeginMarker},
		{"malformed begin marker beside a valid region", "building.md", beginMarker("building") + endMarker + "\n" + beginMarkerPrefix + beginMarkerSuffix + "\n", errMalformedBeginMarker},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			docDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(docDir, tt.docName), []byte(tt.doc), 0o600); err != nil {
				t.Fatal(err)
			}

			errs := checkOrphanRegions(docDir, map[string]bool{"building": true})

			if tt.want == nil {
				if len(errs) != 0 {
					t.Fatalf("checkOrphanRegions = %v, want no errors", errs)
				}
				return
			}
			if !errors.Is(errors.Join(errs...), tt.want) {
				t.Fatalf("checkOrphanRegions = %v, want one wrapping %v", errs, tt.want)
			}
		})
	}

	t.Run("a file in place of the doc directory", func(t *testing.T) {
		notADir := filepath.Join(t.TempDir(), "notadir")
		if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if errs := checkOrphanRegions(notADir, map[string]bool{}); len(errs) == 0 {
			t.Fatal("want an error when the doc directory cannot be read")
		}
	})
}
