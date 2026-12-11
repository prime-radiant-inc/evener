import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

/// What a reopened conversation says about its saved copy. The notice tells
/// the person the hub cannot confirm what they read; a check that is simply
/// under way, with the hub answering, is not news.
@MainActor
@Suite struct SavedCopyNoticeTests {
    /// How the hub treats the conversation read that follows a reopen.
    enum Reads { case answered, unanswered, failing }

    private struct Offline: Error {}

    /// A demo hub the test can take away and whose conversation reads it
    /// can hold or fail, with the app's time under the test's hand.
    private final class Hub: Sendable {
        let demo = DemoHub(clock: SteppedClock())
        let clock = ManualClock()
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        private let state = Mutex((reachable: true, reads: Reads.answered))

        var reachable: Bool {
            get { state.withLock { $0.reachable } }
            set { state.withLock { $0.reachable = newValue } }
        }
        var reads: Reads {
            get { state.withLock { $0.reads } }
            set { state.withLock { $0.reads = newValue } }
        }

        deinit { try? FileManager.default.removeItem(at: directory) }

        var dialer: WireDialer {
            { [self] in
                guard reachable else { throw Offline() }
                return ReadControl(inner: try await demo.dialer(), reads: { [self] in reads })
            }
        }
    }

    /// Opens the long demo session once with a hub that answers, so its
    /// conversation is saved on disk, then returns a fresh app on the same
    /// disk, with `hub` as set and the conversation open and drawn from the
    /// saved copy.
    private func reopened(
        _ hub: Hub, reads: Reads, reachable: Bool
    ) async throws -> (app: AppModel, scope: SessionScope) {
        let directory = hub.directory
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: [hub.demo.savedHub]),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]),
            persistence: FilePersistence(directory: directory.appending(path: "app")),
            http: hub.demo.http, client: ClientInfo(name: "evener-ios-tests", version: "1"), clock: hub.clock)
        dependencies.conversationCacheDirectory = directory.appending(path: "history")
        dependencies.connect = { saved, client in
            try HubSession(hub: saved, client: client, dial: hub.dialer, http: hub.demo.http, clock: hub.clock)
        }
        let ref = DemoHub.ref(of: .long)

        let first = AppModel(dependencies: dependencies)
        await first.start()
        first.router.open(ref)
        let live = try #require(first.hub?.conversation)
        try await settled("recorded history arrived") { live.transcript.loaded && !live.transcript.rows.isEmpty }
        await first.sceneChanged(to: .background)

        hub.reads = reads
        hub.reachable = reachable
        let next = AppModel(dependencies: dependencies)
        await next.start()
        next.router.open(ref)
        let scope = try #require(next.hub?.conversation)
        try await settled("the saved copy is on screen") { scope.transcript.showingSavedHistory }
        return (next, scope)
    }

    /// Moves the app's time until `condition` holds.
    private func advancing(
        _ hub: Hub, until what: String, sourceLocation: SourceLocation = #_sourceLocation,
        _ condition: @escaping @MainActor () -> Bool
    ) async throws {
        try await settled(what, sourceLocation: sourceLocation) {
            if condition() { return true }
            hub.clock.advance(by: HubScope.unreachableNoticeDelay)
            return false
        }
    }

    @Test func aCheckInFlightWithTheHubConnectedSaysNothing() async throws {
        let hub = Hub()
        let (app, scope) = try await reopened(hub, reads: .unanswered, reachable: true)
        try await settled("the hub is connected") { app.hub?.reach == .connected }
        // Give the held check every chance to be mistaken for news.
        for _ in 0..<50 { await Task.yield() }
        #expect(scope.thread.model == nil)
        #expect(scope.transcript.showingSavedHistory)
        #expect(!scope.transcript.showsSavedHistoryNotice)
    }

    @Test func aHubThatCannotBeReachedSaysTheCopyMayBeOld() async throws {
        let hub = Hub()
        let (app, scope) = try await reopened(hub, reads: .answered, reachable: false)
        try await advancing(hub, until: "the hub is out of reach") { app.hub?.reach == .unreachable }
        #expect(scope.transcript.showsSavedHistoryNotice)
    }

    @Test func aFailedCheckSaysTheCopyMayBeOld() async throws {
        let hub = Hub()
        let (app, scope) = try await reopened(hub, reads: .failing, reachable: true)
        try await settled("the check failed") { scope.thread.readFailure != nil }
        #expect(app.hub?.reach == .connected)
        #expect(scope.transcript.showsSavedHistoryNotice)
    }

    @Test func theNoticeGoesWhenTheHubComesBack() async throws {
        let hub = Hub()
        let (app, scope) = try await reopened(hub, reads: .unanswered, reachable: false)
        try await advancing(hub, until: "the hub is out of reach") { app.hub?.reach == .unreachable }
        try #require(scope.transcript.showsSavedHistoryNotice)
        hub.reachable = true
        try await advancing(hub, until: "the hub is connected again") { app.hub?.reach == .connected }
        #expect(scope.thread.model == nil)
        #expect(!scope.transcript.showsSavedHistoryNotice)
    }

    @Test func connectingJustAfterLaunchSaysNothing() async throws {
        let hub = Hub()
        let (app, scope) = try await reopened(hub, reads: .answered, reachable: false)
        #expect(app.hub?.reach == .connecting)
        #expect(scope.transcript.showingSavedHistory)
        #expect(!scope.transcript.showsSavedHistoryNotice)
    }
}

/// A socket to the demo hub that answers, drops or fails the conversation
/// reads sent over it, as the hub's `reads` stand at that moment.
private final class ReadControl: WireTransport {
    private let inner: any WireTransport
    private let reads: @Sendable () -> SavedCopyNoticeTests.Reads
    private let inbound: AsyncStream<Data>
    private let delivered: AsyncStream<Data>.Continuation
    private let pump: Task<Void, Never>

    init(inner: any WireTransport, reads: @escaping @Sendable () -> SavedCopyNoticeTests.Reads) {
        self.inner = inner
        self.reads = reads
        (inbound, delivered) = AsyncStream.makeStream(of: Data.self)
        pump = Task { [delivered] in
            while let frame = try? await inner.receive() { delivered.yield(frame) }
            delivered.finish()
        }
    }

    func send(_ frame: Data) async throws {
        let sent = String(data: frame, encoding: .utf8).flatMap(SentFrame.init)
        let isRead = sent?.method == WireMethod.evenerThreadHistoryRead.name || sent?.method == WireMethod.threadRead.name
        if isRead, let id = sent?.id {
            switch reads() {
            case .answered: break
            case .unanswered: return
            case .failing:
                delivered.yield(Data(#"{"id":\#(id),"error":{"code":-32603,"message":"scripted"}}"#.utf8))
                return
            }
        }
        try await inner.send(frame)
    }

    func receive() async throws -> Data {
        for await frame in inbound { return frame }
        throw WireTransportError.closed
    }

    func close() async {
        pump.cancel()
        delivered.finish()
        await inner.close()
    }
}
