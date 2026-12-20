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
    /// the readable part of the screen down the content. Room given back
    /// to it, by a heading that hides or a keyboard that goes, and rows
    /// that shrink below it can put the end in sight too, but they leave
    /// its top where it was or move it up.
    public func reachedEnd(from old: Self) -> Bool {
        atEnd && readableTop > old.readableTop + 0.5
    }
}
