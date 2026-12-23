import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore
@testable import EvenerUI

/// What a Recent row's two-line preview of the last reply spends its lines on:
/// the reply's words, and none of the blank lines and code fences around them.
@MainActor
struct BoardPreviewWordsTests {
    private func preview(_ message: String) -> AttributedString? {
        var summary = NavigationSessionSummary(
            ref: "local:row", hostId: "local", sessionId: "row", title: "Title", project: "", state: "idle",
            kind: "session")
        summary.lastMessage = message
        return BoardClassifier().row(summary).lastMessageWords
    }

    private func characters(_ message: String) -> String? {
        preview(message).map { String($0.characters) }
    }

    @Test(arguments: ["a\n\nb", "a\n \n\t\nb", "\n\na\nb", "a\r\n\r\nb", "a\nb\n\n"])
    func blankLinesTakeNoLine(message: String) {
        #expect(characters(message) == characters("a\nb"))
    }

    @Test(arguments: [
        "a\n\n```swift\nb\n```", "a\n```\nb\n```\n", "a\n~~~mermaid\nb\n~~~", "a\n  ````md\n\nb\n  ````",
        // The hub sends only the opening of a reply, so a block may never close.
        "a\n\n```mermaid\nb",
    ])
    func fenceLinesAreNotWords(message: String) {
        #expect(characters(message) == characters("a\nb"))
    }

    @Test func threeBackticksAroundWordsOnOneLineAreInlineCode() {
        #expect(characters("```a``` b") == characters("`a` b"))
    }

    @Test func inlineMarksAreSetAndALinkDoesNotOpen() throws {
        let words = try #require(preview("`a` **b**\n\n[c](https://example.com)"))
        #expect(String(words.characters) == characters("a b\nc"))
        #expect(words.runs.contains { $0.inlinePresentationIntent == .code })
        #expect(words.runs.contains { $0.inlinePresentationIntent == .stronglyEmphasized })
        #expect(words.runs.allSatisfy { $0.link == nil })
    }

    @Test(arguments: ["\n\n", "```swift\n```", "```"])
    func aReplyWithNoWordsHasNoPreview(message: String) {
        #expect(preview(message) == nil)
    }
}
