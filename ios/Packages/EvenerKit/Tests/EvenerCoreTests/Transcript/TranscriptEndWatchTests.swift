import CoreGraphics
import Testing
@testable import EvenerCore

private func endWatch(readableTop: CGFloat, readableBottom: CGFloat, contentHeight: CGFloat) -> TranscriptEndWatch {
    TranscriptEndWatch(readableTop: readableTop, viewportHeight: readableBottom - readableTop, contentHeight: contentHeight)
}

/// Whether a reader away from the live end got back there by their own
/// scroll, or had the end brought into sight by something they did not do.
struct TranscriptEndWatchTests {
    /// A reader who read back 90 points from the end of 1,590 points of
    /// content, under an 85-point heading.
    let readingBack = endWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1590)
    /// A reader away from the end who has it in sight without having
    /// scrolled there: the heading gave its room to the list.
    let endInSight = endWatch(readableTop: 1000, readableBottom: 1585, contentHeight: 1590)

    @Test func theHeadingHidingAboveAReaderDoesNotBringThemToTheEnd() {
        // The heading gives its room to the list, which keeps the reader's
        // top line where it was and shows 85 points more below.
        let roomy = endWatch(readableTop: 1000, readableBottom: 1585, contentHeight: 1590)
        #expect(roomy.atEnd)
        #expect(!roomy.reachedEnd(from: readingBack))
        // The list may instead keep its offset and show the room above.
        let revealedAbove = endWatch(readableTop: 915, readableBottom: 1585, contentHeight: 1590)
        #expect(revealedAbove.atEnd)
        #expect(!revealedAbove.reachedEnd(from: endInSight))
    }

    @Test func theHeadingShowingOverAReaderDoesNotBringThemToTheEnd() {
        // The list keeps its offset and the heading covers the top of what
        // was readable: the readable top moves down, the bottom stays.
        let covered = endWatch(readableTop: 1085, readableBottom: 1585, contentHeight: 1590)
        #expect(covered.atEnd)
        #expect(!covered.reachedEnd(from: endInSight))
    }

    @Test func aSlowDragReachesTheEndAPixelAtATime() {
        let pixel: CGFloat = 1.0 / 3
        var watch = endWatch(readableTop: 1000, readableBottom: 1560, contentHeight: 1590)
        let start = watch
        while !watch.atEnd {
            let next = TranscriptEndWatch(readableTop: watch.readableTop + pixel, viewportHeight: watch.viewportHeight,
                                          contentHeight: watch.contentHeight)
            #expect(next.reachedEnd(from: watch) == next.atEnd)
            watch = next
        }
        // Taken as a whole, the drag reached the end too.
        #expect(watch.reachedEnd(from: start))
    }

    @Test func onlyContentScrolledAboveTheReadablePartCountsAsAboveIt() {
        let watch = { (top: CGFloat) in
            TranscriptEndWatch(readableTop: top, viewportHeight: 500, contentHeight: 1590)
        }
        #expect(!watch(0).hasContentAbove)
        #expect(watch(40).hasContentAbove)
        // Pulled down past the top, nothing is above.
        #expect(!watch(-30).hasContentAbove)
    }

    @Test func aMoveSmallerThanAnyPixelIsNotAScroll() {
        let moved = { (by: CGFloat) in
            TranscriptEndWatch(readableTop: self.endInSight.readableTop + by, viewportHeight: self.endInSight.viewportHeight,
                               contentHeight: self.endInSight.contentHeight)
        }
        #expect(moved(0.3).reachedEnd(from: endInSight))
        #expect(!moved(0.2).reachedEnd(from: endInSight))
    }

    @Test func aReadBackUnderAHidingHeadingIsNotAWayToTheEnd() {
        // From the end, the reader drags 90 points back and the heading's
        // room opens below them.
        let atEnd = endWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1590)
        #expect(!endInSight.reachedEnd(from: atEnd))
    }

    @Test func aReaderWithTheWholeConversationOnScreenIsAtTheEndWhenItChanges() {
        // Find or the move to the top left the end in a conversation that
        // fits the screen, where no scroll can bring the reader back.
        let short = endWatch(readableTop: 0, readableBottom: 600, contentHeight: 500)
        let grown = endWatch(readableTop: 0, readableBottom: 600, contentHeight: 590)
        #expect(grown.reachedEnd(from: short))
        // Pulled down past its top by more than a line, it is not.
        let pulled = endWatch(readableTop: -40, readableBottom: 560, contentHeight: 590)
        #expect(!pulled.reachedEnd(from: grown))
    }

    @Test func theHeadingHidingAboveAReaderDoesNotMakeAConversationThatNowFitsTheirEnd() {
        let slightlyTaller = endWatch(readableTop: 0, readableBottom: 600, contentHeight: 640)
        let roomy = endWatch(readableTop: 0, readableBottom: 685, contentHeight: 640)
        #expect(!roomy.reachedEnd(from: slightlyTaller))
    }

    @Test func roomGivenBackBelowDoesNotBringAReaderToTheEnd() {
        let keyboardGone = endWatch(readableTop: 1000, readableBottom: 1580, contentHeight: 1590)
        #expect(keyboardGone.atEnd)
        #expect(!keyboardGone.reachedEnd(from: readingBack))
    }

    @Test func rowsShrinkingBelowAReaderDoNotBringThemToTheEnd() {
        let shrunk = endWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1510)
        #expect(shrunk.atEnd)
        #expect(!shrunk.reachedEnd(from: readingBack))
    }

    @Test func aReaderWhoScrollsToTheEndReachesIt() {
        let scrolled = endWatch(readableTop: 1085, readableBottom: 1585, contentHeight: 1590)
        #expect(scrolled.reachedEnd(from: readingBack))
        // Rows that arrive as they get there do not hold them back.
        let grown = endWatch(readableTop: 1120, readableBottom: 1620, contentHeight: 1630)
        #expect(grown.reachedEnd(from: readingBack))
    }

    @Test func aReaderWhoScrollsTowardTheEndShortOfItHasNotReachedIt() {
        let closer = endWatch(readableTop: 1040, readableBottom: 1540, contentHeight: 1590)
        #expect(!closer.reachedEnd(from: readingBack))
    }

    @Test func aReaderAtTheEndWhoScrollsBackHasScrolledBack() {
        let atEnd = endWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1590)
        #expect(readingBack.scrolledBack(from: atEnd))
        #expect(!readingBack.atEnd)
        // Rows measured above move the offset with the content's height.
        let measured = endWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1620)
        #expect(!measured.scrolledBack(from: atEnd))
    }

    @Test func aMoveBackOfHalfAPointOrLessIsNotAScrollBack() {
        let atEnd = endWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1590)
        let movedBack = { (by: CGFloat) in
            endWatch(readableTop: 1090 - by, readableBottom: 1590 - by, contentHeight: 1590)
        }
        #expect(!movedBack(0.4).scrolledBack(from: atEnd))
        #expect(movedBack(0.6).scrolledBack(from: atEnd))
    }

    @Test func aConversationTallerThanTheScreenByLessThanALineStillFitsIt() {
        // Neither has moved: only the second has more than a line of the
        // conversation off the screen, so it is not at the end by itself.
        let fits = endWatch(readableTop: 20, readableBottom: 620, contentHeight: 620)
        #expect(fits.reachedEnd(from: fits))
        let overflows = endWatch(readableTop: 28, readableBottom: 628, contentHeight: 628)
        #expect(overflows.atEnd)
        #expect(!overflows.reachedEnd(from: overflows))
    }

    @Test func theEndIsInSightUntilALineOfItIsHidden() {
        #expect(endWatch(readableTop: 1000, readableBottom: 1566.5, contentHeight: 1590).atEnd)
        #expect(!endWatch(readableTop: 1000, readableBottom: 1566, contentHeight: 1590).atEnd)
    }

    @Test func barsTallerThanTheScreenLeaveNoReadableHeight() {
        let covered = TranscriptEndWatch(readableTop: 1000, viewportHeight: -40, contentHeight: 1590)
        #expect(covered.viewportHeight == 0)
        #expect(covered.readableBottom == 1000)
    }
}

/// What following the live end does as the screen changes under a reader.
struct TranscriptEndFollowingTests {
    let atEnd = endWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1590)

    @Test func aFollowerStaysOneThroughChangesTheyDidNotMake() {
        // The heading hides and the list holds the end still.
        let roomy = endWatch(readableTop: 1005, readableBottom: 1590, contentHeight: 1590)
        #expect(roomy.following(from: atEnd, isFollowing: true, motion: .still) == .follow)
        // A row arrives or grows: the end comes back to them.
        let grown = endWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1700)
        #expect(grown.following(from: atEnd, isFollowing: true, motion: .still) == .bringBackEnd)
        // A row shrinks.
        let shrunk = endWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1570)
        #expect(shrunk.following(from: atEnd, isFollowing: true, motion: .still) == .follow)
        // The keyboard comes up over the end.
        let keyboard = endWatch(readableTop: 1090, readableBottom: 1290, contentHeight: 1590)
        #expect(keyboard.following(from: atEnd, isFollowing: true, motion: .still) == .bringBackEnd)
        // The app is taking them to the end itself.
        #expect(grown.following(from: atEnd, isFollowing: true, motion: .other) == .keep)
    }

    @Test func aFollowerWhoScrollsBackLeavesTheEnd() {
        let back = endWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1590)
        #expect(back.following(from: atEnd, isFollowing: true, motion: .reader) == .leave)
        // Before the scroll phase says so.
        #expect(back.following(from: atEnd, isFollowing: true, motion: .still) == .leave)
    }

    @Test func aFollowerWhoLeavesTheEndWhileTheContentChangesLeavesIt() {
        // The content grew, so this is not a scroll back, but the reader's
        // own motion has taken them off the end.
        let back = endWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1600)
        #expect(!back.scrolledBack(from: atEnd))
        #expect(back.following(from: atEnd, isFollowing: true, motion: .reader) == .leave)
    }

    @Test func aReaderAwayFromTheEndFollowsOnlyWhenTheyScrollThere() {
        let back = endWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1590)
        let roomy = endWatch(readableTop: 1000, readableBottom: 1585, contentHeight: 1590)
        #expect(roomy.following(from: back, isFollowing: false, motion: .reader) == .keep)
        let grown = endWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1700)
        #expect(grown.following(from: back, isFollowing: false, motion: .still) == .keep)
        let scrolled = endWatch(readableTop: 1085, readableBottom: 1585, contentHeight: 1590)
        #expect(scrolled.following(from: back, isFollowing: false, motion: .reader) == .follow)
    }

    @Test func contentMeasuredAboveTheScreenResumesFollowingLikeAScroll() {
        // The list keeps the reader's place by moving the offset with the
        // content's height, so both edges move down and the end stays as
        // near as it was: that looks the same as a scroll.
        let inSight = endWatch(readableTop: 1000, readableBottom: 1585, contentHeight: 1590)
        let measured = endWatch(readableTop: 1100, readableBottom: 1685, contentHeight: 1690)
        #expect(measured.following(from: inSight, isFollowing: false, motion: .still) == .follow)
    }
}
