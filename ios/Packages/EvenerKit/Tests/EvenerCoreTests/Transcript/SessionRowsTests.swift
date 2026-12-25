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
    olderToLoad: Bool = false, openAsks: Set<PendingAskCall> = [], verbosity: TranscriptVerbosity = .tools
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
    return TranscriptRows.session(
        rows, turns: turns, olderToLoad: olderToLoad, calendar: utc, verbosity: verbosity)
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

    @Test func aRunningCallIsListedFromItsStartAndALiveThoughtIsLeftToTheLivenessLine() {
        let rows = session(
            [
                tool("a", "read_file"), tool("live", "shell", status: "inProgress"),
                makeItem("think", "reasoning", turnId: "turn_1", status: "inProgress"),
            ], status: "inProgress")
        #expect(shape(rows) == ["run:a,live"])
        #expect(shape(session([tool("live", "shell", status: "inProgress")], status: "inProgress")) == ["run:live"])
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
        #expect(shape(midway) == ["run:a,b"])
        #expect(shape(settled) == ["run:a,b"])
        #expect(midway.first?.key == settled.first?.key)
    }

    @Test func aRunDoesNotTakeTheKeyOfARunningStepARowSeparatesItFrom() {
        // An item of a type this build does not know waits in the liveness
        // line while it runs.
        let rows = session(
            [
                makeItem("a", "futureItem", turnId: "turn_1", status: "inProgress") { $0.callId = "call_a" },
                makeItem("r", "agentMessage", turnId: "turn_1", text: "x"),
                tool("b", "grep") { $0.callId = "call_b" },
            ], status: "inProgress")
        #expect(shape(rows) == ["r", "run:b"])
        #expect(rows.last?.key == "step:call_b")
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
        guard case .time(let date, _) = rows[0].content else {
            Issue.record("no marker")
            return
        }
        #expect(date == at(12, 0))
        // Only the marker on a new day says it starts one.
        let startsDay = rows.compactMap { row in
            if case .time(_, let startsDay) = row.content { startsDay } else { nil }
        }
        #expect(startsDay == [false, false, true])
    }

    @Test func aGapBetweenActionOnlyTurnsLeavesOutTheClockButKeepsTheRunBoundary() {
        let rows = session(
            [tool("a", "read_file", turnId: "turn_2"), tool("b", "grep", turnId: "turn_3")], turns: turns,
            verbosity: .chat)
        #expect(shape(rows) == ["time:turn_2", "run:a", "run:b"])
    }

    @Test func aGapBetweenActionOnlyTurnsKeepsItsClockWithoutActionGroups() {
        let rows = session(
            [tool("a", "read_file", turnId: "turn_2"), tool("b", "grep", turnId: "turn_3")], turns: turns)
        #expect(shape(rows) == ["time:turn_2", "run:a", "time:turn_3", "run:b"])
    }

    @Test func aFailedCallAtTheEndOfARunStaysInTheActionStretch() {
        let rows = session(
            [
                tool("a", "read_file", turnId: "turn_2"),
                tool("b", "shell", turnId: "turn_2", status: "failed"),
                tool("c", "grep", turnId: "turn_3"),
            ], turns: turns, verbosity: .chat)
        #expect(shape(rows) == ["time:turn_2", "run:a,b", "run:c"])
    }

    @Test func aFailedHookAtTheEndOfATurnStaysInTheActionStretch() {
        let failedHook = makeItem("h", "systemMessage", turnId: "turn_2", text: "hook output") {
            $0.eventKind = .hookCompleted
            $0.exitCode = 127
        }
        let endsWithCall = session(
            [tool("a", "read_file", turnId: "turn_2"), tool("b", "grep", turnId: "turn_3")], turns: turns,
            verbosity: .chat)
        let endsWithHook = session(
            [tool("a", "read_file", turnId: "turn_2"), failedHook, tool("b", "grep", turnId: "turn_3")], turns: turns,
            verbosity: .chat)
        #expect(endsWithHook.contains { $0.key == "h" })
        #expect(endsWithHook.contains { $0.key == timeMarkerKey("turn_3") }
            == endsWithCall.contains { $0.key == timeMarkerKey("turn_3") })
    }

    @Test(arguments: [(at(23, 59), 1), (at(0, 5, day: 27), 20)])
    func aNewDayBetweenActionOnlyTurnsKeepsItsClock(previousEnd: Date, minute: Int) {
        let turns = [
            timedTurn("turn_1", at(23, 58), previousEnd),
            timedTurn("turn_2", at(0, minute, day: 27), at(0, minute + 1, day: 27)),
        ]
        let rows = session(
            [tool("a", "read_file", turnId: "turn_1"), tool("b", "grep", turnId: "turn_2")],
            turns: turns, verbosity: .chat)
        #expect(shape(rows) == ["time:turn_1", "run:a", "time:turn_2", "run:b"])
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

@Suite struct RecordedTimeTests {
    @Test func aRowsTimeIsItsItemsStartElseItsEnd() throws {
        let start = Date(timeIntervalSince1970: 10)
        let end = Date(timeIntervalSince1970: 20)
        let rows = session(
            [
                makeItem("sent", "userMessage", text: "hi") { $0.completedAt = end },
                makeItem("replied", "agentMessage", text: "ok") { $0.startedAt = start },
                tool("called", "read_file") {
                    $0.startedAt = start
                    $0.completedAt = end
                },
                user("undated"),
            ],
            turns: [timedTurn("turn_1")])
        let byID = Dictionary(uniqueKeysWithValues: rows.map { ($0.id, $0) })

        #expect(byID["sent"]?.timestamp == end)
        #expect(byID["replied"]?.timestamp == start)
        guard case .run(let run) = byID["run:called"]?.content else {
            Issue.record("the call did not fold into a run")
            return
        }
        #expect(run.steps.first?.timestamp == start)
        let undated = try #require(byID["undated"])
        #expect(undated.timestamp == nil)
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

    @Test func anotherClientsProjectedFileKeepsItsPathAndHashForOpening() throws {
        let sha = "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b7470"
        let file = InputItem(
            type: "file", name: "trace.txt", path: "/scratch/uploads/trace.txt",
            metadata: ["size": "5", "sha": sha])
        let queue = QueueState(depth: 1, ids: ["q"], fileCounts: [1])
        let input = PendingMutation(
            clientMutationId: "m", method: "turn/queue", input: [file], queueEntryIds: ["q"])
        let row = try #require(
            PendingRows(queue: queue, statusType: "active", pending: [], projected: [input]).shown.first)
        let pending = try #require(row.attachmentItems.first)
        #expect(pending.path == "/scratch/uploads/trace.txt")
        #expect(pending.metadata["sha"] == sha)
        var model = ThreadModel(ref: "local:s", threadId: "s", lastFrameAt: .now)
        model.scratchDir = "/scratch"
        let working = try #require(WorkingFile(pendingFile: pending, model: model))
        #expect(working.path == "/scratch/uploads/trace.txt")
        #expect(working.name == "trace.txt")
        #expect(working.expectedSha == sha)
    }

    @Test func daemonProjectedFilePromotionKeepsItsFileOpenableAfterTheQueueEntryLeaves() throws {
        let sha = "492d5ea496056f1a6a6592241032fab764c321596317930b4fa0e1e8bc3b7470"
        let file = InputItem(
            type: "file", name: "trace.txt", path: "/scratch/uploads/trace.txt",
            metadata: ["size": "5", "sha": sha])
        let promotion = PendingMutation(
            clientMutationId: "promote-web", method: "turn/promoteQueuedAsSteer",
            input: [InputItem(type: "text", text: "steer this"), file], queueEntryIds: ["q"])
        let rows = PendingRows(
            queue: QueueState(depth: 0), statusType: "active", pending: [], projected: [promotion])
        let row = try #require(rows.shown.first)
        #expect(rows.shown.map(\.id) == ["pending:promote-web"])
        #expect(row.state == .sending)
        #expect(row.text == "steer this")
        #expect(row.attachmentCount == 1)
        #expect(row.origin == .pending(clientMutationId: "promote-web"))
        let pending = try #require(row.attachmentItems.first)
        #expect(pending.path == "/scratch/uploads/trace.txt")
        #expect(pending.metadata["sha"] == sha)
        var model = ThreadModel(ref: "local:s", threadId: "s", lastFrameAt: .now)
        model.scratchDir = "/scratch"
        let working = try #require(WorkingFile(pendingFile: pending, model: model))
        #expect(working.path == "/scratch/uploads/trace.txt")
        #expect(working.expectedSha == sha)
    }

    @Test func daemonProjectedFilePromotionDeduplicatesALocalPendingSubmission() {
        let file = InputItem(type: "file", name: "trace.txt", metadata: ["size": "5"])
        let promotion = PendingMutation(
            clientMutationId: "promote", method: "turn/promoteQueuedAsSteer", input: [file], queueEntryIds: ["q"])
        var local = PendingInput(
            id: "promote", text: "steer this", attachmentCount: 1, delivery: .sending, kind: .promote)
        local.attachmentItems = [file]
        let rows = PendingRows(
            queue: QueueState(depth: 0), statusType: "active", pending: [local], projected: [promotion])
        #expect(rows.shown.map(\.id) == ["pending:promote"])
        #expect(rows.shown.first?.attachmentItems == [file])
    }

    @Test func daemonProjectedFilePromotionDeduplicatesALocalPromotionOfTheSameQueueEntry() {
        let file = InputItem(type: "file", name: "trace.txt", metadata: ["size": "5"])
        let promotion = PendingMutation(
            clientMutationId: "web-promote", method: "turn/promoteQueuedAsSteer", input: [file],
            queueEntryIds: ["q"])
        var local = PendingInput(
            id: "phone-promote", text: "steer this", attachmentCount: 1, delivery: .sending, kind: .promote)
        local.promotedEntryId = "q"
        local.attachmentItems = [file]
        let rows = PendingRows(
            queue: QueueState(depth: 0), statusType: "active", pending: [local], projected: [promotion])
        #expect(rows.shown.map(\.id) == ["pending:phone-promote"])
        #expect(rows.shown.first?.attachmentItems == [file])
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

    /// The state of the only row, for a message `kind` the session accepted
    /// and no turn has taken, on the phone that sent it and on another one.
    private func acceptedStates(_ kind: PendingInput.Kind, method: String, status: String) -> [PendingRow.State] {
        let own = PendingRows(
            queue: QueueState(depth: 0), statusType: status,
            pending: [PendingInput(id: "m", text: "also this", attachmentCount: 0, delivery: .accepted, kind: kind)])
        let mutation = PendingMutation(
            clientMutationId: "m", method: method, input: [InputItem(type: "text", text: "also this")],
            executionState: "accepted")
        let other = PendingRows(queue: QueueState(depth: 0), statusType: status, pending: [], projected: [mutation])
        for rows in [own, other] {
            #expect(rows.shown.map(\.id) == ["pending:m"])
            #expect(rows.shown.map(\.text) == ["also this"])
        }
        return (own.shown + other.shown).map(\.state)
    }

    /// A steer joins the running turn. With no turn to join, as when a Stop
    /// parked it, it goes with the next one, and is not on its way.
    @Test(arguments: [
        (PendingInput.Kind.steer, "turn/steer"), (.drain, "turn/drainAsSteer"), (.promote, "turn/promoteQueuedAsSteer"),
    ])
    func anAcceptedSteerWithNoTurnToJoinWaitsForTheNextTurnOnEveryPhone(kind: PendingInput.Kind, method: String) {
        #expect(acceptedStates(kind, method: method, status: "active") == [.sending, .sending])
        for status in ["idle", "systemError", "awaiting", "closed", "notLoaded"] {
            #expect(acceptedStates(kind, method: method, status: status) == [.nextTurn, .nextTurn])
        }
    }

    /// A start needs no turn to join: it runs by itself, unless the session
    /// shut down before it could.
    @Test func anAcceptedStartIsOnItsWayUntilTheSessionShutsDown() {
        #expect(acceptedStates(.send, method: "turn/start", status: "idle") == [.sending, .sending])
        #expect(acceptedStates(.send, method: "turn/start", status: "active") == [.sending, .sending])
        #expect(acceptedStates(.send, method: "turn/start", status: "closed") == [.nextTurn, .nextTurn])
    }

    /// The turn of the start ended before the conversation held it. It is not on
    /// its way on any phone, whatever its own copy says, and nothing is left
    /// for the person to decide.
    @Test(arguments: ["idle", "active", "closed", "notLoaded"])
    func anEndedStartReadsAsEndedOnEveryPhone(status: String) {
        let mutation = PendingMutation(
            clientMutationId: "m", method: "turn/start", input: [InputItem(type: "text", text: "also this")],
            executionState: "failureRecording")
        let own = PendingInput(id: "m", text: "also this", attachmentCount: 0, delivery: .sending)
        for pending in [[], [own]] {
            let rows = PendingRows(
                queue: QueueState(depth: 0), statusType: status, pending: pending, projected: [mutation])
            #expect(rows.shown.map(\.state) == [.ended])
            #expect(rows.shown.map(\.text) == ["also this"])
            #expect(rows.inDock.isEmpty)
        }
    }

    /// Once a turn has taken a message it is on its way whatever the last
    /// status said, and a message still in the queue is the queue's row.
    @Test func aProjectedMessageHasOneRowWhereverItStands() {
        let text = [InputItem(type: "text", text: "later")]
        var mutation = PendingMutation(
            clientMutationId: "m", method: "turn/queue", input: text, executionState: "accepted", queueEntryIds: ["q"])
        let waiting = PendingRows(
            queue: QueueState(depth: 1, ids: ["q"], texts: ["later"]), statusType: "active", pending: [], projected: [mutation])
        #expect(waiting.shown.map(\.id) == ["queue:q"])
        mutation.executionState = "claimed"
        let taken = PendingRows(queue: QueueState(depth: 0), statusType: "idle", pending: [], projected: [mutation])
        #expect(taken.shown.map(\.id) == ["pending:m"])
        #expect(taken.shown.map(\.state) == [.sending])
        // The steer that took the entry can be known before the queue
        // without it.
        let steer = PendingMutation(
            clientMutationId: "s", method: "turn/drainAsSteer", input: text, executionState: "accepted", queueEntryIds: ["q"])
        let drained = PendingRows(
            queue: QueueState(depth: 1, ids: ["q"], texts: ["later"]), statusType: "active", pending: [], projected: [steer])
        #expect(drained.shown.map(\.id) == ["pending:s"])
        #expect(drained.moreQueued == 0)
    }

    /// The queue's frame can arrive before the one that says what became of
    /// the messages it no longer lists. Until then the session still names
    /// them as waiting, and their words stay on screen in their own order.
    @Test func messagesThatLeftTheQueueStayUntilTheSessionSaysWhereTheyWent() {
        func queued(_ id: String, _ entry: String) -> PendingMutation {
            PendingMutation(
                clientMutationId: id, method: "turn/queue", input: [InputItem(type: "text", text: "words of \(entry)")],
                executionState: "accepted", queueEntryIds: [entry])
        }
        let named = [queued("a", "queue_10"), queued("b", "queue_9")]
        let steer = PendingInput(id: "own", text: "own words", attachmentCount: 0, delivery: .accepted, kind: .drain)
        let left = PendingRows(queue: QueueState(depth: 0), statusType: "active", pending: [steer], projected: named)
        #expect(left.shown.map(\.text) == ["words of queue_9", "words of queue_10", "own words"])
        #expect(left.shown.map(\.state) == [.sending, .sending, .sending])
        #expect(left.inDock.isEmpty)
        // One that still waits in the queue is the queue's row alone.
        let half = PendingRows(
            queue: QueueState(depth: 1, ids: ["queue_10"], texts: ["words of queue_10"]), statusType: "active",
            pending: [], projected: named)
        #expect(half.shown.map(\.id) == ["pending:b", "queue:queue_10"])
        // A queue that names none of its entries proves nothing about them.
        let unnamed = PendingRows(queue: QueueState(depth: 2), statusType: "active", pending: [], projected: named)
        #expect(unnamed.shown.allSatisfy { $0.state == .queued })
    }

    /// The steer's receipt says which entries it took. Until the session names
    /// the steer, their words stay, on their way with it: there is nothing
    /// left in the queue to steer, edit or remove.
    @Test(arguments: [("active", PendingRow.State.sending), ("idle", .nextTurn)])
    func messagesASteerTookStayUntilTheSessionNamesTheSteer(status: String, state: PendingRow.State) {
        let queue = QueueState(depth: 3, ids: ["q1", "q2", "q3"], texts: ["first", "second", "later"])
        var steer = PendingInput(id: "own", text: "own words", attachmentCount: 0, delivery: .accepted, kind: .drain)
        steer.takenEntryIds = ["q1", "q2"]
        let taken = PendingRows(queue: queue, statusType: status, pending: [steer])
        let running = status == ThreadStatusValue.active
        #expect(
            taken.shown.map(\.text)
                == (running ? ["first", "second", "own words", "later"] : ["first", "second", "later", "own words"]))
        #expect(taken.shown.filter { $0.text != "later" }.allSatisfy { $0.state == state })
        #expect(taken.inDock.map(\.text) == ["later"])

        let whole = PendingMutation(
            clientMutationId: "own", method: "turn/drainAsSteer",
            input: [InputItem(type: "text", text: "first\nsecond\nown words")],
            executionState: "accepted", queueEntryIds: ["q1", "q2"])
        let named = PendingRows(queue: queue, statusType: status, pending: [steer], projected: [whole])
        let words = "first\nsecond\nown words"
        #expect(named.shown.map(\.text) == (running ? [words, "later"] : ["later", words]))
    }

    /// A steer brings the words of the messages it took ahead of its own.
    /// This phone's copy holds only what was typed with it, so the session's
    /// words count, and the copy adds the bytes the session leaves out.
    @Test(arguments: [(PendingInput.Kind.drain, "turn/drainAsSteer"), (.steer, "turn/steer")])
    func thisPhonesSteerShowsEveryWordTheSessionHoldsUnderItsId(kind: PendingInput.Kind, method: String) throws {
        let photo = InputItem(type: "image", mediaType: "image/png", name: "queued.png", metadata: ["marker": "1"])
        let own = InputItem(type: "image", mediaType: "image/png", data: Data([1, 2, 3]), name: "own.png", metadata: ["marker": "1"])
        var sent = own
        sent.data = Data()
        sent.metadata["marker"] = "2"
        var steer = PendingInput(id: "own", text: "own words", attachmentCount: 1, delivery: .accepted, kind: kind)
        steer.attachmentItems = [own]
        let whole = PendingMutation(
            clientMutationId: "own", method: method,
            input: [InputItem(type: "text", text: "queued words\n\nown words"), photo, sent],
            executionState: "accepted", queueEntryIds: ["q"])
        // The steer can be known before the queue without the entry, and it
        // outlives the turn it was to join when a Stop parks it.
        for (queue, status, state) in [
            (QueueState(depth: 1, ids: ["q"], texts: ["queued words"]), "active", PendingRow.State.sending),
            (QueueState(depth: 0), "active", .sending), (QueueState(depth: 0), "idle", .nextTurn),
        ] {
            let rows = PendingRows(queue: queue, statusType: status, pending: [steer], projected: [whole])
            #expect(rows.shown.map(\.id) == ["pending:own"])
            let row = try #require(rows.shown.first)
            #expect(row.state == state)
            #expect(row.text == "queued words\n\nown words")
            #expect(row.sentHere)
            #expect(row.attachmentCount == 2)
            #expect(row.attachmentItems.map(\.name) == ["queued.png", "own.png"])
            #expect(row.attachmentItems.map(\.data) == [Data(), own.data])
        }
    }

    /// A message the session names as held did arrive, whatever this phone
    /// knows of its own request. One it names without its content keeps the
    /// words of the phone's copy.
    @Test func aMessageTheSessionHoldsIsNotUncertainOnThePhoneThatSentIt() {
        let own = PendingInput(id: "m", text: "own words", attachmentCount: 0, delivery: .uncertain)
        let alone = PendingRows(queue: nil, statusType: "active", pending: [own])
        #expect(alone.shown.map(\.state) == [.uncertain])
        let held = PendingMutation(clientMutationId: "m", method: "turn/start", executionState: "accepted")
        let rows = PendingRows(queue: nil, statusType: "active", pending: [own], projected: [held])
        #expect(rows.shown.map(\.state) == [.sending])
        #expect(rows.shown.map(\.text) == ["own words"])
    }

    /// An input the session accepted as its `sequence`th.
    private func accepted(
        _ id: String, _ sequence: Int, method: String = "turn/steer", state: String = "accepted"
    ) -> PendingMutation {
        PendingMutation(
            clientMutationId: id, method: method, input: [InputItem(type: "text", text: id)], executionState: state,
            turnId: "turn_m\(sequence)")
    }

    private func own(
        _ id: String, _ delivery: PendingInput.Delivery, kind: PendingInput.Kind = .steer
    ) -> PendingInput {
        PendingInput(id: id, text: id, attachmentCount: 0, delivery: delivery, kind: kind)
    }

    /// The ids sort against the order of acceptance, and this phone wrote its
    /// second message before its first one reached the session.
    @Test(arguments: ["active", "idle"])
    func messagesOfEveryDeviceStandInTheSessionsOrder(status: String) {
        let projected = ["z", "own1", "y", "own2", "a"].enumerated().map { accepted($0.element, $0.offset + 7) }
        let rows = PendingRows(
            queue: nil, statusType: status, pending: [own("own2", .accepted), own("own1", .accepted)],
            projected: projected)
        #expect(rows.shown.map(\.clientMutationId) == ["z", "own1", "y", "own2", "a"])
    }

    /// Only messages the session accepted move, and only ahead of ones it
    /// accepted later.
    @Test func whatTheSessionHasNotAcceptedKeepsItsPlace() {
        let pending = [
            own("uncertain", .uncertain), own("own1", .accepted), own("unsent", .sending), own("own2", .accepted),
        ]
        let rows = PendingRows(
            queue: nil, statusType: "active", pending: pending,
            projected: [accepted("z", 7), accepted("own1", 8), accepted("own2", 9), accepted("a", 10)])
        #expect(rows.shown.map(\.clientMutationId) == ["uncertain", "z", "own1", "unsent", "own2", "a"])
    }

    /// A list in the order of its ids says nothing about the order among the
    /// messages. The running turn still takes the steers before the queue.
    @Test func aListInTheOrderOfItsIdsLeavesTheMessagesInTheirOrder() {
        let rows = PendingRows(
            queue: QueueState(depth: 1, ids: ["q1"]), statusType: "active", pending: [own("m", .accepted)],
            projected: [accepted("a", 9), accepted("m", 8), accepted("z", 7)])
        #expect(rows.shown.map(\.id) == ["pending:m", "pending:a", "pending:z", "queue:q1"])
    }

    /// The running turn takes the steers, so they go ahead of the queue. A
    /// start waits for a turn of its own. At rest nothing passes the queue.
    @Test func whatTheRunningTurnTakesStandsAheadOfTheQueue() {
        let queue = QueueState(depth: 1, ids: ["q1"])
        let pending = [own("unsent", .sending), own("own", .accepted)]
        func order(_ status: String, _ projected: [PendingMutation]) -> [String] {
            PendingRows(queue: queue, statusType: status, pending: pending, projected: projected).shown.map(\.id)
        }
        let waiting = [accepted("start", 3, method: "turn/start"), accepted("z", 7), accepted("own", 8), accepted("a", 9)]
        #expect(
            order("active", waiting)
                == ["pending:z", "pending:own", "pending:a", "queue:q1", "pending:unsent", "pending:start"])
        #expect(
            order("idle", waiting)
                == ["queue:q1", "pending:unsent", "pending:start", "pending:z", "pending:own", "pending:a"])
        // The turn's own message is ahead of the steers it takes.
        let claimed = [
            accepted("start", 3, method: "turn/start", state: "claimed"), accepted("z", 7, state: "claimed"),
            accepted("own", 8),
        ]
        #expect(
            order("active", claimed)
                == ["pending:start", "pending:z", "pending:own", "queue:q1", "pending:unsent"])
    }

    /// The session accepted a steer it does not list yet after those it lists.
    /// A queued message its queue does not show yet is no place to go ahead of.
    @Test func aSteerTheSessionDoesNotListYetStandsBehindTheOnesItLists() {
        let pending = [own("queued", .queued, kind: .queue), own("own", .accepted)]
        func order(_ queue: QueueState?) -> [String] {
            PendingRows(queue: queue, statusType: "active", pending: pending, projected: [accepted("a", 7)]).shown.map(\.id)
        }
        #expect(
            order(QueueState(depth: 1, ids: ["q1"])) == ["pending:a", "pending:own", "queue:q1", "pending:queued"])
        #expect(order(nil) == ["pending:queued", "pending:own", "pending:a"])
    }

    /// The queue's frame can come before the one that names the steer. The
    /// messages it took stay ahead of its own words.
    @Test func aSteerStandsBehindTheMessagesItTookThatLeftTheQueue() {
        var steer = own("own", .accepted, kind: .drain)
        steer.takenEntryIds = ["q1"]
        let first = PendingMutation(
            clientMutationId: "first", method: "turn/queue", input: [InputItem(type: "text", text: "first")],
            executionState: "accepted", queueEntryIds: ["q1"])
        let rows = PendingRows(
            queue: QueueState(depth: 1, ids: ["q2"]), statusType: "active", pending: [steer], projected: [first])
        #expect(rows.shown.map(\.id) == ["pending:first", "pending:own", "queue:q2"])
    }

    private func queued(_ id: String, _ entry: String, state: String = "accepted") -> PendingMutation {
        PendingMutation(
            clientMutationId: id, method: "turn/queue", input: [InputItem(type: "text", text: id)],
            executionState: state, queueEntryIds: [entry])
    }

    /// The queue runs from its front, so a message that left it stands ahead
    /// of the rest from the first frame without it, in every status and
    /// whichever phone sent it.
    @Test(arguments: ["active", "idle"], [true, false])
    func aMessageThatLeftTheQueueStandsAheadOfTheRest(status: String, sentHere: Bool) {
        for state in ["accepted", "claimed", "failureRecording"] {
            let rows = PendingRows(
                queue: QueueState(depth: 1, ids: ["queue_10"]), statusType: status,
                pending: sentHere ? [own("m1", .queued, kind: .queue)] : [],
                projected: [queued("m1", "queue_9", state: state), queued("m2", "queue_10")])
            #expect(rows.shown.map(\.id) == ["pending:m1", "queue:queue_10"], "\(state)")
        }
    }

    /// The session can name a message it has just queued before the queue
    /// with it arrives.
    @Test(arguments: ["active", "idle"], [true, false])
    func aMessageTheQueueDoesNotListYetStandsBehindIt(status: String, sentHere: Bool) {
        let rows = PendingRows(
            queue: QueueState(depth: 1, ids: ["queue_9"]), statusType: status,
            pending: sentHere ? [own("m2", .queued, kind: .queue)] : [],
            projected: [queued("m1", "queue_9"), queued("m2", "queue_10")])
        #expect(rows.shown.map(\.id) == ["queue:queue_9", "pending:m2"])
    }

    /// Nothing that waits with a held queue goes ahead of it.
    @Test func aHeldQueueKeepsItsPlaceAheadOfWhatWaitsBehindIt() {
        let rows = PendingRows(
            queue: QueueState(depth: 2, ids: ["queue_1", "queue_2"]), statusType: "idle", pending: [],
            projected: [
                queued("m1", "queue_1"), queued("m2", "queue_2"), accepted("start", 3, method: "turn/start"), accepted("steer", 4),
            ],
            startsBehindParked: ["start"])
        #expect(rows.shown.map(\.id) == ["queue:queue_1", "queue:queue_2", "pending:start", "pending:steer"])
        #expect(rows.shown.map(\.state) == [.held, .held, .nextTurn, .nextTurn])
    }

    @Test func aControlHasNoRow() {
        let stop = PendingMutation(clientMutationId: "stop", method: "turn/interrupt", executionState: "interruptRequested")
        #expect(PendingRows(queue: nil, statusType: "active", pending: [], projected: [stop]).shown.isEmpty)
    }

    @Test func onlyThisPhonesMessagesAreItsOwn() {
        let own = PendingInput(id: "mine", text: "a", attachmentCount: 0, delivery: .accepted, kind: .steer)
        let other = PendingMutation(
            clientMutationId: "theirs", method: "turn/steer", input: [InputItem(type: "text", text: "b")],
            executionState: "accepted")
        let rows = PendingRows(queue: nil, statusType: "active", pending: [own], projected: [other])
        #expect(rows.shown.map(\.sentHere) == [true, false])
    }

    @Test func aRestingSessionsQueueIsHeld() {
        let rows = PendingRows(queue: QueueState(depth: 1, ids: ["q1"]), statusType: "idle", pending: [])
        #expect(rows.shown.map(\.state) == [.held])
        let running = PendingRows(queue: QueueState(depth: 1, ids: ["q1"]), statusType: "active", pending: [])
        #expect(running.shown.map(\.state) == [.queued])
    }

    /// No turn runs that a stopped session's queue could wait for: it goes
    /// with the next one, as whatever else the session holds.
    @Test(arguments: ["ended", "closed", "notLoaded"])
    func aStoppedSessionsQueueGoesWithTheNextTurn(_ status: String) {
        let rows = PendingRows(
            queue: QueueState(depth: 5, ids: ["a", "b", "c", "d", "e"]), statusType: status,
            pending: [
                PendingInput(id: "queued", text: "x", attachmentCount: 0, delivery: .queued, kind: .queue),
                PendingInput(id: "uncertain", text: "y", attachmentCount: 0, delivery: .uncertain),
            ])
        #expect(rows.shown.map(\.id) == ["queue:a", "queue:b", "queue:c", "pending:uncertain"])
        #expect(rows.shown.map(\.state) == [.nextTurn, .nextTurn, .nextTurn, .uncertain])
        #expect(rows.moreQueued == 3)
        // The dock has no card for them, so it does not count the rest either.
        #expect(rows.inDock.map(\.id) == ["pending:uncertain"])
        #expect(rows.moreInDock == 0)
        let transcript = rows.inTranscript(dockShowsWaiting: true)
        #expect(transcript.shown.map(\.id) == ["queue:a", "queue:b", "queue:c"])
        #expect(transcript.moreQueued == 3)
    }

    @Test func threeQueuedShowAndTheRestAreCounted() {
        let queue = QueueState(depth: 5, ids: ["a", "b", "c", "d", "e"])
        let rows = PendingRows(
            queue: queue, statusType: "active",
            pending: [PendingInput(id: "m", text: "x", attachmentCount: 0, delivery: .sending)])
        #expect(rows.shown.map(\.id) == ["queue:a", "queue:b", "queue:c", "pending:m"])
        #expect(rows.moreQueued == 2)
    }

    @Test func aLongQueueShowsThreeAndCountsTheRest() {
        let ids = (0..<500).map { "q\($0)" }
        let rows = PendingRows(queue: QueueState(depth: 500, ids: ids), statusType: "active", pending: [])
        #expect(rows.shown.map(\.id) == ["queue:q0", "queue:q1", "queue:q2"])
        #expect(rows.moreQueued == 497)
    }

    @Test func aDepthPastTheListedEntriesIsCountedWithoutARowEach() {
        let rows = PendingRows(
            queue: QueueState(depth: .max, ids: ["a"]), statusType: "active",
            pending: [PendingInput(id: "m", text: "x", attachmentCount: 0, delivery: .queued)])
        #expect(rows.shown.map(\.id) == ["queue:a", "queue:index-1", "queue:index-2"])
        // Every entry the depth counts, clamped to the wire bound, and the
        // local queued message, less the ones shown.
        #expect(rows.moreQueued == maxWireCount + 1 - shownQueuedLimit)
    }

    @Test func anAttachmentCountPastTheWireBoundIsMissing() {
        let rows = PendingRows(
            queue: QueueState(depth: 2, ids: ["a", "b"], imageCounts: [.max, .min], fileCounts: [1, 2]), statusType: "active",
            pending: [])
        #expect(rows.shown.map(\.attachmentCount) == [1, 2])
    }

    /// Every message that waits is drawn by the dock or by the transcript,
    /// never both and never neither.
    @Test(arguments: [true, false]) func aWaitingMessageIsInOnePlace(dockShowsWaiting: Bool) {
        let inputs = [
            PendingInput(id: "sending", text: "a", attachmentCount: 0, delivery: .sending),
            PendingInput(id: "queued", text: "b", attachmentCount: 0, delivery: .queued, kind: .queue),
            PendingInput(id: "uncertain", text: "c", attachmentCount: 0, delivery: .uncertain),
            PendingInput(id: "steer", text: "d", attachmentCount: 0, delivery: .accepted, kind: .steer),
        ]
        // A resting session holds its queue, and its steers for a turn.
        for status in ["active", "idle"] {
            let rows = PendingRows(
                queue: QueueState(depth: 5, ids: ["a", "b", "c", "d", "e"]), statusType: status, pending: inputs)
            let transcript = rows.inTranscript(dockShowsWaiting: dockShowsWaiting)
            let dock = dockShowsWaiting ? rows.inDock : []
            #expect((dock + transcript.shown).map(\.id).sorted() == rows.shown.map(\.id).sorted())
            // The count of those without a card is told in one place too.
            #expect(transcript.moreQueued + (dockShowsWaiting ? rows.moreInDock : 0) == rows.moreQueued)
            #expect(transcript.moreQueued == (dockShowsWaiting ? 0 : rows.moreQueued))
            if dockShowsWaiting {
                #expect(transcript.shown.map(\.state) == [.sending, status == "active" ? .sending : .nextTurn])
            }
        }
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
