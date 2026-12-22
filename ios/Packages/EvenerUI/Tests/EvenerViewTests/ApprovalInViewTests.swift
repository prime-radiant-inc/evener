import CoreGraphics
import Testing
@testable import EvenerUI

@Suite struct ApprovalInViewTests {
    private let viewport = CGRect(x: 0, y: 0, width: 400, height: 600)

    private func card(top: CGFloat, height: CGFloat) -> CGRect {
        CGRect(x: 0, y: top, width: 400, height: height)
    }

    @Test func aSliverOfTheCardIsNotLookingAtIt() {
        #expect(!CardSight(card: card(top: 590, height: 300), in: viewport).lookedAt)
        #expect(!CardSight(card: card(top: -290, height: 300), in: viewport).lookedAt)
        #expect(!CardSight(card: card(top: 700, height: 300), in: viewport).lookedAt)
    }

    @Test func aCardThatShowsIsLookedAt() {
        #expect(CardSight(card: card(top: 300, height: 300), in: viewport).lookedAt)
        #expect(CardSight(card: card(top: 440, height: 300), in: viewport).lookedAt)
    }

    @Test func anyOfTheCardOnScreenIsShowing() {
        #expect(CardSight(card: card(top: 599, height: 300), in: viewport).showing)
        #expect(!CardSight(card: card(top: 700, height: 300), in: viewport).showing)
    }

    /// A card taller than the screen never shows whole: filling half of the
    /// screen is enough.
    @Test func aTallCardIsLookedAtOnceItFillsHalfTheScreen() {
        #expect(CardSight(card: card(top: -900, height: 1400), in: viewport).lookedAt)
        #expect(CardSight(card: card(top: 200, height: 1400), in: viewport).lookedAt)
        #expect(!CardSight(card: card(top: 400, height: 1400), in: viewport).lookedAt)
    }
}
