import Foundation
import Testing
@testable import EvenerUI

struct DurationWordsTests {
    @Test(arguments: [.nan, .infinity, -.infinity, Double(Int.max), Double(Int.min)] as [TimeInterval])
    func anUnreadableLengthOfTimeHasNoWords(seconds: TimeInterval) {
        #expect(elapsed(seconds) == nil)
        #expect(MachineryWords.duration(seconds) == nil)
    }

    /// A turn's duration in milliseconds, and the gap between two
    /// timestamps, as large as a hub can send them.
    @Test(arguments: [Double(Int.max) / 1000, 9.3e15] as [TimeInterval])
    func aLengthPastEveryCountOfMillisecondsHasNoElapsedWords(seconds: TimeInterval) {
        #expect(elapsed(seconds) == nil)
    }

    @Test(arguments: [0.25, 12, 3_600, 30 * 86_400] as [TimeInterval])
    func aRealLengthOfTimeHasWords(seconds: TimeInterval) {
        #expect(elapsed(seconds) != nil)
        #expect(MachineryWords.duration(seconds) != nil)
    }
}
