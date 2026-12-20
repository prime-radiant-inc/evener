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
