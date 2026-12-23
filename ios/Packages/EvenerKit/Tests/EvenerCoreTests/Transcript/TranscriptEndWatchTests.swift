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

    @Test func roomBelowBringsTheEndIntoSightOnlyForAReaderNearIt() {
        // The end is 90 points below the reader, and 24 of them keep it out
        // of sight.
        #expect(readingBack.endStaysOutOfSight(givingRoomBelow: 0))
        #expect(readingBack.endStaysOutOfSight(givingRoomBelow: 66))
        #expect(!readingBack.endStaysOutOfSight(givingRoomBelow: 66.5))
        #expect(!readingBack.endStaysOutOfSight(givingRoomBelow: 85))
        let farBack = endWatch(readableTop: 400, readableBottom: 900, contentHeight: 1590)
        #expect(farBack.endStaysOutOfSight(givingRoomBelow: 85))
        // A reader who has the end in sight already keeps it.
        #expect(!endInSight.endStaysOutOfSight(givingRoomBelow: 0))
    }

    @Test(arguments: [500, 600, 640, 708] as [CGFloat])
    func roomBelowBringsTheEndIntoSightEverywhereInAConversationThatBarelyScrolls(contentHeight: CGFloat) {
        for top in stride(from: 0, through: max(0, contentHeight - 600), by: 1) {
            let watch = endWatch(readableTop: top, readableBottom: top + 600, contentHeight: contentHeight)
            #expect(!watch.endStaysOutOfSight(givingRoomBelow: 85))
        }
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

/// Following across one change of the screen after another, starting at the
/// end. The offsets and heights are recorded from the app.
struct TranscriptEndFollowerTests {
    /// The working conversation at the largest text size, at its end.
    private var opened = Followed(top: 3713.333, content: 4122, viewport: 408.667)

    private struct Followed {
        var follower = TranscriptEndFollower()
        var isFollowing = true
        /// The last change asked for the end to be brought back.
        var endComesBack = false
        var watch: TranscriptEndWatch

        init(top: CGFloat, content: CGFloat, viewport: CGFloat) {
            watch = TranscriptEndWatch(readableTop: top, viewportHeight: viewport, contentHeight: content)
        }

        mutating func move(to top: CGFloat, content: CGFloat, motion: TranscriptEndWatch.Motion = .still) {
            let old = watch
            watch = TranscriptEndWatch(readableTop: top, viewportHeight: old.viewportHeight, contentHeight: content)
            let decision = follower.following(from: old, to: watch, isFollowing: isFollowing, motion: motion)
            endComesBack = decision == .bringBackEnd
            switch decision {
            case .follow, .bringBackEnd: isFollowing = true
            case .leave: isFollowing = false
            case .keep: break
            }
        }
    }

    @Test mutating func aListThatDipsFromTheEndAndReturnsAsItsHeightChangesIsFollowed() {
        opened.move(to: 3248, content: 4122)
        #expect(!opened.isFollowing)
        opened.move(to: 3713.3333, content: 4628)
        #expect(opened.isFollowing)
        // The end is not in sight there, so it has to come back.
        #expect(opened.endComesBack)
        opened.move(to: 3713.3333, content: 4122)
        #expect(opened.isFollowing)
    }

    @Test mutating func aListThatDipsFromTheEndAndReturnsAtTheSameHeightIsFollowed() {
        opened.move(to: 3248, content: 4122)
        opened.move(to: 3713.333, content: 4122)
        #expect(opened.isFollowing)
    }

    @Test mutating func aReaderWhoMovesBackWithoutAFingerAndStaysIsLeftThere() {
        opened.move(to: 3248, content: 4122)
        for content: CGFloat in [4628, 4122, 4327, 3900] {
            opened.move(to: 3248, content: content)
            #expect(!opened.isFollowing)
        }
        // Rows measured above them move the offset, short of the end.
        opened.move(to: 3448, content: 4322)
        #expect(!opened.isFollowing)
    }

    @Test func anOlderPageArrivingAboveAReaderIsNotTheirReturn() {
        // A tap on the status bar scrolls to the top with nothing said to
        // be scrolling the list. On the way an older page arrives above,
        // and the offset passes the place the reader left from.
        var tapped = Followed(top: 3894.667, content: 4470, viewport: 575.333)
        for (top, content) in [(3466.333, 4470), (2923, 4470), (2923, 4768), (2471, 4767), (6869.974, 9299),
                               (3841.667, 7390), (797, 7390)] as [(CGFloat, CGFloat)] {
            tapped.move(to: top, content: content)
            #expect(!tapped.isFollowing)
        }
    }

    @Test(arguments: [TranscriptEndWatch.Motion.reader, .other])
    func aScrollAfterLeavingMakesTheLeaveFinal(motion: TranscriptEndWatch.Motion) {
        var scrolled = opened
        scrolled.move(to: 3248, content: 4122)
        scrolled.follower.scrolls()
        scrolled.move(to: 3100, content: 4122, motion: motion)
        scrolled.move(to: 3713.333, content: 4628, motion: motion)
        #expect(!scrolled.isFollowing)
        // Nor does it count once the scroll is over.
        scrolled.move(to: 3248, content: 4628)
        scrolled.move(to: 3713.333, content: 4628)
        #expect(!scrolled.isFollowing)
        // Reaching the end does.
        scrolled.move(to: 4219.333, content: 4628, motion: motion)
        #expect(scrolled.isFollowing)
    }

    @Test mutating func aLeaveByFingerIsFinal() {
        opened.follower.scrolls()
        opened.move(to: 3248, content: 4122, motion: .reader)
        opened.move(to: 3713.333, content: 4628)
        #expect(!opened.isFollowing)
    }

    @Test mutating func aReturnEndsWithTheLeaveItFollowed() {
        opened.move(to: 3248, content: 4122)
        opened.move(to: 3713.333, content: 4122)
        // The app stops following with no move for the follower to see,
        // so only the return can have ended the earlier leave.
        opened.isFollowing = false
        opened.move(to: 3248, content: 4122)
        opened.move(to: 3713.333, content: 4628)
        #expect(!opened.isFollowing)
    }
}
