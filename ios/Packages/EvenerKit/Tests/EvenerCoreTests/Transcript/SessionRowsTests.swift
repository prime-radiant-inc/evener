import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

// Translated from mobile-native/src/session/transcriptRows.test.ts and
// ghosts.test.ts, the web's useSeenDivider.test.ts, and
// appwire-client/typescript/retryEligibility.test.ts.

private var utc: Calendar {
    var calendar = Calendar(identifier: .gregorian)
    calendar.timeZone = TimeZone(identifier: "UTC")!
    return calendar
}

private func at(_ hour: Int, _ minute: Int, day: Int = 26) -> Date {
    utc.date(from: DateComponents(year: 2026, month: 9, day: day, hour: hour, minute: minute))!
}

private func tool(_ id: String, _ name: String, turnId: String = "turn_1", status: String = "completed",
    configure: (inout ItemModel) -> Void = { _ in }
) -> ItemModel {
    makeItem(id, "commandExecution", turnId: turnId, status: status) {
        $0.toolName = name
        $0.transcriptKey = "key-\(id)"
        configure(&$0)
    }
}

private func user(_ id: String, turnId: String = "turn_1") -> ItemModel {
    makeItem(id, "userMessage", turnId: turnId, text: id)
}

private func timedTurn(_ id: String, _ start: Date? = nil, _ end: Date? = nil) -> TurnModel {
    var turn = makeTurn([], id: id)
    turn.startedAt = start
    turn.completedAt = end
    return turn
}

/// The items' rows, in one turn each by their turn id, through the session
/// pipeline.
private func session(
    _ items: [ItemModel], turns: [TurnModel] = [timedTurn("turn_1")], status: String = "completed",
    olderToLoad: Bool = false, openAsks: Set<PendingAskCall> = []
) -> [TranscriptRow] {
    var grouped: [TurnModel] = []
    for item in items {
        if grouped.last?.id == item.turnId {
            grouped[grouped.count - 1].items.append(item)
        } else {
            grouped.append(makeTurn([item], id: item.turnId, status: status))
        }
    }
    let rows = TranscriptRows.timeline(turns: grouped, openAskCalls: openAsks)
    return TranscriptRows.session(rows, turns: turns, olderToLoad: olderToLoad, calendar: utc)
}

private func shape(_ rows: [TranscriptRow]) -> [String] {
    rows.map { row in
        switch row.content {
        case .run(let run): "run:" + run.steps.map(\.id).joined(separator: ",")
        case .time: "time:\(row.turnId ?? "")"
        default: row.id
        }
    }
}

@Suite struct SessionRunTests {
    @Test func consecutiveStepsFoldIntoOneRunFailuresIncluded() {
        let rows = session([
            user("u"), tool("a", "read_file"), tool("b", "shell", status: "failed"),
            makeItem("r", "agentMessage", turnId: "turn_1", text: "done"),
        ])
        #expect(shape(rows) == ["u", "run:a,b", "r"])
        #expect(rows[1].id == "run:a")
        #expect(rows[1].transcriptKey == "key-a")
    }

    @Test func subagentsQuestionsAndThoughtsStayOutOfRuns() {
        let rows = session([
            tool("a", "read_file"), tool("d", "delegate"), tool("b", "grep"),
            makeItem("t", "reasoning", turnId: "turn_1", text: "hm"), tool("c", "shell"),
        ])
        #expect(shape(rows) == ["run:a", "d", "run:b", "t", "run:c"])
    }

    @Test func aWaitingQuestionIsLeftToTheDock() {
        let rows = session(
            [user("u"), tool("ask", "ask_user") { $0.callId = "call_ask" }, makeItem("r", "agentMessage", turnId: "turn_1", text: "x")],
            openAsks: [PendingAskCall(turnId: "turn_1", callId: "call_ask")])
        #expect(shape(rows) == ["u", "r"])
    }

    @Test func theRunningStepAndALiveThoughtAreLeftToTheLivenessLine() {
        let rows = session(
            [
                tool("a", "read_file"), tool("live", "shell", status: "inProgress"),
                makeItem("think", "reasoning", turnId: "turn_1", status: "inProgress"),
            ], status: "inProgress")
        #expect(shape(rows) == ["run:a"])
        #expect(session([tool("live", "shell", status: "inProgress")], status: "inProgress").isEmpty)
    }

    @Test func aStepsImagesRideWithTheStep() {
        let rows = session([
            tool("a", "screenshot") { $0.outputImages = [ItemImage(src: "/doc/image?1")] }, tool("b", "read_file"),
        ])
        #expect(shape(rows) == ["run:a,b"])
        guard case .run(let run) = rows.first?.content, case .activity(let first) = run.steps.first?.content else {
            Issue.record("no run")
            return
        }
        #expect(first.images.map(\.image.src) == ["/doc/image?1"])
    }

    @Test func aRunKeepsItsKeyWhenAnEarlierParallelStepFinishesLast() {
        // Parallel reads: the second finishes while the first still runs.
        func read(_ id: String, _ status: String) -> ItemModel {
            tool(id, "read_file", status: status) {
                $0.callId = "call_\(id)"
                $0.transcriptKey = nil
            }
        }
        let midway = session([read("a", "inProgress"), read("b", "completed")], status: "inProgress")
        let settled = session([read("a", "completed"), read("b", "completed")], status: "inProgress")
        #expect(shape(midway) == ["run:b"])
        #expect(shape(settled) == ["run:a,b"])
        #expect(midway.first?.key == settled.first?.key)
    }

    @Test func aRunDoesNotTakeTheKeyOfARunningStepARowSeparatesItFrom() {
        let rows = session(
            [
                tool("a", "read_file", status: "inProgress") { $0.callId = "call_a" },
                makeItem("r", "agentMessage", turnId: "turn_1", text: "x"),
                tool("b", "grep") { $0.callId = "call_b" },
            ], status: "inProgress")
        #expect(shape(rows) == ["r", "run:b"])
        #expect(rows.last?.key == "step:call_b")
    }

    @Test func theLiveRunIsTheActiveTurnsLastRun() {
        let rows = session([tool("a", "read_file", turnId: "t1"), tool("b", "grep", turnId: "t2")], turns: [])
        #expect(TranscriptRows.liveRunID(rows, activeTurnId: "t2") == "run:b")
        #expect(TranscriptRows.liveRunID(rows, activeTurnId: nil) == nil)
        #expect(TranscriptRows.liveRunID(rows, activeTurnId: "t3") == nil)
    }
}

@Suite struct SessionTimeMarkerTests {
    let turns = [
        timedTurn("turn_1", at(12, 0), at(12, 5)),
        timedTurn("turn_2", at(12, 10), at(12, 12)),
        timedTurn("turn_3", at(12, 30), at(12, 31)),
        timedTurn("turn_4", at(9, 0, day: 27), at(9, 1, day: 27)),
    ]

    @Test func marksTheFirstTurnATurnAfterTenQuietMinutesAndANewDay() {
        let rows = session(
            [user("u1", turnId: "turn_1"), user("u2", turnId: "turn_2"), user("u3", turnId: "turn_3"), user("u4", turnId: "turn_4")],
            turns: turns)
        #expect(shape(rows) == ["time:turn_1", "u1", "u2", "time:turn_3", "u3", "time:turn_4", "u4"])
        guard case .time(let date) = rows[0].content else {
            Issue.record("no marker")
            return
        }
        #expect(date == at(12, 0))
    }

    @Test func aMarkedTurnBoundarySplitsARun() {
        let rows = session([tool("a", "read_file", turnId: "turn_2"), tool("b", "grep", turnId: "turn_3")], turns: turns)
        #expect(shape(rows) == ["time:turn_2", "run:a", "time:turn_3", "run:b"])
    }

    @Test func theFirstLoadedTurnIsUnmarkedWhileOlderHistoryWaits() {
        let rows = session([user("u2", turnId: "turn_2"), user("u3", turnId: "turn_3")], turns: turns, olderToLoad: true)
        #expect(shape(rows) == ["u2", "time:turn_3", "u3"])
    }

    @Test func aTurnIsMarkedOnceWhenAnotherTurnsRowSitsInsideIt() {
        let rows = TranscriptRows.session(
            TranscriptRows.timeline(turns: [
                makeTurn([user("u", turnId: "turn_1")], id: "turn_1"),
                makeTurn([makeItem("n", "systemMessage", turnId: "turn_2", text: "x") { $0.eventKind = .approvalDecision }], id: "turn_2"),
                makeTurn([makeItem("r", "agentMessage", turnId: "turn_1", text: "r")], id: "turn_1"),
            ]),
            turns: [timedTurn("turn_1", at(12, 0), at(12, 5)), timedTurn("turn_2")], calendar: utc)
        #expect(shape(rows) == ["time:turn_1", "u", "n", "r"])
    }

    @Test func aRunEndsAtATurnChangeEvenWithoutAMarker() {
        let rows = session(
            [tool("a", "read_file", turnId: "turn_1"), tool("b", "grep", turnId: "turn_2")],
            turns: [timedTurn("turn_1", at(12, 0), at(12, 5)), timedTurn("turn_2", at(12, 8))])
        #expect(shape(rows) == ["time:turn_1", "run:a", "run:b"])
    }
}

@Suite struct RunSummaryTests {
    private func summary(_ items: [ItemModel]) -> RunSummary? {
        guard case .run(let run) = session(items).first?.content else { return nil }
        return run.summary
    }

    @Test func countsStepsByFamilyInFirstAppearanceOrderWithFailures() {
        let result = summary([
            tool("a", "read_file"), tool("b", "read_file"), tool("c", "shell", status: "failed") {
                $0.argumentsJSON = #"{"command":"go test ./agent/..."}"#
            }, tool("d", "edit_file"),
        ])
        #expect(result?.steps == 4)
        #expect(result?.failed == 1)
        #expect(result?.parts.map(\.family) == [.read, .shell, .edit])
        #expect(result?.parts.map(\.count) == [2, 1, 1])
        #expect(result?.parts.map(\.failed) == [0, 1, 0])
        #expect(result?.parts[1].name == "go test")
    }

    @Test func namesAProgramOnlyWhenEveryCommandNamesTheSameOne() {
        func shell(_ id: String, _ command: String) -> ItemModel {
            tool(id, "shell") { $0.argumentsJSON = "{\"command\":\"\(command)\"}" }
        }
        #expect(summary([shell("a", "ls -la"), shell("b", "ls")])?.parts.first?.name == "ls")
        #expect(summary([shell("a", "ls"), shell("b", "make test")])?.parts.first?.name == nil)
        #expect(summary([shell("a", "ls"), tool("b", "shell")])?.parts.first?.name == nil)
        #expect(programOf("go test ./agent/...") == "go test")
        #expect(programOf("ls -la") == "ls")
        #expect(programOf("  ") == nil)
    }

    @Test func saysHowLongOnlyWhenEveryStepIsTimed() {
        let timed = summary([
            tool("a", "read_file") {
                $0.startedAt = at(12, 0)
                $0.completedAt = at(12, 1)
            },
            tool("b", "grep") {
                $0.startedAt = at(12, 2)
                $0.completedAt = at(12, 8)
            },
        ])
        #expect(timed?.duration == TimeInterval(480))
        let partial = summary([
            tool("a", "read_file") {
                $0.startedAt = at(12, 0)
                $0.completedAt = at(12, 1)
            },
            tool("b", "grep"),
        ])
        #expect(partial?.duration == nil)
    }

    @Test func plainToolsMcpServersTasksMemoryAndQuestionsCountTheirOwnWay() {
        let result = summary([
            tool("m1", "github__create_issue"), tool("m2", "github__list_issues"), tool("x", "reindex_workspace"),
            tool("t", "task_list") { $0.argumentsJSON = #"{"add":[{"description":"x"}]}"# },
            tool("w", "memory_write"), tool("r", "memory_read"),
        ])
        let parts = result?.parts ?? []
        #expect(parts.map(\.family) == [.mcp, .tool, .tasks, .memory])
        #expect(parts[0].name == "github")
        #expect(parts[0].count == 2)
        #expect(parts[1].toolName == "reindex_workspace")
        #expect(parts[2].changedTasks)
        #expect(parts[3].count == 2)
        #expect(parts[3].memoryChanges == 1)
    }

    @Test func aPartNamesOnlyARealTool() {
        let result = summary([
            makeItem("n", "commandExecution", turnId: "turn_1"),
            makeItem("i", "commandExecution", turnId: "turn_1") { $0.description = "Reindex the workspace" },
            makeItem("u", "futureItem", turnId: "turn_1"),
        ])
        let parts = result?.parts ?? []
        #expect(parts.count == 3)
        #expect(parts.allSatisfy { $0.family == .tool && $0.toolName == nil })
    }
}

@Suite struct PendingRowsTests {
    @Test func anotherClientsQueueEntryKeepsItsImageAndFileThroughPromotion() throws {
        let file = InputItem(type: "file", name: "trace.txt", metadata: ["size": "32768"])
        let image = InputItem(type: "image", mediaType: "image/png", data: Data([1, 2, 3]), name: "diagram.png")
        let queue = QueueState(depth: 1, ids: ["q"], imageCounts: [1], fileCounts: [1])
        let input = PendingMutation(clientMutationId: "m", method: "turn/queue", input: [file, image], queueEntryIds: ["q"])
        let queued = try #require(PendingRows(queue: queue, statusType: "active", pending: [], projected: [input]).shown.first)
        #expect(queued.attachmentItems == [file, image])
        #expect(queued.images(sessionRoute: nil).first?.image.src == "data:image/png;base64,AQID")
        var promotion = PendingInput(id: "promote", text: "", attachmentCount: 2, delivery: .sending)
        promotion.promotedEntryId = "q"
        promotion.attachmentItems = [file, image]
        let promoted = PendingRows(queue: queue, statusType: "active", pending: [promotion], projected: [input]).shown
        #expect(promoted.map(\.origin) == [.pending(clientMutationId: "promote")])
        #expect(promoted.first?.attachmentItems == queued.attachmentItems)
        #expect(promoted.first?.images(sessionRoute: nil).first?.image == queued.images(sessionRoute: nil).first?.image)
    }

    @Test func theQueueShowsInOrderThenOwnInputNotInIt() {
        let queue = QueueState(depth: 2, ids: ["q1", "q2"], clientMutationIds: ["m1", ""], texts: ["first", ""], imageCounts: [1, 0])
        var preview = queue
        preview.preview = ["first", "second preview"]
        let rows = PendingRows(
            queue: preview, statusType: "active",
            pending: [
                PendingInput(id: "m1", text: "first", attachmentCount: 1, delivery: .queued),
                PendingInput(id: "m3", text: "on its way", attachmentCount: 0, delivery: .sending),
                PendingInput(id: "m4", text: "unknown", attachmentCount: 0, delivery: .uncertain),
            ])
        #expect(rows.shown.map(\.id) == ["queue:q1", "queue:q2", "pending:m3", "pending:m4"])
        #expect(rows.shown.map(\.state) == [.queued, .queued, .sending, .uncertain])
        #expect(rows.shown.map(\.text) == ["first", "second preview", "on its way", "unknown"])
        #expect(rows.shown[0].attachmentCount == 1)
        #expect(rows.shown[0].clientMutationId == "m1")
        #expect(rows.shown[0].origin == .queue(index: 0, entryId: "q1"))
        #expect(rows.moreQueued == 0)
    }

    @Test func aRestingSessionsQueueIsHeld() {
        let rows = PendingRows(queue: QueueState(depth: 1, ids: ["q1"]), statusType: "idle", pending: [])
        #expect(rows.shown.map(\.state) == [.held])
        let running = PendingRows(queue: QueueState(depth: 1, ids: ["q1"]), statusType: "active", pending: [])
        #expect(running.shown.map(\.state) == [.queued])
    }

    @Test func threeQueuedShowAndTheRestAreCounted() {
        let queue = QueueState(depth: 5, ids: ["a", "b", "c", "d", "e"])
        let rows = PendingRows(
            queue: queue, statusType: "active",
            pending: [PendingInput(id: "m", text: "x", attachmentCount: 0, delivery: .sending)])
        #expect(rows.shown.map(\.id) == ["queue:a", "queue:b", "queue:c", "pending:m"])
        #expect(rows.moreQueued == 2)
    }

    @Test func aQueueEntryWithoutAnIdKeysByItsIndex() {
        let rows = PendingRows(queue: QueueState(depth: 1), statusType: "active", pending: [])
        #expect(rows.shown.map(\.id) == ["queue:index-0"])
    }
}

@Suite struct SeenDividerTests {
    let turns = [makeTurn([], id: "t1"), makeTurn([], id: "t2"), makeTurn([], id: "t3", status: "inProgress")]

    @Test func theDividerFollowsTheWatermarkTurn() {
        let boundary = SeenBoundary(watermark: "t1", turns: turns, runningTurnId: "t3")
        #expect(boundary == SeenBoundary(dividerTurnId: "t2", settled: true))
        let running = SeenBoundary(watermark: "t2", turns: turns, runningTurnId: "t3")
        #expect(running == SeenBoundary(dividerTurnId: "t3", settled: false))
        // An open turn that is not the running one shows as interrupted:
        // settled.
        #expect(SeenBoundary(watermark: "t2", turns: turns, runningTurnId: nil).settled)
    }

    @Test func noBoundaryWithoutAWatermarkOrPastTheEndOrForAnUnloadedTurn() {
        #expect(SeenBoundary(watermark: nil, turns: turns, runningTurnId: nil) == .none)
        #expect(SeenBoundary(watermark: "t3", turns: turns, runningTurnId: nil) == .none)
        #expect(SeenBoundary(watermark: "gone", turns: turns, runningTurnId: nil) == .none)
    }

    @Test func theSessionOpensAtAFinishedUnseenReplyOnlyWhenNothingWaits() {
        let boundary = SeenBoundary(dividerTurnId: "t2", settled: true)
        #expect(boundary.openingTurnId(openAtUnread: true, somethingPending: false, retainedAwayFromEnd: false) == "t2")
        #expect(boundary.openingTurnId(openAtUnread: false, somethingPending: false, retainedAwayFromEnd: false) == nil)
        #expect(boundary.openingTurnId(openAtUnread: true, somethingPending: true, retainedAwayFromEnd: false) == nil)
        #expect(boundary.openingTurnId(openAtUnread: true, somethingPending: false, retainedAwayFromEnd: true) == nil)
        let running = SeenBoundary(dividerTurnId: "t3", settled: false)
        #expect(running.openingTurnId(openAtUnread: true, somethingPending: false, retainedAwayFromEnd: false) == nil)
    }

    @Test func theWatermarkIsTheLatestSettledTurn() {
        #expect(latestSettledTurnId(turns, runningTurnId: "t3") == "t2")
        #expect(latestSettledTurnId(turns, runningTurnId: nil) == "t3")
        #expect(latestSettledTurnId([], runningTurnId: nil) == nil)
    }

    @Test func aTranscriptWithOnlyThePreludeIsDormant() {
        #expect(isDormantTranscript([]))
        #expect(isDormantTranscript([makeTurn([], id: systemPreludeTurnID)]))
        #expect(!isDormantTranscript(turns))
    }
}

@Suite struct RetryEligibilityTests {
    private func thread(_ ids: [String], running: String? = nil, status: String = "idle") -> ThreadModel {
        var thread = makeThread(ids.map { makeTurn([], id: $0, status: "failed") })
        thread.runningTurnId = running
        thread.status = ThreadStatus(type: status)
        return thread
    }

    private func eligibility(
        _ thread: ThreadModel, turn: String = "t2", failed: Bool = true, pending: [PendingInput]? = [],
        service: Bool = true
    ) -> RetryEligibility {
        RetryEligibility(failedTurnId: turn, thread: thread, turnFailed: failed, pending: pending, serviceReady: service)
    }

    @Test func allowedOnTheLatestFailedTurnWithNothingInFlight() {
        #expect(eligibility(thread(["t1", "t2"])) == .allowed)
    }

    @Test func theFirstFailingFactNamesTheAnswer() {
        let input = PendingInput(id: "m", text: "continue", attachmentCount: 0, delivery: .sending)
        #expect(eligibility(thread(["t1", "t2"]), turn: "t1", failed: false, pending: nil, service: false) == .notLatestTurn)
        #expect(eligibility(thread(["t1", "t2"]), failed: false, pending: nil, service: false) == .clickedTurnNotFailed)
        #expect(eligibility(thread(["t1", "t2"]), pending: nil, service: false) == .noLiveService)
        #expect(eligibility(thread(["t1", "t2"]), pending: [input]) == .pendingInputOwned)
        #expect(eligibility(thread(["t1", "t2"]), pending: nil) == .pendingNotReady)
    }

    @Test func onlyThisClientsSendsAndQueuesBlockRetry() {
        func input(_ kind: PendingInput.Kind) -> PendingInput {
            PendingInput(id: "m", text: "x", attachmentCount: 0, delivery: .sending, kind: kind)
        }
        for kind in [PendingInput.Kind.steer, .drain, .promote] {
            #expect(eligibility(thread(["t1", "t2"]), pending: [input(kind)]) == .allowed)
        }
        for kind in [PendingInput.Kind.send, .queue] {
            #expect(eligibility(thread(["t1", "t2"]), pending: [input(kind)]) == .pendingInputOwned)
        }
    }

    @Test func aRunningTurnOrIncoherentStateVetoes() {
        #expect(eligibility(thread(["t1", "t2"], running: "t3")) == .notLatestTurn)
        #expect(eligibility(thread(["t1", "t2"], running: "t2")) == .allowed)
        #expect(eligibility(thread(["t1", "t2"], status: "active")) == .notLatestTurn)
    }

    @Test func invalidatedOrFailedHistoryCannotSayWhatTheTailIs() {
        var invalidated = thread(["t1", "t2"])
        var history = HistoryState()
        history.invalidatedAtGeneration = 3
        invalidated.history = history
        #expect(eligibility(invalidated) == .notLatestTurn)
        var failed = thread(["t1", "t2"])
        var failedHistory = HistoryState()
        failedHistory.failed = HistoryFailure(errorInfo: nil)
        failed.history = failedHistory
        #expect(eligibility(failed) == .notLatestTurn)
    }
}
