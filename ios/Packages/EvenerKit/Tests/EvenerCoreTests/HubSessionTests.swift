import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Observation
import Testing
@testable import EvenerCore

@MainActor
@Suite(.timeLimit(.minutes(1)))
struct HubSessionTests {
    let client = ClientInfo(name: "evener-ios", version: "0.1.0")

    private func makeSession(
        _ hub: ScriptedHub,
        http: RecordingHTTPClient = RecordingHTTPClient(),
        saved: SavedHub? = nil
    ) throws -> HubSession {
        try HubSession(hub: saved ?? savedHub(), client: client, dial: hub.dialer, http: http, clock: ManualClock())
    }

    private func firstGeneration(of session: HubSession, after previous: Int = 0) async -> Int? {
        for await generation in session.generations() where generation > previous {
            return generation
        }
        return nil
    }

    @Test func refusesAPublicCleartextHub() throws {
        let hub = try savedHub("http://hub.example:9180")
        #expect(throws: InsecureHubTransportError.self) {
            try HubSession(hub: hub, client: client)
        }
    }

    @Test func refusesAPublicCleartextHubWithAnExplicitDialer() throws {
        let hub = try savedHub("http://hub.example:9180")
        let dial = try URLSessionWireTransport.dialer(origin: hub.origin.root, token: hub.token)
        #expect(throws: InsecureHubTransportError.self) {
            try HubSession(
                hub: hub, client: client, dial: dial,
                http: URLSessionHubHTTPClient(), clock: ManualClock())
        }
    }

    @Test func completesInitializeAndExposesTheFeatures() async throws {
        let hub = scriptedHub(initialize: initializeAnswer(
            features: #"{"threadStartIdempotency":true,"mutationStatusV1":true,"fileInput":true}"#,
            navigation: #"{"version":1,"generationId":"nav-1","sequence":4,"readVersions":[2,3]}"#
        ))
        let session = try makeSession(hub)
        #expect(session.generation == 0)
        #expect(session.initializeResult == nil)
        #expect(session.features == FeatureSet())
        #expect(!session.servesNavigationReads)

        await session.start()
        #expect(await firstGeneration(of: session) == 1)

        #expect(session.generation == 1)
        guard case .ready(let result, generation: 1) = session.connectionState else {
            Issue.record("not ready: \(session.connectionState)")
            return
        }
        #expect(result.protocolVersion == WireProtocol.version)
        #expect(session.initializeResult == result)
        #expect(session.features.threadStartIdempotency)
        #expect(session.features.mutationStatusV1)
        #expect(session.features.fileInput)
        #expect(!session.features.historyOutlineV1)
        #expect(session.initializeResult?.navigation?.generationId == "nav-1")
        #expect(session.servesNavigationReads)

        let socket = try #require(hub.acceptedConnections.first)
        let initialize = try #require(socket.sentFrames.compactMap(SentFrame.init).first)
        #expect(initialize.method == WireMethod<InitializeParams, InitializeResponse>.initialize.name)
        let params = try initialize.params(as: InitializeParams.self)
        #expect(params.protocolVersion == WireProtocol.version)
        #expect(params.clientInfo == client)
        await session.close()
    }

    @Test(arguments: [
        #"{"version":2,"readVersions":[3]}"#,
        #"{"version":1,"readVersions":[1,2]}"#,
        #"{"version":1}"#,
    ])
    func refusesNavigationTheBoardCannotRead(_ navigation: String) async throws {
        let session = try makeSession(scriptedHub(initialize: initializeAnswer(navigation: navigation)))
        await session.start()
        _ = await firstGeneration(of: session)
        #expect(session.initializeResult?.navigation != nil)
        #expect(!session.servesNavigationReads)
        await session.close()
    }

    @Test func aHubWithoutNavigationServesNoNavigationReads() async throws {
        let session = try makeSession(scriptedHub())
        await session.start()
        _ = await firstGeneration(of: session)
        #expect(session.initializeResult?.navigation == nil)
        #expect(!session.servesNavigationReads)
        await session.close()
    }

    @Test func raisesTheGenerationOnEveryReconnect() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        await session.start()
        #expect(await firstGeneration(of: session) == 1)
        let generations = session.generations()

        try await hub.nextConnection().dropFromHub()
        await eventually {
            if case .waitingToRetry = session.connectionState { return true }
            return false
        }
        #expect(session.generation == 1)
        #expect(session.initializeResult != nil)

        await session.resume()
        var iterator = generations.makeAsyncIterator()
        #expect(await iterator.next() == 1)
        #expect(await iterator.next() == 2)
        #expect(session.generation == 2)
        #expect(hub.dialCount == 2)
        await session.close()
    }

    @Test func explicitResumeChecksTheReconnectedSessionBeforeWakingIt() async throws {
        let paused = historyRead(ref: testTarget.ref, resumeRequired: true).thread
        let ready = historyRead(ref: testTarget.ref).thread
        let hub = try scriptedHub(results: [
            "thread/read": String(decoding: JSONEncoder().encode(ThreadReadResponse(thread: paused)), as: UTF8.self),
            "thread/resume": String(decoding: JSONEncoder().encode(ThreadResumeResponse(thread: ready)), as: UTF8.self)
        ])
        let session = try makeSession(hub)
        await session.start()
        _ = await firstGeneration(of: session)
        let result = try await session.resumeForSend(testTarget.ref) { true }
        #expect(result == ready)
        #expect(hub.acceptedConnections.count == 2)
        let sockets = hub.acceptedConnections
        #expect(!sockets[0].sentFrames.compactMap(SentFrame.init).contains { $0.method == "thread/resume" })
        #expect(sockets[1].sentFrames.compactMap(SentFrame.init).compactMap(\.method)
            .filter { $0.hasPrefix("thread/") } == ["thread/read", "thread/resume"])
        await session.close()
    }

    @Test func suspendClosesTheSocketAndResumeReconnects() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        await session.start()
        _ = await firstGeneration(of: session)
        let first = try await hub.nextConnection()

        await session.suspend()
        await first.waitUntilClosed()
        await eventually {
            if case .suspended = session.connectionState { return true }
            return false
        }

        await session.resume()
        #expect(await firstGeneration(of: session, after: 1) == 2)
        await session.close()
    }

    @Test func resumeBeforeStartStillFollowsTheConnection() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        await session.resume()
        #expect(await firstGeneration(of: session) == 1)
        guard case .ready = session.connectionState else {
            Issue.record("not ready: \(session.connectionState)")
            return
        }
        #expect(session.initializeResult != nil)
        await session.close()
    }

    @Test func droppingTheLastReferenceClosesTheSocket() async throws {
        let hub = scriptedHub()
        var session: HubSession? = try makeSession(hub)
        await session?.start()
        if let session { _ = await firstGeneration(of: session) }
        let socket = try await hub.nextConnection()
        session = nil
        await socket.waitUntilClosed()
        #expect(socket.isClosed)
    }

    @Test func callsGoOutOnTheConnection() async throws {
        let hub = scriptedHub(results: ["thread/unsubscribe": "{}"])
        let session = try makeSession(hub)
        await session.start()
        _ = try await session.call(.threadUnsubscribe, ThreadUnsubscribeParams(ref: "local:abc"))

        let sent = try await hub.nextConnection().sentFrames.compactMap(SentFrame.init)
        let unsubscribe = try #require(sent.first { $0.method == "thread/unsubscribe" })
        #expect(try unsubscribe.params(as: ThreadUnsubscribeParams.self).ref == "local:abc")
        await session.close()
    }

    @Test func notificationsComeFromTheConnection() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        await session.start()
        _ = await firstGeneration(of: session)
        var events = await session.notifications().makeAsyncIterator()
        guard case .connected(generation: 1)? = await events.next() else {
            Issue.record("expected the connected event first")
            return
        }

        let socket = try await hub.nextConnection()
        socket.deliver(#"{"method":"thread/status/changed","params":{"threadId":"t1","ref":"local:t1","status":{"type":"active"}}}"#)
        guard case .notification(let notification)? = await events.next() else {
            Issue.record("expected a notification")
            return
        }
        let params = try #require(try notification.params(as: .threadStatusChanged))
        #expect(params.ref == "local:t1")
        #expect(params.status.type == "active")
        #expect(notification.generation == 1)
        await session.close()
    }

    @Test func closeEndsTheSessionAndItsGenerationStreams() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        await session.start()
        let generations = session.generations()
        _ = await firstGeneration(of: session)

        await session.close()
        #expect(session.connectionState == .closed)
        var seen: [Int] = []
        for await generation in generations { seen.append(generation) }
        #expect(seen == [1])
        var afterClose: [Int] = []
        for await generation in session.generations() { afterClose.append(generation) }
        #expect(afterClose == [1])
        await #expect(throws: HubConnectionError.closed) {
            _ = try await session.call(.threadUnsubscribe, ThreadUnsubscribeParams(ref: "local:abc"))
        }
    }

    // MARK: The hub's order

    /// What one test heard, in the order it heard it.
    @MainActor
    @Observable
    final class Heard {
        var events: [String] = []
        /// Whether the session was ready with the announced generation each
        /// time a listener heard `.connected`.
        var readyWhenConnected: [Bool] = []
    }

    private static let unsubscribe = WireMethod<ThreadUnsubscribeParams, EmptyResponse>.threadUnsubscribe

    nonisolated private static func rename(_ name: String) -> String {
        notificationFrame(.evenerThreadNameChanged, ThreadNameChangedParams(threadId: "t1", ref: "local:t1", name: name))
    }

    /// A hub that answers each unsubscribe between two renames, all three in
    /// one breath.
    private func hubAnsweringBetweenTwoRenames() -> ScriptedHub {
        ScriptedHub(autoReply: { sent in
            guard let frame = SentFrame(sent), let id = frame.id, let method = frame.method else { return [] }
            if method == WireMethod<InitializeParams, InitializeResponse>.initialize.name {
                return [#"{"id":\#(id),"result":\#(initializeAnswer())}"#]
            }
            return [Self.rename("before \(id)"), #"{"id":\#(id),"result":{}}"#, Self.rename("after \(id)")]
        })
    }

    /// Returns once the client has sent an unsubscribe on `socket`.
    private func unsubscribeSent(on socket: ScriptedTransport) async {
        while let sent = await socket.nextSent() {
            if SentFrame(sent)?.method == Self.unsubscribe.name { return }
        }
    }

    @Test func anAppliedAnswerRunsBetweenTheNotificationsTheHubSentAroundIt() async throws {
        let session = try makeSession(hubAnsweringBetweenTwoRenames())
        let heard = Heard()
        let stop = session.listen { event in
            guard case .notification(let notification) = event,
                let params = try? notification.params(as: .evenerThreadNameChanged)
            else { return }
            heard.events.append(params.name.hasPrefix("before") ? "before" : "after")
        }
        await session.start()

        for _ in 0..<300 {
            heard.events = []
            try await session.call(.threadUnsubscribe, ThreadUnsubscribeParams(ref: "local:t1")) { _ in
                heard.events.append("answer")
            }
            await eventually("both renames") { heard.events.count == 3 }
            try #require(heard.events == ["before", "answer", "after"])
        }
        stop()
        await session.close()
    }

    @Test func aListenerHearsConnectedInTheTurnTheSessionTurnsReady() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        let heard = Heard()
        let stop = session.listen { [weak session] event in
            guard case .connected(let generation) = event, let session else { return }
            heard.readyWhenConnected.append(session.isConnectionReady && session.generation == generation)
        }
        // The same fact through a stream arrives later, but never ahead of
        // the readiness it announces.
        let streamed = Heard()
        let streaming = Task {
            for await event in await session.notifications() {
                guard case .connected(let generation) = event else { continue }
                streamed.readyWhenConnected.append(session.generation >= generation)
            }
        }
        Task(priority: .background) { await session.start() }
        for round in 1...200 {
            await eventually("connection \(round)") {
                heard.readyWhenConnected.count == round && session.generation == round
            }
            await session.suspend()
            await session.resume()
        }
        await eventually("the last connection") { heard.readyWhenConnected.count == 201 }
        #expect(!heard.readyWhenConnected.contains(false))
        #expect(!streamed.readyWhenConnected.contains(false))
        stop()
        streaming.cancel()
        await session.close()
    }

    @Test func aListenerAddedToAReadySessionHearsItsGenerationAtOnce() async throws {
        let session = try makeSession(scriptedHub())
        await session.start()
        _ = await firstGeneration(of: session)
        let heard = Heard()
        let stop = session.listen { event in
            if case .connected(let generation) = event { heard.events.append("connected \(generation)") }
        }
        #expect(heard.events == ["connected 1"])
        stop()
        await session.close()
    }

    @Test func aRemovedListenerHearsNothingMore() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        await session.start()
        _ = await firstGeneration(of: session)
        let removed = Heard()
        let kept = Heard()
        let stop = session.listen { _ in removed.events.append("event") }
        let stopKept = session.listen { event in
            if case .notification = event { kept.events.append("notification") }
        }
        #expect(removed.events.count == 1)
        stop()
        stop()
        try await hub.nextConnection().deliver(Self.rename("x"))
        await eventually("the notification") { kept.events.count == 1 }
        #expect(removed.events.count == 1)
        stopKept()
        await session.close()
    }

    @Test func aCallLostWithItsSocketFailsOnlyAfterTheSessionShowsTheConnectionGone() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        await session.start()
        for round in 1...100 {
            #expect(await firstGeneration(of: session, after: round - 1) == round)
            let socket = try await hub.nextConnection()
            let call = Task { try await session.call(Self.unsubscribe, ThreadUnsubscribeParams(ref: "local:t1")) }
            await unsubscribeSent(on: socket)
            socket.dropFromHub()
            do {
                _ = try await call.value
                Issue.record("the call was answered")
            } catch {
                #expect(error as? HubConnectionError == .connectionLost)
                // Whoever asks "is it still up?" on this failure gets the truth.
                try #require(!session.isConnectionReady)
            }
            await session.resume()
        }
        await session.close()
    }

    @Test func applyDoesNotRunForACallThatFails() async throws {
        let hub = ScriptedHub(autoReply: { sent in
            guard let frame = SentFrame(sent), let id = frame.id, let method = frame.method else { return [] }
            if method == WireMethod<InitializeParams, InitializeResponse>.initialize.name {
                return [#"{"id":\#(id),"result":\#(initializeAnswer())}"#]
            }
            return [#"{"id":\#(id),"error":{"code":-32000,"message":"no"}}"#]
        })
        let session = try makeSession(hub)
        await session.start()
        let heard = Heard()
        await #expect(throws: WireCallError.self) {
            try await session.call(.threadUnsubscribe, ThreadUnsubscribeParams(ref: "local:t1")) { _ in
                heard.events.append("applied")
            }
        }
        #expect(heard.events.isEmpty)
        await session.close()
    }

    @Test func aCancelledCallStopsWaiting() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        await session.start()
        let call = Task { try await session.call(Self.unsubscribe, ThreadUnsubscribeParams(ref: "local:t1")) }
        await unsubscribeSent(on: try await hub.nextConnection())
        call.cancel()
        await #expect(throws: CancellationError.self) { try await call.value }
        await session.close()
    }

    @Test func closeReturnsOnceEveryCallHasEndedAndTheSessionIsClosed() async throws {
        let hub = scriptedHub()
        let session = try makeSession(hub)
        await session.start()
        _ = await firstGeneration(of: session)
        let heard = Heard()
        let call = Task {
            do {
                _ = try await session.call(.threadUnsubscribe, ThreadUnsubscribeParams(ref: "local:t1"))
            } catch {
                heard.events.append(session.connectionState == .closed ? "failed after closed" : "failed early")
            }
        }
        await unsubscribeSent(on: try await hub.nextConnection())
        await session.close()
        #expect(session.connectionState == .closed)
        await call.value
        #expect(heard.events == ["failed after closed"])
    }

    @Test func theConnectionKeepsItsSleepersOffTheSessionsClockWhenGivenItsOwn() async throws {
        let storeClock = ManualClock()
        let connectionClock = ManualClock()
        let hub = scriptedHub(results: [Self.unsubscribe.name: "{}"])
        let session = try HubSession(
            hub: savedHub(), client: client, dial: hub.dialer, http: RecordingHTTPClient(),
            clock: storeClock, connectionClock: connectionClock)
        await session.start()
        _ = await firstGeneration(of: session)
        // A ready connection always sleeps: its heartbeat, at the least.
        await connectionClock.waitForSleeper()
        #expect(storeClock.sleeperCount == 0)
        // Moving the store's time a long way neither pings nor drops the socket.
        storeClock.advance(by: .seconds(3600))
        _ = try await session.call(Self.unsubscribe, ThreadUnsubscribeParams(ref: "local:abc"))
        #expect(session.generation == 1)
        #expect(hub.dialCount == 1)
        await session.close()
    }

    @Test func theProductionSessionStartsSuspendedWithoutDialing() throws {
        let session = try HubSession(hub: savedHub(), client: client)
        #expect(session.connectionState == .suspended)
        #expect(session.generation == 0)
    }

    @Test(arguments: ["http://[fd7a:115c:a1e0::1]:9180", "https://xn--bcher-kva.example", "http://127.0.0.1:9180"])
    func theProductionSessionAcceptsEverySavedHub(_ address: String) throws {
        let session = try HubSession(hub: savedHub(address), client: client)
        #expect(session.connectionState == .suspended)
    }

    // MARK: HTTP

    @Test func hubPathsCarryTheTokenAndEscapedQueries() async throws {
        let http = RecordingHTTPClient()
        let session = try makeSession(scriptedHub(), http: http)
        _ = try await session.get(path: "/doc/image", query: [("session", "s 1"), ("path", "a+b.png")], responseLimit: 1024)

        let request = try #require(http.requests.first)
        #expect(request.method == .get)
        #expect(request.url.absoluteString == "https://hub.test:9180/doc/image?session=s%201&path=a%2Bb.png")
        #expect(request.headers["Authorization"] == "Bearer secret-token")
    }

    @Test(arguments: [
        "https://hub.test:9180/s/sess/images/abc",
        "HTTPS://HUB.TEST:9180/x",
    ])
    func theHubsOwnOriginGetsTheToken(_ address: String) async throws {
        let http = RecordingHTTPClient()
        let session = try makeSession(scriptedHub(), http: http)
        _ = try await session.get(try #require(URL(string: address)), responseLimit: 1024)
        #expect(http.requests.first?.headers["Authorization"] == "Bearer secret-token")
    }

    @Test(arguments: [
        "https://other.test:9180/x",
        "http://hub.test:9180/x",
        "https://hub.test/x",
        "https://hub.test:9181/x",
        "https://user@hub.test:9180/x",
        "https://user:pw@hub.test:9180/x",
        "https://hub.test.evil.test:9180/x",
        "https://hub.test.:9180/x",
    ])
    func anyOtherOriginNeverSeesTheToken(_ address: String) async throws {
        let http = RecordingHTTPClient()
        let session = try makeSession(scriptedHub(), http: http)
        _ = try await session.get(try #require(URL(string: address)), responseLimit: 1024)
        #expect(http.requests.count == 1)
        #expect(http.requests.first?.headers["Authorization"] == nil)
    }

    @Test func aDefaultPortMatchesTheOriginsImplicitPort() async throws {
        let http = RecordingHTTPClient()
        let session = try makeSession(scriptedHub(), http: http, saved: savedHub("https://hub.test"))
        _ = try await session.get(try #require(URL(string: "https://hub.test:443/x")), responseLimit: 1024)
        _ = try await session.get(try #require(URL(string: "https://hub.test/x")), responseLimit: 1024)
        #expect(http.requests.map { $0.headers["Authorization"] } == ["Bearer secret-token", "Bearer secret-token"])
    }

    @Test func anIPv6HubsOwnPathsCarryTheToken() async throws {
        let http = RecordingHTTPClient()
        let session = try makeSession(scriptedHub(), http: http, saved: savedHub("http://[FD7A:115C:A1E0:0::1]:9180"))
        _ = try await session.get(path: "/doc/image", query: [("path", "a.png")], responseLimit: 1024)
        _ = try await session.get(try #require(URL(string: "http://[fd7a:115c:a1e0::1]:9180/x")), responseLimit: 1024)
        #expect(http.requests.map { $0.headers["Authorization"] } == ["Bearer secret-token", "Bearer secret-token"])
    }

    @Test func aHubWithoutATokenSendsNoAuthorization() async throws {
        let http = RecordingHTTPClient()
        let session = try makeSession(scriptedHub(), http: http, saved: savedHub(token: ""))
        _ = try await session.get(path: "/api/health", responseLimit: 1024)
        #expect(http.requests.first?.headers.isEmpty == true)
    }
}
