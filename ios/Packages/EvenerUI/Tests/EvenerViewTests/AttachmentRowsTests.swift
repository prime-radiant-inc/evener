import Foundation
import Testing
@testable import EvenerUI

@MainActor
struct AttachmentRowsTests {
    @Test func chipsThatDoNotFitGoOnToTheNextRow() {
        let chip = CGSize(width: 100, height: 32)
        let photo = CGSize(width: 56, height: 56)

        let frames = WrappingRows(spacing: 8).frames(of: [photo, chip, chip, chip], in: 280)

        // Every one is within the width, in order, the last on a row below.
        #expect(frames.count == 4)
        #expect(frames.map(\.size) == [photo, chip, chip, chip])
        #expect(frames.allSatisfy { $0.minX >= 0 && $0.maxX <= 280 })
        #expect(frames[0].minX < frames[1].minX && frames[1].minX < frames[2].minX)
        #expect(frames[3].minX == 0)
        #expect(frames[3].minY >= frames[0].maxY)
        // A chip beside a taller photo stands level with its middle.
        #expect(frames[1].midY == frames[0].midY)
    }
}
