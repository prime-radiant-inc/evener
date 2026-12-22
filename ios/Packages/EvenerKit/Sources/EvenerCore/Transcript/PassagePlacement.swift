import CoreGraphics

/// Where the passage a reader was brought to is shown: marked in its block,
/// or apart from it as a scroll target of its own.
public enum PassagePlacement {
    /// Whether the passage stands apart from its block. A block taller than
    /// the room between the bars cannot show every line at once, so a scroll
    /// to the block can leave the passage out of sight.
    ///
    /// While the passage is held (`isHeld`), the room there is now decides,
    /// however the bars and the keyboard change it. A passage is held for as
    /// long as Find is open on it or it is a Board search hit, wherever the
    /// reader scrolls. With Find closed and no Board hit shown, the reader's
    /// own scroll ends the hold, and the passage stays as it stood
    /// (`stoodApart`), so its layout does not change under their finger.
    public static func standsApart(blockHeight: CGFloat?, room: CGFloat?, isHeld: Bool, stoodApart: Bool) -> Bool {
        guard isHeld else { return stoodApart }
        guard let blockHeight, let room else { return false }
        return blockHeight > room
    }
}
