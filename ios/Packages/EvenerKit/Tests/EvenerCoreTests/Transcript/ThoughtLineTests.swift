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

    /// The cases of `outline_test.go` and `reasoningFormat.test.ts`.
    @Test(arguments: [
        ("first line\nsecond line\n  \nthird line", "third line"),
        ("first line\r\nsecond line\r\n", "second line"),
        ("## plan\n- **ship** `it`", "ship it"),
        ("__bold__ _em_", "bold em"),
        ("![diagram](https://x/image_(1).png)", "diagram"),
        ("![**diagram**](https://x)", "diagram"),
        ("[docs](https://x/path_(1)/docs)", "docs"),
        ("- [ ] **task**", "task"),
        ("> > quoted words", "quoted words"),
        ("> ## heading", "heading"),
        ("## heading `code` ordinary_path_name", "heading code ordinary_path_name"),
        ("`ordinary_path_name *`", "ordinary_path_name *"),
        ("intro\n```", "intro"),
        ("intro\n```go", "intro"),
        ("intro\n~~~", "intro"),
        ("intro\n---", "intro"),
        ("intro\n***", "intro"),
        ("intro\n___", "intro"),
        ("intro\n- - -", "intro"),
        ("***Ship the fix***", "Ship the fix"),
        ("**bold *italic***", "bold italic"),
        (#"*a\*b*"#, "a*b"),
        ("a **** b", "a **** b"),
        ("___lead___", "lead"),
        ("    - item", "- item"),
        ("<https://x>", "https://x"),
        ("## Plan ##", "Plan"),
        ("# - item", "- item"),
    ])
    func theLastLineWithWordsIsReadAsTheHubReadsIt(source: String, line: String) {
        #expect(lastMeaningfulThoughtLine(source) == line)
    }

    @Test func aThoughtWithNoWordsHasNoLastLine() {
        #expect(lastMeaningfulThoughtLine("") == nil)
        #expect(lastMeaningfulThoughtLine(" \n\n \n---") == nil)
    }

    @Test func aLongLastLineIsCutAt120CodePointsWithAnEllipsis() {
        let exact = String(repeating: "a", count: 120)
        #expect(lastMeaningfulThoughtLine(exact) == exact)
        #expect(lastMeaningfulThoughtLine(exact + " extra") == exact + "…")
        let beforeASpace = String(repeating: "a", count: 119)
        #expect(lastMeaningfulThoughtLine(beforeASpace + " extra") == beforeASpace + "…")
        let emoji = String(repeating: "🙂", count: 120)
        #expect(lastMeaningfulThoughtLine(emoji + " more") == emoji + "…")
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
        #expect(facts.preview == lastMeaningfulThoughtLine(text))
        #expect(facts.tokens == approximateTokenCount(text))
    }

    @Test func aStreamingThoughtHoldsToItsOpeningWordsUntilItIsFinished() {
        let text = "Weighing the retry budget.\n\nSo the budget goes in the dispatcher."
        let streaming = ThoughtLineFacts(
            text: text, preview: nil, characterCount: nil, isStreaming: true, isOpen: false)
        #expect(streaming.preview == "Weighing the retry budget.")
        let finished = ThoughtLineFacts(text: text, preview: nil, characterCount: nil, isOpen: false)
        #expect(finished.preview == "So the budget goes in the dispatcher.")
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
