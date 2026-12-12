import Foundation
import Testing
@testable import EvenerMarkdown

@Suite struct BlockModelTests {
    private func parse(_ source: String) -> [MarkdownBlock] {
        MarkdownDocument.parse(source).blocks
    }

    @Test func paragraph() {
        let blocks = parse("Hello world")
        #expect(blocks.count == 1)
        #expect(blocks[0].id == MarkdownNodeID(path: [0], kind: .paragraph))
        #expect(blocks[0].paragraphText.map(plain) == "Hello world")
    }

    @Test func headingsCarryTheirLevel() {
        let blocks = parse((1...6).map { String(repeating: "#", count: $0) + " H\($0)" }.joined(separator: "\n"))
        let levels = blocks.compactMap { block -> Int? in
            if case .heading(let level, let text) = block.content, plain(text) == "H\(level)" { return level }
            return nil
        }
        #expect(levels == [1, 2, 3, 4, 5, 6])
        #expect(blocks.map(\.id.kind) == Array(repeating: .heading, count: 6))
        #expect(parse("Setext\n===").first?.content == parse("# Setext").first?.content)
    }

    @Test func fencedCodeKeepsTheFirstInfoWordAsLanguageAndDropsTheFinalNewline() {
        let blocks = parse("```swift title=\"x\"\nlet x = 1\n\nprint(x)\n```")
        #expect(blocks[0].code == MarkdownCodeBlock(language: "swift", code: "let x = 1\n\nprint(x)"))
        #expect(blocks[0].id.kind == .codeBlock)
    }

    @Test func codeWithoutAnInfoStringHasNoLanguage() {
        #expect(parse("```\nplain\n```")[0].code == MarkdownCodeBlock(language: nil, code: "plain"))
        #expect(parse("    indented\n    code")[0].code == MarkdownCodeBlock(language: nil, code: "indented\ncode"))
        #expect(parse("~~~\ntilde\n~~~")[0].code?.code == "tilde")
    }

    @Test func codeBlockTaggedDiffCarriesItsDiff() {
        let text = "@@ -1 +1 @@\n-a\n+b"
        for tag in ["diff", "patch", "Diff"] {
            let code = parse("```\(tag)\n\(text)\n```")[0].code
            #expect(code?.diff == UnifiedDiff(parsing: text))
        }
        #expect(parse("```swift\n-a\n```")[0].code?.diff == nil)
    }

    @Test func blockQuotesNestAndTheirChildrenHavePaths() {
        let blocks = parse("> outer\n>\n> > inner")
        #expect(blocks.count == 1)
        #expect(blocks[0].id == MarkdownNodeID(path: [0], kind: .blockQuote))
        let outer = blocks[0].quoted ?? []
        #expect(outer.count == 2)
        #expect(outer[0].id == MarkdownNodeID(path: [0, 0], kind: .paragraph))
        #expect(outer[0].paragraphText.map(plain) == "outer")
        #expect(outer[1].id == MarkdownNodeID(path: [0, 1], kind: .blockQuote))
        let inner = outer[1].quoted ?? []
        #expect(inner.map(\.id) == [MarkdownNodeID(path: [0, 1, 0], kind: .paragraph)])
        #expect(inner.first?.paragraphText.map(plain) == "inner")
    }

    @Test func nestedListsKeepTheirMarkersAndItems() throws {
        let blocks = parse("- a\n- b\n\n  3. c\n  4. d\n- e")
        let list = try #require(blocks.first?.list)
        #expect(list.marker == .bullet)
        #expect(list.items.count == 3)
        #expect(list.items.map(\.id) == (0..<3).map { MarkdownNodeID(path: [0, $0], kind: .listItem) })
        let second = list.items[1]
        #expect(second.blocks.first?.paragraphText.map(plain) == "b")
        #expect(second.blocks.first?.id == MarkdownNodeID(path: [0, 1, 0], kind: .paragraph))
        let nested = try #require(second.blocks.last?.list)
        #expect(second.blocks.last?.id == MarkdownNodeID(path: [0, 1, 1], kind: .list))
        #expect(nested.marker == .ordered(start: 3))
        #expect(nested.items.compactMap { $0.blocks.first?.paragraphText.map(plain) } == ["c", "d"])
        #expect(nested.items[1].id == MarkdownNodeID(path: [0, 1, 1, 1], kind: .listItem))
    }

    @Test func orderedListStartsAtItsFirstNumber() {
        #expect(parse("1. one\n2. two").first?.list?.marker == .ordered(start: 1))
        #expect(parse("7) seven").first?.list?.marker == .ordered(start: 7))
    }

    @Test func taskListItemsCarryTheirCheckedState() {
        let items = parse("- [ ] todo\n- [x] done\n- [X] also\n- plain").first?.list?.items ?? []
        #expect(items.map(\.task) == [.unchecked, .checked, .checked, nil])
        #expect(items.first?.blocks.first?.paragraphText.map(plain) == "todo")
    }

    @Test func listItemsCanHoldQuotesAndCode() {
        let item = parse("1. step\n\n   ```sh\n   make\n   ```\n\n   > note").first?.list?.items.first
        #expect(item?.blocks.map(\.id.kind) == [.paragraph, .codeBlock, .blockQuote])
        #expect(item?.blocks[1].code == MarkdownCodeBlock(language: "sh", code: "make"))
    }

    @Test func quotesCanHoldLists() {
        let quoted = parse("> - a\n> - b").first?.quoted ?? []
        #expect(quoted.first?.list?.items.count == 2)
    }

    @Test func tablesCarryHeaderRowsAndAlignment() throws {
        let source = """
        | Left | Center | Right | None |
        |:-----|:------:|------:|------|
        | 1 | **2** | 3 | 4 |
        | 5 |
        | 6 | 7 | 8 | 9 | 10 |
        """
        let table = try #require(parse(source).first?.table)
        #expect(table.alignments == [.left, .center, .right, .unspecified])
        #expect(table.header.map(plain) == ["Left", "Center", "Right", "None"])
        #expect(table.rows.map { $0.map(plain) } == [
            ["1", "2", "3", "4"],
            ["5", "", "", ""],
            ["6", "7", "8", "9"],
        ])
        #expect(inlineRuns(table.rows[0][1]) == [InlineRun(text: "2", intent: .stronglyEmphasized)])
    }

    @Test func cellsReadAsGFMDoesWithoutSpans() throws {
        // swift-cmark reads "||" and "^" as column and row spans; GFM reads
        // them as an empty cell and a literal caret.
        let table = try #require(parse("| a | b | c |\n|---|---|---|\n| x || z |\n| ^ | y | |").first?.table)
        #expect(table.rows.map { $0.map(plain) } == [["x", "", "z"], ["^", "y", ""]])
    }

    @Test func thematicBreak() {
        #expect(parse("a\n\n---\n\nb").map(\.id.kind) == [.paragraph, .thematicBreak, .paragraph])
        #expect(parse("***")[0].content == .thematicBreak)
    }

    @Test func rawHTMLBlocksAreLiteralText() {
        let blocks = parse("<div class=\"x\">\n<script>alert(1)</script>\n</div>")
        #expect(blocks.count == 1)
        #expect(blocks[0].paragraphText.map(plain) == "<div class=\"x\">\n<script>alert(1)</script>\n</div>")
        #expect(blocks[0].paragraphText.map(inlineRuns)?.allSatisfy { $0.intent == nil && $0.link == nil } == true)
    }

    @Test func emptyAndBlankSourcesHaveNoBlocks() {
        #expect(parse("").isEmpty)
        #expect(parse("   \n\n\t\n").isEmpty)
    }

    @Test func parsingIsSafeOffTheMainActor() async {
        let source = "# Title\n\nSome **text**."
        let results = await withTaskGroup(of: MarkdownDocument.self) { group in
            for _ in 0..<8 { group.addTask { MarkdownDocument.parse(source) } }
            return await group.reduce(into: []) { $0.append($1) }
        }
        #expect(Set(results.map(\.blocks.count)) == [2])
        #expect(results.allSatisfy { $0 == results[0] })
    }
}
