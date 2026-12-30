import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// Replays the reference client's four recorded threads
/// (appwire-client/typescript/fixtures/*.jsonl) from their hydrate line through
/// every notification, as reducer.test.ts does, and compares a projection of
/// the final state with what __snapshots__/reducer.test.ts.snap records for
/// the TypeScript reducer. Frame i arrives at 1000 + i ms.
struct ThreadFixtureReplayTests {
    /// Decodes a recorded notification's params.
    private struct RecordedParams: NotificationParams {
        let method: String
        let value: JSONValue

        func params<P>(as notification: WireNotification<P>) throws -> P? {
            guard notification.name == method else { return nil }
            return try value.decode(P.self)
        }
    }

    private func replay(_ name: String) throws -> ThreadSyncState {
        let recorded = try RecordedThread.named(name)
        let hydrate = try JSONValue(encoding: recorded.hydrate).decode(ThreadHistoryReadResponse.self)
        var state = ThreadSyncState(hydrating: hydrate, ref: recorded.ref, now: Kit.instant(1000))
        for (index, frame) in recorded.notifications.enumerated() {
            let notification = try #require(
                ThreadNotification(method: frame.method, params: RecordedParams(method: frame.method, value: frame.params)))
            if case .other = notification {
                Issue.record("\(name) line \(index + 2): \(frame.method) did not decode")
            }
            state.apply(notification, now: Kit.instant(1000 + index))
        }
        return state
    }

    private struct ItemFacts: Equatable {
        let id: String
        let type: String
        let text: String
        var version: UInt? = nil
    }

    private func facts(_ turn: TurnModel) -> [ItemFacts] {
        turn.items.map { ItemFacts(id: $0.id, type: $0.type, text: $0.text, version: $0.version) }
    }

    private let fullCapabilities = ThreadCapabilities(
        send: true, steer: true, interrupt: true, compact: true, clear: true, forkFromTurn: true, shutdown: true,
        changeModel: true, queue: true, goal: true, rename: true
    )

    @Test func basicTurn() throws {
        let state = try replay("basic-turn")
        let model = state.model
        #expect(model.turns.map(\.id) == ["turn_1000", "turn_1001"])
        #expect(model.turns.map(\.status) == ["completed", "completed"])
        #expect(model.turns.map(\.version) == [2, 3])
        #expect(
            facts(model.turns[0]) == [
                ItemFacts(
                    id: "apptranscript-item-v2:turn_1000:0:0", type: "userMessage", text: "What files handle auth?",
                    version: 1),
                ItemFacts(
                    id: "apptranscript-item-v2:turn_1000:1:0", type: "agentMessage",
                    text: "auth/auth.go and identifier/ handle authentication.", version: 2),
            ])
        #expect(
            facts(model.turns[1]) == [
                ItemFacts(
                    id: "apptranscript-item-v2:turn_1001:2:0", type: "agentMessage", text: "Hello, world!", version: 3)
            ])
        let recorded = model.turns[1].items[0]
        #expect(recorded.roundId == "r1")
        #expect(recorded.startedAt == Kit.instant(20100))
        #expect(recorded.completedAt == Kit.instant(21000))
        #expect(model.turns[1].startedAt == Kit.instant(20000))
        #expect(model.turns[1].completedAt == Kit.instant(21000))
        #expect(model.turns[1].durationMs == 1000)
        // Recorded history is what is shown: the stream was retired.
        #expect(model.history?.turns == model.turns)
        #expect(model.overlay == [:])
        #expect(state.overlay?.keys == [])
        let history = try #require(model.history)
        #expect(history.bootGeneration == "1")
        #expect(history.epoch == 0)
        #expect(history.incarnation == "inc_a")
        #expect(history.length == 3)
        #expect(history.readLength == 2)
        #expect(history.appliedGeneration == 1)
        #expect(history.issuedGeneration == 1)
        #expect(history.invalidatedAtGeneration == nil)
        #expect(model.status == ThreadStatus(type: "idle"))
        #expect(model.queue == QueueState())
        #expect(model.capabilities == fullCapabilities)
        #expect(model.capabilitySource == .read)
        #expect(model.runningTurnId == nil)
        #expect(model.activeTurnId == nil)
        #expect(model.name == "Auth files")
        #expect(model.model == "anthropic/claude-sonnet-4-5")
        #expect(model.modelProvider == "anthropic/claude-sonnet-4-5")
        #expect(model.imageSessionId == "sess_1001")
        #expect(model.olderCursor == nil)
        #expect(model.olderFrontier == .none)
        #expect(model.lastFrameAt == Kit.instant(1005))
        #expect(model.jobsUpdatedAt == nil)
        #expect(model.createdAt == Date(timeIntervalSince1970: 1000))
        #expect(model.updatedAt == Date(timeIntervalSince1970: 12000))
    }

    @Test func basicTurnStreamsBeforeHistoryRecordsIt() throws {
        let recorded = try RecordedThread.named("basic-turn")
        let hydrate = try JSONValue(encoding: recorded.hydrate).decode(ThreadHistoryReadResponse.self)
        var state = ThreadSyncState(hydrating: hydrate, ref: recorded.ref, now: Kit.instant(1000))
        for (index, frame) in recorded.notifications.prefix(4).enumerated() {
            let notification = try #require(
                ThreadNotification(method: frame.method, params: RecordedParams(method: frame.method, value: frame.params)))
            state.apply(notification, now: Kit.instant(1000 + index))
        }
        // The stream shows as a placeholder turn the overlay opened, its text
        // accumulated from the deltas.
        #expect(state.shown == [
            Shown("turn_1000", ["apptranscript-item-v2:turn_1000:0:0", "apptranscript-item-v2:turn_1000:1:0"]),
            Shown("turn_1001", ["stream:r1/0:agentMessage"]),
        ])
        let streaming = state.model.turns[1].items[0]
        #expect(streaming.text == "Hello, world")
        #expect(streaming.pendingText == ["Hello, world"])
        #expect(streaming.overlayKey == "stream:r1/0:agentMessage")
        #expect(state.model.turns[1].version == nil)
    }

    @Test func streamingWithReset() throws {
        let state = try replay("streaming-with-reset")
        let model = state.model
        #expect(model.turns.map(\.id) == ["turn_2001"])
        #expect(model.turns[0].status == "completed")
        #expect(model.turns[0].version == 1)
        #expect(model.turns[0].durationMs == 1200)
        let thinking = "Weighing approach A vs approach B.\n\nDouble-checking the math."
        #expect(
            facts(model.turns[0]) == [
                ItemFacts(id: "apptranscript-item-v2:turn_2001:0:0", type: "reasoning", text: thinking, version: 1),
                ItemFacts(
                    id: "apptranscript-item-v2:turn_2001:0:1", type: "agentMessage",
                    text: "After double-checking, the answer is 42.", version: 1),
            ])
        #expect(model.turns[0].items[0].reasoningSummaries == [[thinking]])
        #expect(model.turns[0].items.map(\.roundId) == ["r1", "r1"])
        #expect(model.history?.turns == model.turns)
        #expect(model.history?.length == 1)
        #expect(model.history?.readLength == 0)
        #expect(model.overlay == [:])
        #expect(model.status == ThreadStatus(type: "idle"))
        #expect(model.queue == QueueState())
        #expect(model.capabilities == fullCapabilities)
        #expect(model.name == "")
        #expect(model.lastFrameAt == Kit.instant(1010))
    }

    @Test func toolAndJobs() throws {
        let state = try replay("tool-and-jobs")
        let model = state.model
        #expect(model.turns.map(\.id) == ["turn_3001"])
        #expect(model.turns[0].status == "completed")
        #expect(model.turns[0].version == 3)
        #expect(
            facts(model.turns[0]) == [
                ItemFacts(id: "apptranscript-item-v2:turn_3001:0:0", type: "commandExecution", text: "", version: 3),
                ItemFacts(
                    id: "apptranscript-item-v2:turn_3001:1:0", type: "steering",
                    text: "Please also check the lint output", version: 2),
            ])
        let tool = model.turns[0].items[0]
        #expect(tool.output == "ok  \tagent/...\t0.4s\nok  \thubapi/...\t0.2s\nPASS\n")
        #expect(tool.completedAtEntry == 3)
        #expect(tool.status == "completed")
        #expect(tool.toolName == "run_tests")
        #expect(tool.callId == "call_3001")
        #expect(tool.description == "Run tests")
        #expect(tool.argumentsJSON == #"{"cmd":"go test ./..."}"#)
        // The tool's live state was retired once history recorded its result.
        #expect(tool.overlayKey == nil)
        #expect(model.turns[0].items[1].source == "user")
        #expect(model.history?.turns == model.turns)
        #expect(model.overlay == [:])
        #expect(model.jobsUpdatedAt == Kit.instant(1006))
        #expect(model.lastFrameAt == Kit.instant(1007))
        #expect(model.status == ThreadStatus(type: "idle"))
        #expect(model.capabilities == fullCapabilities)
    }

    @Test func toolAndJobsLaysRunningOutputOverTheRecordedCall() throws {
        let recorded = try RecordedThread.named("tool-and-jobs")
        let hydrate = try JSONValue(encoding: recorded.hydrate).decode(ThreadHistoryReadResponse.self)
        var state = ThreadSyncState(hydrating: hydrate, ref: recorded.ref, now: Kit.instant(1000))
        for (index, frame) in recorded.notifications.prefix(3).enumerated() {
            let notification = try #require(
                ThreadNotification(method: frame.method, params: RecordedParams(method: frame.method, value: frame.params)))
            state.apply(notification, now: Kit.instant(1000 + index))
        }
        let laid = state.model.turns[0].items[0]
        #expect(laid.id == "apptranscript-item-v2:turn_3001:0:0")
        #expect(laid.version == 1)
        #expect(laid.output == "ok  \tagent/... 0.4s\n")
        #expect(laid.status == "inProgress")
        #expect(laid.overlayKey == "tool:apptranscript-item-v2:turn_3001:0:0")
    }

    @Test func queueAndStatus() throws {
        let state = try replay("queue-and-status")
        let model = state.model
        // The hydrate carries no snapshot: its turns are shown as read, with
        // no versioned history and no overlay.
        #expect(model.history == nil)
        #expect(model.overlay == nil)
        #expect(model.turns.map(\.id) == ["turn_4000"])
        #expect(model.turns[0].status == "completed")
        #expect(model.turns[0].version == nil)
        #expect(
            facts(model.turns[0]) == [
                ItemFacts(id: "item_4000a", type: "userMessage", text: "Draft a refactor plan for the queue module."),
                ItemFacts(id: "item_4000b", type: "agentMessage", text: "Here is a three-step plan."),
            ])
        #expect(
            model.queue
                == QueueState(
                    depth: 2,
                    preview: ["Fix the lint errors", "Update the README"],
                    ids: ["q1", "q2"],
                    texts: ["Fix the lint errors in server/", "Update the README with the new setup steps"]
                ))
        #expect(model.status == ThreadStatus(type: "active"))
        #expect(model.runningTurnId == nil)
        // The status frame carried no capabilities, so the read's stand.
        #expect(model.capabilities == fullCapabilities)
        #expect(model.capabilitySource == .read)
        #expect(model.model == "claude-opus-4-1")
        #expect(model.modelProvider == "anthropic")
        #expect(model.modelProfile == "anthropic")
        #expect(model.reasoningEffort == "medium")
        #expect(model.reasoningEffortLevels == ["low", "medium", "high"])
        #expect(model.supportsReasoning)
        #expect(model.tasks == TaskAggregate(total: 5, done: 2))
        #expect(model.name == "Refactor plan v2")
        #expect(model.olderFrontier == .none)
        #expect(model.lastFrameAt == Kit.instant(1004))
    }
}

/// Thread stores following a real HubSession over a scripted socket: frames
/// decode off the wire and reach the store in order.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct ThreadStoreSessionTests {
    let historyRead = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead

    @Test func aStoreFollowsTheRecordedBasicTurnOffTheWire() async throws {
        let lines = try String(
            contentsOf: RepositoryFiles.url("appwire-client/typescript/fixtures/basic-turn.jsonl"), encoding: .utf8
        ).split(separator: "\n").map(String.init)
        let recorded = try RecordedThread.named("basic-turn")
        let hydrate = String(decoding: try JSONEncoder().encode(recorded.hydrate), as: UTF8.self)
        let hub = scriptedHub(results: [historyRead.name: hydrate])
        let session = try HubSession(
            hub: savedHub(), client: ClientInfo(name: "evener-ios", version: "0.1.0"), dial: hub.dialer,
            http: RecordingHTTPClient(), clock: ManualClock())
        let stores = ThreadStores(session: session)
        await session.start()
        let handle = stores.open(recorded.ref)
        await eventually { handle.store.model != nil }
        let socket = try #require(hub.acceptedConnections.first)
        /// Waits for the next history read the client sends.
        func nextHistoryRead() async -> ThreadReadParams? {
            while let sent = await socket.nextSent() {
                if let frame = SentFrame(sent), frame.method == historyRead.name {
                    return try? frame.params(as: ThreadReadParams.self)
                }
            }
            return nil
        }
        #expect(await nextHistoryRead()?.subscribe == true)

        for line in lines.dropFirst() { socket.deliver(line) }
        await eventually {
            handle.store.model?.turns.map(\.id) == ["turn_1000", "turn_1001"] && handle.store.model?.overlay == [:]
        }
        let turn = try #require(handle.store.model?.turns.last)
        #expect(turn.items.map(\.text) == ["Hello, world!"])
        // The settled turn owed a read, and so did the overlay/end that came
        // after history had already retired its stream (a frame that changed
        // nothing shown).
        #expect(await nextHistoryRead()?.requestGeneration == 2)
        #expect(await nextHistoryRead()?.requestGeneration == 3)

        // A thread frame this build has no fold for decodes by its routing
        // alone and, changing nothing shown, owes a read.
        socket.deliver(#"{"method":"evener/thread/futureFrame","params":{"threadId":"thr_1001","ref":"ref_1001"}}"#)
        #expect(await nextHistoryRead()?.requestGeneration == 4)

        handle.release()
        stores.close()
        await session.close()
    }
}
