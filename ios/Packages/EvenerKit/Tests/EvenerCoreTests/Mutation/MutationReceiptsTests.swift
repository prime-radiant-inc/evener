import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Testing
@testable import EvenerCore

// The dispatcher's error table (dispatcher.ts #attempt), the receipt rules
// (dispatcher.ts mutationReceipt, conversation.ts decodeMutationResult), and
// the identity feeds (settledIdentities.test.ts, collectAuthoritativeMutationIds).

struct MutationFailureTableTests {
    @Test func anAutomaticNotAcceptedIsATransientRefusal() {
        let error = mutationError("m1", outcome: .notAccepted, retry: .automatic)
        #expect(MutationFailureDisposition.classify(error, wireId: "m1") == .transientRefusal)
    }

    @Test func anyOtherNotAcceptedIsRefusedWithTheHubsReason() {
        let error = mutationError("m1", outcome: .notAccepted, retry: .noneValue, message: " turn is not active ")
        #expect(MutationFailureDisposition.classify(error, wireId: "m1") == .recover(.rejected, reason: "turn is not active"))
    }

    @Test func aRefusalWithoutAMessageKeepsItsCategoryThenItsOutcome() {
        let categorized = WireCallError(
            code: -32000,
            message: "",
            data: try? JSONValue(encoding: ErrorData(
                evenerErrorInfo: .conflict, clientMutationId: "m1", mutationOutcome: .notAccepted
            ))
        )
        #expect(MutationFailureDisposition.classify(categorized, wireId: "m1") == .recover(.rejected, reason: ErrorInfo.conflict.rawValue))
        let bare = mutationError("m1", outcome: .notAccepted, message: "")
        #expect(MutationFailureDisposition.classify(bare, wireId: "m1") == .recover(.rejected, reason: MutationOutcome.notAccepted.rawValue))
    }

    @Test func aDeletedTargetOrphansTheMessage() {
        let error = mutationError("m1", outcome: .targetDeleted)
        #expect(MutationFailureDisposition.classify(error, wireId: "m1") == .recover(.orphaned, reason: nil))
    }

    @Test func aBlockedUnknownOutcomeParksTheMessage() {
        let error = mutationError("m1", outcome: .unknown, retry: .blocked)
        #expect(MutationFailureDisposition.classify(error, wireId: "m1") == .blockUnknown)
    }

    @Test func anAutomaticallyRetryableUnknownOutcomeKeepsTheMessageSubmitting() {
        let error = mutationError("m1", outcome: .unknown, retry: .automatic)
        #expect(MutationFailureDisposition.classify(error, wireId: "m1") == .keepAndStop)
    }

    @Test func aRefusalNamingAnotherMutationIsNotThisMessagesToJudge() {
        let error = mutationError("m2", outcome: .notAccepted)
        #expect(MutationFailureDisposition.classify(error, wireId: "m1") == .keepAndStop)
        let invalid = mutationError("m2", outcome: .notAccepted, code: JSONRPCCode.invalidParams)
        #expect(MutationFailureDisposition.classify(invalid, wireId: "m1") == .keepAndStop)
    }

    @Test(arguments: [JSONRPCCode.invalidParams, JSONRPCCode.invalidRequest])
    func aShapeRefusalNamingNoMutationIsFinal(code: Int) {
        let error = WireCallError(code: code, message: "bad input", data: nil)
        #expect(MutationFailureDisposition.classify(error, wireId: "m1") == .recover(.rejected, reason: "bad input"))
    }

    @Test(arguments: [
        HubConnectionError.timedOut, .connectionLost, .notConnected,
    ])
    func noAnswerKeepsTheMessageForTheSameIdLater(_ error: HubConnectionError) {
        #expect(MutationFailureDisposition.classify(error, wireId: "m1") == .keepAndStop)
    }

    @Test func anInternalErrorNamingNoMutationKeepsTheMessage() {
        let error = WireCallError(code: -32603, message: "boom", data: nil)
        #expect(MutationFailureDisposition.classify(error, wireId: "m1") == .keepAndStop)
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct MutationDispatchOutcomeTests {
    let connection = FakeHubConnection()

    private func runtime() throws -> MutationRuntime {
        connection.on(.evenerThreadHistoryRead) { _ in historyRead() }
        return MutationRuntime(
            store: MutationOutboxStore(persistence: InMemoryPersistence(), key: "hub", now: { Date() }),
            connection: connection,
            clock: ManualClock()
        )
    }

    private func send(_ runtime: MutationRuntime, _ text: String) throws -> MutationRecord {
        try runtime.submit(
            .send,
            to: testTarget,
            input: [InputItem(type: InputItemTypeValue.text, text: text)],
            barrier: runtime.stopBarrier(for: testTarget.ref)
        )
    }

    @Test func aRefusedMessageMovesToRecoveryAndTheNextOneGoes() async throws {
        let runtime = try runtime()
        var first = true
        connection.handlers["turn/start"] = { params in
            let id = try params.decode(TurnStartParams.self).clientMutationId
            if first {
                first = false
                throw mutationError(id, outcome: .notAccepted, message: "turn is already active")
            }
            return try JSONValue(encoding: TurnStartResponse(receipt: receipt(id)))
        }
        let refused = try send(runtime, "one")
        let next = try send(runtime, "two")
        #expect(await settled { runtime.store.accepted(next.clientMutationId) != nil })
        #expect(runtime.refused(for: testTarget.ref).map(\.clientMutationId) == [refused.clientMutationId])
        #expect(runtime.store.recovery(refused.clientMutationId)?.recoveryReason == "turn is already active")
    }

    @Test func onlyAJournaledRejectionLeavesARefusedMessagesDeliveryCertain() async throws {
        let runtime = try runtime()
        connection.handlers["turn/start"] = { params in
            let start = try params.decode(TurnStartParams.self)
            let text = start.input.first?.text ?? ""
            switch text {
            case "journaled":
                throw mutationError(start.clientMutationId, outcome: .notAccepted, cause: "journaledRejection")
            case "unstamped":
                throw mutationError(start.clientMutationId, outcome: .notAccepted)
            case "shape":
                throw WireCallError(code: JSONRPCCode.invalidParams, message: "bad", data: nil)
            default:
                throw mutationError(start.clientMutationId, outcome: .targetDeleted)
            }
        }
        let journaled = try send(runtime, "journaled")
        let unstamped = try send(runtime, "unstamped")
        let shape = try send(runtime, "shape")
        let orphaned = try send(runtime, "gone")
        #expect(await settled { runtime.refused(for: testTarget.ref).count == 4 })
        func uncertain(_ record: MutationRecord) -> Bool? {
            runtime.store.recovery(record.clientMutationId)?.deliveryUncertain
        }
        #expect(uncertain(journaled) == false)
        #expect(uncertain(unstamped) == true)
        #expect(uncertain(shape) == true)
        #expect(uncertain(orphaned) == false)
    }

    @Test func aTransientRefusalRollsTheAttemptBackAndWaitsForTheScan() async throws {
        let runtime = try runtime()
        var refuse = true
        connection.handlers["turn/start"] = { params in
            let id = try params.decode(TurnStartParams.self).clientMutationId
            if refuse {
                refuse = false
                throw mutationError(id, outcome: .notAccepted, retry: .automatic)
            }
            return try JSONValue(encoding: TurnStartResponse(receipt: receipt(id)))
        }
        let record = try send(runtime, "busy")
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        #expect(await settled { runtime.store.outbox(record.clientMutationId)?.attempted == false })
        #expect(runtime.store.outbox(record.clientMutationId)?.state == .submitting)
        await runtime.scan()
        #expect(try connection.params(of: .turnStart).map(\.clientMutationId) == [record.clientMutationId, record.clientMutationId])
    }

    @Test func aReceiptForAnotherIdOrNotAppliedLeavesTheMessageSubmitting() async throws {
        let runtime = try runtime()
        connection.on(.turnStart) { _ in TurnStartResponse(receipt: receipt("someone-else")) }
        let record = try send(runtime, "hello")
        #expect(await settled { connection.calls(to: .turnStart).count == 1 })
        #expect(await settled { runtime.store.outbox(record.clientMutationId)?.attempted == true })
        #expect(runtime.store.outbox(record.clientMutationId)?.state == .submitting)

        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId, disposition: MutationDisposition(rawValue: "rejected"))) }
        await runtime.scan()
        #expect(runtime.store.outbox(record.clientMutationId)?.state == .submitting)
    }

    @Test func aReplayedReceiptSettlesLikeAnAppliedOne() async throws {
        let runtime = try runtime()
        connection.on(.turnStart) { TurnStartResponse(receipt: receipt($0.clientMutationId, disposition: .replayed)) }
        let record = try send(runtime, "hello")
        #expect(await settled { runtime.store.accepted(record.clientMutationId) != nil })
    }

    @Test func aMalformedConsumedListSettlesNothing() async throws {
        let runtime = try runtime()
        connection.on(.turnQueue) { TurnQueueResponse(receipt: receipt($0.clientMutationId, queueEntryIds: ["q"])) }
        let queued = try runtime.submit(
            .queue, to: testTarget, input: [InputItem(type: InputItemTypeValue.text, text: "q")],
            barrier: runtime.stopBarrier(for: testTarget.ref)
        )
        #expect(await settled { runtime.store.accepted(queued.clientMutationId) != nil })
        connection.on(.turnDrainAsSteer) {
            TurnDrainAsSteerResponse(receipt: receipt($0.clientMutationId, consumed: [queued.clientMutationId, " "]))
        }
        try runtime.submit(.drain(expectedQueueRevision: 1), to: testTarget, input: [], barrier: runtime.stopBarrier(for: testTarget.ref))
        #expect(await settled { connection.calls(to: .turnDrainAsSteer).count == 1 })
        #expect(runtime.store.accepted(queued.clientMutationId) != nil)
    }
}

struct MutationReceiptRuleTests {
    private func valid(_ kind: ReceiptKind) -> MutationReceipt {
        var value = receipt(
            "m1",
            projection: kind.expectedProjection,
            queueEntryIds: kind.requiresQueueEntryIds ? ["q1"] : []
        )
        value.instanceId = "instance-1"
        return value
    }

    @Test(arguments: [ReceiptKind.send, .queue, .cancel, .interrupt])
    func aWellFormedReceiptPasses(_ kind: ReceiptKind) throws {
        try validateReceipt(valid(kind), kind: kind, clientMutationId: "m1", expectedInstanceId: "instance-1")
    }

    @Test func eachRuleRejectsItsOwnViolation() {
        func check(_ kind: ReceiptKind, _ change: (inout MutationReceipt) -> Void) -> ReceiptRejection? {
            var value = valid(kind)
            change(&value)
            do {
                try validateReceipt(value, kind: kind, clientMutationId: "m1", expectedInstanceId: "instance-1")
                return nil
            } catch {
                return error
            }
        }
        #expect(check(.send) { $0.clientMutationId = "m2" } == .correlationMismatch)
        #expect(check(.send) { $0.disposition = MutationDisposition(rawValue: "") } == .notApplied)
        #expect(check(.send) { $0.projectionState = .reflected } == .wrongProjection)
        #expect(check(.cancel) { $0.projectionState = .pending } == .wrongProjection)
        #expect(check(.interrupt) { $0.projectionState = .pending } == .wrongProjection)
        #expect(check(.queue) { $0.threadId = " " } == .missingThreadId)
        #expect(check(.send) { $0.turnId = "" } == .missingTurnId)
        #expect(check(.interrupt) { $0.turnId = "" } == .missingTurnId)
        #expect(check(.queue) { $0.queueEntryIds = [] } == .invalidQueueEntryIds)
        #expect(check(.cancel) { $0.queueEntryIds = ["q1", ""] } == .invalidQueueEntryIds)
        #expect(check(.send) { $0.instanceId = "instance-2" } == .instanceMismatch)
        #expect(check(.send) { $0.instanceId = "" } == nil)
        #expect(check(.queue) { $0.turnId = "" } == nil)
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct CancelQueuedTests {
    @Test func cancelsOneQueuedEntryWhenItsReceiptProvesExactlyThatEntryLeft() async throws {
        let connection = FakeHubConnection()
        let runtime = MutationRuntime(
            store: MutationOutboxStore(persistence: InMemoryPersistence(), key: "hub", now: { Date() }),
            connection: connection,
            clock: ManualClock()
        )
        func answer(removing entries: [String]) {
            connection.on(.turnCancelQueued) { params in
                var value = receipt(params.clientMutationId, projection: .removed, queueEntryIds: entries)
                value.instanceId = "instance-1"
                return TurnCancelQueuedResponse(removedText: "gone", receipt: value)
            }
        }
        answer(removing: ["entry-2"])
        try await runtime.cancelQueued(index: 1, entryId: "entry-2", on: testTarget)
        let sent = try #require(try connection.params(of: .turnCancelQueued).first)
        #expect(sent.index == 1)
        #expect(sent.expectedEntryId == "entry-2")
        #expect(sent.expectedInstanceId == "instance-1")
        #expect(!sent.clientMutationId.isEmpty)

        answer(removing: ["entry-3"])
        await #expect(throws: ReceiptRejection.self) {
            try await runtime.cancelQueued(index: 1, entryId: "entry-2", on: testTarget)
        }
    }
}

struct MutationIdentityFeedTests {
    @Test func aHistoryFrameSettlesEveryRecordedItemsId() {
        var params = HistoryUpdatedParams()
        params.items = ["cmid-1", "", "cmid-2"].map { id in
            var item = ThreadItem()
            item.clientMutationId = id
            return item
        }
        #expect(settledMutationIds(params) == ["cmid-1", "cmid-2"])
    }

    @Test func aQueueFrameSettlesTheIdsStillQueuedAndTheOnesItConsumed() {
        let params = ThreadQueueChangedParams(
            queue: QueueState(revision: 4, clientMutationIds: ["cmid-queued"]),
            consumedClientMutationIds: ["cmid-drained"]
        )
        #expect(settledMutationIds(params) == ["cmid-queued", "cmid-drained"])
    }

    @Test func aMalformedConsumedListSettlesNothingFromIt() {
        let params = ThreadQueueChangedParams(queue: QueueState(revision: 4), consumedClientMutationIds: ["ok", ""])
        #expect(settledMutationIds(params).isEmpty)
    }

    @Test func anAuthoritativeReadNamesPendingQueuedRecordedAndChangedIds() {
        var read = historyRead(queued: ["queued"], pending: ["pending"], recorded: ["recorded"])
        var changes = HistoryChanges()
        var changed = ThreadItem()
        changed.clientMutationId = "changed"
        changes.items = [changed]
        var turn = Turn()
        var inTurn = ThreadItem()
        inTurn.clientMutationId = "changed-turn"
        turn.items = [inTurn]
        changes.turns = [turn]
        read.changes = changes
        #expect(authoritativeMutationIds(thread: read.thread, changes: read.changes) == ["queued", "pending", "recorded", "changed", "changed-turn"])
    }

    @Test func theRecordedWireFixturesYieldTheIdsTheirItemsCarry() throws {
        for recording in try RecordedThread.all() {
            let ids = authoritativeMutationIds(thread: recording.hydrate.thread, changes: recording.hydrate.changes)
            let expected = Set(recording.hydrate.thread.turns.flatMap(\.items).map(\.clientMutationId).filter { !$0.isEmpty })
                .union(recording.hydrate.thread.evener.queue.clientMutationIds)
                .union(recording.hydrate.thread.evener.pendingMutations.map(\.clientMutationId))
            #expect(ids.isSuperset(of: expected), "\(recording.name)")
        }
    }
}

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct MutationRuntimeHubSessionTests {
    @Test func aSendWrittenOfflineGoesOutAfterTheSessionsFirstReadyRead() async throws {
        let hub = ScriptedHub(autoReply: { sent in
            guard let frame = SentFrame(sent), let id = frame.id, let method = frame.method else { return [] }
            switch method {
            case WireMethod<InitializeParams, InitializeResponse>.initialize.name:
                return [#"{"id":\#(id),"result":\#(initializeAnswer())}"#]
            case WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead.name:
                let body = String(decoding: try! JSONEncoder().encode(historyRead()), as: UTF8.self)
                return [#"{"id":\#(id),"result":\#(body)}"#]
            case WireMethod<TurnStartParams, TurnStartResponse>.turnStart.name:
                guard let params = try? frame.params(as: TurnStartParams.self) else { return [] }
                let body = String(decoding: try! JSONEncoder().encode(TurnStartResponse(turn: Turn(id: "t"), receipt: receipt(params.clientMutationId))), as: UTF8.self)
                return [#"{"id":\#(id),"result":\#(body)}"#]
            default:
                return []
            }
        })
        let clock = ManualClock()
        let session = try HubSession(
            hub: savedHub(),
            client: ClientInfo(name: "evener-ios", version: "0.1.0"),
            dial: hub.dialer,
            http: RecordingHTTPClient(),
            clock: clock
        )
        let runtime = MutationRuntime(
            store: MutationOutboxStore(persistence: InMemoryPersistence(), key: "hub", now: { clock.wallTime() }),
            connection: session,
            clock: clock
        )
        let record = try runtime.submit(
            .send,
            to: testTarget,
            input: [InputItem(type: InputItemTypeValue.text, text: "hello")],
            barrier: runtime.stopBarrier(for: testTarget.ref)
        )
        runtime.start()
        await session.start()
        await eventually { runtime.store.accepted(record.clientMutationId) != nil }
        let socket = try #require(hub.acceptedConnections.first)
        let starts = socket.sentFrames.compactMap(SentFrame.init).filter { $0.method == "turn/start" }
        #expect(try starts.map { try $0.params(as: TurnStartParams.self).clientMutationId } == [record.clientMutationId])
        runtime.close()
        await session.close()
    }
}
