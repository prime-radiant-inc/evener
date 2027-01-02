import Testing
@testable import EvenerCore

/// A block of the transcript's list stays on its side of the last match
/// until another match comes.
@MainActor
@Suite struct RowDivisionTests {
    private func blocks(_ ids: String...) -> [TranscriptBlock] {
        ids.map { TranscriptBlock(id: $0, rowKey: nil, turnId: nil, content: .seenDivider, lead: .first) }
    }

    private func ids(_ blocks: some Sequence<TranscriptBlock>) -> [String] { blocks.map(\.id) }

    @Test func everyBlockIsAboveBeforeTheFirstMatch() {
        let runs = RowDivision().divide(blocks("a", "b"), at: nil)
        #expect(ids(runs.above) == ["a", "b"])
        #expect(runs.match == nil)
        #expect(runs.below.isEmpty)
    }

    @Test func blocksStayOnTheirSideOnceTheMatchGoes() {
        let division = RowDivision()
        _ = division.divide(blocks("a", "b", "c"), at: 1)
        let all = blocks("a", "b", "c", "new")
        let runs = division.divide(all, at: nil)
        #expect(division.lastMatchID == "b")
        #expect(ids(runs.above) == ["a", "b"])
        #expect(runs.match == nil)
        #expect(ids(runs.below) == ["c", "new"])

        let next = division.divide(all, at: 2)
        #expect(division.lastMatchID == "c")
        #expect(ids(next.above) == ids(runs.above))
        #expect(next.match?.id == "c")
    }

    /// As when Find closes on a call in a group that folds again.
    @Test func blocksStayOnTheirSideWhenTheMatchsBlockGoesWithTheOneAfterIt() {
        let division = RowDivision()
        _ = division.divide(blocks("a", "match", "member", "c", "d"), at: 1)
        for _ in 0..<2 {
            let runs = division.divide(blocks("a", "c", "d"), at: nil)
            #expect(division.lastMatchID == "match")
            #expect(ids(runs.above) == ["a"])
            #expect(runs.match == nil)
            #expect(ids(runs.below) == ["c", "d"])
        }
    }

    @Test func anotherMatchMovesTheDivision() {
        let division = RowDivision()
        _ = division.divide(blocks("a", "b", "c"), at: 0)
        let runs = division.divide(blocks("a", "b", "c"), at: 2)
        #expect(ids(runs.above) == ["a", "b"])
        #expect(runs.match?.id == "c")
        #expect(runs.below.isEmpty)
    }

    @Test func everyBlockIsDrawnInARowWithItsOwnIDBeforeTheFirstMatch() {
        let division = RowDivision()
        _ = division.divide(blocks("a", "b"), at: nil)
        #expect(division.rowID(for: "a") == "a")
        #expect(division.rowID(for: "b") == "b")
    }

    @Test func aBlockBelowTheMatchIsDrawnInARowWithAnIDOfItsOwn() {
        let division = RowDivision()
        _ = division.divide(blocks("a", "b", "c"), at: 1)
        #expect(division.rowID(for: "a") == "a")
        #expect(division.rowID(for: "c") != "c")
        #expect(RowDivision.blockID(ofRow: division.rowID(for: "a")) == "a")
        #expect(RowDivision.blockID(ofRow: division.rowID(for: "c")) == "c")
    }

    /// The list makes a row anew only when it does not know the row's id.
    @Test func aBlockThatPassesToTheOtherSideOfAMatchIsDrawnInAnotherRow() {
        let division = RowDivision()
        let all = blocks("a", "b", "c")
        _ = division.divide(all, at: 0)
        let below = division.rowID(for: "b")
        _ = division.divide(all, at: 2)
        #expect(division.rowID(for: "b") != below)
    }

    @Test func rowsKeepTheirIDsOnceTheMatchGoes() {
        let division = RowDivision()
        let all = blocks("a", "b", "c")
        _ = division.divide(all, at: 1)
        let below = division.rowID(for: "c")
        _ = division.divide(all, at: nil)
        #expect(division.rowID(for: "a") == "a")
        #expect(division.rowID(for: "c") == below)
    }

    /// The list draws a row below the match under the id its block gives.
    @Test func aBlockGivesTheIDOfItsRowBelowTheMatch() {
        let division = RowDivision()
        let all = blocks("a", "b", "c")
        _ = division.divide(all, at: 1)
        #expect(all[2].rowIDBelowMatch == division.rowID(for: "c"))
    }

    /// The page scrolls to passages and cards too, by ids that are no block's.
    @Test func anIDThatIsNoBlocksIsItsOwnRowID() {
        let division = RowDivision()
        _ = division.divide(blocks("a", "b", "c"), at: 1)
        #expect(division.rowID(for: "card") == "card")
        #expect(RowDivision.blockID(ofRow: "card") == "card")
    }
}
