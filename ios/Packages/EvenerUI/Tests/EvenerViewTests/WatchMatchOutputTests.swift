import Foundation
import Testing
@testable import EvenerUI

struct WatchMatchOutputTests {
    /// The row shows two lines of an output match, so the matched text
    /// starts on the first of them however long its line runs before it.
    @Test func theMatchBeginsOnTheFirstLineShown() throws {
        let lead = String(repeating: "dispatch endpoint_07 attempt ", count: 6)
        let excerpt = "=== RUN   TestRetryBudget\n" + lead + "--- FAIL: endpoint_07\nok\n"
        let match = try #require(excerpt.range(of: "--- FAIL: endpoint_07"))

        let output = WatchMatchDetails.highlightedOutput(excerpt, match: match)

        let emphasis = try #require(output.runs.first { $0.inlinePresentationIntent == .stronglyEmphasized })
        let before = String(output.characters[..<emphasis.range.lowerBound])
        #expect(!before.contains("\n"))
        #expect(before.count <= WatchMatchDetails.leadIn + 1)
        #expect(String(output.characters[emphasis.range]) == String(excerpt[match]))
    }
}
