import EvenerDesign
import EvenerMarkdown
import Foundation
import SwiftUI
import Testing
@testable import EvenerCore
@testable import EvenerUI

/// How a match is marked: the current match on the accent fill, any other
/// match on the selection ground, and neither one bold.
@MainActor
struct MatchMarkTests {
    private func paragraphText(_ row: MarkdownRow) throws -> AttributedString {
        guard case .paragraph(let text) = row.content else {
            Issue.record("Expected a paragraph")
            throw CancellationError()
        }
        return text
    }

    @Test func theCurrentMatchInAReplyIsMarkedApartFromTheOtherMatches() throws {
        let source = "ledger first, ledger second"
        let row = MarkdownRow(id: MarkdownNodeID(path: [0], kind: .paragraph), content: .paragraph(AttributedString(source)), gap: .none)
        let matches = TranscriptMatch.occurrences(of: "ledger", in: source, block: "reply")
        try #require(matches.count == 2)

        let current = try paragraphText(try #require(row.marking(matches[0])))
        let range = try #require(matches[0].inlineRange(in: current))
        #expect(current[range].runs.allSatisfy { $0.swiftUI.backgroundColor == Theme.accent })
        #expect(current[range].runs.allSatisfy { $0.swiftUI.foregroundColor == Theme.onAccent })

        let others = try paragraphText(row.marking("ledger"))
        let otherRange = try #require(matches[0].inlineRange(in: others))
        #expect(others[otherRange].runs.allSatisfy { $0.swiftUI.backgroundColor == Theme.selection })
        #expect(others[otherRange].runs.allSatisfy { $0.swiftUI.foregroundColor == Theme.ink })
        #expect(others[otherRange].runs.allSatisfy { $0.inlinePresentationIntent == nil })
    }

    @Test func aResultsMatchSitsOnTheSelectionGroundAndIsNotBold() throws {
        let source = "before the ledger after"
        let match = try #require(TranscriptMatch.occurrences(of: "ledger", in: source, block: "reply").first)
        let text = FindPassage(result: match).passageText

        let marked = text.runs.filter { $0.swiftUI.backgroundColor != nil }
        #expect(marked.count == 1)
        #expect(marked.allSatisfy { $0.swiftUI.backgroundColor == Theme.selection })
        #expect(marked.allSatisfy { String(text[$0.range].characters) == match.matched })
        #expect(text.runs.allSatisfy { $0.inlinePresentationIntent == nil })
    }

    @Test func aBoardSearchMatchSitsOnTheSelectionGroundAndNothingElseDoes() {
        var preview = AttributedString("some words here")
        let range = preview.range(of: "words")!
        preview[range][SearchMatchAttribute.self] = true

        let painted = preview.paintingSearchMatches()
        let grounded = painted.runs.filter { $0.swiftUI.backgroundColor == Theme.selection }
        #expect(grounded.count == 1)
        #expect(grounded.allSatisfy { painted[$0.range].characters.elementsEqual(preview[range].characters) })
        #expect(painted.runs.allSatisfy { $0.swiftUI.foregroundColor == nil })
        #expect(painted.runs.allSatisfy { $0.inlinePresentationIntent == nil })
    }
}
