import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// The cache must answer exactly what a fresh projection answers, whatever
/// changed between calls.
@Suite struct TranscriptTimelineCacheTests {
    private func reply(_ id: String, turn: String, round: String?, text: String, status: String = "completed") -> ItemModel {
        makeItem(id, "agentMessage", turnId: turn, text: text, status: status) { $0.roundId = round }
    }

    private func ask(_ id: String, turn: String) -> ItemModel {
        makeItem(id, "commandExecution", turnId: turn) {
            $0.toolName = "ask_user"
            $0.callId = id
            $0.argumentsJSON = #"{"questions":[{"question":"Deploy?","header":"Deploy","options":[{"label":"Yes"}]}]}"#
        }
    }

    private func expectSameAsFresh(
        _ cache: TranscriptTimelineCache, _ turns: [TurnModel], openAsks: Set<PendingAskCall> = [], cwd: String? = nil,
        sourceLocation: SourceLocation = #_sourceLocation
    ) {
        let cached = cache.timeline(turns: turns, openAskCalls: openAsks, cwd: cwd)
        let fresh = TranscriptRows.timeline(turns: turns, openAskCalls: openAsks, cwd: cwd)
        #expect(cached == fresh, sourceLocation: sourceLocation)
        #expect(cached.map(\.key) == fresh.map(\.key), sourceLocation: sourceLocation)
    }

    @Test func aStreamingLastTurnRebuildsOnlyWhatChanged() throws {
        let tools = try ToolWire.load()
        let cache = TranscriptTimelineCache()
        let settled = makeTurn(tools.folded.map { var item = $0; item.turnId = "t1"; return item }, id: "t1")
        var text = ""
        for chunk in ["one", " two", " three"] {
            text += chunk
            let live = makeTurn([reply("r", turn: "t2", round: "round-2", text: text, status: "inProgress")], id: "t2", status: "inProgress")
            expectSameAsFresh(cache, [settled, live], cwd: tools.cwd)
        }
        // The directory every tool summary reads changed.
        expectSameAsFresh(cache, [settled], cwd: "/elsewhere")
    }

    @Test func anUnchangedTurnHandsOutTheSameRowsAgain() throws {
        let tools = try ToolWire.load()
        let cache = TranscriptTimelineCache()
        let settled = makeTurn(tools.folded.map { var item = $0; item.turnId = "t1"; return item }, id: "t1")
        func activities(_ rows: [TranscriptRow], turn: String) -> [Activity] {
            TranscriptRows.unrolled(rows).compactMap { row in
                guard row.turnId == turn, case .activity(let activity) = row.content else { return nil }
                return activity
            }
        }
        func live(_ command: String) -> TurnModel {
            let step = makeItem("s", "commandExecution", turnId: "t2", status: "inProgress") {
                $0.toolName = "shell"
                $0.callId = "s"
                $0.argumentsJSON = #"{"command":"\#(command)"}"#
            }
            return makeTurn([step], id: "t2", status: "inProgress")
        }
        let first = cache.timeline(turns: [settled, live("ls")])
        let second = cache.timeline(turns: [settled, live("ls -la")])
        let before = activities(first, turn: "t1")
        let after = activities(second, turn: "t1")
        #expect(!before.isEmpty)
        #expect(before.count == after.count)
        #expect(zip(before, after).allSatisfy { $0.sharesItem(with: $1) })
        // The turn that changed was built again.
        let changed = zip(activities(first, turn: "t2"), activities(second, turn: "t2"))
        #expect(changed.allSatisfy { !$0.sharesItem(with: $1) })
    }

    @Test func aRoundKeyAnEarlierTurnGivesUpMovesToTheLaterTurn() {
        let cache = TranscriptTimelineCache()
        let later = makeTurn([reply("b", turn: "t2", round: "shared", text: "later")], id: "t2")
        let claiming = makeTurn([reply("a", turn: "t1", round: "shared", text: "earlier")], id: "t1")
        expectSameAsFresh(cache, [claiming, later])
        let released = makeTurn([reply("a", turn: "t1", round: nil, text: "earlier")], id: "t1")
        expectSameAsFresh(cache, [released, later])
        expectSameAsFresh(cache, [claiming, later])
    }

    @Test func anAnsweredQuestionLeavesTheDockForTheTranscript() {
        let cache = TranscriptTimelineCache()
        let turn = makeTurn([ask("call-1", turn: "t1"), reply("r", turn: "t1", round: "r1", text: "ok")], id: "t1")
        expectSameAsFresh(cache, [turn], openAsks: [PendingAskCall(turnId: turn.id, callId: "call-1")])
        expectSameAsFresh(cache, [turn], openAsks: [])
        expectSameAsFresh(cache, [turn], openAsks: [PendingAskCall(turnId: turn.id, callId: "call-1"), PendingAskCall(turnId: "t2", callId: "call-1")])
    }

    @Test func turnsThatLeaveAndReturnAreRebuiltCorrectly() {
        let cache = TranscriptTimelineCache()
        let first = makeTurn([reply("a", turn: "t1", round: "r1", text: "one")], id: "t1")
        let second = makeTurn([reply("b", turn: "t2", round: "r2", text: "two")], id: "t2")
        expectSameAsFresh(cache, [first, second])
        expectSameAsFresh(cache, [second])
        expectSameAsFresh(cache, [first, second])
        expectSameAsFresh(cache, [])
    }
}
