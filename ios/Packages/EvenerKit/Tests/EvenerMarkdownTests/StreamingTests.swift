import Foundation
import Testing
@testable import EvenerMarkdown

@Suite struct StreamingTests {
    private func live(_ source: String) -> [MarkdownBlock] {
        MarkdownDocument.parse(source, streaming: true).blocks
    }

    private func liveRuns(_ source: String) -> [InlineRun] {
        live(source).last?.paragraphText.map(inlineRuns) ?? []
    }

    // MARK: Open inline constructs

    @Test func unclosedStrongShowsAsStrong() {
        #expect(liveRuns("This is **bold te") == [
            InlineRun(text: "This is "),
            InlineRun(text: "bold te", intent: .stronglyEmphasized),
        ])
        // A finished reply keeps an unterminated marker literal.
        #expect(MarkdownDocument.parse("This is **bold te").blocks.first?.paragraphText.map(plain) == "This is **bold te")
    }

    @Test func unclosedNestedEmphasisClosesInsideOut() {
        #expect(liveRuns("**a *b") == [
            InlineRun(text: "a ", intent: .stronglyEmphasized),
            InlineRun(text: "b", intent: [.stronglyEmphasized, .emphasized]),
        ])
    }

    @Test func closersGoBeforeTrailingWhitespace() {
        #expect(liveRuns("~~gone ") == [InlineRun(text: "gone", intent: .strikethrough)])
    }

    @Test func halfAStrikethroughCloserIsNotShown() {
        #expect(liveRuns("so ~~gone~") == [InlineRun(text: "so "), InlineRun(text: "gone", intent: .strikethrough)])
    }

    @Test func aPartialCodeSpanCloserIsNotShown() {
        #expect(liveRuns("a ``x ` y`") == [InlineRun(text: "a "), InlineRun(text: "x ` y", intent: .code)])
    }

    @Test func emphasisOpenedOnAnEarlierLineOfTheParagraphCloses() {
        #expect(liveRuns("*one\ntwo").map(\.intent) == [.emphasized, [.emphasized, .softBreak], .emphasized])
    }

    @Test func unclosedCodeSpanShowsAsCodeAndHidesMarkersInside() {
        #expect(liveRuns("run `make **te") == [
            InlineRun(text: "run "),
            InlineRun(text: "make **te", intent: .code),
        ])
        #expect(liveRuns("a ``x ` y") == [InlineRun(text: "a "), InlineRun(text: "x ` y", intent: .code)])
    }

    @Test func unclosedLinkDestinationShowsAsALink() {
        #expect(liveRuns("see [docs](https://exa") == [
            InlineRun(text: "see "),
            InlineRun(text: "docs", link: URL(string: "https://exa")),
        ])
        #expect(liveRuns("**see [docs](https://exa") == [
            InlineRun(text: "see ", intent: .stronglyEmphasized),
            InlineRun(text: "docs", intent: .stronglyEmphasized, link: URL(string: "https://exa")),
        ])
    }

    @Test func markersThatCannotOpenAreNotClosed() {
        #expect(live("2 * 3 = 6 and a_b and \\*x").first?.paragraphText.map(plain) == "2 * 3 = 6 and a_b and *x")
    }

    @Test func emphasisDoesNotLeakAcrossBlocks() {
        let blocks = live("**open\n\nNext para")
        #expect(blocks.map(\.id.kind) == [.paragraph, .paragraph])
        #expect(blocks[1].paragraphText.map(inlineRuns) == [InlineRun(text: "Next para")])
    }

    @Test func aCompletedHeadingLineIsNotGivenClosers() {
        let blocks = live("# **Title\n")
        #expect(blocks.map(\.id.kind) == [.heading])
        #expect(live("# **Title").first.map { $0.content } == .heading(level: 1, {
            var text = AttributedString("Title")
            text.inlinePresentationIntent = .stronglyEmphasized
            return text
        }()))
    }

    @Test func listItemEmphasisCloses() {
        let item = live("- **step").first?.list?.items.first?.blocks.first
        #expect(item?.paragraphText.map(inlineRuns) == [InlineRun(text: "step", intent: .stronglyEmphasized)])
    }

    // MARK: Code fences

    @Test func unterminatedFenceIsCodeToTheEnd() {
        let blocks = live("Intro\n\n```swift\nlet x = \"**\"\n| not | a table |")
        #expect(blocks.map(\.id.kind) == [.paragraph, .codeBlock])
        #expect(blocks[1].code == MarkdownCodeBlock(language: "swift", code: "let x = \"**\"\n| not | a table |"))
    }

    @Test func aFenceOpenerIsHeldUntilItsLineEnds() {
        #expect(live("Intro\n\n```sw").map(\.id.kind) == [.paragraph])
        #expect(live("Intro\n\n```swift\n").last?.code == MarkdownCodeBlock(language: "swift", code: ""))
    }

    @Test func aPartialClosingFenceIsNotShownAsCode() {
        #expect(live("```\ncode\n``").first?.code?.code == "code")
        #expect(live("```\ncode\n```").first?.code?.code == "code")
    }

    @Test func aFenceInsideAListOrQuoteIsTracked() {
        #expect(live("- item\n\n  ```\n  **x").first?.list?.items.first?.blocks.last?.code?.code == "**x")
        #expect(live("> ```\n> | a |").first?.quoted?.first?.code?.code == "| a |")
    }

    // MARK: Dangling block markers

    @Test func danglingMarkersAreHeldUntilTheirLineHasContent() {
        for tail in ["-", "- ", "*", "+", "1.", "12)", "3", "#", "## ", "- [", "- [ ]", "- [x", "--", "==", "***", "> -", ">"] {
            let blocks = live("Para\n\n" + tail)
            #expect(blocks.map(\.id.kind) == [.paragraph], "tail \(tail.debugDescription)")
            #expect(blocks.first?.paragraphText.map(plain) == "Para", "tail \(tail.debugDescription)")
        }
    }

    @Test func aDanglingMarkerRightAfterAParagraphDoesNotMakeASetextHeading() {
        #expect(live("Para\n-").map(\.id.kind) == [.paragraph])
        #expect(live("Para\n=").map(\.id.kind) == [.paragraph])
    }

    @Test func markersWithContentAreShown() {
        #expect(live("Para\n\n- a").map(\.id.kind) == [.paragraph, .list])
        #expect(live("Para\n\n- [ ] a").last?.list?.items.first?.task == .unchecked)
        #expect(live("Para\n\n## T").last?.id.kind == .heading)
    }

    // MARK: Tables

    @Test func aTableHeaderIsHeldUntilItsDelimiterRowArrives() {
        #expect(live("Intro\n\n| a | b |").map(\.id.kind) == [.paragraph])
        #expect(live("Intro\n\n| a | b |\n").map(\.id.kind) == [.paragraph])
        #expect(live("Intro\n\n| a | b |\n|--").map(\.id.kind) == [.paragraph])
        #expect(live("Intro\n\n| a | b |\n|---|-").last?.table?.header.map(plain) == ["a", "b"])
    }

    @Test func aTableHeaderRightAfterProseIsHeldAndTheProseShown() {
        let blocks = live("Here it is:\n| a | b |\n| -")
        #expect(blocks.map(\.id.kind) == [.paragraph])
        #expect(blocks.first?.paragraphText.map(plain) == "Here it is:")
    }

    @Test func aPartialRowOfAnEstablishedTableShowsWithEmptyCells() {
        let table = live("| a | b |\n|---|---|\n| 1 | 2 |\n| 3").first?.table
        #expect(table?.rows.map { $0.map(plain) } == [["1", "2"], ["3", ""]])
    }

    @Test func aNewTableRowIsHeldUntilItHasCellText() {
        let table = "| a | b |\n|---|---|\n| 1 | 2 |\n"
        let settled = live(table)
        for tail in ["|", "| ", "| `", "| **"] {
            #expect(live(table + tail) == settled, "tail \(tail.debugDescription)")
        }
        #expect(live(table + "| `x").first?.table?.rows.count == 2)
    }

    @Test func pipeLinesThatAreNotATableAreShown() {
        let blocks = live("| one\nplain text continues")
        #expect(blocks.first?.paragraphText.map(plain) == "| one plain text continues")
    }

    @Test func emphasisInAnEarlierTableRowDoesNotLeak() {
        let table = live("| a | b |\n|---|---|\n| **x | y |\n| z | w |").first?.table
        #expect(table?.rows.map { $0.map(plain) } == [["**x", "y"], ["z", "w"]])
    }

    // MARK: Robustness

    @Test func malformedAndTruncatedInputNeverCrashes() {
        let inputs = [
            "", "\n", "\r\n", "`", "``", "```", "~~~", "*", "**", "***", "_", "[", "]", "](", "[x](", "![", "<",
            "<div", "|", "||", "|-|", "| a |\n|", "> ", ">>>>>>>>", "1.", "- [", "\\", "&", "&am", "\u{0}", "\u{1b}[31m",
            String(repeating: ">", count: 300) + " deep",
            String(repeating: "- ", count: 200) + "deep",
            String(repeating: "*", count: 500),
            String(repeating: "[", count: 500),
            String(repeating: "`", count: 500),
            "```\n" + String(repeating: "x\n", count: 50),
            "| a |\n|---|\n" + String(repeating: "| ", count: 100),
            "😀 **ünï", "a\r\nb\r\n**c", "*a **b *c **d",
        ]
        for input in inputs {
            _ = MarkdownDocument.parse(input)
            _ = MarkdownDocument.parse(input, streaming: true)
        }
    }

    @Test func everyPrefixOfARealisticReplyParses() {
        let reply = StreamingCorpus.reply
        var prefix = ""
        for character in reply {
            prefix.append(character)
            _ = MarkdownDocument.parse(prefix, streaming: true)
        }
        #expect(MarkdownDocument.parse(reply, streaming: true) == MarkdownDocument.parse(reply))
    }

    // MARK: Identity

    @Test(arguments: [StreamingCorpus.reply] + StreamingCorpus.shortReplies)
    func earlierBlockIdentitiesNeverChangeWhileStreaming(reply: String) {
        var previous = MarkdownDocument(blocks: [])
        var source = ""
        var index = reply.startIndex
        // One character at a time, so every intermediate state is checked.
        while index < reply.endIndex {
            source.append(reply[index])
            index = reply.index(after: index)

            let current = MarkdownDocument.parse(source, streaming: true)
            #expect(current.blocks.count >= previous.blocks.count, "after \(source.count) characters")
            for (old, new) in zip(previous.blocks, current.blocks) {
                #expect(old.id == new.id, "after \(source.count) characters")
            }
            // Every block before the growing one is already settled.
            for (old, new) in zip(previous.blocks.dropLast(), current.blocks) {
                #expect(old == new, "after \(source.count) characters")
            }
            for block in current.blocks where block.id.kind != .codeBlock {
                let shown = block.shownText
                #expect(!shown.contains("**") && !shown.contains("~~") && !shown.contains("`"), "\(shown.debugDescription)")
            }
            previous = current
        }
        #expect(previous == MarkdownDocument.parse(reply))
    }
}

enum StreamingCorpus {
    /// Shorter replies that stress constructs the main reply uses once, under
    /// the same no-literal-syntax rule.
    static let shortReplies = [
        "> **Note:** a *very* `code` ~~x~~ here\n> > nested **deep** text\n\nAfter **all**.\n",
        "1. **First** step with `cmd --flag`\n2. Second with [a link](https://x.com/a) inside\n   - sub *item*\n   - [ ] task **bold**\n\nEnd\n",
        "### Heading with `code` and **bold**\n\nText ***both*** and **bold *inner* bold** done.\n",
        "Use `a` then ``b c`` and **x** ~~y~~.\n\n| h1 | h2 |\n|:--|--:|\n| **a** | `b` |\n| c | ~~d~~ |\n\nok\n",
        "Para\n\n```\ncode **x**\n```\n\n~~~py\nprint(1)\n~~~\n\nend\n",
    ]

    /// Replies whose fences, quotes, HTML, and list markers sit where a scan
    /// of raw lines is most likely to misread them.
    static let trickyReplies = [
        "- ```sh\n  make test\n  ```\n- next **item\n\nAfter **all**.\n",
        "> ```\n> quoted **code\n```\nfree **code\n```\n\nPara **x\n",
        "<!--\n```\nhidden\n-->\n\nPara **one**.\n\nPara **two\n",
        "<div>\n\n```\ncode **x\n```\n\n</div>\n\nAfter **that\n",
        "Para\n\n    indented\n    ```\n    more\n\nNext **para**.\n\nLast **one\n",
        "1. Step:\n\n    ```\n    code\n        ```\n    more **x\n    ```\n\n2. Next **step\n",
        "- item\n\n    ```\n    code\n\nPara **after**.\n\nMore **text\n",
        "```\ncode\n    ```\n> ```\nmore\n```\n\nPara **x\n",
        "- a\n\n      code in item\n\n- b\n\n\n- c **x\n",
        "Text\n***\n- a\n- b\n\n- - -\n\n    code after break\n    ```\n\nNext **para\n",
        "| a | b |\n|---|---|\n| 1 | **2 |\n\n- x\n- | not | table |\n\nEnd **here\n",
        "Setext **title\n===\n\ntext\n---\n\n- item\n  ===\n\nlast **one\n",
        "\tcode\n\n\tmore code\n- item **one\n- item two\n",
        "> quote **one\n> - list in quote\n> - second **x\n\n> another quote\nlazy **line\n",
    ]

    /// A reply shaped like real agent output. It contains no literal `**`,
    /// `~~`, or backtick outside code, so any that show while streaming are leaked syntax.
    static let reply = """
    # Fixing the flaky **drain** test

    I traced the failure to a race between `drainJobs` and the *cleanup* hook.
    The hook runs on its own goroutine, so ~~sometimes~~ often it wins. See
    https://example.com/issues/42 for the original report.

    ## What changed

    1. Added a **barrier** in `drain.go` so cleanup waits.
    2. Rewrote the test to use the *scripted* provider:
       - no network
       - no sleeps
    3. Removed the retry loop.

    - [x] Reproduce locally
    - [ ] Run the full suite

    > **Note:** the barrier is cheap, under a microsecond.
    > It only blocks when a drain is in flight.

    | File | Change | Lines |
    |:-----|:------:|------:|
    | `drain.go` | barrier | 12 |
    | `drain_test.go` | **rewrite** | 80 |

    ```diff
    @@ -10,3 +10,4 @@ func drain()
     start()
    -go cleanup()
    +wg.Add(1)
    +go func() { defer wg.Done(); cleanup() }()
    ```

    ```swift
    let total = values.reduce(0, +) // **not bold**
    ```

    ---

    That's it. Run `make test` and it should pass *every* time.

    """
}
