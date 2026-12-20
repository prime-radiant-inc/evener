import CoreGraphics

/// Where the readable part of the transcript's screen stands to its live
/// end, in the content's own coordinates. The readable part is what lies
/// between the bars at the top and the dock at the bottom.
public struct TranscriptEndWatch: Equatable, Sendable {
    /// Where in the content the readable part of the screen begins.
    public var readableTop: CGFloat
    public var viewportHeight: CGFloat
    public var contentHeight: CGFloat

    /// The scroll view's own measures: the bars' heights are its insets,
    /// so the readable height is never negative.
    public init(readableTop: CGFloat, viewportHeight: CGFloat, contentHeight: CGFloat) {
        self.readableTop = readableTop
        self.viewportHeight = max(0, viewportHeight)
        self.contentHeight = contentHeight
    }

    public init(readableTop: CGFloat, readableBottom: CGFloat, contentHeight: CGFloat) {
        self.init(readableTop: readableTop, viewportHeight: readableBottom - readableTop, contentHeight: contentHeight)
    }

    /// Where in the content the readable part of the screen ends.
    public var readableBottom: CGFloat { readableTop + viewportHeight }

    /// The last of the content is in sight, or all but a line of it.
    public var atEnd: Bool { contentHeight - readableBottom < 24 }

    /// The view moved back up content that kept its height: a finger
    /// did that, even when the scroll phase has not said so yet. Rows
    /// measured above the screen move the offset too, but they change
    /// the content's height with it, and a bar that comes or grows
    /// moves the offset but not what is readable.
    public func scrolledBack(from old: Self) -> Bool {
        readableTop < old.readableTop - 0.5 && contentHeight == old.contentHeight
    }

    /// The reader's own scroll brought them to the end. Only a scroll moves
    /// the whole readable part of the screen, top and bottom, down the
    /// content. A bar that comes or goes, at the top or the bottom, moves
    /// one edge and holds the other, whichever of them the list keeps
    /// still, and rows that shrink below move neither; each can put the
    /// end in sight without the reader going there.
    public func reachedEnd(from old: Self) -> Bool {
        atEnd && readableTop > old.readableTop + Self.leastScroll
            && readableBottom > old.readableBottom + Self.leastScroll
    }

    /// Smaller than one pixel of any iPhone screen (a third or a half of a
    /// point), so a drag that moves the list a pixel at a time is a scroll,
    /// and larger than the rounding of the sums that make the two edges.
    static let leastScroll: CGFloat = 0.25
}
