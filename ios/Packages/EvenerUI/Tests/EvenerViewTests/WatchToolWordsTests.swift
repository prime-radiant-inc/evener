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

    /// The summary names the length of time: a different length reads
    /// differently, a length that rounds to the same whole one reads the same.
    @Test(arguments: [("after_seconds", 12.0), ("repeat_seconds", 180), ("progress_interval_ms", 3_000)])
    func aWatchSummarySaysItsLengthOfTime(field: String, value: Double) throws {
        func summary(_ value: Double) throws -> String {
            WatchToolWords.summary(operation: "create", result: try created([field: .double(value)]))
        }
        let unit = field == "progress_interval_ms" ? 1_000.0 : 1
        #expect(try summary(value) != WatchToolWords.summary(operation: "create", result: try created([:])))
        #expect(try summary(value) != summary(value + 60 * unit))
        #expect(try summary(value) == summary(value + 0.2 * unit))
    }

    @Test(arguments: ["after_seconds", "repeat_seconds", "progress_interval_ms"])
    func aLengthOfTimeNoClockReadsLeavesTheSummaryWithoutIt(field: String) throws {
        let unreadable = WatchToolWords.summary(operation: "create", result: try created([field: .double(1e300)]))
        #expect(unreadable == WatchToolWords.summary(operation: "create", result: try created([:])))
    }

    /// A condition clause with a length of time is rewritten to name it: a
    /// different length reads differently, the same whole length the same.
    @Test func aConditionClauseSaysItsLengthOfTime() throws {
        func firstClause(_ condition: String) -> String? {
            WatchToolRows.conditionClauses(condition + "; output_match: ok", note: nil).first
        }
        #expect(WatchToolRows.conditionClauses("after_seconds: 12; output_match: ok", note: nil).count == 2)
        #expect(firstClause("after_seconds: 12") != "after_seconds: 12")
        #expect(firstClause("after_seconds: 12") != firstClause("after_seconds: 72"))
        #expect(firstClause("after_seconds: 12") == firstClause("after_seconds: 12.2"))
    }

    @Test func aConditionClauseWithALengthNoClockReadsStaysAsWritten() {
        #expect(WatchToolRows.conditionClauses("after_seconds: 1e300", note: nil) == ["after_seconds: 1e300"])
        #expect(WatchToolRows.conditionClauses("repeat_seconds: inf", note: nil) == ["repeat_seconds: inf"])
    }
}
