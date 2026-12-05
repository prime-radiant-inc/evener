import Testing
@testable import EvenerUI

struct CommandPreviewTests {
    @Test func shortCommandsStayWholeIncludingQuotedNewlines() {
        #expect(shellCommandPreview("git status --short") == nil)
        #expect(shellCommandPreview("printf '%s\\n' 'one\ntwo'") == nil)
    }

    @Test func aMultilineCommitShowsOnlyItsLeadingLines() throws {
        let command = "git add --all && git commit -m 'Review\n\n" +
            (1...15).map { "Changed file \($0)." }.joined(separator: "\n") + "'"
        let preview = try #require(shellCommandPreview(command))
        #expect(preview.hasPrefix("git add --all && git commit"))
        #expect(!preview.contains("Changed file 1."))
        #expect(preview.split(separator: "\n", omittingEmptySubsequences: false).count <= 2)
    }

    @Test func aSingleLongCommandKeepsItsLeadingArgument() throws {
        let command = "git diff " + String(repeating: "🐈", count: 110)
        let preview = try #require(shellCommandPreview(command))
        #expect(preview.hasPrefix("git diff 🐈"))
        #expect(preview.count < command.count)
    }
}
