import Testing
@testable import EvenerMarkdown

@Suite struct MarkdownStreamTests {
    /// Feeds `reply` through a stream in chunks and checks every update
    /// against the pure streaming parse of the same source.
    private func expectMatchesPureParse(_ reply: String, chunk: Int = 1) {
        var stream = MarkdownStream()
        var source = ""
        var index = reply.startIndex
        while index < reply.endIndex {
            let end = reply.index(index, offsetBy: chunk, limitedBy: reply.endIndex) ?? reply.endIndex
            source += reply[index..<end]
            index = end
            let updated = stream.update(source)
            #expect(updated == MarkdownDocument.parse(source, streaming: true), "after \(source.debugDescription)")
        }
    }

    @Test func everyPrefixOfTheCorpusMatchesThePureParse() {
        expectMatchesPureParse(StreamingCorpus.reply)
    }

    @Test(arguments: StreamingCorpus.shortReplies)
    func everyPrefixOfAShortReplyMatchesThePureParse(reply: String) {
        expectMatchesPureParse(reply)
    }

    @Test func listsThatContinueAcrossBlankLinesStayOneList() {
        expectMatchesPureParse("- one\n\n- two\n\n  continued\n\n- three\n\nAfter.\n")
    }

    @Test func indentedCodeAcrossBlankLinesStaysOneBlock() {
        expectMatchesPureParse("Intro\n\n    code one\n\n    code two\n\nAfter.\n")
    }

    @Test func fencesWithBlankLinesInsideStayOneBlock() {
        expectMatchesPureParse("```\na\n\nb\n\n```\n\nAfter.\n")
    }

    @Test func htmlBlocksThatSpanBlankLinesStayOneBlock() {
        expectMatchesPureParse("<!--\n\nhidden\n\n-->\n\nAfter.\n")
    }

    @Test func linkReferenceDefinitionsResolveAcrossTheWholeReply() {
        expectMatchesPureParse("See [the docs][d].\n\nMore text.\n\n[d]: https://example.com\n", chunk: 3)
    }

    @Test func linkReferenceDefinitionsInsideListItemsAndQuotesResolve() {
        expectMatchesPureParse("See [the docs][d].\n\nMore text.\n\n- [d]: https://example.com\n", chunk: 3)
        expectMatchesPureParse("See [the docs][d].\n\nMore text.\n\n1. > [d]: https://example.com\n", chunk: 3)
    }

    @Test func aSourceThatOnlyCanonicallyMatchesTheSettledTextStartsOver() {
        var stream = MarkdownStream()
        _ = stream.update("Cafe\u{301}.\n\nNext para.\n\nTh")
        let replaced = "Caf\u{e9}.\n\nNext para.\n\nThird"
        #expect(stream.update(replaced) == MarkdownDocument.parse(replaced, streaming: true))
    }

    @Test func aSourceThatIsNotAnExtensionStartsOver() {
        var stream = MarkdownStream()
        _ = stream.update("First para.\n\nSecond para.\n\nThird")
        let replaced = "Other.\n\nThing"
        #expect(stream.update(replaced) == MarkdownDocument.parse(replaced, streaming: true))
    }

    @Test func aSourceThatReplacesAnOpenCodeBlockStartsOver() {
        var stream = MarkdownStream()
        _ = stream.update("```\none\ntwo\nthr")
        let replaced = "```\nuno\ndos\ntres"
        #expect(stream.update(replaced) == MarkdownDocument.parse(replaced, streaming: true))
    }

    @Test func settledBlocksAreReusedUnchanged() {
        var stream = MarkdownStream()
        let first = stream.update("# Title\n\nBody one.\n\nBody tw")
        let second = stream.update("# Title\n\nBody one.\n\nBody two.\n\nNext")
        #expect(Array(second.blocks.prefix(2)) == Array(first.blocks.prefix(2)))
        #expect(second.blocks.map(\.id.path) == [[0], [1], [2], [3]])
    }

    // MARK: Inside one long block

    @Test(arguments: [1, 2, 5, 64])
    func aFencedCodeBlockGrowsLineByLine(chunk: Int) {
        expectMatchesPureParse(Self.fencedFile, chunk: chunk)
    }

    @Test(arguments: ["\r\n", "\r"])
    func aFencedCodeBlockGrowsWithOtherLineEndings(terminator: String) {
        let reply = Self.fencedFile.replacing("\n", with: terminator)
        expectMatchesPureParse(reply)
        expectMatchesPureParse(reply, chunk: 3)
    }

    @Test func aDiffBlockGrowsLineByLine() {
        expectMatchesPureParse("```diff\n@@ -1,2 +1,3 @@\n keep\n-old\n+new\n+more\n```\n\nApplied.\n")
    }

    @Test func aFenceRightAfterProseSettlesTheProse() {
        expectMatchesPureParse("Here **it** is:\n```sh\nmake `test`\n```\nAnd *then* more.\n")
    }

    @Test func aFenceThatNeverClosesStaysCode() {
        expectMatchesPureParse("```\ncode\n``\n`````\n  ~~~\n    ```\n> ```\nstill **code")
    }

    @Test func aLongerFenceIsClosedOnlyByOneAsLong() {
        expectMatchesPureParse("````md\n```swift\nlet x = 1\n```\n````\n\nAfter **that**.\n")
    }

    @Test(arguments: [1, 2, 5, 64])
    func aLongListGrowsItemByItem(chunk: Int) {
        expectMatchesPureParse(Self.listOfEverything, chunk: chunk)
    }

    @Test func anOrderedListKeepsItsNumbersAsItGrows() {
        expectMatchesPureParse("7. seven **a\n8. eight\n9) nine\n10. ten\n\nAfter.\n")
    }

    @Test func aListRightAfterIndentedCodeGrowsItemByItem() {
        expectMatchesPureParse("    code line\n- one **a\n- two **b\n- three `c\n")
    }

    @Test func itemsThatAreNotItemsAfterAllAreNotSettled() {
        expectMatchesPureParse("- one\n- - -\n- two\n\n* * *\n\n- three\n-\n- four\n- [ ] task\n- [x] done **x\n")
    }

    // MARK: Text the line scan can misread

    @Test(arguments: StreamingCorpus.trickyReplies)
    func everyPrefixOfATrickyReplyMatchesThePureParse(reply: String) {
        expectMatchesPureParse(reply)
        expectMatchesPureParse(reply, chunk: 4)
    }

    /// Replies assembled from lines that stress block structure, fed in
    /// uneven chunks. The generator is seeded, so every run sees the same
    /// replies.
    @Test(arguments: 0..<600)
    func assembledRepliesMatchThePureParse(seed: UInt64) {
        var random = SplitMix64(seed: seed)
        let lineCount = 4 + Int(random.next() % 12)
        let terminator = seed % 9 == 0 ? "\r\n" : "\n"
        let reply = (0..<lineCount).map { _ in
            let line = Self.fragments[Int(random.next() % UInt64(Self.fragments.count))]
            // One line in three sits deeper than it was written.
            let pick = Int(random.next() % UInt64(Self.prefixes.count * 3))
            return (pick < Self.prefixes.count ? Self.prefixes[pick] : "") + line
        }.joined(separator: terminator)

        var stream = MarkdownStream()
        var source = ""
        var index = reply.startIndex
        while index < reply.endIndex {
            let step = 1 + Int(random.next() % 9)
            let end = reply.index(index, offsetBy: step, limitedBy: reply.endIndex) ?? reply.endIndex
            source += reply[index..<end]
            index = end
            let updated = stream.update(source)
            #expect(updated == MarkdownDocument.parse(source, streaming: true), "seed \(seed) after \(source.debugDescription)")
        }
    }

    private static let fencedFile = """
    Here is the file:

    ```swift
    struct Drain {
        var jobs: [Job] = []   // **not bold**

        mutating func run() {
            for job in jobs { job.start() }
        }
    }
       ```
    ```` not a closer
    ``

    ```

    That closes it. Now a *second* block:
    ~~~
    plain
    ~~~
    Done.

    """

    private static let listOfEverything = """
    What I did:

    - Read `drain.go` and the *cleanup* hook
    - Wrote the barrier:

      ```go
      wg.Add(1)
      ```

      It waits for **cleanup**.
    - Ran the suite
      twice, lazily
    continued here
    - [x] Reproduced
    - [ ] Shipped **soon
    1. A new list starts here
    2. And goes on with a [link](https://example.com/a
    3. Three

       Loose paragraph in three.

    4. Four
    * Another list, another marker
    * Its second item

    After the lists.

    """

    private static let prefixes = ["  ", "    ", "> ", "   ", "\t", "      ", "- ", ">"]

    private static let fragments = [
        "", "", "text **bold** more", "*em", "plain text", "- item", "- item **x", "  - nested", "    continued",
        "1. one", "2. two", "10) ten", "> quote", "> - quoted item", ">", "> > deep", "```", "```swift", "~~~", "````",
        "    ```", "   ```", "  ```", "\t```", "> ```", "- ```", "1. ```sh", "| a | b |", "|---|---|", "| 1 | 2 |",
        "# Heading", "## **Two", "---", "===", "* * *", "- - -", "<div>", "<!--", "-->", "</div>", "<b>bold</b>",
        "text with `code", "    indented code", "\tTabbed", "a\rb", "trailing  ", "- [ ] task", "- [x", "+ plus",
        "https://example.com/x", "![image](u)", "[link](u", "~~strike", "  two spaces", "-", "*", "1.", "\\",
        "[ref]: https://example.com",
    ]
}

/// A small seeded generator, so assembled replies are the same on every run.
private struct SplitMix64 {
    var state: UInt64

    init(seed: UInt64) {
        // Not the step below, or neighboring seeds would walk the same sequence one apart.
        state = (seed &+ 1) &* 0xD1B5_4A32_D192_ED03
    }

    mutating func next() -> UInt64 {
        state &+= 0x9E37_79B9_7F4A_7C15
        var mixed = state
        mixed = (mixed ^ (mixed >> 30)) &* 0xBF58_476D_1CE4_E5B9
        mixed = (mixed ^ (mixed >> 27)) &* 0x94D0_49BB_1331_11EB
        return mixed ^ (mixed >> 31)
    }
}
