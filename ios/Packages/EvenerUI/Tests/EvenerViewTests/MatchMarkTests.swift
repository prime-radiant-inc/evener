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

    /// A sent message marks words against the same light tint as its links.
    private func markedWords(_ source: String, finding words: String, keptMatch: TranscriptMatch? = nil) -> [String] {
        let text = SessionMarkdownText.marked(source, findWords: words, keptMatch: keptMatch)
        var words: [String] = []
        for run in text.runs {
            guard let ground: Color = run.swiftUI.backgroundColor else { continue }
            #expect(ground == (keptMatch == nil ? Theme.selection : Theme.accent))
            #expect(run.swiftUI.foregroundColor == (keptMatch == nil ? Theme.ink : Theme.onAccent))
            words.append(String(text[run.range].characters))
        }
        return words
    }

    @Test func aSentMessageMarksEveryMatchFindCounts() {
        #expect(markedWords("ledger first, Ledger second", finding: "ledger") == ["ledger", "Ledger"])
    }

    @Test func aSentMessageDistinguishesTheCurrentFindMatchFromTheOthers() throws {
        let source = "ledger first, Ledger second"
        let matches = TranscriptMatch.occurrences(of: "ledger", in: source, block: "message")
        let selected = try #require(matches.last)
        let text = SessionMarkdownText.marked(source, findWords: "ledger", keptMatch: selected)
        let first = try #require(text.range(of: "ledger"))
        let current = try #require(text.range(of: "Ledger"))
        #expect(text[first].swiftUI.backgroundColor == Theme.selection)
        #expect(text[current].swiftUI.backgroundColor == Theme.accent)
        #expect(text[current].swiftUI.foregroundColor == Theme.onAccent)
    }

    /// Find has closed, or a search on the Board led here: there are no words,
    /// only the one match.
    @Test func aSentMessageKeepsTheMarkOfTheOneMatchLeftWithoutWords() throws {
        let source = "ledger first, Ledger second"
        let second = try #require(TranscriptMatch.occurrences(of: "ledger", in: source, block: "message").last)
        #expect(markedWords(source, finding: "", keptMatch: second) == ["Ledger"])
    }

    @Test func aSentMessageMarksNothingThatFindDoesNotCount() {
        #expect(markedWords("use the `config` file", finding: "the config file") == [])
        #expect(markedWords("git status, then git **status**.", finding: "git status") == ["git status"])
    }

    @Test func aMatchInALinksAddressMarksNothingAndLaterMatchesAreStillMarked() {
        #expect(markedWords("[docs](https://example.com/ledger) then ledger", finding: "ledger") == ["ledger"])
    }

    @Test func aMatchInAParagraphWithAnEscapeOrAnEntityIsMarked() {
        #expect(markedWords("2 \\* 3 goes in the ledger", finding: "ledger") == ["ledger"])
        #expect(markedWords("fish &amp; chips in the ledger", finding: "ledger") == ["ledger"])
    }

    @Test func aMatchBesideABareIDThatReadsAsItsTitleStaysMarked() {
        let job = "job_02wMz5TxvEMoJEDTDGOTil_000000000123"
        let marked = SessionMarkdownText.marked("\(job) wrote the ledger", findWords: "ledger")
        let linked = SessionEntityLink.linkingBareIDs(in: marked, titles: [job: "Nightly rollup"])
        var grounded: [String] = []
        for run in linked.runs where run.swiftUI.backgroundColor != nil {
            grounded.append(String(linked[run.range].characters))
        }
        #expect(grounded == ["ledger"])
        #expect(linked.runs.contains { $0.link?.absoluteString == job })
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

    @Test func aSentCodeLinkKeepsItsDestinationAndUsesTheMarksInkOnlyOnTheMatch() throws {
        let link = try #require(URL(string: "https://example.com/ledger"))
        let source = "Use `git` on [`ledger.go`](\(link.absoluteString))"
        let text = SessionMarkdownText.marked(source, findWords: "ledger")
        let command = try #require(text.range(of: "git"))
        #expect(text[command].inlinePresentationIntent?.contains(.code) == true)
        let file = try #require(text.range(of: "ledger.go"))
        #expect(text[file].link == link)
        let match = try #require(text.range(of: "ledger"))
        #expect(text[match].swiftUI.backgroundColor == Theme.selection)
        #expect(text[match].swiftUI.foregroundColor == Theme.ink)
        let rest = try #require(text.range(of: ".go"))
        #expect(text[rest].swiftUI.backgroundColor == nil)
        #expect(text[rest].swiftUI.foregroundColor == nil)
    }

    @Test func onlyTheCurrentReplyAndSessionTakeInferredFileLinks() async throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        let source = MarkdownLinks.inline("[notes](https://example.org) src/config.go")
        let scan = try #require(MarkdownFileScan(source: source, model: model))
        let immediate = scan.text(using: nil)
        #expect(immediate == source)
        #expect(immediate.runs.compactMap(\.link) == [URL(string: "https://example.org")!])

        let result = await scan.run()
        #expect(!scan.allowsSplit(using: result))
        let linked = scan.text(using: result)
        #expect(linked.characters.elementsEqual(source.characters))
        #expect(linked.runs.compactMap(\.link) == [URL(string: "https://example.org")!, URL(filePath: "/project/src/config.go")])

        for edit in [source + AttributedString(" now"), source.marking("config")] {
            let updated = try #require(MarkdownFileScan(source: edit, model: model))
            #expect(updated.text(using: result) == edit)
        }
        var moved = model
        moved.cwd = "/other"
        model.ref = "remote:next"
        for session in [moved, model] {
            let updated = try #require(MarkdownFileScan(source: source, model: session))
            #expect(updated.text(using: result) == source)
        }
        let cancelled = await Task {
            withUnsafeCurrentTask { $0?.cancel() }
            return await scan.run()
        }.value
        #expect(scan.text(using: cancelled) == source)
    }

    @Test func aFileNamedForAJobDoesNotTemporarilyBecomeAJobLink() async throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        let path = "reports/job_02wMz5TxvEMoJEDTDGOTil_000000000123.log"
        let source = AttributedString(path)
        let scan = try #require(MarkdownFileScan(source: source, model: model))
        let immediate = scan.text(using: nil) { SessionEntityLink.linkingBareIDs(in: $0) }
        #expect(immediate == source)
        let linked = scan.text(using: await scan.run()) { SessionEntityLink.linkingBareIDs(in: $0) }
        #expect(linked.characters.elementsEqual(source.characters))
        #expect(linked.runs.compactMap(\.link) == [URL(filePath: "/project/" + path)])
    }

    @Test func adjacentJobAndDelegateIDsRemainLinks() {
        let job = "job_02wMz5TxvEMoJEDTDGOTil_000000000123"
        let delegate = "dlg_02wMz5TxvEMoJEDTDGOTil"
        let source = AttributedString("Compare \(job)/\(delegate).")
        #expect(SessionEntityLink.linkingBareIDs(in: source).runs.compactMap(\.link) == [URL(string: job)!, URL(string: delegate)!])
    }

    @Test func aRejectedFileCandidateAllowsSplittingALongFindPassage() async throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        let source = AttributedString(String(repeating: "example.com/docs/a.md ", count: 40))
        let scan = try #require(MarkdownFileScan(source: source, model: model))
        #expect(!scan.allowsSplit(using: nil))
        #expect(scan.allowsSplit(using: await scan.run()))
    }

    @Test func aLongPlainFindPassageWithASlashNeedsNoFileScan() {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        let source = AttributedString(String(repeating: "Use and/or here. ", count: 40))
        #expect(MarkdownFileScan(source: source, model: model) == nil)
    }

    @Test func aPathMarkedByFindKeepsItsLinkAndItsMark() async throws {
        var model = ThreadModel(ref: "remote:worker", threadId: "worker", lastFrameAt: .now)
        model.cwd = "/project"
        var code = AttributedString("src/config.go")
        code.inlinePresentationIntent = .code
        let row = MarkdownRow(
            id: MarkdownNodeID(path: [0], kind: .paragraph),
            content: .paragraph(AttributedString("See ") + code), gap: .none)
        guard case .paragraph(let marked) = row.marking("config").content else { throw CancellationError() }

        let scan = try #require(MarkdownFileScan(source: marked, model: model))
        let linked = scan.text(using: await scan.run())

        let path = try #require(linked.range(of: "src/config.go"))
        #expect(linked[path].runs.allSatisfy { $0.link == URL(filePath: "/project/src/config.go") })
        let match = try #require(linked.range(of: "config"))
        #expect(linked[match].runs.allSatisfy { $0.swiftUI.backgroundColor == Theme.selection })
        #expect(linked[path].runs.filter { $0.swiftUI.backgroundColor != nil }.count == 1)
    }
}
