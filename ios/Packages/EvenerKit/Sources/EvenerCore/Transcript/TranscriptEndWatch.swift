import CoreGraphics

/// Where the readable part of the transcript's screen stands to its live
/// end, in the content's own coordinates. The readable part is what lies
/// between the bars at the top and the dock at the bottom.
public struct TranscriptEndWatch: Equatable, Sendable {
    /// Where in the content the readable part of the screen begins.
    public var readableTop: CGFloat
    public var viewportHeight: CGFloat
    var contentHeight: CGFloat

    /// The scroll view's own measures: the bars' heights are its insets,
    /// so the readable height is never negative.
    public init(readableTop: CGFloat, viewportHeight: CGFloat, contentHeight: CGFloat) {
        self.readableTop = readableTop
        self.viewportHeight = max(0, viewportHeight)
        self.contentHeight = contentHeight
    }

    /// Content has scrolled above the readable part. Under half a point is
    /// the rounding of a list at rest at its top.
    public var hasContentAbove: Bool { readableTop > 0.5 }

    /// Where in the content the readable part of the screen ends.
    var readableBottom: CGFloat { readableTop + viewportHeight }

    /// The last of the content is in sight, or all but a line of it.
    public var atEnd: Bool { contentHeight - readableBottom < Self.endMargin }

    /// The end is out of sight, and would still be if the readable part
    /// grew by `room` at its bottom.
    public func endStaysOutOfSight(givingRoomBelow room: CGFloat) -> Bool {
        contentHeight - readableBottom - room >= Self.endMargin
    }

    /// The view moved back up content that kept its height: a finger
    /// did that, even when the scroll phase has not said so yet. Rows
    /// measured above the screen move the offset too, but they change
    /// the content's height with it, and a bar that comes or grows
    /// moves the offset but not what is readable.
    public func scrolledBack(from old: Self) -> Bool {
        readableTop < old.readableTop - 0.5 && contentHeight == old.contentHeight
    }

    /// The reader's own scroll brought them to the end. A scroll moves the
    /// whole readable part of the screen, top and bottom, down the content,
    /// and so does content measured or arriving above the screen when the
    /// list keeps the reader's place by moving the offset with the content's
    /// height; the two are not told apart. A bar that comes or goes, at the
    /// top or the bottom, moves one edge and holds the other, whichever of
    /// them the list keeps still, and rows that shrink below move neither;
    /// each can put the end in sight without the reader going there.
    ///
    /// A reader whose whole conversation is on screen has nowhere else to
    /// be and nothing to scroll, so they are at the end, unless it fits
    /// only because the room just grew under a reader who had scrolled
    /// back in it.
    public func reachedEnd(from old: Self) -> Bool {
        if fitsScreen { return atEnd && viewportHeight <= old.viewportHeight }
        return atEnd && readableTop > old.readableTop + Self.leastScroll
            && readableBottom > old.readableBottom + Self.leastScroll
    }

    /// Who is moving the list.
    public enum Motion: Sendable {
        /// Nothing is scrolling it.
        case still
        /// The person's finger, or the coast after it.
        case reader
        /// Anything else, such as the app moving it to the end.
        case other
    }

    /// What following the live end does now that the screen has changed.
    public enum Following: Equatable, Sendable {
        /// The reader is at the end and follows it.
        case follow
        /// The reader scrolled away from the end and stops following it.
        case leave
        /// The end moved away from a follower who stayed, because the list
        /// measured rows it had only guessed at, a row grew, or the screen
        /// got shorter. They are still at the end, and it comes back to them.
        /// Or the list left the end by itself and has returned to its place:
        /// the reader follows again, and the end comes back the same way.
        case bringBackEnd
        case keep
    }

    /// A follower at the end stays one, whatever changed; anyone else
    /// follows again only by reaching the end themselves.
    public func following(from old: Self, isFollowing: Bool, motion: Motion) -> Following {
        guard isFollowing else { return reachedEnd(from: old) ? .follow : .keep }
        if atEnd { return .follow }
        if motion == .reader || scrolledBack(from: old) { return .leave }
        return motion == .still ? .bringBackEnd : .keep
    }

    /// All of the content is in sight at once, or all but a line of it.
    var fitsScreen: Bool { contentHeight - viewportHeight < Self.endMargin }

    /// Smaller than one pixel of any iPhone screen (a third or a half of a
    /// point), so a drag that moves the list a pixel at a time is a scroll,
    /// and larger than the rounding of the sums that make the two edges.
    static let leastScroll: CGFloat = 0.25
    /// The end stays in sight while no more than a line of it is hidden.
    static let endMargin: CGFloat = 24
}

/// Decides following the live end across one change of the screen after
/// another. A list measuring its rows can move away from the end and return
/// within a frame, and that move looks like one a person makes without a
/// finger, such as a tap on the status bar. So such a move leaves the end
/// at once, and the leave is taken back if the list returns to its place.
public struct TranscriptEndFollower: Sendable {
    /// Where the list left the end from with nothing scrolling it, until
    /// something scrolls it.
    private var leftFrom: TranscriptEndWatch?

    public init() {}

    /// The person or an animation is scrolling the list, so an earlier
    /// leave is final: only reaching the end follows it again.
    public mutating func scrolls() { leftFrom = nil }

    public mutating func following(from old: TranscriptEndWatch, to new: TranscriptEndWatch, isFollowing: Bool,
                                   motion: TranscriptEndWatch.Motion) -> TranscriptEndWatch.Following {
        let decision = new.following(from: old, isFollowing: isFollowing, motion: motion)
        if isFollowing || decision == .follow { leftFrom = decision == .leave && motion == .still ? old : nil }
        // Only the place itself counts. An older page arriving above moves
        // the offset past it under a reader who has not returned.
        guard decision == .keep, let place = leftFrom, new.readableTop > old.readableTop,
              abs(new.readableTop - place.readableTop) < TranscriptEndWatch.leastScroll
        else { return decision }
        leftFrom = nil
        return .bringBackEnd
    }
}
