import CoreGraphics
import Testing
@testable import EvenerUI

@Suite struct TranscriptHeadingTests {
    @Test func fingerVelocityDecidesTheHeadingDirection() {
        // Deliberate slow reading reversals still move the heading.
        #expect(desiredHeadingHidden(forFingerVelocity: CGSize(width: 0, height: 5)) == true)
        #expect(desiredHeadingHidden(forFingerVelocity: CGSize(width: 0, height: -5)) == false)
        // A resting or sideways finger leaves the heading alone.
        #expect(desiredHeadingHidden(forFingerVelocity: .zero) == nil)
        #expect(desiredHeadingHidden(forFingerVelocity: CGSize(width: 5, height: 1)) == nil)
        // Fast vertical motion keeps its direction.
        #expect(desiredHeadingHidden(forFingerVelocity: CGSize(width: 0, height: 250)) == true)
        #expect(desiredHeadingHidden(forFingerVelocity: CGSize(width: 0, height: -250)) == false)
    }

    @Test func theHeadingShowsOnlyAtTheLiveEndWithFindClosed() {
        #expect(showsHeading(readingBack: false, finding: false))
        #expect(!showsHeading(readingBack: true, finding: false))
        #expect(!showsHeading(readingBack: false, finding: true))
        #expect(!showsHeading(readingBack: true, finding: true))
    }
}
