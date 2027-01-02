import AppWire
import AppWireTypes
import Foundation
import HubPairing
import Synchronization
import Testing
@testable import EvenerCore

@MainActor
@Suite struct OfflineConversationTests {
    @Test func warmReconnectionKeepsThePassageWhileFreshMutationAuthorityIsPending() async throws {
        let wire = FakeThreadWire()
        let stores = ThreadStores(wire: wire, clock: ManualClock())
        let read = WireMethod<ThreadReadParams, ThreadHistoryReadResponse>.evenerThreadHistoryRead
        let turns = [Kit.turn("t", 1, [Kit.item("t", 0)])]
        wire.respond(to: read) { call in
            guard let params = try? call.decoded(ThreadReadParams.self) else { return nil }
            return Kit.read(turns, requestGeneration: params.requestGeneration)
        }
        stores.receive(.connected(generation: 1))
        let handle = stores.open(Kit.ref)
        defer { handle.release() }
        let source: any MutationThreadSource = handle.store
        try await settled("initial authority") { source.thread?.capabilities.send == true }
        wire.respond(to: read) { _ in nil }
        stores.receive(.connected(generation: 2))
        try await settled("the new connection requested a checkpoint") { wire.calls(to: read.name).count >= 2 }
        #expect(handle.store.model?.turns.first?.id == turns.first?.id)
        #expect(source.thread == nil)
        let index = try #require(wire.calls.lastIndex(where: { $0.method == read.name }))
        let params = try wire.calls[index].decoded(ThreadReadParams.self)
        var answer = Kit.read([], requestGeneration: params.requestGeneration)
        answer.changes = HistoryChanges()
        answer.deltaOnly = true
        try wire.resolve(index, with: answer)
        try await settled("fresh permission after reconnect") { source.thread?.capabilities.send == true }
    }

    enum AfterBackground: CaseIterable { case staysInBackground, returnsToForeground, hubCloses }

    // A held synchronous manifest write occupies a worker until the scene transition releases it.
    @Test(.serialized, arguments: AfterBackground.allCases)
    func backgroundingFinishesAReplacementWriteAndHonorsTheCurrentScene(_ next: AfterBackground) async throws {
        let demo = DemoHub(clock: SteppedClock())
        let storage = HeldManifestWrites()
        defer { storage.permits.forEach { $0.signal() } }
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: [demo.savedHub]),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]), persistence: storage,
            http: demo.http, client: ClientInfo(name: "evener-ios-tests", version: "1"), clock: ManualClock())
        dependencies.connect = { hub, client in
            try HubSession(hub: hub, client: client, dial: demo.dialer, http: demo.http,
                clock: ManualClock(), connectionClock: ContinuousConnectionClock())
        }
        let app = AppModel(dependencies: dependencies)
        await app.start()
        let ref = DemoHub.ref(of: .long)
        app.router.open(ref)
        let session = try #require(app.hub?.conversation)
        try await settled("the first checkpoint reached its manifest") { storage.entered >= 1 }
        let suspension = Task {
            await app.sceneChanged(to: .background)
            let reader = ConversationCache(persistence: storage.backing)
            return await reader.read(ref, for: reader.bind(demo.savedHub))?.title
        }
        try await settled("suspension has started") { app.hub?.reach == .paused }
        let hub = try #require(app.hub)
        let title = UUID().uuidString
        _ = try await hub.session.call(.evenerThreadNameSet, ThreadNameSetParams(ref: ref, name: title))
        try await settled("the hub confirmed the new title") { session.thread.model?.name == title }
        session.beganReading()
        storage.permits[0].signal()
        try await settled("the replacement is saving") { storage.entered == 2 }
        switch next {
        case .returnsToForeground: await app.sceneChanged(to: .active)
        case .hubCloses:
            hub.shutDown()
            try await settled("the hub connection closes") { hub.session.connectionState == .closed }
        case .staysInBackground:
            // Give the reader launched by suspension a turn while the
            // replacement write is still held at its manifest.
            for _ in 0..<100 { await Task.yield() }
        }
        storage.permits[1].signal()
        let atSuspend = await suspension.value
        #expect(atSuspend == title)
        switch next {
        case .returnsToForeground:
            let read = try await hub.session.call(.threadRead, ThreadReadParams(ref: ref), timeout: .seconds(5))
            #expect(read.thread.name == title)
        case .staysInBackground:
            try await settled("the background socket suspends") { hub.session.connectionState == .suspended }
        case .hubCloses:
            #expect(hub.session.connectionState == .closed)
        }
    }

    @Test(arguments: [false, true])
    func aSavedFailureHasOneBoardRouteIfTheSocketDropsBeforeNavigationCatchesUp(retry: Bool) async throws {
        let demo = DemoHub(clock: SteppedClock())
        let socket = try await demo.dialer()
        let harness = try AppHarness(saved: [.standard]) { hub, client in
            try HubSession(hub: hub, client: client, dial: { socket }, http: demo.http, connectionClock: SteppedClock())
        }
        let app = harness.app
        await app.start()
        let hub = try #require(app.hub)
        defer { hub.shutDown() }
        let ref = DemoHub.ref(of: .failed)
        try await settled("the failure can retry") {
            !hub.board.reading && !hub.board.needsSavedConversations
                && hub.deck.cards.contains { $0.ref == ref && $0.isAnswerable }
        }
        app.router.open(ref)
        let scope = try #require(hub.conversation)
        await scope.finishSavingConversation()
        // Hold navigation back while the thread and retry continue normally.
        hub.board.pause()
        if retry {
            try #require(scope.retry())
            try await settled("the thread has recovered") { scope.attention == .nothing }
        }
        await socket.close()
        try await settled("the Board needs saved rows") { hub.board.needsSavedConversations }
        app.router.closeConversation()
        try #require(hub.board.bands.needsYou.contains { $0.ref == ref && $0.state == .failed })
        try #require(!hub.board.pinSections.contains { $0.page.rows.contains { $0.ref == ref } })
        try #require(!hub.board.projectGroups.contains { $0.expanded })
        let saved = await hub.savedConversations()
        try #require(saved.contains { $0.ref == ref })
        let cards = hub.deck.cards.filter { $0.ref == ref }
        let recent = hub.board.recentConversations(in: saved, deck: hub.deck).filter { $0.ref == ref }
        #expect(cards.count == (retry ? 0 : 1))
        #expect(cards.count + recent.count == 1)
        let route = try #require(cards.first?.ref ?? recent.first?.ref)
        app.router.open(route)
        #expect(hub.conversation?.ref == ref)
    }

    @Test func aColdOfflineLaunchReadsVisitedHistoryAndWaitsForFreshAuthority() async throws {
        struct Offline: Error {}
        let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let historyDirectory = directory.appending(path: "history")
        let storage = FilePersistence(directory: directory.appending(path: "app"))
        let demo = DemoHub(clock: SteppedClock())
        let clock = ManualClock()
        let connected = Mutex(true)
        var dependencies = AppDependencies(
            credentials: InMemoryHubCredentialStore(hubs: [demo.savedHub]),
            keyValues: InMemoryKeyValueStore(["hubs.installed": "yes"]), persistence: storage,
            http: demo.http, client: ClientInfo(name: "evener-ios-tests", version: "1"), clock: clock)
        dependencies.conversationCacheDirectory = historyDirectory
        dependencies.connect = { hub, client in
            try HubSession(hub: hub, client: client, dial: {
                guard connected.withLock({ $0 }) else { throw Offline() }
                return try await demo.dialer()
            }, http: demo.http, clock: clock)
        }
        let first = AppModel(dependencies: dependencies)
        await first.start()
        let ref = DemoHub.ref(of: .long)
        first.router.open(ref)
        let live = try #require(first.hub?.conversation)
        try await settled("recorded history arrived") { live.transcript.loaded && !live.transcript.rows.isEmpty }
        let board = try #require(first.hub?.board)
        try await settled("the first Board is on disk") { board.loaded && !board.reading }
        let recorded = try #require(live.thread.conversationCheckpoint)
        let timeline = TranscriptTimelineCache().timeline(turns: recorded.turns, cwd: recorded.cwd)
        let key = try #require(TranscriptRows.unrolled(timeline).last?.key)
        try #require(live.transcript.row(forKey: key) != nil)
        live.transcript.readingAnchor = key
        let uncached = try #require(board.bands.idle.first { $0.ref != ref })
        let draft = UUID().uuidString
        let prompt = UUID().uuidString
        try live.composer.setText(draft, typing: true)
        first.hub?.launch.setPrompt(prompt, typing: true)
        await first.sceneChanged(to: .background)
        let seed = ConversationCache(directory: historyDirectory)
        let extra = ConversationFixtures.checkpoint("local:outside-first-page")
        let access = seed.bind(demo.savedHub)
        await seed.forget(uncached.ref, for: access)
        #expect(await seed.save(extra, for: access))
        connected.withLock { $0 = false }
        let next = AppModel(dependencies: dependencies)
        await next.start()
        let paired = try #require(next.hub)
        let saved = await paired.savedConversations()
        let recent = paired.board.recentConversations(in: saved, deck: paired.deck)
        let knownOnly = try #require(paired.board.bands.idle.first { $0.ref == uncached.ref })
        #expect(!saved.contains { $0.ref == knownOnly.ref })
        next.router.open(knownOnly.ref)
        #expect(paired.conversation?.ref == knownOnly.ref)
        #expect(paired.conversation?.thread.model == nil)
        let outside = try #require(recent.first { $0.ref == extra.ref })
        next.router.open(outside.ref)
        try await settled("the saved row opens through the Board route") {
            paired.conversation?.transcript.showingSavedHistory == true
        }
        #expect(paired.conversation?.ref == outside.ref)
        #expect(paired.conversation?.attention == nil)
        let rows = BoardBand.allCases.flatMap { paired.board.bands[$0] }
        let known = try #require(rows.first { $0.ref == ref })
        #expect(!recent.contains { $0.ref == known.ref })
        next.router.open(known.ref)
        let offline = try #require(next.hub?.conversation)
        try await settled("the saved passage is readable") {
            offline.transcript.row(forKey: key) != nil
        }
        #expect(offline.thread.model == nil)
        #expect(offline.attention == nil)
        #expect(offline.transcript.showingSavedHistory)
        #expect(offline.transcript.readingAnchor == key)
        // The draft can be sent now: it waits on the phone for the hub's read.
        #expect(offline.composer.actions.send.isAvailable)
        #expect(!offline.composer.actions.stop.isAvailable)
        #expect(!offline.composer.actions.steer.isAvailable)
        #expect(offline.composer.draft.text == draft)
        #expect(next.hub?.launch.prompt == prompt)
        // The Board's other sessions may be saved too.
        #expect(await next.hub?.savedConversations().map(\.ref).contains(ref) == true)

        let pending = try paired.mutations.store.enqueue(textIntent(UUID().uuidString, target: ref))
        try await paired.clearDownloadedHistory()
        #expect(await paired.savedConversations().isEmpty)
        #expect(next.hub?.conversation === offline)
        #expect(offline.transcript.row(forKey: key) != nil)
        #expect(offline.composer.draft.text == draft)
        #expect(paired.mutations.store.outbox(pending.clientMutationId) == pending)
        _ = try paired.mutations.store.discardUndelivered(pending.clientMutationId, targetRef: ref)
        let cleared = ConversationCache(directory: historyDirectory)
        #expect(await cleared.read(ref, for: cleared.bind(demo.savedHub)) == nil)

        await next.sceneChanged(to: .background)
        connected.withLock { $0 = true }
        await next.sceneChanged(to: .active)
        try await settled("the hub grants fresh send authority") {
            offline.composer.actions.send.isAvailable && !offline.transcript.showingSavedHistory
        }
        #expect(offline.transcript.row(forKey: key) != nil)
        #expect(offline.composer.draft.text == draft)
        let active = try #require(next.hub)
        try await settled("the Board refreshes") { active.board.loaded && !active.board.retained && !active.board.reading }
        #expect(next.router.selectedSession == ref)
        #expect(next.hub?.conversation === offline)
        #expect(offline.transcript.readingAnchor == key)
        #expect(!active.board.bands.idle.isEmpty)
        try await next.hubs.remove(active.hub.id, discarding: next.hubs.removalWork(for: active.hub.id))
        #expect(await next.hub?.savedConversations().isEmpty != false)
        #expect(BoardStore(session: active.session, persistence: storage).bands.idle.isEmpty)
        let disk = ConversationCache(directory: historyDirectory)
        let previous = disk.bind(demo.savedHub)
        #expect(await disk.read(ref, for: previous) == nil)
    }
}

private final class HeldManifestWrites: Persistence {
    let backing = InMemoryPersistence()
    let permits = [DispatchSemaphore(value: 0), DispatchSemaphore(value: 0)]
    private let reached = Mutex(0)
    var entered: Int { reached.withLock { $0 } }

    func save<T: Encodable>(_ value: T, forKey key: String) throws {
        if key.hasPrefix("conversation-cache."), key.contains(".manifest.") {
            let index = reached.withLock { count in
                defer { count += 1 }
                return count
            }
            if index < permits.count { permits[index].wait() }
        }
        try backing.save(value, forKey: key)
    }
    func load<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? { try backing.load(type, forKey: key) }
    func remove(forKey key: String) throws { try backing.remove(forKey: key) }
}
