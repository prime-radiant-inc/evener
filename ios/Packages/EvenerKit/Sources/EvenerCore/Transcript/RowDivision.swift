/// Where the transcript's lazy list divides its blocks around the one a
/// match is in: a run above it, the block itself, and a run below it.
///
/// A row on screen that moves from one run to the other keeps the drawing it
/// had: it takes taps and never draws again. So once a match goes, as when
/// Find closes or the person reads on, the division stays where it was, and
/// only another match moves it.
@MainActor
public final class RowDivision {
    private var match: TranscriptBlock.ID?
    private var below: ArraySlice<TranscriptBlock> = []

    public init() {}

    /// Divides `blocks` at the match's block, `index`; with no match, where
    /// they were last divided. Before the first match every block is above.
    public func divide(_ blocks: [TranscriptBlock], at index: Int?)
        -> (above: ArraySlice<TranscriptBlock>, match: TranscriptBlock?, below: ArraySlice<TranscriptBlock>) {
        if let at = index ?? blocks.firstIndex(where: { $0.id == match }) {
            match = blocks[at].id
            below = blocks[(at + 1)...]
            return (blocks[..<at], blocks[at], below)
        }
        // A block only Find showed goes when Find closes, and so can the
        // ones after it. The first block left of those below begins the run.
        let first = below.lazy.compactMap { old in blocks.firstIndex { $0.id == old.id } }.first
        below = blocks[(first ?? blocks.endIndex)...]
        return (blocks[..<below.startIndex], nil, below)
    }

    /// The id of the row a block is drawn in.
    public func rowID(for id: String) -> String {
        id
    }

    /// The block drawn in the row with this id.
    public nonisolated static func blockID(ofRow row: String) -> String {
        row
    }
}

extension TranscriptBlock {
    /// The id of this block's row when the block is below the match.
    public var rowIDBelowMatch: String { id }
}
