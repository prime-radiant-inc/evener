import CoreGraphics
import Testing
@testable import EvenerCore

/// Whether the passage a reader was brought to stands apart from its block,
/// as the room between the bars changes around it.
@Suite struct PassagePlacementTests {
    private func standsApart(
        block: CGFloat?, room: CGFloat?, isHeld: Bool = true, stoodApart: Bool = false
    ) -> Bool {
        PassagePlacement.standsApart(blockHeight: block, room: room, isHeld: isHeld, stoodApart: stoodApart)
    }

    @Test func aBlockThatFitsTheRoomKeepsItsPassage() {
        #expect(!standsApart(block: 620, room: 680))
        #expect(!standsApart(block: 620, room: 620))
    }

    @Test func aBlockTallerThanTheRoomDoesNot() {
        #expect(standsApart(block: 620, room: 560))
    }

    @Test func aHeldPassageStandsApartOnceTheReturningBarsLeaveItsBlockTooLittleRoom() {
        let withFindOpen = standsApart(block: 620, room: 680)
        #expect(!withFindOpen)
        #expect(standsApart(block: 620, room: 560, stoodApart: withFindOpen))
    }

    @Test func aHeldPassageGoesBackIntoItsBlockWhenTheKeyboardGivesTheRoomBack() {
        let overTheKeyboard = standsApart(block: 300, room: 250)
        #expect(overTheKeyboard)
        #expect(!standsApart(block: 300, room: 560, stoodApart: overTheKeyboard))
    }

    @Test func aPassageTheReaderScrolledFromStaysAsItWas() {
        #expect(!standsApart(block: 620, room: 250, isHeld: false, stoodApart: false))
        #expect(standsApart(block: 620, room: 680, isHeld: false, stoodApart: true))
    }

    @Test func aBlockNotYetMeasuredKeepsItsPassage() {
        #expect(!standsApart(block: nil, room: 560))
        #expect(!standsApart(block: 620, room: nil))
    }
}
