import CoreGraphics
import EvenerCore
import Testing

/// Sizes are a conversation's own space on the devices measured for the
/// design (docs/superpowers/specs/2026-12-01-evener-ios-native-design.md,
/// "iPhone Duo"): the window less the bars above and below it.
@Suite struct ConversationArrangementTests {
    private let slab = CGSize(width: 402, height: 760)
    private let duoRotated = CGSize(width: 669, height: 840)
    /// The fold of a rotated Duo held like a laptop: a band across the
    /// conversation, in the conversation's own space.
    private let levelFold = CGRect(x: 0, y: 400, width: 669, height: 40)
    /// The fold of an open Duo held like a book: a band down the window.
    private let uprightFold = CGRect(x: 455, y: 0, width: 40, height: 669)

    @Test func aConversationWithNoFoldKeepsItsDockInABar() {
        #expect(ConversationArrangement(size: slab, folds: []) == .bar)
        #expect(ConversationArrangement(size: duoRotated, folds: []) == .bar)
    }

    @Test func aFoldAcrossTheConversationPutsTheDockBelowIt() {
        #expect(ConversationArrangement(size: duoRotated, folds: [levelFold])
            == .belowFold(transcriptHeight: 400, gap: 40))
    }

    @Test func aFoldThatRunsDownTheWindowLeavesTheDockInItsBar() {
        // The split view already keeps each column to one side of it.
        #expect(ConversationArrangement(size: CGSize(width: 867, height: 560), folds: [uprightFold]) == .bar)
    }

    @Test func aFoldIsMeasuredInTheConversationsOwnSpace() {
        // A conversation in the trailing column sees the fold start to its
        // left and end past its right edge; it still crosses the column.
        let column = CGSize(width: 349, height: 840)
        let fold = CGRect(x: -320, y: 400, width: 669, height: 40)
        #expect(ConversationArrangement(size: column, folds: [fold]) == .belowFold(transcriptHeight: 400, gap: 40))
    }

    @Test func aFoldThatLeavesNoRoomForOneHalfIsIgnored() {
        // A fold too near the top leaves no transcript worth reading above
        // it, and one too near the bottom no room for a composer below it;
        // either way the dock goes back to its bar.
        let nearTop = CGRect(x: 0, y: 60, width: 669, height: 40)
        #expect(ConversationArrangement(size: duoRotated, folds: [nearTop]) == .bar)
        let cutShort = CGSize(width: 669, height: 470)
        #expect(ConversationArrangement(size: cutShort, folds: [levelFold]) == .bar)
        // A keyboard below the fold leaves less room there, and enough.
        let keyboardUp = CGSize(width: 669, height: 560)
        #expect(ConversationArrangement(size: keyboardUp, folds: [levelFold])
            == .belowFold(transcriptHeight: 400, gap: 40))
    }

    @Test func aFoldOutsideTheConversationIsIgnored() {
        let below = CGRect(x: 0, y: 900, width: 669, height: 40)
        #expect(ConversationArrangement(size: duoRotated, folds: [below]) == .bar)
        let beside = CGRect(x: 700, y: 400, width: 300, height: 40)
        #expect(ConversationArrangement(size: duoRotated, folds: [beside]) == .bar)
    }
}
