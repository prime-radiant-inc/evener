import CoreGraphics
import Testing
@testable import EvenerUI

@Suite struct ApprovalInViewTests {
    private let viewport = CGRect(x: 0, y: 0, width: 400, height: 600)

    private func card(top: CGFloat, height: CGFloat) -> CGRect {
        CGRect(x: 0, y: top, width: 400, height: height)
    }

    @Test func anyOfTheCardOnScreenIsShowing() {
        #expect(CardSight(card: card(top: 599, height: 300), in: viewport).showing)
        #expect(!CardSight(card: card(top: 700, height: 300), in: viewport).showing)
    }
}
