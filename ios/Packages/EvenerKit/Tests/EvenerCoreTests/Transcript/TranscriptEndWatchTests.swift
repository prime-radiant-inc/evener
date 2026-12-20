import CoreGraphics
import Testing
@testable import EvenerCore

/// Whether a reader away from the live end got back there by their own
/// scroll, or had the end brought into sight by something they did not do.
struct TranscriptEndWatchTests {
    /// A reader who read back 90 points from the end of 1,590 points of
    /// content, under an 85-point heading.
    let readingBack = TranscriptEndWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1590)
    /// A reader away from the end who has it in sight without having
    /// scrolled there: the heading gave its room to the list.
    let endInSight = TranscriptEndWatch(readableTop: 1000, readableBottom: 1585, contentHeight: 1590)

    @Test func theHeadingHidingAboveAReaderDoesNotBringThemToTheEnd() {
        // The heading gives its room to the list, which keeps the reader's
        // top line where it was and shows 85 points more below.
        let roomy = TranscriptEndWatch(readableTop: 1000, readableBottom: 1585, contentHeight: 1590)
        #expect(roomy.atEnd)
        #expect(!roomy.reachedEnd(from: readingBack))
        // The list may instead keep its offset and show the room above.
        let revealedAbove = TranscriptEndWatch(readableTop: 915, readableBottom: 1585, contentHeight: 1590)
        #expect(revealedAbove.atEnd)
        #expect(!revealedAbove.reachedEnd(from: endInSight))
    }

    @Test func theHeadingShowingOverAReaderDoesNotBringThemToTheEnd() {
        // The list keeps its offset and the heading covers the top of what
        // was readable: the readable top moves down, the bottom stays.
        let covered = TranscriptEndWatch(readableTop: 1085, readableBottom: 1585, contentHeight: 1590)
        #expect(covered.atEnd)
        #expect(!covered.reachedEnd(from: endInSight))
    }

    @Test func aSlowDragReachesTheEndAPixelAtATime() {
        let pixel: CGFloat = 1.0 / 3
        var watch = TranscriptEndWatch(readableTop: 1000, readableBottom: 1560, contentHeight: 1590)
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
        let atEnd = TranscriptEndWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1590)
        #expect(!endInSight.reachedEnd(from: atEnd))
    }

    @Test func aReaderWithTheWholeConversationOnScreenIsAtTheEndWhenItChanges() {
        // Find or the move to the top left the end in a conversation that
        // fits the screen, where no scroll can bring the reader back.
        let short = TranscriptEndWatch(readableTop: 0, readableBottom: 600, contentHeight: 500)
        let grown = TranscriptEndWatch(readableTop: 0, readableBottom: 600, contentHeight: 590)
        #expect(grown.reachedEnd(from: short))
        // Pulled down past its top by more than a line, it is not.
        let pulled = TranscriptEndWatch(readableTop: -40, readableBottom: 560, contentHeight: 590)
        #expect(!pulled.reachedEnd(from: grown))
    }

    @Test func theHeadingHidingAboveAReaderDoesNotMakeAConversationThatNowFitsTheirEnd() {
        let slightlyTaller = TranscriptEndWatch(readableTop: 0, readableBottom: 600, contentHeight: 640)
        let roomy = TranscriptEndWatch(readableTop: 0, readableBottom: 685, contentHeight: 640)
        #expect(!roomy.reachedEnd(from: slightlyTaller))
    }

    @Test func roomGivenBackBelowDoesNotBringAReaderToTheEnd() {
        let keyboardGone = TranscriptEndWatch(readableTop: 1000, readableBottom: 1580, contentHeight: 1590)
        #expect(keyboardGone.atEnd)
        #expect(!keyboardGone.reachedEnd(from: readingBack))
    }

    @Test func rowsShrinkingBelowAReaderDoNotBringThemToTheEnd() {
        let shrunk = TranscriptEndWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1510)
        #expect(shrunk.atEnd)
        #expect(!shrunk.reachedEnd(from: readingBack))
    }

    @Test func aReaderWhoScrollsToTheEndReachesIt() {
        let scrolled = TranscriptEndWatch(readableTop: 1085, readableBottom: 1585, contentHeight: 1590)
        #expect(scrolled.reachedEnd(from: readingBack))
        // Rows that arrive as they get there do not hold them back.
        let grown = TranscriptEndWatch(readableTop: 1120, readableBottom: 1620, contentHeight: 1630)
        #expect(grown.reachedEnd(from: readingBack))
    }

    @Test func aReaderWhoScrollsTowardTheEndShortOfItHasNotReachedIt() {
        let closer = TranscriptEndWatch(readableTop: 1040, readableBottom: 1540, contentHeight: 1590)
        #expect(!closer.reachedEnd(from: readingBack))
    }

    @Test func aReaderAtTheEndWhoScrollsBackHasScrolledBack() {
        let atEnd = TranscriptEndWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1590)
        #expect(readingBack.scrolledBack(from: atEnd))
        #expect(!readingBack.atEnd)
        // Rows measured above move the offset with the content's height.
        let measured = TranscriptEndWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1620)
        #expect(!measured.scrolledBack(from: atEnd))
    }

    @Test func theEndIsInSightUntilALineOfItIsHidden() {
        #expect(TranscriptEndWatch(readableTop: 1000, readableBottom: 1566.5, contentHeight: 1590).atEnd)
        #expect(!TranscriptEndWatch(readableTop: 1000, readableBottom: 1566, contentHeight: 1590).atEnd)
    }

    @Test func barsTallerThanTheScreenLeaveNoReadableHeight() {
        let covered = TranscriptEndWatch(readableTop: 1000, viewportHeight: -40, contentHeight: 1590)
        #expect(covered.viewportHeight == 0)
        #expect(covered.readableBottom == 1000)
    }
}

/// What following the live end does as the screen changes under a reader.
struct TranscriptEndFollowingTests {
    let atEnd = TranscriptEndWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1590)

    @Test func aFollowerStaysOneThroughChangesTheyDidNotMake() {
        // The heading hides and the list holds the end still.
        let roomy = TranscriptEndWatch(readableTop: 1005, readableBottom: 1590, contentHeight: 1590)
        #expect(roomy.following(from: atEnd, isFollowing: true, motion: .still) == .follow)
        // A row arrives or grows: the end comes back to them.
        let grown = TranscriptEndWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1700)
        #expect(grown.following(from: atEnd, isFollowing: true, motion: .still) == .bringBackEnd)
        // A row shrinks.
        let shrunk = TranscriptEndWatch(readableTop: 1090, readableBottom: 1590, contentHeight: 1570)
        #expect(shrunk.following(from: atEnd, isFollowing: true, motion: .still) == .follow)
        // The keyboard comes up over the end.
        let keyboard = TranscriptEndWatch(readableTop: 1090, readableBottom: 1290, contentHeight: 1590)
        #expect(keyboard.following(from: atEnd, isFollowing: true, motion: .still) == .bringBackEnd)
        // The app is taking them to the end itself.
        #expect(grown.following(from: atEnd, isFollowing: true, motion: .other) == .keep)
    }

    @Test func aFollowerWhoScrollsBackLeavesTheEnd() {
        let back = TranscriptEndWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1590)
        #expect(back.following(from: atEnd, isFollowing: true, motion: .reader) == .leave)
        // Before the scroll phase says so.
        #expect(back.following(from: atEnd, isFollowing: true, motion: .still) == .leave)
    }

    @Test func aReaderAwayFromTheEndFollowsOnlyWhenTheyScrollThere() {
        let back = TranscriptEndWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1590)
        let roomy = TranscriptEndWatch(readableTop: 1000, readableBottom: 1585, contentHeight: 1590)
        #expect(roomy.following(from: back, isFollowing: false, motion: .reader) == .keep)
        let grown = TranscriptEndWatch(readableTop: 1000, readableBottom: 1500, contentHeight: 1700)
        #expect(grown.following(from: back, isFollowing: false, motion: .still) == .keep)
        let scrolled = TranscriptEndWatch(readableTop: 1085, readableBottom: 1585, contentHeight: 1590)
        #expect(scrolled.following(from: back, isFollowing: false, motion: .reader) == .follow)
    }
}
