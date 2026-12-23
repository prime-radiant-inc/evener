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
        let runs = division.divide(blocks("a", "b", "c", "new"), at: nil)
        #expect(ids(runs.above) == ["a"])
        #expect(runs.match?.id == "b")
        #expect(ids(runs.below) == ["c", "new"])
    }

    /// As when Find closes on a call in a group that folds again.
    @Test func blocksStayOnTheirSideWhenTheMatchsBlockGoesWithTheOneAfterIt() {
        let division = RowDivision()
        _ = division.divide(blocks("a", "match", "member", "c", "d"), at: 1)
        for _ in 0..<2 {
            let runs = division.divide(blocks("a", "c", "d"), at: nil)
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
}
