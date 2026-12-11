import AppWire
import AppWireTypes
import Darwin
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

/// What keeping saved conversations current costs: the wire traffic of a
/// pass on the demo hub, the main actor's time per streamed delta for a held
/// session, the memory a held thread model takes, and a saved copy's disk
/// footprint. Measurements, not tests of behavior: they assert nothing about
/// time and run only when asked.
///
///     EVENER_BENCHMARKS=1 swift test -c release -Xswiftc -enable-testing \
///         --package-path ios/Packages/EvenerKit --filter ConversationRefreshBenchmark
@MainActor
@Suite(.enabled(if: ProcessInfo.processInfo.environment["EVENER_BENCHMARKS"] == "1"), .serialized)
struct ConversationRefreshBenchmark {
    typealias K = Kit

    // MARK: Wire traffic on the demo hub

    @Test(arguments: [DemoScenario.standard, .busy])
    func trafficOfAPass(_ scenario: DemoScenario) async throws {
        let demoClock = SteppedClock()
        let demo = DemoHub(scenario: scenario, clock: demoClock)
        let traffic = TrafficLog()
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: [demo.savedHub]),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]), persistence: InMemoryPersistence(),
            http: demo.http, client: ClientInfo(name: "evener-ios-tests", version: "1"), clock: SystemSessionClock())
        dependencies.connect = { hub, client in
            try HubSession(hub: hub, client: client, dial: {
                CountingTransport(inner: try await demo.dialer(), log: traffic)
            }, http: demo.http, clock: SystemSessionClock())
        }
        let app = AppModel(dependencies: dependencies)
        await app.start()
        let hub = try #require(app.hub)
        try await settled("the Board loads") { hub.board.loaded && !hub.board.retained }
        let bands = hub.board.bands
        let all = Set((bands.needsYou + bands.working + bands.idle).map(\.ref))
        let deadline = ContinuousClock.now + .seconds(30)
        while Set(await hub.savedConversations().map(\.ref)) != all, ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(25))
        }
        try await Task.sleep(for: .seconds(2))
        let first = traffic.take()
        print("REFRESH \(scenario) sessions: needsYou \(bands.needsYou.count), working \(bands.working.count), recent \(bands.idle.count)")
        print("REFRESH \(scenario) first pass: \(first.summary)")

        let report = await hub.refresher.refresh(until: nil, holding: true)
        print("REFRESH \(scenario) unchanged pass: \(report.reads) reads; \(traffic.take().summary)")

        // A minute of the demo's agents working, with the refresher following.
        for _ in 0..<60 {
            demoClock.advance(by: .seconds(1))
            try await Task.sleep(for: .milliseconds(20))
        }
        try await Task.sleep(for: .seconds(2))
        let now = hub.board.bands
        print("REFRESH \(scenario) one minute, working at end \(now.working.count): \(traffic.take().summary)")
        print("REFRESH \(scenario) held: \(all.filter { hub.threads.store(for: $0) != nil }.count)")
    }

    // MARK: Main actor per streamed delta

    @Test func deltasOfSevenHeldSessionsAndTheOpenConversation() async throws {
        let wire = FakeThreadWire()
        let stores = ThreadStores(wire: wire, clock: ManualClock())
        stores.receive(.connected(generation: 1))
        let refs = (0..<8).map { "s\($0)" }
        let read = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
        wire.respond(to: read) { call in
            guard let params = try? call.decoded(ThreadReadParams.self) else { return nil }
            var answer = Self.longRead(ref: params.ref, requestGeneration: params.requestGeneration)
            answer.thread.evener.ref = params.ref
            return answer
        }
        let handles = refs.map { stores.open($0) }
        for handle in handles { await eventually { handle.store.model != nil && !handle.store.isReading } }
        let deltas = 3000
        let frames = refs.map { ref -> ThreadNotification in
            guard case .overlayDelta(var params) = K.delta(Self.streamKey, "token ") else { return K.delta("", "") }
            params.ref = ref
            return .overlayDelta(params)
        }
        let clock = ContinuousClock()
        let alone = clock.measure {
            for _ in 0..<deltas { stores.receive(.notification(frames[0])) }
        }
        let together = clock.measure {
            for _ in 0..<deltas { for frame in frames { stores.receive(.notification(frame)) } }
        }
        print("DELTA open alone: \(alone / deltas) per delta")
        print("DELTA eight streaming: \(together / (deltas * frames.count)) per delta, \(together / deltas) per round of eight")
        for handle in handles { handle.release() }
    }

    // MARK: Memory per held thread model

    @Test func memoryOfHeldThreadModels() async throws {
        let wire = FakeThreadWire()
        let stores = ThreadStores(wire: wire, clock: ManualClock())
        stores.receive(.connected(generation: 1))
        wire.respond(to: WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead) { call in
            guard let params = try? call.decoded(ThreadReadParams.self) else { return nil }
            return Self.longRead(ref: params.ref, requestGeneration: params.requestGeneration)
        }
        let before = Self.footprint()
        let handles = (0..<8).map { stores.open("m\($0)") }
        for handle in handles { await eventually { handle.store.model != nil && !handle.store.isReading } }
        let after = Self.footprint()
        print("MEMORY eight held models of \(Self.items) items: \((after - before) / 8 / 1024) KiB each")
        for handle in handles { handle.release() }
    }

    // MARK: Disk and the cost of a write-through save

    @Test func diskAndSaveCostOfACopy() async throws {
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let cache = ConversationCache(directory: directory)
        let hub = try SavedHub(name: "Hub", credential: HubCredential(address: "https://hub.test", token: "t"))
        let access = cache.bind(hub)
        let wire = FakeThreadWire()
        let stores = ThreadStores(wire: wire, clock: ManualClock())
        stores.receive(.connected(generation: 1))
        wire.respond(to: WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead) { call in
            guard let params = try? call.decoded(ThreadReadParams.self) else { return nil }
            return Self.longRead(ref: params.ref, requestGeneration: params.requestGeneration)
        }
        let handle = stores.open("d0")
        await eventually { handle.store.model != nil && !handle.store.isReading }
        var record = try #require(handle.store.conversationCheckpoint)
        let clock = ContinuousClock()
        let firstSave = await clock.measure { _ = await cache.save(record, for: access) }
        var changed = record
        changed.turns[changed.turns.count - 1].items[0].text += " more"
        let incremental = await clock.measure { _ = await cache.save(changed, for: access) }
        let bytes = try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: [.totalFileAllocatedSizeKey])
            .reduce(0) { $0 + ((try? $1.resourceValues(forKeys: [.totalFileAllocatedSizeKey]).totalFileAllocatedSize) ?? 0) }
        record.turns = []
        print("DISK \(Self.items) items: \(bytes / 1024) KiB on disk; first save \(firstSave), one changed item \(incremental)")
        handle.release()
    }

    // MARK: Fixtures

    static let turns = 100
    static let itemsPerTurn = 10
    static var items: Int { turns * itemsPerTurn }
    static let streamKey = K.streamOverlay("t\(turns)", "round_1", 0, "").key

    /// A long settled history of short replies with a running turn streaming.
    static func longRead(ref: String, requestGeneration: UInt) -> ThreadHistoryReadResponse {
        var ordinal: UInt = 0
        var history: [Turn] = (0..<turns).map { turn in
            let id = "t\(turn)"
            let items = (0..<itemsPerTurn).map { _ -> ThreadItem in
                defer { ordinal += 1 }
                return K.item(id, ordinal) { $0.text = String(repeating: "word ", count: 200) }
            }
            return K.turn(id, UInt(turn) + 1, items)
        }
        let running = "t\(turns)"
        history.append(K.turn(running, ordinal + 1, [], status: "inProgress"))
        var answer = K.read(history, length: Int(ordinal) + 1, requestGeneration: requestGeneration,
                            overlay: [K.streamOverlay(running, "round_1", 0, "")], activeTurnId: running)
        answer.thread.evener.ref = ref
        return answer
    }

    static func footprint() -> Int {
        var info = task_vm_info_data_t()
        var count = mach_msg_type_number_t(MemoryLayout<task_vm_info_data_t>.size / MemoryLayout<natural_t>.size)
        let result = withUnsafeMutablePointer(to: &info) {
            $0.withMemoryRebound(to: integer_t.self, capacity: Int(count)) {
                task_info(mach_task_self_, task_flavor_t(TASK_VM_INFO), $0, &count)
            }
        }
        return result == KERN_SUCCESS ? Int(info.phys_footprint) : 0
    }
}

/// Requests sent and bytes received, by method, through a demo connection.
final class TrafficLog: Sendable {
    struct Totals {
        var requests: [String: Int] = [:]
        var subscribing = 0
        var responseBytes: [String: Int] = [:]
        var notifications = 0
        var notificationBytes = 0

        var summary: String {
            let threadMethods = requests.keys.filter { $0.contains("thread") }.sorted()
            let parts = threadMethods.map { "\($0) \(requests[$0] ?? 0) (\(responseBytes[$0] ?? 0) B)" }
            return parts.joined(separator: ", ")
                + "; subscribing reads \(subscribing); notifications \(notifications) (\(notificationBytes) B)"
        }
    }

    private struct State {
        var totals = Totals()
        var methods: [String: String] = [:]
    }

    private let state = Mutex(State())

    func sent(_ frame: Data) {
        guard let object = try? JSONSerialization.jsonObject(with: frame) as? [String: Any],
              let method = object["method"] as? String else { return }
        let id = object["id"].map { "\($0)" }
        let subscribing = ((object["params"] as? [String: Any])?["subscribe"] as? Bool) == true
        state.withLock { state in
            state.totals.requests[method, default: 0] += 1
            if subscribing { state.totals.subscribing += 1 }
            if let id { state.methods[id] = method }
        }
    }

    func received(_ frame: Data) {
        guard let object = try? JSONSerialization.jsonObject(with: frame) as? [String: Any] else { return }
        state.withLock { state in
            if let id = object["id"].map({ "\($0)" }), let method = state.methods.removeValue(forKey: id) {
                state.totals.responseBytes[method, default: 0] += frame.count
            } else if let method = object["method"] as? String, method.contains("thread") || method.contains("item") {
                state.totals.notifications += 1
                state.totals.notificationBytes += frame.count
            }
        }
    }

    func take() -> Totals {
        state.withLock { state in
            defer { state.totals = Totals() }
            return state.totals
        }
    }
}

struct CountingTransport: WireTransport {
    let inner: any WireTransport
    let log: TrafficLog

    func send(_ frame: Data) async throws {
        log.sent(frame)
        try await inner.send(frame)
    }

    func receive() async throws -> Data {
        let frame = try await inner.receive()
        log.received(frame)
        return frame
    }

    func close() async {
        await inner.close()
    }
}
