/// Where the transcript's lazy list divides its blocks around the one a
/// match is in: a run above it, the block itself, and a run below it.
///
/// The list knows a row by its id. A row on screen that moves from one run
/// to the other under the same id keeps the drawing it had: it takes taps
/// and never draws again. So a row below the match has an id of its own, and
/// a row that passes to the other side of a match is a new row to the list.
/// Once a match goes, as when Find closes or the person reads on, the
/// division stays where it was, so no row is made anew then, and only
/// another match moves it.
@MainActor
public final class RowDivision {
    private var match: TranscriptBlock.ID?
    private var below: ArraySlice<TranscriptBlock> = []

    public init() {}

    /// Divides `blocks` at the match's block, `index`; with no match, where
    /// they were last divided. Before the first match every block is above.
    public func divide(_ blocks: [TranscriptBlock], at index: Int?)
        -> (above: ArraySlice<TranscriptBlock>, match: TranscriptBlock?, below: ArraySlice<TranscriptBlock>) {
        if let at = index ?? match.flatMap({ id in blocks.firstIndex { $0.id == id } }) {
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

    /// The id of the row a block is drawn in: the block's own, unless the
    /// block is below the match. An id that is no block's, a passage's or a
    /// card's, is its own row's too.
    public func rowID(for id: String) -> String {
        below.contains { $0.id == id } ? belowMark + id : id
    }

    /// The block drawn in the row with this id.
    public nonisolated static func blockID(ofRow row: String) -> String {
        row.hasPrefix(belowMark) ? String(row.dropFirst(belowMark.count)) : row
    }
}

extension TranscriptBlock {
    /// The id of this block's row when the block is below the match.
    public var rowIDBelowMatch: String { belowMark + id }
}

/// Begins the id of a row below the match, and no block's id.
private let belowMark = "below:"
