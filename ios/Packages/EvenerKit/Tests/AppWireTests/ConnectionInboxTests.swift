import AppWireTypes
import Foundation
import Testing

@testable import AppWire

/// The inbox is the connection's one ordered account of what it heard: state
/// changes, notifications, and the outcomes of calls begun for it.
@Suite(.timeLimit(.minutes(1)))
struct ConnectionInboxTests {
    typealias Inbox = ConnectionInbox<TestInitializeResult>

    /// One inbox event, reduced to what a test compares.
    enum Heard: Equatable {
        case connecting
        case ready(generation: Int)
        case waitingToRetry
        case suspended
        case closed
        case otherState
        case tick(Int)
        case missed
        case answered(call: Int, JSONValue)
        case failed(call: Int, Failure)
    }

    enum Failure: Equatable {
        case connection(HubConnectionError)
        case hub(code: Int)
        case cancelled
        case undecodable
        case other
    }

    struct Tick: Decodable, Sendable { let n: Int }
    static let tick = WireNotification<Tick>("test/tick")

    private func heard(_ event: Inbox.Event) -> Heard {
        switch event {
        case .state(.connecting): return .connecting
        case .state(.ready(_, let generation)): return .ready(generation: generation)
        case .state(.waitingToRetry): return .waitingToRetry
        case .state(.suspended): return .suspended
        case .state(.closed): return .closed
        case .state: return .otherState
        case .notification(let notification):
            return .tick((try? notification.params(as: Self.tick))?.n ?? -1)
        case .missed: return .missed
        case .answer(let call, .success(let value)):
            return .answered(call: call, (value as? JSONValue) ?? .null)
        case .answer(let call, .failure(let error)):
            if let error = error as? HubConnectionError { return .failed(call: call, .connection(error)) }
            if let error = error as? WireCallError { return .failed(call: call, .hub(code: error.code)) }
            if error is CancellationError { return .failed(call: call, .cancelled) }
            if error is DecodingError { return .failed(call: call, .undecodable) }
            return .failed(call: call, .other)
        }
    }

    /// The next `count` events, waiting for them.
    private func take(_ count: Int, from inbox: Inbox) async -> [Heard] {
        var events: [Heard] = []
        while events.count < count, let event = await inbox.next() { events.append(heard(event)) }
        return events
    }

    /// Everything the inbox still gives until it ends.
    private func drain(_ inbox: Inbox) async -> [Heard] {
        var events: [Heard] = []
        while let event = await inbox.next() { events.append(heard(event)) }
        return events
    }

    /// Returns once the connection has handled every frame delivered so far:
    /// it reads frames in order, so the answer to a call made now comes last.
    private func settle(_ h: ConnectionHarness, on socket: ScriptedTransport) async throws {
        let call = Task { try await h.connection.call(echo, "settle") }
        var frame = try await socket.nextFrame()
        while frame.params != "settle" { frame = try await socket.nextFrame() }
        socket.reply(to: frame, result: "null")
        _ = try await call.outcome
    }

    @Test func answersAndNotificationsSitInTheOrderTheHubSentThem() async throws {
        let inbox = Inbox()
        let h = try ConnectionHarness(inbox: inbox)
        let socket = try await h.connect()
        try await h.connection.begin(7, echo, "ping")
        let frame = try await socket.nextFrame()
        #expect(frame.method == echo.name)
        #expect(frame.params == "ping")

        socket.notify(Self.tick.name, #"{"n":1}"#)
        socket.reply(to: frame, result: #""pong""#)
        socket.notify(Self.tick.name, #"{"n":2}"#)

        #expect(
            await take(5, from: inbox) == [
                .connecting, .ready(generation: 1), .tick(1), .answered(call: 7, "pong"), .tick(2),
            ])
    }

    @Test func readinessComesAheadOfEverythingItsGenerationDelivers() async throws {
        let inbox = Inbox()
        let h = try ConnectionHarness(inbox: inbox)
        // Begun before any connection: it goes out once one is ready.
        try await h.connection.begin(1, echo, "early")
        await h.connection.resume()
        let socket = try await h.hub.nextConnection()
        let initialize = try await socket.nextFrame()
        // The hub may push the moment it has answered initialize.
        socket.reply(to: initialize, result: ConnectionHarness.initializeResult())
        socket.notify(Self.tick.name, #"{"n":1}"#)
        #expect(try await socket.nextFrame().method == "initialized")
        let early = try await socket.nextFrame()
        #expect(early.params == "early")
        socket.reply(to: early, result: #""done""#)

        #expect(
            await take(4, from: inbox) == [
                .connecting, .ready(generation: 1), .tick(1), .answered(call: 1, "done"),
            ])
    }

    @Test func aCallLostWithItsSocketIsReportedAfterTheStateThatExplainsIt() async throws {
        let inbox = Inbox()
        let h = try ConnectionHarness(inbox: inbox)
        let socket = try await h.connect()
        try await h.connection.begin(3, echo, "mutation")
        _ = try await socket.nextFrame()
        socket.dropFromHub()

        #expect(
            await take(4, from: inbox) == [
                .connecting, .ready(generation: 1), .waitingToRetry, .failed(call: 3, .connection(.connectionLost)),
            ])
    }

    @Test func suspendingReportsSuspendedBeforeTheCallsItCut() async throws {
        let inbox = Inbox()
        let h = try ConnectionHarness(inbox: inbox)
        let socket = try await h.connect()
        try await h.connection.begin(4, echo, "cut")
        _ = try await socket.nextFrame()
        await h.connection.suspend()

        #expect(
            await take(4, from: inbox) == [
                .connecting, .ready(generation: 1), .suspended, .failed(call: 4, .connection(.connectionLost)),
            ])
    }

    @Test func aCancelledCallEndsCancelledAndItsLateAnswerIsDropped() async throws {
        let inbox = Inbox()
        let h = try ConnectionHarness(inbox: inbox)
        let socket = try await h.connect()
        try await h.connection.begin(2, echo, "slow")
        let frame = try await socket.nextFrame()
        await h.connection.cancel(call: 2)
        socket.reply(to: frame, result: #""late""#)
        socket.notify(Self.tick.name, #"{"n":9}"#)

        #expect(
            await take(4, from: inbox) == [
                .connecting, .ready(generation: 1), .failed(call: 2, .cancelled), .tick(9),
            ])
    }

    @Test func aCallWithNoAnswerTimesOutIntoTheInbox() async throws {
        let inbox = Inbox()
        let h = try ConnectionHarness(inbox: inbox)
        let socket = try await h.connect()
        try await h.connection.begin(5, echo, "quiet", timeout: .seconds(2))
        _ = try await socket.nextFrame()
        await h.clock.advanceWhenSleeping(until: .seconds(2))

        #expect(
            await take(3, from: inbox) == [
                .connecting, .ready(generation: 1), .failed(call: 5, .connection(.timedOut)),
            ])
    }

    @Test func aHubErrorAndAnUndecodableResultAreFailuresOfTheirOwnCalls() async throws {
        let inbox = Inbox()
        let h = try ConnectionHarness(inbox: inbox)
        let socket = try await h.connect()
        try await h.connection.begin(1, echo, "refused")
        let refused = try await socket.nextFrame()
        socket.deliver(#"{"id":\#(refused.id!),"error":{"code":-32000,"message":"no"}}"#)
        try await h.connection.begin(2, WireMethod<JSONValue, Int>("test/number"), "shape")
        let shape = try await socket.nextFrame()
        socket.reply(to: shape, result: #""not a number""#)

        #expect(
            await take(4, from: inbox) == [
                .connecting, .ready(generation: 1), .failed(call: 1, .hub(code: -32000)),
                .failed(call: 2, .undecodable),
            ])
    }

    @Test func aCallFromACancelledTaskIsNeverBegun() async throws {
        let inbox = Inbox()
        let h = try ConnectionHarness(inbox: inbox)
        let socket = try await h.connect()
        let (start, startCall) = AsyncStream<Void>.makeStream()
        let cancelled = Task {
            for await _ in start { break }
            try await h.connection.begin(1, echo, "mutation")
        }
        cancelled.cancel()
        startCall.yield()
        await #expect(throws: CancellationError.self) { try await cancelled.outcome }

        try await h.connection.begin(2, echo, "later")
        #expect(try await socket.nextFrame().params == "later")
    }

    @Test func aStalledConsumerLosesNotificationsButNeverAStateOrAnAnswer() async throws {
        let inbox = Inbox(notificationLimit: 3)
        let h = try ConnectionHarness(inbox: inbox)
        let socket = try await h.connect()
        try await h.connection.begin(1, echo, "kept")
        let frame = try await socket.nextFrame()
        for n in 0..<2 { socket.notify(Self.tick.name, #"{"n":\#(n)}"#) }
        socket.reply(to: frame, result: #""kept""#)
        for n in 2..<7 { socket.notify(Self.tick.name, #"{"n":\#(n)}"#) }
        try await settle(h, on: socket)

        // The marker sits behind the answer, so the reread it asks for comes
        // after everything that reread supersedes has been applied.
        #expect(
            await take(5, from: inbox) == [
                .connecting, .ready(generation: 1), .answered(call: 1, "kept"), .missed, .tick(6),
            ])
    }

    @Test func closingFailsWhatIsOutstandingAndThenEndsTheInbox() async throws {
        let inbox = Inbox()
        let h = try ConnectionHarness(inbox: inbox)
        let socket = try await h.connect()
        try await h.connection.begin(1, echo, "sent")
        _ = try await socket.nextFrame()
        await h.connection.close()

        #expect(
            await drain(inbox) == [
                .connecting, .ready(generation: 1), .closed, .failed(call: 1, .connection(.connectionLost)),
            ])
        await #expect(throws: HubConnectionError.closed) { try await h.connection.begin(2, echo, "after") }
    }
}
