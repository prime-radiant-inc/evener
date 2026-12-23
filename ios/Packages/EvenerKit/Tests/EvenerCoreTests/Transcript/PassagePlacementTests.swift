import CoreGraphics
import Testing
@testable import EvenerCore

/// Where the passage a reader was brought to is shown, as the room between
/// the bars changes around it.
@Suite struct PassagePlacementTests {
    @Test func aBlockThatFitsTheRoomKeepsItsPassage() {
        #expect(!PassagePlacement.standsApart(blockHeight: 620, room: 680))
        #expect(!PassagePlacement.standsApart(blockHeight: 620, room: 620))
    }

    @Test func aPassageStandsApartOnceItsBlockIsTallerThanTheRoom() {
        #expect(PassagePlacement.standsApart(blockHeight: 620, room: 560))
    }

    @Test func aBlockNotYetMeasuredKeepsItsPassage() {
        #expect(!PassagePlacement.standsApart(blockHeight: nil, room: 560))
        #expect(!PassagePlacement.standsApart(blockHeight: 620, room: nil))
    }

    /// Where a line of the block stands in the room, from the room's top.
    private func place(of line: CGFloat, block: CGFloat, room: CGFloat) throws -> CGFloat {
        let shared = try #require(PassagePlacement.resting(line: line, blockHeight: block, room: room))
        return shared * room - shared * block + line
    }

    @Test func aMatchInATallBlockRestsInTheMiddleOfTheRoom() throws {
        #expect(try abs(place(of: 900, block: 2000, room: 500) - 250) < 0.01)
    }

    /// The block's ends stay at the room's: no space opens past them.
    @Test func aMatchNearATallBlocksEndRestsInSightWithTheBlockFillingTheRoom() throws {
        #expect(try place(of: 40, block: 2000, room: 500) == 40)
        #expect(try place(of: 1980, block: 2000, room: 500) == 480)
    }

    @Test func aBlockThatFitsNeedsNoPlaceOfItsOwn() {
        #expect(PassagePlacement.resting(line: 300, blockHeight: 320, room: 500) == nil)
        #expect(PassagePlacement.resting(line: 500, blockHeight: 500, room: 500) == nil)
    }
}
