import Testing
@testable import EvenerMarkdown

/// How a document becomes the rows a lazy stack shows.
@Suite struct MarkdownRowTests {
    private func rows(_ source: String, streaming: Bool = false) -> [MarkdownRow] {
        MarkdownDocument.parse(source, streaming: streaming).rows
    }

    private func markers(_ rows: [MarkdownRow]) -> [MarkdownListMarker.Kind?] {
        rows.map { row in
            if case .listItem(_, let marker) = row.content { return marker.kind }
            return nil
        }
    }

    @Test func eachItemOfAListAtTheTopIsItsOwnRow() {
        let rows = rows("Intro\n\n- one\n- two\n- three\n\nAfter")
        #expect(markers(rows) == [nil, .bullet, .bullet, .bullet, nil])
        // A row is known by the node it shows, so it keeps its identity as the reply grows.
        #expect(rows.map(\.id.kind) == [.paragraph, .listItem, .listItem, .listItem, .paragraph])
        #expect(Set(rows.map(\.id)).count == rows.count)
    }

    @Test func orderedItemsAreNumberedFromTheListsStart() {
        let rows = rows("7. seven\n8. eight\n9. nine\n10. ten")
        #expect(markers(rows) == [.number(7), .number(8), .number(9), .number(10)])
        // Every item reserves room for the list's widest number, so the text edges align.
        #expect(rows.map { row -> Int? in
            if case .listItem(_, let marker) = row.content { return marker.widestNumber }
            return nil
        } == [10, 10, 10, 10])
    }

    @Test func taskItemsShowTheirBoxInPlaceOfTheMarker() {
        #expect(markers(rows("- [x] done\n- [ ] not yet\n- plain")) == [.task(checked: true), .task(checked: false), .bullet])
        #expect(markers(rows("1. [x] done\n2. plain")) == [.task(checked: true), .number(2)])
    }

    @Test func nestedListsBecomeRowsOfTheirItem() {
        let rows = rows("- outer\n  - inner one\n  - inner two\n- next")
        #expect(rows.count == 2)
        guard case .listItem(let item, let marker) = rows[0].content else {
            Issue.record("not an item")
            return
        }
        #expect(marker.depth == 0)
        let nested = MarkdownRow.rows(of: item.blocks, depth: marker.depth + 1)
        #expect(markers(nested) == [nil, .bullet, .bullet])
        // A list under an item's own text sits as close as the next item would.
        #expect(nested.map(\.gap) == [.none, .item, .item])
        #expect(nested.compactMap { row -> Int? in
            if case .listItem(_, let marker) = row.content { return marker.depth }
            return nil
        } == [1, 1])
    }

    @Test func rowsKeepTheirIdentityAndValueWhileTheReplyStreams() {
        let reply = "# Title\n\nFirst **para**.\n\n- one\n- two\n- three\n\n```swift\nlet x = 1\nlet y = 2\n```\n\nLast para"
        var stream = MarkdownStream()
        var previous: [MarkdownRow] = []
        var source = ""
        for character in reply {
            source.append(character)
            let rows = stream.update(source).rows
            #expect(rows.count >= previous.count, "after \(source.debugDescription)")
            // Only the last row may change; every row before it is the row it was.
            for (old, new) in zip(previous.dropLast(), rows) {
                #expect(old == new, "after \(source.debugDescription)")
            }
            previous = rows
        }
        #expect(previous == MarkdownDocument.parse(reply, streaming: true).rows)
    }

    @Test func aTableCopiesAsTabSeparatedLinesOfPlainText() {
        let source = "| File | Change |\n|---|---|\n| `drain.go` | **barrier**<br>added |\n| b | [link](https://x.y) |"
        guard case .table(let table) = rows(source).first?.content else {
            Issue.record("not a table")
            return
        }
        #expect(table.tabSeparatedText == "File\tChange\ndrain.go\tbarrier<br>added\nb\tlink")
    }

    // MARK: Rhythm

    private func gaps(_ source: String) -> [MarkdownRow.Gap] {
        rows(source).map(\.gap)
    }

    @Test func theFirstRowHasNoGap() {
        #expect(gaps("Just a paragraph").first == MarkdownRow.Gap.none)
        #expect(gaps("# Title\n\nBody").first == MarkdownRow.Gap.none)
    }

    @Test func aHeadingStandsOffWhatCameBeforeAndKeepsCloseToWhatItIntroduces() {
        let gaps = gaps("Body one.\n\n## Section\n\nBody two.\n\nBody three.")
        #expect(gaps == [.none, .section, .heading, .paragraph])
        #expect(MarkdownRow.Gap.section > .paragraph && MarkdownRow.Gap.heading < .paragraph)
    }

    @Test func itemsOfAPlainListSitTighterThanParagraphs() {
        #expect(gaps("Intro:\n\n- one\n- two\n\nAfter") == [.none, .lead, .item, .paragraph])
        #expect(MarkdownRow.Gap.item < .lead && MarkdownRow.Gap.lead <= .paragraph)
    }

    @Test func itemsThatHoldMoreThanALineOfProseAreSpacedLikeParagraphs() {
        #expect(gaps("- one\n\n  more about one\n\n- two") == [.none, .paragraph])
    }

    @Test func codeTablesAndQuotesGetRoomOnBothSides() {
        let gaps = gaps("Before\n\n```\ncode\n```\n\nBetween\n\n| a |\n|---|\n| 1 |\n\n> quote\n\nAfter")
        #expect(gaps == [.none, .block, .block, .block, .block, .block])
        #expect(MarkdownRow.Gap.block > .paragraph)
    }

    @Test func aBreakSeparatesLikeASection() {
        #expect(gaps("Before\n\n---\n\nAfter") == [.none, .section, .section])
    }
}
