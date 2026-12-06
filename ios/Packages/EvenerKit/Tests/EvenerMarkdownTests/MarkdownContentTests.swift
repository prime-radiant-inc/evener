import Testing
@testable import EvenerMarkdown

@Suite struct LineWindowTests {
    @Test func aShortTextIsShownWhole() {
        let window = LineWindow(of: "one\ntwo\nthree", limit: 5, preview: 3)
        #expect(window.shown == "one\ntwo\nthree")
        #expect(window.lineCount == 3 && window.hiddenLineCount == 0)
    }

    @Test func aTextAtTheLimitIsShownWhole() {
        let text = (1...5).map { "line \($0)" }.joined(separator: "\n")
        #expect(LineWindow(of: text, limit: 5, preview: 3).hiddenLineCount == 0)
    }

    @Test func aTextPastTheLimitShowsOnlyItsPreview() {
        let text = (1...6).map { "line \($0)" }.joined(separator: "\n")
        let window = LineWindow(of: text, limit: 5, preview: 3)
        #expect(window.shown == "line 1\nline 2\nline 3")
        #expect(window.lineCount == 6 && window.hiddenLineCount == 3)
    }

    @Test func aTrailingNewlineIsNotALine() {
        #expect(LineWindow(of: "one\ntwo\n", limit: 5, preview: 3).lineCount == 2)
        #expect(LineWindow(of: "", limit: 5, preview: 3).lineCount == 0)
    }

    @Test func otherLineEndingsCountAsLines() {
        let window = LineWindow(of: "a\r\nb\r\nc\r\nd", limit: 3, preview: 2)
        #expect(window.shown == "a\r\nb")
        #expect(window.lineCount == 4)
    }
}

@Suite struct MarkdownStreamFinishTests {
    /// Streams `reply` up to each of its prefixes, then finishes there.
    private func expectFinishMatchesParse(_ reply: String) {
        var stream = MarkdownStream()
        var source = ""
        for character in reply {
            source.append(character)
            _ = stream.update(source)
            var finishing = stream
            #expect(finishing.finish(source) == MarkdownDocument.parse(source), "after \(source.debugDescription)")
        }
    }

    @Test func finishingAtAnyPointGivesTheSettledParse() {
        expectFinishMatchesParse(StreamingCorpus.reply)
    }

    @Test(arguments: StreamingCorpus.shortReplies + StreamingCorpus.trickyReplies)
    func finishingAShortOrTrickyReplyGivesTheSettledParse(reply: String) {
        expectFinishMatchesParse(reply)
    }

    @Test func finishingInsideAnOpenFenceKeepsAnUnfinishedCloserAsCode() {
        var stream = MarkdownStream()
        _ = stream.update("```\ncode\n``")
        #expect(stream.finish("```\ncode\n``").blocks.first?.code?.code == "code\n``")
    }

    @Test func finishingAReplyNeverStreamedParsesItWhole() {
        var stream = MarkdownStream()
        #expect(stream.finish(StreamingCorpus.reply) == MarkdownDocument.parse(StreamingCorpus.reply))
    }

    @Test func finishingReusesWhatStreamingSettled() {
        let reply = StreamShapes.longList
        var stream = MarkdownStream()
        _ = stream.update(reply)
        #expect(stream.finish(reply) == MarkdownDocument.parse(reply))
        #expect(stream.parsedUTF8Count < 512)
    }
}

@MainActor
@Suite struct MarkdownContentTests {
    private func kinds(_ content: MarkdownContent) -> [MarkdownNodeID.Kind] {
        content.rows.map(\.id.kind)
    }

    @Test func aSourceIsParsedIntoRows() async {
        let content = MarkdownContent()
        #expect(content.rows.isEmpty)
        await content.update("# Title\n\nBody **text**.\n\n- one\n- two\n", isStreaming: false).value
        #expect(kinds(content) == [.heading, .paragraph, .listItem, .listItem])
        #expect(!content.isStreaming)
    }

    @Test func aStreamingSourceShowsItsUnfinishedEndTheWayItWillSettle() async {
        let content = MarkdownContent()
        await content.update("Working on **the fi", isStreaming: true).value
        #expect(content.isStreaming)
        #expect(content.rows == MarkdownDocument.parse("Working on **the fi", streaming: true).rows)

        await content.update("Working on **the fi", isStreaming: false).value
        #expect(!content.isStreaming)
        #expect(content.rows == MarkdownDocument.parse("Working on **the fi").rows)
    }

    @Test func updatesThatArriveWhileOneIsParsingCollapseIntoTheLatest() async {
        let content = MarkdownContent()
        var source = ""
        var last: Task<Void, Never>?
        for word in ["One ", "**two** ", "three\n\n", "- four\n", "- five"] {
            source += word
            last = content.update(source, isStreaming: true)
        }
        await last?.value
        #expect(content.rows == MarkdownDocument.parse(source, streaming: true).rows)
        #expect(content.source == source)
    }

    @Test func rowsBeforeTheLastAreTheSameValuesAfterAnUpdate() async {
        let content = MarkdownContent()
        await content.update("First para.\n\nSecond para.\n\nThird", isStreaming: true).value
        let before = content.rows
        await content.update("First para.\n\nSecond para.\n\nThird para grows", isStreaming: true).value
        #expect(Array(content.rows.prefix(2)) == Array(before.prefix(2)))
        #expect(content.rows.last != before.last)
    }

    @Test func aSourceThatIsReplacedIsParsedAfresh() async {
        let content = MarkdownContent()
        await content.update("Old text.\n\nMore old text", isStreaming: true).value
        await content.update("New.", isStreaming: false).value
        #expect(content.rows == MarkdownDocument.parse("New.").rows)
    }

    @Test func theCacheKeepsOneContentPerKey() async {
        let cache = MarkdownContentCache<String>()
        let first = cache.content(for: "item-1")
        #expect(cache.content(for: "item-1") === first)
        #expect(cache.content(for: "item-2") !== first)

        await cache.update("item-1", source: "Hello **there**", isStreaming: false).value
        #expect(kinds(first) == [.paragraph])

        cache.removeAll(except: ["item-2"])
        #expect(cache.content(for: "item-1") !== first)
    }
}
