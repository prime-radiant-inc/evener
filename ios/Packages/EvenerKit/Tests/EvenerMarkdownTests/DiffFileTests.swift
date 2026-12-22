import Testing
@testable import EvenerMarkdown

/// A diff read as the files it changes: what a diff view shows.
@Suite struct DiffFileTests {
    private typealias Kind = DiffFile.Row.Kind

    @Test func aGitDiffIsSplitIntoItsFilesWithPathsAndCounts() {
        let diff = UnifiedDiff(parsing: """
        diff --git a/Sources/drain.go b/Sources/drain.go
        index 1111111..2222222 100644
        --- a/Sources/drain.go
        +++ b/Sources/drain.go
        @@ -10,2 +10,3 @@ func drain()
         start()
        -go cleanup()
        +wg.Add(1)
        +go func() { defer wg.Done(); cleanup() }()
        @@ -40,2 +41,2 @@
         done()
        -return
        +return nil
        diff --git a/notes.txt b/notes.txt
        new file mode 100644
        --- /dev/null
        +++ b/notes.txt
        @@ -0,0 +1,2 @@
        +first
        +second
        """)
        let files = diff.files
        #expect(files.map(\.path) == ["Sources/drain.go", "notes.txt"])
        #expect(files.map(\.change) == [.modified, .added])
        #expect(files.map(\.additions) == [3, 2])
        #expect(files.map(\.deletions) == [2, 0])
        // Header lines are told by the file's path and change; they are not rows.
        #expect(files[0].rows.map(\.kind) == [
            .hunk, .context, .removed, .added, .added,
            .hunk, .context, .removed, .added,
        ])
        #expect(files[0].rows[0].text == "func drain()")
        #expect(files[0].rows[5].text.isEmpty)
        #expect(files[0].rows[2].oldNumber == 11 && files[0].rows[3].newNumber == 11)
    }

    @Test func aDeletedOrRenamedFileSaysSo() {
        let deleted = UnifiedDiff(parsing: "diff --git a/old.txt b/old.txt\ndeleted file mode 100644\n--- a/old.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-gone\n")
        #expect(deleted.files.map(\.path) == ["old.txt"])
        #expect(deleted.files.map(\.change) == [.deleted])

        let renamed = UnifiedDiff(parsing: "diff --git a/one.txt b/two.txt\nsimilarity index 90%\nrename from one.txt\nrename to two.txt\n--- a/one.txt\n+++ b/two.txt\n@@ -1 +1 @@\n-a\n+b\n")
        #expect(renamed.files.map(\.path) == ["two.txt"])
        #expect(renamed.files.map(\.change) == [.renamed(from: "one.txt")])
    }

    @Test func aDiffWithNoHeadersIsOneUnnamedFile() {
        let files = UnifiedDiff(parsing: "@@ -1,2 +1,2 @@\n keep\n-old\n+new\n").files
        #expect(files.count == 1)
        #expect(files[0].path == nil)
        #expect(files[0].rows.map(\.kind) == [.hunk, .context, .removed, .added])
        #expect(files[0].additions == 1 && files[0].deletions == 1)
    }

    @Test func pathsOutsideAGitDiffAreKeptWhole() {
        let files = UnifiedDiff(parsing: "--- a/keep/this\n+++ a/keep/this\n-x\n+y\n").files
        #expect(files.map(\.path) == ["a/keep/this"])
    }

    @Test func aTimestampAfterThePathIsDropped() {
        let files = UnifiedDiff(parsing: "--- old.c\t2026-11-30 10:00:00\n+++ new.c\t2026-11-30 10:01:00\n@@ -1 +1 @@\n-a\n+b\n").files
        #expect(files.map(\.path) == ["new.c"])
    }

    @Test func theNoNewlineMarkerIsANoteThatCountsForNeitherSide() {
        let file = UnifiedDiff(parsing: "@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+b\n").files[0]
        #expect(file.rows.map(\.kind) == [.hunk, .removed, .note, .added])
        #expect(file.additions == 1 && file.deletions == 1)
    }

    @Test func aPatchInTheApplyPatchFormatIsSplitAtItsFileLines() {
        let files = UnifiedDiff(parsing: """
        *** Begin Patch
        *** Update File: Sources/drain.go
        @@
         start()
        -go cleanup()
        +wg.Add(1)
        *** Add File: notes.txt
        +first
        *** Delete File: old.txt
        *** End Patch
        """).files
        #expect(files.map(\.path) == ["Sources/drain.go", "notes.txt", "old.txt"])
        #expect(files.map(\.change) == [.modified, .added, .deleted])
        #expect(files[0].rows.map(\.kind) == [.hunk, .context, .removed, .added])
        #expect(files[1].rows.map(\.kind) == [.added])
        #expect(files[2].rows.isEmpty)
    }

    // MARK: Edits synthesized into a diff

    /// `apply_patch` strips the whitespace around a header's path, so the
    /// path here is the one it touched. Spaces inside a name stay.
    @Test(arguments: ["Add", "Update", "Delete"])
    func aPatchHeadersPathHasNoWhitespaceAroundIt(verb: String) {
        let patch = "*** Begin Patch\n*** \(verb) File:   docs/release notes.md \t\n*** End Patch\n"
        #expect(UnifiedDiff(parsing: patch).files.map(\.path) == ["docs/release notes.md"])
    }

    @Test func aMovesPathsHaveNoWhitespaceAroundThem() {
        let patch = "*** Begin Patch\n*** Update File:  old notes.md \n*** Move to:  new notes.md \n@@\n-one\n+two\n*** End Patch\n"
        let files = UnifiedDiff(parsing: patch).files
        #expect(files.map(\.path) == ["new notes.md"])
        #expect(files.map(\.change) == [.renamed(from: "old notes.md")])
    }

    @Test func oneEditIsItsOldLinesRemovedAndItsNewLinesAdded() {
        let diff = UnifiedDiff(path: "a.go", edits: [DiffEdit(old: "one\ntwo", new: "uno")])
        let files = diff.files
        #expect(files.map(\.path) == ["a.go"])
        #expect(files[0].rows.map(\.kind) == [.removed, .removed, .added])
        #expect(files[0].rows.map(\.text) == ["one", "two", "uno"])
        #expect(files[0].additions == 1 && files[0].deletions == 2)
        // No line numbers are known for an edit.
        #expect(files[0].rows.allSatisfy { $0.oldNumber == nil && $0.newNumber == nil })
    }

    @Test func severalEditsAreSeparatedLikeHunks() {
        let diff = UnifiedDiff(path: "a.go", edits: [
            DiffEdit(old: "one", new: "uno"),
            DiffEdit(old: "two\nthree", new: "dos"),
        ])
        #expect(diff.files[0].rows.map(\.kind) == [.hunk, .removed, .added, .hunk, .removed, .removed, .added])
    }

    @Test func editLinesThatLookLikeHeadersStayContent() {
        let diff = UnifiedDiff(path: "a.md", edits: [DiffEdit(old: "--- heading\n--", new: "+++ heading\n++")])
        #expect(diff.files[0].rows.map(\.kind) == [.removed, .removed, .added, .added])
        #expect(diff.files[0].rows.map(\.text) == ["--- heading", "--", "+++ heading", "++"])
    }

    @Test func anEditThatOnlyAddsOrOnlyRemovesHasNoEmptyLineOnTheOtherSide() {
        #expect(UnifiedDiff(path: "a", edits: [DiffEdit(old: "", new: "added\n")]).files[0].rows.map(\.kind) == [.added])
        #expect(UnifiedDiff(path: "a", edits: [DiffEdit(old: "gone", new: "")]).files[0].rows.map(\.kind) == [.removed])
        #expect(UnifiedDiff(path: "a", edits: []).files.isEmpty)
    }

    // MARK: The widest line number

    @Test func theGutterIsSizedByTheLargestNumberShown() {
        let file = UnifiedDiff(parsing: "@@ -98,3 +98,4 @@\n a\n-b\n+c\n+d\n e\n").files[0]
        #expect(file.largestLineNumber == 101)
        #expect(UnifiedDiff(path: "a", edits: [DiffEdit(old: "x", new: "y")]).files[0].largestLineNumber == nil)
    }

    @Test func aHeaderPathIsLeftOutOnlyWhereThePageSubjectIsThatPath() {
        let edit = UnifiedDiff(parsing: "*** Begin Patch\n*** Update File: a.txt\n@@\n-one\n+two\n*** End Patch\n").files[0]
        #expect(edit.isNamed(by: "a.txt"))
        #expect(!edit.isNamed(by: nil))
        #expect(!edit.isNamed(by: "b.txt"))

        // The subject of a move is the path it started at; the file's path is where it went.
        let move = UnifiedDiff(parsing: "*** Begin Patch\n*** Update File: a.txt\n*** Move to: c.txt\n@@\n-one\n+two\n*** End Patch\n").files[0]
        #expect(move.path == "c.txt")
        #expect(!move.isNamed(by: "a.txt"))
        #expect(move.isNamed(by: "c.txt"))
    }
}
