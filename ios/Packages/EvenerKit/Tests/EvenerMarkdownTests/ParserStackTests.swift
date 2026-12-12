import Foundation
import Testing
@testable import EvenerMarkdown

/// Sources that nest far past what the parser's recursion survives on a
/// task's half-megabyte stack: about 200 lists, or 350 inline spans.
@Suite struct ParserStackTests {
    private static func nestedLists(_ depth: Int) -> String {
        (0..<depth).map { String(repeating: "  ", count: $0) + "- item \($0)" }.joined(separator: "\n")
    }

    private static func nestedEmphasis(_ depth: Int) -> String {
        String(repeating: "*a ", count: depth) + "core" + String(repeating: " b*", count: depth)
    }

    private static func nestedImages(_ depth: Int) -> String {
        String(repeating: "![", count: depth) + "core" + String(repeating: "](u)", count: depth)
    }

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

    // MARK: Depths that used to overflow

    @Test func listsNestedAThousandDeepParse() {
        let depth = 1000
        let blocks = MarkdownDocument.parse(Self.nestedLists(depth)).blocks
        #expect(deepestPath(blocks) == MarkdownDocument.maxNestingDepth * 2 + 1)
        let text = blocks.map(\.shownText).joined(separator: "\n")
        #expect(text.contains("item 0") && text.contains("item \(depth - 1)"))
    }

    @Test func emphasisNestedThousandsDeepParses() {
        guard let text = MarkdownDocument.parse(Self.nestedEmphasis(2000)).blocks.first?.paragraphText else {
            Issue.record("no paragraph")
            return
        }
        #expect(inlineRuns(text).contains { $0.text.contains("core") && $0.intent == .emphasized })
    }

    @Test func imagesNestedThousandsDeepParse() {
        guard let text = MarkdownDocument.parse(Self.nestedImages(2000)).blocks.first?.paragraphText else {
            Issue.record("no paragraph")
            return
        }
        #expect(inlineRuns(text).contains { $0.text == "core" && $0.link == URL(string: "u") })
    }

    @Test func emphasisNestedDeepInsideNestedListsParses() {
        let lists = Self.nestedLists(300)
        let source = lists + "\n" + String(repeating: "  ", count: 300) + Self.nestedEmphasis(800)
        #expect(MarkdownDocument.parse(source).blocks.map(\.shownText).joined().contains("core"))
    }

    @Test func aReplyStreamingIntoDeepNestingParsesAtEveryStep() {
        let reply = "Intro.\n\n" + Self.nestedEmphasis(600) + "\n\n" + Self.nestedLists(120) + "\n"
        var stream = MarkdownStream()
        var source = ""
        var index = reply.startIndex
        while index < reply.endIndex {
            let end = reply.index(index, offsetBy: 211, limitedBy: reply.endIndex) ?? reply.endIndex
            source += reply[index..<end]
            index = end
            _ = stream.update(source)
        }
        #expect(stream.update(reply) == MarkdownDocument.parse(reply, streaming: true))
    }

    @Test func parsingWorksFromAThreadWithAVerySmallStack() {
        let source = Self.nestedLists(400) + "\n\n" + Self.nestedEmphasis(1000)
        let expected = MarkdownDocument.parse(source)
        let parsed = onThread(stackSize: 64 << 10) { MarkdownDocument.parse(source) }
        #expect(parsed.value == expected)
        #expect(!expected.blocks.isEmpty)
    }

    // MARK: Depths that are bounded before the parse

    @Test func aLineOfThousandsOfListMarkersIsCappedAndTheTextStays() {
        let blocks = MarkdownDocument.parse(String(repeating: "- ", count: 5000) + "deep text").blocks
        #expect(deepestPath(blocks) == MarkdownDocument.maxNestingDepth * 2 + 1)
        #expect(blocks.map(\.shownText).joined().contains("deep text"))
    }

    @Test func orderedAndQuoteMarkersCountTowardTheSameCap() {
        let blocks = MarkdownDocument.parse(String(repeating: "1. > - ", count: 2000) + "deep text").blocks
        #expect(deepestPath(blocks) <= MarkdownDocument.maxNestingDepth * 2 + 1)
        // An escaped marker shows as the marker it was.
        let text = blocks.map(\.shownText).joined()
        #expect(text.contains("deep text") && !text.contains("\\"))
    }

    @Test func aLongThematicBreakOfSpacedMarkersIsStillABreak() {
        let rule = Array(repeating: "-", count: 40).joined(separator: " ")
        let stars = Array(repeating: "*", count: 40).joined(separator: " ")
        #expect(MarkdownDocument.parse("Above\n\n\(rule)\n\n\(stars)\n\nBelow").blocks.map(\.id.kind) == [
            .paragraph, .thematicBreak, .thematicBreak, .paragraph,
        ])
    }

    @Test func markersInsideFencedCodeAreLeftAsWritten() {
        let markers = String(repeating: "- ", count: 40) + String(repeating: ">", count: 40)
        #expect(MarkdownDocument.parse("```\n\(markers)\n```").blocks.first?.code?.code == markers)
    }

    @Test func delimitersPastTheLimitShowLiterallyAndTheRestStillParses() {
        // One paragraph with more delimiters than the largest stack holds
        // levels for. Those within the limit still nest tens of thousands deep.
        let depth = NestingLimit.maxInlineDelimiters * 3 / 5
        let source = Self.nestedEmphasis(depth) + "\n\nA **second** paragraph.\n"
        let blocks = MarkdownDocument.parse(source).blocks
        #expect(blocks.count == 2)
        #expect(blocks.last?.paragraphText.map(inlineRuns) == [
            InlineRun(text: "A "), InlineRun(text: "second", intent: .stronglyEmphasized), InlineRun(text: " paragraph."),
        ])
        guard let first = blocks.first?.paragraphText else {
            Issue.record("no paragraph")
            return
        }
        #expect(inlineRuns(first).contains { $0.text.contains("core") && $0.intent == .emphasized })
        // Every delimiter is either a span's or shown; none is lost and no backslash shows.
        #expect(plain(first).contains("*") && !plain(first).contains("\\"))
    }

    @Test func aHugeCodeBlockFullOfDelimitersIsLeftAsWritten() {
        let line = "values[index] = other_value * scale_factor\n"
        let code = String(repeating: line, count: NestingLimit.maxInlineDelimiters / 4 + 100)
        let parsed = MarkdownDocument.parse("```\n" + code + "```\n").blocks.first?.code?.code
        #expect(parsed == String(code.dropLast()))
    }

    @Test func aSourceThatCouldNestDeeperThanAnyStackIsShownAsPlainText() {
        // Nothing tells indentation this deep apart from a quarter of a million nested lists.
        let source = "Intro\n\n" + String(repeating: " ", count: ParserStack.largest / ParserStack.bytesPerLevel) + "- deep"
        let blocks = MarkdownDocument.parse(source).blocks
        #expect(blocks.map(\.id.kind) == [.paragraph])
        #expect(blocks.first?.paragraphText.map(plain) == source)

        var stream = MarkdownStream()
        _ = stream.update(String(source.dropLast(6)))
        #expect(stream.update(source) == MarkdownDocument.parse(source, streaming: true))
    }

    // MARK: The budget the stack is sized by

    @Test(arguments: [
        ("lists", ParserStackTests.nestedLists(150)),
        ("emphasis", ParserStackTests.nestedEmphasis(300)),
        ("images", ParserStackTests.nestedImages(300)),
        ("markers", String(repeating: "- ", count: 16) + ParserStackTests.nestedEmphasis(100)),
    ])
    func theParserUsesNoMoreStackThanItIsGiven(shape: String, source: String) {
        let levels = NestingLimit.apply(source, maxDepth: MarkdownDocument.maxNestingDepth).levels
        let budget = ParserStack.bytes(forLevels: levels)
        // Room to spare, so a parser that outgrows the budget is measured, not crashed.
        let used = onThread(stackSize: budget * 4) { stackTouched { _ = MarkdownDocument.parse(source) } }
        #expect(used.value <= budget, "\(shape): \(used.value) bytes for \(levels) levels")
        #expect(used.value > 0)
    }

    @Test func theBoundCountsEveryLevelASourceCanNest() {
        func levels(_ source: String) -> Int {
            NestingLimit.apply(source, maxDepth: MarkdownDocument.maxNestingDepth).levels
        }
        // Each list is two levels of the tree; each span is one.
        #expect(levels(Self.nestedLists(100)) >= 200)
        #expect(levels(Self.nestedEmphasis(100)) >= 100)
        #expect(levels("plain prose, nothing nested") < 16)
        // A new item or heading ends the paragraph before it, and its count with it.
        let items = (0..<200).map { "- **item \($0)**" }.joined(separator: "\n")
        #expect(levels(items) < 16)
        // An ordered item past the first may be paragraph text, so its delimiters add up.
        #expect(levels("*a\n2. *b\n3. *c\n4. *d") >= 4)
    }

    /// Runs `body` on a new thread with `stackSize` bytes of stack and waits for it.
    private func onThread<T: Sendable>(stackSize: Int, _ body: @escaping @Sendable () -> T) -> Outcome<T> {
        let outcome = Outcome<T>()
        let done = DispatchSemaphore(value: 0)
        let thread = Thread {
            outcome.store(body())
            done.signal()
        }
        thread.stackSize = stackSize
        thread.start()
        done.wait()
        return outcome
    }

    /// How many bytes of the current thread's stack `body` touched. Only
    /// meaningful on a new thread, whose stack starts out as zeros.
    private func stackTouched(by body: () -> Void) -> Int {
        let base = UInt(bitPattern: pthread_get_stackaddr_np(pthread_self()))
        let lowest = base - UInt(pthread_get_stacksize_np(pthread_self()))
        var marker = 0
        let top = withUnsafeMutablePointer(to: &marker) { UInt(bitPattern: $0) }
        body()
        var address = lowest
        while address < top, UnsafePointer<UInt>(bitPattern: address)?.pointee == 0 {
            address += UInt(MemoryLayout<UInt>.size)
        }
        return Int(top - address)
    }
}

/// A value handed from a helper thread back to the test that started it.
private final class Outcome<T: Sendable>: @unchecked Sendable {
    // Written once by the helper thread before it signals, and read only
    // after the test has waited for that signal.
    private var stored: T?

    func store(_ value: T) { stored = value }

    var value: T {
        guard let stored else { fatalError("read before the helper thread finished") }
        return stored
    }
}
