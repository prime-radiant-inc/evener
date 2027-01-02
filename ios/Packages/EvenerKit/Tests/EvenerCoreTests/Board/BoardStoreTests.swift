import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

/// A hub session over a scripted socket whose navigation reads the test
/// answers one at a time.
@MainActor
final class BoardHarness {
    let clock = ManualClock()
    let hub: ScriptedHub
    let session: HubSession
    private(set) var socket: ScriptedTransport?
    /// Frames the client sent that no test has asked for yet.
    private var unclaimed: [SentFrame] = []

    final class Switch: Sendable {
        let on: Mutex<Bool>
        init(_ on: Bool) { self.on = Mutex(on) }
    }

    /// Whether the next handshake declares navigation.
    let servesNavigation: Switch

    /// A harness for `saved`, a new hub unless given.
    init(navigation: Bool = true, saved: SavedHub? = nil, results: [String: String] = [:], features: String = "{}",
         http: any HubHTTPClient = RecordingHTTPClient(), connectionClock: (any ConnectionClock)? = nil) throws {
        let serves = Switch(navigation)
        servesNavigation = serves
        let navigationAnswer = #"{"version":1,"generationId":"nav","sequence":0,"readVersions":[3]}"#
        hub = ScriptedHub(autoReply: { sent in
            guard let frame = SentFrame(sent), let id = frame.id else { return [] }
            if let method = frame.method, let result = results[method] { return [#"{"id":\#(id),"result":\#(result)}"#] }
            guard frame.method == "initialize" else { return [] }
            let answer = initializeAnswer(features: features, navigation: serves.on.withLock { $0 } ? navigationAnswer : nil)
            return [#"{"id":\#(id),"result":\#(answer)}"#]
        })
        session = try HubSession(
            hub: saved ?? savedHub(), client: ClientInfo(name: "evener-ios", version: "0.1.0"), dial: hub.dialer,
            http: http, clock: clock, connectionClock: connectionClock)
    }

    /// Connects, or reconnects after a drop, and takes the new socket.
    func connect() async throws {
        if socket == nil { await session.start() } else { await session.resume() }
        socket = try await hub.nextConnection()
        unclaimed = []
    }

    /// Takes the socket of a connection the client opened on its own.
    func takeConnection() async throws {
        socket = try await hub.nextConnection()
        unclaimed = []
    }

    func drop() async {
        socket?.dropFromHub()
        await eventually {
            if case .waitingToRetry = self.session.connectionState { return true }
            return false
        }
    }

    /// The next frame the client sent for `method` that `matches` accepts.
    func next(_ method: String, where matches: (SentFrame) -> Bool = { _ in true }) async -> SentFrame? {
        if let index = unclaimed.firstIndex(where: { $0.method == method && matches($0) }) {
            return unclaimed.remove(at: index)
        }
        while let text = await socket?.nextSent() {
            guard let frame = SentFrame(text) else { continue }
            if frame.method == method, matches(frame) { return frame }
            unclaimed.append(frame)
        }
        return nil
    }

    /// The next navigation read of `key`.
    func read(_ key: NavigationResourceKey) async -> SentFrame? {
        let params = key.readParams()
        return await next(WireMethod.evenerNavigationRead.name) {
            (try? $0.params(as: NavigationReadParams.self)) == params
        }
    }

    func reply<R: Encodable>(_ frame: SentFrame?, _ result: R) {
        guard let id = frame?.id, let data = try? JSONEncoder().encode(result) else {
            Issue.record("nothing to answer")
            return
        }
        socket?.deliver(#"{"id":\#(id),"result":\#(String(decoding: data, as: UTF8.self))}"#)
    }

    func fail(_ frame: SentFrame?, code: Int = -32603) {
        guard let id = frame?.id else {
            Issue.record("nothing to answer")
            return
        }
        socket?.deliver(#"{"id":\#(id),"error":{"code":\#(code),"message":"failed"}}"#)
    }

    /// Answers `frame` with a hub error that carries `data`.
    func fail<D: Encodable>(_ frame: SentFrame?, code: Int = -32603, data: D) {
        guard let id = frame?.id, let encoded = try? JSONEncoder().encode(data) else {
            Issue.record("nothing to answer")
            return
        }
        socket?.deliver(#"{"id":\#(id),"error":{"code":\#(code),"message":"failed","data":\#(String(decoding: encoded, as: UTF8.self))}}"#)
    }

    func notify<P: Codable & Sendable>(_ notification: WireNotification<P>, _ params: P) {
        guard let data = try? JSONEncoder().encode(params) else { return }
        socket?.deliver(#"{"method":"\#(notification.name)","params":\#(String(decoding: data, as: UTF8.self))}"#)
    }

    /// Answers the boot reads: Live, Needs you, the pin catalog, and the
    /// manifest.
    func answerBoot(
        live: [NavigationSessionSummary] = [],
        liveRemaining: Int = 0,
        needsYou: [NavigationSessionSummary] = [],
        pins: [NavigationPinSectionDescriptor] = [],
        revision: UInt = 1,
        testRuns: Int = 0
    ) async {
        let liveKey = NavigationResourceKey.section(.live, offset: 0, limit: 50)
        let needsYouKey = NavigationResourceKey.section(.needsYou, offset: 0, limit: 50)
        let pinKey = NavigationResourceKey.pinCatalog(offset: 0, limit: 100)
        reply(await read(liveKey), NavFixture.response(liveKey, sessions: live, remaining: liveRemaining, revision: revision))
        reply(await read(needsYouKey), NavFixture.response(needsYouKey, sessions: needsYou, revision: revision))
        reply(await read(pinKey), NavFixture.response(pinKey, pinSections: pins, revision: revision))
        reply(await read(.manifest), NavFixture.manifestResponse(revision: revision, testRuns: testRuns))
    }

    /// Every frame the client sent before a probe call made now, that no
    /// test has asked for yet: what went out, with nothing still on its way.
    func sentBeforeProbe() async -> [SentFrame] {
        // A child task, so the test's time limit ends the probe's call too. A
        // cancelled `next` returns without answering it, and the call's own
        // timeout runs on a clock nothing advances.
        async let probe: Void = { [session] in
            _ = try? await session.call(.threadUnsubscribe, ThreadUnsubscribeParams(ref: "probe"))
        }()
        if let id = await next(WireMethod.threadUnsubscribe.name)?.id {
            socket?.deliver(#"{"id":\#(id),"result":{}}"#)
        }
        await probe
        return unclaimed
    }

    func close() async {
        await session.close()
    }
}

extension SentFrame {
    /// The navigation read this frame sends, if it is one.
    var navigationRead: NavigationReadParams? {
        method == WireMethod.evenerNavigationRead.name ? try? params(as: NavigationReadParams.self) : nil
    }
}

/// Port of `mobile-native/src/board/boardData.test.ts` and the Board's
/// seen, activity, and project behavior, over a real hub session and a
/// scripted socket.
@MainActor
@Suite(.timeLimit(.minutes(1)))
struct BoardStoreTests {
    @Test func conversationArchiveRequiresAnUnarchivedStoppedRoot() async throws {
        let (_, hub) = try await AppHarness.exploring()
        let board = hub.board
        let running = DemoHub.ref(of: .working)
        let idle = DemoHub.ref(of: .long)
        let stopped = DemoHub.ref(of: .ended)

        #expect(await board.stoppedSessionToArchive(running) == nil)
        #expect(await board.stoppedSessionToArchive(idle) == nil)
        let candidate = await board.stoppedSessionToArchive(stopped)
        let row = try #require(candidate)
        #expect(row.ref == stopped)
        let showing = board.observe()
        defer { showing.end() }
        #expect(await board.archive(row) == .confirmed)
        #expect(await board.stoppedSessionToArchive(stopped) == nil)
    }

    let liveKey = NavigationResourceKey.section(.live, offset: 0, limit: 50)
    let needsYouKey = NavigationResourceKey.section(.needsYou, offset: 0, limit: 50)

    func started(features: String = "{}", persistence: any Persistence = InMemoryPersistence()) async throws -> (BoardHarness, BoardStore) {
        let harness = try BoardHarness(features: features)
        let store = BoardStore(session: harness.session, persistence: persistence)
        store.start()
        try await harness.connect()
        return (harness, store)
    }

    func row(_ ref: String, state: String = "idle", _ edit: (inout NavigationSessionSummary) -> Void = { _ in })
        -> NavigationSessionSummary
    {
        NavFixture.session(ref, state: state) { row in
            row.live = true
            edit(&row)
        }
    }

    @Test func readsTheBoardWhenTheSessionIsReady() async throws {
        let (harness, store) = try await started()
        let observation = store.observe()
        defer { observation.end() }
        await harness.answerBoot(
            live: [row("local:work", state: "active"), row("local:done")],
            needsYou: [row("local:ask", state: "awaiting") { $0.askPending = true }])
        await until { store.loaded && !store.reading }
        #expect(store.servesNavigation == true)
        #expect(store.bands.needsYou.map(\.ref) == ["local:ask"])
        let deck = NeedsYouDeck()
        deck.sync(with: store)
        #expect(deck.next(after: "local:ask") == nil)
        #expect(deck.next(after: "local:work") == "local:ask")
        #expect(store.bands.working.map(\.ref) == ["local:work"])
        #expect(store.bands.idle.map(\.ref) == ["local:done"])
        #expect(store.manifest != nil)
        #expect(!store.retained && !store.failed)
        // The pulse is polled once the Board reads.
        #expect(await harness.next(WireMethod.evenerActivityRead.name) != nil)
        store.stop()
        await harness.close()
    }

    @Test func aHubWithoutNavigationReadsNothing() async throws {
        let harness = try BoardHarness(navigation: false)
        let store = BoardStore(session: harness.session)
        store.start()
        try await harness.connect()
        await until { store.servesNavigation == false }
        #expect(!store.loaded)
        store.stop()
        await harness.close()
    }

    @Test func aBoardRowKeepsTheManagersScope() async throws {
        let (harness, store) = try await started()
        let observation = store.observe()
        defer { observation.end() }
        await harness.answerBoot(live: [
            row("local:global") { $0.manager = true },
            row("local:project") {
                $0.manager = true
                $0.projectManager = true
            },
        ])
        await until { store.loaded && !store.reading }
        let rows = Dictionary(uniqueKeysWithValues: store.live.rows.map { ($0.ref, $0) })
        #expect(rows["local:global"]?.summary.manager == true)
        #expect(rows["local:global"]?.summary.projectManager == false)
        #expect(rows["local:project"]?.summary.manager == true)
        #expect(rows["local:project"]?.summary.projectManager == true)
        store.stop()
        await harness.close()
    }

    // A hub that stops serving navigation leaves the Board with what it last
    // read, said to be from an earlier connection, as across a reconnect.
    @Test func aHubThatStopsServingNavigationKeepsTheRowsAsRetained() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot(live: [row("local:old")])
        await until { store.loaded && !store.reading }
        #expect(!store.retained)
        harness.servesNavigation.on.withLock { $0 = false }
        await harness.drop()
        try await harness.connect()
        await until { store.servesNavigation == false }
        #expect(store.retained)
        #expect(store.showsLoadNote)
        #expect(store.bands.idle.map(\.ref) == ["local:old"])
        #expect(store.manifest != nil)

        // Served again, the fresh reads replace them.
        harness.servesNavigation.on.withLock { $0 = true }
        await harness.drop()
        #expect(!store.showsLoadNote)
        try await harness.connect()
        await harness.answerBoot(live: [row("local:new")])
        await until { !store.retained && !store.reading }
        #expect(!store.showsLoadNote)
        #expect(store.bands.idle.map(\.ref) == ["local:new"])
        store.stop()
        await harness.close()
    }

    @Test func liveOrderSurvivesRelaunchAndLeavesProjectsAndPageReadsAlone() async throws {
        let persistence = InMemoryPersistence()
        let (harness, store) = try await started(persistence: persistence)
        let manager = row("local:manager", state: "awaiting") {
            $0.manager = true; $0.projectManager = true; $0.askPending = true
            $0.createdAt = "2026-11-01T00:00:00Z"; $0.updatedAt = $0.createdAt
        }
        let failure = row("local:failure", state: "errored") {
            $0.createdAt = "2026-12-01T00:00:00Z"; $0.updatedAt = "2026-12-03T00:00:00Z"
        }
        let question = row("local:question", state: "awaiting") {
            $0.askPending = true; $0.createdAt = "2026-12-02T00:00:00Z"; $0.updatedAt = $0.createdAt
        }
        await harness.answerBoot(live: [failure, question, manager], needsYou: [failure, question, manager])
        await until { store.loaded && !store.reading }
        let deck = NeedsYouDeck()
        deck.sync(with: store)
        let card = try #require(deck.cards.first { $0.ref == failure.ref })
        #expect(store.live.rows.map(\.ref) == [manager.ref, question.ref, failure.ref])
        #expect(store.bands.needsYou.map(\.ref) == [manager.ref, question.ref, failure.ref])
        #expect(deck.cards.map(\.ref) == [manager.ref, question.ref, failure.ref])
        #expect(deck.next(after: nil) == manager.ref)
        #expect(deck.next(after: manager.ref) == question.ref)
        #expect(deck.next(after: failure.ref) == manager.ref)
        store.selectLiveOrder(.lastActivity)
        deck.sync(with: store)
        #expect(store.live.rows.map(\.ref) == [manager.ref, failure.ref, question.ref])
        #expect(store.bands.needsYou.map(\.ref) == [manager.ref, failure.ref, question.ref])
        #expect(deck.cards.map(\.ref) == [manager.ref, failure.ref, question.ref])
        #expect(deck.next(after: nil) == manager.ref)
        #expect(deck.next(after: manager.ref) == failure.ref)
        #expect(deck.next(after: question.ref) == manager.ref)
        #expect(deck.cards.first { $0.ref == failure.ref } === card)
        #expect(await harness.sentBeforeProbe().allSatisfy { $0.navigationRead == nil })
        store.stop()
        let restored = BoardStore(session: harness.session, persistence: persistence)
        #expect(restored.liveOrder == .lastActivity)
        #expect(restored.projectOrder == .created)
        await harness.close()
    }

    @Test func anUnreadDeckDoesNotReportAnEmptyQueue() async throws {
        let (harness, store) = try await started()
        let deck = NeedsYouDeck()
        harness.reply(await harness.read(liveKey), NavFixture.response(liveKey, sessions: [row("local:live")]))
        await until { !store.bands.idle.isEmpty }
        deck.sync(with: store)
        #expect(!deck.confirmedEmpty)
        harness.reply(await harness.read(needsYouKey), NavFixture.response(needsYouKey))
        await until { store.needsYouWalked }
        deck.sync(with: store)
        #expect(deck.confirmedEmpty)
        store.stop()
        await harness.close()
    }

    @Test func waitsForInterleavedNeedsYouPagesBeforeOfferingTheNextSession() async throws {
        let (harness, store) = try await started()
        // The hub sends failures first and questions oldest activity first.
        // The Board's creation order puts the second page between them.
        let failures = (0..<49).map { index in
            row("local:n\(index)", state: "errored") {
                $0.createdAt = "2026-12-01T00:00:00Z"; $0.updatedAt = $0.createdAt
            }
        }
        let newest = row("local:newest", state: "awaiting") {
            $0.askPending = true; $0.createdAt = "2026-12-03T00:00:00Z"; $0.updatedAt = $0.createdAt
        }
        let middle = row("local:middle", state: "awaiting") {
            $0.askPending = true; $0.createdAt = "2026-12-02T00:00:00Z"; $0.updatedAt = "2026-12-04T00:00:00Z"
        }
        harness.reply(await harness.read(liveKey), NavFixture.response(liveKey, sessions: []))
        harness.reply(await harness.read(needsYouKey), NavFixture.response(needsYouKey, sessions: failures + [newest], remaining: 1))
        let second = needsYouKey.at(offset: 50)
        await until { store.bands.needsYou.count == 50 }
        let deck = NeedsYouDeck()
        deck.sync(with: store)
        #expect(!deck.complete)
        #expect(deck.cards.count == 50)
        #expect(deck.next(from: nil) == nil)
        #expect(deck.cards.first?.ref == newest.ref)
        let last = try #require(deck.cards.last?.ref)
        #expect(deck.next(after: nil) == nil)
        #expect(deck.next(after: newest.ref) == nil)
        #expect(deck.next(after: last) == nil)
        harness.reply(await harness.read(second), NavFixture.response(second, sessions: [middle]))
        await until { store.bands.needsYou.count == 51 }
        deck.sync(with: store)
        #expect(deck.complete)
        #expect(deck.next(from: nil) == newest.ref)
        #expect(deck.next(after: newest.ref) == middle.ref)
        #expect(deck.next(after: last) == newest.ref)
        store.stop()
        await harness.close()
    }

    @Test func pagesLiveOnRequest() async throws {
        let (harness, store) = try await started()
        let page = (0..<50).map { row("local:l\($0)") }
        harness.reply(await harness.read(liveKey), NavFixture.response(liveKey, sessions: page, remaining: 3))
        await until { store.live.rows.count == 50 }
        #expect(store.live.remaining == 3)
        Task { await store.loadMoreLive() }
        let next = liveKey.at(offset: 50)
        harness.reply(await harness.read(next), NavFixture.response(next, sessions: [row("local:more")]))
        await until { store.live.rows.count == 51 }
        store.stop()
        await harness.close()
    }

    @Test func recoversTheFirstWorkingRowBeyondAFailedLivePage() async throws {
        let persistence = InMemoryPersistence()
        let (harness, store) = try await started(persistence: persistence)
        let page = (0..<50).map { row("local:l\($0)") }
        await harness.answerBoot(live: page, liveRemaining: 1)
        await until { store.loaded && !store.reading }
        let restored = BoardStore(session: harness.session, persistence: persistence)
        #expect(restored.live.rows.count == page.count)
        #expect(!restored.liveComplete)

        let next = liveKey.at(offset: page.count)
        Task { await store.loadMoreLive() }
        harness.fail(await harness.read(next))
        await until { store.failed && !store.reading }
        await settle()
        harness.clock.advance(by: RetryBackoff.delay(afterFailures: 1))
        let refresh = await harness.read(liveKey)
        #expect(store.live.rows.count == page.count)
        harness.reply(refresh, NavFixture.response(liveKey, sessions: page, remaining: 1))
        harness.reply(await harness.read(next), NavFixture.response(next, sessions: [row("local:more", state: "active")]))
        await until { store.bands.working.map(\.ref) == ["local:more"] }
        #expect(store.liveComplete)
        store.stop()
        await harness.close()
    }

    @Test func readsEachPinnedSectionTheCatalogLists() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot(pins: [NavFixture.pinSection("release", count: 1)])
        let section = NavigationResourceKey.pinSection(id: "release", offset: 0, limit: 50)
        harness.reply(await harness.read(section), NavFixture.response(section, sessions: [row("local:pinned")]))
        await until { store.pinSections.first?.page.loaded == true }
        #expect(store.pinSections.map(\.id) == ["release"])
        #expect(store.pinSections.first?.page.rows.map(\.ref) == ["local:pinned"])
        await harness.drop()
        let pinned = SavedConversation(ref: "local:pinned", title: "")
        #expect(store.showsPinsAndProjects)
        #expect(store.recentConversations(in: [pinned], deck: NeedsYouDeck()).isEmpty)
        store.stop()
        await harness.close()
    }

    @Test func aSavedPinRemainsReachableWhenTheConnectionDropsBeforeLive() async throws {
        let (harness, store) = try await started()
        let pinned = SavedConversation(ref: "local:pinned", title: "")
        let catalog = NavigationResourceKey.pinCatalog(offset: 0, limit: 100)
        let pins = [NavFixture.pinSection("release", count: 1)]
        harness.reply(await harness.read(catalog), NavFixture.response(catalog, pinSections: pins))
        let section = NavigationResourceKey.pinSection(id: "release", offset: 0, limit: 50)
        harness.reply(await harness.read(section), NavFixture.response(section, sessions: [row(pinned.ref)]))
        await until { store.pinSections.first?.page.loaded == true }
        await harness.drop()
        #expect(!store.loaded)
        #expect(store.bands == BoardBands())
        #expect(store.pinSections.first?.page.rows.map(\.ref) == [pinned.ref])
        #expect(!store.showsPinsAndProjects)
        let recent = store.recentConversations(in: [pinned], deck: NeedsYouDeck())
        #expect(recent.map(\.ref) == [pinned.ref])
        store.stop()
        await harness.close()
    }

    @Test func rereadsWhatTheHubInvalidates() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot(live: [row("local:a")])
        await until { store.loaded && !store.reading }
        harness.notify(.evenerNavigationInvalidated, NavFixture.invalidated(sequence: 1, NavFixture.liveTarget(revision: 2)))
        harness.reply(
            await harness.read(liveKey), NavFixture.response(liveKey, sessions: [row("local:b")], revision: 2))
        await until { store.bands.idle.map(\.ref) == ["local:b"] }
        store.stop()
        await harness.close()
    }

    @Test func savesAnUnchangedBoardAfterTheDiskRecovers() async throws {
        let persistence = FlakyPersistence()
        persistence.failSaves(true)
        let harness = try BoardHarness()
        let store = BoardStore(session: harness.session, persistence: persistence)
        store.start()
        try await harness.connect()
        let rows = [row("local:saved")]
        await harness.answerBoot(live: rows)
        try await settled("initial live board") { store.loaded && !store.reading }
        persistence.failSaves(false)
        await harness.drop()
        try await harness.connect()
        await harness.answerBoot(live: rows)
        try await settled("the unchanged board has been refreshed") { !store.retained && !store.reading }
        let reopened = BoardStore(session: harness.session, persistence: persistence)
        #expect(reopened.bands.idle.map(\.ref) == rows.map(\.ref))
        store.stop()
        await harness.close()
    }

    // The rows stay until the new connection's read of them lands.
    @Test func keepsTheRowsAcrossAReconnectUntilTheNewReadsLand() async throws {
        let storage = InMemoryPersistence()
        let (harness, store) = try await started(persistence: storage)
        let cache = ConversationCache(persistence: storage)
        let access = cache.bind(harness.session.hub)
        for ref in ["local:old", "remote:old", "local:new"] {
            #expect(await cache.save(ConversationFixtures.checkpoint(ref), for: access))
        }
        let saved = await cache.list(access)
        let known = row("local:uncached", state: "active") { $0.project = "project" }
        await harness.answerBoot(live: [row("local:old"), known])
        await until { store.loaded && !store.reading }
        let deck = NeedsYouDeck()
        #expect(store.recentConversations(in: saved, deck: deck).isEmpty)
        let lastUpdate = harness.clock.wallTime()
        #expect(store.updatedAt == lastUpdate)
        await harness.drop()
        harness.clock.advance(by: .seconds(90))
        let restored = BoardStore(session: harness.session, persistence: storage)
        let extras = saved.filter { $0.ref != "local:old" }
        for board in [store, restored] {
            #expect(board.updatedAt == lastUpdate)
            #expect(board.bands.working.map(\.summary) == [known])
            #expect(board.recentConversations(in: saved, deck: deck) == extras)
            #expect(board.bands.needsYou.isEmpty)
            #expect(board.fleetRow("local:new") == nil)
        }
        try await harness.connect()
        let read = await harness.read(liveKey)
        await until { store.retained }
        #expect(store.bands.idle.map(\.ref) == ["local:old"])
        #expect(store.recentConversations(in: saved, deck: deck) == extras)
        #expect(store.updatedAt == lastUpdate)
        #expect(store.reading)
        harness.reply(read, NavFixture.response(liveKey, sessions: [row("local:new")]))
        await until { store.bands.idle.map(\.ref) == ["local:new"] }
        #expect(store.updatedAt == lastUpdate)
        #expect(!store.recentConversations(in: saved, deck: deck).contains { $0.ref == "local:new" })
        harness.reply(await harness.read(needsYouKey), NavFixture.response(needsYouKey))
        harness.reply(await harness.read(.pinCatalog(offset: 0, limit: 100)), NavFixture.response(.pinCatalog(offset: 0, limit: 100)))
        harness.reply(await harness.read(.manifest), NavFixture.manifestResponse())
        await until { !store.retained }
        #expect(store.recentConversations(in: saved, deck: deck).isEmpty)
        #expect(store.updatedAt == harness.clock.wallTime())
        store.stop()
        await harness.close()
    }

    @Test func anEmptyFreshReadReplacesTheKeptRows() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot(live: [row("local:old")])
        await until { store.loaded && !store.reading }
        await harness.drop()
        try await harness.connect()
        harness.reply(await harness.read(liveKey), NavFixture.response(liveKey))
        await until { store.bands.idle.isEmpty }
        store.stop()
        await harness.close()
    }

    @Test func pauseDropsTheReadsAndResumeReadsAgain() async throws {
        let (harness, store) = try await started()
        _ = await harness.read(liveKey)
        store.pause()
        await until { !store.reading }
        store.resume()
        harness.reply(await harness.read(liveKey), NavFixture.response(liveKey, sessions: [row("local:a")]))
        await until { store.loaded }
        #expect(store.bands.idle.map(\.ref) == ["local:a"])
        store.stop()
        await harness.close()
    }

    // Nothing else would retry a failed read on an idle hub.
    @Test(arguments: [false, true])
    func retriesAFailedReadAfterTheBackoff(retainingRows: Bool) async throws {
        let (harness, store) = try await started()
        if retainingRows {
            await harness.answerBoot(live: [row("local:working", state: "active")])
            await until { store.loaded && !store.reading }
            await harness.drop()
            try await harness.connect()
        }
        harness.fail(await harness.read(liveKey))
        harness.reply(await harness.read(needsYouKey), NavFixture.response(needsYouKey))
        harness.reply(await harness.read(.pinCatalog(offset: 0, limit: 100)), NavFixture.response(.pinCatalog(offset: 0, limit: 100)))
        harness.reply(await harness.read(.manifest), NavFixture.manifestResponse())
        await until { store.failed && !store.reading }
        let saved = SavedConversation(ref: "local:saved", title: "")
        let recent = store.recentConversations(in: [saved], deck: NeedsYouDeck())
        #expect(recent == [saved])
        #expect(store.bands.working.map(\.ref) == (retainingRows ? ["local:working"] : []))
        #expect(store.showsLoadNote)
        // Let the retry go to sleep on the clock before moving it.
        await settle()
        harness.clock.advance(by: RetryBackoff.delay(afterFailures: 1))
        await harness.answerBoot(live: [row("local:a")])
        await until { store.loaded && !store.reading && !store.retained }
        #expect(!store.failed)
        #expect(!store.showsLoadNote)
        #expect(store.bands.idle.map(\.ref) == ["local:a"])
        store.stop()
        await harness.close()
    }

    @Test func readsProjectsWhenShownAndAProjectsSessionsWhenExpanded() async throws {
        let (harness, store) = try await started()
        store.showProjects()
        let catalog = NavigationResourceKey.catalog(.projects, offset: 0, limit: BoardStore.projectCatalogLimit)
        var project = NavFixture.project("evener")
        project.sources = ["local", "peer"]
        harness.reply(await harness.read(catalog), NavFixture.response(catalog, projects: [project]))
        await until { store.projects.rows.map(\.key) == ["evener"] }
        store.expand(projectKey: "evener")
        let current = NavigationResourceKey.projectPage(projectKey: "evener", tier: .current, offset: 0, limit: 20, catalog: .projects)
        let recent = NavigationResourceKey.projectPage(projectKey: "evener", tier: .recent, offset: 0, limit: 20, catalog: .projects)
        harness.reply(await harness.read(current), NavFixture.response(current, sessions: [row("local:today")]))
        let older = NavFixture.session("peer:older") { $0.hostId = "peer" }
        harness.reply(await harness.read(recent), NavFixture.response(recent, sessions: [row("local:today"), older]))
        await until { store.projectGroups.first?.recent.loaded == true }
        let group = try #require(store.projectGroups.first)
        #expect(group.expanded)
        #expect(group.sessions.map(\.ref) == ["local:today", "peer:older"])
        let saved = group.sessions.map { SavedConversation(ref: $0.ref, title: $0.summary.title) }
        let deck = NeedsYouDeck()
        #expect(!store.loaded)
        #expect(store.showsPinsAndProjects)
        #expect(store.recentConversations(in: saved, deck: deck).isEmpty)

        await harness.drop()
        try await harness.connect()
        project.sources = ["local"]
        var other = NavFixture.project("other")
        other.sources = ["third"]
        harness.reply(await harness.read(catalog), NavFixture.response(catalog, projects: [project, other]))
        await until { store.projects.rows.count == 2 }
        await harness.drop()
        let retained = try #require(store.projectGroups.first)
        #expect(retained.expanded)
        let visibleByHost = retained.sessions.filter { retained.project.boardHosts.contains($0.hostId) }
        #expect(visibleByHost.map(\.ref) == ["local:today"])
        #expect(retained.sessions.map(\.ref) == ["local:today", "peer:older"])
        #expect(store.recentConversations(in: saved, deck: deck).isEmpty)
        #expect(store.recentConversations(in: saved, deck: deck, groupedByHost: true).map(\.ref) == ["peer:older"])

        store.collapse(projectKey: "evener")
        #expect(store.projectGroups.first?.expanded == false)
        #expect(store.recentConversations(in: saved, deck: deck) == saved)
        store.stop()
        await harness.close()
    }

    @Test func projectSearchFindsMatchesPastTheFirstCatalogPage() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot()
        let limit = BoardStore.projectCatalogLimit
        let catalog = NavigationResourceKey.catalog(.projects, offset: 0, limit: limit)
        let first = (0..<limit).map { NavFixture.project("project-\($0)") }
        store.showProjects()
        harness.reply(await harness.read(catalog), NavFixture.response(catalog, projects: first, remaining: 1))
        try await settled("first catalog page loaded") { store.projects.loaded }
        store.search.setQuery("orchard")
        try await settled("search requests the next catalog page") { store.projects.loading }
        let next = catalog.at(offset: limit)
        harness.fail(await harness.read(next))
        try await settled("only the project search needs retrying") { store.projects.failed && !store.reading }
        await settle()
        harness.clock.advance(by: RetryBackoff.delay(afterFailures: 1))
        harness.reply(await harness.read(next), NavFixture.response(next, projects: [NavFixture.project("orchard")]))
        try await settled("the second-page project is searchable") {
            store.search.projectResults(in: store.projects.rows).map(\.key) == ["orchard"]
        }
        store.stop()
        await harness.close()
    }

    /// Shows Projects, reads the catalog with one project, and expands it
    /// with one session in each tier.
    func expandedProject(_ harness: BoardHarness, _ store: BoardStore) async {
        store.showProjects()
        let catalog = NavigationResourceKey.catalog(.projects, offset: 0, limit: BoardStore.projectCatalogLimit)
        harness.reply(await harness.read(catalog), NavFixture.response(catalog, projects: [NavFixture.project("evener")]))
        await until { store.projects.loaded }
        store.expand(projectKey: "evener")
    }

    let currentKey = NavigationResourceKey.projectPage(projectKey: "evener", tier: .current, offset: 0, limit: 20, catalog: .projects)
    let recentKey = NavigationResourceKey.projectPage(projectKey: "evener", tier: .recent, offset: 0, limit: 20, catalog: .projects)

    @Test func changingProjectOrderReadsBothTiersInThatOrderAndKeepsExpansion() async throws {
        let (harness, store) = try await started(features: #"{"navigationProjectSort":true}"#)
        await harness.answerBoot()
        await expandedProject(harness, store)
        let newestCreation = row("local:new") { $0.createdAt = "2026-12-01T00:00:00Z"; $0.updatedAt = $0.createdAt }
        let latestActivity = row("local:active") { $0.createdAt = "2026-11-01T00:00:00Z"; $0.updatedAt = "2026-12-02T00:00:00Z" }
        harness.reply(await harness.read(currentKey), NavFixture.response(currentKey, sessions: [latestActivity]))
        harness.reply(await harness.read(recentKey), NavFixture.response(recentKey, sessions: [newestCreation]))
        await until { store.projectGroups.first?.sessions.map(\.ref) == [newestCreation.ref, latestActivity.ref] }

        store.selectProjectOrder(.lastActivity)
        let current = NavigationResourceKey.projectPage(projectKey: "evener", tier: .current, offset: 0, limit: 20, catalog: .projects, order: .lastActivity)
        let recent = NavigationResourceKey.projectPage(projectKey: "evener", tier: .recent, offset: 0, limit: 20, catalog: .projects, order: .lastActivity)
        harness.reply(await harness.read(current), NavFixture.response(current, sessions: [latestActivity]))
        harness.reply(await harness.read(recent), NavFixture.response(recent, sessions: [newestCreation]))
        await until { store.projectGroups.first?.sessions.map(\.ref) == [latestActivity.ref, newestCreation.ref] }
        #expect(store.projectGroups.first?.expanded == true)
        store.stop()
        await harness.close()
    }

    @Test func aHubWithoutSortedPagesReordersTheLoadedSessionsWithoutASortRequest() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot()
        await expandedProject(harness, store)
        let new = row("local:new") { $0.createdAt = "2026-12-01T00:00:00Z" }
        let active = row("local:active") { $0.createdAt = "2026-11-01T00:00:00Z"; $0.updatedAt = "2026-12-02T00:00:00Z" }
        let pm = row("local:pm") {
            $0.manager = true; $0.projectManager = true
            $0.createdAt = "2026-10-01T00:00:00Z"; $0.updatedAt = $0.createdAt
        }
        let past = row("local:past") {
            $0.manager = true; $0.projectManager = true; $0.live = false
            $0.createdAt = "2026-10-02T00:00:00Z"; $0.updatedAt = $0.createdAt
        }
        let ended = row("local:ended", state: "ended") {
            $0.manager = true; $0.projectManager = true; $0.live = false
            $0.createdAt = "2026-10-04T00:00:00Z"; $0.updatedAt = $0.createdAt
        }
        let global = row("local:global") {
            $0.manager = true
            $0.createdAt = "2026-09-01T00:00:00Z"; $0.updatedAt = "2026-10-15T00:00:00Z"
        }
        harness.reply(await harness.read(currentKey), NavFixture.response(currentKey, sessions: [active]))
        harness.reply(
            await harness.read(recentKey),
            NavFixture.response(recentKey, sessions: [new, pm, past, ended, global]))
        let created = [pm.ref, new.ref, active.ref, ended.ref, past.ref, global.ref]
        await until { store.projectGroups.first?.recent.loaded == true && store.projectGroups.first?.current.loaded == true }
        #expect(store.projectGroups.first?.sessions.map(\.ref) == created)
        store.selectProjectOrder(.lastActivity)
        #expect(
            store.projectGroups.first?.sessions.map(\.ref)
                == [pm.ref, active.ref, new.ref, global.ref, ended.ref, past.ref])
        #expect(await harness.sentBeforeProbe().allSatisfy { $0.navigationRead == nil })
        store.stop()
        await harness.close()
    }

    // A failed project read is the project browser's to retry: the Board
    // does not reread everything for it.
    @Test func aFailedProjectCatalogReadIsRetriedOnItsOwn() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot()
        await until { store.loaded && !store.reading }
        store.showProjects()
        let catalog = NavigationResourceKey.catalog(.projects, offset: 0, limit: BoardStore.projectCatalogLimit)
        harness.fail(await harness.read(catalog))
        await until { store.projects.failed && !store.reading }
        #expect(!store.failed)
        await settle()
        harness.clock.advance(by: RetryBackoff.delay(afterFailures: 1))
        await settle()
        #expect(await harness.sentBeforeProbe().allSatisfy { $0.navigationRead == nil })

        store.pause()
        store.resume()
        harness.reply(await harness.read(catalog), NavFixture.response(catalog, projects: [NavFixture.project("evener")]))
        await until { store.projects.loaded && !store.projects.failed }
        #expect(store.projects.rows.map(\.key) == ["evener"])
        store.stop()
        await harness.close()
    }

    @Test func aFailedProjectTierReadIsRetriedOnItsOwn() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot()
        await expandedProject(harness, store)
        harness.fail(await harness.read(currentKey))
        harness.reply(await harness.read(recentKey), NavFixture.response(recentKey, sessions: [row("local:older")]))
        await until { store.projectGroups.first?.current.failed == true && !store.reading }
        #expect(!store.failed)
        await settle()
        harness.clock.advance(by: RetryBackoff.delay(afterFailures: 1))
        await settle()
        #expect(await harness.sentBeforeProbe().allSatisfy { $0.navigationRead == nil })

        store.pause()
        store.resume()
        harness.reply(await harness.read(currentKey), NavFixture.response(currentKey, sessions: [row("local:today")]))
        await until { store.projectGroups.first?.current.loaded == true }
        #expect(store.projectGroups.first?.sessions.map(\.ref) == ["local:today", "local:older"])
        store.stop()
        await harness.close()
    }

    // A project the person collapsed before a reconnect is not read again
    // by the new connection, so nothing it showed may hold the Board in
    // its retained state.
    @Test func aCollapsedProjectDoesNotHoldTheBoardRetainedAfterAReconnect() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot()
        await expandedProject(harness, store)
        harness.reply(await harness.read(currentKey), NavFixture.response(currentKey, sessions: [row("local:today")]))
        harness.reply(await harness.read(recentKey), NavFixture.response(recentKey, sessions: [row("local:older")]))
        await until { store.projectGroups.first?.recent.loaded == true }
        store.collapse(projectKey: "evener")
        await until { !store.reading }

        await harness.drop()
        try await harness.connect()
        await harness.answerBoot()
        let catalog = NavigationResourceKey.catalog(.projects, offset: 0, limit: BoardStore.projectCatalogLimit)
        harness.reply(await harness.read(catalog), NavFixture.response(catalog, projects: [NavFixture.project("evener")]))
        await until { !store.retained && !store.reading }
        #expect(!store.retained)
        store.stop()
        await harness.close()
    }

    // Returning to the app reads what a pause cut off, without the person
    // having to collapse and expand the project again.
    @Test func resumeReadsAProjectsTiersThatAPauseCutOff() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot()
        await expandedProject(harness, store)
        _ = await harness.read(currentKey)
        _ = await harness.read(recentKey)
        store.pause()
        store.resume()
        harness.reply(await harness.read(currentKey), NavFixture.response(currentKey, sessions: [row("local:today")]))
        harness.reply(await harness.read(recentKey), NavFixture.response(recentKey, sessions: [row("local:older")]))
        await until { store.projectGroups.first?.recent.loaded == true && store.projectGroups.first?.current.loaded == true }
        #expect(store.projectGroups.first?.sessions.map(\.ref) == ["local:today", "local:older"])
        store.stop()
        await harness.close()
    }

    // The Board retrying its own failed read is not a new connection: a
    // search already out keeps its request and its answer lands.
    @Test func aBoardRetryLeavesASearchInFlightAlone() async throws {
        let (harness, store) = try await started()
        harness.fail(await harness.read(liveKey))
        harness.reply(await harness.read(needsYouKey), NavFixture.response(needsYouKey))
        harness.reply(
            await harness.read(.pinCatalog(offset: 0, limit: 100)), NavFixture.response(.pinCatalog(offset: 0, limit: 100)))
        harness.reply(await harness.read(.manifest), NavFixture.manifestResponse())
        await until { store.failed && !store.reading }
        store.search.setQuery("evener")
        await settle()
        harness.clock.advance(by: BoardSearch.debounce)
        let search = await harness.next(WireMethod.evenerSearch.name)
        #expect(search != nil)
        // The Board's retry rebinds its readers.
        harness.clock.advance(by: RetryBackoff.delay(afterFailures: 1))
        _ = await harness.read(liveKey)
        await settle()
        harness.reply(search, SearchResponse(live: [], past: []))
        await until { store.search.results != nil }
        #expect(!store.search.searching)
        store.stop()
        await harness.close()
    }

    // MARK: Activity

    func activityReads(_ frames: [SentFrame]) -> Int {
        frames.filter { $0.method == WireMethod.evenerActivityRead.name }.count
    }

    @Test func pollsActivityOnlyWhileSomethingObservesTheBoard() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot()
        await until { store.loaded && !store.reading }
        #expect(activityReads(await harness.sentBeforeProbe()) == 0)
        #expect(!store.pollingActivity)

        let first = store.observe()
        let second = store.observe()
        harness.reply(await harness.next(WireMethod.evenerActivityRead.name), ActivityReadResponse(sessions: []))
        first.end()
        first.end()
        #expect(store.pollingActivity)
        second.end()
        #expect(!store.pollingActivity)
        await settle()
        harness.clock.advance(by: ActivityPoll.interval)
        await settle()
        #expect(activityReads(await harness.sentBeforeProbe()) == 0)
        store.stop()
        await harness.close()
    }

    @Test func pollsActivityOnlyWhileTheConnectionIsReady() async throws {
        let (harness, store) = try await started()
        let observation = store.observe()
        defer { observation.end() }
        await harness.answerBoot()
        harness.reply(await harness.next(WireMethod.evenerActivityRead.name), ActivityReadResponse(sessions: []))
        #expect(store.pollingActivity)
        await harness.drop()
        await until { !store.pollingActivity }

        try await harness.connect()
        await harness.answerBoot()
        await until { store.pollingActivity }
        #expect(await harness.next(WireMethod.evenerActivityRead.name) != nil)
        store.stop()
        await harness.close()
    }

    // MARK: Seen

    let turnEnd = "2026-09-26T12:00:00Z"
    let turnEndMs = 1_790_424_000_000

    func seenMarks(_ frame: SentFrame?) throws -> [String] {
        try #require(frame).params(as: SessionSeenSetParams.self).sessions.map { "\($0.ref)@\($0.seenThrough)" }
    }

    @Test func openingARowMarksItSeenAtOnceAndOnTheHub() async throws {
        let (harness, store) = try await started()
        await harness.answerBoot(live: [row("local:a") { $0.turnEndedAt = turnEnd; $0.unseen = true }])
        await until { store.loaded && !store.reading }
        #expect(store.bands.idle.first?.unseen == true)
        store.opened(ref: "local:a")
        #expect(store.bands.idle.first?.unseen == false)
        let call = await harness.next(WireMethod.evenerSessionSeenSet.name)
        #expect(try seenMarks(call) == ["local:a@\(turnEndMs)"])
        harness.reply(call, SessionSeenSetResponse(ok: true))
        store.stop()
        await harness.close()
    }

    @Test func aVisitMarksTheTurnItLoadsOnceAndTheMotionItSawWhenItLeaves() async throws {
        let (harness, store) = try await started()
        let observation = store.observe()
        defer { observation.end() }
        let earlierMark = "2026-09-26T11:59:00Z"
        await harness.answerBoot(live: [row("local:a", state: "active") { $0.seenThrough = earlierMark }])
        await until { store.loaded && !store.reading }
        harness.reply(
            await harness.next(WireMethod.evenerActivityRead.name),
            ActivityReadResponse(sessions: [
                SessionActivity(ref: "local:a", minutes: [1], runningSubagents: 0, lastMovedAt: turnEndMs + 5000)
            ]))
        await until { store.movedSinceSeen(row("local:a") { $0.seenThrough = earlierMark }) }
        #expect(store.bands.working.first?.unseen == true)
        let visit = store.visit(ref: "local:a")
        visit.conversationLoaded(lastTurnEndedAt: Date(timeIntervalSince1970: Double(turnEndMs) / 1000))
        let first = await harness.next(WireMethod.evenerSessionSeenSet.name)
        #expect(try seenMarks(first) == ["local:a@\(turnEndMs)"])
        harness.reply(first, SessionSeenSetResponse(ok: true))
        // The same turn end again marks nothing.
        visit.conversationLoaded(lastTurnEndedAt: Date(timeIntervalSince1970: Double(turnEndMs) / 1000))
        visit.leave()
        let second = await harness.next(WireMethod.evenerSessionSeenSet.name)
        #expect(try seenMarks(second) == ["local:a@\(turnEndMs + 5000)"])
        harness.reply(second, SessionSeenSetResponse(ok: true))
        store.stop()
        await harness.close()
    }
}
