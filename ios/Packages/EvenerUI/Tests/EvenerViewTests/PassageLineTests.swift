import EvenerMarkdown
import Foundation
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerDesign
@testable import EvenerUI

/// A text with a match marked in it says which of its lines the match is
/// on, so the page can rest with that line in sight.
@MainActor
struct PassageLineTests {
    private static let lineCount = 12
    private static let lines = (1...lineCount).map { "Stage \($0) checked" }.joined(separator: "\n")

    private struct Drawn: Equatable {
        let line: CGRect?
        let size: CGSize
    }

    private func match(_ words: String, in source: String) throws -> TranscriptMatch {
        try #require(TranscriptMatch.occurrences(of: words, in: source, block: "block").first)
    }

    private func paragraph(_ source: String, marking match: TranscriptMatch) throws -> MarkdownRowView {
        let row = MarkdownRow(
            id: MarkdownNodeID(path: [0], kind: .paragraph), content: .paragraph(AttributedString(source)), gap: .none)
        return MarkdownRowView(try #require(row.marking(match)))
    }

    /// `view` on screen in a column 320 points wide, with what it reports as
    /// the line of its match once its layout has settled.
    private func drawn(_ view: some View) throws -> Drawn {
        var drawn: Drawn?
        let controller = UIHostingController(rootView: view
            .backgroundPreferenceValue(PassageLine.self) { line in
                GeometryReader { proxy in
                    let now = Drawn(line: line.map { proxy[$0] }, size: proxy.size)
                    Color.clear.onChange(of: now, initial: true) { drawn = now }
                }
            }
            .fixedSize(horizontal: false, vertical: true)
            .frame(width: 320, alignment: .leading))
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 900))
        window.rootViewController = controller
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        for _ in 0..<10 {
            RunLoop.main.run(until: Date().addingTimeInterval(0.01))
            controller.view.layoutIfNeeded()
        }
        return try #require(drawn)
    }

    private func expectLine(_ number: Int, of drawn: Drawn) throws {
        let line = try #require(drawn.line)
        let lineHeight = drawn.size.height / CGFloat(Self.lineCount)
        #expect(abs(line.maxY - lineHeight * CGFloat(number)) < lineHeight / 2)
    }

    @Test(arguments: [1, 7, 12]) func aReplysParagraphSaysWhichLineItsMatchIsOn(line: Int) throws {
        let match = try match("Stage \(line) ", in: Self.lines)
        try expectLine(line, of: drawn(paragraph(Self.lines, marking: match)))
    }

    @Test(arguments: [1, 7, 12]) func aSentMessageSaysWhichLineItsMatchIsOn(line: Int) throws {
        let match = try match("Stage \(line) ", in: Self.lines)
        try expectLine(line, of: drawn(SessionMarkdownText(Self.lines, keptMatch: match)))
    }

    /// The lines of a paragraph break where its width ends, not where its
    /// source does.
    @Test func theLastWordOfAWrappedParagraphIsOnItsLastLine() throws {
        let source = String(repeating: "Every reservation settles before the next batch. ", count: 12) + "Rollout"
        let drawn = try drawn(paragraph(source, marking: match("Rollout", in: source)))
        #expect(abs(try #require(drawn.line).maxY - drawn.size.height) < 1)
    }

    /// The line of `words` in a code block holding `code`.
    private func line(of words: String, inCode code: String) throws -> CGRect? {
        let match = try match(words, in: code)
        return try drawn(CodeBlockView(code: code, language: "js").environment(\.codePassage, match.utf16Range)).line
    }

    @Test func aCodeBlockSaysWhereAMatchIsOnlyAmongTheLinesItShows() throws {
        let code = (1...40).map { "step_\($0)();" }.joined(separator: "\n")
        let first = try #require(try line(of: "step_1()", inCode: code))
        let third = try #require(try line(of: "step_3()", inCode: code))
        #expect(third.maxY > first.maxY)
        #expect(try line(of: "step_30()", inCode: code) == nil)
    }

    /// A match that runs off a code block's side needs more width than the
    /// block has, whatever stands on the lines above it.
    @Test func aCodeBlockSaysHowWideItMustBeToShowAMatch() throws {
        let code = "const near = 1\nconst far = \"\(String(repeating: "a", count: 120))\"\nconst last = 2"
        #expect(try #require(try line(of: "near", inCode: code)).width < 320)
        #expect(try #require(try line(of: "aaa\"", inCode: code)).width > 320)
        #expect(try #require(try line(of: "last", inCode: code)).width < 320)
    }

    /// The line of `words` in a diff block whose source is `code`.
    private func line(of words: String, inDiff code: String) throws -> CGRect? {
        let match = try match(words, in: code)
        let diff = DiffView(UnifiedDiff(parsing: code), source: code)
        return try drawn(diff.environment(\.codePassage, match.utf16Range)).line
    }

    @Test func aDiffSaysWhereAMatchIsOnlyAmongTheLinesItDraws() throws {
        let code = "--- a/steps\n+++ b/steps\n@@ -1,40 +1,40 @@\n"
            + (1...40).map { "+step_\($0)();" }.joined(separator: "\n")
        let first = try #require(try line(of: "step_1()", inDiff: code))
        let third = try #require(try line(of: "step_3()", inDiff: code))
        #expect(third.maxY > first.maxY)
        #expect(try line(of: "step_30()", inDiff: code) == nil)
        // The header names the path and the gutter draws the marker.
        #expect(try line(of: "a/steps", inDiff: code) == nil)
        #expect(try line(of: "+step_1()", inDiff: code) == nil)
    }

    /// The gutter stands left of the code, so a match needs its width too.
    @Test func aDiffSaysHowWideItMustBeToShowAMatch() throws {
        let code = " const near = 1\n+const far = \"\(String(repeating: "a", count: 120))\"\n-const last = 2"
        #expect(try #require(try line(of: "near", inDiff: code)).width < 320)
        #expect(try #require(try line(of: "aaa\"", inDiff: code)).width > 320)
        #expect(try #require(try line(of: "last", inDiff: code)).width < 320)
    }
}
