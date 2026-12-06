import Foundation
import Synchronization
@testable import HubPairing

/// A scripted HubHTTPClient: answers each request with the next scripted
/// outcome and records what was sent, and when by the test clock.
final class ScriptedHTTPClient: HubHTTPClient {
    enum Outcome: Sendable {
        case reply(Int, String)
        case failure(HubHTTPError)
    }

    struct Sent: Sendable {
        let request: HubHTTPRequest
        let responseLimit: Int
        let at: TestClock.Instant?
    }

    private struct State {
        var outcomes: [Outcome]
        var sent: [Sent] = []
    }

    private let state: Mutex<State>
    private let clock: TestClock?
    private let latency: Duration

    init(_ outcomes: [Outcome], clock: TestClock? = nil, latency: Duration = .zero) {
        state = Mutex(State(outcomes: outcomes))
        self.clock = clock
        self.latency = latency
    }

    var sent: [Sent] { state.withLock { $0.sent } }

    func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        let outcome = state.withLock { state -> Outcome in
            state.sent.append(Sent(request: request, responseLimit: responseLimit, at: clock?.now))
            return state.outcomes.isEmpty ? .failure(.unreachable) : state.outcomes.removeFirst()
        }
        clock?.advance(by: latency)
        switch outcome {
        case .reply(let status, let body): return HubHTTPResponse(status: status, body: Data(body.utf8))
        case .failure(let error): throw error
        }
    }
}

/// A HubHTTPClient whose requests never answer: each one waits until its task
/// is cancelled, then fails as URLSession does.
final class HangingHTTPClient: HubHTTPClient {
    private let started = AsyncStream<Void>.makeStream()
    private let sent = Mutex(0)

    var count: Int { sent.withLock { $0 } }

    /// Returns once the first request has started.
    func firstRequest() async {
        for await _ in started.stream { return }
    }

    func send(_ request: HubHTTPRequest, responseLimit: Int) async throws(HubHTTPError) -> HubHTTPResponse {
        sent.withLock { $0 += 1 }
        started.continuation.yield()
        try? await Task.sleep(for: .seconds(3600))
        throw .unreachable
    }
}

/// A clock whose sleeps last until their task is cancelled.
final class HangingClock: Clock, Sendable {
    private let sleeping = AsyncStream<Void>.makeStream()

    var now: ContinuousClock.Instant { ContinuousClock.now }
    var minimumResolution: Duration { .zero }

    /// Returns once the first sleep has started.
    func firstSleep() async {
        for await _ in sleeping.stream { return }
    }

    func sleep(until deadline: ContinuousClock.Instant, tolerance: Duration?) async throws {
        sleeping.continuation.yield()
        try await Task.sleep(for: .seconds(3600))
    }
}

/// A clock whose sleeps return at once, moving time forward to the deadline,
/// so tests can check polling intervals without waiting.
final class TestClock: Clock, Sendable {
    struct Instant: InstantProtocol {
        var offset: Duration
        func advanced(by duration: Duration) -> Instant { Instant(offset: offset + duration) }
        func duration(to other: Instant) -> Duration { other.offset - offset }
        static func < (lhs: Instant, rhs: Instant) -> Bool { lhs.offset < rhs.offset }
    }

    private let current = Mutex(Instant(offset: .zero))

    var now: Instant { current.withLock { $0 } }
    var minimumResolution: Duration { .zero }

    func advance(by duration: Duration) {
        current.withLock { $0 = $0.advanced(by: duration) }
    }

    func sleep(until deadline: Instant, tolerance: Duration?) async throws {
        try Task.checkCancellation()
        current.withLock { if $0 < deadline { $0 = deadline } }
        await Task.yield()
    }
}
