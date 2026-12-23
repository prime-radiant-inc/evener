import CoreGraphics

/// Where the passage a reader was brought to is shown: marked in its block,
/// or apart from it as a scroll target of its own.
public enum PassagePlacement {
    /// Whether the passage stands apart from its block, while Find is open
    /// on it or it is a Board search hit. A block taller than the room
    /// between the bars cannot show every line at once, so a scroll to the
    /// block can leave the passage out of sight. The room there is now
    /// decides, however the bars and the keyboard change it.
    public static func standsApart(blockHeight: CGFloat?, room: CGFloat?) -> Bool {
        guard let blockHeight, let room else { return false }
        return blockHeight > room
    }

    /// Where a block taller than the room rests so that the match marked in
    /// it is in sight: how far down both the block and the room the point is
    /// that they share, from 0 at their tops to 1 at their bottoms. The
    /// match's line, `line` down the block, rests in the middle of the room,
    /// or as near it as the block's own ends allow.
    ///
    /// Nil for a block that fits: the whole of it shows wherever it rests.
    public static func resting(line: CGFloat, blockHeight: CGFloat, room: CGFloat) -> CGFloat? {
        guard blockHeight > room else { return nil }
        return min(1, max(0, (line - room / 2) / (blockHeight - room)))
    }
}
