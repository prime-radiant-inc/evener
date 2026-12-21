import Foundation
import Testing
@testable import EvenerCore

@Suite struct ThoughtLineTests {
    @Test func theOpeningWordsAreTheFirstParagraphWithItsMarkdownReadAway() {
        let source = "**Weighing** the `retry` budget.\nThen the rest.\n\n- one\n- two"
        #expect(thoughtOpening(source) == "Weighing the retry budget. Then the rest.")
    }

    @Test func aThoughtThatOpensOnBlankLinesOrAListStillHasOpeningWords() {
        #expect(thoughtOpening("\n\n  \n- first item\n- second") == "first item")
    }

    @Test func aThoughtWithNoTextHasNoOpeningWords() {
        #expect(thoughtOpening("") == nil)
        #expect(thoughtOpening(" \n\n ") == nil)
    }

    @Test func theEstimateGrowsWithTheText() {
        let short = approximateTokenCount(String(repeating: "word ", count: 40))
        let long = approximateTokenCount(String(repeating: "word ", count: 4_000))
        #expect(short > 0)
        #expect(long > short * 10)
    }

    @Test func theEstimateIsRoundedSoItNeverLooksExact() {
        for length in [1, 7, 37, 123, 999, 4_321, 98_765] {
            let estimate = approximateTokenCount(String(repeating: "a", count: length))
            // One significant figure, and never under ten.
            #expect(estimate >= 10)
            let significant = String(estimate).trimmingCharacters(in: CharacterSet(charactersIn: "0"))
            #expect(significant.count == 1, "\(estimate) for \(length) characters looks exact")
        }
    }

    @Test func anEmptyThoughtIsEstimatedAtNothing() {
        #expect(approximateTokenCount("") == 0)
    }

    @Test func aThoughtWithTheHubsPreviewShowsItAndUsesItsCharacterCount() {
        let text = "Weighing the retry budget.\n\n" + String(repeating: "more ", count: 400)
        let facts = ThoughtLineFacts(
            text: text, preview: "So the budget goes in the dispatcher.", characterCount: 4_000, isOpen: false)
        #expect(facts.preview == "So the budget goes in the dispatcher.")
        #expect(facts.tokens == approximateTokenCount(String(repeating: "a", count: 4_000)))
        #expect(facts.tokens > approximateTokenCount(text))
    }

    @Test func anOutlinedThoughtShowsTheHubsPreviewAndIsSizedByItsRecordedLength() {
        // An outlined thought's text is only its preview until its body arrives.
        let preview = "So the budget goes in the dispatcher."
        let facts = ThoughtLineFacts(text: preview, preview: preview, characterCount: 4_000, isOpen: false)
        #expect(facts.preview == preview)
        #expect(facts.tokens == approximateTokenCount(String(repeating: "a", count: 4_000)))
        #expect(facts.tokens > approximateTokenCount(preview))
    }

    @Test func aThoughtWithoutHubMetadataFallsBackToItsOwnWordsAndLength() {
        let text = "Weighing the retry budget.\n\n" + String(repeating: "more ", count: 400)
        let facts = ThoughtLineFacts(text: text, preview: "", characterCount: 0, isOpen: false)
        #expect(facts.preview == thoughtOpening(text))
        #expect(facts.tokens == approximateTokenCount(text))
    }

    @Test func anOpenThoughtsFactsLeaveItsWordsToItsBody() {
        let facts = ThoughtLineFacts(
            text: "Weighing.", preview: "So the budget goes in the dispatcher.", characterCount: 4_000, isOpen: true)
        #expect(facts.preview == nil)
        #expect(facts.tokens == approximateTokenCount(String(repeating: "a", count: 4_000)))
    }

    @Test func anOpenThoughtWithOnlyItsPreviewKeepsThePreviewVisible() {
        let preview = "So the budget goes in the dispatcher."
        let facts = ThoughtLineFacts(text: "", preview: preview, characterCount: 4_000, isOpen: true)
        #expect(facts.preview == preview)
        #expect(facts.tokens == approximateTokenCount(String(repeating: "a", count: 4_000)))
    }
}
