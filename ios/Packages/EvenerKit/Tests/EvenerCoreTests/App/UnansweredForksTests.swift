import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

@Suite(.timeLimit(.minutes(1)))
@MainActor
struct UnansweredForksTests {
    private static let parent = "local:parent"

    /// A hub with one session open, whose forks each test answers.
    private func open(features: String = #"{"threadForkIdempotency":true}"#) async throws -> (BoardHarness, HubScope) {
        var history = Kit.read([])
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

    @Test func aHubWithoutTheFeatureGetsNoID() async throws {
        let (wire, hub) = try await open(features: "{}")
        let sent = try await fork(nil, on: wire, hub) { wire.reply($0, response()) }
        #expect(sent == ThreadForkParams(ref: Self.parent, aside: true))
        await wire.close()
    }
}
