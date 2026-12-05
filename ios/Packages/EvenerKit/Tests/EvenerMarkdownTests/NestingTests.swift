import Testing
@testable import EvenerMarkdown

@Suite struct NestingTests {
    private func deepestPath(_ blocks: [MarkdownBlock]) -> Int {
        var deepest = 0
        var pending = blocks
        while let block = pending.popLast() {
            deepest = max(deepest, block.id.path.count)
            switch block.content {
            case .blockQuote(let children): pending += children
            case .list(let list): pending += list.items.flatMap(\.blocks)
            default: break
            }
        }
        return deepest
    }

    private func allText(_ blocks: [MarkdownBlock]) -> String {
        blocks.map(\.shownText).joined(separator: "\n")
    }

    @Test func nestingWithinTheLimitIsKept() {
        let source = (0..<MarkdownDocument.maxNestingDepth).map { String(repeating: "> ", count: $0 + 1) + "level \($0)" }
            .joined(separator: "\n")
        let blocks = MarkdownDocument.parse(source).blocks
        #expect(blocks.count == 1)
        var quote = blocks[0].quoted
        var depth = 1
        while let inner = quote?.last?.quoted {
            quote = inner
            depth += 1
        }
        #expect(depth == MarkdownDocument.maxNestingDepth)
    }

    @Test func thousandsOfQuoteMarkersAreCappedAndTheTextStays() {
        let blocks = MarkdownDocument.parse(String(repeating: ">", count: 5000) + " deep text").blocks
        #expect(deepestPath(blocks) == MarkdownDocument.maxNestingDepth + 1)
        #expect(allText(blocks).contains("deep text"))
    }

    @Test func spacedQuoteMarkersAreCappedToo() {
        let blocks = MarkdownDocument.parse(String(repeating: "> ", count: 3000) + "deep text", streaming: true).blocks
        #expect(deepestPath(blocks) == MarkdownDocument.maxNestingDepth + 1)
        #expect(allText(blocks).contains("deep text"))
    }

    @Test func quoteMarkersInsideFencedCodeAreLeftAlone() {
        let markers = String(repeating: ">", count: 40)
        let code = MarkdownDocument.parse("```\n\(markers)\n```").blocks.first?.code?.code
        #expect(code == markers)
    }

    @Test func listsNestedPastTheLimitAreFlattenedAndKeepEveryItem() {
        // 40 levels: past the model's limit, within swift-markdown's own recursion limit.
        let levels = 40
        let source = (0..<levels).map { String(repeating: "  ", count: $0) + "- item \($0)" }.joined(separator: "\n")
        let blocks = MarkdownDocument.parse(source).blocks
        // A list level adds two path components: the list's index and the item's.
        #expect(deepestPath(blocks) == MarkdownDocument.maxNestingDepth * 2 + 1)
        let text = allText(blocks)
        #expect((0..<levels).allSatisfy { text.contains("item \($0)") })
    }

    @Test func deeplyNestedEmphasisBuildsWithoutRecursing() {
        let depth = 250
        let source = String(repeating: "*a ", count: depth) + "core" + String(repeating: " b*", count: depth)
        guard let text = MarkdownDocument.parse(source).blocks.first?.paragraphText else {
            Issue.record("no paragraph")
            return
        }
        #expect(plain(text).contains("core"))
        #expect(inlineRuns(text).contains { $0.text.contains("core") && $0.intent == .emphasized })
    }
}
