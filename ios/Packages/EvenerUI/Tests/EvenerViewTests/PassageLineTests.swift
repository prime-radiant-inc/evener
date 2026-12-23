import EvenerDesign
import EvenerMarkdown
import Foundation
import SwiftUI
import Testing
import UIKit
@testable import EvenerCore
@testable import EvenerUI

/// A text with a match marked in it says which of its lines the match is
/// on, so the page can rest with that line in sight.
@MainActor
struct PassageLineTests {
    private static let lineCount = 12
    private static let lines = (1...lineCount).map { "Stage \($0) checked" }.joined(separator: "\n")

    private func match(_ words: String, in source: String) throws -> TranscriptMatch {
        try #require(TranscriptMatch.occurrences(of: words, in: source, block: "block").first)
    }

    private func paragraph(_ source: String, marking match: TranscriptMatch) throws -> MarkdownRowView {
        let row = MarkdownRow(
            id: MarkdownNodeID(path: [0], kind: .paragraph), content: .paragraph(AttributedString(source)), gap: .none)
        return MarkdownRowView(try #require(row.marking(match)))
    }

    /// The bottom of the match's line in `view` on screen, and the view's height.
    private func reported(by view: some View) throws -> (line: CGFloat, height: CGFloat) {
        var reported: (line: CGFloat, height: CGFloat)?
        let controller = UIHostingController(rootView: view
            .backgroundPreferenceValue(PassageLine.self) { line in
                GeometryReader { proxy in
                    let bottom = line.map { proxy[$0].maxY }
                    let height = proxy.size.height
                    Color.clear.onChange(of: bottom, initial: true) {
                        if let bottom { reported = (bottom, height) }
                    }
                }
            }
            .fixedSize(horizontal: false, vertical: true)
            .frame(width: 320, alignment: .leading))
        let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 360, height: 900))
        window.rootViewController = controller
        window.makeKeyAndVisible()
        defer { window.isHidden = true }
        for _ in 0..<20 where reported == nil {
            RunLoop.main.run(until: Date().addingTimeInterval(0.01))
            controller.view.layoutIfNeeded()
        }
        return try #require(reported)
    }

    private func expectLine(_ number: Int, of reported: (line: CGFloat, height: CGFloat)) {
        let lineHeight = reported.height / CGFloat(Self.lineCount)
        #expect(abs(reported.line - lineHeight * CGFloat(number)) < lineHeight / 2)
    }

    @Test(arguments: [1, 7, 12]) func aReplysParagraphSaysWhichLineItsMatchIsOn(line: Int) throws {
        let match = try match("Stage \(line) ", in: Self.lines)
        expectLine(line, of: try reported(by: paragraph(Self.lines, marking: match)))
    }

    @Test(arguments: [1, 7, 12]) func aSentMessageSaysWhichLineItsMatchIsOn(line: Int) throws {
        let match = try match("Stage \(line) ", in: Self.lines)
        expectLine(line, of: try reported(by: SessionMarkdownText(Self.lines, keptMatch: match)))
    }

    /// The lines of a paragraph break where its width ends, not where its
    /// source does.
    @Test func theLastWordOfAWrappedParagraphIsOnItsLastLine() throws {
        let source = String(repeating: "Every reservation settles before the next batch. ", count: 12) + "Rollout"
        let measured = try reported(by: paragraph(source, marking: match("Rollout", in: source)))
        #expect(abs(measured.line - measured.height) < 1)
    }
}
