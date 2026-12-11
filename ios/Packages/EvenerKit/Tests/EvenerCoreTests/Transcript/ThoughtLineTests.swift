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

    @Test func anOpenThoughtsLineLeavesItsWordsToItsBody() {
        let source = "Weighing the retry budget.\n\nMore."
        #expect(thoughtOpening(source, isOpen: false) == "Weighing the retry budget.")
        #expect(thoughtOpening(source, isOpen: true) == nil)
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
}
