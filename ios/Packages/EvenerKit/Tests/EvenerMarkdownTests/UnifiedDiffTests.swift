import Testing
@testable import EvenerMarkdown

@Suite struct UnifiedDiffTests {
    private typealias Kind = DiffLine.Kind

    private func shape(_ diff: UnifiedDiff) -> [Kind] { diff.lines.map(\.kind) }

    @Test func multipleFilesAndHunksCarryLineNumbers() {
        let text = """
        diff --git a/one.txt b/one.txt
        index 1111111..2222222 100644
        --- a/one.txt
        +++ b/one.txt
        @@ -1,3 +1,3 @@ func header()
         keep
        -old
        +new
         tail
        @@ -10,2 +10,3 @@
         ten
        +added
         eleven
        diff --git a/two.txt b/two.txt
        new file mode 100644
        --- /dev/null
        +++ b/two.txt
        @@ -0,0 +1,2 @@
        +first
        +second

        """
        let diff = UnifiedDiff(parsing: text)
        #expect(shape(diff) == [
            .fileHeader, .fileHeader, .fileHeader, .fileHeader,
            .hunkHeader, .context, .removed, .added, .context,
            .hunkHeader, .context, .added, .context,
            .fileHeader, .fileHeader, .fileHeader, .fileHeader,
            .hunkHeader, .added, .added,
        ])
        let numbers = diff.lines.map { [$0.oldNumber, $0.newNumber] }
        #expect(numbers[5] == [1, 1])  // " keep"
        #expect(numbers[6] == [2, nil])  // "-old"
        #expect(numbers[7] == [nil, 2])  // "+new"
        #expect(numbers[8] == [3, 3])  // " tail"
        #expect(numbers[10] == [10, 10])
        #expect(numbers[11] == [nil, 11])
        #expect(numbers[12] == [11, 12])
        #expect(numbers[18] == [nil, 1])
        #expect(numbers[19] == [nil, 2])
        #expect(diff.lines[0].oldNumber == nil && diff.lines[4].newNumber == nil)
    }

    @Test func markersAreStrippedFromContentLines() {
        let diff = UnifiedDiff(parsing: "@@ -1,2 +1,2 @@\n same\n-gone\n+here\n")
        #expect(diff.lines.map(\.text) == ["@@ -1,2 +1,2 @@", "same", "gone", "here"])
    }

    @Test func aRemovedLineThatLooksLikeAFileHeaderStaysRemovedInsideACountedHunk() {
        let diff = UnifiedDiff(parsing: "@@ -1,2 +1,1 @@\n--- a SQL comment\n+++ counter\n keep\n")
        #expect(shape(diff) == [.hunkHeader, .removed, .added, .context])
        #expect(diff.lines[1].text == "-- a SQL comment")
    }

    @Test func omittedHunkCountsMeanOneLine() {
        let diff = UnifiedDiff(parsing: "@@ -5 +7 @@\n-a\n+b\n")
        #expect(diff.lines[1].oldNumber == 5)
        #expect(diff.lines[2].newNumber == 7)
    }

    @Test func noNewlineMarkerIsNeitherSideAndTakesNoNumber() {
        let diff = UnifiedDiff(parsing: "@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+b\n")
        #expect(shape(diff) == [.hunkHeader, .removed, .noNewlineMarker, .added])
        #expect(diff.lines[2].oldNumber == nil && diff.lines[2].newNumber == nil)
        #expect(diff.lines[3].newNumber == 1)
    }

    @Test func flatDiffWithoutHunkHeadersClassifiesLinesWithoutNumbers() {
        let diff = UnifiedDiff(parsing: "--- a/file\n+++ b/file\n-old\n+new\n same\n")
        #expect(shape(diff) == [.fileHeader, .fileHeader, .removed, .added, .context])
        #expect(diff.lines.allSatisfy { $0.oldNumber == nil && $0.newNumber == nil })
    }

    @Test func bareHunkHeaderWithoutRangesClassifiesWithoutNumbers() {
        let diff = UnifiedDiff(parsing: "@@\n-old\n+new\n ctx\n")
        #expect(shape(diff) == [.hunkHeader, .removed, .added, .context])
        #expect(diff.lines.allSatisfy { $0.oldNumber == nil && $0.newNumber == nil })
    }

    @Test func hunkStartsPastAnyRealFileClassifyWithoutNumbers() {
        for header in ["@@ -9223372036854775807,0 +1,1 @@", "@@ -9223372036854775807,5 +1,1 @@", "@@ -1,1 +9223372036854775806 @@"] {
            let diff = UnifiedDiff(parsing: header + "\n-gone\n+here\n same\n")
            #expect(shape(diff) == [.hunkHeader, .removed, .added, .context])
            #expect(diff.lines.allSatisfy { $0.oldNumber == nil && $0.newNumber == nil })
        }
    }

    @Test func hunksDeepInALargeFileKeepTheirNumbers() {
        let diff = UnifiedDiff(parsing: "@@ -1999999,2 +1999999,2 @@\n keep\n-old\n+new\n")
        #expect(diff.lines.map { [$0.oldNumber, $0.newNumber] } == [[nil, nil], [1_999_999, 1_999_999], [2_000_000, nil], [nil, 2_000_000]])
    }

    @Test func aScopedPatchUsesItsHintAsTextEvenWhenItLooksLikeLineNumbers() {
        let diff = UnifiedDiff(parsing: "*** Begin Patch\n*** Update File: example.diff\n@@ -5,0 +6,2 @@\n+one\n+two\n*** End Patch\n")
        #expect(shape(diff) == [.fileHeader, .fileHeader, .hunkHeader, .added, .added, .fileHeader])
        #expect(diff.lines.allSatisfy { $0.oldNumber == nil && $0.newNumber == nil })
    }

    @Test func blankLineInsideAHunkIsContext() {
        let diff = UnifiedDiff(parsing: "@@ -1,3 +1,3 @@\n a\n\n b\n")
        #expect(shape(diff) == [.hunkHeader, .context, .context, .context])
        #expect(diff.lines[2].oldNumber == 2 && diff.lines[2].newNumber == 2)
        #expect(diff.lines[2].text == "")
    }

    @Test func linesBeyondAHunkCountKeepClassifyingByMarker() {
        // Hand-written diffs often understate their counts; the lines still read as edits.
        let diff = UnifiedDiff(parsing: "@@ -1,1 +1,1 @@\n-a\n+b\n-c\n+d\n")
        #expect(shape(diff) == [.hunkHeader, .removed, .added, .removed, .added])
    }

    @Test func crlfLineEndingsAreRemoved() {
        let diff = UnifiedDiff(parsing: "--- a\r\n+++ b\r\n@@ -1 +1 @@\r\n-x\r\n+y\r\n")
        #expect(shape(diff) == [.fileHeader, .fileHeader, .hunkHeader, .removed, .added])
        #expect(diff.lines.map(\.text).allSatisfy { !$0.hasSuffix("\r") })
    }

    @Test func emptyInputHasNoLines() {
        #expect(UnifiedDiff(parsing: "").lines.isEmpty)
    }

    @Test func gitExtendedHeaderLinesAreFileHeaders() {
        let text = """
        diff --git a/old.txt b/new.txt
        similarity index 90%
        rename from old.txt
        rename to new.txt
        @@ -1 +1 @@
        -a
        +b
        """
        #expect(shape(UnifiedDiff(parsing: text)) == [
            .fileHeader, .fileHeader, .fileHeader, .fileHeader, .hunkHeader, .removed, .added,
        ])
    }
}
