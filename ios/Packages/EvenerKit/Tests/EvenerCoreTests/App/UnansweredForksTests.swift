import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

private func message(_ turn: String, _ entry: UInt) -> ThreadItem {
    Kit.item(turn, entry) { $0.type = "userMessage" }
}

private func steer(_ turn: String, _ entry: UInt) -> ThreadItem {
    Kit.item(turn, entry) {
        $0.type = "steering"
        $0.source = "user"
    }
}

@Suite(.timeLimit(.minutes(1)))
@MainActor
struct UnansweredForksTests {
    private static let parent = "local:parent"

    /// A hub with one session open, whose forks each test answers.
    private func open(
        _ turns: [Turn] = [], features: String = #"{"threadForkIdempotency":true}"#
    ) async throws -> (BoardHarness, HubScope) {
        var history = Kit.read(turns)
        history.thread.evener.ref = Self.parent
        history.thread.evener.capabilities.forkFromTurn = true
        let wire = try BoardHarness(results: [
            "evener/thread/history/read": String(decoding: try JSONEncoder().encode(history), as: UTF8.self),
            "thread/unsubscribe": "{}",
        ], features: features)
        let storage = InMemoryPersistence()
        let hub = try HubScope(hub: savedHub(), isDemo: false, session: wire.session, persistence: storage,
                               settings: AppSettings(persistence: storage), conversationCache: ConversationCache(persistence: storage))
        hub.board.start()
        try await wire.connect()
        return (wire, hub)
    }

    /// Presses Fork in a visit of its own and returns the request it sends.
    private func fork(_ item: String?, on wire: BoardHarness, _ hub: HubScope,
                      answer: (SentFrame?) async -> Void) async throws -> ThreadForkParams {
        let handle = hub.open(Self.parent)
        defer { handle.release() }
        try await settled("the session can be forked") {
            handle.scope.thread.model?.capabilities.forkFromTurn == true && wire.session.isConnected
        }
        let answered = Task { try? await handle.scope.fork(sourceItemKey: item) }
        let frame = await wire.next("thread/fork")
        await answer(frame)
        _ = await answered.value
        return try #require(frame).params(as: ThreadForkParams.self)
    }

    private func response() -> ThreadForkResponse {
        var thread = Kit.read([]).thread
        thread.evener.ref = "local:child"
        return ThreadForkResponse(thread: thread, originalInput: "")
    }

    @Test(arguments: [nil, "item-1"])
    func aLostAnswerIsAskedForAgainUnderTheSameID(item: String?) async throws {
        let (wire, hub) = try await open()
        let first = try await fork(item, on: wire, hub) { _ in await wire.drop() }
        #expect(!first.clientMutationId.isEmpty)
        try await wire.connect()
        let again = try await fork(item, on: wire, hub) { wire.reply($0, response()) }
        #expect(again == first)
        // The answer is in, so the next press asks for a new fork.
        let another = try await fork(item, on: wire, hub) { wire.reply($0, response()) }
        #expect(!another.clientMutationId.isEmpty)
        #expect(another.clientMutationId != first.clientMutationId)
        await wire.close()
    }

    @Test func eachMessageKeepsItsOwnID() async throws {
        let (wire, hub) = try await open()
        let first = try await fork("item-1", on: wire, hub) { wire.fail($0) }
        let other = try await fork("item-2", on: wire, hub) { wire.fail($0) }
        let again = try await fork("item-1", on: wire, hub) { wire.fail($0) }
        #expect(other.clientMutationId != first.clientMutationId)
        #expect(again == first)
        await wire.close()
    }

    @Test(arguments: [
        (ErrorData(evenerErrorInfo: .conflict, mutationOutcome: .notAccepted), false),
        (ErrorData(mutationOutcome: .targetDeleted), false),
        (ErrorData(mutationOutcome: .unknown, retryDisposition: .automatic), true),
        (ErrorData(evenerErrorInfo: .connectionBackpressure, mutationOutcome: .notAccepted), true),
    ])
    func onlyARefusalForGoodFreesTheID(data: ErrorData, keeps: Bool) async throws {
        let (wire, hub) = try await open()
        let first = try await fork(nil, on: wire, hub) { wire.fail($0, data: data) }
        let again = try await fork(nil, on: wire, hub) { wire.reply($0, response()) }
        #expect((again.clientMutationId == first.clientMutationId) == keeps)
        await wire.close()
    }

    /// Asks for an aside of a parent the phone holds `turns` of, gets no
    /// answer and returns the request it sent.
    private func aside(_ forks: UnansweredForks, holding turns: [Turn], on wire: BoardHarness) async throws -> ThreadForkParams {
        try await settled("the hub's features are known") { wire.session.isConnected }
        let asked = Task {
            try? await forks.send(
                ThreadForkParams(ref: Self.parent, aside: true), from: Kit.hydrate(turns).model, over: wire.session)
        }
        let frame = await wire.next("thread/fork")
        wire.fail(frame)
        _ = await asked.value
        return try #require(frame).params(as: ThreadForkParams.self)
    }

    private static let asked = [Kit.turn("t1", 2, [message("t1", 0), Kit.item("t1", 1)])]

    /// A reread holds only the latest items: here some that reach back to the
    /// last ones known, and some from far into the same turn.
    @Test(arguments: [
        [Kit.turn("t1", 3, [message("t1", 0), Kit.item("t1", 1), Kit.item("t1", 2)])],
        [Kit.turn("t1", 3, [Kit.item("t1", 1), Kit.item("t1", 2)])],
        [Kit.turn("t1", 90, [Kit.item("t1", 89)])],
    ])
    func anAsideKeepsItsIDWhileTheAgentWorksOn(held: [Turn]) async throws {
        let (wire, _) = try await open()
        let forks = UnansweredForks()
        let first = try await aside(forks, holding: Self.asked, on: wire)
        #expect(!first.clientMutationId.isEmpty)
        #expect(try await aside(forks, holding: held, on: wire) == first)
        await wire.close()
    }

    @Test(arguments: [
        [Kit.turn("t1", 2, [message("t1", 0), Kit.item("t1", 1)]), Kit.turn("t2", 3, [message("t2", 2)])],
        [Kit.turn("t1", 3, [message("t1", 0), Kit.item("t1", 1), steer("t1", 2)])],
        [Kit.turn("t9", 90, [Kit.item("t9", 89)])],
    ])
    func anAsideAskedAfterAnotherMessageHasItsOwnID(held: [Turn]) async throws {
        let (wire, _) = try await open()
        let forks = UnansweredForks()
        let first = try await aside(forks, holding: Self.asked, on: wire)
        let second = try await aside(forks, holding: held, on: wire)
        #expect(second.clientMutationId != first.clientMutationId)
        #expect(try await aside(forks, holding: held, on: wire) == second)
        await wire.close()
    }

    @Test(arguments: [nil, "item-1"])
    func onlyAnAsideDependsOnWhereTheOpenSessionStands(item: String?) async throws {
        let (wire, hub) = try await open(Self.asked)
        let handle = hub.open(Self.parent)
        defer { handle.release() }
        let first = try await fork(item, on: wire, hub) { wire.fail($0) }
        wire.notify(.historyUpdated, HistoryUpdatedParams(
            threadId: Kit.threadId, ref: Self.parent, bootGeneration: "1", snapshot: SnapshotIdentity(incarnation: "inc_a", length: 200),
            turns: [Kit.turn("t2", 3, status: "inProgress")], items: [message("t2", 2)]))
        try await settled("the new message is held") {
            handle.scope.thread.model?.turns.contains { $0.id == "t2" } == true
        }
        let again = try await fork(item, on: wire, hub) { wire.fail($0) }
        #expect((again.clientMutationId == first.clientMutationId) == (item != nil))
        await wire.close()
    }

    @Test func aHubWithoutTheFeatureGetsNoID() async throws {
        let (wire, hub) = try await open(features: "{}")
        let sent = try await fork(nil, on: wire, hub) { wire.reply($0, response()) }
        #expect(sent == ThreadForkParams(ref: Self.parent, aside: true))
        await wire.close()
    }
}
