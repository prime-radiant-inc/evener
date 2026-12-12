import AppWire
import AppWireTypes
import Foundation
import Testing
@testable import EvenerCore

/// What one streamed token costs a thread store that already holds a long
/// transcript. A measurement, not a test of behavior: it asserts nothing
/// about time and runs only when asked.
///
///     EVENER_BENCHMARKS=1 swift test -c release -Xswiftc -enable-testing \
///         --package-path ios/Packages/EvenerKit --filter ThreadDeltaCostBenchmark
///
/// A debug build's numbers are several times a release build's and say
/// little about the app.
@MainActor
@Suite(.enabled(if: ProcessInfo.processInfo.environment["EVENER_BENCHMARKS"] == "1"), .serialized)
struct ThreadDeltaCostBenchmark {
    typealias K = Kit

    static let deltas = 3000

    /// A thread of `turns` settled turns of `itemsPerTurn` items each, then a
    /// running turn whose reply is streaming.
    private func stores(turns: Int, itemsPerTurn: Int) async -> (ThreadStores, ThreadStoreHandle, String) {
        let wire = FakeThreadWire()
        let stores = ThreadStores(wire: wire, clock: ManualClock())
        stores.receive(.connected(generation: 1))
        var ordinal: UInt = 0
        var history: [Turn] = (0..<turns).map { turn in
            let id = "t\(turn)"
            let items = (0..<itemsPerTurn).map { _ -> ThreadItem in
                defer { ordinal += 1 }
                return K.item(id, ordinal) { $0.text = String(repeating: "word ", count: 40) }
            }
            return K.turn(id, UInt(turn) + 1, items)
        }
        // A turn holding no item yet sits at the entry its version names.
        let running = "t\(turns)"
        history.append(K.turn(running, ordinal + 1, [], status: "inProgress"))
        let stream = K.streamOverlay(running, "round_1", 0, "")
        let recorded = history
        let length = Int(ordinal) + 1
        wire.respond(to: WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead) { call in
            K.read(
                recorded, length: length,
                requestGeneration: (try? call.decoded(ThreadReadParams.self))?.requestGeneration ?? 0,
                overlay: [stream], activeTurnId: running)
        }
        let handle = stores.open(K.ref)
        await eventually { handle.store.model != nil && !handle.store.isReading }
        return (stores, handle, stream.key)
    }

    @Test(arguments: [(400, 10), (4000, 1), (40, 10)])
    func aStreamedDeltaOnALongThread(turns: Int, itemsPerTurn: Int) async throws {
        let (stores, handle, key) = await stores(turns: turns, itemsPerTurn: itemsPerTurn)
        let store = handle.store
        try #require(store.model?.turns.count == turns + 1)
        let delta = K.delta(key, "token ")
        let clock = ContinuousClock()
        let elapsed = clock.measure {
            for _ in 0..<Self.deltas { stores.receive(.notification(delta)) }
        }
        // The stream really grew, in the running turn, with no reread owed.
        let shown = try #require(store.model?.turns.last?.items.last)
        try #require(shown.text.count == Self.deltas * 6)
        try #require(!store.isReading)
        let perDelta = elapsed / Self.deltas
        print(
            "DELTA COST: \(turns) turns x \(itemsPerTurn) items: \(Self.deltas) deltas in \(elapsed), \(perDelta) each")
        handle.release()
    }
}
