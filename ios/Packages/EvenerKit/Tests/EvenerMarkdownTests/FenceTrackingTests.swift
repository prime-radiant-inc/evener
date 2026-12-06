import Foundation
import Testing
@testable import EvenerMarkdown

/// What a reply still arriving shows around fence-like lines. A fence marker
/// only opens or closes code where CommonMark says it does; anywhere else the
/// text after it is ordinary prose and gets the streaming preview.
@Suite struct FenceTrackingTests {
    private func live(_ source: String) -> [MarkdownBlock] {
        MarkdownDocument.parse(source, streaming: true).blocks
    }

    private func lastRuns(_ source: String) -> [InlineRun] {
        live(source).last?.paragraphText.map(inlineRuns) ?? []
    }

    private static let bold = [InlineRun(text: "Next "), InlineRun(text: "para", intent: .stronglyEmphasized)]

    // MARK: Lines that look like an opener

    @Test func backticksInsideAnIndentedCodeBlockOpenNothing() {
        let source = "Para\n\n    indented code\n    ```\n    more code\n\nNext **para"
        #expect(live(source).map(\.id.kind) == [.paragraph, .codeBlock, .paragraph])
        #expect(lastRuns(source) == Self.bold)
    }

    @Test func backticksInsideATabIndentedCodeBlockOpenNothing() {
        let source = "Para\n\n\tindented code\n\t```\n\nNext **para"
        #expect(lastRuns(source) == Self.bold)
    }

    @Test func backticksInsideIndentedCodeInAQuoteOpenNothing() {
        let source = "> Para\n>\n>     indented code\n>     ```\n\nNext **para"
        #expect(lastRuns(source) == Self.bold)
    }

    @Test func anIndentedFenceInsideAListItemStillOpensCode() {
        let blocks = live("1. Step one:\n\n    ```sh\n    make **test")
        #expect(blocks.first?.list?.items.first?.blocks.last?.code?.code == "make **test")
    }

    @Test func aFenceIndentedUnderALazyParagraphLineStillOpensCode() {
        // The second line continues the item's paragraph, so the item is still open.
        let blocks = live("- item\nlazy\n    ```\n    **x")
        #expect(blocks.first?.list?.items.first?.blocks.last?.code?.code == "**x")
    }

    @Test func afterAListEndsAnIndentedFenceLineIsCodeAgain() {
        let source = "- item\n\nPara\n\n    ```\n    code\n\nNext **para"
        #expect(lastRuns(source) == Self.bold)
    }

    // MARK: Lines that look like a closer

    @Test func indentedBackticksInsideAFenceDoNotCloseIt() {
        let blocks = live("```\ncode\n    ```\nmore **x")
        #expect(blocks.map(\.id.kind) == [.codeBlock])
        #expect(blocks.first?.code?.code == "code\n    ```\nmore **x")
    }

    @Test func aQuotedFenceLineInsideAFenceDoesNotCloseIt() {
        let blocks = live("```\ncode\n> ```\nmore **x")
        #expect(blocks.first?.code?.code == "code\n> ```\nmore **x")
    }

    @Test func aFenceOfUpToThreeSpacesClosesAFenceAtTheMargin() {
        #expect(lastRuns("```\ncode\n   ```\nNext **para") == Self.bold)
    }

    @Test func aCloserNeedsNoMoreIndentationThanItsOpenerPlusThree() {
        // The opener sits in a list item at four columns; eight is code inside it.
        let blocks = live("1. Step:\n\n    ```\n    code\n        ```\n    more **x")
        #expect(blocks.first?.list?.items.first?.blocks.last?.code?.code == "code\n    ```\nmore **x")
    }

    // MARK: Fences that end with their container

    @Test func aFenceInAQuoteEndsWhereTheQuoteEnds() {
        let source = "> ```\n> code\n\nNext **para"
        #expect(live(source).map(\.id.kind) == [.blockQuote, .paragraph])
        #expect(lastRuns(source) == Self.bold)
    }

    @Test func aFenceRightAfterAQuotedFenceOpensItsOwnCode() {
        // The unquoted line ends the quote and its code, then opens a fence at the margin.
        let blocks = live("> ```\n> quoted\n```\nfree **x")
        #expect(blocks.map(\.id.kind) == [.blockQuote, .codeBlock])
        #expect(blocks.last?.code?.code == "free **x")
    }

    @Test func aFenceInAListItemEndsWhereTheListEnds() {
        let source = "- item\n\n    ```\n    code\n\nNext **para"
        #expect(live(source).map(\.id.kind) == [.list, .paragraph])
        #expect(lastRuns(source) == Self.bold)
    }

    // MARK: A closer still being typed

    @Test func aPartialCloserIndentedPastThreeSpacesIsShownAsCode() {
        // Four columns can never close a fence at the margin, so nothing is held back.
        #expect(live("```\ncode\n    ``").first?.code?.code == "code\n    ``")
        #expect(live("```\ncode\n  ``").first?.code?.code == "code")
    }

    // MARK: Line endings

    @Test func aLoneCarriageReturnEndsALineAsItDoesForTheParser() {
        let source = "```\rcode\r```\rNext **para"
        #expect(live(source).map(\.id.kind) == [.codeBlock, .paragraph])
        #expect(lastRuns(source) == Self.bold)
    }
}
