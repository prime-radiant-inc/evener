import Testing
@testable import EvenerMarkdown

/// How much a streaming update parses. The stream's promise is that an
/// update costs about what was added, however long the reply already is.
/// These hold it to that by counting the bytes handed to the parser, which
/// does not depend on the machine or its load. `StreamBenchmarks` prints the
/// times.
@Suite struct StreamWorkTests {
    /// Shows `reply` to a stream, then `reply + token`, and returns how many
    /// bytes the second update parsed.
    private func bytesParsed(after reply: String, appending token: String) -> Int {
        var stream = MarkdownStream()
        _ = stream.update(reply)
        let grown = reply + token
        let document = stream.update(grown)
        #expect(document == MarkdownDocument.parse(grown, streaming: true))
        return stream.parsedUTF8Count
    }

    @Test func aTokenAtTheEndOfALongMixedReplyParsesOnlyItsLastBlock() {
        let reply = StreamShapes.mixedReply
        let lastBlock = "That's it. Run `make test` and it should pass *every* time.\n\n"
        #expect(reply.hasSuffix(lastBlock))
        #expect(bytesParsed(after: String(reply.dropLast(2)), appending: " Done") <= lastBlock.utf8.count + 8)
    }

    @Test func aLineOfAnOpenCodeBlockParsesNothing() {
        #expect(bytesParsed(after: StreamShapes.openCodeBlock, appending: "    let next = value + 1\n") == 0)
    }

    @Test func aTokenInsideALineOfAnOpenCodeBlockParsesNothing() {
        #expect(bytesParsed(after: StreamShapes.openCodeBlock + "    let next", appending: " = value") == 0)
    }

    @Test func theLineThatClosesACodeBlockParsesOnlyWhatFollowsIt() {
        #expect(bytesParsed(after: StreamShapes.openCodeBlock, appending: "```\n\nDone") == "\nDone".utf8.count)
    }

    @Test func aTokenAtTheEndOfALongListParsesOnlyItsLastItem() {
        let reply = StreamShapes.longList
        let lastItem = reply.split(separator: "\n").last.map(String.init) ?? ""
        #expect(bytesParsed(after: String(reply.dropLast()), appending: " and more") <= lastItem.utf8.count + 16)
    }

    @Test func aNewItemOfALongListParsesOnlyTheLastTwoItems() {
        let reply = StreamShapes.longList
        let lastItem = reply.split(separator: "\n").last.map(String.init) ?? ""
        let newItem = "- `Sources/New.swift`: added"
        #expect(bytesParsed(after: reply, appending: newItem) <= lastItem.utf8.count + newItem.utf8.count + 16)
    }
}
