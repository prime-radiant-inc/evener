@testable import EvenerDesign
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
    private func runs(of text: AttributedString, at range: Range<AttributedString.Index>) -> AttributedString.Runs {
        text[range].runs
    }

    @Test func theCurrentMatchInAReplyIsMarkedApartFromAnotherMatchInTheSameParagraph() throws {
        let source = "ledger first, ledger second"
        let row = MarkdownRow(id: MarkdownNodeID(path: [0], kind: .paragraph), content: .paragraph(AttributedString(source)), gap: .none)
        let matches = TranscriptMatch.occurrences(of: "ledger", in: source, block: "reply")
        try #require(matches.count == 2)

        let marked = try #require(row.marking(matches[0], among: "ledger"))
        guard case .paragraph(let text) = marked.content else { throw CancellationError() }
        let current = try #require(matches[0].inlineRange(in: text))
        let other = try #require(matches[1].inlineRange(in: text))

        #expect(runs(of: text, at: current).allSatisfy { $0.swiftUI.backgroundColor == Theme.accent })
        #expect(runs(of: text, at: current).allSatisfy { $0.swiftUI.foregroundColor == Theme.onAccent })
        #expect(runs(of: text, at: other).allSatisfy { $0.swiftUI.backgroundColor == Theme.selection })
        #expect(runs(of: text, at: other).allSatisfy { $0.swiftUI.foregroundColor == nil })
        #expect(text.runs.allSatisfy { $0.inlinePresentationIntent == nil })
    }

    @Test func theCurrentMatchInAListItemIsMarkedApartFromTheOthersAround() throws {
        let source = "- ledger first and ledger second"
        let matches = TranscriptMatch.occurrences(of: "ledger", in: source, block: "reply")
        try #require(matches.count == 2)

        let text = FindPassage(result: matches[0], isCurrent: true, words: "ledger").passageText
        let grounds = text.runs.compactMap { run in
            run.swiftUI.backgroundColor.map { ($0, run.swiftUI.foregroundColor, String(text[run.range].characters)) }
        }
        try #require(grounds.count == 2)
        #expect(grounds[0].0 == Theme.accent)
        #expect(grounds[0].1 == Theme.onAccent)
        #expect(grounds[0].2 == matches[0].matched)
        #expect(grounds[1].0 == Theme.selection)
        #expect(grounds[1].1 == nil)
        #expect(text.runs.allSatisfy { $0.inlinePresentationIntent == nil })
    }

    @Test func aResultsMatchSitsOnTheSelectionGroundAndIsNotBold() throws {
        let source = "before the ledger after"
        let match = try #require(TranscriptMatch.occurrences(of: "ledger", in: source, block: "reply").first)
        let text = FindPassage(result: match).passageText

        let marked = text.runs.filter { $0.swiftUI.backgroundColor != nil }
        #expect(marked.count == 1)
        #expect(marked.allSatisfy { $0.swiftUI.backgroundColor == Theme.selection })
        #expect(marked.allSatisfy { $0.swiftUI.foregroundColor == nil })
        #expect(marked.allSatisfy { String(text[$0.range].characters) == match.matched })
        #expect(text.runs.allSatisfy { $0.inlinePresentationIntent == nil })
    }

    @Test func aBoardSearchMatchSitsOnTheSelectionGroundInPrimaryInkAndNothingElseDoes() throws {
        var preview = AttributedString("some words here")
        let range = try #require(preview.range(of: "words"))
        preview[range][SearchMatchAttribute.self] = true

        let painted = preview.paintingSearchMatches()
        let grounded = painted.runs.filter { $0.swiftUI.backgroundColor == Theme.selection }
        #expect(grounded.count == 1)
        #expect(grounded.allSatisfy { painted[$0.range].characters.elementsEqual(preview[range].characters) })
        #expect(grounded.allSatisfy { $0.swiftUI.foregroundColor == Theme.ink })
        #expect(painted.runs.filter { $0.swiftUI.foregroundColor != nil }.count == 1)
        #expect(painted.runs.allSatisfy { $0.inlinePresentationIntent == nil })
    }

    @Test func inASentMessageEveryMatchIsReversedAndTheCurrentOneIsNotOnTheAccentFill() throws {
        let source = "ledger first, ledger second"
        let matches = TranscriptMatch.occurrences(of: "ledger", in: source, block: "message")
        try #require(matches.count == 2)
        let rendered = MarkdownLinks.inline(source, tracksSource: true)
        let text = SessionMarkdownText.marked(rendered, source: source, findMatch: matches[0], findWords: "ledger")

        for match in matches {
            let range = try #require(match.inlineRange(in: text, markdownSource: source))
            #expect(text[range].runs.allSatisfy { $0.swiftUI.backgroundColor == Theme.onFill })
            #expect(text[range].runs.allSatisfy { $0.swiftUI.foregroundColor == Theme.accentFill })
        }
        #expect(text.runs.allSatisfy { $0.swiftUI.backgroundColor != Theme.accent })
    }

    /// "see ledger words now", with the middle two words carrying `style`.
    private func styledParagraph(
        marking mark: (AttributedString, TranscriptMatch) -> AttributedString?,
        apply style: (inout AttributedSubstring) -> Void
    ) throws -> (text: AttributedString, range: Range<AttributedString.Index>) {
        let source = "see ledger words now"
        var text = AttributedString(source)
        let words = try #require(text.range(of: "ledger words"))
        style(&text[words])
        let match = try #require(TranscriptMatch.occurrences(of: "ledger", in: source, block: "reply").first)
        let marked = try #require(mark(text, match))
        let styled = InlineStyling.styled(marked, in: .message, codeSize: nil)
        return (styled, try #require(match.inlineRange(in: styled)))
    }

    @Test func theCurrentMatchInsideALinkKeepsItsMarkAndTheLink() throws {
        let link = try #require(URL(string: "https://example.com/ledger"))
        let (text, range) = try styledParagraph(
            marking: { $0.marking($1, ground: Theme.accent, ink: Theme.onAccent) },
            apply: { $0.link = link })
        #expect(text[range].runs.allSatisfy { $0.swiftUI.foregroundColor == Theme.onAccent })
        #expect(text[range].runs.allSatisfy { $0.swiftUI.backgroundColor == Theme.accent })
        #expect(text[range].runs.allSatisfy { $0.link == link })
        #expect(text[range].runs.allSatisfy { $0.swiftUI.underlineStyle != nil })
    }

    @Test func theCurrentMatchInsideStruckThroughTextKeepsItsMarkAndTheLine() throws {
        let (text, range) = try styledParagraph(
            marking: { $0.marking($1, ground: Theme.accent, ink: Theme.onAccent) },
            apply: { $0.inlinePresentationIntent = .strikethrough })
        #expect(text[range].runs.allSatisfy { $0.swiftUI.foregroundColor == Theme.onAccent })
        #expect(text[range].runs.allSatisfy { $0.swiftUI.strikethroughStyle != nil })
    }

    @Test func anotherMatchInsideALinkKeepsTheLinksInk() throws {
        let link = try #require(URL(string: "https://example.com/ledger"))
        let (text, range) = try styledParagraph(
            marking: { text, _ in text.marking("ledger") },
            apply: { $0.link = link })
        #expect(text[range].runs.allSatisfy { $0.swiftUI.backgroundColor == Theme.selection })
        #expect(text[range].runs.allSatisfy { $0.swiftUI.foregroundColor == Theme.accentInk })
        #expect(text[range].runs.allSatisfy { $0.link == link })
    }

    @Test func aSentMessagesReversedMarkInsideALinkKeepsItsInk() throws {
        let link = try #require(URL(string: "https://example.com/ledger"))
        let (text, range) = try styledParagraph(
            marking: { $0.marking($1, ground: Theme.onFill, ink: Theme.accentFill) },
            apply: { $0.link = link })
        #expect(text[range].runs.allSatisfy { $0.swiftUI.foregroundColor == Theme.accentFill })
        #expect(text[range].runs.allSatisfy { $0.link == link })
    }

    @Test func aPathMarkedByFindKeepsItsLinkAndItsMark() throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        var code = AttributedString("src/config.go")
        code.inlinePresentationIntent = .code
        let row = MarkdownRow(
            id: MarkdownNodeID(path: [0], kind: .paragraph),
            content: .paragraph(AttributedString("See ") + code), gap: .none)
        guard case .paragraph(let marked) = row.marking("config").content else { throw CancellationError() }

        let linked = WorkingFile.linkingPaths(in: marked, model: model)

        let path = try #require(linked.range(of: "src/config.go"))
        #expect(linked[path].runs.allSatisfy { $0.link == URL(filePath: "/project/src/config.go") })
        let match = try #require(linked.range(of: "config"))
        #expect(linked[match].runs.allSatisfy { $0.swiftUI.backgroundColor == Theme.selection })
        #expect(linked[path].runs.filter { $0.swiftUI.backgroundColor != nil }.count == 1)
    }
}
