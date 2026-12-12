import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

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
