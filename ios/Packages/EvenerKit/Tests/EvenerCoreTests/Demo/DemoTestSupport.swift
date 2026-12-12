import AppWire
import AppWireTypes
import EvenerCore
import Foundation
import Synchronization
import Testing

/// A clock that moves only when a test moves it. A sleeper whose deadline
/// has passed wakes at once, so no wakeup is lost to a race.
final class SteppedClock: ConnectionClock {
    private struct State {
        var now: Duration = .zero
        var nextID = 0
        var sleepers: [Int: (deadline: Duration, continuation: CheckedContinuation<Void, any Error>)] = [:]
        var cancelled: Set<Int> = []
    }

    private let state = Mutex(State())

    func now() -> Duration {
        state.withLock { $0.now }
    }

    func sleep(until deadline: Duration) async throws {
        let id = state.withLock { state -> Int in
            state.nextID += 1
            return state.nextID
        }
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, any Error>) in
                let outcome = state.withLock { state -> Bool? in
                    if state.cancelled.remove(id) != nil { return false }
                    if deadline <= state.now { return true }
                    state.sleepers[id] = (deadline, continuation)
                    return nil
                }
                switch outcome {
                case true?: continuation.resume()
                case false?: continuation.resume(throwing: CancellationError())
                case nil: break
                }
            }
        } onCancel: {
            let sleeper = state.withLock { state in
                if let sleeper = state.sleepers.removeValue(forKey: id) { return Optional(sleeper) }
                state.cancelled.insert(id)
                return nil
            }
            sleeper?.continuation.resume(throwing: CancellationError())
        }
    }

    /// Moves time forward and wakes every sleeper it passed.
    func advance(by step: Duration) {
        let due = state.withLock { state in
            state.now += step
            let due = state.sleepers.filter { $0.value.deadline <= state.now }
            for key in due.keys { state.sleepers.removeValue(forKey: key) }
            return due.values.map(\.continuation)
        }
        for continuation in due { continuation.resume() }
    }
}

enum DemoTestError: Error {
    case streamEnded
    case missing(String)
}

/// One app connection to a demo hub: a real HubConnection over the demo's
/// dialer, and the notifications it hears in order.
final class DemoClient {
    let connection: HubConnection<InitializeResponse>
    private var events: AsyncStream<ConnectionEvent>.Iterator
    private(set) var initialize = InitializeResponse()

    init(_ hub: DemoHub, dial: WireDialer? = nil) async throws {
        let handshake = try Handshake(
            method: .initialize,
            params: InitializeParams(protocolVersion: WireProtocol.version,
                                     clientInfo: ClientInfo(name: "evener-ios-tests", version: "1")),
            protocolVersion: WireProtocol.version)
        connection = HubConnection(handshake: handshake, dial: dial ?? hub.dialer)
        events = await connection.notifications().makeAsyncIterator()
        await connection.resume()
        initialize = try await waitUntilReady(generation: 1)
    }

    deinit {
        let connection = connection
        Task { await connection.close() }
    }

    /// Waits for the connection's `generation`th handshake.
    @discardableResult
    func waitUntilReady(generation wanted: Int) async throws -> InitializeResponse {
        for await state in await connection.states() {
            if case .ready(let result, let generation) = state, generation >= wanted { return result }
        }
        throw DemoTestError.streamEnded
    }

    func call<P, R>(_ method: WireMethod<P, R>, _ params: P) async throws -> R {
        try await connection.call(method, params)
    }

    /// The next notification of `kind` that `matches`, skipping others.
    func next<P>(_ kind: WireNotification<P>, where matches: (P) -> Bool = { _ in true }) async throws -> P {
        while let event = await events.next(isolation: #isolation) {
            guard case .notification(let notification) = event, let params = try notification.params(as: kind),
                  matches(params)
            else { continue }
            return params
        }
        throw DemoTestError.streamEnded
    }

    /// Every notification for `thread` until `done` says the stream has
    /// reached its end, as (method, raw notification).
    func collect(thread: String, until done: (HubNotification) throws -> Bool) async throws -> [HubNotification] {
        var seen: [HubNotification] = []
        while let event = await events.next(isolation: #isolation) {
            guard case .notification(let notification) = event else { continue }
            seen.append(notification)
            if try done(notification) { return seen }
        }
        throw DemoTestError.streamEnded
    }

    // MARK: Reads

    func navigation(_ params: NavigationReadParams) async throws -> (NavigationReadResponse, NavigationSnapshot) {
        let response = try await call(.evenerNavigationRead, params)
        return (response, try response.data.decode(NavigationSnapshot.self))
    }

    /// Every row of a section, in order.
    func rows(_ section: String) async throws -> [NavigationSessionSummary] {
        let (_, snapshot) = try await navigation(NavigationReadParams(
            representationVersion: 3, resource: "section", section: section, offset: 0, limit: 50))
        return try Self.rows(snapshot)
    }

    /// A snapshot's session rows in the root container's order.
    static func rows(_ snapshot: NavigationSnapshot) throws -> [NavigationSessionSummary] {
        guard let root = snapshot.containers.first(where: { $0.owner.kind == "resource_root" }) else {
            throw DemoTestError.missing("root container")
        }
        let entities = Dictionary(uniqueKeysWithValues: snapshot.entities.map { ($0.key, $0) })
        return try root.children.map { key in
            guard let entity = entities[key] else { throw DemoTestError.missing(key) }
            return try entity.value.decode(NavigationSessionSummary.self)
        }
    }

    func history(_ ref: String, generation: UInt = 1, itemLimit: Int = 40, subscribe: Bool = true) async throws
        -> ThreadHistoryReadResponse
    {
        try await call(.evenerThreadHistoryRead, ThreadReadParams(
            ref: ref, includeTurns: true, itemsView: "full", subscribe: subscribe, itemLimit: itemLimit,
            requestGeneration: generation))
    }

    func send(_ text: String, to thread: WireThread, id: String = UUID().uuidString.lowercased()) async throws
        -> TurnStartResponse
    {
        try await call(.turnStart, TurnStartParams(
            ref: thread.evener.ref, clientMutationId: id, expectedInstanceId: thread.evener.instanceId,
            input: [InputItem(type: "text", text: text)]))
    }
}

extension HubNotification {
    func decoded<P>(_ kind: WireNotification<P>) -> P? {
        try? params(as: kind)
    }
}

/// A demo hub on a stepped clock, with one connected client.
struct DemoHarness {
    let clock = SteppedClock()
    let hub: DemoHub
    let client: DemoClient

    init(_ scenario: DemoScenario = .standard) async throws {
        hub = DemoHub(scenario: scenario, clock: clock)
        client = try await DemoClient(hub)
    }
}

/// Unix milliseconds of an RFC 3339 time.
func unixMs(_ text: String) -> Int {
    let formatter = ISO8601DateFormatter()
    formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    let date = formatter.date(from: text) ?? ISO8601DateFormatter().date(from: text) ?? .distantPast
    return Int((date.timeIntervalSince1970 * 1000).rounded())
}
