import CoreGraphics

/// Where the passage a reader was brought to is shown: marked in its block,
/// or apart from it as a scroll target of its own.
public enum PassagePlacement {
    /// Whether the passage stands apart from its block. A block taller than
    /// the room between the bars cannot show every line at once, so a scroll
    /// to the block can leave the passage out of sight.
    ///
    /// While the transcript holds the reader at the passage (`isHeld`), the
    /// room there is now decides, however the bars and the keyboard change
    /// it. Once the reader scrolls on their own, the passage stays as it
    /// stood (`stoodApart`), so nothing moves under their finger.
    public static func standsApart(blockHeight: CGFloat?, room: CGFloat?, isHeld: Bool, stoodApart: Bool) -> Bool {
        guard isHeld else { return stoodApart }
        guard let blockHeight, let room else { return false }
        return blockHeight > room
    }
}
