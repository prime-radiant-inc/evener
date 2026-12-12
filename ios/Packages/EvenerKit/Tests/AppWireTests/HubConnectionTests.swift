import AppWireTypes
import Foundation
import Testing

@testable import AppWire

private struct SlowUpload: WireTransport {
    let socket: ScriptedTransport
    let gates: AsyncStream<Void>

    func send(_ frame: Data) async throws {
        try await socket.send(frame)
        if try SentFrame(String(decoding: frame, as: UTF8.self)).method == echo.name {
            for await _ in gates { break }
        }
    }

    func receive() async throws -> Data { try await socket.receive() }
    func close() async { await socket.close() }
}

@Suite(.timeLimit(.minutes(1)))
struct HubConnectionTests {
    // MARK: Handshake

    @Test func handshakeSendsInitializeThenInitializedThenWaitingCalls() async throws {
        let h = try ConnectionHarness()
        let early = Task { try await h.connection.call(echo, ["n": 1]) }
        await h.connection.resume()
        let socket = try await h.hub.nextConnection()

        let initialize = try await socket.nextFrame()
        #expect(initialize.method == "initialize")
        #expect(initialize.params == ["protocolVersion": .string(testProtocolVersion)])
        #expect(initialize.id != nil)
        #expect(initialize.object["jsonrpc"] == nil)
        #expect(socket.sentFrames.count == 1, "nothing else may go out before initialize is answered")

        socket.reply(to: initialize, result: ConnectionHarness.initializeResult(sourceId: "hub-a"))
        let initialized = try await socket.nextFrame()
        #expect(initialized.method == "initialized")
        #expect(initialized.params == [:])
        #expect(initialized.id == nil)

        let call = try await socket.nextFrame()
        #expect(call.method == "test/echo")
        #expect(call.id != initialize.id)
        socket.reply(to: call, result: #"{"ok":true}"#)
        #expect(try await early.outcome == ["ok": true])

        let state = await h.connection.state
        #expect(state == .ready(TestInitializeResult(protocolVersion: testProtocolVersion, sourceId: "hub-a"), generation: 1))
    }

    @Test func aCallBeforeReadyWaitsAndThenSucceeds() async throws {
        let h = try ConnectionHarness()
        await h.connection.resume()
        let socket = try await h.hub.nextConnection()
        let call = Task { try await h.connection.call(echo, "hello") }
        try await h.completeHandshake(on: socket)
        let frame = try await socket.nextFrame()
        #expect(frame.params == "hello")
        socket.reply(to: frame, result: #""world""#)
        #expect(try await call.outcome == "world")
    }

    @Test func aCallThatNeverFindsAReadyConnectionFailsAsNotConnected() async throws {
        let h = try ConnectionHarness()
        let call = Task { try await h.connection.call(echo, nil, timeout: .seconds(3)) }
        await h.clock.advanceWhenSleeping(until: .seconds(3))
        await #expect(throws: HubConnectionError.notConnected) { try await call.outcome }
    }

    @Test func aHandshakeReplayMatchesTheRecordedFrames() async throws {
        let fixture = URL(filePath: #filePath)
            .deletingLastPathComponent()
            .appending(path: "../../../../../docs/examples/integrations/handshake.jsonl")
            .standardized
        let lines = try String(contentsOf: fixture, encoding: .utf8)
            .split(separator: "\n")
            .map { try SentFrame(String($0)) }
        try #require(lines.count == 3)

        let recordedVersion = try #require(lines[0].params?["protocolVersion"]?.stringValue)
        let initialize = WireMethod<JSONValue, TestInitializeResult>(try #require(lines[0].method))
        let hub = ScriptedHub()
        let clock = ManualClock()
        let connection = HubConnection(
            handshake: try Handshake(
                method: initialize, params: try #require(lines[0].params), protocolVersion: recordedVersion),
            dial: hub.dialer,
            clock: clock,
            random: { 0 }
        )
        await connection.resume()
        let socket = try await hub.nextConnection()

        let first = try await socket.nextFrame()
        #expect(first.object == lines[0].object)
        socket.reply(to: first, result: ConnectionHarness.initializeResult(version: recordedVersion))
        #expect(try await socket.nextFrame().object == lines[1].object)

        let list = WireMethod<JSONValue, JSONValue>(try #require(lines[2].method))
        let call = Task { try await connection.call(list, try #require(lines[2].params)) }
        let third = try await socket.nextFrame()
        #expect(third.object == lines[2].object)
        socket.reply(to: third, result: #"{"data":[]}"#)
        #expect(try await call.outcome == ["data": []])
    }

    @Test func anUnauthorizedUpgradeIsTerminal() async throws {
        let h = try ConnectionHarness()
        h.hub.refuseNextDial(with: WireTransportError.unauthorized)
        let call = Task { try await h.connection.call(echo, nil) }
        await h.connection.resume()
        await h.waitForState { $0 == .unauthorized }
        await #expect(throws: HubConnectionError.unauthorized) { try await call.outcome }
        await #expect(throws: HubConnectionError.unauthorized) { try await h.connection.call(echo, nil) }
        await h.connection.resume()
        #expect(h.hub.dialCount == 1)
    }

    @Test func anOlderClientIsToldToUpgradeAndStops() async throws {
        let h = try ConnectionHarness()
        await h.connection.resume()
        let socket = try await h.hub.nextConnection()
        let initialize = try await socket.nextFrame()
        socket.deliver(
            #"{"id":\#(initialize.id!),"error":{"code":-32600,"message":"old","data":{"evenerErrorInfo":"upgradeRequired"}}}"#
        )
        await h.waitForState { $0 == .upgradeRequired }
        await socket.waitUntilClosed()
        await #expect(throws: HubConnectionError.upgradeRequired) { try await h.connection.call(echo, nil) }
        #expect(h.hub.dialCount == 1)
    }

    @Test func aHubSpeakingAnotherProtocolIsTerminal() async throws {
        let h = try ConnectionHarness()
        await h.connection.resume()
        let socket = try await h.hub.nextConnection()
        let initialize = try await socket.nextFrame()
        socket.reply(to: initialize, result: ConnectionHarness.initializeResult(version: "test-protocol-v0"))
        await h.waitForState { $0 == .hubIncompatible }
        #expect(socket.sentFrames.count == 1, "initialized must not follow a mismatched version")
        #expect(h.hub.dialCount == 1)
    }

    @Test func aSocketThatDropsRightAfterAnsweringTheHandshakeIsRetried() async throws {
        // Whether the drop or the handshake answer is handled first depends on
        // scheduling; either order must end in a retry, never stuck connecting.
        for _ in 0..<20 {
            let connection = HubConnection(
                handshake: try Handshake(
                    method: testInitialize,
                    params: TestInitializeParams(protocolVersion: testProtocolVersion),
                    protocolVersion: testProtocolVersion
                ),
                dial: { AnswerThenDropTransport() },
                clock: ManualClock(),
                random: { 0 }
            )
            await connection.resume()
            for await state in await connection.states() where state.isWaitingToRetry { break }
            await connection.close()
        }
    }

    @Test func aRefusedInitializeWithoutUpgradeRequiredIsTerminal() async throws {
        let h = try ConnectionHarness()
        await h.connection.resume()
        let socket = try await h.hub.nextConnection()
        let initialize = try await socket.nextFrame()
        socket.deliver(
            #"{"id":\#(initialize.id!),"error":{"code":-32600,"message":"incompatible","data":{"evenerErrorInfo":"invalidRequest"}}}"#
        )
        await h.waitForState { $0 == .hubIncompatible }
        #expect(h.hub.dialCount == 1)
    }

    // MARK: Calls

    @Test func replyTimeoutStartsWhenAFrameFinishesSending() async throws {
        let socket = ScriptedTransport()
        let (gates, gate) = AsyncStream<Void>.makeStream()
        let h = try ConnectionHarness(dial: { SlowUpload(socket: socket, gates: gates) })
        await h.connection.resume()
        try await h.completeHandshake(on: socket)
        let call = Task { try await h.connection.call(echo, "upload", timeout: .seconds(2)) }
        _ = try await socket.nextFrame()
        h.clock.advance(to: .seconds(5))
        gate.yield()
        await h.clock.advanceWhenSleeping(until: .seconds(7))
        await #expect(throws: HubConnectionError.timedOut) { try await call.outcome }
        gate.finish()
        await h.connection.close()
    }

    @Test func responsesArrivingOutOfOrderReachTheirOwnCallers() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let first = Task { try await h.connection.call(echo, "a") }
        let a = try await socket.nextFrame()
        let second = Task { try await h.connection.call(echo, "b") }
        let b = try await socket.nextFrame()
        socket.reply(to: b, result: #""for b""#)
        socket.reply(to: a, result: #""for a""#)
        #expect(try await first.outcome == "for a")
        #expect(try await second.outcome == "for b")
    }

    @Test func anErrorEnvelopeBecomesATypedError() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let call = Task { try await h.connection.call(echo, nil) }
        let frame = try await socket.nextFrame()
        socket.deliver(
            #"{"id":\#(frame.id!),"error":{"code":-32014,"message":"busy","data":{"evenerErrorInfo":"connectionBackpressure","clientMutationId":"m-1","mutationOutcome":"notAccepted","retryDisposition":"automatic","cause":"queueSaturated"}}}"#
        )
        let error = try await #require(throws: WireCallError.self) { try await call.outcome }
        #expect(error.code == -32014)
        #expect(error.evenerErrorInfo == "connectionBackpressure")
        #expect(error.clientMutationId == "m-1")
        #expect(error.mutationOutcome == .notAccepted)
        #expect(error.retryDisposition == .automatic)
        #expect(error.data?["cause"] == "queueSaturated")
    }

    @Test func anErrorWithUnfamiliarValuesKeepsThem() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let call = Task { try await h.connection.call(echo, nil) }
        let frame = try await socket.nextFrame()
        socket.deliver(
            #"{"id":\#(frame.id!),"error":{"code":1,"message":"x","data":{"mutationOutcome":"someday","retryDisposition":"later"}}}"#
        )
        let error = try await #require(throws: WireCallError.self) { try await call.outcome }
        #expect(error.evenerErrorInfo == nil)
        #expect(error.mutationOutcome == MutationOutcome(rawValue: "someday"))
        #expect(error.retryDisposition == RetryDisposition(rawValue: "later"))
    }

    @Test func aCallTimesOutAndALateReplyIsIgnored() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let call = Task { try await h.connection.call(echo, nil, timeout: .seconds(2)) }
        let frame = try await socket.nextFrame()
        await h.clock.advanceWhenSleeping(until: .seconds(2))
        await #expect(throws: HubConnectionError.timedOut) { try await call.outcome }
        socket.reply(to: frame, result: "{}")

        let next = Task { try await h.connection.call(echo, "after") }
        let nextFrame = try await socket.nextFrame()
        socket.reply(to: nextFrame, result: #""fine""#)
        #expect(try await next.outcome == "fine")
    }

    @Test func inFlightCallsFailWhenTheSocketDropsAndAreNeverResent() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let call = Task { try await h.connection.call(echo, "mutation") }
        _ = try await socket.nextFrame()
        socket.dropFromHub()
        await #expect(throws: HubConnectionError.connectionLost) { try await call.outcome }

        await h.waitForState(\.isWaitingToRetry)
        await h.clock.advanceWhenSleeping(until: .milliseconds(125))
        let next = try await h.hub.nextConnection()
        try await h.completeHandshake(on: next)
        await h.waitForState { $0.generation == 2 }
        #expect(next.sentFrames.count == 2, "only initialize and initialized go out on the new socket")
    }

    @Test func aCancelledCallStopsWaiting() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let call = Task { try await h.connection.call(echo, nil) }
        _ = try await socket.nextFrame()
        call.cancel()
        await #expect(throws: CancellationError.self) { try await call.outcome }
    }

    @Test func aCallFromACancelledTaskIsNeverSent() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let (start, startCall) = AsyncStream<Void>.makeStream()
        let cancelled = Task {
            for await _ in start { break }
            return try await h.connection.call(echo, "mutation")
        }
        cancelled.cancel()
        startCall.yield()
        await #expect(throws: CancellationError.self) { try await cancelled.outcome }

        let later = Task { try await h.connection.call(echo, "later") }
        #expect(try await socket.nextFrame().params == "later")
        later.cancel()
    }

    // MARK: Notifications

    @Test func everyListenerReceivesEachNotification() async throws {
        struct Started: Decodable, Equatable, Sendable { let ref: String }
        let started = WireNotification<Started>("thread/started")
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let one = await h.connection.notifications()
        let two = await h.connection.notifications()
        socket.notify("thread/started", #"{"ref":"r1"}"#)

        for stream in [one, two] {
            let events = await collect(2, from: stream)
            guard case .connected(let generation) = events[0] else {
                Issue.record("a listener that joins a ready connection hears its generation first")
                continue
            }
            #expect(generation == 1)
            guard case .notification(let notification) = events[1] else {
                Issue.record("expected a notification")
                continue
            }
            #expect(notification.method == "thread/started")
            #expect(notification.generation == 1)
            #expect(try notification.params(as: started) == Started(ref: "r1"))
            #expect(try notification.params(as: WireNotification<Started>("thread/other")) == nil)
        }
    }

    @Test func aStalledListenerLosesItsBacklogToAMissedMarkerWithoutBlockingAnyoneElse() async throws {
        struct Count: Decodable, Sendable { let n: Int }
        let tick = WireNotification<Count>("test/tick")
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let stalled = await h.connection.notifications(bufferLimit: 4)
        let keeping = await h.connection.notifications()

        for n in 0..<10 { socket.notify("test/tick", #"{"n":\#(n)}"#) }

        let call = Task { try await h.connection.call(echo, "still answering") }
        let frame = try await socket.nextFrame()
        socket.reply(to: frame, result: #""yes""#)
        #expect(try await call.outcome == "yes")

        let kept = await collect(11, from: keeping)
        let keptCounts = try kept.compactMap { event -> Int? in
            guard case .notification(let notification) = event else { return nil }
            return try notification.params(as: tick)?.n
        }
        #expect(keptCounts == Array(0..<10))

        var stalledEvents: [ConnectionEvent] = []
        for await event in stalled {
            stalledEvents.append(event)
            if case .notification(let notification) = event, try notification.params(as: tick)?.n == 9 { break }
        }
        guard case .missed = stalledEvents.first else {
            Issue.record("a listener that fell behind must first be told it missed notifications")
            return
        }
        #expect(stalledEvents.count <= 4)
        let stalledCounts = try stalledEvents.dropFirst().compactMap { event -> Int? in
            guard case .notification(let notification) = event else { return nil }
            return try notification.params(as: tick)?.n
        }
        #expect(stalledCounts == stalledCounts.sorted())
        #expect(stalledCounts.last == 9)
    }

    @Test func listenersHearEachNewGeneration() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let listener = await h.connection.notifications()
        socket.dropFromHub()
        await h.clock.advanceWhenSleeping(until: .milliseconds(125))
        try await h.completeHandshake(on: try await h.hub.nextConnection())
        let events = await collect(2, from: listener)
        guard case .connected(1) = events[0], case .connected(2) = events[1] else {
            Issue.record("expected generations 1 then 2, got \(events)")
            return
        }
    }

    @Test func aListenerThatFallsBehindAcrossAReconnectStillHearsTheNewGeneration() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let stalled = await h.connection.notifications(bufferLimit: 4)
        socket.dropFromHub()
        await h.clock.advanceWhenSleeping(until: .milliseconds(125))
        let next = try await h.hub.nextConnection()
        try await h.completeHandshake(on: next)
        await h.waitForState { $0.generation == 2 }
        for n in 0..<10 { next.notify("test/tick", #"{"n":\#(n)}"#) }
        let call = Task { try await h.connection.call(echo, "sync") }
        next.reply(to: try await next.nextFrame(), result: "{}")
        _ = try await call.outcome

        var events: [ConnectionEvent] = []
        for await event in stalled {
            events.append(event)
            if case .notification(let notification) = event, notification.generation == 2,
                try notification.params(as: WireNotification<JSONValue>("test/tick"))?["n"] == 9
            {
                break
            }
        }
        let missed = try #require(events.firstIndex { if case .missed = $0 { true } else { false } })
        let connected = events.firstIndex { if case .connected(2) = $0 { true } else { false } }
        #expect(connected.map { $0 > missed } == true, "generation 2 must be announced after the missed marker")
    }

    @Test func notificationsThatArriveWhileTheHandshakeFinishesFollowTheConnectedEventInOrder() async throws {
        // The answer and the notifications after it race the connection's own
        // turn to ready, so run the race many times.
        for _ in 0..<20 {
            let h = try ConnectionHarness()
            let listener = await h.connection.notifications()
            await h.connection.resume()
            let socket = try await h.hub.nextConnection()
            let initialize = try await socket.nextFrame()
            socket.notify("test/tick", #"{"n":0}"#)
            socket.reply(to: initialize, result: ConnectionHarness.initializeResult())
            for n in 1..<4 { socket.notify("test/tick", #"{"n":\#(n)}"#) }

            let events = await collect(5, from: listener)
            guard case .connected(1) = events[0] else {
                Issue.record("the generation must be announced first, got \(events)")
                return
            }
            let ticks = try events.dropFirst().map { event -> JSONValue? in
                guard case .notification(let notification) = event, notification.generation == 1 else { return nil }
                return try notification.params(as: WireNotification<JSONValue>("test/tick"))?["n"]
            }
            #expect(ticks == [0, 1, 2, 3])
            await h.connection.close()
        }
    }

    @Test func notificationsFromAnAttemptThatFailedAreNeverDelivered() async throws {
        let h = try ConnectionHarness()
        let listener = await h.connection.notifications()
        await h.connection.resume()
        let failed = try await h.hub.nextConnection()
        _ = try await failed.nextFrame()
        failed.notify("test/tick", #"{"n":0}"#)
        failed.dropFromHub()
        await h.waitForState(\.isWaitingToRetry)

        await h.clock.advanceWhenSleeping(until: .milliseconds(125))
        let socket = try await h.hub.nextConnection()
        try await h.completeHandshake(on: socket)
        socket.notify("test/tick", #"{"n":1}"#)

        let events = await collect(2, from: listener)
        guard case .connected(1) = events[0], case .notification(let notification) = events[1] else {
            Issue.record("expected the generation and then one notification, got \(events)")
            return
        }
        #expect(try notification.params(as: WireNotification<JSONValue>("test/tick"))?["n"] == 1)
    }

    // MARK: Keepalive and reconnect

    @Test func aQuietConnectionPingsAndStaysUpWhenAnswered() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()

        await h.clock.advanceWhenSleeping(until: .seconds(20))
        let ping = try await socket.nextFrame()
        #expect(ping.method == "ping")
        #expect(ping.params == [:])
        socket.reply(to: ping, result: "{}")

        await h.clock.advanceWhenSleeping(until: .seconds(40))
        #expect(try await socket.nextFrame().method == "ping")
        #expect(await h.connection.state.generation == 1)
    }

    @Test func anyIncomingFrameDefersThePing() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let listener = await h.connection.notifications()
        await h.clock.waitForSleeper(until: .seconds(20))
        h.clock.advance(to: .seconds(15))
        socket.notify("test/tick", "{}")
        _ = await collect(2, from: listener)
        await h.clock.advanceWhenSleeping(until: .seconds(20))
        await h.clock.advanceWhenSleeping(until: .seconds(35))
        #expect(try await socket.nextFrame().method == "ping")
        #expect(socket.sentFrames.count == 3, "exactly one ping, sent 20 s after the last frame")
    }

    @Test func aMissedPongDropsTheSocketAndReconnects() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        await h.clock.advanceWhenSleeping(until: .seconds(20))
        #expect(try await socket.nextFrame().method == "ping")

        await h.clock.advanceWhenSleeping(until: .seconds(30))
        await socket.waitUntilClosed()
        await h.waitForState(\.isWaitingToRetry)

        await h.clock.advanceWhenSleeping(until: .seconds(30) + .milliseconds(125))
        try await h.completeHandshake(on: try await h.hub.nextConnection())
        await h.waitForState { $0.generation == 2 }
    }

    @Test func reconnectDelaysDoubleToTheCapWithJitter() {
        let expected: [Duration] = [.milliseconds(250), .milliseconds(500), .seconds(1), .seconds(2), .seconds(4),
                                    .seconds(5), .seconds(5)]
        for (attempt, full) in expected.enumerated() {
            #expect(ReconnectBackoff.delay(attempt: attempt, random: 0) == full / 2)
            #expect(ReconnectBackoff.delay(attempt: attempt, random: 0.5) == full * 3 / 4)
            #expect(ReconnectBackoff.delay(attempt: attempt, random: 1) == full)
        }
    }

    @Test func failedDialsBackOffUntilOneSucceedsAndThenTheSequenceRestarts() async throws {
        let h = try ConnectionHarness(random: 0)
        for _ in 0..<7 { h.hub.refuseNextDial(with: URLError(.cannotConnectToHost)) }
        await h.connection.resume()

        var now: Duration = .zero
        for delay: Duration in [.milliseconds(125), .milliseconds(250), .milliseconds(500), .seconds(1), .seconds(2),
                                .milliseconds(2500), .milliseconds(2500)] {
            now += delay
            await h.clock.advanceWhenSleeping(until: now)
        }
        try await h.completeHandshake(on: try await h.hub.nextConnection())
        await h.waitForState { $0.generation == 1 }
        #expect(h.hub.dialCount == 8)

        h.hub.refuseNextDial(with: URLError(.networkConnectionLost))
        let socket = h.hub.acceptedConnections.last!
        socket.dropFromHub()
        await h.clock.advanceWhenSleeping(until: now + .milliseconds(125))
        await h.clock.advanceWhenSleeping(until: now + .milliseconds(375))
        try await h.completeHandshake(on: try await h.hub.nextConnection())
        await h.waitForState { $0.generation == 2 }
    }

    @Test func aHandshakeThatGetsNoAnswerIsRetried() async throws {
        let h = try ConnectionHarness()
        await h.connection.resume()
        let silent = try await h.hub.nextConnection()
        _ = try await silent.nextFrame()
        await h.clock.advanceWhenSleeping(until: .seconds(30))
        await silent.waitUntilClosed()
        await h.clock.advanceWhenSleeping(until: .seconds(30) + .milliseconds(125))
        try await h.completeHandshake(on: try await h.hub.nextConnection())
        await h.waitForState { $0.generation == 1 }
    }

    @Test func aDialThatNeverOpensIsAbandonedAtTheConnectBoundAndRetried() async throws {
        let hub = ScriptedHub()
        let gate = GatedDialer(opening: hub.dialer)
        let h = try ConnectionHarness(hub: hub, dial: gate.dialer)
        let waiting = Task { try await h.connection.call(echo, "queued", timeout: .seconds(60)) }
        await h.connection.resume()

        await h.clock.advanceWhenSleeping(until: .seconds(30))
        for await _ in gate.cancellations { break }
        let state = await h.waitForState(\.isWaitingToRetry)
        #expect(state == .waitingToRetry(attempt: 1))

        gate.openNextDial()
        await h.clock.advanceWhenSleeping(until: .seconds(30) + .milliseconds(125))
        let socket = try await h.hub.nextConnection()
        try await h.completeHandshake(on: socket)
        let frame = try await socket.nextFrame()
        #expect(frame.params == "queued", "a call waiting for ready outlives an abandoned attempt")
        socket.reply(to: frame, result: #""sent""#)
        #expect(try await waiting.outcome == "sent")
        #expect(h.hub.dialCount == 1, "the abandoned dial never reached the hub")
    }

    @Test func openingTheSocketAndTheHandshakeShareOneBound() async throws {
        let hub = ScriptedHub()
        let gate = GatedDialer(opening: hub.dialer)
        let h = try ConnectionHarness(hub: hub, dial: gate.dialer)
        await h.connection.resume()

        await h.clock.waitForSleeper(until: .seconds(30))
        h.clock.advance(to: .seconds(20))
        gate.openNextDial()
        let socket = try await h.hub.nextConnection()
        #expect(try await socket.nextFrame().method == "initialize")
        #expect(await h.connection.state == .connecting)

        await h.clock.advanceWhenSleeping(until: .seconds(30))
        await socket.waitUntilClosed()
        let state = await h.waitForState(\.isWaitingToRetry)
        #expect(state == .waitingToRetry(attempt: 1))

        gate.openNextDial()
        await h.clock.advanceWhenSleeping(until: .seconds(30) + .milliseconds(125))
        try await h.completeHandshake(on: try await h.hub.nextConnection())
        await h.waitForState { $0.generation == 1 }
    }

    // MARK: Suspend, resume, close

    @Test func suspendClosesTheSocketAndResumeReconnectsAtOnce() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let inFlight = Task { try await h.connection.call(echo, nil) }
        _ = try await socket.nextFrame()

        await h.connection.suspend()
        await #expect(throws: HubConnectionError.connectionLost) { try await inFlight.outcome }
        await socket.waitUntilClosed()
        #expect(await h.connection.state == .suspended)

        let queued = Task { try await h.connection.call(echo, "after resume") }
        h.clock.advance(to: .seconds(25))
        #expect(h.hub.dialCount == 1)

        let listener = await h.connection.notifications()
        await h.connection.resume()
        let next = try await h.hub.nextConnection()
        try await h.completeHandshake(on: next)
        let frame = try await next.nextFrame()
        #expect(frame.params == "after resume")
        next.reply(to: frame, result: #""done""#)
        #expect(try await queued.outcome == "done")
        guard case .connected(2) = await collect(1, from: listener)[0] else {
            Issue.record("listeners must hear the new generation")
            return
        }
    }

    @Test func resumeWhileWaitingToRetryDialsImmediately() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        socket.dropFromHub()
        await h.waitForState(\.isWaitingToRetry)
        await h.connection.resume()
        try await h.completeHandshake(on: try await h.hub.nextConnection())
        await h.waitForState { $0.generation == 2 }
    }

    @Test func closeEndsEverything() async throws {
        let h = try ConnectionHarness()
        let socket = try await h.connect()
        let listener = await h.connection.notifications()
        let call = Task { try await h.connection.call(echo, nil) }
        _ = try await socket.nextFrame()
        await h.connection.close()
        await #expect(throws: HubConnectionError.connectionLost) { try await call.outcome }
        await socket.waitUntilClosed()
        var events = 0
        for await _ in listener { events += 1 }
        #expect(events == 1, "only the connected event, then the stream finishes")
        await #expect(throws: HubConnectionError.closed) { try await h.connection.call(echo, nil) }
        await h.connection.resume()
        #expect(await h.connection.state == .closed)
    }

    // MARK: Scripted transport

    @Test func aScriptedHubCanAnswerOnItsOwnForPreviews() async throws {
        let hub = ScriptedHub(autoReply: { text in
            guard let frame = try? SentFrame(text), let id = frame.id else { return [] }
            if frame.method == "initialize" {
                return [#"{"id":\#(id),"result":\#(ConnectionHarness.initializeResult(sourceId: "preview"))}"#]
            }
            return [#"{"id":\#(id),"result":"auto"}"#]
        })
        let h = try ConnectionHarness(hub: hub)
        await h.connection.resume()
        #expect(try await h.connection.call(echo, nil) == "auto")
        #expect(await h.connection.state.generation == 1)
    }
}
