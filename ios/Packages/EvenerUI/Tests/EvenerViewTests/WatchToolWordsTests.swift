import AppWireTypes
import EvenerCore
import Foundation
import Testing
@testable import EvenerUI

@MainActor
struct WatchToolWordsTests {
    private func created(_ fields: [String: JSONValue]) throws -> WatchToolResult {
        var state: [String: JSONValue] = ["watch_id": "watch_1", "source": "self", "watching": true]
        state.merge(fields) { _, new in new }
        return try #require(WatchToolResult(operation: "create", state: .object(state)))
    }

    @Test(arguments: [("after_seconds", 12.0, 12.0), ("repeat_seconds", 180, 180), ("progress_interval_ms", 3_000, 3)])
    func aWatchSummarySaysItsLengthOfTimeInWords(field: String, value: Double, seconds: TimeInterval) throws {
        let words = try #require(MachineryWords.duration(seconds))
        let summary = WatchToolWords.summary(operation: "create", result: try created([field: .double(value)]))
        #expect(summary.contains(words))
        #expect(!summary.contains(String(describing: Optional(words))))
    }

    @Test(arguments: ["after_seconds", "repeat_seconds", "progress_interval_ms"])
    func aLengthOfTimeNoClockReadsLeavesTheSummaryWithoutIt(field: String) throws {
        let unreadable = WatchToolWords.summary(operation: "create", result: try created([field: .double(1e300)]))
        #expect(unreadable == WatchToolWords.summary(operation: "create", result: try created([:])))
    }

    @Test func aConditionClauseSaysItsLengthOfTimeInWords() throws {
        let words = try #require(MachineryWords.duration(12))
        let clauses = WatchToolRows.conditionClauses("after_seconds: 12; output_match: ok", note: nil)
        #expect(clauses.count == 2)
        #expect(clauses.first?.contains(words) == true)
        #expect(clauses.first?.contains(String(describing: Optional(words))) == false)
    }

    @Test func aConditionClauseWithALengthNoClockReadsStaysAsWritten() {
        #expect(WatchToolRows.conditionClauses("after_seconds: 1e300", note: nil) == ["after_seconds: 1e300"])
        #expect(WatchToolRows.conditionClauses("repeat_seconds: inf", note: nil) == ["repeat_seconds: inf"])
    }
}
